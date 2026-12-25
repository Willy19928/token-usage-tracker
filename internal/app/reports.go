package app

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"tokenusage/internal/cliui"
	"tokenusage/internal/config"
	"tokenusage/internal/fspath"
	"tokenusage/internal/model"
	"tokenusage/internal/platform"
	usageServer "tokenusage/internal/server"
	"tokenusage/internal/store"
	"tokenusage/internal/usage"
)

func (c CLI) scan(args []string) error {
	flags := c.flags("scan")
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
	// What stops one source from being read keeps none of the others back.
	result, err := state.scanCodex(context.Background(), *rebuild)
	if err := errors.Join(err, state.server.ScanLedgers(context.Background())); err != nil {
		return err
	}
	if *asJSON {
		return c.printJSON(result)
	}
	fmt.Fprint(c.Stdout, c.tr("scan.complete",
		result.Homes, result.Files, result.EventsInserted, result.Duplicates,
		result.Warnings, float64(result.ElapsedMillis)/1000))
	return nil
}

func (c CLI) summary(args []string) error {
	flags := c.flags("summary")
	since := flags.String("since", "7d", c.tr("flag.since"))
	asJSON := flags.Bool("json", false, c.tr("flag.json"))
	asCSV := flags.Bool("csv", false, c.tr("flag.csv"))
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *asJSON && *asCSV {
		return errors.New(c.tr("summary.conflict"))
	}
	paths, err := config.ResolvePaths()
	if err != nil {
		return err
	}
	if !fileExists(paths.Database) {
		return errors.New(c.tr("database.missing", paths.Database))
	}
	ledger, err := store.Open(paths.Database)
	if err != nil {
		return err
	}
	defer ledger.Close()
	from, err := usageServer.ParseSince(*since, ledger.Location())
	if err != nil {
		return err
	}
	value, err := ledger.Summary(context.Background(), model.Filter{Since: from})
	if err != nil {
		return err
	}
	tokens := value.Usage
	if *asJSON {
		return c.printJSON(value)
	}
	if *asCSV {
		machine := ledger.Machine()
		row := []string{machine.ID, usageServer.CSVText(machine.Label), *since}
		for _, count := range []int64{tokens.Input, tokens.CachedInput, tokens.CacheWriteInput, tokens.Output,
			tokens.ReasoningOutput, value.GrandTotal, value.EventCount, value.SessionCount} {
			row = append(row, strconv.FormatInt(count, 10))
		}
		writer := csv.NewWriter(c.Stdout)
		_ = writer.Write([]string{"machine_id", "machine_label", "since", "input", "cached_input", "cache_write_input", "output", "reasoning_output", "grand_total", "events", "sessions"})
		_ = writer.Write(row)
		writer.Flush()
		return writer.Error()
	}
	fmt.Fprint(c.Stdout, c.tr("summary.title", *since))
	fmt.Fprintf(c.Stdout, "Total             %s\n", comma(value.GrandTotal))
	fmt.Fprintf(c.Stdout, "Input             %s\n", comma(tokens.Input))
	fmt.Fprint(c.Stdout, c.tr("summary.cached", comma(tokens.CachedInput)))
	fmt.Fprintf(c.Stdout, "  Cache Write     %s\n", comma(tokens.CacheWriteInput))
	fmt.Fprintf(c.Stdout, "Output            %s\n", comma(tokens.Output))
	fmt.Fprint(c.Stdout, c.tr("summary.reasoning", comma(tokens.ReasoningOutput)))
	fmt.Fprintf(c.Stdout, "Events / Sessions %d / %d\n", value.EventCount, value.SessionCount)
	return nil
}

// comma groups the digits of a count, which is never negative, by thousands.
func comma(value int64) string {
	raw := strconv.FormatInt(value, 10)
	for i := len(raw) - 3; i > 0; i -= 3 {
		raw = raw[:i] + "," + raw[i:]
	}
	return raw
}

// checks are the doctor's findings, in the order they are shown.
type checks []check

type check struct {
	Level  string `json:"level"` // ok, warn or error
	Name   string `json:"name"`
	Detail string `json:"detail"`
}

func (c *checks) add(level, name, detail string) { *c = append(*c, check{level, name, detail}) }

func (c CLI) doctor(args []string) error {
	flags := c.flags("doctor")
	asJSON := flags.Bool("json", false, c.tr("flag.json"))
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *asJSON {
		// Structured output is the same in every language; --lang only affects
		// human-readable output.
		c.locale = cliui.Chinese
	}
	paths, err := config.ResolvePaths()
	if err != nil {
		return err
	}
	// Loading it refuses any address but this computer's own.
	cfg, err := config.Load(paths)
	if err != nil {
		return err
	}
	homes, err := config.CodexHomes(cfg)
	if err != nil {
		return err
	}
	var found checks
	found.add("ok", "loopback", c.tr("doctor.loopbackOK", cfg.ListenAddress, cfg.Port))
	c.checkDatabase(&found, paths)
	c.checkHomes(&found, homes)
	if _, running := health(dashboardURL(cfg.Port)); running {
		found.add("ok", "service", c.tr("doctor.serviceOK"))
	} else {
		found.add("warn", "service", c.tr("doctor.serviceDown"))
	}
	found.add("ok", "privacy_schema", c.tr("doctor.privacy"))
	found.add("ok", "network", c.tr("doctor.network"))

	if *asJSON {
		return c.printJSON(map[string]any{"checks": found, "paths": paths, "homes": homes})
	}
	for _, item := range found {
		symbol := map[string]string{"ok": "✓", "warn": "!", "error": "✗"}[item.Level]
		fmt.Fprintf(c.Stdout, "%s %-16s %s\n", symbol, item.Name, item.Detail)
	}
	return nil
}

// checkDatabase looks at the Codex ledger and the folder it is in, and leaves
// both as they are.
func (c CLI) checkDatabase(found *checks, paths config.Paths) {
	if fileExists(paths.StateDir) {
		switch private, err := platform.Private(paths.StateDir); {
		case err != nil:
			found.add("warn", "permissions", err.Error())
		case !private:
			found.add("warn", "permissions", c.tr("doctor.permissionsOpen", paths.StateDir))
		default:
			found.add("ok", "permissions", c.tr("doctor.permissions"))
		}
	}
	if !fileExists(paths.Database) {
		found.add("warn", "database", c.tr("database.missing", paths.Database))
		return
	}
	st, err := store.OpenReadOnly(paths.Database)
	if err != nil {
		found.add("error", "database", err.Error())
		return
	}
	defer st.Close()
	status, err := st.Status(context.Background())
	if err != nil {
		found.add("error", "database", err.Error())
		return
	}
	machine := status.Machine
	found.add("ok", "machine", fmt.Sprintf("%s / %s (%s/%s)", machine.Label, machine.ID, machine.OS, machine.Arch))
	if hostname, err := os.Hostname(); err == nil && hostname != "" && !strings.EqualFold(hostname, machine.Hostname) {
		found.add("warn", "machine_identity", c.tr("doctor.machineHost", machine.Hostname, hostname))
	}
	if machine.OS != runtime.GOOS || machine.Arch != runtime.GOARCH {
		found.add("warn", "machine_identity",
			c.tr("doctor.machinePlatform", machine.OS, machine.Arch, runtime.GOOS, runtime.GOARCH))
	}
	found.add("ok", "database", c.tr("doctor.database", paths.Database, status.EventCount, status.SessionCount))
	found.add("ok", "accounting", c.tr("doctor.jsonlOnly"))
	if status.WarningCount > 0 {
		found.add("warn", "coverage", c.tr("doctor.coverage", status.WarningCount))
	}
}

// checkHomes looks at the Codex homes, and for one session in two of them.
func (c CLI) checkHomes(found *checks, homes []string) {
	sessionHomes := map[string]string{}
	for _, home := range homes {
		if info, err := os.Stat(home); err != nil || !info.IsDir() {
			found.add("warn", "codex_home", c.tr("doctor.homeUnreadable", home))
			continue
		}
		discovery := usage.DiscoverHome(context.Background(), home)
		if discovery.Warning != "" {
			found.add("warn", "state_db", c.tr("doctor.stateWarning", home, discovery.Warning, len(discovery.Paths)))
		} else if discovery.StateDB != "" && !discovery.Fallback {
			found.add("ok", "state_db", c.tr("doctor.stateDB", discovery.StateDB, len(discovery.Paths)))
		} else {
			found.add("warn", "state_db", c.tr("doctor.stateMissing", home, len(discovery.Paths)))
		}
		for _, session := range discovery.Sessions {
			if previous, ok := sessionHomes[session.SessionID]; ok && !fspath.Same(previous, home) {
				found.add("warn", "shared_history", c.tr("doctor.sharedHistory", session.SessionID, previous, home))
				break
			}
			sessionHomes[session.SessionID] = home
		}
		if runtime.GOOS == "linux" && strings.Contains(filepath.ToSlash(home), "/mnt/") {
			found.add("warn", "shared_home", c.tr("doctor.sharedHome", home))
		}
	}
}
