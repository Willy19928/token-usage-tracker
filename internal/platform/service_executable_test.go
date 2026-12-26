package platform

import (
	"encoding/binary"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestLauncherExecutableVBS(t *testing.T) {
	content := `Set shell = CreateObject("WScript.Shell")` + "\r\n" +
		`shell.Environment("Process")("TOKEN_USAGE_HOME") = "C:\Users\A\AppData\Local\token-usage"` + "\r\n" +
		`shell.Run Chr(34) & "C:\Users\A ""B""\AppData\Local\Programs\token-usage\token-usage.exe" & Chr(34) & " daemon", 0, False` + "\r\n"
	got, environment, ok := parseVBSLauncher([]byte(content))
	if want := `C:\Users\A "B"\AppData\Local\Programs\token-usage\token-usage.exe`; !ok || got != want || environment != nil {
		t.Fatalf("got %q %v %v, want %q", got, environment, ok, want)
	}
	// The current form is UTF-16, for paths outside the system code page.
	executable := `C:\Users\測試 é "B"\token-usage.exe`
	settings := []string{`CODEX_HOME=D:\測試 "é"\codex`, "TOKEN_USAGE_TIMEZONE=Asia/Taipei"}
	if got, environment, ok := parseVBSLauncher(vbsLauncher(executable, `C:\Users\測試 é`, settings)); !ok || got != executable || !slices.Equal(environment, settings) {
		t.Fatalf("got %q %q %v, want %q %q", got, environment, ok, executable, settings)
	}
	// Versions 1.1.25 to 1.2.3 wrote UTF-16 with the path in the command.
	earlier := []byte{0xFF, 0xFE}
	for _, unit := range utf16.Encode([]rune(content)) {
		earlier = binary.LittleEndian.AppendUint16(earlier, unit)
	}
	if again, environment, ok := parseVBSLauncher(earlier); !ok || again != got || environment != nil {
		t.Fatalf("got %q %q %v, want %q", again, environment, ok, got)
	}
	if _, _, ok := parseVBSLauncher([]byte(`shell.Run "other.exe"`)); ok {
		t.Fatal("parsed a launcher that does not start the service")
	}
}

func TestLauncherExecutableSystemd(t *testing.T) {
	state := "/home/a/.local/share/token-usage"
	unit := "[Service]\nType=simple\nEnvironment=" + systemdQuote("TOKEN_USAGE_HOME="+state) +
		"\nExecStart=" + systemdQuote("/home/a/.local/bin/token-usage") + " daemon\n"
	got, ok := launcherExecutableSystemd(unit, state)
	if !ok || got != "/home/a/.local/bin/token-usage" {
		t.Fatalf("got %q %v", got, ok)
	}
	weird := `/home/a/my "bin" 100%\x/token-usage`
	unit = "Environment=" + systemdQuote("TOKEN_USAGE_HOME="+state) + "\nExecStart=" + systemdQuote(weird) + " daemon\n"
	if got, ok := launcherExecutableSystemd(unit, state); !ok || got != weird {
		t.Fatalf("escaped path: got %q %v", got, ok)
	}
	if _, ok := launcherExecutableSystemd(unit, "/other/state"); ok {
		t.Fatal("accepted a unit for another service folder")
	}
}

// The service starts without the installing shell, so its unit carries the
// settings the shell had.
func TestSystemdUnitCarriesTheSettings(t *testing.T) {
	t.Setenv("CODEX_HOME", `/home/a/my "codex" 100%`)
	t.Setenv("TOKEN_USAGE_TIMEZONE", "Asia/Taipei")
	t.Setenv("CLAUDE_CONFIG_DIR", "/home/a/claude,/home/b/claude")
	t.Setenv("LIMITS_TRACKER_DATA", "/home/a/limits")
	t.Setenv("TZ", "")
	unit := systemdUnit("/home/a/bin/token-usage", "/home/a/state", serviceEnvironment())
	for _, line := range []string{
		`Environment="CODEX_HOME=/home/a/my \"codex\" 100%%"` + "\n",
		`Environment="TOKEN_USAGE_TIMEZONE=Asia/Taipei"` + "\n",
		`Environment="CLAUDE_CONFIG_DIR=/home/a/claude,/home/b/claude"` + "\n",
		`Environment="LIMITS_TRACKER_DATA=/home/a/limits"` + "\n",
	} {
		if !strings.Contains(unit, line) {
			t.Errorf("unit lacks %s:\n%s", line, unit)
		}
	}
	if strings.Contains(unit, `"TZ=`) {
		t.Errorf("unit sets an empty TZ:\n%s", unit)
	}
	if got, ok := launcherExecutableSystemd(unit, "/home/a/state"); !ok || got != "/home/a/bin/token-usage" {
		t.Errorf("executable read back = %q, %v", got, ok)
	}
}
