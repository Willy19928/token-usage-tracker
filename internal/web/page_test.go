package web

import (
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"

	"tokenusage/internal/model"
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
	check("drifting resets, out of order", segments([{ t: at(4), resets_at: at(8, 1) }, { t: at(3), resets_at: at(8) }]), [[2, at(3), at(8, 1)]]);
	check("a peak at its own reset", segments([{ t: at(3), resets_at: at(8) }, { t: at(8, 1), resets_at: at(8, 1) }, { t: at(9), resets_at: at(14) }]),
		[[2, at(3), at(8, 1)], [1, at(9), at(14)]]);
	check("a reading after the next window began", segments([{ t: at(3), resets_at: at(8) }, { t: at(7), resets_at: at(12) }, { t: at(8), resets_at: at(8) }]),
		[[1, at(3), at(7)], [1, at(7), at(12)]]);
	`)
}

// An account looks the same in every chart, whatever else is shown.
func TestPageLimitAccountsKeepTheirLook(t *testing.T) {
	runPage(t, pageSource(t, "limitAccountIndex")+`
	const isUnknownAccount = (id) => !id;
	const all = [["codex", ""], ["codex", "a"], ["codex", "b"], ["claude", "c"], ["codex", "b"]].map(([provider, account]) => ({ provider, account }));
	check("places", all.map((item) => limitAccountIndex(item, all)), [2, 0, 1, 0, 1]);
	`)
}

// The limits of one account are told apart, in the color of the account.
func TestPageLimitsOfAnAccountLookDifferent(t *testing.T) {
	runPage(t, pageSource(t, "limitAccountIndex", "limitSeriesId", "drawLimitChart")+pageParts+`
	const isUnknownAccount = (id) => !id, limitSegments = () => [], limitSeriesName = limitSeriesId, limitPercentValue = Number, limitPercent = String, measurementTimezone = "UTC";
	const i18n = { formatNumber: String, formatDate: String, formatDateTime: String }, state = { limitsHiddenSeries: new Set() };
	const series = [["a", "gemini"], ["a", "other"], ["b", "gemini"]].map(([account, key]) => ({ provider: "antigravity", account, key }));
	const legend = {};
	$(".limits-plot").addEventListener = () => {};
	drawLimitChart({}, legend, series, 0, 864e5, { series }, () => {});
	const looks = [...legend.innerHTML.matchAll(/class="limits-line ([^"]*)"[^>]*?(?:stroke-dasharray="([^"]*)")?>/g)].map((match) => [match[1], match[2] || ""]);
	check("looks", looks, [["antigravity", ""], ["antigravity", "6 4"], ["antigravity shade-1", "6 4"]]);
	`)
}

// A limit that is not running yet has no reset time to tell.
func TestPageLimitResetText(t *testing.T) {
	runPage(t, pageSource(t, "validTime", "limitResetText")+`
	const t = (key, values) => values ? key + " " + values.time : key, limitTime = (value) => value;
	check("reset", ["2026-11-20T00:00:00Z", "0001-01-01T00:00:00Z", undefined].map(limitResetText),
		["limits.resetsAt 2026-11-20T00:00:00Z", "limits.notStarted", "limits.notStarted"]);
	`)
}

// The hour and the day looked at have their own time: the date chosen in the
// filters does not narrow what is asked about them. The other filters do.
func TestPageChosenDateLeavesOtherDaysAlone(t *testing.T) {
	runPage(t, pageSource(t, "pad2", "dateKey", "dateFromKey", "addDays", "monthStart", "monthBounds", "emptyUsage", "usageTotal",
		"filterQuery", "apiURL", "scheduleHourlyContext", "showMessage", "keepShown", "loadDaily", "loadDailySelection")+`
	const asked = [];
	const api = async (url) => { asked.push(url.replace(/^.*\?/, "")); return { points: [] }; };
	const node = { setAttribute() {}, removeAttribute() {}, classList: { add() {} } };
	const $ = () => node, t = (key) => key, escapeHTML = t, i18n = { formatDate: () => "" };
	const renderHourlyContext = () => {}, renderDayDetail = () => {}, renderCalendar = () => {}, chooseDailySelection = () => {}, syncDailyNavigator = () => {};
	let hourlyContextTimer;
	const state = { provider: "codex", requestSerial: { hourlyContext: 0, daily: 0, day: 0 }, filters: { date: "2026-12-20", model: "m" },
		shown: {}, hourlyPointDate: "", monthCursor: dateFromKey("2026-12-01"), selectedDate: "", dailyInitialSelection: true };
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
	const state = { pricingProvider: "claude", pricing: { auto_mapped: [{ model: "Relay/Model", target: "model" }], model_keys: { "relay/model-20261001": "relay/model" } } };
	const $ = () => null, $$ = () => [{ value: " RELAY/model " }, { value: "Relay/Model-20261001" }];
	check("target", [autoTargetOf("relay/MODEL "), autoTargetOf("relay/model-20261001"), autoTargetOf("other")], ["model", "model", ""]);
	check("manual", [...manualCardModels()], ["relay/model"]);
	`)
}

// Only a card the user asks for takes the focus; every card says what is wrong
// with its rate by what its source allows.
func TestPagePricingCards(t *testing.T) {
	runPage(t, pageSource(t, "modelKey", "autoTargetOf", "renderLedgerPricing", "appendLedgerOverrideCard", "collectLedgerOverrides", "collectPricingOverrides", "CODEX_RATES")+`
	let focused = 0;
	const node = () => ({ nodes: {}, on: {}, children: [], dataset: {}, value: "", classList: { toggle() {} },
		addEventListener(type, handler) { this.on[type] = handler; }, appendChild(child) { this.children.push(child); }, focus() { focused++; } });
	const page = node(), document = { createElement: node };
	const $ = (id, root = page) => id === ".empty-state" ? null : root.nodes[id] ||= node(), $$ = (_, list) => list.children;
	const t = (key, values) => values?.places ? key + " " + values.places : key, escapeHTML = String, reasonText = t, fullToken = String, i18n = { formatNumber: String }, renderLedgerCatalog = () => {}, renderAutoMap = () => {};
	const state = { pricingProvider: "claude" };
	const cards = $("#pricingOverrideList").children;
	const fails = (collect) => { try { collect(); } catch (error) { return error.message; } };
	renderLedgerPricing(state.pricing = { unpriced_models: [{ model: "other", reason_kind: "unverified_rate" }], overrides: [{ model: "a" }, { model: "a" }] });
	check("opening the dialog", [cards.length, focused], [3, 0]);
	$("button", cards[0]).on.click();
	check("setting a rate", [cards.length, focused], [4, 1]);
	const fill = (card, value) => {
		for (const id of ["[data-field=model]", "[data-field=valid_from]", ...["input", "cache_read", "cache_write", "output", "cache_write_1h"].map((name) => "[data-rate=" + name + "]"),
			...CODEX_RATES.map(([name]) => "[data-rate=" + name + "_usd_per_million]")]) $(id, card).value = value;
		$("[data-rate-mode]", card).value = "custom";
	};
	cards.splice(0, 3);
	fill(cards[0], "0.0001");
	check("four places", [fails(collectLedgerOverrides), fails(collectPricingOverrides)], [null, "pricing.rateInvalid 3"]);
	fill(cards[0], "0.00001");
	check("five places", fails(collectLedgerOverrides), "pricing.rateInvalid 4");
	`)
}

// A model without a price is saved as such only when the user asked for it, by
// adding it, not by looking at the other ways to price it.
func TestPageSavesTheUnpricedModelsChosen(t *testing.T) {
	runPage(t, pageSource(t, "modelKey", "autoTargetOf", "appendOverrideCard", "collectPricingOverrides", "CODEX_RATES")+`
	const node = () => ({ nodes: {}, on: {}, children: [], dataset: {}, value: "", classList: { toggle() {} },
		addEventListener(type, handler) { this.on[type] = handler; }, appendChild(child) { this.children.push(child); }, focus() { focused.push(this); } });
	const page = node(), document = { createElement: node }, focused = [], said = [], toast = (text) => said.push(text);
	const $ = (id, root = page) => id === ".empty-state" ? null : root.nodes[id] ||= node(), $$ = (_, list) => list.children;
	const t = (key) => key, escapeHTML = String, fullToken = String, renderAutoMap = () => {}, state = { pricing: {} };
	const cards = $("#pricingOverrideList").children, mode = (i) => $("[data-rate-mode]", cards[i]);
	const choose = (i, value) => { mode(i).value = value; mode(i).on.change(); };
	const add = (...card) => { appendOverrideCard(...card); mode(cards.length - 1).value = "unpriced"; };
	add("seen", undefined, 5);
	add("relay/Added", { unpriced: true });
	add("had", { unpriced: true }, 5);
	add("looked", undefined, 5);
	add("codex-auto-review", { unpriced: true });
	choose(3, "alias");
	appendOverrideCard("looked", { unpriced: true }); // as adding it does
	choose(3, "unpriced");
	const saved = { "relay/added": { unpriced: true }, had: { unpriced: true } };
	check("saved", [collectPricingOverrides(), said.splice(0), focused.splice(0).length], [saved, ["pricing.duplicate"], 1]);
	appendOverrideCard("Seen", { unpriced: true });
	check("added", [collectPricingOverrides(), said.length, focused.pop() === mode(0), cards.length], [{ seen: { unpriced: true }, ...saved }, 0, true, 5]);
	choose(0, "custom");
	choose(0, "unpriced");
	appendOverrideCard("seen", { unpriced: true });
	check("added twice", [collectPricingOverrides(), said], [{ seen: { unpriced: true }, ...saved }, ["pricing.duplicate"]]);
	`)
}

// A range asked for on the overview is neither shown nor asked for again after
// leaving it, and the form starts from the range on screen.
func TestPageLeavingTheOverviewDropsTheRangeAskedFor(t *testing.T) {
	runPage(t, pageSource(t, "markChosen", "openLimitsRange", "chooseLimitsRange", "leaveLimitsOverview", "showLimitsRangeError", "loadLimitsOverview")+`
	const nodes = {}, $ = (id) => nodes[id] ||= { focus() {} }, $$ = () => [], t = (key, values) => values?.error || key, escapeHTML = t;
	const said = [], loadFailed = (message) => said.push(message);
	const state = { limitsDays: "7", limitsCustom: { since: "3", until: "4" }, limitsRequested: null, requestSerial: { limits: 0 } };
	const measurementTimezone = "UTC", LIMIT_PROVIDERS = [], scheduleLimitsRefresh = () => {}, renderLimitsSummary = () => {}, measuredMinute = (date) => Math.round((Date.now() - date) / 86400_000);
	const drawn = [], renderLimitsChart = (data) => drawn.push(data);
	let answer;
	const api = (url) => new Promise((resolve, reject) => { answer = (error) => error ? reject(error) : resolve(url.replace(/^.*\?/, "")); });
	const form = () => [nodes["#limitsRangeForm"].hidden, nodes["#limitsRangeStart"].value, nodes["#limitsRangeEnd"].value];
	(async () => {
		openLimitsRange();
		check("the form over the last week", form(), [false, 7, 0]);
		state.limitsRequested = { since: "1", until: "2" };
		showLimitsRangeError("wrong");
		const left = loadLimitsOverview({ preserve: true });
		leaveLimitsOverview();
		answer();
		await left;
		check("left", [drawn, state.limitsDays, state.limitsCustom, state.limitsRequested, form()[0], nodes["#limitsRangeError"].hidden], [[], "7", { since: "3", until: "4" }, null, true, true]);
		const plain = loadLimitsOverview({ preserve: true });
		leaveLimitsOverview();
		answer();
		await plain;
		check("left while the range on screen was read again", drawn, []);
		const back = loadLimitsOverview({ preserve: true });
		check("shown again before anything was", nodes["#limitsChart"].innerHTML.includes("common.loading"), true);
		answer(new Error("offline"));
		await back;
		check("a failure with nothing on screen", [nodes["#limitsChart"].innerHTML.includes("offline"), said], [true, ["offline"]]);
		const again = loadLimitsOverview({ preserve: true });
		answer();
		await again;
		nodes["#limitsChart"].innerHTML = "chart";
		const refreshed = loadLimitsOverview({ preserve: true });
		answer(new Error("offline"));
		await refreshed;
		check("a failure keeps what is on screen", [drawn, nodes["#limitsChart"].innerHTML, said.length], [["days=7"], "chart", 1]);
		chooseLimitsRange("custom");
		openLimitsRange();
		check("the form over a custom range", form(), [false, "3", "4"]);
	})();
	`)
}

// A view that is left drops the answers it waits for, and asks again when it
// is shown again. The others' are left alone.
func TestPageLeavingAViewDropsItsAnswers(t *testing.T) {
	runPage(t, pageSource(t, "VIEW_REQUESTS", "VIEW_BUSY", "leaveView", "leaveLimitsOverview", "showLimitsRangeError", "switchView")+`
	const nodes = {}, node = () => ({ hidden: true, busy: true, updating: true, removeAttribute() { this.busy = false; }, classList: { add() {}, remove(name) { if (name === "is-updating") this.owner.updating = false; } } });
	const $ = (id) => { if (!nodes[id]) (nodes[id] = node()).classList.owner = nodes[id]; return nodes[id]; }, $$ = () => [], markChosen = () => {}, syncCustomRangeControls = () => {};
	const loaded = [], loadCurrentView = (options) => loaded.push([state.view, options.preserve]);
	const document = { documentElement: { dataset: {} } }, history = { replaceState() {} }, requestAnimationFrame = () => {}, reducedMotion = () => true;
	const limitsRefreshTimer = null, hourlyContextTimer = null;
	const names = ["overview", "hourly", "hourlyContext", "daily", "day", "breakdown", "sessions", "limits"];
	const state = { view: "overview", customRangeLoading: true, limitsRequested: null, requestSerial: Object.fromEntries(names.map((name) => [name, 0])) };
	const waiting = () => Object.keys(nodes).filter((id) => /^[.#]/.test(id) && (nodes[id].busy || nodes[id].updating) && !id.startsWith("#limits"));
	const dropped = (next) => {
		const before = { ...state.requestSerial };
		switchView(next);
		return names.filter((name) => state.requestSerial[name] !== before[name]);
	};
	check("overview", dropped("daily"), ["overview", "hourly", "hourlyContext"]);
	check("daily", dropped("details"), ["daily", "day"]);
	check("details", dropped("limits"), ["breakdown", "sessions"]);
	check("the view on screen", dropped("limits"), []);
	check("limits", dropped("overview"), ["limits"]);
	check("asked again", loaded, [["daily", true], ["details", true], ["limits", true], ["overview", true]]);
	check("nothing left waiting", [waiting(), state.customRangeLoading], [[], false]);
	`)
}

// The filters offer the models of the source on screen, not of the one that
// was there when they were asked for.
func TestPageFilterOptionsAreTheSourcesOwn(t *testing.T) {
	runPage(t, pageSource(t, "loadFilterOptions")+`
	const state = { provider: "codex", filterOptions: null, requestSerial: { filters: 0 } }, answers = [], said = [];
	let shown = 0;
	const renderFilterOptions = () => { shown++; }, t = (key, values) => values.error, toast = (text) => said.push(text);
	const api = (url) => new Promise((resolve, reject) => answers.push({ url, resolve, reject }));
	(async () => {
		const late = loadFilterOptions(), failed = loadFilterOptions();
		state.provider = "claude";
		const own = loadFilterOptions();
		answers[2].resolve("claude's");
		await own;
		answers[0].resolve("codex's");
		answers[1].reject(new Error("offline"));
		await Promise.all([late, failed]);
		check("the source's own", [state.filterOptions, shown, said, answers[2].url], ["claude's", 1, [], "/api/v1/dimensions?provider=claude"]);
		state.provider = "codex";
		const early = loadFilterOptions({ force: true });
		state.provider = "claude";
		state.provider = "codex";
		const newest = loadFilterOptions({ force: true });
		answers[4].resolve("codex's, new");
		await newest;
		answers[3].resolve("codex's, old");
		await early;
		check("back to a source", [state.filterOptions, shown], ["codex's, new", 2]);
	})();
	`)
}

// Changing the range of the limits takes away what was wrong with it.
func TestPageLimitsRangeErrorGoesWithTheRange(t *testing.T) {
	runPage(t, pageSource(t, "setupLimits", "showLimitsRangeError")+`
	const nodes = {}, $ = (id) => nodes[id] ||= { on: {}, value: "", focus() {}, reportValidity: () => true, addEventListener(type, handler) { this.on[type] = handler; } }, $$ = () => [];
	const t = (key) => key, measuredMinute = () => "9", loaded = [], loadLimits = () => loaded.push(state.limitsRequested), state = {};
	setupLimits();
	const error = () => [nodes["#limitsRangeError"].textContent, nodes["#limitsRangeError"].hidden];
	const submit = (since, until) => {
		$("#limitsRangeStart").value = since;
		$("#limitsRangeEnd").value = until;
		$("#limitsRangeForm").on.submit({ preventDefault() {} });
	};
	submit("5", "3");
	check("out of order", error(), ["range.orderError", false]);
	$("#limitsRangeForm").on.input();
	check("typed", error(), ["", true]);
	submit("5", "3");
	$("#limitsRangeNow").on.click();
	check("now", [error(), nodes["#limitsRangeEnd"].value, loaded], [["", true], "9", []]);
	submit("5", "9");
	check("asked for", [error(), loaded], [["", true], [{ since: "5", until: "9" }]]);
	`)
}

// A limit that has not been used has no reset to count down to.
func TestPageUnusedLimitHasNoReset(t *testing.T) {
	runPage(t, pageSource(t, "limitPercentValue", "limitResetText", "limitWindowState")+`
	const validTime = (value) => Boolean(value), t = (key) => key, limitTime = t, limitDuration = t, now = new Date().toISOString();
	const shown = (window) => { const s = limitWindowState({ last_seen: now, ...window }); return [s.last, s.resetText, s.countdown, s.stale]; };
	check("unused", shown({ last_percent: 0, max_percent: 0 }), [0, "limits.notStarted", "", false]);
	check("running", shown({ last_percent: 5, max_percent: 5, resets_at: new Date(Date.now() + 3600_000).toISOString() }), [5, "limits.resetsAt", "limits.countdown", false]);
	check("over", shown({ last_percent: 5, max_percent: 5, resets_at: new Date(Date.now() - 1000).toISOString() }), [5, "limits.resetsAt", "limits.resetDue", false]);
	`)
}

// Every confidence a request can have has a name in both languages and can be
// chosen in the filters.
func TestPageNamesEveryConfidence(t *testing.T) {
	names, err := assets.ReadFile("static/i18n.js")
	if err != nil {
		t.Fatal(err)
	}
	page, err := assets.ReadFile("static/index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, confidence := range []string{model.ConfidenceExact, model.ConfidenceGapFallback, model.ConfidenceEstimated} {
		if strings.Count(string(names), `"confidence.`+confidence+`":`) != 2 || !strings.Contains(string(page), `<option value="`+confidence+`" data-i18n="confidence.`+confidence+`">`) {
			t.Errorf("%s has no name or no filter", confidence)
		}
	}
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
	check("a step of an update", translateServer("保留先前更新的備份: 複製更新檔: x"), "Keeping the backup of an earlier update: Copying the update file: x");
	check("too many places", translateServer("m 的單價必須是 0 到 1,000,000 之間、最多四位小數的數字"), "Rates for m must be numbers from 0 to 1,000,000 with at most four decimal places");
	check("a time", translateServer('since: 計量時區 Europe/Berlin 中不存在該時間 "2026-03-29T02:30"'), 'since: Time "2026-03-29T02:30" does not exist in accounting timezone Europe/Berlin');
	`)
}

// A check that failed does not say that the version is the latest.
func TestPageUpdateCheckThatFailed(t *testing.T) {
	data, err := assets.ReadFile("static/updates.js")
	if err != nil {
		t.Fatal(err)
	}
	runPage(t, `
	const nodes = {}, $ = (id) => nodes[id] ||= { on: {}, addEventListener(type, handler) { this.on[type] = handler; }, classList: { toggle(name, on) { nodes[id][name] = on; } } };
	const document = { hidden: true, addEventListener() {} }, handlers = {}, window = { addEventListener: (type, handler) => { handlers[type] = handler; } };
	const t = (key) => key, toast = t, openDialog = t, serverText = t, readStorage = () => "", writeStorage = t;
	let answer = { current_version: "1.0.0", latest_version: "1.0.0" };
	const api = async () => answer, wait = setTimeout;
	globalThis.setTimeout = () => 0;
	`+string(data)+`
	wait(async () => {
		const says = async (next) => { answer = { current_version: "1.0.0", ...next }; $("#updateButton").on.click(); await new Promise((done) => wait(done, 5)); return nodes["#updateStatus"].textContent; };
		check("latest", await says({ latest_version: "1.0.0" }), "update.latestAlready");
		check("failed", await says({ latest_version: "1.0.0", error: "offline" }), "update.checkFailed");
		check("failed the first time", await says({ error: "offline" }), "update.checkFailed");
		check("failed after an update", await says({ phase: "updated", error: "offline" }), "update.checkFailed");
		check("known to be there", await says({ latest_version: "2.0.0", available: true, error: "offline" }), "update.available");
		check("what was wrong", [$("#updateError").textContent, $("#updateError").hidden], ["offline", false]);
		for (const phase of ["failed", "rolled_back"]) {
			check("with a backup", await says({ phase, backup: true }), "update." + phase + " update.backup");
			check("without one", await says({ phase }), "update." + phase);
		}
		check("a new version with a backup", await says({ phase: "idle", latest_version: "2.0.0", available: true, backup: true, error: "offline" }), "update.available update.backup");
		answer = null; // The service stopped.
		$("#updateButton").on.click();
		await new Promise((done) => wait(done, 5));
		handlers["token-usage-locale-change"]();
		check("in another language", nodes["#updateStatus"].textContent, "update.unavailable");
		check("once it stopped", $("#updateError").hidden, true);
	}, 5);
	`)
}

// Both languages have the same texts with the same values in them, and every
// text of the page itself is one of them.
func TestPageTextsAreInBothLanguages(t *testing.T) {
	names, err := assets.ReadFile("static/i18n.js")
	if err != nil {
		t.Fatal(err)
	}
	page, err := assets.ReadFile("static/index.html")
	if err != nil {
		t.Fatal(err)
	}
	zh, en, found := strings.Cut(string(names), "\n    en: {")
	if !found {
		t.Fatal("the English texts are not where they were")
	}
	texts := func(source string) map[string]string {
		out := map[string]string{}
		for _, match := range regexp.MustCompile(`(?m)^      "([^"]+)": "(.*)",?\r?$`).FindAllStringSubmatch(source, -1) {
			if _, twice := out[match[1]]; twice {
				t.Errorf("%s is there twice", match[1])
			}
			out[match[1]] = match[2]
		}
		return out
	}
	values := func(text string) []string {
		var out []string
		for _, match := range regexp.MustCompile(`\{(\w+)[|}]`).FindAllStringSubmatch(text, -1) {
			out = append(out, match[1])
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	chinese, english := texts(zh), texts(en)
	for key, text := range chinese {
		if other, ok := english[key]; !ok || !slices.Equal(values(text), values(other)) {
			t.Errorf("%s: %q, in English %q", key, text, other)
		}
	}
	if len(chinese) < 300 || len(chinese) != len(english) {
		t.Errorf("%d Chinese and %d English texts", len(chinese), len(english))
	}
	for _, match := range regexp.MustCompile(`data-i18n(?:-[a-z-]+)?="([^"]+)"`).FindAllStringSubmatch(string(page), -1) {
		if chinese[match[1]] == "" {
			t.Errorf("the page names %s, which has no text", match[1])
		}
	}
	for _, tag := range regexp.MustCompile(`<[a-z][^>]*>`).FindAllString(string(page), -1) {
		for _, attribute := range []string{"aria-label", "title", "placeholder"} {
			if strings.Contains(tag, " "+attribute+`="`) && !strings.Contains(tag, "data-i18n-"+attribute+`="`) {
				t.Errorf("%s is not translated: %s", attribute, tag)
			}
		}
	}
	runPage(t, `
	globalThis.location = { search: "?lang=en" };
	`+string(names)+`
	const { t } = globalThis.TokenUsageI18n;
	check("one", [t("common.models", { count: "1" }), t("pricing.unpricedRequests", { requests: "1", tokens: "5" })], ["1 model", "1 request · 5 tokens"]);
	check("more", [t("common.models", { count: "2" }), t("dynamic.warningCount", { count: "1,000" }), t("common.models")],
		["2 models", "1,000 deduplicated data-quality records need review", " models"]);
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
		const locked = () => ["autoCheckUpdates", "checkUpdates", "updateDownloadDir", "saveUpdateDirectory", "resetUpdateDirectory", "openUpdateDirectory"].map((id) => $("#" + id).disabled);
		check("while asked", locked(), Array(6).fill(true));
		check("not changed yet", $("#autoCheckUpdates").checked, false);
		$("#autoCheckUpdates").checked = true; // as the click left it
		$("#checkUpdates").on.click();
		await new Promise((done) => wait(done, 5));
		check("one at a time", [posted.length, locked()], [1, [false, false, false, true, false, true]]);
		check("not saved", $("#autoCheckUpdates").checked, false);
		$("#updateDownloadDir").on.input();
		check("a folder typed in", $("#saveUpdateDirectory").disabled, false);
		for (const id of ["checkUpdates", "saveUpdateDirectory", "resetUpdateDirectory", "openUpdateDirectory", "copyUpdateDirectory", "dismissUpdate", "installUpdate"]) {
			$("#" + id).on.click();
			await new Promise((done) => wait(done, 5));
		}
		check("asked and written", [posted.length, written], [5, []]);
	}, 20);
	`)
}

// An answer that is late, or never comes, does not take the place of a later
// one.
func TestPageUpdatesShowTheLatestAnswer(t *testing.T) {
	data, err := assets.ReadFile("static/updates.js")
	if err != nil {
		t.Fatal(err)
	}
	runPage(t, `
	const nodes = {}, answers = [];
	const $ = (id) => nodes[id] ||= { on: {}, value: "", addEventListener(type, handler) { this.on[type] = handler; }, classList: { toggle() {} } };
	const document = { hidden: true, addEventListener() {} }, window = document;
	const api = () => new Promise((resolve, reject) => answers.push({ resolve, reject })), send = api;
	const t = (key) => key, toast = () => {}, openDialog = () => {}, serverText = t, readStorage = () => "", writeStorage = () => {};
	const wait = setTimeout, settled = () => new Promise((done) => wait(done, 5));
	globalThis.setTimeout = () => 0;
	`+string(data)+`
	const status = (version) => ({ current_version: "1.0.0", latest_version: version, auto_check: true });
	(async () => {
		$("#updateButton").on.click();
		$("#updateButton").on.click();
		answers[2].resolve(status("1.0.2"));
		await settled();
		answers[0].reject(new Error("offline"));
		answers[1].resolve(status("1.0.1"));
		await settled();
		check("asked three times", [$("#updateStatus").textContent, $("#updateLatest").textContent], ["update.latestAlready", "v1.0.2"]);
		$("#updateButton").on.click();
		$("#checkUpdates").on.click();
		answers[3].reject(new Error("offline"));
		await settled();
		check("while another is asked", $("#updateStatus").textContent, "update.checking");
		answers[4].resolve(status("1.0.3"));
		await settled();
		check("answered", [$("#updateStatus").textContent, $("#updateLatest").textContent], ["update.latestAlready", "v1.0.3"]);
	})();
	`)
}

// Only looking for a new version is shown as that.
func TestPageUpdateStatusWhileAsked(t *testing.T) {
	data, err := assets.ReadFile("static/updates.js")
	if err != nil {
		t.Fatal(err)
	}
	runPage(t, `
	const nodes = {};
	const $ = (id) => nodes[id] ||= { on: {}, value: "", addEventListener(type, handler) { this.on[type] = handler; }, classList: { toggle() {} } };
	const document = { hidden: true, addEventListener() {} }, window = document;
	const status = { current_version: "1.0.0", latest_version: "1.0.0", auto_check: true, can_open_download_dir: true };
	const answers = [], api = async () => ({ ...status }), send = () => new Promise((resolve) => answers.push(() => resolve({ ...status })));
	const t = (key) => key, toast = () => {}, openDialog = () => {}, serverText = t, readStorage = () => "", writeStorage = () => {};
	const wait = setTimeout;
	globalThis.setTimeout = () => 0;
	`+string(data)+`
	wait(async () => {
		const seen = [];
		for (const ask of [() => $("#checkUpdates").on.click(), () => $("#openUpdateDirectory").on.click(), () => $("#resetUpdateDirectory").on.click(),
			() => $("#autoCheckUpdates").on.change({ target: { checked: false } })]) {
			const asked = ask();
			seen.push([$("#updateStatus").textContent, Boolean($("#checkUpdates").disabled)]);
			answers.pop()();
			await asked;
			await 0;
			check("answered", [$("#updateStatus").textContent, Boolean($("#checkUpdates").disabled)], ["update.latestAlready", false]);
		}
		check("while asked", seen, [["update.checking", true], ["update.latestAlready", true], ["update.latestAlready", true], ["update.latestAlready", true]]);
	}, 20);
	`)
}

// Saving is about the source on screen: no other can be chosen meanwhile. A
// dialog opened anew in the meantime, for the same source too, stays open, and
// shows the rates once they are saved without waiting for the page behind it.
func TestPageSavingPricingKeepsTheSource(t *testing.T) {
	runPage(t, pageSource(t, "savePricing", "loadPricing")+`
	const nodes = {}, $ = (id) => nodes[id] ||= { id }, tabs = [{}, {}], $$ = () => tabs, t = (key) => key, escapeHTML = t, said = [], toast = (text) => said.push(text);
	const collectPricingOverrides = () => ({}), collectLedgerOverrides = () => [], invalidateDataCache = () => asked.push("fresh"), markChosen = () => {}, renderPricing = () => {}, renderLedgerPricing = () => {};
	const closed = [], closeDialog = (dialog) => closed.push(dialog.id), state = { pricingProvider: "codex", pricing: null, pricingSave: null, requestSerial: { pricing: 0 } };
	const asked = [], api = async (url) => { asked.push(url.replace(/^.*=/, "")); return {}; };
	const loadCurrentView = () => new Promise(() => {}), settled = () => new Promise((done) => setTimeout(done, 5));
	let answer;
	const send = () => new Promise((resolve, reject) => { answer = (error) => error ? reject(error) : resolve(); });
	const disabled = () => [...tabs, $("#savePricing")].map((button) => button.disabled);
	(async () => {
		await loadPricing("codex");
		savePricing();
		check("while saving", disabled(), [true, true, true]);
		answer(new Error("offline"));
		await settled();
		check("failed", [disabled(), closed, said], [[false, false, false], [], ["offline"]]);
		savePricing();
		answer();
		await settled();
		check("saved", [disabled(), closed], [[false, false, true], ["#pricingDialog"]]);
		for (const source of ["codex", "claude"]) for (const fails of [false, true]) {
			await loadPricing("codex");
			savePricing();
			asked.length = closed.length = 0;
			loadPricing(source);
			await settled();
			check("opened anew for " + source, [disabled(), asked], [[true, true, true], []]);
			answer(fails && new Error("offline"));
			await settled();
			check("then saved or not", [disabled(), closed, asked], [[false, false, false], [], fails ? [source] : ["fresh", source]]);
		}
	})();
	`)
}

// The rates on screen can be saved only once they are the source's own: an
// answer that is late or missing must not turn into an empty list.
func TestPageSavesOnlyLoadedPricing(t *testing.T) {
	runPage(t, pageSource(t, "loadPricing")+`
	const nodes = {}, state = { pricingSave: null, requestSerial: { pricing: 0 } }, settled = () => new Promise((done) => setTimeout(done, 5));
	const $ = (id) => nodes[id] ||= {}, $$ = () => [], markChosen = () => {}, t = (key) => key, escapeHTML = t, renderPricing = () => {}, renderLedgerPricing = () => {};
	const answers = [];
	const api = () => new Promise((resolve, reject) => answers.push({ resolve, reject }));
	const buttons = () => [nodes["#savePricing"].disabled, nodes["#addOverride"].disabled];
	(async () => {
		const first = loadPricing("codex");
		check("loading", buttons(), [true, true]);
		const second = loadPricing("claude");
		await settled();
		answers[0].reject(new Error("late"));
		await first;
		check("the answer for another source", [buttons(), nodes["#pricingOverrideList"].innerHTML.includes("late")], [[true, true], false]);
		answers[1].resolve({});
		await second;
		check("loaded", buttons(), [false, false]);
		const failed = loadPricing("codex");
		await settled();
		answers[2].reject(new Error("offline"));
		await failed;
		check("failed", buttons(), [true, true]);
		const before = loadPricing("codex");
		loadPricing("claude");
		const again = loadPricing("codex");
		await settled();
		answers[5].resolve({ again: true });
		await again;
		answers[3].reject(new Error("late"));
		await before;
		check("back to a source", [buttons(), state.pricing, nodes["#pricingOverrideList"].innerHTML.includes("late")], [[false, false], { again: true }, false]);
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

// A page of parts that remember what they show: nodes by selector, the
// requests asked for with their answers, and what the parts are made with.
const pageParts = `
	const nodes = {}, said = [], asked = [], cells = [];
	const node = (id) => ({ id, attributes: {}, classes: new Set(), style: {}, dataset: {}, textContent: "", innerHTML: "", value: "",
		setAttribute(name, value) { this.attributes[name] = value; }, removeAttribute(name) { delete this.attributes[name]; } });
	const $ = (id) => {
		if (!nodes[id]) {
			const made = nodes[id] = node(id);
			made.classList = { add: (...names) => names.forEach((name) => made.classes.add(name)), remove: (...names) => names.forEach((name) => made.classes.delete(name)), toggle() {} };
		}
		return nodes[id];
	};
	const $$ = () => cells, t = (key, values) => values?.error ? key + " " + values.error : key, escapeHTML = t, toast = (text) => said.push(text);
	const api = (url) => new Promise((resolve, reject) => asked.push({ url, resolve, reject }));
	const apiURL = (path) => path, settled = () => new Promise((done) => setTimeout(done, 5));
	const answerAll = async (answer) => { while (asked.length) { const { resolve, reject } = asked.shift(); if (answer instanceof Error) reject(answer); else resolve(answer); await settled(); } };
	const offline = new Error("offline"), LOADING = /Loading|loading|estimating/;
	const names = ["overview", "hourly", "hourlyContext", "daily", "day", "breakdown", "sessions", "limits"];
	const requestSerial = Object.fromEntries(names.map((name) => [name, 0]));
	const loading = () => Object.keys(nodes).filter((id) => LOADING.test(nodes[id].innerHTML + nodes[id].textContent) || nodes[id].classes.has("loading") || nodes[id].attributes["aria-busy"]);
`

// A view that could not be read says so, whether it was asked for the first
// time or left while it was being read and shown again. What it shows stays
// when only a refresh fails.
func TestPageViewsThatFailAreNotLoading(t *testing.T) {
	runPage(t, pageSource(t, "VIEW_REQUESTS", "VIEW_BUSY", "leaveView", "showMessage", "keepShown", "setLoading", "clearOverviewSummary", "clearOverviewCost", "loadOverview",
		"loadDaily", "loadDailySelection", "clearDayDetail", "loadBreakdown", "loadSessions", "loadSessionEstimates", "endSessionEstimates", "toldFailures", "loadFailed", "LIST_SHOWN", "listNote")+pageParts+`
	const state = { shown: {}, filters: {}, overviewRange: "7d", detailRange: "7d", detailDimension: "model", sessionView: "list", treeOffset: 0, selectedDate: "2026-12-01", requestSerial };
	const rangeBounds = () => ({ label: "" }), syncCustomRangeControls = () => {}, loadHourlyUsage = () => {}, i18n = { formatNumber: String, formatDate: () => "" }, monthBounds = () => ({ since: "2026-12-01" }), hourlyContextTimer = 0;
	const syncDailyNavigator = () => {}, emptyUsage = () => ({}), usageTotal = () => 1, dateKey = () => "", addDays = () => "", dimensionLabel = (name) => name, TREE_PAGE = 50, invalidateDataCache = () => {};
	const renderPulse = () => { $("#pulseBelt").innerHTML = "drawn"; }, renderOverviewModels = () => { $("#overviewModels").innerHTML = "drawn"; };
	const renderOverviewSummary = () => { $("#overviewTotal").textContent = "drawn"; $("#overviewTotal").classList.remove("loading"); };
	const renderOverviewCost = () => { $("#overviewCost").textContent = "drawn"; $("#overviewCost").classList.remove("loading"); $("#overviewCoverage").textContent = "drawn"; renderPulse(); renderOverviewModels(); };
	const chooseDailySelection = () => {}, renderCalendar = () => { $("#calendarGrid").innerHTML = "drawn"; }, renderDayDetail = (point, report) => { $("#dayModels").innerHTML = report ? "drawn" : "modelsLoading"; };
	const renderBreakdown = () => { $("#detailBreakdown").innerHTML = "drawn"; }, renderSessions = () => { $("#sessionRows").innerHTML = "drawn"; }, showSessionEstimates = () => {}, renderSessionCost = (cell) => cell.ended = true;
	const views = { overview: [loadOverview, "#pulseBelt"], daily: [loadDaily, "#calendarGrid"], details: [(options) => { loadBreakdown(options); return loadSessions(options); }, "#sessionRows"] };
	const good = { points: [{ date: "2026-12-01" }], items: [{ session_id: "s" }] };
	(async () => {
		for (const [view, [load, main]] of Object.entries(views)) {
			load({ preserve: true });
			check(view + " asked for", loading().length > 0, true);
			leaveView(view);
			await answerAll(offline);
			load({ preserve: true });
			await answerAll(offline);
			check(view + " failed after it was left", [loading(), nodes[main].innerHTML.includes("offline")], [[], true]);
			load({ preserve: true });
			await answerAll(good);
			check(view + " shown", [loading(), nodes[main].innerHTML], [[], "drawn"]);
			said.length = 0;
			toldFailures.clear();
			load({ preserve: true });
			await answerAll(offline);
			check(view + " refreshed in vain", [loading(), nodes[main].innerHTML, said.length > 0], [[], "drawn", true]);
			// Left while it was refreshed, before the last of it was there.
			load({ preserve: true });
			asked.shift().resolve(good);
			await settled();
			leaveView(view);
			await answerAll(good);
			cells.push({ waiting: true });
			load({ preserve: true });
			await answerAll(offline);
			check(view + " refreshed in vain after it was left", [loading(), nodes[main].innerHTML], [[], "drawn"]);
			if (view === "details") check("an estimate that does not come", cells.every((cell) => cell.ended), true);
			load();
			await answerAll(offline);
			check(view + " asked for anew in vain", [loading(), nodes[main].innerHTML.includes("offline")], [[], true]);
		}
		loadDaily();
		asked.shift().resolve(good);
		await settled();
		await answerAll(offline);
		check("a day in vain", [nodes["#calendarGrid"].innerHTML, nodes["#dayModels"].innerHTML.includes("selectedError offline")], ["drawn", true]);
		// Only what failed of the overview is missing.
		loadOverview();
		asked.shift().resolve(good);
		await answerAll(offline);
		check("half an overview", [nodes["#overviewTotal"].textContent, nodes["#overviewCost"].textContent, state.shown.overview], ["drawn", "—", false]);
		state.overviewRange = "custom";
		loadOverview();
		await answerAll(offline);
		check("a custom range in vain", [loading(), state.customRangeError], [[], "dynamic.overviewError offline"]);
	})();
	`)
}

// Another source, or other filters, leave nothing of the month read before to
// choose a day in.
func TestPageMonthIsOfTheSourceOnScreen(t *testing.T) {
	runPage(t, pageSource(t, "pad2", "dateKey", "dateFromKey", "isDateKey", "monthStart", "monthBounds", "usageTotal", "emptyUsage", "inShownMonth", "showMessage", "keepShown",
		"resetDataSelections", "filtersChanged", "switchProvider", "navigateDailyDate", "loadDaily", "toldFailures", "loadFailed")+pageParts+`
	const PROVIDER_KEY = "", writeStorage = () => {}, location = { href: "http://127.0.0.1/" }, history = { replaceState() {} }, i18n = { formatDate: () => "" };
	const none = () => {}, renderProviderTabs = none, invalidateDataCache = none, leaveLimitsOverview = none, syncFilterForm = none, renderFilterChips = none, syncDailyNavigator = none,
		chooseDailySelection = none, renderCalendar = none, loadDailySelection = none, clearDayDetail = none, todayKey = () => "2026-12-20";
	const chosen = [], selectCalendarDate = (date) => chosen.push(date), loadCurrentView = () => { if (state.view === "daily") loadDaily(); };
	const state = { provider: "codex", view: "daily", shown: {}, filters: {}, requestSerial, monthCursor: dateFromKey("2026-12-01"), selectedDate: "2026-12-05" };
	const month = { points: [{ date: "2026-12-05", usage: { total: 1, input: 1 } }] };
	(async () => {
		loadDaily();
		await answerAll(month);
		navigateDailyDate("2026-12-06");
		check("in the month on screen", [chosen, asked.length], [["2026-12-06"], 0]);
		switchProvider("claude");
		check("nothing of the other source", [state.monthReport, state.shown], [null, { daily: false }]);
		navigateDailyDate("2026-12-07");
		check("before its month is there", [chosen.length, asked.length], [1, 2]);
		await answerAll(offline);
		navigateDailyDate("2026-12-08");
		check("after it failed", [chosen.length, asked.length], [1, 1]);
		await answerAll(month);
		navigateDailyDate("2026-12-09");
		check("once it is there", chosen, ["2026-12-06", "2026-12-09"]);
		navigateDailyDate("2026-11-03");
		navigateDailyDate("2026-11-04");
		check("while another month is read", [chosen.length, state.monthReport, asked.length], [2, null, 2]);
		await answerAll(month);
		state.view = "overview";
		switchProvider("codex");
		check("chosen on another view", [state.monthReport, state.shown], [null, {}]);
	})();
	`)
}

// The limits left while they are read, and failing when they are shown again,
// say so and are asked for again. What is asked for on their page is not shown on another.
func TestPageLimitsThatFailAreNotLoading(t *testing.T) {
	runPage(t, pageSource(t, "loadLimits", "loadLimitsOverview", "leaveLimitsOverview", "showLimitsRangeError", "setClaudeLimits", "bindLimitHide",
		"toldFailures", "loadFailed")+pageParts+`
	const state = { provider: "codex", view: "limits", limits: null, limitsOverviewShown: false, limitsRequested: null, limitsDays: "7", requestSerial };
	const limitsRefreshTimer = 0, LIMIT_PROVIDERS = ["codex"], measurementTimezone = "UTC", scheduled = [], scheduleLimitsRefresh = (delay) => scheduled.push(delay), renderLimitsNote = () => {};
	const renderLimits = () => { $("#limitsCurrent").innerHTML = $("#limitsStatus").innerHTML = $("#limitsHistory").innerHTML = "drawn"; }, limitAccountLabel = () => "";
	const renderLimitsChart = () => { $("#limitsChart").innerHTML = "drawn"; }, renderLimitsSummary = () => { $("#limitsSummary").innerHTML = "drawn"; };
	const parts = { codex: ["#limitsStatus"], all: ["#limitsChart"] };
	const leave = () => leaveLimitsOverview();
	const send = async () => {};
	(async () => {
		for (const provider of ["codex", "all"]) {
			state.provider = provider;
			const shows = () => nodes[parts[provider][0]].innerHTML.replace(/<[^>]*>/g, "");
			loadLimits();
			await answerAll({ provider });
			check(provider + " shown", shows(), "drawn");
			loadLimits();
			leave();
			await answerAll({ provider });
			loadLimits({ preserve: true });
			await answerAll(offline);
			check(provider + " left while read, then failed", [shows(), state.pendingDataRefresh], ["limits.loadError offline", true]);
			state.pendingDataRefresh = false;
			loadLimits({ preserve: true });
			await answerAll({ provider });
			loadLimits({ preserve: true });
			await answerAll(offline);
			check(provider + " refreshed in vain", shows(), "drawn");
		}
		const hide = { dataset: { limitsHide: "a" }, addEventListener(_, handler) { this.click = handler; } };
		cells.push(hide);
		bindLimitHide({}, { provider: "codex" });
		cells.length = 0;
		for (const view of ["overview", "limits"]) {
			state.view = view;
			scheduled.length = 0;
			hide.click();
			await settled();
			const hidden = asked.length;
			await answerAll({ provider: "codex" });
			setClaudeLimits(true, {});
			await settled();
			check("asked for again on " + view, [hidden > 0, asked.length > 0], [view === "limits", view === "limits"]);
			await answerAll({ provider: "codex" });
			check("and scheduled", scheduled.includes(5000), view === "limits");
		}
	})();
	`)
}

// The answer about a day that is no longer selected is not shown, whether it
// came or failed: another day, month, source or filter was chosen meanwhile.
func TestPageLateDayIsNotShown(t *testing.T) {
	runPage(t, pageSource(t, "pad2", "dateKey", "dateFromKey", "addDays", "monthStart", "monthBounds", "emptyUsage", "usageTotal", "showMessage", "keepShown",
		"resetDataSelections", "loadDaily", "loadDailySelection", "toldFailures", "loadFailed")+pageParts+`
	const i18n = { formatDate: () => "" }, none = () => {}, chooseDailySelection = none, syncDailyNavigator = none, renderCalendar = none, clearDayDetail = none;
	const drawn = [], renderDayDetail = (point, report) => { if (report) drawn.push(point.date); };
	const state = { shown: {}, filters: {}, requestSerial, monthCursor: dateFromKey("2026-12-01"), selectedDate: "2026-12-05" };
	const day = { points: [{ date: "2026-12-05", usage: { total: 1 } }] };
	const leave = {
		"other filters": () => resetDataSelections(),
		"another day by its date alone": () => { state.selectedDate = "2026-12-06"; },
		"another month": () => { loadDaily(); asked.pop(); }
	};
	(async () => {
		for (const [name, change] of Object.entries(leave)) {
			for (const answer of [day, offline]) {
				state.selectedDate = "2026-12-05";
				state.pendingDataRefresh = false;
				drawn.length = said.length = 0;
				toldFailures.clear();
				loadDailySelection("2026-12-05");
				change();
				await answerAll(answer);
				check(name, [drawn, said, state.pendingDataRefresh, $("#dayModels").innerHTML], [[], [], false, ""]);
			}
		}
		state.selectedDate = "2026-12-05";
		loadDailySelection("2026-12-05");
		await answerAll(day);
		check("the day still selected", drawn, ["2026-12-05"]);
	})();
	`)
}

const pageClock = `
	let now = new Date("2026-12-20T15:50:00Z"), statusPollRunning = false, statusPollTimer = 0;
	const Clock = Date;
	Date = class extends Clock { constructor(...values) { super(...(values.length ? values : [now])); } static now() { return now.getTime(); } };
	const none = () => {}, polls = [], setTimer = setTimeout;
	const VISIBLE_STATUS_POLL_MS = 1, HIDDEN_STATUS_POLL_MS = 2, scheduleStatusPoll = () => polls.push(1), syncRangeControls = none, invalidateDataCache = () => { dropped += 1; };
	let dropped = 0;
`

// A page that stays open follows the clock of the ledger: what it shows is
// asked for again every hour, and a day nobody picked moves on with today.
func TestPageLeftOpenFollowsTheClock(t *testing.T) {
	runPage(t, pageSource(t, "pad2", "dateKey", "dateFromKey", "isDateKey", "monthStart", "measuredMinute", "measuredDateKey", "todayKey", "currentMonth",
		"measuredHour", "followClock", "pollStatus", "toldFailures", "loadFailed")+pageClock+`
	const t = (key) => key, toast = none;
	let measurementTimezone = "Asia/Taipei", changed = false, fails = false;
	const document = { visibilityState: "visible" }, shown = [];
	const loadStatus = async () => { if (fails) throw new Error("offline"); return changed; };
	const loadCurrentView = async (options) => shown.push(options);
	const state = { pendingDataRefresh: false, hour: measuredHour(), dayPicked: false, selectedDate: "2026-12-20", monthCursor: dateFromKey("2026-12-01"), dailyInitialSelection: false };
	const poll = async () => { const before = shown.length; await pollStatus(); return shown.length - before; };
	(async () => {
		check("nothing new", [await poll(), dropped], [0, 0]);
		now = new Clock("2026-12-20T16:00:05Z");
		check("the next day", [await poll(), shown.at(-1), dropped, state.selectedDate, state.dailyInitialSelection], [1, { preserve: true }, 1, "", true]);
		check("once", await poll(), 0);
		state.dayPicked = true;
		state.selectedDate = "2026-12-21";
		now = new Clock("2026-12-31T16:00:00Z");
		check("a day that was picked", [await poll(), state.selectedDate, dateKey(state.monthCursor)], [1, "2026-12-21", "2026-12-01"]);
		state.dayPicked = false;
		now = new Clock("2027-01-01T16:00:00Z");
		check("the next month", [await poll(), dateKey(state.monthCursor)], [1, "2027-01-01"]);
		document.visibilityState = "hidden";
		changed = true;
		check("not while it is hidden", await poll(), 0);
		changed = false;
		document.visibilityState = "visible";
		check("once it is seen", [await poll(), await poll()], [1, 0]);
		state.pendingDataRefresh = true;
		fails = true;
		check("without a service", await poll(), 0);
		fails = false;
		check("the service is back", [await poll(), await poll()], [1, 0]);
		check("goes on asking", [polls.length, statusPollRunning], [11, false]);
	})();
	`)
}

// The newest day and hour are followed until another was picked.
func TestPageHourlyFollowsTheNewestDay(t *testing.T) {
	runPage(t, pageSource(t, "pad2", "dateKey", "dateFromKey", "addDays", "isDateKey", "measuredMinute", "measuredDateKey", "measuredDayStart", "latestCompleteHour",
		"normalizeHourlyDate", "hourlyWindow", "navigateHourlyDate", "loadHourlyUsage")+pageParts+pageClock+`
	let measurementTimezone = "Asia/Taipei", hourlyContextTimer = 0;
	const syncHourlyNavigator = none, setLoading = none;
	const state = { requestSerial, hourlyDate: "2026-12-20", hourlyPicked: false, shown: { hourly: "2026-12-20" } };
	const shows = () => { loadHourlyUsage(); return state.hourlyDate; };
	check("today", shows(), "2026-12-20");
	now = new Clock("2026-12-20T16:30:00Z");
	check("before the first hour is complete", shows(), "2026-12-20");
	now = new Clock("2026-12-20T17:00:00Z");
	check("the next day", shows(), "2026-12-21");
	navigateHourlyDate("2026-12-19");
	now = new Clock("2026-12-22T17:00:00Z");
	check("a day that was picked", shows(), "2026-12-19");
	`)
}

// What could not be read is asked for again, and told once.
func TestPageFailuresAreRetried(t *testing.T) {
	runPage(t, pageSource(t, "toldFailures", "loadFailed", "pollStatus")+pageClock+`
	const said = [], toast = (text) => said.push(text), document = { visibilityState: "visible" }, followClock = none, t = (key) => key;
	const loadStatus = async () => { if (stopped) throw new Error("offline"); return changed; };
	const state = { pendingDataRefresh: false };
	let stopped = false;
	let fails = true, loads = 0, changed = false;
	const loadCurrentView = async () => { loads += 1; if (fails) loadFailed("offline"); };
	(async () => {
		await loadCurrentView();
		await pollStatus();
		await pollStatus();
		check("asked for again", [loads, said], [3, ["offline"]]);
		fails = false;
		await pollStatus();
		await pollStatus();
		check("until it is there", [loads, state.pendingDataRefresh], [4, false]);
		fails = true;
		await loadCurrentView();
		check("the next failure", said, ["offline", "offline"]);
		// The same while the data goes on changing.
		changed = true;
		await pollStatus();
		check("still the same failure", said.length, 2);
		fails = false;
		await pollStatus();
		await pollStatus();
		fails = true;
		await pollStatus();
		check("a failure after all was there", said.length, 3);
		// A service that stopped is told of too.
		fails = changed = false;
		await pollStatus();
		await pollStatus();
		stopped = true;
		await pollStatus();
		await pollStatus();
		check("no service", said.slice(3), ["dynamic.serviceError"]);
	})();
	`)
}

// Another language shows the view once the status is read, which may have told
// that the data changed. What was told last stays without an answer.
func TestPageLanguageReadsTheStatusFirst(t *testing.T) {
	runPage(t, pageSource(t, "localeChanged")+`
	const done = [], none = () => {}, syncSettingsForm = none, renderFilterOptions = none, renderFilterChips = none, showLimitsRangeError = none, toast = (text) => done.push(text);
	const state = {}, renderStatus = () => done.push("told");
	let fails = false;
	const loadStatus = async () => { await 0; await 0; done.push("status"); if (fails) throw new Error("offline"); };
	const loadCurrentView = async (options) => done.push(options);
	(async () => {
		await localeChanged();
		state.status = {};
		fails = true;
		await localeChanged();
		check("in order", done, ["status", { preserve: true }, "told", "status", "offline", { preserve: true }]);
	})();
	`)
}

// Answers are kept up to a limit, the ones used last the longest.
func TestPageKeepsTheAnswersUsedLast(t *testing.T) {
	runPage(t, pageSource(t, "DATA_CACHE_TTL", "DATA_CACHE_SIZE", "responseCache", "inflightRequests", "cacheGeneration", "api")+`
	let asked = 0;
	const fetch = async (url) => { asked += 1; return { ok: true, status: 200, json: async () => url, text: async () => JSON.stringify(url), headers: { get: () => "application/json" } }; };
	const path = (n) => "/api/v1/timeseries?n=" + n;
	(async () => {
		for (let n = 0; n < DATA_CACHE_SIZE; n++) await api(path(n));
		await api(path(0));
		check("kept", [asked, responseCache.size], [DATA_CACHE_SIZE, DATA_CACHE_SIZE]);
		await api(path("new"));
		await api(path(0));
		check("used again", [asked, responseCache.size], [DATA_CACHE_SIZE + 1, DATA_CACHE_SIZE]);
		await api(path(1));
		check("the oldest is dropped", asked, DATA_CACHE_SIZE + 2);
	})();
	`)
}

// The cache hit rate is the part of the input that came from the cache, cut
// off to two decimals.
func TestPageCacheHitRate(t *testing.T) {
	runPage(t, pageSource(t, "tokenMetrics")+`
	const formatToken = (value) => "~" + (value || 0), fullToken = (value) => String(value || 0), t = (key, values) => key + (values ? " " + values.cached + "/" + values.input : "");
	const rate = (input, cached_input) => { const { text, title } = tokenMetrics({ input, cached_input }).find(({ key }) => key === "CacheHitRate"); return [text, title]; };
	check("a quarter", rate(120, 30), ["25.00%", "usage.cacheHitRatio 30/120"]);
	check("cut off", rate(120, 20)[0], "16.66%");
	check("almost all", rate(1000000, 999999)[0], "99.99%");
	check("all", rate(7, 7)[0], "100.00%");
	check("none", rate(120, 0)[0], "0.00%");
	for (const values of [[0, 0], [undefined, undefined], [10, 11], [10, -1]]) check("unknown", rate(...values), ["—", "usage.cacheHitUnavailable"]);
	check("order", tokenMetrics({ reasoning_output: 5 }, "R").map(({ key, label, text }) => key + " " + label + " " + text),
		["Input Input ~0", "Cached Cached ~0", "CacheHitRate usage.cacheHitRate —", "CacheWrite Cache Write ~0", "Output Output ~0", "Reasoning R ~5"]);
	`)
}

// Ultrafast is part of what was sped up, and named only where there is some.
func TestPageNamesFastAndUltrafastApart(t *testing.T) {
	runPage(t, pageSource(t, "emptyUsage", "usageTotal", "modesFor", "acceleratedText", "costModes")+`
	const formatToken = String, formatUSD = (value) => "$" + value, t = (key) => key;
	const usage = (total) => ({ total, input: total });
	check("both", acceleratedText({ modes: { regular: usage(1), fast: usage(10), ultrafast: usage(4) } }), "Fast 6 / Ultrafast 4");
	check("Fast alone", acceleratedText({ modes: { regular: usage(1), fast: usage(10) } }), "Fast 10");
	check("neither", acceleratedText({ usage: usage(3) }), "Fast 0");
	check("costs", costModes({ regular_mode_usd: "1", fast_mode_usd: "10", ultrafast_mode_usd: "4" }), "mode.regular $1 / Fast $6 / Ultrafast $4");
	check("cost of Fast alone", costModes({ regular_mode_usd: "1", fast_mode_usd: "10" }), "mode.regular $1 / Fast $10");
	`)
}

// A share below 100% is not shown as all of it.
func TestPageAlmostAllIsNotAll(t *testing.T) {
	runPage(t, pageSource(t, "belowFull", "formatPercent", "limitPercentValue", "limitPercent")+`
	const i18n = { formatNumber: (value, { maximumFractionDigits }) => String(Number(value.toFixed(maximumFractionDigits))) };
	check("shares", [0.9997, 0.5, 1, 0, undefined, null].map((value) => formatPercent(value)), ["99.9%", "50.0%", "100.0%", "0.0%", "0.0%", "0.0%"]);
	check("limits", [99.97, 99.94, 100, 101, 42.25, undefined].map(limitPercent), ["99.9%", "99.9%", "100%", "100%", "42.3%", "0%"]);
	`)
}

// The Enter that picks a word of an input method adds no model.
func TestPageModelNameIsTypedWithAnInputMethod(t *testing.T) {
	runPage(t, pageSource(t, "setupPricing")+`
	const nodes = {}, $ = (id) => nodes[id] ||= { on: {}, addEventListener(kind, act) { this.on[kind] = act; }, click() { added += 1; } }, $$ = () => [];
	const openPricingDialog = null, savePricing = null;
	let added = 0;
	setupPricing();
	const enter = (isComposing) => nodes["#newOverrideModel"].on.keydown({ key: "Enter", isComposing, preventDefault() {} });
	enter(true);
	check("picking a word", added, 0);
	enter(false);
	check("done", added, 1);
	`)
}

// The dot by the machine's name tells whether the service answers.
func TestPageTellsThatTheServiceStopped(t *testing.T) {
	runPage(t, pageSource(t, "showService", "showScanning", "loadStatus", "renderStatus")+pageParts+`
	const state = { asksScan: false }, measurementTimezone = "UTC", i18n = { getLocale: () => "en" }, serverText = t, localTime = t, shortId = t, syncCustomRangeControls = () => {};
	const shown = () => [nodes["#sourceDot"].className, nodes["#machineState"].textContent];
	(async () => {
		let failure;
		loadStatus().catch((error) => { failure = error; });
		await answerAll(offline);
		check("stopped", [failure === offline, shown()], [true, ["status-dot warn", "machine.noService"]]);
		loadStatus();
		await answerAll({});
		check("back", shown(), ["status-dot live", "machine.current"]);
		const locked = async (answer) => { loadStatus().catch(() => {}); await answerAll(answer); return $("#scanButton").disabled; };
		check("a scan runs, and the service stops", [await locked({ scanning: true }), await locked(offline)], [true, false]);
		state.asksScan = true;
		check("while one is asked for", await locked({}), true);
	})();
	`)
}

// The hours on screen stay when the same day cannot be read again. Otherwise
// the chart says why it has none, and tells no cost of nothing.
func TestPageHoursThatFail(t *testing.T) {
	runPage(t, pageSource(t, "pad2", "dateKey", "dateFromKey", "addDays", "isDateKey", "emptyUsage", "usageTotal", "measuredMinute", "measuredDateKey", "measuredDayStart", "latestCompleteHour",
		"normalizeHourlyDate", "hourlyWindow", "fillCompleteHours", "navigateHourlyDate", "loadHourlyUsage", "renderHourlySelection", "renderHourlyContextError", "finishHourlyContextUpdate", "toldFailures", "loadFailed")+
		pageSource(t, "renderHourlyLine")+pageParts+pageClock+`
	let measurementTimezone = "Asia/Taipei", hourlyContextTimer = 0;
	const syncHourlyNavigator = none, setLoading = none, animateHourlyChart = none, prefetchHourlyNeighbors = none, cancelAnimationFrame = none, i18n = { formatDate: () => "" };
	const scheduleHourlyContext = () => { $("#hourlyCost").textContent = "$0.00"; };
	const renderHourlyUsage = (points) => { $("#hourlyPoints").innerHTML = "drawn " + points.length; };
	for (const id of ["#hourlyTotal", "#hourlyCost", "#hourlyCostNote"]) $(id).removeAttribute = none;
	const state = { shown: {}, requestSerial, hourlyDate: "2026-12-20", hourlyPicked: true, hourlyPoints: [] };
	const load = async (answer) => { loadHourlyUsage(); await answerAll(answer); return [$("#hourlyPoints").innerHTML, state.hourlyPoints.length]; };
	const failed = ['<div class="empty-state">dynamic.hourlyError offline</div>', 0];
	(async () => {
		check("the first time", [await load(offline), $("#hourlyCost").textContent, $("#hourlyCostNote").textContent], [failed, "—", "dynamic.hourlyError offline"]);
		check("read", await load({ points: [] }), ["drawn 23", 23]);
		check("the same day again", [await load(offline), said.length > 0], [["drawn 23", 23], true]);
		state.hourlyDate = "2026-12-19";
		check("another day", [await load(offline), state.hourlyWindow.date], [failed, "2026-12-19"]);
		navigateHourlyDate("2026-12-19");
		await answerAll({ points: [] });
		check("the day that failed, asked for again", $("#hourlyPoints").innerHTML, "drawn 24");
		await load({ points: [] });
		state.shown = {}; // Other filters were chosen.
		check("other filters", await load(offline), failed);
	})();
	`)
}

// The last hour's label takes the place of the one before it.
func TestPageHourLabelsDoNotTouch(t *testing.T) {
	runPage(t, pageSource(t, "renderHourlyLine", "usageTotal", "modesFor")+pageParts+`
	const cancelAnimationFrame = () => {}, requestAnimationFrame = () => {}, i18n = { formatDate: () => "" }, dateFromKey = t, formatHourWindow = t, fullToken = t, modeText = t;
	const formatClock = (hour) => hour, markChosen = () => {}, renderHourlySelection = () => {}, scheduleHourlyContext = () => {};
	const state = { hourlyWindow: { date: "" } };
	const labels = (hours) => { renderHourlyLine(Array.from({ length: hours }, (_, hour) => ({ date: "h" + hour, start: new Date(hour), usage: { total: 1 }, modes: { fast: {} } })));
		return [...$("#hourlyAxis").innerHTML.matchAll(/datetime="h(\d+)"/g)].map((match) => Number(match[1])); };
	check("17 hours", labels(17), [0, 3, 6, 9, 12, 16]);
	check("14 hours", labels(14), [0, 3, 6, 9, 13]);
	check("18 hours", labels(18), [0, 3, 6, 9, 12, 15, 17]);
	check("19 hours", labels(19), [0, 3, 6, 9, 12, 15, 18]);
	check("one hour", labels(1), [0]);
	check("two hours", labels(2), [0, 1]);
	`)
}

// Any value can be searched and filtered for, "all" too.
func TestPageFiltersByAnyValue(t *testing.T) {
	runPage(t, pageSource(t, "filterQuery", "apiURL")+`
	const state = { provider: "all", filters: { model: "all", source: "" } };
	check("all sources", apiURL("/x", { q: "all" }), "/x?model=all&q=all");
	state.provider = "claude";
	check("one source", apiURL("/x"), "/x?model=all&provider=claude");
	`)
}

// A filter stays chosen in the form whether or not its list was loaded or
// holds it.
func TestPageFilterFormKeepsWhatItsListsLack(t *testing.T) {
	runPage(t, pageSource(t, "FILTER_FIELDS", "setField", "hydrateSelect", "syncFilterForm", "renderFilterOptions", "applyFiltersFromForm")+`
	class Option { constructor(text, value) { this.value = value; } }
	const select = () => ({ options: [""], chosen: "", get value() { return this.chosen; }, set value(value) { this.chosen = this.options.includes(value) ? value : ""; },
		add(option) { this.options.push(option.value); }, set innerHTML(html) { this.options = [...html.matchAll(/value="([^"]*)"/g)].map((match) => match[1]); this.chosen = ""; }, reportValidity: () => true });
	const nodes = {}, $ = (id) => nodes[id] ||= id === "#filterDate" ? { value: "" } : select();
	const t = (key) => key, escapeHTML = t, todayKey = () => "", closeDialog = t, filtersChanged = t, UNKNOWN = "?";
	const state = { filters: { model: "m", agent_type: "other" }, filterOptions: null };
	syncFilterForm();
	applyFiltersFromForm();
	check("before the lists are there", state.filters, { model: "m", agent_type: "other" });
	state.filterOptions = { models: ["a", "?"], sources: ["s"], projects: [] };
	renderFilterOptions();
	applyFiltersFromForm();
	check("not in the list", [state.filters, nodes["#filterModel"].options], [{ model: "m", agent_type: "other" }, ["", "a", "m"]]);
	$("#filterModel").value = "";
	renderFilterOptions();
	applyFiltersFromForm();
	check("taken away in the form", state.filters, { agent_type: "other" });
	`)
}

// A list that shows only a part of what there is says so, and its totals are
// of all.
func TestPageTellsOfWhatIsNotListed(t *testing.T) {
	runPage(t, pageSource(t, "listNote", "renderBreakdown", "loadWarnings", "WARNINGS_SHOWN", "usageTotal")+strings.Replace(pageParts, `t = (key, values) => values?.error ? key + " " + values.error : key`, `t = (key, values) => [key, ...Object.values(values || {})].join(" ")`, 1)+`
	const i18n = { formatNumber: String }, dimensionLabel = t, nameText = t, fullToken = String, formatToken = String, acceleratedText = () => "", localTime = t, serverText = t, UNKNOWN = "?";
	const state = { filters: {} }, items = [{ key: "a", usage: { total: 5 } }];
	renderBreakdown({ items, count: 300, total_tokens: 9 }, "project");
	check("a part", [nodes["#breakdownMeta"].textContent, nodes["#breakdownNote"].textContent, nodes["#breakdownNote"].hidden], ["dynamic.breakdownMeta 300 9", "details.breakdownMore 300 1", false]);
	renderBreakdown({ items, count: 1, total_tokens: 5 }, "project");
	check("all", nodes["#breakdownNote"].hidden, true);
	(async () => {
		const listed = async (length) => {
			loadWarnings();
			const { url } = asked[0];
			await answerAll({ items: Array.from({ length }, () => ({ kind: "k" })) });
			const html = $("#warningList").innerHTML;
			return [url, html.split("<article").length - 1, html.includes("warning.more")];
		};
		check("too many records", await listed(201), ["/api/v1/warnings?limit=201", 200, true]);
		check("all records", await listed(200), ["/api/v1/warnings?limit=201", 200, false]);
	})();
	`)
}

// A day without usage has no cost and no share that is priced.
func TestPageDayWithoutUsageHasNoCost(t *testing.T) {
	runPage(t, pageSource(t, "renderPulseInspector", "estimateTokens", "estimateDisplay", "emptyUsage", "usageTotal", "modesFor")+pageParts+`
	const i18n = { formatDate: () => "" }, dateFromKey = t, formatToken = String, modeText = () => "", formatUSD = (usd) => "$" + usd, formatPercent = (part) => part * 100 + "%";
	const cost = (estimate) => { renderPulseInspector({ date: "", estimate }); return $("#pulseCost").textContent; };
	check("costs", [cost({ usd: "0" }), cost(undefined), cost({ usd: "2", priced_tokens: 1, unpriced_tokens: 1, coverage_ratio: .5 })], ["—", "—", "$2 · 50%"]);
	`)
}

// The dialog does not go on loading after its prices could not be read.
func TestPagePricingThatFails(t *testing.T) {
	runPage(t, pageSource(t, "loadPricing")+pageParts+`
	const state = { requestSerial, pricingSave: null }, markChosen = () => {};
	requestSerial.pricing = 0;
	(async () => {
		loadPricing("codex");
		await settled();
		await answerAll(offline);
		check("failed", [loading(), nodes["#pricingMeta"].textContent, nodes["#pricingOverrideList"].innerHTML.includes("offline")], [[], "—", true]);
	})();
	`)
}

// The export holds what the view on screen lists.
func TestPageExportsWhatWasSearchedFor(t *testing.T) {
	runPage(t, pageSource(t, "filterQuery", "apiURL", "setExportLinks")+`
	const nodes = { "#sessionSearch": { value: " a b " } }, $ = (id) => nodes[id] ||= {}, currentBounds = () => ({ since: "2026-12-01" });
	const state = { provider: "codex", view: "details", sessionSearch: "a", filters: { model: "m" } }; // the list still waits for the last letters
	setExportLinks();
	check("a search", nodes["#exportCsv"].href, "/api/v1/export?model=m&since=2026-12-01&q=a+b&format=csv&provider=codex");
	state.view = "overview";
	setExportLinks();
	check("another view", nodes["#exportJson"].href, "/api/v1/export?model=m&since=2026-12-01&format=json&provider=codex");
	`)
}
