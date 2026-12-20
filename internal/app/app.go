package app

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"tokenusage/internal/cliui"
	"tokenusage/internal/config"
	"tokenusage/internal/fspath"
	"tokenusage/internal/ledger"
	"tokenusage/internal/limits"
	"tokenusage/internal/model"
	"tokenusage/internal/platform"
	"tokenusage/internal/pricing"
	usageServer "tokenusage/internal/server"
	"tokenusage/internal/store"
	"tokenusage/internal/usage"
)

var (
	Version   = "1.1.24"
	Commit    = "dev"
	BuildDate = "unknown"
)

const activityProbeInterval = 30 * time.Second

type CLI struct {
	Stdout io.Writer
	Stderr io.Writer
	locale cliui.Locale
}

func (c CLI) Run(args []string) int {
	platform.SetPrivateUmask()
	if c.Stdout == nil {
		c.Stdout = os.Stdout
	}
	if c.Stderr == nil {
		c.Stderr = os.Stderr
	}
	explicitLanguage, remaining, languageErr := extractLanguage(args)
	if languageErr != nil {
		fmt.Fprintln(c.Stderr, cliui.English.Text("error.prefix"), languageErr)
		return 2
	}
	locale, languageErr := cliui.Detect(explicitLanguage, os.Getenv("TOKEN_USAGE_LANG"), platform.UserLocale())
	if languageErr != nil {
		fmt.Fprintln(c.Stderr, cliui.English.Text("error.prefix"), languageErr)
		return 2
	}
	c.locale = locale
	args = remaining
	if len(args) > 0 {
		switch args[0] {
		case "-h", "--help":
			c.usage()
			return 0
		case "-v", "--version":
			fmt.Fprintf(c.Stdout, "token-usage %s (%s, %s) %s/%s\n", Version, Commit, BuildDate, runtime.GOOS, runtime.GOARCH)
			return 0
		}
	}
	command := "open"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command = args[0]
		args = args[1:]
	}
	var err error
	switch command {
	case "open":
		err = c.open(args)
	case "serve":
		err = c.serve(args, false)
	case "daemon":
		err = c.serve(args, true)
	case "install":
		err = c.install(args)
	case "uninstall":
		err = c.uninstall(args)
	case "scan":
		err = c.scan(args)
	case "summary":
		err = c.summary(args)
	case "_apply-update":
		err = c.applyUpdate(args)
	case "doctor":
		err = c.doctor(args)
	case "config":
		err = c.config(args)
	case "version", "--version", "-v":
		fmt.Fprintf(c.Stdout, "token-usage %s (%s, %s) %s/%s\n", Version, Commit, BuildDate, runtime.GOOS, runtime.GOARCH)
		return 0
	case "help", "--help", "-h":
		c.usage()
		return 0
	default:
		fmt.Fprintln(c.Stderr, c.tr("error.unknownCommand", command))
		fmt.Fprintln(c.Stderr)
		c.usage()
		return 2
	}
	if err != nil {
		fmt.Fprintln(c.Stderr, c.tr("error.prefix"), err)
		if command == "open" || command == "install" {
			c.pauseIfOwnConsole()
		}
		return 1
	}
	return 0
}

// pauseIfOwnConsole keeps a console window opened by double-click on screen
// until the error has been read; in a terminal it returns at once.
func (c CLI) pauseIfOwnConsole() {
	if !platform.OwnsConsole() {
		return
	}
	fmt.Fprint(c.Stderr, c.tr("pause.close"))
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
}

func (c CLI) usage() {
	fmt.Fprintln(c.Stdout, c.tr("usage"))
}

func (c CLI) tr(key string, args ...any) string {
	return c.locale.Text(key, args...)
}

func extractLanguage(args []string) (string, []string, error) {
	remaining := make([]string, 0, len(args))
	explicit := ""
	for index := 0; index < len(args); index++ {
		argument := args[index]
		switch {
		case argument == "--lang":
			if index+1 >= len(args) {
				return "", nil, errors.New(cliui.English.Text("error.langMissing"))
			}
			explicit = args[index+1]
			index++
		case strings.HasPrefix(argument, "--lang="):
			explicit = strings.TrimPrefix(argument, "--lang=")
			if explicit == "" {
				return "", nil, errors.New(cliui.English.Text("error.langMissing"))
			}
		default:
			remaining = append(remaining, argument)
		}
	}
	return explicit, remaining, nil
}

type runtimeState struct {
	paths   config.Paths
	cfg     config.Config
	homes   []string
	store   *store.Store
	scanner *usage.Scanner
	server  *usageServer.Server
	limits  *limits.Manager
}

func openState() (*runtimeState, error) {
	paths, err := config.ResolvePaths()
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(paths)
	if err != nil {
		return nil, err
	}
	homes, err := config.CodexHomes(cfg)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(paths.Database)
	if err != nil {
		return nil, err
	}
	if err := config.EnsureStateMarker(paths); err != nil {
		st.Close()
		return nil, err
	}
	if err := platform.LockDown(paths.StateDir); err != nil {
		st.Close()
		return nil, fmt.Errorf("限縮服務資料夾權限: %w", err)
	}
	scanner := &usage.Scanner{Store: st}
	settings := &configWriter{paths: paths}
	srv := &usageServer.Server{
		Store: st, Scanner: scanner,
		Homes: func() ([]string, error) {
			current, loadErr := config.Load(paths)
			if loadErr != nil {
				return nil, loadErr
			}
			return config.CodexHomes(current)
		},
		LoadPricingOverrides: func() (map[string]pricing.Override, error) {
			current, loadErr := config.Load(paths)
			if loadErr != nil {
				return nil, loadErr
			}
			return current.PricingOverrides, nil
		},
		SavePricingOverrides: func(overrides map[string]pricing.Override) error {
			return settings.update(func(current *config.Config) { current.PricingOverrides = overrides })
		},
		Address: cfg.ListenAddress, Port: cfg.Port, Version: Version,
	}
	ledgers, err := openLedgers(paths, scanInterval(cfg), st.Location())
	if err != nil {
		st.Close()
		return nil, err
	}
	srv.Ledgers = ledgers
	manager, err := openLimits(paths, srv, settings)
	if err != nil {
		st.Close()
		for _, p := range ledgers {
			_ = p.Close()
		}
		return nil, err
	}
	return &runtimeState{
		paths: paths, cfg: cfg, homes: homes, store: st,
		scanner: scanner, server: srv, limits: manager,
	}, nil
}

// configWriter serializes the service's read-modify-write updates of the
// config file, so two settings saved at once never drop each other's change.
type configWriter struct {
	paths config.Paths
	mu    sync.Mutex
}

func (w *configWriter) update(change func(*config.Config)) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	current, err := config.Load(w.paths)
	if err != nil {
		return err
	}
	change(&current)
	return config.Save(w.paths, current)
}

// scanInterval is the time between background scans of the Codex fallback
// and the ledgers.
func scanInterval(cfg config.Config) time.Duration {
	return max(time.Duration(cfg.ScanIntervalSeconds)*time.Second, 10*time.Minute)
}

// openLedgers opens the Claude Code and Antigravity ledgers in their
// subfolders of the service folder; loc is the measurement time zone.
func openLedgers(paths config.Paths, interval time.Duration, loc *time.Location) ([]*ledger.Provider, error) {
	claudeDir, agDir := ledgerDirs(paths)
	claude, err := ledger.OpenClaude(claudeDir, nil)
	if err != nil {
		return nil, fmt.Errorf("open Claude Code ledger: %w", err)
	}
	ag, err := ledger.OpenAntigravity(agDir, os.Getenv("ANTIGRAVITY_TRACKER_HOME"))
	if err != nil {
		claude.Close()
		return nil, fmt.Errorf("open Antigravity ledger: %w", err)
	}
	providers := []*ledger.Provider{claude, ag}
	for _, p := range providers {
		p.ScanInterval, p.Location = interval, loc
		if err := p.Reload(context.Background()); err != nil {
			log.Printf("%s ledger load: %v", p.Label, err)
		}
	}
	return providers, nil
}

// openLimits opens the 5-hour and weekly window records and their collectors.
func openLimits(paths config.Paths, srv *usageServer.Server, settings *configWriter) (*limits.Manager, error) {
	st, err := limits.Open(limitsDir(paths))
	if err != nil {
		return nil, fmt.Errorf("open limits: %w", err)
	}
	claudeEnabled := func() bool {
		current, loadErr := config.Load(paths)
		return loadErr == nil && current.ClaudeUsageAPI
	}
	manager := &limits.Manager{
		Store:         st,
		Codex:         &limits.CodexCollector{Store: st, Homes: srv.Homes},
		Claude:        &limits.ClaudeCollector{Store: st},
		Antigravity:   &limits.AntigravityCollector{Store: st, GeminiHome: os.Getenv("ANTIGRAVITY_TRACKER_HOME")},
		ClaudeEnabled: claudeEnabled,
	}
	srv.Limits = manager
	srv.ClaudeUsageAPI = claudeEnabled
	srv.SetClaudeUsageAPI = func(enabled bool) error {
		return settings.update(func(current *config.Config) { current.ClaudeUsageAPI = enabled })
	}
	return manager, nil
}

// limitsDir is where the window records live: beside the other ledgers.
func limitsDir(paths config.Paths) string {
	if dir := os.Getenv("LIMITS_TRACKER_DATA"); dir != "" {
		return dir
	}
	return paths.LedgerDir("limits")
}

// ledgerDirs returns the Claude Code and Antigravity ledger folders.
func ledgerDirs(paths config.Paths) (claudeDir, agDir string) {
	claudeDir, agDir = os.Getenv("CLAUDE_TRACKER_DATA"), os.Getenv("ANTIGRAVITY_TRACKER_DATA")
	if claudeDir == "" {
		claudeDir = paths.LedgerDir("claude")
	}
	if agDir == "" {
		agDir = paths.LedgerDir("antigravity")
	}
	return claudeDir, agDir
}

// Close closes the usage store, the ledgers and the window records.
func (s *runtimeState) Close() {
	_ = s.store.Close()
	for _, p := range s.server.Ledgers {
		_ = p.Close()
	}
	_ = s.limits.Store.Close()
}

// backgroundLedgerScan imports Claude Code and Antigravity usage at start and
// then every scan interval.
func backgroundLedgerScan(ctx context.Context, srv *usageServer.Server, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := srv.ScanLedgers(ctx); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("ledger scan: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c CLI) serve(args []string, daemon bool) (err error) {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.SetOutput(c.Stderr)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if daemon {
		platform.HideConsole()
		// The service has no console, so its log is the only place where a
		// failure to start (for example a port it cannot use) can be read.
		if paths, pathErr := config.ResolvePaths(); pathErr == nil && config.EnsurePrivateDir(paths.StateDir) == nil {
			logPath := filepath.Join(paths.StateDir, "daemon.log")
			if file, openErr := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); openErr == nil {
				defer file.Close()
				log.SetOutput(file)
			}
		}
		defer func() {
			if err != nil {
				log.Printf("service stopped: %v", err)
			}
		}()
	}
	state, err := openState()
	if err != nil {
		return err
	}
	defer state.Close()
	if daemon && healthOK(state.server.URL()) {
		return nil
	}
	if daemon {
		if self, selfErr := os.Executable(); selfErr == nil {
			if syncErr := platform.SyncUninstallEntry(self, state.paths.StateDir, Version); syncErr != nil {
				log.Printf("installed apps entry: %v", syncErr)
			}
		}
	}
	removePID, err := platform.WritePID(state.paths.StateDir)
	if err != nil {
		return err
	}
	defer removePID()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.Signal(15))
	defer cancel()
	go backgroundLedgerScan(ctx, state.server, scanInterval(state.cfg))
	go state.limits.Run(ctx)
	updates := newUpdater(state.paths)
	state.server.Updates = updates
	if daemon {
		go updates.RemoveLegacyDownloads()
		go platform.RemoveFinishedUpdateHelpers()
	}
	go updates.Run(ctx)
	go func() {
		result, scanErr := state.scanner.Scan(ctx, state.homes, false)
		if scanErr != nil && !errors.Is(scanErr, context.Canceled) {
			log.Printf("initial scan: %v", scanErr)
		} else {
			log.Printf("initial scan: files=%d inserted=%d warnings=%d", result.Files, result.EventsInserted, result.Warnings)
		}
	}()
	go backgroundScan(ctx, state, scanInterval(state.cfg))
	if !daemon {
		fmt.Fprintf(c.Stdout, c.tr("serve.running"), state.server.URL())
	}
	return state.server.Run(ctx)
}

func backgroundScan(ctx context.Context, state *runtimeState, fallbackInterval time.Duration) {
	probe := &usage.ActivityProbe{}
	_, _ = probe.Changed(ctx, state.homes)
	activityTicker := time.NewTicker(activityProbeInterval)
	fallbackTicker := time.NewTicker(fallbackInterval)
	defer activityTicker.Stop()
	defer fallbackTicker.Stop()

	loadHomes := func() ([]string, error) {
		cfg, err := config.Load(state.paths)
		if err != nil {
			return nil, fmt.Errorf("reload config: %w", err)
		}
		homes, err := config.CodexHomes(cfg)
		if err != nil {
			return nil, fmt.Errorf("resolve homes: %w", err)
		}
		return homes, nil
	}
	runScan := func(reason string, homes []string) {
		result, err := state.scanner.Scan(ctx, homes, false)
		if err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("%s scan: %v", reason, err)
			return
		}
		if result.EventsInserted > 0 || result.Warnings > 0 {
			log.Printf("%s scan: files=%d inserted=%d warnings=%d elapsed_ms=%d",
				reason, result.Files, result.EventsInserted, result.Warnings, result.ElapsedMillis)
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-activityTicker.C:
			homes, err := loadHomes()
			if err != nil {
				log.Printf("activity probe: %v", err)
				continue
			}
			changed, err := probe.Changed(ctx, homes)
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					log.Printf("activity probe: %v", err)
				}
				continue
			}
			if changed {
				runScan("activity", homes)
			}
		case <-fallbackTicker.C:
			homes, err := loadHomes()
			if err != nil {
				log.Printf("fallback scan: %v", err)
				continue
			}
			runScan("fallback", homes)
		}
	}
}

func (c CLI) open(args []string) error {
	flags := flag.NewFlagSet("open", flag.ContinueOnError)
	flags.SetOutput(c.Stderr)
	if err := flags.Parse(args); err != nil {
		return err
	}
	paths, err := config.ResolvePaths()
	if err != nil {
		return err
	}
	cfg, err := config.Load(paths)
	if err != nil {
		return err
	}
	rawURL := fmt.Sprintf("http://127.0.0.1:%d", cfg.Port)
	if !healthOK(rawURL) {
		if err := c.ensurePort(paths, &cfg); err != nil {
			return err
		}
		rawURL = fmt.Sprintf("http://127.0.0.1:%d", cfg.Port)
	}
	if !healthOK(rawURL) {
		executable := paths.InstalledEXE
		if _, statErr := os.Stat(executable); statErr != nil {
			executable, err = os.Executable()
			if err != nil {
				return err
			}
		}
		logPath := filepath.Join(paths.StateDir, "daemon.log")
		logStart := fileSize(logPath)
		fmt.Fprintln(c.Stdout, c.tr("open.starting"))
		if err := platform.StartDetached(executable, "daemon"); err != nil {
			return fmt.Errorf(c.tr("open.start"), err)
		}
		deadline := time.Now().Add(12 * time.Second)
		for time.Now().Before(deadline) && !healthOK(rawURL) {
			time.Sleep(180 * time.Millisecond)
		}
		if !healthOK(rawURL) {
			message := c.tr("open.notReady")
			if tail := logTail(logPath, logStart, 6); tail != "" {
				message += "\n" + c.tr("open.logTail", logPath) + "\n" + tail
			}
			return errors.New(message)
		}
	}
	if platform.HasGUI() {
		if err := platform.OpenURL(rawURL); err == nil {
			fmt.Fprintln(c.Stdout, c.tr("open.opened"), rawURL)
			return nil
		}
	}
	hostname, _ := os.Hostname()
	user := os.Getenv("USER")
	if user == "" {
		user = "<user>"
	}
	if hostname == "" {
		hostname = "<server>"
	}
	fmt.Fprintln(c.Stdout, "Dashboard:", rawURL)
	fmt.Fprintf(c.Stdout, c.tr("open.noGUI"),
		cfg.Port, cfg.Port, user, hostname)
	return nil
}

func healthOK(baseURL string) bool {
	client := &http.Client{
		Timeout: 650 * time.Millisecond,
		Transport: &http.Transport{
			Proxy:       nil,
			DialContext: (&net.Dialer{Timeout: 500 * time.Millisecond}).DialContext,
		},
	}
	response, err := client.Get(baseURL + "/healthz")
	if err != nil {
		return false
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return false
	}
	var payload struct {
		OK bool `json:"ok"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&payload); err != nil {
		return false
	}
	return payload.OK
}

// portSearchRange is how many ports after the configured one are tried when
// another program holds it.
const portSearchRange = 100

// ensurePort leaves the configured port alone when it is free or this
// program's service holds it. When another program holds it, or Windows has
// reserved it, the next free port is saved to the settings.
func (c CLI) ensurePort(paths config.Paths, cfg *config.Config) error {
	if portFree(cfg.ListenAddress, cfg.Port) || serviceRunning(paths, cfg.Port) {
		return nil
	}
	last := min(cfg.Port+portSearchRange, 65535)
	for port := cfg.Port + 1; port <= last; port++ {
		if !portFree(cfg.ListenAddress, port) {
			continue
		}
		fmt.Fprintf(c.Stdout, c.tr("port.moved"), cfg.Port, port, port)
		cfg.Port = port
		return config.Save(paths, *cfg)
	}
	return fmt.Errorf(c.tr("port.none"), cfg.Port, last, paths.ConfigPath)
}

func portFree(address string, port int) bool {
	if address == "" || address == "localhost" {
		address = "127.0.0.1"
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort(address, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = listener.Close()
	return true
}

// serviceRunning reports whether the port belongs to this program's service:
// it answers the health check, or the service's PID file names a live
// process of this program.
func serviceRunning(paths config.Paths, port int) bool {
	url := fmt.Sprintf("http://127.0.0.1:%d", port)
	for attempt := 0; attempt < 3; attempt++ {
		if healthOK(url) {
			return true
		}
		time.Sleep(300 * time.Millisecond)
	}
	pid, err := platform.ReadPID(paths.StateDir)
	if err != nil {
		return false
	}
	self, _ := os.Executable()
	return platform.ProcessRunsExecutable(pid, paths.InstalledEXE, self)
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// logTail returns the last lines written to path after offset.
func logTail(path string, offset int64, lines int) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(file, 64<<10))
	if err != nil {
		return ""
	}
	all := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	return strings.TrimSpace(strings.Join(all, "\n"))
}

func (c CLI) scan(args []string) error {
	flags := flag.NewFlagSet("scan", flag.ContinueOnError)
	flags.SetOutput(c.Stderr)
	rebuild := flags.Bool("rebuild", false, c.tr("flag.rebuild"))
	asJSON := flags.Bool("json", false, c.tr("flag.json"))
	if err := flags.Parse(args); err != nil {
		return err
	}
	state, err := openState()
	if err != nil {
		return err
	}
	defer state.Close()
	result, err := state.scanner.Scan(context.Background(), state.homes, *rebuild)
	if err != nil {
		return err
	}
	if err := state.server.ScanLedgers(context.Background()); err != nil {
		return err
	}
	if *asJSON {
		return writePrettyJSON(c.Stdout, result)
	}
	fmt.Fprintf(c.Stdout, c.tr("scan.complete"),
		result.Homes, result.Files, result.EventsInserted, result.Duplicates,
		result.Warnings, float64(result.ElapsedMillis)/1000)
	if result.Unattributed > 0 {
		fmt.Fprintf(c.Stdout, c.tr("scan.unattributed"), result.Unattributed)
	}
	return nil
}

func (c CLI) summary(args []string) error {
	flags := flag.NewFlagSet("summary", flag.ContinueOnError)
	flags.SetOutput(c.Stderr)
	since := flags.String("since", "7d", c.tr("flag.since"))
	asJSON := flags.Bool("json", false, c.tr("flag.json"))
	asCSV := flags.Bool("csv", false, c.tr("flag.csv"))
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *asJSON && *asCSV {
		return errors.New(c.tr("summary.conflict"))
	}
	state, err := openState()
	if err != nil {
		return err
	}
	defer state.Close()
	filter := model.Filter{}
	if *since != "all" {
		filter.Since, err = usageServer.ParseSinceInLocation(*since, state.store.Location())
		if err != nil {
			return err
		}
	}
	value, err := state.store.Summary(context.Background(), filter)
	if err != nil {
		return err
	}
	if *asJSON {
		return writePrettyJSON(c.Stdout, value)
	}
	if *asCSV {
		writer := csv.NewWriter(c.Stdout)
		_ = writer.Write([]string{"machine_id", "machine_label", "since", "input", "cached_input", "cache_write_input", "output", "reasoning_output", "attributed_total", "unattributed_total", "grand_total", "events", "sessions"})
		machine := state.store.Machine()
		_ = writer.Write([]string{
			machine.ID, usageServer.CSVText(machine.Label), *since, strconv.FormatInt(value.Usage.Input, 10), strconv.FormatInt(value.Usage.CachedInput, 10),
			strconv.FormatInt(value.Usage.CacheWriteInput, 10), strconv.FormatInt(value.Usage.Output, 10),
			strconv.FormatInt(value.Usage.ReasoningOutput, 10), strconv.FormatInt(value.Usage.Total, 10),
			strconv.FormatInt(value.Unattributed.Total, 10), strconv.FormatInt(value.GrandTotal, 10),
			strconv.FormatInt(value.EventCount, 10), strconv.FormatInt(value.SessionCount, 10),
		})
		writer.Flush()
		return writer.Error()
	}
	fmt.Fprintf(c.Stdout, c.tr("summary.title"), *since)
	fmt.Fprintf(c.Stdout, "Total             %s\n", comma(value.GrandTotal))
	fmt.Fprintf(c.Stdout, "Input             %s\n", comma(value.Usage.Input))
	fmt.Fprintf(c.Stdout, c.tr("summary.cached"), comma(value.Usage.CachedInput))
	fmt.Fprintf(c.Stdout, "  Cache Write     %s\n", comma(value.Usage.CacheWriteInput))
	fmt.Fprintf(c.Stdout, "Output            %s\n", comma(value.Usage.Output))
	fmt.Fprintf(c.Stdout, c.tr("summary.reasoning"), comma(value.Usage.ReasoningOutput))
	fmt.Fprintf(c.Stdout, "Events / Sessions %d / %d\n", value.EventCount, value.SessionCount)
	if value.Unattributed.Total > 0 {
		fmt.Fprintf(c.Stdout, c.tr("summary.unattributed"), comma(value.Unattributed.Total))
	}
	return nil
}

func (c CLI) config(args []string) error {
	if len(args) < 1 {
		return errors.New("用法: token-usage config add-home PATH")
	}
	paths, err := config.ResolvePaths()
	if err != nil {
		return err
	}
	switch args[0] {
	case "add-home":
		if len(args) != 2 {
			return errors.New("用法: token-usage config add-home PATH")
		}
		added, err := config.AddHome(paths, args[1])
		if err != nil {
			return err
		}
		fmt.Fprintln(c.Stdout, c.tr("config.homeAdded"), added)
		fmt.Fprintln(c.Stdout, c.tr("config.scanHint"))
		return nil
	default:
		return fmt.Errorf("未知 config 子命令 %q", args[0])
	}
}

func (c CLI) install(args []string) error {
	flags := flag.NewFlagSet("install", flag.ContinueOnError)
	flags.SetOutput(c.Stderr)
	skipScan := flags.Bool("skip-scan", false, c.tr("flag.skipScan"))
	if err := flags.Parse(args); err != nil {
		return err
	}
	paths, err := config.ResolvePaths()
	if err != nil {
		return err
	}
	source, err := os.Executable()
	if err != nil {
		return err
	}
	source, _ = filepath.Abs(source)
	destination, _ := filepath.Abs(paths.InstalledEXE)
	if _, statErr := os.Stat(destination); statErr == nil {
		if err := platform.UninstallService(destination, paths.StateDir); err != nil {
			return fmt.Errorf(c.tr("install.stopCurrent"), err)
		}
	}
	cfg, err := config.Load(paths)
	if err != nil {
		return err
	}
	if explicitHome := strings.TrimSpace(os.Getenv("CODEX_HOME")); explicitHome != "" {
		if absoluteHome, absErr := filepath.Abs(explicitHome); absErr == nil {
			cfg.ExtraCodexHomes = append(cfg.ExtraCodexHomes, absoluteHome)
		}
	}
	if err := config.EnsurePrivateDir(paths.StateDir); err != nil {
		return err
	}
	if err := platform.LockDown(paths.StateDir); err != nil {
		fmt.Fprintln(c.Stderr, c.tr("install.permissions"), err)
	}
	if err := config.EnsurePrivateDir(paths.InstallDir); err != nil {
		return err
	}
	if err := config.Save(paths, cfg); err != nil {
		return err
	}
	if !sameFile(source, destination) {
		if err := copyExecutable(source, destination); err != nil {
			return err
		}
	}
	fmt.Fprintln(c.Stdout, c.tr("install.installed"), destination)
	if err := writeInstallRecord(paths.StateDir, destination); err != nil {
		fmt.Fprintln(c.Stderr, c.tr("install.warning"), err)
	}

	state, err := openState()
	if err != nil {
		return err
	}
	if !*skipScan {
		fmt.Fprintln(c.Stdout, c.tr("install.scanning"))
		result, scanErr := state.scanner.Scan(context.Background(), state.homes, false)
		if scanErr != nil {
			fmt.Fprintln(c.Stderr, c.tr("install.scanWarning"), scanErr)
		} else {
			fmt.Fprintf(c.Stdout, c.tr("install.scanDone"),
				result.Files, result.EventsInserted, result.Warnings)
		}
	}
	// The service opens the same files once it starts.
	state.Close()

	if err := c.ensurePort(paths, &cfg); err != nil {
		return err
	}
	logPath := filepath.Join(paths.StateDir, "daemon.log")
	logStart := fileSize(logPath)
	serviceResult, err := platform.InstallService(destination, paths.StateDir)
	if err != nil {
		return err
	}
	fmt.Fprintln(c.Stdout, c.tr("open.starting"))
	serviceURL := fmt.Sprintf("http://127.0.0.1:%d", cfg.Port)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && !healthOK(serviceURL) {
		time.Sleep(180 * time.Millisecond)
	}
	if !healthOK(serviceURL) {
		_ = platform.UninstallService(destination, paths.StateDir)
		message := c.tr("install.health")
		if tail := logTail(logPath, logStart, 6); tail != "" {
			message += "\n" + c.tr("open.logTail", logPath) + "\n" + tail
		}
		return errors.New(message)
	}
	if err := platform.RegisterUninstallEntry(destination, Version); err != nil {
		fmt.Fprintln(c.Stderr, c.tr("install.warning"), err)
	}
	if serviceResult.Detail != "" {
		fmt.Fprintln(c.Stdout, c.tr("install.service"), serviceResult.Detail)
	}
	if serviceResult.Warning != "" {
		fmt.Fprintln(c.Stderr, c.tr("install.warning"), serviceResult.Warning)
	}
	fmt.Fprintf(c.Stdout, "Dashboard: http://127.0.0.1:%d\n", cfg.Port)
	fmt.Fprintln(c.Stdout, c.tr("install.done"))
	return nil
}

func (c CLI) uninstall(args []string) error {
	flags := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	flags.SetOutput(c.Stderr)
	purge := flags.Bool("purge", false, c.tr("flag.purge"))
	gui := flags.Bool("gui", false, c.tr("flag.gui"))
	if err := flags.Parse(args); err != nil {
		return err
	}
	paths, err := config.ResolvePaths()
	if err != nil {
		return err
	}
	// A portable copy owns its folder: uninstall only stops it and removes the
	// login start, never the executable or the data folder beside it.
	_, portable := config.PortableDataDir()
	if portable && *purge {
		return errors.New("可攜模式不支援 --purge；如要刪除資料，請先執行 uninstall，再自行刪除 data 資料夾")
	}
	if *gui {
		return c.uninstallWithDialogs(paths, portable)
	}
	if err := platform.UninstallService(paths.InstalledEXE, paths.StateDir); err != nil {
		return err
	}
	if portable {
		fmt.Fprintln(c.Stdout, c.tr("uninstall.portable"), paths.InstallDir)
		return nil
	}
	if err := platform.RemoveInstalledExecutable(paths.InstalledEXE, paths.StateDir, *purge); err != nil {
		return err
	}
	if *purge {
		fmt.Fprintln(c.Stdout, c.tr("uninstall.purged"))
	} else {
		fmt.Fprintln(c.Stdout, c.tr("uninstall.kept"), paths.StateDir)
		fmt.Fprintln(c.Stdout, c.tr("uninstall.purgeHint"))
	}
	return nil
}

// uninstallWithDialogs is the Uninstall button in Windows Installed apps:
// confirm in a message box, uninstall keeping the data, report the result.
func (c CLI) uninstallWithDialogs(paths config.Paths, portable bool) error {
	if platform.OwnsConsole() {
		platform.HideConsole()
	}
	title := c.tr("uninstall.title")
	confirm, kept := c.tr("uninstall.confirmStandard", paths.StateDir), c.tr("uninstall.kept")+"\n"+paths.StateDir
	if portable {
		confirm, kept = c.tr("uninstall.confirmPortable", paths.InstallDir), c.tr("uninstall.portable")+"\n"+paths.InstallDir
	}
	if !platform.ConfirmDialog(title, confirm) {
		return nil
	}
	if err := platform.UninstallService(paths.InstalledEXE, paths.StateDir); err != nil {
		platform.NoticeDialog(title, c.tr("error.prefix")+" "+err.Error(), true)
		return err
	}
	platform.NoticeDialog(title, kept, false)
	if portable {
		return nil
	}
	// The program file is removed by a helper that waits for this process to
	// exit, so it starts only after the message box is closed.
	if err := platform.RemoveInstalledExecutable(paths.InstalledEXE, paths.StateDir, false); err != nil {
		platform.NoticeDialog(title, c.tr("error.prefix")+" "+err.Error(), true)
		return err
	}
	return nil
}

func (c CLI) doctor(args []string) error {
	flags := flag.NewFlagSet("doctor", flag.ContinueOnError)
	flags.SetOutput(c.Stderr)
	asJSON := flags.Bool("json", false, c.tr("flag.json"))
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *asJSON {
		// Structured output stays byte-compatible with the pre-localization
		// diagnostic vocabulary; --lang only affects human-readable output.
		c.locale = cliui.Chinese
	}
	paths, err := config.ResolvePaths()
	if err != nil {
		return err
	}
	cfg, err := config.Load(paths)
	if err != nil {
		return err
	}
	homes, err := config.CodexHomes(cfg)
	if err != nil {
		return err
	}
	type check struct {
		Level  string `json:"level"`
		Name   string `json:"name"`
		Detail string `json:"detail"`
	}
	var checks []check
	add := func(level, name, detail string) { checks = append(checks, check{level, name, detail}) }
	if cfg.ListenAddress == "127.0.0.1" || cfg.ListenAddress == "localhost" {
		add("ok", "loopback", c.tr("doctor.loopbackOK", cfg.ListenAddress, cfg.Port))
	} else {
		add("error", "loopback", c.tr("doctor.loopbackError"))
	}
	st, dbErr := store.Open(paths.Database)
	if dbErr != nil {
		add("error", "database", dbErr.Error())
	} else {
		if markerErr := config.EnsureStateMarker(paths); markerErr != nil {
			add("warn", "state_marker", markerErr.Error())
		}
		if permissionErr := platform.LockDown(paths.StateDir); permissionErr != nil {
			add("warn", "permissions", permissionErr.Error())
		} else {
			add("ok", "permissions", c.tr("doctor.permissions"))
		}
		status, statusErr := st.Status(context.Background())
		if statusErr != nil {
			add("error", "database", statusErr.Error())
		} else {
			add("ok", "machine", fmt.Sprintf("%s / %s (%s/%s)", status.Machine.Label, status.Machine.ID, status.Machine.OS, status.Machine.Arch))
			if currentHostname, hostErr := os.Hostname(); hostErr == nil &&
				currentHostname != "" && !strings.EqualFold(currentHostname, status.Machine.Hostname) {
				add("warn", "machine_identity",
					c.tr("doctor.machineHost", status.Machine.Hostname, currentHostname))
			}
			if status.Machine.OS != runtime.GOOS || status.Machine.Arch != runtime.GOARCH {
				add("warn", "machine_identity",
					c.tr("doctor.machinePlatform",
						status.Machine.OS, status.Machine.Arch, runtime.GOOS, runtime.GOARCH))
			}
			add("ok", "database", c.tr("doctor.database", paths.Database, status.EventCount, status.SessionCount))
			add("ok", "accounting", c.tr("doctor.jsonlOnly"))
			if status.WarningCount > 0 {
				add("warn", "coverage", c.tr("doctor.coverage", status.WarningCount))
			}
		}
		st.Close()
	}

	sessionHomes := map[string]string{}
	for _, home := range homes {
		info, statErr := os.Stat(home)
		if statErr != nil || !info.IsDir() {
			add("warn", "codex_home", c.tr("doctor.homeUnreadable", home))
			continue
		}
		discovery := usage.DiscoverHome(context.Background(), home)
		if discovery.Warning != "" {
			add("warn", "state_db", c.tr("doctor.stateWarning", home, discovery.Warning, len(discovery.Paths)))
		} else if discovery.StateDB != "" && !discovery.Fallback {
			add("ok", "state_db", c.tr("doctor.stateDB", discovery.StateDB, len(discovery.Paths)))
		} else {
			add("warn", "state_db", c.tr("doctor.stateMissing", home, len(discovery.Paths)))
		}
		for _, session := range discovery.Sessions {
			if previous, ok := sessionHomes[session.SessionID]; ok && !fspath.Same(previous, home) {
				add("warn", "shared_history",
					c.tr("doctor.sharedHistory", session.SessionID, previous, home))
				break
			}
			sessionHomes[session.SessionID] = home
		}
		if runtime.GOOS == "linux" && strings.Contains(filepath.ToSlash(home), "/mnt/") {
			add("warn", "shared_home", c.tr("doctor.sharedHome", home))
		}
	}
	if healthOK(fmt.Sprintf("http://127.0.0.1:%d", cfg.Port)) {
		add("ok", "service", c.tr("doctor.serviceOK"))
	} else {
		add("warn", "service", c.tr("doctor.serviceDown"))
	}
	add("ok", "privacy_schema", c.tr("doctor.privacy"))
	add("ok", "network", c.tr("doctor.network"))

	if *asJSON {
		return writePrettyJSON(c.Stdout, map[string]any{"checks": checks, "paths": paths, "homes": homes})
	}
	for _, item := range checks {
		symbol := map[string]string{"ok": "✓", "warn": "!", "error": "✗"}[item.Level]
		fmt.Fprintf(c.Stdout, "%s %-16s %s\n", symbol, item.Name, item.Detail)
	}
	return nil
}

func copyExecutable(source, destination string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(destination), ".token-usage-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if _, err := io.Copy(temp, input); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Chmod(0o755); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		deadline := time.Now().Add(3 * time.Second)
		for {
			removeErr := os.Remove(destination)
			if removeErr == nil || errors.Is(removeErr, os.ErrNotExist) {
				break
			}
			if time.Now().After(deadline) {
				return removeErr
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	return os.Rename(tempName, destination)
}

func writePrettyJSON(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	return encoder.Encode(value)
}

func comma(value int64) string {
	negative := value < 0
	if negative {
		value = -value
	}
	raw := strconv.FormatInt(value, 10)
	for i := len(raw) - 3; i > 0; i -= 3 {
		raw = raw[:i] + "," + raw[i:]
	}
	if negative {
		raw = "-" + raw
	}
	return raw
}
