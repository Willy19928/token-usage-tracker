(() => {
  let status = null;
  let answers = true; // whether the service told its status when it was last asked
  let pending = ""; // the action the service is asked for
  let timer;
  let initialVersion;
  let generation = 0;
  let directoryDirty = false;
  const busy = () => ["downloading", "installing"].includes(status?.phase);
  const dialog = $("#updateDialog");

  function statusText() {
    if (pending === "check") return t("update.checking");
    if (!answers) return t(busy() ? "update.reconnecting" : "update.unavailable");
    if (!status) return "";
    const phase = status.checking ? "checking" : busy() || ["rolled_back", "failed"].includes(status.phase) ? status.phase : status.available ? "available" : status.error ? "checkFailed" : status.phase === "updated" ? "updated" : status.latest_version ? "latestAlready" : "unchecked";
    return t(`update.${phase}`, { version: status.latest_version }) + (status.backup ? ` ${t("update.backup")}` : "");
  }

  function render() {
    const locked = Boolean(pending) || busy();
    $("#autoCheckUpdates").disabled = Boolean(pending);
    $("#checkUpdates").disabled = locked || Boolean(status?.checking);
    $("#installUpdate").disabled = locked || directoryDirty || !status?.available || !status.can_install || status.checking;
    $("#updateDownloadDir").disabled = $("#resetUpdateDirectory").disabled = locked;
    $("#saveUpdateDirectory").disabled = locked || !directoryDirty;
    $("#openUpdateDirectory").disabled = Boolean(pending) || directoryDirty || !status?.can_open_download_dir;
    $("#copyUpdateDirectory").disabled = directoryDirty || !status?.download_dir;
    $("#updateStatus").textContent = statusText();
    // What was wrong before the service stopped answering says nothing now.
    $("#updateError").classList.toggle("hidden", !answers || !status?.error);
    // A change of it that was not saved is taken back.
    $("#autoCheckUpdates").checked = Boolean(status?.auto_check);
    if (!status) return;
    $("#updateCurrent").textContent = `v${status.current_version}`;
    $("#updateLatest").textContent = status.latest_version ? `v${status.latest_version}` : "—";
    if (!directoryDirty) $("#updateDownloadDir").value = status.download_dir || "";
    $("#updateLastDownload").classList.toggle("hidden", !status.last_download);
    $("#updateLastDownload").textContent = status.last_download ? t("update.lastDownload", {path: status.last_download}) : "";
    $("#updateDirectoryHint").textContent = t(directoryDirty ? "update.directoryUnsaved" : "update.directoryHint");
    // Only relevant when there is something to install; next to "updated" or
    // "latest already" it would contradict the status line.
    $("#updatePortable").classList.toggle("hidden", status.can_install || !status.available);
    $("#updateError").textContent = serverText(status.error) || "";
    if (/^https:\/\/github\.com\/Willy19928\/token-usage-tracker\/releases(?:\/tag\/v\d+\.\d+\.\d+)?$/.test(status.release_url)) $("#updateReleaseLink").href = status.release_url;
    const dismissed = readStorage("token-usage-update-dismissed") === status.latest_version;
    $("#updateBanner").classList.toggle("hidden", !status.available || dismissed || busy());
    $("#updateBannerText").textContent = t("update.available", { version: status.latest_version });
  }

  function schedule() {
    clearTimeout(timer);
    timer = setTimeout(refresh, busy() ? 2000 : document.hidden ? 600000 : 30000);
  }

  async function refresh() {
    if (pending) return schedule();
    const requestGeneration = ++generation;
    try {
      const next = await api("/api/v1/updates");
      if (requestGeneration !== generation || pending) return;
      status = next;
      answers = true;
      initialVersion ||= status.current_version;
      if (initialVersion !== status.current_version && status.phase === "updated") { location.reload(); return; }
      render();
    } catch {
      if (requestGeneration !== generation || pending) return;
      answers = false;
      render();
    } finally { schedule(); }
  }

  async function action(endpoint, body) {
    if (pending) return;
    // status is null until the service has answered once.
    const previousAutoCheck = status?.auto_check;
    if (status && endpoint === "preferences" && Object.hasOwn(body, "auto_check")) status.auto_check = body.auto_check;
    generation++;
    pending = endpoint;
    render();
    let failed = false;
    try {
      status = await send(`/api/v1/updates/${endpoint}`, body);
      answers = true;
      if (endpoint === "preferences" && Object.hasOwn(body, "download_dir")) { directoryDirty = false; toast(t("update.directorySaved")); }
    } catch (error) {
      failed = true;
      if (status && endpoint === "preferences") status.auto_check = previousAutoCheck;
      // Installing stops the service, which can cut the answer off; an answer
      // that refuses starts nothing.
      if (status && endpoint === "install" && !error.status) status.phase = "installing";
      toast(error.message, true);
    }
    pending = "";
    render();
    // What went wrong is part of the status too, such as of a check.
    if (failed) await refresh();
    else schedule();
  }

  ["#updateButton", "#reviewUpdate"].forEach((id) => $(id).addEventListener("click", () => { openDialog(dialog); refresh(); }));
  $("#dismissUpdate").addEventListener("click", () => { if (!status) return; writeStorage("token-usage-update-dismissed", status.latest_version); render(); });
  $("#checkUpdates").addEventListener("click", () => action("check", {}));
  $("#autoCheckUpdates").addEventListener("change", (event) => action("preferences", { auto_check: event.target.checked }));
  $("#updateDownloadDir").addEventListener("input", () => { directoryDirty = true; render(); });
  $("#updateDownloadDir").addEventListener("keydown", (event) => { if (event.key === "Enter" && !event.isComposing && directoryDirty && !pending && !busy()) { event.preventDefault(); action("preferences", {download_dir: $("#updateDownloadDir").value}); } });
  $("#saveUpdateDirectory").addEventListener("click", () => action("preferences", {download_dir: $("#updateDownloadDir").value}));
  $("#resetUpdateDirectory").addEventListener("click", () => action("preferences", {download_dir: ""}));
  $("#openUpdateDirectory").addEventListener("click", () => action("open-directory", {}));
  $("#copyUpdateDirectory").addEventListener("click", async () => {
    if (!status) return;
    try { await navigator.clipboard.writeText(status.download_dir); toast(t("update.directoryCopied")); }
    catch { toast(t("update.copyFailed"), true); }
  });
  $("#installUpdate").addEventListener("click", () => {
    if (!status?.available || !status.can_install || busy() || pending || directoryDirty) return;
    action("install", { version: status.latest_version, confirm: true });
  });
  window.addEventListener("token-usage-locale-change", render);
  document.addEventListener("visibilitychange", () => { if (!document.hidden) refresh(); else schedule(); });
  refresh();
})();
