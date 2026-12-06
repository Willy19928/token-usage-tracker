package platform

import (
	"strconv"
	"strings"
)

const launchAgentLabel = "local.token-usage"

// The output of launchctl is read on every platform so its parsing can be
// tested anywhere; only macOS runs launchctl.

// launchctlPrintMatchesPID reports whether `launchctl print` of a service
// shows it running as pid.
func launchctlPrintMatchesPID(output string, pid int) bool {
	want := "pid = " + strconv.Itoa(pid)
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == want {
			return true
		}
	}
	return false
}

// finishedUpdateHelpers returns the labels in `launchctl list` output of the
// update helpers that have exited: a loaded job with no process ("-").
func finishedUpdateHelpers(output string) []string {
	var out []string
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "-" && strings.HasPrefix(fields[2], launchAgentLabel+".update-") {
			out = append(out, fields[2])
		}
	}
	return out
}
