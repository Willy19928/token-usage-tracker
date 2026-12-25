package web

import (
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// pageSource returns the named top-level functions and constants of the page.
func pageSource(t *testing.T, names ...string) string {
	t.Helper()
	var source, out strings.Builder
	for _, file := range []string{"app.js", "limits.js", "pricing.js"} {
		data, err := assets.ReadFile("static/" + file)
		if err != nil {
			t.Fatal(err)
		}
		source.WriteString(strings.ReplaceAll(string(data), "\r\n", "\n"))
	}
	for _, name := range names {
		pattern := `(?ms)^(?:(?:async )?function ` + name + `\(.*?^\}$|(?:const|let) ` + name + ` = (?:[^\n]*;$|.*?^\};$))`
		match := regexp.MustCompile(pattern).FindString(source.String())
		if match == "" {
			t.Fatalf("the page has no %s", name)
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
	runPage(t, pageSource(t, "pad2", "dateKey", "dateFromKey", "addDays", "measurementTimezone", "isDateKey", "measuredMinute", "measuredDateKey",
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
	check("windows told in turns", segments([{ t: at(1), resets_at: at(6) }, { t: at(2), resets_at: at(9) }, { t: at(3), resets_at: at(6) }, { t: at(4), resets_at: at(9) }]),
		[[1, at(1), at(2)], [2, at(2), at(9)]]);
	check("a reading after the reset", segments([{ t: at(1), resets_at: at(6) }, { t: at(6, 1), resets_at: at(6) }]), [[1, at(1), at(6)]]);
	check("drifting resets, out of order", segments([{ t: at(4), resets_at: at(8, 1) }, { t: at(3), resets_at: at(8) }]), [[2, at(3), at(8)]]);
	`)
}

// The hour and the day looked at have their own time: the date chosen in the
// filters does not narrow what is asked about them. The other filters do.
func TestPageChosenDateLeavesOtherDaysAlone(t *testing.T) {
	runPage(t, pageSource(t, "pad2", "dateKey", "dateFromKey", "addDays", "monthStart", "monthBounds", "emptyUsage", "usageTotal",
		"filterQuery", "apiURL", "scheduleHourlyContext", "loadDaily", "loadDailySelection")+`
	const asked = [];
	const api = async (url) => { asked.push(url.replace(/^.*\?/, "")); return { points: [] }; };
	const node = { setAttribute() {}, removeAttribute() {}, classList: { add() {} } };
	const $ = () => node, t = (key) => key, escapeHTML = t, i18n = { formatDate: () => "" };
	const renderHourlyContext = () => {}, renderDayDetail = () => {}, renderCalendar = () => {}, chooseDailySelection = () => {}, syncDailyNavigator = () => {};
	let hourlyContextTimer;
	const state = { provider: "codex", requestSerial: { hourlyContext: 0, daily: 0, day: 0 }, filters: { date: "2026-12-20", model: "m" },
		hourlyPointDate: "", monthCursor: dateFromKey("2026-12-01"), selectedDate: "", dailyInitialSelection: true };
	const last = () => Object.fromEntries(new URLSearchParams(asked.at(-1)));
	(async () => {
		scheduleHourlyContext({ start: new Date("2026-12-19T03:00:00Z"), date: "x", usage: { input: 5, output: 1 } }, { immediate: true });
		check("hour", last(), { model: "m", since: "2026-12-19T03:00:00.000Z", until: "2026-12-19T04:00:00.000Z", provider: "codex" });
		await loadDailySelection("2026-12-19");
		check("day", last(), { model: "m", since: "2026-12-19", until: "2026-12-20", provider: "codex" });
		await loadDaily();
		check("month and history", asked.slice(-2).map((query) => new URLSearchParams(query).get("since") + " " + new URLSearchParams(query).get("date")), ["2026-12-01 null", "null null"]);
		check("other views", filterQuery({ since: "2026-12-01", until: "2026-12-31" }), "date=2026-12-20&model=m");
	})();
	`)
}

// The selected range button is the range on screen, and a chosen range whose
// readings cannot be read changes neither.
func TestPageSelectedLimitsRange(t *testing.T) {
	runPage(t, pageSource(t, "markChosen", "chooseLimitsRange", "showLimitsRangeError", "loadLimitsOverview")+`
	const buttons = ["1", "7", "custom"].map((limitsDays) => ({ dataset: { limitsDays }, on: false, setAttribute() {}, classList: { toggle(_, on) { this.owner.on = on; } } }));
	buttons.forEach((button) => { button.classList.owner = button; });
	const nodes = {}, $ = (id) => nodes[id] ||= {}, $$ = () => buttons, state = { limitsCustom: null, limitsRequested: null, requestSerial: { limits: 0 } };
	const t = (key, values) => values?.error || key, escapeHTML = t, toast = () => {}, measurementTimezone = "UTC", LIMIT_PROVIDERS = [], scheduleLimitsRefresh = () => {}, renderLimitsSummary = () => {};
	const drawn = [], renderLimitsChart = (data) => drawn.push(data);
	const api = async (url) => { if (url.includes("since=bad")) throw new Error("offline"); return url.replace(/^.*\?/, ""); };
	const selected = () => buttons.filter((button) => button.on).map((button) => button.dataset.limitsDays);
	(async () => {
		chooseLimitsRange("1");
		await loadLimitsOverview();
		check("a button", [selected(), drawn.at(-1)], [["1"], "days=1"]);
		state.limitsRequested = { since: "bad", until: "2" };
		await loadLimitsOverview({ preserve: true });
		check("a range that failed", [selected(), drawn.length, state.limitsCustom, nodes["#limitsRangeError"]], [["1"], 1, null, { textContent: "offline", hidden: false }]);
		await loadLimitsOverview({ preserve: true });
		check("the next refresh", drawn.at(-1), "days=1");
		state.limitsRequested = { since: "1", until: "2" };
		await loadLimitsOverview({ preserve: true });
		check("a range", [selected(), drawn.at(-1)], [["custom"], "since=1&until=2"]);
	})();
	`)
}

// The filter form keeps a chosen session, which it has no field for.
func TestPageFilterFormKeepsTheSession(t *testing.T) {
	runPage(t, pageSource(t, "FILTER_FIELDS", "applyFiltersFromForm")+`
	const values = { "#filterModel": "new" }, state = { filters: { session_id: "s", model: "old", mode: "fast" } };
	const $ = (id) => ({ value: values[id] || "", reportValidity: () => true }), closeDialog = () => {}, filtersChanged = () => {};
	applyFiltersFromForm();
	check("filters", state.filters, { session_id: "s", model: "new" });
	`)
}

// Names that differ only in case, or in the space around them, are one model.
func TestPagePricingKnowsAModelInAnyCase(t *testing.T) {
	runPage(t, pageSource(t, "modelKey", "autoTargetOf", "manualCardModels")+`
	const state = { pricingProvider: "claude", pricing: { auto_mapped: [{ model: "Relay/Model", target: "model" }] } };
	const $ = () => null, $$ = () => [{ value: " RELAY/model " }];
	check("target", [autoTargetOf("relay/MODEL "), autoTargetOf("other")], ["model", ""]);
	check("manual", [...manualCardModels()], ["relay/model"]);
	`)
}

// A server message is translated whole, whatever the rate it names.
func TestPageTranslatesServerMessages(t *testing.T) {
	data, err := assets.ReadFile("static/i18n.js")
	if err != nil {
		t.Fatal(err)
	}
	runPage(t, `
	globalThis.location = { search: "?lang=en" };
	`+string(data)+`
	const { translateServer } = globalThis.TokenUsageI18n;
	check("a rate", translateServer('模型 "m" 的 cached input 單價: 必須是非負十進位字串'), 'cached input rate for model "m": must be a non-negative decimal string');
	check("a range", translateServer("until: 結束時間必須晚於開始時間"), "until: End time must be after start time");
	check("a time", translateServer('since: 計量時區 Europe/Berlin 中不存在該時間 "2026-03-29T02:30"'), 'since: Time "2026-03-29T02:30" does not exist in accounting timezone Europe/Berlin');
	`)
}

// The update dialog can be used before the service has answered once.
func TestPageUpdatesBeforeTheFirstAnswer(t *testing.T) {
	data, err := assets.ReadFile("static/updates.js")
	if err != nil {
		t.Fatal(err)
	}
	runPage(t, `
	const nodes = {}, posted = [], written = [];
	const $ = (id) => nodes[id] ||= { on: {}, target: {}, value: "", addEventListener(type, handler) { this.on[type] = handler; }, classList: { toggle() {} } };
	const document = { hidden: true, addEventListener() {} }, window = document;
	const api = async () => { throw new Error("offline"); }, send = async (path) => { posted.push(path); throw new Error("offline"); };
	const t = (key) => key, toast = () => {}, openDialog = () => {}, serverText = t, readStorage = () => "", writeStorage = (...entry) => written.push(entry);
	const wait = setTimeout;
	globalThis.setTimeout = () => 0;
	globalThis.navigator = { clipboard: { writeText: (text) => written.push(text) } };
	`+string(data)+`
	wait(async () => {
		$("#autoCheckUpdates").on.change({ target: { checked: true } });
		for (const id of ["checkUpdates", "saveUpdateDirectory", "resetUpdateDirectory", "openUpdateDirectory", "copyUpdateDirectory", "dismissUpdate", "installUpdate"]) await $("#" + id).on.click();
		wait(() => check("asked and written", [posted.length, written], [5, []]), 20);
	}, 20);
	`)
}

// The rates on screen can be saved only once they are the source's own: an
// answer that is late or missing must not turn into an empty list.
func TestPageSavesOnlyLoadedPricing(t *testing.T) {
	runPage(t, pageSource(t, "loadPricing")+`
	const nodes = {}, state = {};
	const $ = (id) => nodes[id] ||= {}, $$ = () => [], markChosen = () => {}, t = (key) => key, escapeHTML = t, renderPricing = () => {}, renderLedgerPricing = () => {};
	const answers = [];
	const api = () => new Promise((resolve, reject) => answers.push({ resolve, reject }));
	const buttons = () => [nodes["#savePricing"].disabled, nodes["#addOverride"].disabled];
	(async () => {
		const first = loadPricing("codex");
		check("loading", buttons(), [true, true]);
		const second = loadPricing("claude");
		answers[0].reject(new Error("late"));
		await first;
		check("the answer for another source", [buttons(), nodes["#pricingOverrideList"].innerHTML.includes("late")], [[true, true], false]);
		answers[1].resolve({});
		await second;
		check("loaded", buttons(), [false, false]);
		const failed = loadPricing("codex");
		answers[2].reject(new Error("offline"));
		await failed;
		check("failed", buttons(), [true, true]);
	})();
	`)
}

// Arrow keys stop at the ends of a chart and go round in a row of tabs.
func TestPageKeyTarget(t *testing.T) {
	runPage(t, pageSource(t, "keyTarget")+`
	const press = (key, current, options) => keyTarget({ key, preventDefault() {} }, current, 4, options);
	check("chart", ["ArrowLeft", "ArrowRight", "Home", "End"].map((key) => press(key, 0)), [0, 1, 0, 3]);
	check("tabs", [press("ArrowLeft", 0, { wrap: true }), press("ArrowRight", 3, { wrap: true })], [3, 0]);
	check("another key", press("Enter", 1) === undefined, true);
	`)
}
