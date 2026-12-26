package platform

import (
	"bytes"
	"encoding/binary"
	"regexp"
	"strings"
	"unicode/utf16"
)

// The background service is started by a launcher written at install time
// (the Windows login script, the Linux systemd unit). It names the installed
// executable, which is how a running service finds its own installation when
// no install record exists yet.

// vbsProgram is the variable the login script names the executable in.
const vbsProgram = "TOKEN_USAGE_PROGRAM"

var (
	// Versions before 1.2.4 named the executable in the command itself.
	vbsExecutable = regexp.MustCompile(`Chr\(34\) & "((?:[^"]|"")*)" & Chr\(34\) & " daemon"`)
	vbsSetting    = regexp.MustCompile(`shell\.Environment\("Process"\)\("(\w+)"\) = "((?:[^"]|"")*)"`)
)

// vbsLauncher is the token-usage-start.vbs that runs executable for stateDir
// with the given extra settings. It is UTF-16 because Windows reads any other
// script in the system's own code page, which garbles a path outside it. The
// command names the executable by a variable: Run replaces each %NAME% in a
// command, and would in a path that holds one, but not in what it puts there.
func vbsLauncher(executable, stateDir string, environment []string) []byte {
	quoted := func(text string) string { return strings.ReplaceAll(text, `"`, `""`) }
	script := `Set shell = CreateObject("WScript.Shell")` + "\r\n"
	for _, setting := range append([]string{"TOKEN_USAGE_HOME=" + stateDir, vbsProgram + "=" + executable}, environment...) {
		name, value, _ := strings.Cut(setting, "=")
		script += `shell.Environment("Process")("` + name + `") = "` + quoted(value) + `"` + "\r\n"
	}
	script += `shell.Run """%` + vbsProgram + `%"" daemon", 0, False` + "\r\n"
	out := []byte{0xFF, 0xFE}
	for _, unit := range utf16.Encode([]rune(script)) {
		out = binary.LittleEndian.AppendUint16(out, unit)
	}
	return out
}

// parseVBSLauncher returns the executable a token-usage-start.vbs runs and the
// extra settings it gives it. Versions before 1.1.25 wrote it in UTF-8.
func parseVBSLauncher(data []byte) (executable string, environment []string, ok bool) {
	if content, ok := bytes.CutPrefix(data, []byte{0xFF, 0xFE}); ok {
		units := make([]uint16, len(content)/2)
		for index := range units {
			units[index] = binary.LittleEndian.Uint16(content[2*index:])
		}
		data = []byte(string(utf16.Decode(units)))
	}
	unquoted := func(text string) string { return strings.ReplaceAll(text, `""`, `"`) }
	if match := vbsExecutable.FindStringSubmatch(string(data)); match != nil {
		executable = unquoted(match[1])
	}
	for _, setting := range vbsSetting.FindAllStringSubmatch(string(data), -1) {
		switch name, value := setting[1], unquoted(setting[2]); name {
		case "TOKEN_USAGE_HOME":
		case vbsProgram:
			executable = value
		default:
			environment = append(environment, name+"="+value)
		}
	}
	if executable == "" {
		return "", nil, false
	}
	return executable, environment, true
}

// systemdUnit is the token-usage.service unit that runs executable for
// stateDir with the given extra settings.
func systemdUnit(executable, stateDir string, environment []string) string {
	var settings strings.Builder
	for _, setting := range append([]string{"TOKEN_USAGE_HOME=" + stateDir}, environment...) {
		settings.WriteString("Environment=" + systemdQuote(setting) + "\n")
	}
	return `[Unit]
Description=Token Usage local analytics service
After=default.target

[Service]
Type=simple
` + settings.String() + `ExecStart=` + systemdQuote(executable) + ` daemon
Restart=on-failure
RestartSec=5
NoNewPrivileges=true
PrivateTmp=true

[Install]
WantedBy=default.target
`
}

// launcherExecutableSystemd returns the executable of a token-usage.service
// unit whose TOKEN_USAGE_HOME is stateDir.
func launcherExecutableSystemd(content, stateDir string) (string, bool) {
	var executable, home string
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "ExecStart="):
			if value, rest, ok := systemdUnquote(strings.TrimPrefix(line, "ExecStart=")); ok && strings.TrimSpace(rest) == "daemon" {
				executable = value
			}
		case strings.HasPrefix(line, "Environment="):
			if value, _, ok := systemdUnquote(strings.TrimPrefix(line, "Environment=")); ok {
				if name, path, found := strings.Cut(value, "="); found && name == "TOKEN_USAGE_HOME" {
					home = path
				}
			}
		}
	}
	if executable == "" || home != stateDir {
		return "", false
	}
	return executable, true
}

// systemdUnquote reads one double-quoted word as written by systemdQuote and
// returns it with the rest of the line.
func systemdUnquote(text string) (value, rest string, ok bool) {
	if !strings.HasPrefix(text, `"`) {
		return "", "", false
	}
	var out strings.Builder
	for index := 1; index < len(text); index++ {
		switch c := text[index]; {
		case c == '\\' && index+1 < len(text):
			index++
			out.WriteByte(text[index])
		case c == '%' && index+1 < len(text) && text[index+1] == '%':
			index++
			out.WriteByte('%')
		case c == '"':
			return out.String(), text[index+1:], true
		default:
			out.WriteByte(c)
		}
	}
	return "", "", false
}

// systemdQuote writes a word that systemd reads back as exactly path.
func systemdQuote(path string) string {
	escaped := strings.NewReplacer(
		`\`, `\\`,
		`"`, `\"`,
		`%`, `%%`,
	).Replace(path)
	return `"` + escaped + `"`
}
