package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"tokenusage/internal/config"
	"tokenusage/internal/platform"
	"tokenusage/internal/usage"
)

// activityProbeInterval is how often the Codex files are looked at for new
// usage between the scheduled scans.
const activityProbeInterval = 30 * time.Second

func (c CLI) serve(args []string, daemon bool) (err error) {
	if err := c.flags("serve").Parse(args); err != nil {
		return err
	}
	if daemon {
		platform.HideConsole()
		// The service has no console, so its log is the only place where a
		// failure to start (for example a port it cannot use) can be read.
		if file, logErr := openLog(); logErr == nil {
			defer file.Close()
			log.SetOutput(file)
		}
		defer func() {
			if err != nil {
				log.Printf("service stopped: %v", err)
			}
		}()
	}
	paths, err := config.ResolvePaths()
	if err != nil {
		return err
	}
	cfg, err := config.Load(paths)
	if err != nil {
		return err
	}
	// A service that runs has the databases, which are not to be opened, and
	// perhaps upgraded, beside it.
	url := dashboardURL(cfg.Port)
	if _, running := health(url); running {
		if daemon {
			return nil
		}
		return errors.New(c.tr("serve.already", url))
	}
	state, err := openStateIn(paths, cfg)
	if err != nil {
		return err
	}
	defer state.Close()
	listener, err := state.server.Listen()
	if err != nil {
		return err
	}
	defer listener.Close()
	if daemon {
		if self, selfErr := os.Executable(); selfErr == nil {
			if syncErr := platform.SyncInstallation(self, paths.StateDir, Version); syncErr != nil {
				log.Printf("sync installation: %v", syncErr)
			}
		}
	}
	removePID, err := platform.WritePID(paths.StateDir)
	if err != nil {
		return err
	}
	defer removePID()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	platform.OnStopRequest(cancel)
	updates := newUpdater(paths)
	state.server.Updates = updates
	if daemon {
		go updates.RemoveLegacyDownloads()
		go platform.RemoveFinishedUpdateHelpers()
	}
	go updates.Run(ctx)
	// These write to the databases, and a login that Claude renewed is saved
	// before the program ends.
	ended := runUntil(ctx, stopWait, state.server.Limits.Run, state.keepLedgersScanned, state.keepCodexScanned)
	if !daemon {
		fmt.Fprint(c.Stdout, c.tr("serve.running", url))
	}
	err = state.server.Run(ctx, listener)
	cancel()
	<-ended
	return err
}

// stopWait is how long the program goes on with what it is at once told to
// stop: a request to Claude can take 20 seconds.
const stopWait = 22 * time.Second

// runUntil runs tasks until ctx ends. The channel it returns closes when they
// have all ended after that, or wait has passed.
func runUntil(ctx context.Context, wait time.Duration, tasks ...func(context.Context)) <-chan struct{} {
	var running sync.WaitGroup
	for _, task := range tasks {
		running.Go(func() { task(ctx) })
	}
	done, ended := make(chan struct{}), make(chan struct{})
	go func() { running.Wait(); close(done) }()
	context.AfterFunc(ctx, func() {
		defer close(ended)
		select {
		case <-done:
		case <-time.After(wait):
			log.Printf("stopped before all tasks had ended")
		}
	})
	return ended
}

// keepLedgersScanned imports Claude Code and Antigravity usage at start and
// then every scan interval.
func (s *runtimeState) keepLedgersScanned(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.ScanInterval())
	defer ticker.Stop()
	for {
		if err := s.server.ScanLedgers(ctx); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("ledger scan: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// keepCodexScanned imports Codex usage at start, soon after the Codex files
// change, and every scan interval in case a change was missed.
func (s *runtimeState) keepCodexScanned(ctx context.Context) {
	activity := time.NewTicker(activityProbeInterval)
	defer activity.Stop()
	fallback := time.NewTicker(s.cfg.ScanInterval())
	defer fallback.Stop()

	probe := &usage.ActivityProbe{}
	changed := func() (bool, error) {
		homes, err := s.server.Homes()
		if err != nil {
			return false, err
		}
		return probe.Changed(ctx, homes)
	}
	// What the first scan reads is the state later changes are measured from.
	_, _ = changed()
	for reason := "initial"; ; {
		if reason != "" {
			result, err := s.scanCodex(ctx, false)
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					log.Printf("%s scan: %v", reason, err)
				}
			} else if reason == "initial" || result.Warnings > 0 {
				log.Printf("%s scan: files=%d inserted=%d warnings=%d elapsed_ms=%d",
					reason, result.Files, result.EventsInserted, result.Warnings, result.ElapsedMillis)
			}
		}
		reason = ""
		select {
		case <-ctx.Done():
			return
		case <-fallback.C:
			reason = "fallback"
		case <-activity.C:
			if changed, err := changed(); err != nil {
				if !errors.Is(err, context.Canceled) {
					log.Printf("activity probe: %v", err)
				}
			} else if changed {
				reason = "activity"
			}
		}
	}
}

func logPath(paths config.Paths) string { return filepath.Join(paths.StateDir, "daemon.log") }

// The service's log is cut down to its last keptLog bytes when it is longer
// than maxLog as the service starts.
const (
	maxLog  = 1 << 20
	keptLog = 256 << 10
)

func openLog() (*os.File, error) {
	paths, err := config.ResolvePaths()
	if err != nil {
		return nil, err
	}
	if err := config.EnsurePrivateDir(paths.StateDir); err != nil {
		return nil, err
	}
	path := logPath(paths)
	if size := fileSize(path); size > maxLog {
		if tail := readFrom(path, size-keptLog); len(tail) > 0 {
			_, whole, _ := bytes.Cut(tail, []byte("\n"))
			_ = os.WriteFile(path, whole, 0o600)
		}
	}
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// readFrom returns what path holds after offset, at most keptLog bytes.
func readFrom(path string, offset int64) []byte {
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(file, keptLog))
	if err != nil {
		return nil
	}
	return data
}

// logTail returns the last lines written to path since it was offset long.
func logTail(path string, offset int64, lines int) string {
	if fileSize(path) < offset {
		offset = 0 // cut down when the service started
	}
	all := strings.Split(strings.TrimSpace(string(readFrom(path, offset))), "\n")
	return strings.TrimSpace(strings.Join(all[max(0, len(all)-lines):], "\n"))
}
