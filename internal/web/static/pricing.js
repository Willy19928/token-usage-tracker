// The pricing dialog: the rates of one source at a time, and the user's own.
async function openPricingDialog() {
  openDialog($("#pricingDialog"));
  await loadPricing(state.provider === "all" ? "codex" : state.provider);
}

async function loadPricing(provider) {
  const serial = ++state.requestSerial.pricing;
  state.pricingProvider = provider;
  markChosen($$("[data-pricing-provider]"), (tab) => tab.dataset.pricingProvider === provider, { roving: false });
  const ledger = provider !== "codex";
  $("#pricingIntro").textContent = t(ledger ? `pricing.intro.${provider}` : "pricing.intro");
  $("#pricingMeta").textContent = t("pricing.loading");
  $("#pricingNotes").hidden = true;
  $("#pricingOverrideList").innerHTML = `<div class="empty-state">${escapeHTML(t("pricing.loading"))}</div>`;
  $("#pricingCatalog").innerHTML = "";
  $("#pricingAutoMap").innerHTML = "";
  $("#pricingAutoHint").textContent = "";
  state.pricing = null;
  // Saving before the source's own rates are here would replace them with none.
  $("#savePricing").disabled = $("#addOverride").disabled = true;
  try {
    // Rates still being saved are not told before they are.
    await state.pricingSave;
    const payload = await api(`/api/v1/pricing?provider=${provider}`);
    if (serial !== state.requestSerial.pricing) return;
    state.pricing = payload;
    if (ledger) renderLedgerPricing(payload);
    else renderPricing(payload);
    $("#savePricing").disabled = $("#addOverride").disabled = false;
  } catch (error) {
    if (serial !== state.requestSerial.pricing) return;
    $("#pricingMeta").textContent = "—";
    $("#pricingOverrideList").innerHTML = `<div class="empty-state">${escapeHTML(error.message)}</div>`;
  }
}

function renderLedgerPricing(payload) {
  const unpriced = payload.unpriced_models || [];
  $("#pricingMeta").textContent = t("pricing.ledgerMeta", {
    currency: payload.currency, count: i18n.formatNumber(unpriced.length), tokens: fullToken(payload.unpriced_tokens || 0)
  });
  const notes = $("#pricingNotes");
  notes.innerHTML = (payload.notes || []).map((key) => `<li>${escapeHTML(t(`pricing.note.${key}`))}</li>`).join("");
  notes.hidden = !notes.children.length;
  renderLedgerCatalog(payload);
  const list = $("#pricingOverrideList");
  list.innerHTML = "";
  for (const item of unpriced) {
    if (item.reason_kind === "manual_unpriced") continue; // its manual card follows
    const card = document.createElement("article");
    card.className = "override-card unpriced-card";
    card.innerHTML = `<div class="override-card-head"><div><strong>${escapeHTML(item.model || t("pricing.unknownName"))}</strong><small>${escapeHTML(t("pricing.unpricedRequests", { requests: i18n.formatNumber(item.requests), tokens: fullToken(item.tokens) }))}</small></div>${item.model && item.reason_kind === "unverified_rate" ? `<button class="text-button copper pressable" type="button">${escapeHTML(t("pricing.setRate"))}</button>` : ""}</div><p class="override-hint">${escapeHTML(reasonText(item.reason_kind, item.reason))}</p>`;
    $("button", card)?.addEventListener("click", () => { appendLedgerOverrideCard({ model: item.model }).focus(); renderAutoMap(); });
    list.appendChild(card);
  }
  for (const row of payload.overrides || []) appendLedgerOverrideCard(row);
  if (!list.children.length) list.innerHTML = `<div class="empty-state">${escapeHTML(t("pricing.ledgerEmpty"))}</div>`;
  renderAutoMap();
}

function renderLedgerCatalog(payload) {
  const separate = payload.separate_1h_cache_write;
  const columns = separate ? "ledger-1h" : "ledger";
  const tier = (entry) => entry.min_prompt_tokens > 0 ? t("pricing.tier", { tokens: i18n.formatNumber(entry.min_prompt_tokens - 1) }) : "";
  const head = `<div class="catalog-row header ${columns}"><span>${escapeHTML(t("pricing.catalogModel"))}</span><span>${escapeHTML(t("pricing.validFrom"))}</span><span>Input</span><span>Cached</span><span>${separate ? "Write 5m" : "Write"}</span>${separate ? "<span>Write 1h</span>" : ""}<span>Output</span></div>`;
  const rows = (payload.catalog || []).map((entry) => `<div class="catalog-row ${columns}"><span><a href="${escapeHTML(entry.source)}" target="_blank" rel="noreferrer">${escapeHTML(entry.model)}</a>${tier(entry) ? `<small>${escapeHTML(tier(entry))}</small>` : ""}</span><span>${escapeHTML(entry.valid_from || t("pricing.sinceLaunch"))}</span><span>${entry.input}</span><span>${entry.cache_read}</span><span>${entry.cache_write || "—"}</span>${separate ? `<span>${entry.cache_write_1h ?? "—"}</span>` : ""}<span>${entry.output}</span></div>`).join("");
  $("#pricingCatalog").innerHTML = head + rows;
}

// appendLedgerOverrideCard returns the card's model field.
function appendLedgerOverrideCard(row) {
  const list = $("#pricingOverrideList");
  if ($(".empty-state", list)) list.innerHTML = "";
  const separate = state.pricing?.separate_1h_cache_write;
  const value = (key) => row[key] == null ? "" : escapeHTML(String(row[key]));
  const card = document.createElement("article");
  card.className = "override-card";
  card.dataset.ledgerOverride = "";
  const mode = row.unpriced ? "unpriced" : row.alias_of ? "alias" : "custom";
  const targets = [...new Set((state.pricing?.catalog || []).map((entry) => entry.model))];
  const aliasOptions = targets.map((model) => `<option value="${escapeHTML(model)}" ${row.alias_of === model ? "selected" : ""}>${escapeHTML(model)}</option>`).join("");
  card.innerHTML = `<div class="override-card-head"><div><input class="override-model" data-field="model" value="${value("model")}" placeholder="${escapeHTML(t("pricing.placeholder"))}" aria-label="${escapeHTML(t("pricing.catalogModel"))}"><small>${escapeHTML(t("pricing.localCustom"))}</small></div><button class="remove-override pressable" type="button"></button></div>
    <div class="override-mode">
      <label>${escapeHTML(t("pricing.mode"))}<select data-rate-mode><option value="alias" ${mode === "alias" ? "selected" : ""}>${escapeHTML(t("pricing.alias"))}</option><option value="custom" ${mode === "custom" ? "selected" : ""}>${escapeHTML(t("pricing.custom"))}</option><option value="unpriced" ${mode === "unpriced" ? "selected" : ""}>${escapeHTML(t("pricing.keepUnpriced"))}</option></select></label>
      <label class="alias-field">${escapeHTML(t("pricing.publicModel"))}<select data-alias><option value="">${escapeHTML(t("pricing.chooseModel"))}</option>${aliasOptions}</select></label>
    </div>
    <div class="custom-rate-grid">
      <label>${escapeHTML(t("pricing.validFrom"))}<input type="date" data-field="valid_from" value="${value("valid_from")}"></label>
      <label>${escapeHTML(t("pricing.validTo"))}<input type="date" data-field="valid_to" value="${value("valid_to")}"></label>
      <label>${escapeHTML(t("pricing.minPrompt"))}<input data-field="min_prompt_tokens" inputmode="numeric" value="${value("min_prompt_tokens")}" placeholder="0"></label>
      <span></span>
      <label>Input<input data-rate="input" inputmode="decimal" value="${value("input")}" placeholder="USD / 1M"></label>
      <label>Cached<input data-rate="cache_read" inputmode="decimal" value="${value("cache_read")}" placeholder="USD / 1M"></label>
      <label>${separate ? "Write 5m" : "Cache Write"}<input data-rate="cache_write" inputmode="decimal" value="${value("cache_write")}" placeholder="USD / 1M"></label>
      ${separate ? `<label>Write 1h<input data-rate="cache_write_1h" inputmode="decimal" value="${value("cache_write_1h")}" placeholder="USD / 1M"></label>` : ""}
      <label>Output<input data-rate="output" inputmode="decimal" value="${value("output")}" placeholder="USD / 1M"></label>
    </div>
    <p class="override-hint"></p>`;
  list.appendChild(card);
  const modelInput = $("[data-field=model]", card);
  const removeButton = $(".remove-override", card);
  // A model that maps automatically gets "restore" instead of "remove": it
  // drops every manual card of the model, so the automatic mapping applies.
  const updateRemove = () => { removeButton.textContent = t(autoTargetOf(modelInput.value) ? "pricing.restoreAuto" : "action.remove"); };
  const updateMode = () => {
    const value = $("[data-rate-mode]", card).value;
    $(".alias-field", card).classList.toggle("hidden", value !== "alias");
    $(".custom-rate-grid", card).classList.toggle("hidden", value !== "custom");
    $(".override-hint", card).textContent = t(value === "alias" ? "pricing.aliasLedgerHint" : value === "unpriced" ? "pricing.unpricedHint" : "pricing.ledgerRateHint");
  };
  $("[data-rate-mode]", card).addEventListener("change", updateMode);
  modelInput.addEventListener("input", () => { updateRemove(); renderAutoMap(); });
  removeButton.addEventListener("click", () => {
    const key = modelKey(modelInput.value);
    if (autoTargetOf(key)) {
      for (const other of $$("[data-ledger-override]", list)) {
        if (modelKey($("[data-field=model]", other).value) === key) other.remove();
      }
    } else {
      card.remove();
    }
    renderAutoMap();
  });
  updateRemove();
  updateMode();
  return modelInput;
}

function collectLedgerOverrides() {
  const decimal = /^\d+(?:\.\d{1,4})?$/;
  return $$("[data-ledger-override]", $("#pricingOverrideList")).map((card) => {
    const separate = Boolean($("[data-rate=cache_write_1h]", card));
    const field = (name) => $(`[data-field=${name}]`, card).value.trim();
    const model = field("model");
    if (!model) throw new Error(t("pricing.modelRequired"));
    const mode = $("[data-rate-mode]", card).value;
    if (mode === "unpriced") return { model, unpriced: true };
    if (mode === "alias") {
      const alias = $("[data-alias]", card).value;
      if (!alias) throw new Error(t("pricing.aliasMissing", { model }));
      return { model, alias_of: alias };
    }
    const validFrom = field("valid_from");
    if (!validFrom) throw new Error(t("pricing.validFromMissing", { model }));
    const row = { model, valid_from: validFrom, valid_to: field("valid_to") || null, min_prompt_tokens: 0 };
    const minPrompt = field("min_prompt_tokens");
    if (minPrompt) {
      if (!/^\d+$/.test(minPrompt)) throw new Error(t("pricing.minPromptInvalid", { model }));
      row.min_prompt_tokens = Number(minPrompt);
    }
    const required = ["input", "cache_read", "cache_write", "output", ...(separate ? ["cache_write_1h"] : [])];
    for (const key of required) {
      const rate = $(`[data-rate=${key}]`, card).value.trim();
      if (!rate) throw new Error(t("pricing.rateMissing", { model, rate: key }));
      if (!decimal.test(rate)) throw new Error(t("pricing.rateInvalid", { model, places: 4 }));
      row[key] = Number(rate);
    }
    return row;
  });
}

function renderPricing(payload) {
  const unpriced = payload.unpriced_models || [];
  $("#pricingMeta").textContent = t("pricing.meta", { currency: payload.currency, date: payload.catalog_as_of, count: i18n.formatNumber(unpriced.length) });
  renderCatalog(payload.catalog || []);
  const overrides = payload.overrides || {};
  // Overrides are saved under the model's name in lower case.
  const observed = new Map(unpriced.map((item) => [modelKey(item.key), usageTotal(item.usage)]));
  const models = new Set([...observed.keys(), ...Object.keys(overrides)]);
  const list = $("#pricingOverrideList");
  list.innerHTML = "";
  for (const model of models) {
    if (model === UNKNOWN) {
      const tokens = observed.get(model);
      list.insertAdjacentHTML("beforeend", `<article class="override-card"><div class="override-card-head"><div><strong>${escapeHTML(t("pricing.unknownName"))}</strong><small>${escapeHTML(t("pricing.observed", { tokens: fullToken(tokens) }))}</small></div></div><p class="override-hint">${escapeHTML(t("pricing.unknownHint"))}</p></article>`);
      continue;
    }
    appendOverrideCard(model, overrides[model], observed.get(model));
  }
  if (!list.children.length) list.innerHTML = `<div class="empty-state">${escapeHTML(t("pricing.empty"))}</div>`;
  renderAutoMap();
}

// modelKey is what tells the models of prices apart, as the server does: it
// gives the key of a name whose spelling is not it, such as one with a date.
const modelKey = (name) => {
  const key = String(name || "").trim().toLowerCase();
  return state.pricing?.model_keys?.[key] || key;
};

// autoTargetOf returns the built-in model a model name maps to automatically,
// or "" when it has none.
function autoTargetOf(model) {
  const key = modelKey(model);
  return (state.pricing?.auto_mapped || []).find((row) => modelKey(row.model) === key)?.target || "";
}

function manualCardModels() {
  const list = $("#pricingOverrideList");
  const ledger = state.pricingProvider !== "codex";
  const names = ledger
    ? $$("[data-ledger-override] [data-field=model]", list).map((input) => input.value)
    : $$("[data-pricing-model]", list).map((card) => card.dataset.pricingModel);
  return new Set(names.map(modelKey));
}

// ledgerTodayRate returns the base rate row of a ledger model in effect today.
function ledgerTodayRate(model) {
  const today = todayKey();
  let best = null;
  for (const row of state.pricing?.catalog || []) {
    if (row.model !== model || row.min_prompt_tokens > 0 || (row.valid_from || "") > today) continue;
    if (!best || (row.valid_from || "") >= (best.valid_from || "")) best = row;
  }
  return best;
}

// renderAutoMap lists the automatically mapped models that no manual card in
// the dialog overrides, with the prices they are charged at.
function renderAutoMap() {
  const box = $("#pricingAutoMap");
  const ledger = state.pricingProvider !== "codex";
  $("#pricingAutoHint").textContent = ledger ? `${t("pricing.autoHint")} ${t("pricing.autoLedgerHint")}` : t("pricing.autoHint");
  const manual = manualCardModels();
  const rows = (state.pricing?.auto_mapped || []).filter((row) => !manual.has(modelKey(row.model)));
  if (!rows.length) {
    box.innerHTML = `<div class="empty-state">${escapeHTML(t("pricing.autoEmpty"))}</div>`;
    return;
  }
  const separate = ledger && state.pricing?.separate_1h_cache_write;
  const columns = separate ? "auto-1h" : "auto";
  const head = `<div class="catalog-row header ${columns}"><span>${escapeHTML(t("pricing.catalogModel"))}</span><span>${escapeHTML(t("pricing.autoTarget"))}</span><span>Input</span><span>Cached</span><span>${separate ? "Write 5m" : "Write"}</span>${separate ? "<span>Write 1h</span>" : ""}<span>Output</span></div>`;
  box.innerHTML = head + rows.map((row) => {
    let name = row.target;
    let rates;
    if (ledger) {
      const rate = ledgerTodayRate(row.target) || {};
      rates = [rate.input, rate.cache_read, rate.cache_write || "—", ...(separate ? [rate.cache_write_1h ?? "—"] : []), rate.output];
    } else {
      const entry = (state.pricing?.catalog || []).find((item) => item.model === row.target) || {};
      name = entry.display_name || row.target;
      rates = [entry.input_usd_per_million, entry.cached_input_usd_per_million, entry.cache_write_input_usd_per_million || "—", entry.output_usd_per_million];
    }
    const tokens = row.tokens ? `<small>${escapeHTML(t("pricing.observed", { tokens: fullToken(row.tokens) }))}</small>` : "";
    return `<div class="catalog-row ${columns}"><span class="auto-model">${escapeHTML(row.model)}${tokens}<button class="remove-override pressable" type="button" data-remove-auto="${escapeHTML(row.model)}">${escapeHTML(t("pricing.removeAuto"))}</button></span><span>${escapeHTML(name)}</span>${rates.map((value) => `<span>${escapeHTML(String(value ?? "—"))}</span>`).join("")}</div>`;
  }).join("");
  for (const button of $$("[data-remove-auto]", box)) {
    button.addEventListener("click", () => {
      const model = button.dataset.removeAuto;
      const row = rows.find((item) => item.model === model);
      if (ledger) appendLedgerOverrideCard({ model, unpriced: true }).focus();
      else appendOverrideCard(model, { unpriced: true }, row?.tokens ?? null);
      renderAutoMap();
    });
  }
}

function renderCatalog(catalog) {
  $("#pricingCatalog").innerHTML = `<div class="catalog-row header"><span>${escapeHTML(t("pricing.catalogModel"))}</span><span>Input</span><span>Cached</span><span>Write</span><span>Output</span></div>${catalog.map((entry) => `<div class="catalog-row">${entry.source ? `<a href="${escapeHTML(entry.source)}" target="_blank" rel="noreferrer">${escapeHTML(entry.display_name)}</a>` : `<span>${escapeHTML(entry.display_name)}</span>`}<span>${escapeHTML(entry.input_usd_per_million)}</span><span>${escapeHTML(entry.cached_input_usd_per_million)}</span><span>${escapeHTML(entry.cache_write_input_usd_per_million || "—")}</span><span>${escapeHTML(entry.output_usd_per_million)}</span></div>`).join("")}`;
}

// The rates of a Codex model, and what the dialog calls them.
const CODEX_RATES = [["input", "Input"], ["cached_input", "Cached"], ["cache_write_input", "Cache Write"], ["output", "Output"]];

// A model without an override only shows that it has no price. That is saved
// only once the user asks for it, by adding the model.
function appendOverrideCard(name, override = null, observedTokens = null) {
  const model = modelKey(name);
  const list = $("#pricingOverrideList");
  if ($('.empty-state', list)) list.innerHTML = "";
  const there = $$("[data-pricing-model]", list).find((card) => card.dataset.pricingModel === model);
  if (there) {
    const mode = $("[data-rate-mode]", there);
    if ("chosen" in there.dataset || mode.value !== "unpriced") toast(t("pricing.duplicate"), true);
    else there.dataset.chosen = "";
    mode.focus();
    return;
  }
  const mode = override?.unpriced ? "unpriced" : override?.alias_of ? "alias" : override ? "custom" : "unpriced";
  const auto = autoTargetOf(model);
  const aliasOptions = (state.pricing?.catalog || []).map((entry) => `<option value="${escapeHTML(entry.model)}" ${override?.alias_of === entry.model ? "selected" : ""}>${escapeHTML(entry.display_name)}</option>`).join("");
  const card = document.createElement("article");
  card.className = "override-card";
  card.dataset.pricingModel = model;
  if (override) card.dataset.chosen = "";
  card.innerHTML = `<div class="override-card-head"><div><strong>${escapeHTML(model)}</strong><small>${observedTokens == null ? escapeHTML(t("pricing.localCustom")) : escapeHTML(t("pricing.observed", { tokens: fullToken(observedTokens) }))}</small></div><button class="remove-override pressable" type="button">${escapeHTML(t(auto ? "pricing.restoreAuto" : "action.remove"))}</button></div>
    <div class="override-mode">
      <label>${escapeHTML(t("pricing.mode"))}<select data-rate-mode><option value="unpriced" ${mode === "unpriced" ? "selected" : ""}>${escapeHTML(t(model === "codex-auto-review" ? "pricing.defaultZero" : "pricing.keepUnpriced"))}</option><option value="alias" ${mode === "alias" ? "selected" : ""}>${escapeHTML(t("pricing.alias"))}</option><option value="custom" ${mode === "custom" ? "selected" : ""}>${escapeHTML(t("pricing.custom"))}</option></select></label>
      <label class="alias-field">${escapeHTML(t("pricing.publicModel"))}<select data-alias><option value="">${escapeHTML(t("pricing.chooseModel"))}</option>${aliasOptions}</select></label>
      <div class="custom-rate-grid">
        ${CODEX_RATES.map(([name, label]) => `<label>${label}<input data-rate="${name}_usd_per_million" inputmode="decimal" value="${escapeHTML(override?.[`${name}_usd_per_million`] || "")}" placeholder="USD / 1M"></label>`).join("")}
      </div>
      <p class="override-hint">${escapeHTML(t("pricing.rateHint"))}</p>
    </div>`;
  list.appendChild(card);
  const updateMode = () => {
    const value = $('[data-rate-mode]', card).value;
    $('.alias-field', card).classList.toggle("hidden", value !== "alias");
    $('.custom-rate-grid', card).classList.toggle("hidden", value !== "custom");
    $('.override-hint', card).classList.toggle("hidden", value === "unpriced");
  };
  $('[data-rate-mode]', card).addEventListener("change", updateMode);
  $('.remove-override', card).addEventListener("click", () => { card.remove(); renderAutoMap(); });
  updateMode();
}

function collectPricingOverrides() {
  const overrides = {};
  const decimal = /^\d+(?:\.\d{1,3})?$/;
  for (const card of $$('[data-pricing-model]', $("#pricingOverrideList"))) {
    const model = card.dataset.pricingModel;
    const mode = $('[data-rate-mode]', card).value;
    if (mode === "unpriced") {
      // An entry stops the model from mapping automatically, now or once it
      // is used. The one that is free by default has nothing to stop.
      if ("chosen" in card.dataset && model !== "codex-auto-review") overrides[model] = { unpriced: true };
      continue;
    }
    if (mode === "alias") {
      const alias = $('[data-alias]', card).value;
      if (!alias) throw new Error(t("pricing.aliasMissing", { model }));
      overrides[model] = { alias_of: alias };
      continue;
    }
    overrides[model] = {};
    for (const [name] of CODEX_RATES) {
      const rate = $(`[data-rate=${name}_usd_per_million]`, card).value.trim();
      if (!rate) throw new Error(t("pricing.rateMissing", { model, rate: name }));
      if (!decimal.test(rate)) throw new Error(t("pricing.rateInvalid", { model, places: 3 }));
      overrides[model][`${name}_usd_per_million`] = rate;
    }
  }
  return overrides;
}

async function savePricing() {
  const provider = state.pricingProvider;
  const ledger = provider !== "codex";
  let overrides;
  try { overrides = ledger ? collectLedgerOverrides() : collectPricingOverrides(); } catch (error) { toast(error.message, true); return; }
  const button = $("#savePricing");
  const tabs = $$("[data-pricing-provider]");
  button.disabled = true;
  // Another source's rates would replace the ones being saved, which a failure
  // leaves on screen to try again.
  for (const tab of tabs) tab.disabled = true;
  // The dialog may be closed and opened anew meanwhile, for any source. Then it
  // stays open, and what it loads tells when it can be saved.
  const opening = state.requestSerial.pricing;
  const saving = send(`/api/v1/pricing/overrides?provider=${provider}`, { overrides }, "PUT").then(invalidateDataCache);
  state.pricingSave = saving.catch(() => {});
  try {
    await saving;
  } catch (error) {
    if (opening === state.requestSerial.pricing) button.disabled = false;
    toast(error.message, true);
    return;
  } finally {
    for (const tab of tabs) tab.disabled = false;
  }
  toast(t("pricing.saved"));
  if (opening === state.requestSerial.pricing) closeDialog($("#pricingDialog"));
  await loadCurrentView();
}

function setupPricing() {
  $("#pricingButton").addEventListener("click", openPricingDialog);
  $("#addOverride").addEventListener("click", () => {
    const input = $("#newOverrideModel");
    const model = input.value.trim();
    if (!model) { toast(t("pricing.modelRequired"), true); return; }
    if (state.pricingProvider !== "codex") appendLedgerOverrideCard({ model }).focus();
    else appendOverrideCard(model, { unpriced: true });
    renderAutoMap();
    input.value = "";
  });
  for (const tab of $$("[data-pricing-provider]")) {
    tab.addEventListener("click", () => { if (tab.dataset.pricingProvider !== state.pricingProvider) loadPricing(tab.dataset.pricingProvider); });
  }
  $("#newOverrideModel").addEventListener("keydown", (event) => {
    if (event.key === "Enter" && !event.isComposing) { event.preventDefault(); $("#addOverride").click(); }
  });
  $("#savePricing").addEventListener("click", savePricing);
}
