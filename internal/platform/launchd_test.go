package platform

import (
	"slices"
	"testing"
)

func TestLaunchctlPrintMatchesOnlyTheExactPID(t *testing.T) {
	output := "gui/501/local.token-usage = {\n\tactive count = 1\n\tstate = running\n\tprogram = /tmp/token-usage\n\tpid = 21602\n}\n"
	for _, c := range []struct {
		output string
		pid    int
		want   bool
	}{
		{output, 21602, true},
		{output, 2160, false},
		{"\tpid = 216020\n", 21602, false},
		{"gui/501/local.token-usage = {\n\tstate = not running\n}\n", 21602, false},
	} {
		if got := launchctlPrintMatchesPID(c.output, c.pid); got != c.want {
			t.Errorf("pid %d in %q = %v, want %v", c.pid, c.output, got, c.want)
		}
	}
}

func TestFinishedUpdateHelpersSkipsRunningJobsAndOtherLabels(t *testing.T) {
	output := "PID\tStatus\tLabel\n" +
		"-\t0\tlocal.token-usage.update-1700000000000000001\n" +
		"4242\t0\tlocal.token-usage.update-1700000000000000002\n" +
		"501\t0\tlocal.token-usage\n" +
		"-\t0\tcom.example.update-1\n"
	got := finishedUpdateHelpers(output)
	if want := []string{"local.token-usage.update-1700000000000000001"}; !slices.Equal(got, want) {
		t.Fatalf("helpers = %v, want %v", got, want)
	}
}
