package app

import (
	"bytes"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tokenusage/internal/cliui"
	"tokenusage/internal/config"
)

func TestEnsurePortMovesAwayFromAnotherProgram(t *testing.T) {
	// A plain TCP listener stands in for another program: it holds the port
	// but does not answer the health check.
	other, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	taken := other.Addr().(*net.TCPAddr).Port

	dir := t.TempDir()
	paths := config.Paths{StateDir: dir, ConfigPath: filepath.Join(dir, "config.json")}
	cfg := config.Default()
	cfg.Port = taken
	var out bytes.Buffer
	cli := CLI{Stdout: &out, Stderr: &out, locale: cliui.English}
	if err := cli.ensurePort(paths, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Port == taken || !portFree(cfg.Port) {
		t.Fatalf("port = %d, taken = %d", cfg.Port, taken)
	}
	saved, err := config.Load(paths)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Port != cfg.Port {
		t.Fatalf("saved port = %d, want %d", saved.Port, cfg.Port)
	}
	if !bytes.Contains(out.Bytes(), []byte("switched to")) {
		t.Fatalf("no notice printed: %q", out.String())
	}
}

func TestEnsurePortKeepsAFreePort(t *testing.T) {
	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	probe.Close()

	dir := t.TempDir()
	paths := config.Paths{StateDir: dir, ConfigPath: filepath.Join(dir, "config.json")}
	cfg := config.Default()
	cfg.Port = port
	cli := CLI{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, locale: cliui.English}
	if err := cli.ensurePort(paths, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Port != port {
		t.Fatalf("port changed to %d", cfg.Port)
	}
}

func TestLogTailReturnsOnlyNewLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.log")
	writeFile(t, path, "old line\n")
	start := fileSize(path)
	writeFile(t, path, "old line\none\ntwo\nthree\n")
	if got := logTail(path, start, 2); got != "two\nthree" {
		t.Fatalf("logTail = %q", got)
	}
}

// A service that cut its log down at the start still has its last lines shown.
func TestLogTailOfALogCutDownMeanwhile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.log")
	writeFile(t, path, "one\ntwo\n")
	if got := logTail(path, 1000, 1); got != "two" {
		t.Fatalf("logTail = %q", got)
	}
}

// The service's log keeps its last lines, whole, when it has grown too long.
func TestOpenLogCutsALongLog(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TOKEN_USAGE_HOME", dir)
	path := filepath.Join(dir, "daemon.log")
	line := "a line of the log\n"
	for _, long := range []bool{false, true} {
		size := maxLog / 2
		if long {
			size = 2 * maxLog
		}
		writeFile(t, path, strings.Repeat(line, size/len(line))+"last\n")
		before := fileSize(path)
		file, err := openLog()
		if err != nil {
			t.Fatal(err)
		}
		_, err = file.WriteString("new\n")
		if err := errors.Join(err, file.Close()); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(data), line) || !strings.HasSuffix(string(data), line+"last\nnew\n") {
			t.Fatalf("long=%v: %d bytes starting %.30q", long, len(data), data)
		}
		if kept := int64(len(data)) == before+int64(len("new\n")); kept == long || len(data) > maxLog {
			t.Fatalf("long=%v: %d bytes of %d", long, len(data), before)
		}
	}
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}
