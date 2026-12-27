const $ = (selector, root = document) => root.querySelector(selector);
const $$ = (selector, root = document) => [...root.querySelectorAll(selector)];
const i18n = window.TokenUsageI18n;
const t = (key, values) => i18n.t(key, values);
const serverText = (value) => i18n.translateServer(value);

const FILTER_FIELDS = {
  mode: { selector: "#filterMode", labelKey: "filter.mode" },
  billing: { selector: "#filterBilling", labelKey: "filter.billing" },
  date: { selector: "#filterDate", labelKey: "filter.date" },
  model: { selector: "#filterModel", labelKey: "filter.model" },
  source: { selector: "#filterSource", labelKey: "filter.source" },
  agent_type: { selector: "#filterAgent", labelKey: "filter.agent" },
  project: { selector: "#filterProject", labelKey: "filter.project" },
  confidence: { selector: "#filterConfidence", labelKey: "filter.confidence" }
};
const FILTER_LABEL_KEYS = { session_id: "filter.session" };
const fieldLabel = (key) => t(FILTER_FIELDS[key]?.labelKey || FILTER_LABEL_KEYS[key] || `dimension.${key}`);
const dimensionLabel = (key) => t(`dimension.${key}`);
const rangeLabel = (key) => t(`range.${key}Long`);
const DISPLAY_PREFERENCES_KEY = "token-usage-display-preferences";
const PROVIDER_KEY = "token-usage-provider";
const PROVIDERS = ["all", "claude", "codex", "antigravity"];
const DISPLAY_PREFERENCE_DEFAULTS = Object.freeze({
  fontSize: "comfortable",
  density: "balanced",
  theme: "system",
  motion: "system"
});
const DISPLAY_PREFERENCE_VALUES = Object.freeze({
  fontSize: ["compact", "comfortable", "large"],
  density: ["compact", "balanced", "relaxed"],
  theme: ["system", "light", "dark"],
  motion: ["system", "reduce"]
});

function readStorage(key) {
  try { return localStorage.getItem(key); } catch { return null; }
}

function writeStorage(key, value) {
  try { localStorage.setItem(key, value); } catch {}
}

function removeStorage(key) {
  try { localStorage.removeItem(key); } catch {}
}

function normalizeDisplayPreferences(value) {
  const normalized = { ...DISPLAY_PREFERENCE_DEFAULTS };
  for (const [key, allowed] of Object.entries(DISPLAY_PREFERENCE_VALUES)) {
    if (allowed.includes(value?.[key])) normalized[key] = value[key];
  }
  return normalized;
}

function loadDisplayPreferences() {
  let saved;
  try { saved = JSON.parse(readStorage(DISPLAY_PREFERENCES_KEY)); } catch {}
  return normalizeDisplayPreferences(saved);
}

let displayPreferences = loadDisplayPreferences();

function syncSettingsForm() {
  $$('[data-setting]').forEach((input) => {
    const key = input.dataset.setting;
    const value = key === "locale" ? i18n.getLocale() : displayPreferences[key];
    input.checked = input.value === value;
  });
}

function applyDisplayPreferences({ persist = false } = {}) {
  const root = document.documentElement;
  root.dataset.fontSize = displayPreferences.fontSize;
  root.dataset.density = displayPreferences.density;
  if (displayPreferences.theme === "system") root.removeAttribute("data-theme");
  else root.dataset.theme = displayPreferences.theme;
  if (displayPreferences.motion === "system") root.removeAttribute("data-motion");
  else root.dataset.motion = displayPreferences.motion;

  if (persist) writeStorage(DISPLAY_PREFERENCES_KEY, JSON.stringify(displayPreferences));
  syncSettingsForm();
}

function updateDisplayPreference(key, value) {
  if (!DISPLAY_PREFERENCE_VALUES[key]?.includes(value)) return;
  displayPreferences = normalizeDisplayPreferences({ ...displayPreferences, [key]: value });
  applyDisplayPreferences({ persist: true });
}

function resetDisplayPreferences() {
  displayPreferences = { ...DISPLAY_PREFERENCE_DEFAULTS };
  removeStorage(DISPLAY_PREFERENCES_KEY);
  applyDisplayPreferences();
  toast(t("settings.resetComplete"));
}

const state = {
  provider: "all",
  view: "overview",
  shown: {},
  overviewRange: "7d",
  customRange: null,
  customRangeLoading: false,
  customRangeError: "",
  detailRange: "30d",
  detailDimension: "model",
  filters: {},
  scanning: false, // what the service told last of a scan
  asksScan: false, // whether the page waits for one
  hourlyDate: "",
  // The day and the hour of the hourly chart, and the day of the calendar, move
  // on with the clock unless they were picked.
  hourlyPicked: false,
  hourlyPointPicked: false,
  dayPicked: false,
  hour: "",
  hourlyNavigationDirection: 0,
  hourlyPoints: [],
  hourlyPointDate: "",
  pulsePoints: [],
  pulseDate: "",
  monthCursor: null,
  selectedDate: "",
  monthReport: null,
  dailyInitialSelection: true,
  pricing: null,
  pricingProvider: "codex",
  pricingSave: null,
  filterOptions: null,
  dataRevision: null,
  pendingDataRefresh: false,
  sessionSearch: "",
  sessionView: "list", treeOffset: 0, treeItems: [], treeCollapsed: new Set(),
  limitsDays: 7,
  limitsCustom: null,
  limitsRequested: null,
  limitsOverviewShown: false,
  limitsHiddenSeries: new Set(),
  limitsShowUnknown: false,
  limitsKind: "fiveHour",
  limitsAccount: null,
  limitsHistoryLimit: {},
  limits: null,
  requestSerial: { overview: 0, hourly: 0, hourlyContext: 0, daily: 0, day: 0, breakdown: 0, sessions: 0, limits: 0, filters: 0, pricing: 0 }
};

const responseCache = new Map();
const inflightRequests = new Map();
const DATA_CACHE_TTL = 5 * 60_000;
const DATA_CACHE_SIZE = 128;
const VISIBLE_STATUS_POLL_MS = 30_000;
const HIDDEN_STATUS_POLL_MS = 10 * 60_000;
const TREE_PAGE = 20;
const LIST_SHOWN = 100;
const WARNINGS_SHOWN = 200;
// The name the service gives to usage without one.
const UNKNOWN = "未知";
const nameText = (name) => name === UNKNOWN ? t("common.unknown") : name;
let cacheGeneration = 0;
let statusPollTimer = null;
let statusPollRunning = false;
let sessionSearchTimer = null;
let hourlyContextTimer = null;

const reducedMotion = () => displayPreferences.motion === "reduce" || window.matchMedia("(prefers-reduced-motion: reduce)").matches;
const pad2 = (value) => String(value).padStart(2, "0");
const dateKey = (date) => `${date.getFullYear()}-${pad2(date.getMonth() + 1)}-${pad2(date.getDate())}`;
const dateFromKey = (value) => {
  const [year, month, day] = String(value).split("-").map(Number);
  return new Date(year, month - 1, day);
};
const addDays = (value, amount) => {
  const date = typeof value === "string" ? dateFromKey(value) : new Date(value);
  date.setDate(date.getDate() + amount);
  return date;
};
let measurementTimezone = Intl.DateTimeFormat().resolvedOptions().timeZone;
const isDateKey = (value) => /^\d{4}-\d{2}-\d{2}$/.test(value || "") && dateKey(dateFromKey(value)) === value;
const measuredMinute = (date) => {
  const parts = Object.fromEntries(new Intl.DateTimeFormat("en-CA", {
    timeZone: measurementTimezone, year: "numeric", month: "2-digit", day: "2-digit",
    hour: "2-digit", minute: "2-digit", hourCycle: "h23"
  }).formatToParts(date).map((part) => [part.type, part.value]));
  return `${parts.year}-${parts.month}-${parts.day}T${parts.hour}:${parts.minute}`;
};
const measuredDateKey = (date) => measuredMinute(date).slice(0, 10);
const todayKey = () => measuredDateKey(new Date());
// When a calendar day starts in the measurement time zone, whichever offset
// is in effect then and even when clocks skip its midnight.
function measuredDayStart(key) {
  const midnight = Date.parse(`${key}T00:00:00Z`);
  const offsetAt = (time) => Date.parse(`${measuredMinute(new Date(time))}:00Z`) - time;
  const starts = [midnight - 86400_000, midnight + 86400_000].map((near) => midnight - offsetAt(near));
  return new Date(Math.min(...starts.filter((start) => measuredDateKey(new Date(start)) === key)));
}
const monthStart = (date) => new Date(date.getFullYear(), date.getMonth(), 1);
const currentMonth = () => monthStart(dateFromKey(todayKey()));
state.monthCursor = currentMonth();
const emptyUsage = () => ({ input: 0, cached_input: 0, cache_write_input: 0, output: 0, reasoning_output: 0, total: 0 });
const usageTotal = (usage = {}) => Number(usage.total || (Number(usage.input || 0) + Number(usage.output || 0)) || 0);

function latestCompleteHour(now = new Date()) {
  const minutes = Number(measuredMinute(now).slice(-2));
  return new Date(Math.floor(now.getTime() / 60_000) * 60_000 - minutes * 60_000 - 3600_000);
}

function normalizeHourlyDate(value, now = new Date()) {
  return isDateKey(value) && value <= measuredDateKey(now) ? value : measuredDateKey(latestCompleteHour(now));
}

function hourlyWindow(selectedDate = state.hourlyDate, now = new Date()) {
  const date = normalizeHourlyDate(selectedDate, now);
  const chartStart = measuredDayStart(date);
  const chartEnd = date === measuredDateKey(now)
    ? new Date(latestCompleteHour(now).getTime() + 3600_000)
    : measuredDayStart(dateKey(addDays(date, 1)));
  return {
    date,
    chartStart,
    chartEnd,
    completeHours: Math.max(0, Math.round((chartEnd.getTime() - chartStart.getTime()) / 60 / 60_000))
  };
}

function formatClock(value) {
  return value.toLocaleTimeString(i18n.getLocale(), { hour: "2-digit", minute: "2-digit", hour12: false, timeZone: measurementTimezone });
}

function formatHourWindow(start, end) {
  const dateTime = (value) => `${i18n.formatDate(value, { month: "short", day: "numeric", timeZone: measurementTimezone })} ${formatClock(value)}`;
  return `${dateTime(start)}–${measuredDateKey(start) === measuredDateKey(end) ? formatClock(end) : dateTime(end)}`;
}

function fillCompleteHours(rawPoints, windows) {
  const byHour = new Map((rawPoints || []).map((point) => [new Date(point.time).getTime(), point]));
  return Array.from({ length: windows.completeHours }, (_, index) => {
    const start = new Date(windows.chartStart.getTime() + index * 60 * 60_000);
    const existing = byHour.get(start.getTime());
    return { date: start.toISOString(), start, usage: existing?.usage || emptyUsage(), modes: existing?.modes };
  });
}

function rangeBounds(range) {
  if (range === "custom") {
    if (state.filters.date) return {};
    const { since, until } = state.customRange;
    return { since, until, label: `${since.replace("T", " ")} → ${until.replace("T", " ")}` };
  }
  if (range === "all") return { label: rangeLabel("all") };
  const today = dateFromKey(todayKey());
  const days = range === "today" ? 1 : range === "7d" ? 7 : 30;
  return {
    since: dateKey(addDays(today, -(days - 1))),
    until: dateKey(addDays(today, 1)),
    label: rangeLabel(range)
  };
}

function syncCustomRangeControls() {
  const active = state.overviewRange === "custom" && !state.filters.date;
  $("#customRangeForm").hidden = !active;
  $("#overviewExactTotal").hidden = !active;
  $("#customRangeHint").textContent = t("range.hint", { zone: measurementTimezone });
  const pending = state.customRange && ($("#rangeStart").value !== state.customRange.since || $("#rangeEnd").value !== state.customRange.until);
  const status = $("#customRangeStatus");
  status.textContent = pending ? t("range.pending") : state.customRangeLoading ? t("range.querying") : "";
  status.hidden = !status.textContent;
  $("#queryRange").disabled = state.customRangeLoading;
  $("#customRangeError").textContent = state.customRangeError;
  $("#customRangeError").hidden = !state.customRangeError;
}

function openCustomRange() {
  if (!state.customRange) {
    const now = new Date();
    state.customRange = { since: measuredMinute(new Date(now.getTime() - 60 * 60_000)), until: measuredMinute(now) };
    if (state.customRange.since >= state.customRange.until) {
      state.customRange.since = measuredMinute(new Date(now.getTime() - 24 * 60 * 60_000));
    }
  }
  $("#rangeStart").value = state.customRange.since;
  $("#rangeEnd").value = state.customRange.until;
  state.customRangeError = "";
}

function queryCustomRange(event) {
  event.preventDefault();
  if (!$("#customRangeForm").reportValidity()) return;
  const since = $("#rangeStart").value;
  const until = $("#rangeEnd").value;
  if (since >= until) {
    state.customRangeError = t("range.orderError");
    syncCustomRangeControls();
    $("#rangeEnd").focus();
    return;
  }
  state.customRange = { since, until };
  state.customRangeError = "";
  state.pulseDate = "";
  loadOverview();
}

function syncRangeControls() {
  syncCustomRangeControls();
  const selectedDate = state.filters.date || "";
  markChosen($$("[data-overview-range]"), (button) => !selectedDate && button.dataset.overviewRange === state.overviewRange, { aria: "aria-pressed", roving: false });
  markChosen($$("[data-detail-range]"), (button) => !selectedDate && button.dataset.detailRange === state.detailRange, { aria: "aria-pressed", roving: false });
  const picker = $("#detailDatePicker");
  picker.value = selectedDate;
  picker.max = todayKey();
  $(".details-date-picker").classList.toggle("selected", Boolean(selectedDate));
  $("#detailDateLabel").textContent = selectedDate
    ? i18n.formatDate(dateFromKey(selectedDate), { year: "numeric", month: "short", day: "numeric" })
    : t("details.pickDate");
}

function monthBounds(cursor = state.monthCursor) {
  const start = new Date(cursor.getFullYear(), cursor.getMonth(), 1);
  const end = new Date(cursor.getFullYear(), cursor.getMonth() + 1, 1);
  return { since: dateKey(start), until: dateKey(end) };
}

function currentBounds() {
  if (state.view === "daily") return monthBounds();
  if (state.view === "details") return rangeBounds(state.detailRange);
  return rangeBounds(state.overviewRange);
}

const formatToken = (value = 0) => i18n.formatToken(value);
const fullToken = (value = 0) => i18n.formatNumber(Number(value || 0));
const formatUSD = (value = "0") => {
  const amount = Number(value || 0);
  if (!Number.isFinite(amount)) return "—";
  const digits = amount >= 1 ? 2 : amount >= .01 ? 3 : 6;
  return `$${amount.toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: digits })}`;
};
// A share below 100% is never rounded up to it.
const belowFull = (percent) => percent < 100 ? Math.min(percent, 99.9) : percent;
const formatPercent = (value = 0) => `${belowFull(Number(value || 0) * 100).toFixed(1)}%`;
const localTime = (value) => value ? i18n.formatDateTime(value, {timeZone:measurementTimezone}) : "—";
const shortId = (value = "") => value.length > 18 ? `${value.slice(0, 8)}…${value.slice(-6)}` : value || "—";
const shortPath = (value = "") => {
  const parts = String(value).split(/[\\/]/).filter(Boolean);
  return parts.at(-1) || value || t("common.notRecorded");
};
const escapeHTML = (value = "") => String(value).replace(/[&<>"']/g, (char) => ({
  "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;"
}[char]));
const confidenceLabel = (value) => {
  if (!value) return "—";
  const key = `confidence.${value}`;
  const translated = t(key);
  return translated === key ? value : translated;
};

async function api(path, options = {}) {
  const method = String(options.method || "GET").toUpperCase();
  const cacheable = method === "GET" && !/^\/api\/v1\/(status|warnings|updates|limits)/.test(path);
  const requestGeneration = cacheGeneration;
  const key = `${requestGeneration}:${method} ${path}`;
  if (cacheable) {
    const cached = responseCache.get(key);
    responseCache.delete(key);
    if (cached?.expires > Date.now()) {
      responseCache.set(key, cached); // the one used last at the end
      return cached.payload;
    }
    if (inflightRequests.has(key)) return inflightRequests.get(key);
  }
  const request = (async () => {
    let response, body;
    try {
      response = await fetch(path, { cache: "no-store", ...options });
      body = await response.text();
    } catch {
      throw new Error(t("machine.noService"));
    }
    let payload = null;
    if (body) {
      try { payload = JSON.parse(body); } catch { payload = body; }
    }
    if (!response.ok) {
      const message = payload && typeof payload === "object" ? payload.error : payload;
      const error = new Error(serverText(message) || `${response.status} ${response.statusText}`);
      error.status = response.status;
      error.payload = payload;
      throw error;
    }
    if (cacheable && requestGeneration === cacheGeneration) {
      responseCache.set(key, { payload, expires: Date.now() + DATA_CACHE_TTL });
      if (responseCache.size > DATA_CACHE_SIZE) responseCache.delete(responseCache.keys().next().value);
    }
    return payload;
  })();
  if (cacheable) inflightRequests.set(key, request);
  try {
    return await request;
  } finally {
    if (cacheable) inflightRequests.delete(key);
  }
}

const send = (path, body, method = "POST") => api(path, { method, headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });

function invalidateDataCache() {
  cacheGeneration += 1;
  responseCache.clear();
}

function filterQuery(extra = {}, filters = state.filters) {
  const query = new URLSearchParams();
  const values = { ...filters, ...extra };
  if (values.date) {
    if (/^\d{4}-\d{2}-\d{2}$/.test(String(values.since || ""))) delete values.since;
    if (/^\d{4}-\d{2}-\d{2}$/.test(String(values.until || ""))) delete values.until;
  }
  for (const [key, value] of Object.entries(values)) {
    if (key === "label") continue;
    if (value !== undefined && value !== null && value !== "") query.set(key, value);
  }
  return query.toString();
}

function apiURL(path, extra = {}, filters = state.filters) {
  const query = filterQuery({ ...extra, provider: state.provider === "all" ? "" : state.provider }, filters);
  return query ? `${path}?${query}` : path;
}

function modesFor(row = {}) {
  if (row.modes) return row.modes;
  const usage = row.usage || emptyUsage();
  return { regular: usage, fast: emptyUsage(), unknown: usage };
}
// The tokens of the modes that were sped up. The usage of Fast holds that of
// Ultrafast, which is named only where there is some.
function acceleratedText(row = {}) {
  const { fast, ultrafast } = modesFor(row);
  const ultra = usageTotal(ultrafast);
  return `Fast ${formatToken(usageTotal(fast) - ultra)}` + (ultra ? ` / Ultrafast ${formatToken(ultra)}` : "");
}
function modeText(row = {}) {
  return `${t("mode.totalTokens")} ${formatToken(usageTotal(row.usage))} / ${acceleratedText(row)}`;
}
function modeDetail(row = {}, compact = false) {
  const fast = `<span class="mode-fast">${acceleratedText(row)}</span>`;
  return compact ? fast : `<span>${t("mode.regular")} ${formatToken(usageTotal(modesFor(row).regular))}</span> / ${fast}`;
}
function costRulesDate(report = {}) {
  const date = (value) => /^\d{4}-\d{2}-\d{2}$/.test(value || "")
    ? i18n.formatDate(dateFromKey(value), {year: "numeric", month: "long", day: "numeric"}) : "—";
  // The catalog dates describe Codex rates; other sources use their own cards.
  const codexRules = t("mode.ruleDates", {apiDate: date(report.catalog_as_of), fastDate: date(report.fast_rules_as_of)});
  if (state.provider === "codex") return codexRules;
  if (state.provider === "all") return `${codexRules} ${t("provider.note")}`;
  return t("provider.note");
}
function costModes(estimate = {}) {
  const ultra = Number(estimate.ultrafast_mode_usd || 0);
  return `${t("mode.regular")} ${formatUSD(estimate.regular_mode_usd ?? estimate.usd ?? 0)} / Fast ${formatUSD(Number(estimate.fast_mode_usd || 0) - ultra)}`
    + (ultra ? ` / Ultrafast ${formatUSD(ultra)}` : "");
}

function estimateTokens(estimate = {}) {
  return Number(estimate.priced_tokens || 0) + Number(estimate.unpriced_tokens || 0);
}

function estimateLabel(estimate = {}) {
  const total = estimateTokens(estimate);
  if (!total) return t("dynamic.estimateNone");
  const base = t("dynamic.priced", { coverage: formatPercent(estimate.coverage_ratio) });
  return estimate.unpriced_tokens ? `${base} · ${t("dynamic.unpricedSuffix", { tokens: formatToken(estimate.unpriced_tokens) })}` : base;
}

function estimateDisplay(estimate = {}) {
  return estimateTokens(estimate) ? formatUSD(estimate.usd) : "—";
}

// Prefer the translated label for a known reason kind over the service text.
function reasonText(kind, detail) {
  const key = `reason.${kind}`;
  const translated = t(key);
  return translated === key ? serverText(detail) || kind : translated;
}

const joinList = (items) => items.join(i18n.getLocale() === "en" ? ", " : "、");
const reasonSummary = (estimate = {}) => joinList([...new Set((estimate.reasons || []).map((reason) => reasonText(reason.kind)))]);

function toast(message, isError = false) {
  const node = $("#toast");
  node.textContent = message;
  node.classList.toggle("error", isError);
  node.classList.remove("hidden");
  clearTimeout(toast.timer);
  toast.timer = setTimeout(() => node.classList.add("hidden"), 4200);
}

const toldFailures = new Set();

// What could not be loaded is asked for again with the next look at the status,
// and is told once until all is there.
function loadFailed(message) {
  state.pendingDataRefresh = true;
  if (toldFailures.has(message)) return;
  toldFailures.add(message);
  toast(message, true);
}

// The counts of a usage by category, and how much of its input came from the
// cache, cut off to two decimals.
function tokenMetrics(usage, reasoning = "Reasoning") {
  const input = Number(usage.input || 0);
  const cached = Number(usage.cached_input || 0);
  const known = input > 0 && cached >= 0 && cached <= input;
  const count = (key, label, value) => ({ key, label, text: formatToken(value), title: fullToken(value) });
  return [
    count("Input", "Input", usage.input), count("Cached", "Cached", usage.cached_input),
    {
      key: "CacheHitRate", label: t("usage.cacheHitRate"),
      text: known ? `${(Math.floor(cached * 10_000 / input) / 100).toFixed(2)}%` : "—",
      title: known ? t("usage.cacheHitRatio", { cached: fullToken(cached), input: fullToken(input) }) : t("usage.cacheHitUnavailable")
    },
    count("CacheWrite", "Cache Write", usage.cache_write_input), count("Output", "Output", usage.output),
    count("Reasoning", reasoning, usage.reasoning_output)
  ];
}

// Marks the chosen one of a group of buttons. A group the arrow keys go
// through keeps only that one in the tab order.
function markChosen(buttons, isChosen, { name = "selected", aria = "aria-selected", roving = true } = {}) {
  for (const button of buttons) {
    const chosen = isChosen(button);
    button.classList.toggle(name, chosen);
    button.setAttribute(aria, String(chosen));
    if (roving) button.tabIndex = chosen ? 0 : -1;
  }
}

// The place in a row of count buttons a key moves to, or undefined for a key
// that does not move.
function keyTarget(event, current, count, { wrap = false } = {}) {
  const step = { ArrowLeft: -1, ArrowRight: 1 }[event.key];
  const next = event.key === "Home" ? 0 : event.key === "End" ? count - 1 : step && current + step;
  if (next === undefined) return undefined;
  event.preventDefault();
  return wrap ? (next + count) % count : Math.max(0, Math.min(count - 1, next));
}

// Whether the service answers. While it does not, what the page shows is what it
// was at the last answer.
function showService(answers) {
  $("#sourceDot").className = `status-dot ${answers ? "live" : "warn"}`;
  $("#machineState").textContent = t(answers ? "machine.current" : "machine.noService");
}

// A scan is asked for once at a time, whoever asked for the one that runs.
function showScanning() {
  const scanning = state.asksScan || state.scanning;
  $("#scanButton").disabled = $("#confirmRebuild").disabled = scanning;
  $(".scan-icon").classList.toggle("spin", scanning);
}

async function loadStatus() {
  let payload;
  try {
    payload = await api("/api/v1/status");
  } catch (error) {
    showService(false);
    state.scanning = false;
    showScanning();
    throw error;
  }
  showService(true);
  state.scanning = Boolean(payload.scanning);
  showScanning();
  const status = payload.status || {};
  if (status.accounting_timezone && status.accounting_timezone !== measurementTimezone) {
    measurementTimezone = status.accounting_timezone;
    if (state.dailyInitialSelection) state.monthCursor = currentMonth();
  }
  syncCustomRangeControls();
  const revision = status.data_revision == null ? null : String(status.data_revision);
  const changed = (state.dataRevision !== null && revision !== null && revision !== state.dataRevision) || (state.pricingRevision != null && payload.pricing_revision != null && state.pricingRevision !== payload.pricing_revision);
  state.pricingRevision = payload.pricing_revision;
  if (changed) {
    invalidateDataCache();
    state.filterOptions = null;
  }
  state.dataRevision = revision;
  state.status = payload;
  renderStatus();
  return changed;
}

// Shows what the service told last of itself.
function renderStatus() {
  const { status = {}, version, ledgers } = state.status;
  $("#measurementTimezone").textContent = t("time.measurement", {zone:measurementTimezone});
  const machine = status.machine || {};
  const machineName = machine.label || machine.hostname || t("common.localMachine");
  $("#machineLabel").textContent = machineName;
  $("#machinePill").title = t("dynamic.machineAria", { machine: machineName });
  $("#machinePill").setAttribute("aria-label", t("dynamic.machineAria", { machine: machineName }));
  $("#machineId").textContent = shortId(machine.id || "");
  $("#machineId").title = machine.id || "";
  $("#lastScan").textContent = localTime(status.last_scan);
  $("#versionLabel").textContent = `v${version || "—"}`;

  const notes = [];
  if (status.warning_count) notes.push(t("dynamic.warningCount", { count: i18n.formatNumber(status.warning_count) }));
  for (const home of status.codex_homes || []) {
    if (home.warning) notes.push(serverText(home.warning));
  }
  for (const { label, problems } of ledgers || []) {
    for (const problem of problems || []) notes.push(t("dynamic.sourceProblem", { source: label, problem: serverText(problem) }));
  }
  $("#coverageBanner").classList.toggle("hidden", !notes.length);
  $("#coverageText").textContent = [...new Set(notes)].join(i18n.getLocale() === "en" ? "; " : "；");
}

// Sets a field of the filter form. A list that does not hold the value, or was
// not loaded yet, takes it in: it could not be kept otherwise.
function setField(field, value) {
  field.value = value;
  if (field.value === value || !field.options) return;
  field.add(new Option(value, value));
  field.value = value;
}

function hydrateSelect(selector, items, placeholder) {
  const select = $(selector);
  const selected = select.value;
  const values = (items || []).filter((value) => value !== UNKNOWN);
  select.innerHTML = `<option value="">${escapeHTML(placeholder)}</option>${values.map((value) => `<option value="${escapeHTML(value)}">${escapeHTML(value)}</option>`).join("")}`;
  setField(select, selected);
}

function renderFilterOptions() {
  if (!state.filterOptions) return;
  hydrateSelect("#filterModel", state.filterOptions.models, t("filter.allModels"));
  hydrateSelect("#filterSource", state.filterOptions.sources, t("filter.allSources"));
  hydrateSelect("#filterProject", state.filterOptions.projects, t("filter.allProjects"));
}

async function loadFilterOptions({ force = false } = {}) {
  if (state.filterOptions && !force) {
    renderFilterOptions();
    return;
  }
  const provider = state.provider;
  const serial = ++state.requestSerial.filters;
  const current = () => serial === state.requestSerial.filters && provider === state.provider;
  try {
    const options = await api(`/api/v1/dimensions?provider=${encodeURIComponent(provider)}`);
    if (!current()) return;
    state.filterOptions = options;
    renderFilterOptions();
  } catch (error) {
    if (current()) toast(t("dynamic.filterLoadError", { error: error.message }), true);
  }
}

function renderFilterChips() {
  const entries = Object.entries(state.filters).filter(([, value]) => value);
  $("#filterContext").classList.toggle("hidden", entries.length === 0);
  $("#filterCount").classList.toggle("hidden", entries.length === 0);
  $("#filterCount").textContent = entries.length;
  $("#filterChips").innerHTML = entries.map(([key, value]) => {
    const display = key === "date" ? i18n.formatDate(dateFromKey(value), { year: "numeric", month: "short", day: "numeric" })
      : key === "project" ? shortPath(value)
      : key === "mode" ? t(`mode.${value}`)
      : key === "billing" ? t(`billing.${value}`)
      : key === "confidence" ? confidenceLabel(value)
        : key === "session_id" ? shortId(value) : value;
    const label = fieldLabel(key);
    return `<span class="filter-chip" title="${escapeHTML(value)}"><span>${escapeHTML(label)} · ${escapeHTML(display)}</span><button class="pressable" type="button" data-remove-filter="${escapeHTML(key)}" aria-label="${escapeHTML(t("dynamic.removeFilter", { label }))}">×</button></span>`;
  }).join("");
  $$('[data-remove-filter]').forEach((button) => button.addEventListener("click", () => {
    delete state.filters[button.dataset.removeFilter];
    filtersChanged();
  }));
  syncRangeControls();
}

function syncFilterForm() {
  for (const [key, meta] of Object.entries(FILTER_FIELDS)) setField($(meta.selector), state.filters[key] || "");
  $("#filterDate").max = todayKey();
}

function resetDataSelections() {
  const date = state.filters.date || "";
  // Nothing on any view is of what is selected now.
  state.shown = {};
  state.monthReport = null;
  state.hourlyPointDate = "";
  state.pulseDate = "";
  state.selectedDate = date;
  state.dayPicked = Boolean(date);
  state.dailyInitialSelection = !date;
  state.requestSerial.day += 1;
  if (date) {
    state.hourlyDate = date;
    state.hourlyPicked = true;
    state.monthCursor = monthStart(dateFromKey(date));
  }
}

// Shows the filters as they now are and loads what they select.
function filtersChanged() {
  resetDataSelections();
  syncFilterForm();
  renderFilterChips();
  loadCurrentView();
}

function applyFiltersFromForm() {
  if (!$("#filterForm").reportValidity()) return;
  // What the form has no field for, a chosen session, stays.
  const filters = Object.fromEntries(Object.entries(state.filters).filter(([key]) => !FILTER_FIELDS[key]));
  for (const [key, meta] of Object.entries(FILTER_FIELDS)) {
    const value = $(meta.selector).value;
    if (value) filters[key] = value;
  }
  state.filters = filters;
  closeDialog($("#filterSheet"));
  filtersChanged();
}

function setLoading(element, label = null) {
  if (label !== null || !element.textContent.trim()) element.textContent = label ?? "—";
  element.classList.add("loading");
}

function showMessage(selector, message) {
  $(selector).innerHTML = `<div class="empty-state">${escapeHTML(message)}</div>`;
}

// Whether what a part of the page shows stays while it is asked for again: only
// what has arrived does, not the text that it is loading.
function keepShown(part, preserve) {
  state.shown[part] = Boolean(preserve && state.shown[part]);
  return state.shown[part];
}

function clearOverviewSummary() {
  $("#overviewTotal").textContent = "—";
  $("#overviewTotal").title = "";
  $("#overviewTotal").classList.remove("loading");
  for (const selector of ["#overviewExactTotal", "#overviewTokenModes", "#overviewTokenBreakdown"]) $(selector).textContent = "";
}

// Without a message of what went wrong, the estimate is still to come.
function clearOverviewCost(message = "") {
  $("#overviewCost").textContent = "—";
  $("#overviewCost").classList.remove("loading");
  $("#overviewCostModes").textContent = "";
  $("#overviewCostNote").textContent = $("#overviewCostNote").title = "";
  $("#overviewCoverage").textContent = message ? "—" : t("overview.estimating");
  $("#overviewCoverageBar").style.width = "0%";
  renderPulse([]);
  renderOverviewModels([]);
  if (!message) return;
  showMessage("#pulseBelt", message);
  showMessage("#overviewModels", message);
}

async function loadOverview({ preserve = false } = {}) {
  const serial = ++state.requestSerial.overview;
  const keep = keepShown("overview", preserve);
  const bounds = rangeBounds(state.overviewRange);
  const custom = state.overviewRange === "custom" && !state.filters.date;
  state.customRangeLoading = custom;
  state.customRangeError = "";
  syncCustomRangeControls();
  $("#overviewSubtitle").textContent = state.filters.date
    ? i18n.formatDate(dateFromKey(state.filters.date), { year: "numeric", month: "long", day: "numeric" })
    : bounds.label;
  if (!keep) {
    if (custom) {
      clearOverviewSummary();
      clearOverviewCost();
    }
    setLoading($("#overviewTotal"));
    setLoading($("#overviewCost"));
  }
  loadHourlyUsage();
  $("#view-overview").setAttribute("aria-busy", "true");
  let failure = "";
  const ask = async (url, render, clear) => {
    try {
      const answer = await api(url);
      if (serial === state.requestSerial.overview) render(answer);
    } catch (error) {
      const message = t("dynamic.overviewError", { error: error.message });
      failure ||= message;
      if (!keep && serial === state.requestSerial.overview) clear(message);
    }
  };
  await Promise.all([
    ask(apiURL("/api/v1/summary", bounds), renderOverviewSummary, clearOverviewSummary),
    ask(apiURL("/api/v1/cost-estimate", { ...bounds, ...(custom ? { fill_days: "0" } : {}) }), renderOverviewCost, clearOverviewCost)
  ]);
  if (serial !== state.requestSerial.overview) return;
  $("#view-overview").removeAttribute("aria-busy");
  state.customRangeLoading = false;
  if (!failure) state.shown.overview = true;
  else if (custom) {
    state.customRangeError = failure;
    state.pendingDataRefresh = true;
  } else loadFailed(failure);
  syncCustomRangeControls();
}

// The hours on screen, of whatever day, stay until those asked for are there.
async function loadHourlyUsage() {
  const serial = ++state.requestSerial.hourly;
  clearTimeout(hourlyContextTimer);
  state.requestSerial.hourlyContext += 1;
  const latest = normalizeHourlyDate("");
  if (!state.hourlyPicked && latest > state.hourlyDate) state.hourlyDate = latest;
  let windows = hourlyWindow();
  state.hourlyDate = windows.date;
  syncHourlyNavigator(windows);
  const chart = $("#hourlyChart");
  const summary = $(".hourly-summary");
  const context = $("#hourlyContext");
  if (!state.shown.hourly) {
    setLoading($("#hourlyTotal"));
    $("#hourlyLedger").innerHTML = `<span class="hourly-placeholder">${escapeHTML(t("common.loading"))}</span>`;
    setLoading($("#hourlyCost"));
    $("#hourlyCostNote").textContent = t("hourly.costNote");
    $("#hourlyModels").innerHTML = `<span class="hourly-placeholder">${escapeHTML(t("common.loading"))}</span>`;
    $("#hourlyCostCoverage").textContent = "—";
    $("#hourlyCostCoverageNote").textContent = "—";
    $("#hourlyLine").innerHTML = "";
    $("#hourlyAxis").innerHTML = "";
    $("#hourlyPoints").innerHTML = `<div class="empty-state">${escapeHTML(t("common.loading"))}</div>`;
  } else {
    chart.classList.add("is-updating");
    summary.classList.add("is-updating");
    context.classList.add("is-updating");
  }
  summary.setAttribute("aria-busy", "true");
  $("#trendHourlyPane").setAttribute("aria-busy", "true");
  try {
    const series = await api(apiURL("/api/v1/timeseries", {
      date: windows.date, bucket: "hour", complete_hours: 1
    }));
    if (serial !== state.requestSerial.hourly) return;
    if (series.window) { windows = { date:series.window.date,chartStart:new Date(series.window.start),chartEnd:new Date(series.window.end),completeHours:series.window.complete_hours }; }
    state.hourlyWindow = windows;
    syncHourlyNavigator(windows);
    state.hourlyPoints = fillCompleteHours(series.points || [], windows);
    state.shown.hourly = windows.date;
    renderHourlyUsage(state.hourlyPoints, windows);
    animateHourlyChart(state.hourlyNavigationDirection);
    state.hourlyNavigationDirection = 0;
    prefetchHourlyNeighbors(windows);
  } catch (error) {
    if (serial === state.requestSerial.hourly) {
      const message = t("dynamic.hourlyError", { error: error.message });
      state.hourlyNavigationDirection = 0;
      // What the chart shows of the same day stays.
      if (state.shown.hourly === windows.date) {
        syncHourlyNavigator(state.hourlyWindow);
        finishHourlyContextUpdate();
      } else {
        state.shown.hourly = "";
        state.hourlyWindow = windows;
        state.hourlyPoints = [];
        renderHourlyLine([], message);
      }
      loadFailed(message);
    }
  } finally {
    if (serial === state.requestSerial.hourly) {
      chart.classList.remove("is-updating");
      summary.classList.remove("is-updating");
      summary.removeAttribute("aria-busy");
      $("#trendHourlyPane").removeAttribute("aria-busy");
    }
  }
}

function syncHourlyNavigator(windows) {
  const picker = $("#hourlyDatePicker");
  picker.value = windows.date;
  picker.max = todayKey();
  syncDatePickerDisplay("hourlyDate", windows.date);
  $("#nextHourDay").disabled = windows.date >= todayKey();
  $("#currentHourDay").disabled = windows.date === todayKey();
  const displayDate = i18n.formatDate(dateFromKey(windows.date), { year: "numeric", month: "long", day: "numeric" });
  $("#hourlyCaption").textContent = t("hourly.completeHours", { date: displayDate, count: windows.completeHours });
  $("#hourlyPoints").setAttribute("aria-label", t("hourly.rulerAria", { date: displayDate }));
}

function prefetchHourlyNeighbors(windows) {
  const dates = [dateKey(addDays(windows.date, -1)), dateKey(addDays(windows.date, 1))]
    .filter((value) => value <= todayKey());
  for (const date of dates) {
    api(apiURL("/api/v1/timeseries", {
      date, complete_hours: 1, bucket: "hour"
    })).catch(() => {});
  }
}

function animateHourlyChart(direction) {
  const chart = $("#hourlyChart");
  chart.classList.remove("enter-previous", "enter-next", "is-updating");
  if (!direction || reducedMotion()) return;
  chart.classList.add(direction < 0 ? "enter-previous" : "enter-next");
  requestAnimationFrame(() => requestAnimationFrame(() => chart.classList.remove("enter-previous", "enter-next")));
}

function navigateHourlyDate(value, direction = 0) {
  const next = normalizeHourlyDate(value);
  state.hourlyPicked = true;
  if (next === state.hourlyDate && state.shown.hourly === next) {
    syncHourlyNavigator(hourlyWindow(next));
    return;
  }
  state.hourlyNavigationDirection = direction || (next < state.hourlyDate ? -1 : 1);
  state.hourlyDate = next;
  state.hourlyPointDate = "";
  syncHourlyNavigator(hourlyWindow(next));
  loadHourlyUsage();
}

// Without a point, note is why there is none.
function renderHourlySelection(point, note) {
  const totalNode = $("#hourlyTotal");
  if (!point) {
    $("#hourlyModes").innerHTML = "";
    $("#hourlyWindowLabel").textContent = "—";
    totalNode.textContent = "—";
    totalNode.removeAttribute("title");
    totalNode.classList.remove("loading");
    $("#hourlyLedger").innerHTML = `<span class="hourly-placeholder">${escapeHTML(note)}</span>`;
    return;
  }
  const usage = point.usage || emptyUsage();
  const total = usageTotal(usage);
  $("#hourlyModes").innerHTML = modeDetail(point);
  $("#hourlyWindowLabel").textContent = formatHourWindow(point.start, new Date(point.start.getTime() + 60 * 60_000));
  totalNode.textContent = formatToken(total);
  totalNode.title = `${fullToken(total)} Total Token`;
  totalNode.classList.remove("loading");
  $("#hourlyLedger").innerHTML = tokenMetrics(usage).map(({ key, label, text, title }) =>
    `<span><small title="${escapeHTML(label)}">${escapeHTML(label)}</small><strong id="hourly${key}" title="${escapeHTML(title)}">${text}</strong></span>`).join("");
}

function finishHourlyContextUpdate() {
  const context = $("#hourlyContext");
  context.classList.remove("is-updating");
  context.removeAttribute("aria-busy");
}

function renderHourlyContext(report, point) {
  const estimate = report?.summary || {};
  const pointUsage = point?.usage || emptyUsage();
  const hasUsage = usageTotal(pointUsage) > 0 || estimateTokens(estimate) > 0;
  const pricedTokens = Number(estimate.priced_tokens || 0);
  const costNode = $("#hourlyCost");
  costNode.textContent = !hasUsage ? formatUSD(0)
    : estimateTokens(estimate) && !pricedTokens ? t("dynamic.unpriced")
      : estimateDisplay(estimate);
  costNode.title = hasUsage ? `${formatUSD(estimate.usd)} · ${estimateLabel(estimate)}` : t("hourly.noUsage");
  costNode.classList.remove("loading");
  const reasons = reasonSummary(estimate);
  $("#hourlyCostNote").textContent = `${costModes(estimate)}`;
  $("#hourlyCostNote").title = reasons || costRulesDate(report);

  const models = (report?.models || []).filter((item) => usageTotal(item.usage) > 0);
  const visibleModels = models.slice(0, 3);
  $("#hourlyModels").innerHTML = visibleModels.length ? visibleModels.map((item) => {
    const tokens = usageTotal(item.usage);
    const modelEstimate = item.estimate || {};
    const modelCost = estimateTokens(modelEstimate) && !Number(modelEstimate.priced_tokens || 0)
      ? t("dynamic.unpriced") : estimateDisplay(modelEstimate);
    return `<span class="hourly-model-chip" title="${escapeHTML(`${nameText(item.key)} · ${fullToken(tokens)} Token · ${modelCost}`)}"><strong>${escapeHTML(nameText(item.key))}</strong><small>${escapeHTML(`${formatToken(tokens)} · ${modelCost}`)}</small></span>`;
  }).join("") + (models.length > visibleModels.length ? `<span class="hourly-model-more">${escapeHTML(t("hourly.moreModels", { count: i18n.formatNumber(models.length - visibleModels.length) }))}</span>` : "")
    : `<span class="hourly-placeholder">${escapeHTML(t("hourly.noModels"))}</span>`;

  $("#hourlyCostCoverage").textContent = hasUsage ? formatPercent(estimate.coverage_ratio) : "—";
  $("#hourlyCostCoverageNote").textContent = !hasUsage ? t("hourly.noUsage")
    : Number(estimate.unpriced_tokens || 0) > 0
      ? t("dynamic.unpricedSuffix", { tokens: formatToken(estimate.unpriced_tokens) })
      // The catalog's date is that of the Codex rates.
      : ["codex", "all"].includes(state.provider) ? t("hourly.catalog", { date: report?.catalog_as_of || "—" }) : t("hourly.datedRates");
  finishHourlyContextUpdate();
}

function renderHourlyContextError(message) {
  $("#hourlyCost").textContent = "—";
  $("#hourlyCost").removeAttribute("title");
  $("#hourlyCost").classList.remove("loading");
  $("#hourlyCostNote").textContent = message;
  $("#hourlyCostNote").removeAttribute("title");
  $("#hourlyModels").innerHTML = `<span class="hourly-placeholder">—</span>`;
  $("#hourlyCostCoverage").textContent = "—";
  $("#hourlyCostCoverageNote").textContent = "—";
  finishHourlyContextUpdate();
}

function scheduleHourlyContext(point, { immediate = false } = {}) {
  clearTimeout(hourlyContextTimer);
  const serial = ++state.requestSerial.hourlyContext;
  const context = $("#hourlyContext");
  context.classList.add("is-updating");
  context.setAttribute("aria-busy", "true");
  if (!point || usageTotal(point.usage) === 0) {
    renderHourlyContext({ summary: {}, models: [] }, point);
    return;
  }
  const load = async () => {
    const end = new Date(point.start.getTime() + 60 * 60_000);
    try {
      const report = await api(apiURL("/api/v1/cost-estimate", {
        since: point.start.toISOString(),
        until: end.toISOString(),
        date: ""
      }));
      if (serial !== state.requestSerial.hourlyContext || state.hourlyPointDate !== point.date) return;
      renderHourlyContext(report, point);
    } catch (error) {
      if (serial !== state.requestSerial.hourlyContext || state.hourlyPointDate !== point.date) return;
      const message = t("dynamic.hourlyContextError", { error: error.message });
      renderHourlyContextError(message);
      loadFailed(message);
    }
  };
  if (immediate) void load();
  else hourlyContextTimer = setTimeout(() => { void load(); }, 110);
}

function renderHourlyUsage(points, windows) {
  syncHourlyNavigator(windows);
  renderHourlyLine(points);
  $("#trendHourlyPane").title = t("hourly.updated", { time: localTime(new Date().toISOString()) });
}

// Draws the hours of a day. failure is why they could not be read, if they
// could not.
function renderHourlyLine(points, failure = "") {
  const line = $("#hourlyLine");
  const pointLayer = $("#hourlyPoints");
  const axis = $("#hourlyAxis");
  cancelAnimationFrame(pointLayer.hourlyScrubFrame || 0);
  const selectedWindow = state.hourlyWindow || hourlyWindow(state.hourlyDate);
  const displayDate = i18n.formatDate(dateFromKey(selectedWindow.date), { year: "numeric", month: "long", day: "numeric" });
  pointLayer.setAttribute("aria-label", t("hourly.rulerAria", { date: displayDate }));
  if (!points.length) {
    line.innerHTML = "";
    axis.innerHTML = "";
    pointLayer.onpointermove = null;
    const note = failure || t("dynamic.hourlyEmpty");
    pointLayer.innerHTML = `<div class="empty-state">${escapeHTML(note)}</div>`;
    renderHourlySelection(null, note);
    if (failure) renderHourlyContextError(failure);
    else scheduleHourlyContext(null, { immediate: true });
    return;
  }
  const plot = { left: 28, right: 972, top: 16, bottom: 142 };
  const max = Math.max(...points.map((point) => usageTotal(point.usage)), 1);
  const coordinates = points.map((point, index) => {
    const x = plot.left + (plot.right - plot.left) * (points.length === 1 ? .5 : index / (points.length - 1));
    const total = usageTotal(point.usage);
    const y = total ? plot.bottom - (plot.bottom - plot.top) * total / max : plot.bottom;
    return { point, index, total, x, y };
  });
  const fastPolyline = coordinates.map(({point,x}) => `${x.toFixed(2)},${(plot.bottom-(plot.bottom-plot.top)*usageTotal(modesFor(point).fast)/max).toFixed(2)}`).join(" ");
  const polyline = coordinates.map(({ x, y }) => `${x.toFixed(2)},${y.toFixed(2)}`).join(" ");
  const area = `M ${coordinates[0].x.toFixed(2)} ${plot.bottom} L ${polyline.replaceAll(",", " ")} L ${coordinates.at(-1).x.toFixed(2)} ${plot.bottom} Z`;
  line.innerHTML = `<path class="hour-line-area" d="${area}"></path><polyline class="hour-line-path" points="${polyline}"></polyline><polyline class="hour-line-fast" points="${fastPolyline}"></polyline><line class="hour-selection-guide" id="hourSelectionGuide" x1="0" x2="0" y1="${plot.top}" y2="${plot.bottom}"></line>`;

  const availableDates = new Set(points.map((point) => point.date));
  if (!state.hourlyPointPicked || !availableDates.has(state.hourlyPointDate)) {
    state.hourlyPointDate = points.at(-1).date;
    state.hourlyPointPicked = false;
  }
  pointLayer.innerHTML = coordinates.map(({ point, index, total, x, y }) => {
    const windowLabel = formatHourWindow(point.start, new Date(point.start.getTime() + 60 * 60_000));
    const selected = point.date === state.hourlyPointDate;
    return `<button class="hour-point pressable ${selected ? "selected" : ""} ${total ? "" : "zero"}" type="button" data-hour-point="${index}" style="left:${(x / 10).toFixed(3)}%;top:${y.toFixed(2)}px" aria-pressed="${selected}" tabindex="${selected ? "0" : "-1"}" aria-label="${escapeHTML(`${t("hourly.barAria", { time: windowLabel, tokens: fullToken(total) })} / ${modeText(point)}`)}" title="${escapeHTML(`${t("hourly.barAria", { time: windowLabel, tokens: fullToken(total) })} / ${modeText(point)}`)}"></button>`;
  }).join("");
  // Every third hour that has room for its label before that of the last one.
  const last = coordinates.at(-1);
  axis.innerHTML = coordinates.filter((item) => item === last || (item.index % 3 === 0 && last.x - item.x > 75)).map(({ point, index, x }) => {
    const clock = formatClock(point.start);
    const edge = index === 0 ? "edge-start" : index === points.length - 1 ? "edge-end" : "";
    return `<time class="${edge}" datetime="${escapeHTML(point.date)}" style="--label-x:${(x / 10).toFixed(3)}%">${escapeHTML(clock)}</time>`;
  }).join("");

  const selectPoint = (index, { immediateContext = false, picked = true } = {}) => {
    const selectedPoint = points[index];
    if (!selectedPoint) return;
    state.hourlyPointPicked ||= picked;
    state.hourlyPointDate = selectedPoint.date;
    markChosen($$("[data-hour-point]", pointLayer), (button) => Number(button.dataset.hourPoint) === index, { aria: "aria-pressed" });
    const guide = $("#hourSelectionGuide");
    guide?.setAttribute("x1", coordinates[index].x.toFixed(2));
    guide?.setAttribute("x2", coordinates[index].x.toFixed(2));
    renderHourlySelection(selectedPoint);
    scheduleHourlyContext(selectedPoint, { immediate: immediateContext });
  };
  $$('[data-hour-point]', pointLayer).forEach((button) => {
    const index = Number(button.dataset.hourPoint);
    button.addEventListener("mouseenter", () => selectPoint(index));
    button.addEventListener("focus", () => selectPoint(index, { immediateContext: true }));
    button.addEventListener("click", () => selectPoint(index, { immediateContext: true }));
    button.addEventListener("keydown", (event) => {
      $(`[data-hour-point="${keyTarget(event, index, points.length)}"]`, pointLayer)?.focus();
    });
  });
  let scrubIndex = -1;
  pointLayer.onpointermove = (event) => {
    if (event.pointerType && event.pointerType !== "mouse" && event.pointerType !== "pen") return;
    const rect = pointLayer.getBoundingClientRect();
    if (!rect.width) return;
    const localX = (event.clientX - rect.left) / rect.width * 1000;
    const next = coordinates.reduce((best, coordinate, index) => Math.abs(coordinate.x - localX) < Math.abs(coordinates[best].x - localX) ? index : best, 0);
    if (next === scrubIndex) return;
    scrubIndex = next;
    cancelAnimationFrame(pointLayer.hourlyScrubFrame || 0);
    pointLayer.hourlyScrubFrame = requestAnimationFrame(() => selectPoint(next));
  };
  selectPoint(Math.max(0, points.findIndex((point) => point.date === state.hourlyPointDate)), { immediateContext: true, picked: false });
  requestAnimationFrame(() => {
    const selected = $('[data-hour-point].selected', pointLayer);
    const scroller = $(".hourly-chart-scroll");
    if (selected && selected.offsetLeft + selected.offsetWidth > scroller.clientWidth + scroller.scrollLeft) {
      scroller.scrollTo({ left: selected.offsetLeft - scroller.clientWidth + selected.offsetWidth + 12, behavior: reducedMotion() ? "auto" : "smooth" });
    }
  });
}

function switchTrendView(next) {
  markChosen($$("[data-trend-view]"), (button) => button.dataset.trendView === next);
  $("#trendHourlyPane").hidden = next !== "hourly";
  $("#trendDailyPane").hidden = next !== "daily";
  if (next === "hourly" && state.hourlyPoints.length) renderHourlyLine(state.hourlyPoints);
  if (next === "daily" && state.pulsePoints.length) renderPulse(state.pulsePoints);
}

function renderOverviewSummary(summary) {
  const total = usageTotal(summary.usage);
  const totalNode = $("#overviewTotal");
  totalNode.textContent = formatToken(total);
  totalNode.title = `${fullToken(total)} Total Token`;
  $("#overviewExactTotal").textContent = t("range.exactTotal", { tokens: fullToken(total) });
  totalNode.classList.remove("loading");
  const usage = summary.usage || emptyUsage();
  $("#overviewTokenModes").innerHTML = modeDetail(summary);
  $("#overviewTokenBreakdown").innerHTML = tokenMetrics(usage).map(({ key, label, text, title }) =>
    `<span>${escapeHTML(label)}<b id="overview${key}" title="${escapeHTML(title)}">${text}</b></span>`).join("");
}

function renderOverviewCost(cost) {
  const estimate = cost.summary || {};
  const costNode = $("#overviewCost");
  $("#overviewCostModes").textContent = costModes(estimate);
  costNode.textContent = estimateDisplay(estimate);
  costNode.classList.remove("loading");
  $("#overviewCoverage").textContent = estimateLabel(estimate);
  $("#overviewCoverageBar").style.width = `${Math.max(0, Math.min(100, Number(estimate.coverage_ratio || 0) * 100))}%`;
  const reasons = reasonSummary(estimate);
  $("#overviewCostNote").textContent = costRulesDate(cost);
  $("#overviewCostNote").title = reasons;
  renderPulse(cost.points || []);
  renderOverviewModels(cost.models || []);
}

function renderPulse(allPoints) {
  state.pulsePoints = allPoints;
  let points = allPoints;
  const limited = points.length > 90;
  if (limited) points = points.slice(-90);
  $("#pulseCaption").textContent = limited ? t("dynamic.pulseLimited")
    : state.overviewRange === "custom" && !state.filters.date ? t("range.pulseCaption") : t("pulse.caption");
  const belt = $("#pulseBelt");
  if (!points.length) {
    belt.style.minWidth = "100%";
    belt.innerHTML = `<div class="empty-state">${escapeHTML(t("dynamic.pulseEmpty"))}</div>`;
    renderPulseInspector(null);
    return;
  }
  const max = Math.max(...points.map((point) => usageTotal(point.usage)), 1);
  const availableDates = new Set(points.map((point) => point.date));
  if (!state.pulseDate || !availableDates.has(state.pulseDate)) {
    state.pulseDate = [...points].reverse().find((point) => usageTotal(point.usage) > 0)?.date || points.at(-1).date;
  }
  belt.style.minWidth = points.length > 18 ? `${points.length * 38}px` : "100%";
  belt.innerHTML = points.map((point) => {
    const total = usageTotal(point.usage);
    const height = total ? Math.max(5, total / max * 118) : 2;
    const selected = point.date === state.pulseDate;
    const date = dateFromKey(point.date);
    const label = t("dynamic.dayAria", { date: i18n.formatDate(date, { month: "long", day: "numeric" }), tokens: fullToken(total), estimate: estimateLabel(point.estimate) });
    return `<button class="pulse-day pressable ${selected ? "selected" : ""} ${total ? "" : "zero"}" type="button" role="option" data-pulse-date="${point.date}" aria-selected="${selected}" tabindex="${selected ? "0" : "-1"}" aria-label="${escapeHTML(`${label} / ${modeText(point)}`)}"><span class="pulse-bar-space"><i class="pulse-bar" style="--pulse-height:${height}px"></i><i class="pulse-fast-bar" style="--pulse-height:${usageTotal(modesFor(point).fast)/max*118}px"></i></span><time datetime="${point.date}">${pad2(date.getMonth() + 1)}/${pad2(date.getDate())}</time></button>`;
  }).join("");
  const selectPoint = (date) => {
    state.pulseDate = date;
    markChosen($$("[data-pulse-date]", belt), (button) => button.dataset.pulseDate === date);
    renderPulseInspector(points.find((point) => point.date === date));
  };
  $$('[data-pulse-date]', belt).forEach((button) => {
    button.addEventListener("click", () => selectPoint(button.dataset.pulseDate));
    button.addEventListener("focus", () => selectPoint(button.dataset.pulseDate));
    button.addEventListener("keydown", (event) => {
      const buttons = $$("[data-pulse-date]", belt);
      buttons[keyTarget(event, buttons.indexOf(button), buttons.length)]?.focus();
    });
  });
  renderPulseInspector(points.find((point) => point.date === state.pulseDate));
  requestAnimationFrame(() => {
    const selected = $('[data-pulse-date].selected', belt);
    const scroller = $("#pulseScroll");
    if (selected && selected.offsetLeft + selected.offsetWidth > scroller.clientWidth) {
      scroller.scrollTo({ left: selected.offsetLeft - scroller.clientWidth + selected.offsetWidth + 8, behavior: reducedMotion() ? "auto" : "smooth" });
    }
  });
}

function renderPulseInspector(point) {
  if (!point) {
    for (const selector of ["#pulseDate", "#pulseTotal", "#pulseIO", "#pulseCost"]) $(selector).textContent = "—";
    return;
  }
  const date = dateFromKey(point.date);
  $("#pulseDate").textContent = i18n.formatDate(date, { month: "long", day: "numeric", weekday: "short" });
  $("#pulseTotal").textContent = formatToken(usageTotal(point.usage));
  $("#pulseTotal").title = modeText(point);
  $("#pulseIO").textContent = formatToken(usageTotal(modesFor(point).fast));
  $("#pulseCost").textContent = estimateTokens(point.estimate) ? `${estimateDisplay(point.estimate)} · ${formatPercent(point.estimate.coverage_ratio)}` : "—";
}

function renderOverviewModels(models) {
  $("#modelCount").textContent = models.length ? t("common.models", { count: i18n.formatNumber(models.length) }) : t("dynamic.noModelData");
  const container = $("#overviewModels");
  if (!models.length) {
    container.innerHTML = `<div class="empty-state">${escapeHTML(t("dynamic.noModelsRange"))}</div>`;
    return;
  }
  const visible = models.slice(0, 6);
  const max = Math.max(...visible.map((item) => usageTotal(item.usage)), 1);
  container.innerHTML = visible.map((item) => {
    const total = usageTotal(item.usage);
    const cost = estimateDisplay(item.estimate);
    const coverage = estimateTokens(item.estimate) ? formatPercent(item.estimate.coverage_ratio) : t("dynamic.unpriced");
    return `<div class="rank-row"><span class="rank-name" title="${escapeHTML(nameText(item.key))}">${escapeHTML(nameText(item.key))}</span><span class="rank-signal" aria-hidden="true"><i style="width:${Math.max(1, total / max * 100)}%"></i></span><span class="rank-value" title="${fullToken(total)} Token">${formatToken(usageTotal(item.usage))}<small class="mode-fast">${acceleratedText(item)}</small><small>${cost} · ${coverage}</small></span></div>`;
  }).join("");
}

// The calendar has its own month and day: every request here leaves out the
// date chosen in the filters.
async function loadDaily({ preserve = false } = {}) {
  const serial = ++state.requestSerial.daily;
  state.requestSerial.day += 1;
  const keep = keepShown("daily", preserve);
  const bounds = monthBounds();
  $("#monthLabel").textContent = i18n.formatDate(state.monthCursor, { year: "numeric", month: "long" });
  syncDailyNavigator();
  if (!keep) {
    state.monthReport = null;
    showMessage("#calendarGrid", t("dynamic.monthLoading"));
  }
  $("#view-daily").setAttribute("aria-busy", "true");
  try {
    const report = await api(apiURL("/api/v1/cost-estimate", { ...bounds, date: "" }));
    if (serial !== state.requestSerial.daily) return;
    if (state.dailyInitialSelection && !(report.points || []).some((point) => usageTotal(point.usage) > 0)) {
      // Finding the latest active day only needs the lightweight token series;
      // an all-history cost estimate would unnecessarily price every event.
      const history = await api(apiURL("/api/v1/timeseries", { bucket: "day", date: "" }));
      if (serial !== state.requestSerial.daily) return;
      const latestPoint = [...(history.points || [])].reverse().find((point) => usageTotal(point.usage) > 0);
      const latest = latestPoint?.date;
      state.dailyInitialSelection = false;
      if (latest && !latest.startsWith(bounds.since.slice(0, 7))) {
        state.monthCursor = monthStart(dateFromKey(latest));
        state.selectedDate = latest;
        await loadDaily();
        return;
      }
    }
    state.dailyInitialSelection = false;
    state.monthReport = report;
    state.shown.daily = true;
    chooseDailySelection(report.points || []);
    syncDailyNavigator();
    renderCalendar(report);
    if (state.selectedDate) loadDailySelection(state.selectedDate);
  } catch (error) {
    if (serial !== state.requestSerial.daily) return;
    const message = t("dynamic.dailyError", { error: error.message });
    if (!keep) {
      showMessage("#calendarGrid", message);
      $("#monthSummary").textContent = "—";
      clearDayDetail(message);
    } else if (!state.shown.day) showMessage("#dayModels", message);
    loadFailed(message);
  } finally {
    if (serial === state.requestSerial.daily) $("#view-daily").removeAttribute("aria-busy");
  }
}

function chooseDailySelection(points) {
  if (inShownMonth(state.selectedDate)) return;
  const today = points.find((point) => point.date === todayKey());
  if (today && usageTotal(today.usage) > 0) {
    state.selectedDate = today.date;
    return;
  }
  state.selectedDate = [...points].reverse().find((point) => usageTotal(point.usage) > 0)?.date || today?.date || points[0]?.date || "";
}

const inShownMonth = (date) => date.slice(0, 7) === dateKey(state.monthCursor).slice(0, 7);

function syncDailyNavigator() {
  const picker = $("#dailyDatePicker");
  picker.value = state.selectedDate || dateKey(state.monthCursor);
  picker.max = todayKey();
  syncDatePickerDisplay("dailyDate", picker.value);
  $("#nextMonth").disabled = state.monthCursor >= currentMonth();
  $("#currentDay").disabled = state.selectedDate === todayKey();
}

function syncDatePickerDisplay(prefix, value) {
  const date = dateFromKey(value);
  $(`#${prefix}Year`).textContent = i18n.formatDate(date, { year: "numeric" });
  $(`#${prefix}Label`).textContent = i18n.formatDate(date, { month: "short", day: "numeric" });
}

function enableNativeDatePicker(picker) {
  const open = () => {
    try { picker.showPicker?.(); } catch {}
  };
  picker.addEventListener("click", open);
  picker.addEventListener("keydown", (event) => {
    if (!["Enter", " "].includes(event.key)) return;
    event.preventDefault();
    open();
  });
}

function navigateDailyDate(value) {
  if (!isDateKey(value) || value > todayKey()) {
    syncDailyNavigator();
    return;
  }
  state.dailyInitialSelection = false;
  state.dayPicked = true;
  if (inShownMonth(value) && state.monthReport) {
    selectCalendarDate(value);
    return;
  }
  state.monthCursor = monthStart(dateFromKey(value));
  state.selectedDate = value;
  loadDaily();
}

function renderCalendar(report) {
  const points = report.points || [];
  const byDate = new Map(points.map((point) => [point.date, point]));
  const max = Math.max(...points.map((point) => usageTotal(point.usage)), 1);
  const first = new Date(state.monthCursor.getFullYear(), state.monthCursor.getMonth(), 1);
  const daysInMonth = new Date(first.getFullYear(), first.getMonth() + 1, 0).getDate();
  const leading = (first.getDay() + 6) % 7;
  const cells = [];
  for (let index = 0; index < leading; index++) cells.push(`<span class="calendar-blank" aria-hidden="true"></span>`);
  for (let day = 1; day <= daysInMonth; day++) {
    const date = dateKey(new Date(first.getFullYear(), first.getMonth(), day));
    const point = byDate.get(date) || { date, usage: emptyUsage(), estimate: {} };
    const total = usageTotal(point.usage);
    const strength = total ? Math.max(5, total / max * 100) : 0;
    const selected = date === state.selectedDate;
    const hasCost = Number(point.estimate?.priced_tokens || 0) > 0;
    const aria = t("dynamic.calendarDayAria", { day: i18n.formatNumber(day), tokens: fullToken(total), estimate: estimateLabel(point.estimate) });
    cells.push(`<button class="calendar-day pressable ${selected ? "selected" : ""} ${date === todayKey() ? "today" : ""} ${total ? "" : "zero"}" type="button" role="gridcell" data-calendar-date="${date}" aria-selected="${selected}" tabindex="${selected ? "0" : "-1"}" aria-label="${escapeHTML(`${aria} / ${modeText(point)}`)}"><span class="day-number">${i18n.formatNumber(day)}</span>${hasCost ? '<i class="cost-marker" aria-hidden="true"></i>' : ""}<span class="day-usage" aria-hidden="true"><i style="--day-strength:${strength}%"></i></span><span class="day-amount">${formatToken(usageTotal(point.usage))}</span><small class="day-fast-amount">${usageTotal(modesFor(point).ultrafast) ? t("mode.accelerated") : "Fast"} ${formatToken(usageTotal(modesFor(point).fast))}</small></button>`);
  }
  while (cells.length % 7) cells.push(`<span class="calendar-blank" aria-hidden="true"></span>`);
  const grid = $("#calendarGrid");
  grid.innerHTML = cells.join("");
  const monthlyTokens = points.reduce((sum, point) => sum + usageTotal(point.usage), 0);
  $("#monthSummary").textContent = `${modeText({usage: {total: monthlyTokens}, modes: report.modes})} / ${estimateDisplay(report.summary)}`;
  $$('[data-calendar-date]', grid).forEach((button) => {
    button.addEventListener("click", () => selectCalendarDate(button.dataset.calendarDate));
    button.addEventListener("focus", () => selectCalendarDate(button.dataset.calendarDate));
    button.addEventListener("keydown", calendarKeydown);
  });
}

function calendarKeydown(event) {
  const offsets = { ArrowLeft: -1, ArrowRight: 1, ArrowUp: -7, ArrowDown: 7 };
  if (!(event.key in offsets) && event.key !== "Home" && event.key !== "End") return;
  event.preventDefault();
  const buttons = $$('[data-calendar-date]', $("#calendarGrid"));
  let targetDate;
  if (event.key === "Home") targetDate = buttons[0]?.dataset.calendarDate;
  else if (event.key === "End") targetDate = buttons.at(-1)?.dataset.calendarDate;
  else targetDate = dateKey(addDays(event.currentTarget.dataset.calendarDate, offsets[event.key]));
  const target = buttons.find((button) => button.dataset.calendarDate === targetDate);
  target?.focus();
}

function selectCalendarDate(date) {
  state.dayPicked ||= Boolean(date);
  if (!date || date === state.selectedDate) {
    syncDailyNavigator();
    return;
  }
  state.selectedDate = date;
  syncDailyNavigator();
  markChosen($$("[data-calendar-date]"), (button) => button.dataset.calendarDate === date);
  loadDailySelection(date);
}

async function loadDailySelection(date) {
  const serial = ++state.requestSerial.day;
  state.shown.day = false;
  const point = state.monthReport?.points?.find((item) => item.date === date) || { date, usage: emptyUsage(), estimate: {} };
  renderDayDetail(point, null);
  try {
    const report = await api(apiURL("/api/v1/cost-estimate", { since: date, until: dateKey(addDays(date, 1)), date: "" }));
    if (serial !== state.requestSerial.day || date !== state.selectedDate) return;
    renderDayDetail(report.points?.find((item) => item.date === date) || point, report);
    state.shown.day = true;
  } catch (error) {
    if (serial !== state.requestSerial.day || date !== state.selectedDate) return;
    const message = t("dynamic.selectedError", { error: error.message });
    showMessage("#dayModels", message);
    loadFailed(message);
  }
}

function clearDayDetail(message) {
  $("#selectedDateTitle").textContent = t("daily.selectDay");
  for (const selector of ["#selectedDayStatus", "#dayTotal", "#dayCost", "#dayCoverage"]) $(selector).textContent = "—";
  for (const selector of ["#dayModes", "#dayComposition", "#dayLedger", "#dayModelCount"]) $(selector).textContent = "";
  $("#dayTotal").title = $("#dayCost").title = "";
  showMessage("#dayModels", message);
}

// Without a report yet, the day's models are still loading.
function renderDayDetail(point, report) {
  const date = dateFromKey(point.date);
  const usage = point.usage || emptyUsage();
  const total = usageTotal(usage);
  const estimate = point.estimate || {};
  const title = i18n.formatDate(date, { month: "long", day: "numeric", weekday: "long" });
  $("#selectedDateTitle").textContent = title;
  $("#selectedDayStatus").textContent = total ? t("dynamic.hasUsage") : t("dynamic.zeroUsage");
  $("#dayTotal").textContent = formatToken(total);
  $("#dayModes").innerHTML = modeDetail(point);
  $("#dayTotal").title = `${fullToken(total)} Token`;
  const regular = Math.max(0, Number(usage.input || 0) - Number(usage.cached_input || 0) - Number(usage.cache_write_input || 0));
  const parts = [
    ["regular", regular, "Regular Input"], ["cached", usage.cached_input, "Cached Input"],
    ["write", usage.cache_write_input, "Cache Write"], ["output", usage.output, "Output"]
  ];
  $("#dayComposition").innerHTML = total ? parts.filter(([, value]) => Number(value || 0) > 0).map(([className, value, label]) => `<i class="${className}" style="width:${Number(value) / total * 100}%" title="${label} ${fullToken(value)}"></i>`).join("") : "";
  $("#dayLedger").innerHTML = tokenMetrics(usage, "Reasoning ⊂ Output").map(({ key, label, text, title }) =>
    `<div><dt>${escapeHTML(label)}</dt><dd id="day${key}" title="${escapeHTML(title)}">${text}</dd></div>`).join("");
  $("#dayCost").textContent = estimateDisplay(estimate);
  $("#dayCost").title = costModes(estimate);
  $("#dayCoverage").textContent = `${estimateLabel(estimate)} · ${costModes(estimate)}`;
  if (!report) {
    $("#dayModels").innerHTML = `<div class="empty-state">${escapeHTML(t("dynamic.modelsLoading"))}</div>`;
    $("#dayModelCount").textContent = "";
    return;
  }
  const models = report.models || [];
  $("#dayModelCount").textContent = models.length ? t("common.modelShort", { count: i18n.formatNumber(models.length) }) : "";
  $("#dayModels").innerHTML = models.length ? models.map((item) => `<div class="mini-model-row"><span title="${escapeHTML(nameText(item.key))}">${escapeHTML(nameText(item.key))}</span><strong title="${fullToken(usageTotal(item.usage))}">${formatToken(usageTotal(item.usage))}<small class="mode-fast">${acceleratedText(item)}</small></strong></div>`).join("") : `<div class="empty-state">${escapeHTML(t("dynamic.noModelsDay"))}</div>`;
}

async function loadBreakdown({ preserve = false } = {}) {
  const serial = ++state.requestSerial.breakdown;
  const keep = keepShown("breakdown", preserve);
  const bounds = rangeBounds(state.detailRange);
  const dimension = state.detailDimension;
  $("#breakdownTitle").textContent = t("dynamic.breakdownBy", { dimension: dimensionLabel(dimension) });
  if (!keep) showMessage("#detailBreakdown", t("dynamic.breakdownLoading", { dimension: dimensionLabel(dimension) }));
  $("#breakdownPanel").setAttribute("aria-busy", "true");
  try {
    const breakdown = await api(apiURL("/api/v1/breakdown", { ...bounds, dimension, limit: LIST_SHOWN }));
    if (serial !== state.requestSerial.breakdown) return;
    renderBreakdown(breakdown, dimension);
    state.shown.breakdown = true;
  } catch (error) {
    if (serial !== state.requestSerial.breakdown) return;
    const message = t("dynamic.breakdownError", { error: error.message });
    if (!keep) {
      showMessage("#detailBreakdown", message);
      $("#breakdownMeta").textContent = "—";
      $("#breakdownNote").hidden = true;
    }
    loadFailed(message);
  } finally {
    if (serial === state.requestSerial.breakdown) $("#breakdownPanel").removeAttribute("aria-busy");
  }
}

async function loadSessions({ preserve = false } = {}) {
  const serial = ++state.requestSerial.sessions;
  const keep = keepShown("sessions", preserve);
  const bounds = rangeBounds(state.detailRange);
  const query = { ...bounds, limit: LIST_SHOWN, q: state.sessionSearch };
  const tree = state.sessionView === "tree";
  const filterKey = JSON.stringify({ query, filters: state.filters });
  if (state.treeFilterKey !== filterKey) {
    state.treeFilterKey = filterKey;
    state.treeOffset = 0;
  }
  const rowsURL = tree ? apiURL("/api/v1/session-tree", { ...query, limit: TREE_PAGE, offset: state.treeOffset }) : apiURL("/api/v1/sessions", query);
  const estimatesURL = apiURL("/api/v1/session-estimates", query);
  if (!keep) showMessage("#sessionRows", t("details.sessionsLoading"));
  $("#sessionsPanel").setAttribute("aria-busy", "true");
  try {
    const sessions = await api(rowsURL);
    if (serial !== state.requestSerial.sessions) return;
    const items = sessions.items || [];
    state.treeItems = items;
    renderSessions(items, { estimatesPending: !tree && items.length > 0 });
    state.shown.sessions = true;
    listNote("#sessionsNote", "details.sessionsMore", tree ? 0 : sessions.count, items.length);
    $("#treePagination").hidden = !tree;
    $("#treePrevious").disabled = state.treeOffset === 0;
    $("#treeNext").disabled = state.treeOffset + TREE_PAGE >= Number(sessions.root_count || 0);
    $("#treeCount").textContent = t("tree.roots", { count: i18n.formatNumber(sessions.root_count || 0) });
    if (!tree && items.length) loadSessionEstimates(estimatesURL, serial, sessions.data_revision);
  } catch (error) {
    if (serial !== state.requestSerial.sessions) return;
    const message = t("dynamic.sessionsError", { error: error.message });
    if (keep) endSessionEstimates();
    else {
      showMessage("#sessionRows", message);
      $("#sessionsNote").hidden = true;
    }
    loadFailed(message);
  } finally {
    if (serial === state.requestSerial.sessions) $("#sessionsPanel").removeAttribute("aria-busy");
  }
}

async function loadSessionEstimates(url, serial, revision) {
  try {
    const payload = await api(url);
    if (serial !== state.requestSerial.sessions) return;
    // Estimates of a newer list than the one shown: load that one.
    if (revision !== payload.data_revision) {
      invalidateDataCache();
      return loadSessions({ preserve: true });
    }
    showSessionEstimates(payload.items || []);
  } catch (error) {
    if (serial !== state.requestSerial.sessions) return;
    endSessionEstimates();
    loadFailed(t("dynamic.sessionEstimateError", { error: error.message }));
  }
}

const loadDetails = (options) => Promise.all([loadBreakdown(options), loadSessions(options)]);

// Tells under a list that it shows only a part of count items.
function listNote(selector, key, count, shown) {
  $(selector).hidden = !(count > shown);
  $(selector).textContent = count > shown ? t(key, { count: i18n.formatNumber(count), shown: i18n.formatNumber(shown) }) : "";
}

function renderBreakdown({ items = [], count, total_tokens: total }, dimension) {
  const container = $("#detailBreakdown");
  $("#breakdownMeta").textContent = items.length ? t("dynamic.breakdownMeta", { count: i18n.formatNumber(count), tokens: formatToken(total) }) : t("common.noData");
  listNote("#breakdownNote", "details.breakdownMore", count, items.length);
  if (!items.length) {
    container.innerHTML = `<div class="empty-state">${escapeHTML(t("dynamic.breakdownEmpty", { dimension: dimensionLabel(dimension) }))}</div>`;
    return;
  }
  const max = Math.max(...items.map((item) => usageTotal(item.usage)), 1);
  container.innerHTML = items.map((item) => {
    const canFilter = dimension !== "thread" && item.key !== UNKNOWN;
    const totalTokens = usageTotal(item.usage);
    const active = state.filters[dimension] === item.key;
    const title = active
      ? t("dynamic.drillCancelTitle", { dimension: dimensionLabel(dimension) })
      : t("dynamic.drillTitle", { dimension: dimensionLabel(dimension) });
    const aria = active
      ? t("dynamic.drillCancelAria", { value: nameText(item.key) })
      : t("dynamic.drillAria", { value: nameText(item.key) });
    return `<div class="breakdown-row"><span class="breakdown-name" title="${escapeHTML(nameText(item.key))}">${escapeHTML(nameText(item.key))}</span><span class="breakdown-track" aria-hidden="true"><i style="width:${Math.max(1, totalTokens / max * 100)}%"></i></span><span class="breakdown-value" title="${fullToken(totalTokens)} Token">${formatToken(usageTotal(item.usage))}<small class="mode-fast">${acceleratedText(item)}</small></span>${canFilter ? `<button class="breakdown-filter pressable ${active ? "active" : ""}" type="button" data-drill-value="${escapeHTML(item.key)}" title="${escapeHTML(title)}" aria-label="${escapeHTML(aria)}" aria-pressed="${active}">${active ? "×" : "＋"}</button>` : "<span></span>"}</div>`;
  }).join("");
  $$('[data-drill-value]', container).forEach((button) => button.addEventListener("click", () => {
    if (state.filters[dimension] === button.dataset.drillValue) delete state.filters[dimension];
    else state.filters[dimension] = button.dataset.drillValue;
    filtersChanged();
  }));
}

// Fills a session's cost cell: "pending" while its estimate is worked out,
// nothing when there is none to show.
function renderSessionCost(cell, estimate) {
  const pending = estimate === "pending";
  const total = estimateTokens(estimate);
  const priced = Number(estimate?.priced_tokens || 0);
  const cost = pending ? t("details.costPending") : !estimate ? t("details.costUnavailable")
    : total && !priced ? t("dynamic.unpriced") : estimateDisplay(estimate);
  const partial = priced > 0 && Number(estimate.coverage_ratio || 0) < 1 ? formatPercent(estimate.coverage_ratio) : "";
  cell.classList.toggle("pending", pending);
  cell.classList.toggle("unavailable", !estimate);
  cell.ariaBusy = pending ? "true" : null;
  cell.title = pending ? "" : !estimate ? cost : [estimateLabel(estimate), costModes(estimate), reasonSummary(estimate)].filter(Boolean).join(" · ");
  cell.innerHTML = `<small class="session-mobile-label">API</small><strong>${escapeHTML(cost)}</strong>${partial ? `<small>${escapeHTML(partial)}</small>` : ""}`;
}

// Shows the estimates that arrived after the list; a session without one has
// none to wait for any more.
function showSessionEstimates(items) {
  const estimates = new Map(items.map((item) => [item.session_id, item.estimate]));
  for (const row of $$("[data-session-id]", $("#sessionRows"))) renderSessionCost($(".session-cost", row), estimates.get(row.dataset.sessionId));
}

// The estimates sessions still wait for do not come any more.
function endSessionEstimates() {
  for (const cell of $$(".session-cost.pending", $("#sessionRows"))) renderSessionCost(cell);
}

function renderSessions(items, { estimatesPending = false } = {}) {
  const container = $("#sessionRows");
  if (!items.length) {
    const key = state.sessionSearch ? "dynamic.sessionsSearchEmpty" : "dynamic.sessionsEmpty";
    container.innerHTML = `<div class="empty-state">${escapeHTML(t(key))}</div>`;
    return;
  }
  const tree = state.sessionView === "tree";
  if (tree) {
    const ancestors = [];
    items = items.filter((item) => {
      ancestors.length = item.depth;
      const visible = !ancestors.some((id) => state.treeCollapsed.has(id));
      ancestors.push(item.session_id);
      return visible;
    });
  }
  container.innerHTML = items.map((item) => {
    const active = state.filters.session_id === item.session_id;
    const collapsed = state.treeCollapsed.has(item.session_id);
    const title = item.title || item.session_id;
    const toggle = tree && item.children
      ? `<button type="button" class="tree-toggle pressable" data-tree-toggle="${escapeHTML(item.session_id)}" aria-expanded="${!collapsed}" aria-label="${escapeHTML(t("tree.toggle", { title }))}">${collapsed ? "＋" : "−"}</button>` : "";
    const notes = [t(item.context_only ? "tree.context" : "tree.own"), item.relationship_status && t(`tree.${item.relationship_status}`), item.forked_from_id && t("tree.fork", { id: shortId(item.forked_from_id) })];
    const treeNote = tree ? `<small class="tree-note">${escapeHTML(notes.filter(Boolean).join(" · "))}</small>` : "";
    return `<article class="session-row ${tree ? "task-tree-row" : ""}" style="--task-depth:${Math.min(item.depth||0,6)}" data-session-id="${escapeHTML(item.session_id)}">
    <div class="session-cell task-name">${toggle}<strong title="${escapeHTML(title)}">${escapeHTML(item.title || t("dynamic.untitledThread"))}</strong><small title="${escapeHTML(item.session_id)}">${escapeHTML(shortId(item.session_id))}</small>${treeNote}</div>
    <div class="session-cell"><span title="${escapeHTML(item.project_path || t("common.notRecorded"))}">${escapeHTML(shortPath(item.project_path))}</span><small title="${escapeHTML(item.project_path || "")}">${escapeHTML(item.project_path || t("common.notRecorded"))}</small></div>
    <div class="session-cell"><strong title="${escapeHTML(item.model || t("common.unknownModel"))}">${escapeHTML(item.model || t("common.unknownModel"))}</strong><span>${escapeHTML(item.source || t("common.unknownSource"))}</span></div>
    <div class="session-cell"><span class="agent-badge">${escapeHTML(item.agent_type || "main")}</span><span class="confidence-badge ${escapeHTML(item.confidence)}">${confidenceLabel(item.confidence)}</span></div>
    <div class="session-metric" title="${fullToken(usageTotal(item.usage))} Token"><small class="session-mobile-label">${t("mode.totalTokens")}</small><strong>${formatToken(usageTotal(item.usage))}</strong><div class="mode-row-detail">${modeDetail(item,true)}</div>${tree && item.children ? `<small class="tree-subtotal" title="${fullToken(usageTotal(item.subtree_usage))}">${escapeHTML(t("tree.subtotal"))} ${formatToken(usageTotal(item.subtree_usage))}</small>` : ""}</div>
    <div class="session-metric session-cost"></div>
    <div class="session-cell"><span>${escapeHTML(localTime(item.last_usage))}</span></div>
    <button class="session-filter pressable ${active ? "active" : ""}" type="button" data-session-filter="${escapeHTML(item.session_id)}" aria-pressed="${active}">${escapeHTML(t(active ? "details.cancelSessionFilter" : "details.onlySession"))}</button>
  </article>`;
  }).join("");
  $$(".session-cost", container).forEach((cell, index) => renderSessionCost(cell, estimatesPending ? "pending" : items[index].estimate));
  $$("[data-tree-toggle]", container).forEach((button) => button.addEventListener("click", () => {
    const id = button.dataset.treeToggle;
    if (state.treeCollapsed.has(id)) state.treeCollapsed.delete(id);
    else state.treeCollapsed.add(id);
    renderSessions(state.treeItems);
    $$("[data-tree-toggle]", container).find((toggle) => toggle.dataset.treeToggle === id)?.focus();
  }));
  $$('[data-session-filter]', container).forEach((button) => button.addEventListener("click", () => {
    if (state.filters.session_id === button.dataset.sessionFilter) delete state.filters.session_id;
    else state.filters.session_id = button.dataset.sessionFilter;
    filtersChanged();
  }));
}

function applySessionSearch() {
  clearTimeout(sessionSearchTimer);
  const value = $("#sessionSearch").value.trim();
  $("#sessionSearchClear").classList.toggle("hidden", !value);
  if (value === state.sessionSearch) return;
  state.sessionSearch = value;
  loadSessions();
}

async function loadCurrentView(options = {}) {
  if (state.view === "daily") return loadDaily(options);
  if (state.view === "details") return loadDetails(options);
  if (state.view === "limits") return loadLimits(options);
  return loadOverview(options);
}

// The answers each view waits for. They are dropped when it is left: it asks
// again when it is shown again.
const VIEW_REQUESTS = { overview: ["overview", "hourly", "hourlyContext"], daily: ["daily", "day"], details: ["breakdown", "sessions"] };

// What tells that a view waits for them.
const VIEW_BUSY = {
  overview: ["#view-overview", "#trendHourlyPane", "#hourlyChart", ".hourly-summary", "#hourlyContext"],
  daily: ["#view-daily"], details: ["#breakdownPanel", "#sessionsPanel"]
};

function leaveView(view) {
  if (view === "limits") {
    clearTimeout(limitsRefreshTimer);
    leaveLimitsOverview();
    return;
  }
  for (const name of VIEW_REQUESTS[view]) ++state.requestSerial[name];
  for (const selector of VIEW_BUSY[view]) {
    $(selector).removeAttribute("aria-busy");
    $(selector).classList.remove("is-updating");
  }
  if (view !== "overview") return;
  clearTimeout(hourlyContextTimer);
  state.customRangeLoading = false;
  syncCustomRangeControls();
}

function switchView(next) {
  if (next === state.view) return;
  leaveView(state.view);
  const currentPanel = $(`[data-view-panel="${state.view}"]`);
  const nextPanel = $(`[data-view-panel="${next}"]`);
  state.view = next;
  document.documentElement.dataset.view = next;
  markChosen($$(".nav-tab"), (tab) => tab.dataset.view === next, { name: "active" });
  history.replaceState(null, "", `#${next}`);
  currentPanel.hidden = true;
  currentPanel.classList.remove("active", "entering");
  nextPanel.hidden = false;
  nextPanel.classList.add("active", "entering");
  loadCurrentView({ preserve: true });
  requestAnimationFrame(() => setTimeout(() => nextPanel.classList.remove("entering"), reducedMotion() ? 0 : 140));
}

function openDialog(dialog) {
  if (dialog.open) return;
  dialog.showModal();
  requestAnimationFrame(() => dialog.classList.add("is-open"));
}

function closeDialog(dialog) {
  if (!dialog?.open || dialog.classList.contains("is-closing")) return;
  dialog.classList.remove("is-open");
  dialog.classList.add("is-closing");
  setTimeout(() => {
    dialog.close();
    dialog.classList.remove("is-closing");
  }, reducedMotion() ? 0 : 200);
}

async function loadWarnings() {
  const container = $("#warningList");
  container.innerHTML = `<div class="empty-state">${escapeHTML(t("common.loading"))}</div>`;
  try {
    // One more than is shown tells whether there are more.
    const { items: found } = await api(`/api/v1/warnings?limit=${WARNINGS_SHOWN + 1}`);
    const items = found.slice(0, WARNINGS_SHOWN);
    container.innerHTML = items.length ? items.map((item) => {
      const occurrences = Number(item.occurrences || 1);
      const firstSeen = item.first_seen || item.created_at;
      const period = occurrences > 1 ? t("warning.firstSeenMany", { time: localTime(firstSeen), count: fullToken(occurrences) }) : t("warning.firstSeen");
      const key = `warning.${item.kind}`;
      const label = t(key) === key ? item.kind : t(key);
      return `<article class="warning-row"><time>${escapeHTML(t("warning.recent", { time: localTime(item.created_at) }))}<small>${escapeHTML(period)}</small></time><code title="${escapeHTML(item.kind)}">${escapeHTML(label)}</code><details><summary>${escapeHTML(t("warning.raw"))}</summary><p title="${escapeHTML(item.path || "")}">${escapeHTML(serverText(item.detail))}</p></details></article>`;
    }).join("") + (found.length > items.length ? `<p class="list-note">${escapeHTML(t("warning.more", { count: i18n.formatNumber(items.length) }))}</p>` : "") : `<div class="empty-state">${escapeHTML(t("warning.none"))}</div>`;
  } catch (error) {
    container.innerHTML = `<div class="empty-state">${escapeHTML(error.message)}</div>`;
  }
}

function setExportLinks() {
  const query = { ...currentBounds(), q: state.view === "details" ? $("#sessionSearch").value.trim() : "" };
  $("#exportCsv").href = apiURL("/api/v1/export", { ...query, format: "csv" });
  $("#exportJson").href = apiURL("/api/v1/export", { ...query, format: "json" });
}

function setupDialogBehavior() {
  $$('dialog').forEach((dialog) => {
    dialog.addEventListener("cancel", (event) => { event.preventDefault(); closeDialog(dialog); });
    dialog.addEventListener("click", (event) => {
      if (event.target === dialog && !dialog.classList.contains("sheet-dialog")) closeDialog(dialog);
    });
    $$('[data-close]', dialog).forEach((button) => button.addEventListener("click", () => closeDialog(dialog)));
  });
}

function setupPressFeedback() {
  let pressed = null;
  document.addEventListener("pointerdown", (event) => {
    const target = event.target.closest(".pressable");
    if (!target || target.disabled) return;
    pressed?.classList.remove("is-pressed");
    pressed = target;
    pressed.classList.add("is-pressed");
  }, { passive: true });
  const clear = () => { pressed?.classList.remove("is-pressed"); pressed = null; };
  window.addEventListener("pointerup", clear, { passive: true });
  window.addEventListener("pointercancel", clear, { passive: true });
}

function tablistKeydown(event, tabs, activate) {
  if (!tabs.includes(event.target)) return;
  const next = tabs[keyTarget(event, tabs.indexOf(event.target), tabs.length, { wrap: true })];
  if (!next) return;
  next.focus();
  activate(next);
}

function initialProvider() {
  const requested = new URLSearchParams(location.search).get("provider");
  if (PROVIDERS.includes(requested)) return requested;
  const saved = readStorage(PROVIDER_KEY);
  return PROVIDERS.includes(saved) ? saved : "all";
}

function renderProviderTabs() {
  markChosen($$(".provider-tab"), (tab) => tab.dataset.provider === state.provider, { name: "active" });
  document.documentElement.dataset.provider = state.provider;
}

// Each source has its own models, sources and sessions, so switching clears
// source-specific filters and every cached response before reloading.
function switchProvider(next) {
  if (next === state.provider) return;
  state.provider = next;
  writeStorage(PROVIDER_KEY, next);
  const url = new URL(location.href);
  if (next === "all") url.searchParams.delete("provider"); else url.searchParams.set("provider", next);
  history.replaceState(null, "", url);
  renderProviderTabs();
  invalidateDataCache();
  state.filterOptions = null;
  state.filters = {};
  state.sessionSearch = "";
  $("#sessionSearch").value = "";
  $("#sessionSearchClear").classList.add("hidden");
  state.treeOffset = 0;
  state.limitsAccount = null;
  state.limitsHistoryLimit = {};
  leaveLimitsOverview();
  filtersChanged();
}

function setupEvents() {
  $$('.provider-tab').forEach((button) => button.addEventListener("click", () => switchProvider(button.dataset.provider)));
  $("#providerSwitch").addEventListener("keydown", (event) => tablistKeydown(event, $$('.provider-tab'), (button) => switchProvider(button.dataset.provider)));
  $$("[data-session-view]").forEach((button) => button.addEventListener("click", () => {
    state.sessionView = button.dataset.sessionView;
    state.treeOffset = 0;
    markChosen($$("[data-session-view]"), (item) => item === button, { aria: "aria-pressed", roving: false });
    loadSessions();
  }));
  $("#treePrevious").addEventListener("click", () => {
    state.treeOffset = Math.max(0, state.treeOffset - TREE_PAGE);
    loadSessions();
  });
  $("#treeNext").addEventListener("click", () => {
    state.treeOffset += TREE_PAGE;
    loadSessions();
  });
  setupPressFeedback();
  setupDialogBehavior();
  setupLimits();
  setupPricing();
  $$('.nav-tab').forEach((button) => button.addEventListener("click", () => switchView(button.dataset.view)));
  $(".primary-nav").addEventListener("keydown", (event) => tablistKeydown(event, $$('.nav-tab'), (button) => switchView(button.dataset.view)));
  $("#brandButton").addEventListener("click", () => switchView("overview"));
  $$('[data-trend-view]').forEach((button) => button.addEventListener("click", () => switchTrendView(button.dataset.trendView)));
  $("#usageTrendPanel").querySelector('[role="tablist"]').addEventListener("keydown", (event) => tablistKeydown(event, $$('[data-trend-view]'), (button) => switchTrendView(button.dataset.trendView)));
  $("#previousHourDay").addEventListener("click", () => navigateHourlyDate(dateKey(addDays(state.hourlyDate, -1)), -1));
  $("#nextHourDay").addEventListener("click", () => navigateHourlyDate(dateKey(addDays(state.hourlyDate, 1)), 1));
  $("#currentHourDay").addEventListener("click", () => {
    navigateHourlyDate(todayKey(), 1);
    state.hourlyPicked = false;
  });
  $("#hourlyDatePicker").addEventListener("change", (event) => navigateHourlyDate(event.target.value));
  enableNativeDatePicker($("#hourlyDatePicker"));
  $$('[data-overview-range]').forEach((button) => button.addEventListener("click", () => {
    state.overviewRange = button.dataset.overviewRange;
    if (state.overviewRange === "custom") openCustomRange();
    delete state.filters.date;
    filtersChanged();
  }));
  $("#customRangeForm").addEventListener("submit", queryCustomRange);
  $("#customRangeForm").addEventListener("input", () => {
    state.customRangeError = "";
    syncCustomRangeControls();
  });
  $("#rangeNow").addEventListener("click", () => {
    $("#rangeEnd").value = measuredMinute(new Date());
    state.customRangeError = "";
    syncCustomRangeControls();
  });
  $$('[data-detail-range]').forEach((button) => button.addEventListener("click", () => {
    state.detailRange = button.dataset.detailRange;
    delete state.filters.date;
    filtersChanged();
  }));
  $("#detailDatePicker").addEventListener("change", (event) => {
    const value = event.target.value;
    if (value && (!isDateKey(value) || value > todayKey())) {
      syncRangeControls();
      return;
    }
    if (value) state.filters.date = value;
    else delete state.filters.date;
    filtersChanged();
  });
  enableNativeDatePicker($("#detailDatePicker"));
  $$('[data-dimension]').forEach((button) => button.addEventListener("click", () => {
    state.detailDimension = button.dataset.dimension;
    markChosen($$("[data-dimension]"), (item) => item === button);
    loadBreakdown();
  }));
  $(".dimension-tabs").addEventListener("keydown", (event) => tablistKeydown(event, $$('[data-dimension]'), (button) => button.click()));
  $("#previousMonth").addEventListener("click", () => {
    state.monthCursor = new Date(state.monthCursor.getFullYear(), state.monthCursor.getMonth() - 1, 1);
    state.selectedDate = "";
    state.dayPicked = true;
    loadDaily();
  });
  $("#nextMonth").addEventListener("click", () => {
    state.monthCursor = new Date(state.monthCursor.getFullYear(), state.monthCursor.getMonth() + 1, 1);
    state.selectedDate = "";
    state.dayPicked = true;
    loadDaily();
  });
  $("#dailyDatePicker").addEventListener("change", (event) => navigateDailyDate(event.target.value));
  enableNativeDatePicker($("#dailyDatePicker"));
  $("#currentDay").addEventListener("click", () => {
    navigateDailyDate(todayKey());
    state.dayPicked = false;
  });
  $("#filterButton").addEventListener("click", () => {
    syncFilterForm();
    openDialog($("#filterSheet"));
    loadFilterOptions();
  });
  $("#applyFilters").addEventListener("click", applyFiltersFromForm);
  $("#filterForm").addEventListener("submit", (event) => { event.preventDefault(); applyFiltersFromForm(); });
  $("#resetFilters").addEventListener("click", () => {
    for (const meta of Object.values(FILTER_FIELDS)) $(meta.selector).value = "";
  });
  $("#clearFilters").addEventListener("click", () => {
    state.filters = {};
    filtersChanged();
  });
  $("#sessionSearch").addEventListener("input", () => {
    const value = $("#sessionSearch").value;
    $("#sessionSearchClear").classList.toggle("hidden", !value);
    clearTimeout(sessionSearchTimer);
    sessionSearchTimer = setTimeout(applySessionSearch, 250);
  });
  $("#sessionSearch").addEventListener("keydown", (event) => {
    if (event.key === "Enter" && !event.isComposing) {
      event.preventDefault();
      applySessionSearch();
    }
  });
  $("#sessionSearch").addEventListener("search", applySessionSearch);
  $("#sessionSearchClear").addEventListener("click", () => {
    $("#sessionSearch").value = "";
    applySessionSearch();
    $("#sessionSearch").focus();
  });
  $("#settingsButton").addEventListener("click", () => { syncSettingsForm(); openDialog($("#settingsDialog")); });
  $("#settingsForm").addEventListener("change", (event) => {
    const input = event.target.closest('[data-setting]');
    if (!input?.checked) return;
    if (input.dataset.setting === "locale") {
      i18n.setLocale(input.value);
      return;
    }
    updateDisplayPreference(input.dataset.setting, input.value);
  });
  $("#resetSettings").addEventListener("click", resetDisplayPreferences);
  $("#warningButton").addEventListener("click", () => { openDialog($("#warningsDialog")); loadWarnings(); });
  $("#exportButton").addEventListener("click", () => { setExportLinks(); openDialog($("#exportDialog")); });
  const runScan = async (rebuild = false) => {
    state.asksScan = true;
    showScanning();
    try {
      const refreshFilterOptions = Boolean(state.filterOptions);
      const result = await send("/api/v1/rescan", { rebuild });
      invalidateDataCache();
      state.filterOptions = null;
      toast(t("scan.complete", { inserted: i18n.formatNumber(result.events_inserted || 0), duplicates: i18n.formatNumber(result.duplicates || 0) }));
      await loadStatus();
      await Promise.all([refreshFilterOptions ? loadFilterOptions({ force: true }) : Promise.resolve(), loadCurrentView()]);
    } catch (error) {
      if (!rebuild && error.payload?.rebuild_required) {
        $("#rebuildDetail").textContent = serverText(error.payload.detail) || error.message;
        $("#rebuildPath").textContent = error.payload.path || "";
        openDialog($("#rebuildDialog"));
      } else {
        toast(error.message, true);
      }
      // Another scan may run, or the service may have stopped.
      if (await loadStatus().catch(() => false)) state.pendingDataRefresh = true;
    } finally {
      state.asksScan = false;
      showScanning();
    }
  };
  $("#scanButton").addEventListener("click", () => runScan(false));
  $("#confirmRebuild").addEventListener("click", async () => {
    closeDialog($("#rebuildDialog"));
    await runScan(true);
  });
  $("#themeButton").addEventListener("click", () => {
    const dark = displayPreferences.theme === "system"
      ? window.matchMedia("(prefers-color-scheme: dark)").matches
      : displayPreferences.theme === "dark";
    const next = dark ? "light" : "dark";
    updateDisplayPreference("theme", next);
  });
  $("#localeButton").addEventListener("click", () => {
    i18n.setLocale(i18n.getLocale() === "en" ? "zh-TW" : "en");
  });
  window.addEventListener("token-usage-locale-change", localeChanged);
}

async function localeChanged() {
  syncSettingsForm();
  renderFilterOptions();
  renderFilterChips();
  showLimitsRangeError("");
  if (state.status) renderStatus();
  // The status may tell that what the view shows has changed.
  await loadStatus().catch((error) => toast(error.message, true));
  await loadCurrentView({ preserve: true });
}

function scheduleStatusPoll(delay = document.visibilityState === "visible" ? VISIBLE_STATUS_POLL_MS : HIDDEN_STATUS_POLL_MS) {
  clearTimeout(statusPollTimer);
  statusPollTimer = setTimeout(pollStatus, delay);
}

const measuredHour = () => measuredMinute(new Date()).slice(0, 13);

// With every hour that ends by the ledger's clock, what the views show of now
// is asked for again. A day nobody picked moves on with today.
function followClock() {
  const hour = measuredHour();
  if (hour === state.hour) return;
  const sameDay = hour.slice(0, 10) === state.hour.slice(0, 10);
  state.hour = hour;
  state.pendingDataRefresh = true;
  invalidateDataCache();
  if (sameDay) return;
  syncRangeControls();
  if (state.dayPicked) return;
  state.selectedDate = "";
  state.monthCursor = currentMonth();
  state.dailyInitialSelection = true;
}

async function pollStatus() {
  if (statusPollRunning) return scheduleStatusPoll();
  statusPollRunning = true;
  try {
    const waiting = state.pendingDataRefresh;
    if (await loadStatus()) state.pendingDataRefresh = true;
    if (document.visibilityState !== "visible") return;
    followClock();
    // All asked for last time is there, whatever is new since.
    if (!waiting) toldFailures.clear();
    if (!state.pendingDataRefresh) return;
    state.pendingDataRefresh = false;
    await loadCurrentView({ preserve: true });
  } catch (error) {
    loadFailed(t("dynamic.serviceError", { error: error.message }));
  } finally {
    statusPollRunning = false;
    scheduleStatusPoll();
  }
}

function startStatusPolling() {
  document.addEventListener("visibilitychange", () => {
    scheduleStatusPoll(document.visibilityState === "visible" ? 0 : HIDDEN_STATUS_POLL_MS);
    // Limits refresh only while the page is visible and catch up on return.
    if (state.view !== "limits") return;
    if (document.visibilityState === "visible") loadLimits({ preserve: true });
    else clearTimeout(limitsRefreshTimer);
  });
  // A window that stayed visible while the computer slept only gets the focus.
  window.addEventListener("focus", () => scheduleStatusPoll(0));
  scheduleStatusPoll();
}

async function boot() {
  applyDisplayPreferences();
  i18n.applyStatic();
  state.provider = initialProvider();
  renderProviderTabs();
  setupEvents();
  renderFilterChips();
  const requestedView = location.hash.slice(1);
  if (["daily", "details", "limits"].includes(requestedView)) {
    $(`[data-view-panel="${state.view}"]`).hidden = true;
    $(`[data-view-panel="${requestedView}"]`).hidden = false;
    state.view = requestedView;
    markChosen($$(".nav-tab"), (tab) => tab.dataset.view === requestedView, { name: "active" });
  }
  document.documentElement.dataset.view = state.view;
  await loadStatus().catch((error) => loadFailed(error.message));
  state.hour = measuredHour();
  await loadCurrentView();
  startStatusPolling();
}

boot();
