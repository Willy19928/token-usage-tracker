package web

import (
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// pageSource returns the named top-level functions and constants of app.js.
func pageSource(t *testing.T, names ...string) string {
	t.Helper()
	data, err := assets.ReadFile("static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	source := strings.ReplaceAll(string(data), "\r\n", "\n")
	var out strings.Builder
	for _, name := range names {
		pattern := `(?ms)^(?:function ` + name + `\(.*?^\}$|(?:const|let) ` + name + ` = (?:[^\n]*;$|.*?^\};$))`
		match := regexp.MustCompile(pattern).FindString(source)
		if match == "" {
			t.Fatalf("app.js has no %s", name)
		}
		out.WriteString(match + "\n")
	}
	return out.String()
}

// runPage runs page code in Node, where each check(name, got, want) compares
// two values. Machines without Node skip it.
func runPage(t *testing.T, script string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	command := exec.Command(node, "-")
	// The browser's own zone must not matter.
	command.Env = append(command.Environ(), "TZ=America/New_York")
	command.Stdin = strings.NewReader(`const check = (name, got, want) => {
		if (JSON.stringify(got) !== JSON.stringify(want)) { console.log(name + ": " + JSON.stringify(got) + ", want " + JSON.stringify(want)); process.exitCode = 1; }
	};
	` + script)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
}

// Days start and end in the measurement time zone, not the browser's.
func TestPageDaysFollowTheMeasurementTimezone(t *testing.T) {
	runPage(t, pageSource(t, "pad2", "dateKey", "dateFromKey", "addDays", "measurementTimezone", "measuredDateKey", "measuredMinute",
		"measuredDayStart", "latestCompleteHour", "normalizeHourlyDate", "hourlyWindow")+`
	const state = {};
	const day = (zone, date, now) => {
		measurementTimezone = zone;
		const w = hourlyWindow(date, new Date(now));
		return [w.date, w.chartStart.toISOString(), w.chartEnd.toISOString(), w.completeHours];
	};
	check("today", day("Asia/Taipei", "2026-11-20", "2026-11-19T18:30:00Z"), ["2026-11-20", "2026-11-19T16:00:00.000Z", "2026-11-19T18:00:00.000Z", 2]);
	check("a past day", day("Asia/Taipei", "2026-11-18", "2026-11-19T18:30:00Z"), ["2026-11-18", "2026-11-17T16:00:00.000Z", "2026-11-18T16:00:00.000Z", 24]);
	check("a half-hour zone", day("Asia/Kolkata", "2026-11-20", "2026-11-19T20:40:00Z"), ["2026-11-20", "2026-11-19T18:30:00.000Z", "2026-11-19T20:30:00.000Z", 2]);
	check("clocks forward", day("Europe/Berlin", "2026-03-29", "2026-04-10T00:00:00Z"), ["2026-03-29", "2026-03-28T23:00:00.000Z", "2026-03-29T22:00:00.000Z", 23]);
	check("clocks back", day("Europe/Berlin", "2026-10-25", "2026-11-10T00:00:00Z"), ["2026-10-25", "2026-10-24T22:00:00.000Z", "2026-10-25T23:00:00.000Z", 25]);
	check("a day without midnight", day("Africa/Cairo", "2026-04-24", "2026-05-10T00:00:00Z"), ["2026-04-24", "2026-04-23T22:00:00.000Z", "2026-04-24T21:00:00.000Z", 23]);
	`)
}

// Readings without a reset time go on as one line only while no other window
// comes between them.
func TestPageLimitSegments(t *testing.T) {
	runPage(t, pageSource(t, "LIMIT_RESET_TOLERANCE_MS", "limitSegments")+`
	const validTime = (value) => Boolean(value);
	const at = (hour, minute = 0) => new Date(Date.UTC(2026, 10, 20, hour, minute)).toISOString();
	const segments = (points) => limitSegments({ points }, Date.parse(at(23))).map((s) => [s.points.length, new Date(s.first).toISOString(), new Date(s.end).toISOString()]);
	check("without a reset", segments([{ t: at(1) }, { t: at(2) }, { t: at(3), resets_at: at(8) }, { t: at(9) }]),
		[[2, at(1), at(3)], [1, at(3), at(8)], [1, at(9), at(23)]]);
	check("drifting resets, out of order", segments([{ t: at(4), resets_at: at(8, 1) }, { t: at(3), resets_at: at(8) }]), [[2, at(3), at(8)]]);
	`)
}
