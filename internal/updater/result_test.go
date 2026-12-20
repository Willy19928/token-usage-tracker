package updater

import (
	"os"
	"testing"
	"time"
)

// A saved result describes one attempt. Once the running version or a newer
// release has moved past its target, it must not mask the real status.
func TestStatusIgnoresResultsLeftByEarlierAttempts(t *testing.T) {
	live := os.Getpid()
	for _, tc := range []struct {
		name, latest string
		result       Result
		phase        string
	}{
		{"failed for the version now running", "2.4.1", Result{Phase: "failed", Target: "2.4.1", Error: "x"}, "idle"},
		{"rolled back from an older version", "2.4.1", Result{Phase: "rolled_back", Target: "2.3.0", Error: "x"}, "idle"},
		{"updated to an older version", "2.4.1", Result{Phase: "updated", Target: "2.3.0"}, "idle"},
		{"failed for a superseded release", "2.6.0", Result{Phase: "failed", Target: "2.5.0", Error: "x"}, "idle"},
		{"failed for the newest release", "2.5.0", Result{Phase: "failed", Target: "2.5.0", Error: "x"}, "failed"},
		{"rolled back from the newest release", "2.5.0", Result{Phase: "rolled_back", Target: "2.5.0", Error: "x"}, "rolled_back"},
		{"updated to the running version", "2.4.1", Result{Phase: "updated", Target: "2.4.1"}, "updated"},
		{"helper finishing on the new version", "2.4.1", Result{Phase: "installing", Target: "2.4.1", PID: live, Updated: time.Now()}, "installing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := New(t.TempDir(), "2.4.1", "windows", "amd64", nil)
			m.release = Release{Tag: "v" + tc.latest}
			m.setRelease()
			if err := WriteJSON(ResultPath(m.stateDir), tc.result); err != nil {
				t.Fatal(err)
			}
			s := m.Status()
			if s.Phase != tc.phase {
				t.Fatalf("phase = %q, want %q", s.Phase, tc.phase)
			}
			if tc.phase == "idle" && s.Error != "" {
				t.Fatalf("stale error shown: %q", s.Error)
			}
			// The in-memory phase must not keep a stale result either.
			if again := m.Status(); again.Phase != tc.phase {
				t.Fatalf("second read = %q", again.Phase)
			}
		})
	}
}

// The server hands the install to a separate helper; if that helper never
// takes over, the server's own "installing" must not stay forever.
func TestInstallingFailsWhenTheHelperNeverTakesOver(t *testing.T) {
	m := New(t.TempDir(), "2.4.1", "windows", "amd64", nil)
	m.release = Release{Tag: "v2.5.0"}
	m.setRelease()
	write := func(age time.Duration) {
		t.Helper()
		if err := WriteJSON(ResultPath(m.stateDir), Result{Phase: "installing", Target: "2.5.0", PID: os.Getpid(), Updated: time.Now().Add(-age)}); err != nil {
			t.Fatal(err)
		}
	}
	write(time.Second)
	if s := m.Status(); s.Phase != "installing" {
		t.Fatalf("fresh hand-off = %q", s.Phase)
	}
	write(helperStartTimeout + time.Second)
	if s := m.Status(); s.Phase != "failed" || s.Error == "" {
		t.Fatalf("abandoned hand-off = %+v", s)
	}
}
