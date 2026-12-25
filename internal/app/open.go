package app

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"tokenusage/internal/config"
	"tokenusage/internal/platform"
)

func (c CLI) open(args []string) error {
	if err := c.flags("open").Parse(args); err != nil {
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
	if _, running := health(dashboardURL(cfg.Port)); !running {
		if err := c.ensurePort(paths, &cfg); err != nil {
			return err
		}
	}
	url := dashboardURL(cfg.Port)
	if _, running := health(url); !running {
		executable := paths.InstalledEXE
		if _, statErr := os.Stat(executable); statErr != nil {
			if executable, err = os.Executable(); err != nil {
				return err
			}
		}
		if err := c.startService(paths, cfg.Port, 12*time.Second, "open.notReady", func() error {
			if err := platform.StartDetached(executable, "daemon"); err != nil {
				return errors.New(c.tr("open.start", err))
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if platform.HasGUI() && platform.OpenURL(url) == nil {
		fmt.Fprintln(c.Stdout, c.tr("open.opened"), url)
		return nil
	}
	hostname, _ := os.Hostname()
	fmt.Fprintln(c.Stdout, "Dashboard:", url)
	fmt.Fprint(c.Stdout, c.tr("open.noGUI",
		cfg.Port, cfg.Port, cmp.Or(os.Getenv("USER"), "<user>"), cmp.Or(hostname, "<server>")))
	return nil
}

// startService runs start and waits until the service answers at port. When
// it does not within limit, the error is the notReady text with the last
// lines the service wrote to its log.
func (c CLI) startService(paths config.Paths, port int, limit time.Duration, notReady string, start func() error) error {
	path := logPath(paths)
	before := fileSize(path)
	fmt.Fprintln(c.Stdout, c.tr("open.starting"))
	if err := start(); err != nil {
		return err
	}
	if awaitHealth(dashboardURL(port), limit, "") {
		return nil
	}
	message := c.tr(notReady)
	if tail := logTail(path, before, 6); tail != "" {
		message += "\n" + c.tr("open.logTail", path) + "\n" + tail
	}
	return errors.New(message)
}

func dashboardURL(port int) string { return fmt.Sprintf("http://127.0.0.1:%d", port) }

// health asks the service at url for its version; ok is false when nothing
// there answers as this program's service.
func health(url string) (version string, ok bool) {
	client := &http.Client{
		Timeout: time.Second,
		Transport: &http.Transport{
			Proxy:             nil,
			DialContext:       (&net.Dialer{Timeout: 500 * time.Millisecond}).DialContext,
			DisableKeepAlives: true,
		},
	}
	response, err := client.Get(url + "/healthz")
	if err != nil {
		return "", false
	}
	defer response.Body.Close()
	var payload struct {
		OK      bool   `json:"ok"`
		Version string `json:"version"`
	}
	err = json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&payload)
	return payload.Version, err == nil && response.StatusCode == http.StatusOK && payload.OK
}

// awaitHealth waits up to limit for the service at url, in the given version
// unless that is empty.
func awaitHealth(url string, limit time.Duration, version string) bool {
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if running, ok := health(url); ok && (version == "" || running == version) {
			return true
		}
	}
	return false
}

// portSearchRange is how many ports after the configured one are tried when
// another program holds it.
const portSearchRange = 100

// ensurePort leaves the configured port alone when it is free or this
// program's service holds it. When another program holds it, or Windows has
// reserved it, the next free port is saved to the settings.
func (c CLI) ensurePort(paths config.Paths, cfg *config.Config) error {
	if portFree(cfg.Port) || serviceRunning(paths, cfg.Port) {
		return nil
	}
	last := min(cfg.Port+portSearchRange, 65535)
	for port := cfg.Port + 1; port <= last; port++ {
		if !portFree(port) {
			continue
		}
		fmt.Fprint(c.Stdout, c.tr("port.moved", cfg.Port, port, port))
		cfg.Port = port
		return config.Save(paths, *cfg)
	}
	return errors.New(c.tr("port.none", cfg.Port, last, paths.ConfigPath))
}

func portFree(port int) bool {
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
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
	if awaitHealth(dashboardURL(port), 900*time.Millisecond, "") {
		return true
	}
	pid, err := platform.ReadPID(paths.StateDir)
	if err != nil {
		return false
	}
	self, _ := os.Executable()
	return platform.ProcessRunsExecutable(pid, paths.InstalledEXE, self)
}
