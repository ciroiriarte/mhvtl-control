/*
 * mhvtl-control dashboard client (framework-free, no build step).
 *
 * Security + operational-correctness rewrite (P0 hardening):
 *   - XSS-safe: ALL API-derived DOM is built with createElement + textContent /
 *     setAttribute. No API value is ever assigned to innerHTML. Where a template
 *     string is unavoidable it is routed through VTL.esc / VTL.attr.
 *   - Bearer token kept IN MEMORY by default; persisted only with the explicit
 *     "Remember on this device" opt-in; a Forget control clears it. The token is
 *     never written to the console/logs.
 *   - Node isolation: switching the managed node bumps a generation counter,
 *     aborts in-flight requests, greys the panels and disables mutating controls
 *     until a health probe confirms the new node. Every response and every
 *     mutation is dropped if the generation advanced while it was in flight.
 *
 * Pure helpers live in core.js and are exposed as window.VTL.
 */
(function () {
  "use strict";

  var core = window.VTL;
  if (!core) {
    // core.js failed to load; fail loud rather than silently running unsafe.
    document.addEventListener("DOMContentLoaded", function () {
      var m = document.getElementById("library-rack");
      if (m) { m.textContent = "Dashboard failed to load (core.js missing)."; }
    });
    return;
  }
  var esc = core.esc, buildMountBody = core.buildMountBody, isStale = core.isStale;
  var canSendMutation = core.canSendMutation;
  var coerceArray = core.coerceArray, coerceNumber = core.coerceNumber, fmtBytes = core.fmtBytes;
  var filterSlots = core.filterSlots, countSlots = core.countSlots, slotIsOccupied = core.slotIsOccupied;
  var driveState = core.driveState, firstEmptyDrive = core.firstEmptyDrive, mountCandidates = core.mountCandidates;
  var emptyLocations = core.emptyLocations, fmtRatio = core.fmtRatio, validBarcode = core.validBarcode;
  var expandBarcodes = core.expandBarcodes, parseSizeMB = core.parseSizeMB, buildMediaPatch = core.buildMediaPatch;
  var dataOnlyError = core.dataOnlyError, mamGroups = core.mamGroups, buildMAMPatch = core.buildMAMPatch;
  var mediaLocText = core.mediaLocText, filterMedia = core.filterMedia;
  var nodeRows = core.nodeRows;
  var capabilityNotice = core.capabilityNotice, findingRows = core.findingRows, problemText = core.problemText;
  var buildValidateBody = core.buildValidateBody;
  var writesEditable = core.writesEditable, stageFileRows = core.stageFileRows, planSummary = core.planSummary;
  var forceRemaining = core.forceRemaining, fmtCountdown = core.fmtCountdown, applyErrorAction = core.applyErrorAction;
  var stageEditable = core.stageEditable;
  var presetWarning = core.presetWarning, wizardDefaultHome = core.wizardDefaultHome;
  var wizardHomeHint = core.wizardHomeHint;
  var stageOutcome = core.stageOutcome, outcomeUnread = core.outcomeUnread;
  var resolvePersonality = core.resolvePersonality, modelPresets = core.modelPresets, createLimits = core.createLimits;
  var freeTargets = core.freeTargets, usedIDs = core.usedIDs, usedAddresses = core.usedAddresses, usedSerials = core.usedSerials;
  var usedNAAs = core.usedNAAs, dropsPartialStage = core.dropsPartialStage, validateFiles = core.validateFiles;
  var wizardDefaults = core.wizardDefaults, librarySerial = core.librarySerial, driveVendorFor = core.driveVendorFor;
  var wizardErrors = core.wizardErrors, wizardRequests = core.wizardRequests;
  var systemFields = core.systemFields, buildSystemPatch = core.buildSystemPatch, intField = core.intField;
  var libraryAttrFields = core.libraryAttrFields, driveAttrFields = core.driveAttrFields, buildAttrPatch = core.buildAttrPatch;
  var buildSlotPatch = core.buildSlotPatch, buildSlotDelete = core.buildSlotDelete, buildSlotsAdd = core.buildSlotsAdd;

  /* ---- library view state (US-F6: search / filter / table / multi-lib) --
   * These persist across refreshes so a running search/filter is not reset by
   * background polling. lastLibData caches the last successful /libraries
   * payload so the toolbar can re-render without a refetch.                  */
  var libView = { query: "", state: "all", table: false, selected: null };
  var lastLibData = null;
  var openNodeLinks = {}; // device key -> true while its /dev/tape links are expanded

  /* ---- media view state: search / location filter, and the last /media
   * payload with the library and generation it was fetched for.           */
  var mediaView = { query: "", where: "all" };
  var lastMedia = null; // { libId, gen, data }

  /* ---- configuration view state: the library shown, the application it
   * is checked for, and the last payloads, so the selectors re-render
   * without a refetch.                                                   */
  var cfgView = { selected: null, app: "" };
  var lastCfg = null;    // { caps, config, personalities }

  /* ---- staged configuration change (plan 4.2): the daemon holds the
   * stage; the dashboard keeps its id, its last answer, the node generation
   * it belongs to, and the last dry run.                                 */
  var cfgStage = null;   // { id, data, gen, plan (planSummary), result, target, appCheck }

  /* ---- localStorage (errors surfaced, never silently implying success) -- */
  var LS_THEME = "mhvtl-control.theme";
  var LS_ORIGIN = "mhvtl-control.origin";
  var LS_TOKEN = "mhvtl-control.token";
  var LS_REMEMBER = "mhvtl-control.remember";
  var LS_AUTO = "mhvtl-control.autorefresh"; // "0" when the viewer paused it

  function lsGet(k) {
    try { return localStorage.getItem(k); } catch (e) { return null; }
  }
  // lsSet THROWS on failure so callers can surface it (private-mode, quota).
  function lsSet(k, v) { localStorage.setItem(k, v); }
  function lsDel(k) { try { localStorage.removeItem(k); } catch (e) { /* best effort */ } }

  /* ---- node state (in memory) ------------------------------------------ */
  var NodeState = {
    origin: "",      // "" == same origin (Local)
    token: "",       // kept in memory unless remember
    remember: false,
    nodeId: "",
    generation: 0,   // bumped on every target switch
    health: "unknown", // "unknown" | "ok" | "err"
  };

  var mutationsEnabled = false; // gated on a successful health probe
  var currentAbort = null;      // AbortController for the active refresh cycle
  var writesInFlight = 0;       // POST/PATCH/DELETE requests not yet answered
  var refreshesInFlight = 0;    // refresh() cycles not yet settled
  // drawn holds, per panel, the viewSignature it was last drawn from, so a
  // background refresh skips a rebuild that would draw the same thing.
  var drawn = {};

  /* ---- small DOM builders ---------------------------------------------- */
  function mk(tag, opts) {
    opts = opts || {};
    var n = document.createElement(tag);
    if (opts.class) { n.className = opts.class; }
    // key names the element across re-renders (see preserve).
    if (opts.key) { n.setAttribute("data-view-key", String(opts.key)); }
    if (opts.text != null) { n.textContent = String(opts.text); }
    if (opts.attrs) {
      Object.keys(opts.attrs).forEach(function (k) {
        n.setAttribute(k, String(opts.attrs[k]));
      });
    }
    if (opts.children) {
      opts.children.forEach(function (c) { if (c) { n.appendChild(c); } });
    }
    return n;
  }
  function clear(node) { while (node && node.firstChild) { node.removeChild(node.firstChild); } }
  function $(id) { return document.getElementById(id); }

  // preserve runs draw, which rebuilds root, and keeps the scroll offsets,
  // open <details> and focus of root's keyed elements across it (#77).
  // Controls are rebuilt rather than patched because each is bound to the
  // data it was drawn from.
  function preserve(root, draw) {
    var saved = core.captureView(root, document.activeElement);
    draw();
    core.restoreView(root, saved);
  }

  /* ---- theme ----------------------------------------------------------- */
  function applyTheme(t) {
    if (t !== "modern" && t !== "classic") { t = "modern"; }
    document.documentElement.setAttribute("data-theme", t);
    var sel = $("theme-select");
    if (sel) { sel.value = t; }
    try { lsSet(LS_THEME, t); } catch (e) { /* theme persistence is non-critical */ }
  }

  /* ---- toast (transient success feedback) ------------------------------ */
  function toast(msg) {
    var wrap = $("toast-wrap");
    if (!wrap) { return; }
    var t = mk("div", { class: "toast", text: msg });
    wrap.appendChild(t);
    setTimeout(function () {
      t.classList.add("leaving");
      setTimeout(function () { if (t.parentNode) { t.parentNode.removeChild(t); } }, 300);
    }, 3500);
  }

  /* ---- per-panel status region ----------------------------------------- *
   * Each panel owns its region so one failing refresh never overwrites
   * another's error. Errors are dismissable and are only replaced by a
   * successful refresh of the SAME panel — never auto-cleared before shown.  */
  function PanelStatus(regionId) {
    var region = $(regionId);
    // sticky is a warning about a partly failed action (placing stopped, an
    // import not stored). It outlives refreshes, which follow every action and
    // would otherwise wipe it before it is read, until dismissed or the node
    // changes.
    var sticky = null;
    // shown is the standing error box (not the sticky warning); its fromLoad
    // is true when it came from reading the panel, which a later successful
    // read replaces, and false for a failed action, which stays.
    var shown = null;
    function errorBox(msg, onDismiss) {
      var box = mk("div", { class: "panel-error" });
      box.appendChild(mk("span", { class: "msg", text: String(msg) }));
      var x = mk("button", { class: "dismiss", text: "✕", attrs: { type: "button", "aria-label": "Dismiss" } });
      x.addEventListener("click", function () {
        if (box.parentNode) { box.parentNode.removeChild(box); }
        if (onDismiss) { onDismiss(); }
      });
      box.appendChild(x);
      return box;
    }
    // noteEls are standing notes about the panel's data (fabrics.conf
    // problems), redrawn with it by notes() and kept across ok() and error().
    var noteEls = [];
    function keepSticky() {
      if (sticky) { region.appendChild(sticky); }
      noteEls.forEach(function (n) { region.appendChild(n); });
    }
    return {
      loading: function () {
        if (!region) { return; }
        // Keep any standing error block; just mark that a refresh is running.
        var line = region.querySelector(".status-line");
        if (!line) { line = mk("span", { class: "status-line" }); region.insertBefore(line, region.firstChild); }
        line.className = "status-line loading";
        line.textContent = "Refreshing…";
      },
      ok: function () {
        if (!region) { return; }
        shown = null;
        clear(region);
        var now = new Date();
        region.appendChild(mk("span", {
          class: "status-line",
          text: "Updated " + now.toLocaleTimeString(),
        }));
        keepSticky();
      },
      // quietOk follows a background refresh. The region is an alert, so
      // rewriting "Updated …" on every poll would be announced each time; it
      // only changes when the refresh clears an error from reading the panel.
      // A failed action's error and the sticky warning stay.
      quietOk: function () {
        if (shown && shown.parentNode === region && shown.fromLoad) { this.ok(); }
      },
      grey: function () {
        if (!region) { return; }
        sticky = null;
        shown = null;
        noteEls = [];
        clear(region);
        region.appendChild(mk("span", { class: "status-line loading", text: "Switching node…" }));
      },
      // error shows msg. src is "load" for a failed read of the panel,
      // "poll" for one in a background refresh, and absent for a failed
      // action. A poll that keeps failing the same way says it once rather
      // than on every tick.
      error: function (msg, src) {
        if (!region) { return; }
        msg = String(msg);
        if (src === "poll" && shown && shown.parentNode === region && shown.msg === msg) { return; }
        clear(region);
        var box = errorBox(msg, function () { if (shown === box) { shown = null; } clear(region); keepSticky(); });
        box.msg = msg;
        box.fromLoad = src === "load" || src === "poll";
        shown = box;
        region.appendChild(box);
        keepSticky();
      },
      // notes replaces the standing notes with lines.
      notes: function (lines) {
        if (!region) { return; }
        noteEls.forEach(function (n) { if (n.parentNode) { n.parentNode.removeChild(n); } });
        noteEls = coerceArray(lines).map(function (l) { return mk("span", { class: "status-note", text: String(l) }); });
        noteEls.forEach(function (n) { region.appendChild(n); });
      },
      warn: function (msg) {
        if (!region) { return; }
        if (sticky && sticky.parentNode) { sticky.parentNode.removeChild(sticky); }
        var box = errorBox(msg, function () { if (sticky === box) { sticky = null; } });
        sticky = box;
        region.appendChild(box);
      },
    };
  }
  var sysStatus = PanelStatus("system-status-region");
  var libStatus = PanelStatus("lib-status");
  var diskStatus = PanelStatus("disk-status");
  var transportStatus = PanelStatus("transport-status");
  var mediaStatus = PanelStatus("media-status");
  var configStatus = PanelStatus("config-status");
  var findingsStatus = PanelStatus("findings-status");

  // busy toggles aria-busy on a panel <section> for assistive tech during loads.
  function busy(panelId, on) {
    var p = $(panelId);
    if (p) { p.setAttribute("aria-busy", on ? "true" : "false"); }
  }

  /* ---- API client (node-aware) ----------------------------------------- *
   * Applies NodeState.origin as base URL and a Bearer token. Parses the
   * {error:{code,message}} envelope and surfaces .status / .code on the Error.
   * The token is never logged.                                              */
  function api(path, opts) {
    opts = opts || {};
    var headers = {};
    if (NodeState.token) { headers["Authorization"] = "Bearer " + NodeState.token; }
    var body;
    if (opts.body !== undefined && opts.body !== null) {
      headers["Content-Type"] = "application/json";
      body = JSON.stringify(opts.body);
    }
    var base = NodeState.origin ? NodeState.origin.replace(/\/+$/, "") : "";
    // opts.read marks a POST that changes nothing (the validation).
    var write = (opts.method || "GET") !== "GET" && !opts.read;
    if (write) {
      writesInFlight++;
      // A background refresh still reading could redraw this change's
      // button enabled while it runs.
      if (bgAbort) { bgAbort.abort(); }
    }
    var p = fetch(base + path, {
      method: opts.method || "GET",
      headers: headers,
      body: body,
      signal: opts.signal,
    }).then(function (r) {
      var ct = r.headers.get("content-type") || "";
      var isJSON = ct.indexOf("json") >= 0;
      if (!r.ok) {
        return (isJSON ? r.json().catch(function () { return {}; }) : Promise.resolve({}))
          .then(function (j) {
            var code = (j && j.error && j.error.code) || "";
            var msg = (j && j.error && j.error.message) || (r.status + " " + r.statusText);
            var err = new Error(msg);
            err.status = r.status;
            err.code = code;
            err.body = j || {};
            throw err;
          });
      }
      if (r.status === 204) { return null; }
      return isJSON ? r.json() : r.text();
    });
    if (write) {
      p.then(function () { writesInFlight--; }, function () { writesInFlight--; });
    }
    return p;
  }

  /* ---- node badge ------------------------------------------------------ */
  function updateBadge() {
    var label = $("node-label"), dot = $("node-health-dot"), text = $("node-health-text");
    if (label) { label.textContent = NodeState.origin ? NodeState.origin : "Local"; }
    if (dot) { dot.className = "dot " + NodeState.health; }
    if (text) {
      text.textContent = NodeState.health === "ok" ? "ok"
        : NodeState.health === "err" ? "unreachable"
        : "connecting…";
    }
  }

  /* ---- renderers (XSS-safe, no innerHTML of API data) ------------------ */
  function kvRow(k, v) {
    return mk("tr", { children: [
      mk("th", { text: k }),
      mk("td", { text: v }),
    ] });
  }

  function renderSystem(s) {
    preserve($("system-status"), function () { drawSystem(s); });
  }
  function drawSystem(s) {
    s = s || {};
    // Topbar host summary (textContent only).
    var stat = $("sys-stat");
    if (stat) {
      clear(stat);
      stat.appendChild(document.createTextNode("host "));
      stat.appendChild(mk("b", { text: s.hostname || "?" }));
      stat.appendChild(document.createTextNode(" · "));
      stat.appendChild(mk("b", { text: String(s.cpu_count != null ? s.cpu_count : "?") }));
      stat.appendChild(document.createTextNode(" cpu · mem "));
      stat.appendChild(mk("b", { text: fmtBytes(s.mem_total_bytes) }));
    }
    var la = coerceArray(s.load_average).map(function (x) { return coerceNumber(x); });
    var transports = coerceArray(s.active_transports).map(function (x) { return String(x); });
    var body = $("system-status");
    clear(body);
    var tbody = mk("tbody", { children: [
      kvRow("Hostname", s.hostname || "—"),
      kvRow("OS / Kernel", (s.os || "") + " " + (s.kernel_version || "")),
      kvRow("Arch", s.architecture || "—"),
      kvRow("CPUs", String(s.cpu_count != null ? s.cpu_count : "—")),
      kvRow("Memory", fmtBytes(s.mem_available_bytes) + " free / " + fmtBytes(s.mem_total_bytes)),
      kvRow("Load", la.length ? la.join("  ") : "—"),
      kvRow("Transports", transports.length ? transports.join(", ") : "—"),
    ] });
    body.appendChild(mk("table", { children: [tbody] }));
    var chNote = core.kernelChNote(s.kernel_ch);
    if (chNote) { body.appendChild(mk("p", { class: "warn", text: chNote })); }
  }

  // renderService draws the Service table below the system table
  // (mhvtl-control#14) from GET /service (svc), or the reason it could not
  // be read ({error}), with the Start, Stop and Restart buttons of the
  // target and each library, and the last action's result.
  var svcLast = null;   // the GET /service drawn
  var svcCaps = null;   // GET /config/capabilities, for the buttons
  var svcBusy = false;  // a service dry run or action is in flight
  var svcResult = null; // core.serviceResultText of the last action
  function renderService(svc) {
    preserve($("service-status"), function () { drawService(svc); });
  }
  function redrawService() {
    drawn.service = null;
    renderService(svcLast || { error: "not read yet" });
  }
  // serviceScope is the scope of a Service table row: "target", a library
  // id, or null for a row without actions.
  function serviceScope(key) {
    if (key === "svc-target") { return "target"; }
    var m = /^svc-lib-(\d+)$/.exec(key);
    return m ? Number(m[1]) : null;
  }
  function serviceButtons(svc, scope, key) {
    return mk("div", { class: "svc-actions", children: ["start", "stop", "restart"].map(function (action) {
      var allowed = core.serviceActionAllowed(svcCaps, svc, scope, action);
      var label = action.charAt(0).toUpperCase() + action.slice(1);
      var b = mk("button", { class: "btn sm", text: label, key: key + "-" + action,
        attrs: { type: "button", "aria-label": label + " " + (scope === "target" ? "mhvtl.target" : "library " + scope) } });
      b.disabled = !mutationsEnabled || svcBusy || !allowed.ok;
      if (allowed.reason) { b.title = allowed.reason; }
      b.addEventListener("click", function () { serviceCheck(scope, action); });
      return b;
    }) });
  }
  function drawService(svc) {
    var body = $("service-status");
    clear(body);
    body.appendChild(mk("h3", { class: "svc-head", text: "Service" }));
    if (!svc || svc.error) {
      body.appendChild(mk("p", { class: "muted", text: "Service status unavailable" + (svc && svc.error ? ": " + svc.error : "") }));
      return;
    }
    var rows = core.serviceRows(svc).map(function (r) {
      var scope = serviceScope(r.key);
      var unit = mk("td", { children: [mk("span", { text: r.name })] });
      if (r.notes.length) {
        unit.appendChild(mk("div", { class: "badges", children: r.notes.map(function (n) {
          return mk("span", { class: "badge" + (n === "ch exposed" ? " unknown" : ""), text: n });
        }) }));
      }
      return mk("tr", { children: [
        unit,
        mk("td", { children: [mk("span", { class: "badge " + r.cls, text: r.state })] }),
        mk("td", { class: "mono", text: r.pid || "—" }),
        mk("td", { class: "nowrap", text: r.uptime || "—" }),
        mk("td", { children: scope === null ? [] : [serviceButtons(svc, scope, r.key)] }),
      ] });
    });
    if (rows.length) {
      body.appendChild(mk("div", { class: "svc-scroll", key: "svc-scroll", children: [
        mk("table", { class: "svc-table", children: [
          mk("thead", { children: [mk("tr", { children: [
            mk("th", { text: "Unit" }), mk("th", { text: "State" }), mk("th", { text: "PID" }), mk("th", { text: "Up" }), mk("th", { text: "" }),
          ] })] }),
          mk("tbody", { children: rows }),
        ] }),
      ] }));
    }
    if (svc.manager !== "systemd") {
      body.appendChild(mk("p", { class: "muted", text: "Unit states need the apply helper (mhvtl-control-apply.socket)." }));
    }
    if (svcResult) {
      body.appendChild(mk("p", { class: svcResult.tone === "ok" ? "ok" : svcResult.tone === "info" ? "muted" : svcResult.tone,
        key: "svc-result", attrs: { role: "status" }, text: svcResult.text }));
      if (svcResult.tail) { body.appendChild(mk("pre", { class: "diff", key: "svc-tail", text: svcResult.tail })); }
    }
    body.appendChild(mk("p", { class: "muted", text: core.serviceBackendText(svc) }));
    coerceArray(svc.errors).forEach(function (e) {
      body.appendChild(mk("p", { class: "warn", text: String(e) }));
    });
  }

  var servicePath = core.servicePath;
  // serviceAnswer is a service call's answer: the body, which carries the
  // result for every answer of the helper, or one built from the error.
  function serviceAnswer(e, scope, action) {
    if (e && e.body && e.body.result) { return e.body; }
    return { action: action, target: scope === "target", library: scope === "target" ? null : scope,
      error: { code: (e && e.code) || "", message: String((e && e.message) || e) } };
  }
  // serviceCheck runs the dry run of action on scope, then asks to confirm
  // what it would do, or to confirm the unloads of a drive_loaded plan.
  function serviceCheck(scope, action) {
    var gen = NodeState.generation;
    svcBusy = true;
    svcResult = { tone: "info", text: "Checking…" };
    redrawService();
    api(servicePath(scope, action), { method: "POST", body: { dry_run: true }, read: true }).catch(function (e) {
      if (e && e.name === "AbortError") { throw e; }
      return serviceAnswer(e, scope, action);
    }).then(function (res) {
      if (isStale(gen, NodeState.generation)) { svcBusy = false; svcResult = null; return; }
      svcBusy = false;
      svcResult = null;
      var c = core.serviceConfirmText(action, scope, res, svcLast);
      if (!c.ok) {
        svcResult = { tone: "error", text: c.text, tail: "" };
        redrawService();
        return;
      }
      redrawService();
      var plan = core.planSummary(res);
      var run = function (token) { serviceRun(scope, action, plan.units, token); };
      if (plan.force) {
        openForceDialog(plan.force, { title: c.title + " with unload", detail: c.text, okLabel: "Unload and " + action,
          intro: "The action puts each loaded cartridge back in its slot, then stops and restarts these drives:", onOk: run });
        return;
      }
      openConfirm(c.title, c.text, c.okLabel, function () { run(""); });
    }).catch(function (e) {
      if (isStale(gen, NodeState.generation)) { svcBusy = false; svcResult = null; return; }
      svcBusy = false;
      svcResult = e && e.name === "AbortError" ? null : { tone: "error", text: String((e && e.message) || e), tail: "" };
      redrawService();
    });
  }
  // serviceRun carries out the action with the dry run's units, shows its
  // result in the Service table and reads every panel again.
  function serviceRun(scope, action, units, token) {
    var gen = NodeState.generation;
    svcBusy = true;
    svcResult = { tone: "info", text: action.charAt(0).toUpperCase() + action.slice(1) + " running…" };
    redrawService();
    var body = { units: units };
    if (token) { body.force_token = token; }
    api(servicePath(scope, action), { method: "POST", body: body }).catch(function (e) {
      return serviceAnswer(e, scope, action);
    }).then(function (res) {
      if (isStale(gen, NodeState.generation)) { svcBusy = false; svcResult = null; return; }
      svcBusy = false;
      svcResult = core.serviceResultText(res);
      redrawService();
      refresh();
    }).catch(function (e) {
      // A fault drawing the result must not leave every button disabled.
      console.error("service action:", e);
      svcBusy = false;
      svcResult = { tone: "error", text: String((e && e.message) || e), tail: "" };
      redrawService();
    });
  }

  // scsiAddr returns a drive's own SCSI address and NAA. It never borrows the
  // library's: that would label every drive with the changer's identity.
  // Returns {addr, naa} where either may be "" when unknown.
  function scsiAddr(d) {
    var c = d ? d.channel : null, t = d ? d.target : null, l = d ? d.lun : null;
    var addr = (c != null && t != null && l != null)
      ? (coerceNumber(c) + ":" + coerceNumber(t) + ":" + coerceNumber(l)) : "";
    var naa = (d && d.naa) ? String(d.naa) : "";
    return { addr: addr, naa: naa };
  }

  // telemetryBadges builds the compression, encryption and SCSI-addressing
  // badges for a drive.
  // All values go through textContent (mk `text`), so API data is never HTML.
  function telemetryBadges(lib, d) {
    var wrap = mk("div", { class: "badges" });
    if (d.compression_enabled) {
      var ctype = d.compression_type ? String(d.compression_type) : "on";
      var factor = coerceNumber(d.compression_factor);
      wrap.appendChild(mk("span", {
        class: "badge comp on",
        text: "compression " + ctype + (factor > 0 ? " ×" + factor : ""),
        attrs: { title: "Data compression enabled (" + ctype + ")" },
      }));
    } else {
      wrap.appendChild(mk("span", { class: "badge comp off", text: "compression off" }));
    }
    var enc = core.encryptionBadge(d);
    if (enc) {
      wrap.appendChild(mk("span", { class: enc.cls, text: enc.text, attrs: { title: enc.title } }));
    }
    var sa = scsiAddr(d);
    if (sa.addr) {
      wrap.appendChild(mk("span", { class: "badge scsi", text: "scsi " + sa.addr, attrs: { title: "SCSI channel:target:lun" } }));
    }
    if (sa.naa) {
      wrap.appendChild(mk("span", { class: "badge naa mono", text: "naa " + sa.naa, attrs: { title: "SCSI NAA identifier" } }));
    }
    return wrap;
  }

  // copyText puts text on the clipboard. navigator.clipboard needs a secure
  // context (HTTPS or localhost); elsewhere fall back to a hidden textarea.
  function copyText(text) {
    if (navigator.clipboard && window.isSecureContext) {
      navigator.clipboard.writeText(text).then(
        function () { toast("Copied " + text); },
        function () { toast("Copy failed; select the path instead"); });
      return;
    }
    var ta = mk("textarea", { attrs: { readonly: "", "aria-hidden": "true" } });
    ta.value = text;
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    var ok = false;
    try { ok = document.execCommand("copy"); } catch (e) { ok = false; }
    document.body.removeChild(ta);
    toast(ok ? "Copied " + text : "Copy failed; select the path instead");
  }

  // nodeRow shows one node path (shortened to `shown` when given) with a
  // button that copies the full path.
  function nodeRow(label, path, shown) {
    var btn = mk("button", { class: "btn xs ghost copy", text: "copy", key: "copy/" + path, attrs: { type: "button", "aria-label": "Copy " + path } });
    btn.addEventListener("click", function () { copyText(path); });
    return mk("div", { class: "node-row", children: [
      mk("span", { class: "node-k", text: label }),
      mk("code", { class: "node-v", text: shown || path, attrs: { title: path } }),
      btn,
    ] });
  }

  // nodesBlock shows a device's nodes (st/nst/sg/sch) with copy buttons and
  // its /dev/tape links in a collapsed list. Returns null when the device
  // wasn't found on this host (no "nodes" in the API entry). `key` keeps
  // the link list open across re-renders.
  function nodesBlock(nodes, what, key) {
    var nr = nodeRows(nodes);
    if (!nr.rows.length && !nr.links.length) { return null; }
    var box = mk("div", { class: "nodes", attrs: { role: "group", "aria-label": what + " device nodes" } });
    nr.rows.forEach(function (r) { box.appendChild(nodeRow(r.label, r.path)); });
    if (nr.links.length) {
      var det = mk("details", { class: "node-links", key: "links/" + key });
      det.open = openNodeLinks[key] === true;
      det.addEventListener("toggle", function () { openNodeLinks[key] = det.open; });
      det.appendChild(mk("summary", { key: "links/" + key + "/summary", text: "/dev/tape links (" + nr.links.length + ")" }));
      nr.links.forEach(function (l) {
        det.appendChild(nodeRow(l.label, l.path, l.path.replace(/^.*\//, "")));
      });
      box.appendChild(det);
    }
    return box;
  }

  // locText renders a {kind, number} source location for display.
  function locText(loc) {
    return (loc.kind === "map" ? "MAP " : "slot ") + coerceNumber(loc.number);
  }

  // Build a drive card. `lib` is the raw library object. Load state comes
  // ONLY from the live changer view (core.driveState); without it the card
  // shows the configured topology and claims nothing about the drive's media.
  function driveCard(lib, d) {
    // Generation this control is built under. Every mutation launched from this
    // card captures it so canSendMutation() can reject a click that lands after
    // the node was switched (belt to the grey-until-render braces).
    var renderGen = NodeState.generation;
    var driveId = coerceNumber(d.id);
    var st = driveState(lib, d);
    // Mount and Unmount share one key, so focus stays on the button a load
    // or unload turns into.
    var kp = "lib" + coerceNumber(lib.id) + "/drive" + driveId;
    var card = mk("div", { class: "drive" + (st.state === "loaded" ? " loaded" : "") });

    card.appendChild(mk("span", { class: "id", text: "drive " + driveId }));
    card.appendChild(mk("br"));
    card.appendChild(mk("span", { class: "pid", text: d.product || "" }));

    // drive.slot is the drive's configured POSITION in the library (its data
    // transfer element number), not a storage slot.
    if (coerceNumber(d.slot) > 0) {
      card.appendChild(mk("div", {
        class: "loaded-info mono",
        text: "configured position " + coerceNumber(d.slot),
        attrs: { title: "Drive position in the library from device.conf (Library ID … Slot)" },
      }));
    }
    if (st.state === "loaded") {
      card.appendChild(mk("div", {
        class: "loaded-info mono",
        text: (st.barcode || "(no barcode)") + (st.source ? " · from " + locText(st.source) : ""),
      }));
    } else if (st.state === "empty") {
      card.appendChild(mk("div", { class: "loaded-info", text: "empty" }));
    } else {
      card.appendChild(mk("span", {
        class: "badge unknown",
        text: "unknown (changer not reachable)",
        attrs: { title: lib.live_error ? String(lib.live_error) : "Live changer state unavailable" },
      }));
    }

    card.appendChild(telemetryBadges(lib, d));
    var dn = nodesBlock(d.nodes, "drive " + driveId, "lib" + coerceNumber(lib.id) + "/drive" + driveId);
    if (dn) { card.appendChild(dn); }

    var actions = mk("div", { class: "drive-actions" });
    if (st.state === "loaded") {
      var unmountBtn = mk("button", { class: "btn sm", text: "Unmount", key: kp + "/load", attrs: { type: "button", "aria-label": "Unmount drive " + driveId } });
      unmountBtn.disabled = !mutationsEnabled;
      unmountBtn.addEventListener("click", function () { doUnmount(lib.id, driveId, unmountBtn, renderGen); });
      actions.appendChild(unmountBtn);
      var expBtn = mk("button", { class: "btn sm", text: "Export", key: kp + "/export", attrs: { type: "button", "aria-label": "Export the cartridge in drive " + driveId + " to the MAP" } });
      expBtn.disabled = !mutationsEnabled || lib.map_open === true;
      expBtn.title = lib.map_open === true ? "the MAP is open: close it first" : "Unload and move the cartridge to the first empty MAP slot";
      expBtn.addEventListener("click", function () {
        mutate({
          renderGen: renderGen, btn: expBtn, what: "export",
          path: libPath(lib.id, "/map/export"), body: { drive: driveId },
          done: function (res) { return "Exported" + moveText(res && res.move); },
        });
      });
      actions.appendChild(expBtn);
    } else {
      var mountBtn = mk("button", { class: "btn sm", text: "Mount", key: kp + "/load", attrs: { type: "button", "aria-label": "Mount a cartridge into drive " + driveId } });
      mountBtn.disabled = !mutationsEnabled || st.state !== "empty";
      if (st.state !== "empty") { mountBtn.title = "drive state unknown: changer not reachable"; }
      mountBtn.addEventListener("click", function () { openMountPicker(lib, driveId, renderGen); });
      actions.appendChild(mountBtn);
    }
    var statsBtn = mk("button", { class: "btn sm ghost", text: "Stats", key: kp + "/stats", attrs: { type: "button", "aria-label": "Show statistics for drive " + driveId } });
    statsBtn.addEventListener("click", function () { openStats(lib, d); });
    actions.appendChild(statsBtn);
    card.appendChild(actions);
    return card;
  }

  // mapArea renders a library's Import/Export (MAP) slots as a DISTINCT region
  // (US-F7), visually separate from storage slots, with the MAP door state
  // and its controls: open/close, eject everything to the shelf, and import a
  // shelf cartridge. "Load from MAP" mounts that MAP slot ({drive, map}) into
  // the first drive the changer reports empty; "Move to slot" stores it in the
  // first empty storage slot.
  function mapArea(lib) {
    var renderGen = NodeState.generation;
    var maps = coerceArray(lib.maps);
    var live = lib.live === true;
    var isOpen = lib.map_open === true;
    var box = mk("div", { class: "map-area" });
    var top = mk("div", { class: "map-top" });
    top.appendChild(mk("div", { class: "map-head", text: "Import / Export (MAP)" }));
    box.appendChild(top);
    if (!maps.length) {
      box.appendChild(mk("p", { class: "muted", text: "No import/export (MAP) slots." }));
      return box;
    }
    if (typeof lib.map_open === "boolean") {
      top.appendChild(mk("span", {
        class: "map-state" + (isOpen ? " open" : ""),
        text: isOpen ? "MAP OPEN — the robot cannot reach these slots" : "MAP closed",
      }));
    } else if (!live) {
      top.appendChild(mk("span", { class: "map-state", text: "state unknown (changer not reachable)" }));
    }
    top.appendChild(mk("span", { class: "spacer" }));

    var mapCounts = countSlots(maps);
    var libId = coerceNumber(lib.id);
    var doorBtn = mk("button", { class: "btn sm", text: isOpen ? "Close" : "Open", key: "lib" + libId + "/map/door", attrs: { type: "button", "aria-label": (isOpen ? "Close" : "Open") + " the MAP" } });
    doorBtn.disabled = !mutationsEnabled || !live;
    doorBtn.title = !live ? "changer not reachable"
      : isOpen ? "Close the MAP so the robot can reach its slots again"
        : "Open the MAP (the robot cannot reach its slots while it is open)";
    doorBtn.addEventListener("click", function () {
      mutate({
        renderGen: renderGen, btn: doorBtn, what: isOpen ? "close MAP" : "open MAP",
        path: libPath(libId, isOpen ? "/map/close" : "/map/open"),
        done: function () { return "MAP " + (isOpen ? "closed" : "opened"); },
      });
    });
    top.appendChild(doorBtn);

    var ejectBtn = mk("button", { class: "btn sm", text: "Eject all to shelf", key: "lib" + libId + "/map/eject", attrs: { type: "button" } });
    ejectBtn.disabled = !mutationsEnabled || !live || mapCounts.occupied === 0;
    ejectBtn.title = !live ? "changer not reachable"
      : mapCounts.occupied === 0 ? "the MAP is empty"
        : "Take every cartridge in the MAP out of the library (media stays on disk)";
    ejectBtn.addEventListener("click", function () {
      var bcs = [];
      maps.forEach(function (m) { if (slotIsOccupied(m)) { bcs.push(String(m.barcode || "(no barcode)")); } });
      openConfirm("Eject MAP to shelf",
        "Take " + bcs.length + " cartridge" + (bcs.length === 1 ? "" : "s") + " (" + bcs.join(", ") +
        ") out of library #" + libId + ". Their media stays on disk; import them again from the Media panel.",
        "Eject", function () {
          mutate({
            renderGen: renderGen, btn: ejectBtn, what: "eject MAP",
            path: libPath(libId, "/map/eject"),
            done: function (res) {
              var out = coerceArray(res && res.ejected).map(String);
              return out.length ? "Ejected to shelf: " + out.join(", ") : "MAP emptied";
            },
          });
        });
    });
    top.appendChild(ejectBtn);

    var importBtn = mk("button", { class: "btn sm", text: "Import…", key: "lib" + libId + "/map/import", attrs: { type: "button", "aria-label": "Import a shelf cartridge through the MAP" } });
    importBtn.disabled = !mutationsEnabled || !live || mapCounts.empty === 0;
    importBtn.title = !live ? "changer not reachable"
      : mapCounts.empty === 0 ? "the MAP is full" : "Put a shelf cartridge into the MAP";
    importBtn.addEventListener("click", function () { openImportDialog(libId, renderGen, null); });
    top.appendChild(importBtn);

    var emptyDrive = firstEmptyDrive(lib);
    var freeSlot = null;
    emptyLocations(lib).forEach(function (loc) { if (freeSlot === null && loc.kind === "slot") { freeSlot = loc.number; } });
    var list = mk("div", { class: "map-list" });
    maps.forEach(function (m) {
      var occ = slotIsOccupied(m);
      var num = coerceNumber(m.number);
      var cell = mk("div", { class: "map-slot" + (occ ? " full" : "") });
      cell.appendChild(mk("span", { class: "n mono", text: "MAP " + num }));
      cell.appendChild(mk("span", { class: "bc mono", text: occ ? String(m.barcode || "(no barcode)") : "—" }));

      var acts = mk("div", { class: "map-actions" });
      var imp = mk("button", { class: "btn sm", text: "Load from MAP", key: "lib" + libId + "/map" + num + "/load", attrs: { type: "button", "aria-label": "Import (load) the cartridge in MAP " + num + " into a drive" } });
      imp.disabled = !mutationsEnabled || !live || !occ || emptyDrive === null || isOpen;
      imp.title = !live ? "changer not reachable"
        : !occ ? "MAP slot is empty"
          : isOpen ? "the MAP is open: close it first"
            : (emptyDrive === null ? "no empty drive available to load into"
              : "Load the cartridge in this MAP slot into drive " + emptyDrive);
      imp.addEventListener("click", function () {
        doMount({ libId: libId, drive: emptyDrive }, { kind: "map", number: num }, imp, renderGen);
      });
      acts.appendChild(imp);

      if (occ) {
        var mv = mk("button", { class: "btn sm ghost", text: "Move to slot", key: "lib" + libId + "/map" + num + "/move", attrs: { type: "button", "aria-label": "Move the cartridge in MAP " + num + " to the first empty storage slot" } });
        mv.disabled = !mutationsEnabled || !live || isOpen || freeSlot === null;
        mv.title = !live ? "changer not reachable"
          : isOpen ? "the MAP is open: close it first"
            : freeSlot === null ? "no empty storage slot" : "Move to slot " + freeSlot;
        mv.addEventListener("click", function () {
          var from = { kind: "map", number: num }, to = { kind: "slot", number: freeSlot };
          mutate({
            renderGen: renderGen, btn: mv, what: "move",
            path: libPath(libId, "/move"), body: { from: from, to: to },
            done: function () { return "Moved " + String(m.barcode || "") + " from " + locText(from) + " to " + locText(to); },
          });
        });
        acts.appendChild(mv);
      }
      cell.appendChild(acts);
      list.appendChild(cell);
    });
    box.appendChild(list);
    return box;
  }

  // slotGridView renders the visual slot grid for an already-filtered slot set.
  function slotGridView(slots) {
    var grid = mk("div", { class: "slot-grid" });
    slots.forEach(function (sl) {
      var full = slotIsOccupied(sl);
      var cell = mk("div", { class: "slot" + (full ? " full" : "") });
      cell.appendChild(mk("span", { class: "n", text: "slot " + coerceNumber(sl.number) }));
      cell.appendChild(mk("span", { class: "bc", text: full ? String(sl.barcode || "(no barcode)") : "—" }));
      grid.appendChild(cell);
    });
    return grid;
  }

  // slotTableView renders the compact table (slot, barcode, status, actions)
  // alternative for an already-filtered slot set. Mount loads an occupied slot
  // into the first empty drive; Export takes it to the first empty MAP slot;
  // Move… picks an empty storage or MAP slot. All need live state.
  function slotTableView(lib, slots) {
    var renderGen = NodeState.generation;
    var emptyDrive = firstEmptyDrive(lib);
    var live = lib.live === true;
    var libId = coerceNumber(lib.id);
    var rows = slots.map(function (sl) {
      var full = slotIsOccupied(sl);
      var num = coerceNumber(sl.number);
      var bc = full ? String(sl.barcode || "") : "";
      var actionCell = mk("td", { class: "acts" });
      if (full) {
        var b = mk("button", { class: "btn sm", text: "Mount", key: "lib" + libId + "/slot" + num + "/mount", attrs: { type: "button", "aria-label": "Mount slot " + num + " into a drive" } });
        b.disabled = !mutationsEnabled || emptyDrive === null;
        b.title = !live ? "changer not reachable"
          : (emptyDrive === null ? "no empty drive available" : "Mount this slot into drive " + emptyDrive);
        b.addEventListener("click", function () { doMount({ libId: libId, drive: emptyDrive }, { kind: "slot", number: num }, b, renderGen); });
        actionCell.appendChild(b);

        var ex = mk("button", { class: "btn sm", text: "Export", key: "lib" + libId + "/slot" + num + "/export", attrs: { type: "button", "aria-label": "Export slot " + num + " to the MAP" } });
        ex.disabled = !mutationsEnabled || !live || lib.map_open === true;
        ex.title = !live ? "changer not reachable"
          : lib.map_open === true ? "the MAP is open: close it first" : "Move to the first empty MAP slot";
        ex.addEventListener("click", function () {
          mutate({
            renderGen: renderGen, btn: ex, what: "export",
            path: libPath(libId, "/map/export"), body: { slot: num },
            done: function (res) { return "Exported" + moveText(res && res.move); },
          });
        });
        actionCell.appendChild(ex);

        var mv = mk("button", { class: "btn sm ghost", text: "Move…", key: "lib" + libId + "/slot" + num + "/move", attrs: { type: "button", "aria-label": "Move slot " + num + " to another slot" } });
        mv.disabled = !mutationsEnabled || !live;
        if (!live) { mv.title = "changer not reachable"; }
        mv.addEventListener("click", function () { openMoveDialog(lib, { kind: "slot", number: num, barcode: bc }, renderGen); });
        actionCell.appendChild(mv);
      } else {
        actionCell.appendChild(document.createTextNode("—"));
      }
      return mk("tr", { children: [
        mk("td", { class: "mono", text: String(num) }),
        mk("td", { class: "mono", text: full ? (bc || "(no barcode)") : "—" }),
        mk("td", { text: full ? "occupied" : "empty" }),
        actionCell,
      ] });
    });
    var thead = mk("thead", { children: [mk("tr", { children: [
      mk("th", { text: "Slot" }), mk("th", { text: "Barcode" }), mk("th", { text: "Status" }), mk("th", { text: "Actions" }),
    ] })] });
    return mk("table", { class: "slot-table", children: [thead, mk("tbody", { children: rows })] });
  }

  // renderActiveLibrary renders ONE library (drives, MAP area, and the
  // bounded/filtered slot view with summary counts).
  function renderActiveLibrary(lib) {
    var slots = coerceArray(lib.slots);

    var block = mk("div", { class: "rack" });
    var title = mk("div");
    title.appendChild(mk("b", { text: (lib.vendor || "") + " " + (lib.product || "") }));
    title.appendChild(document.createTextNode(" "));
    title.appendChild(mk("span", { class: "muted mono", text: "#" + coerceNumber(lib.id) + " · " + (lib.serial || "") }));
    block.appendChild(title);
    var ln = nodesBlock(lib.nodes, "changer", "lib" + coerceNumber(lib.id));
    if (ln) { ln.classList.add("changer-nodes"); block.appendChild(ln); }
    if (lib.live !== true) {
      // Without the changer, slots show configured initial contents
      // (library_contents) and drives show no load state.
      block.appendChild(mk("p", {
        class: "muted",
        text: "Live changer state unavailable" + (lib.live_error ? ": " + String(lib.live_error) : "") +
          ". Showing configured contents; mounting is disabled.",
      }));
    }

    var driveRow = mk("div", { class: "drive-row" });
    coerceArray(lib.drives).forEach(function (d) { driveRow.appendChild(driveCard(lib, d)); });
    block.appendChild(driveRow);

    block.appendChild(mapArea(lib));

    // US-F6: per-library summary counts + searchable/filterable bounded slots.
    var counts = countSlots(slots);
    var shown = filterSlots(slots, { query: libView.query, state: libView.state });
    var summaryText = "slots: " + counts.total + " total · " + counts.occupied + " occupied · " + counts.empty + " empty";
    if (shown.length !== counts.total) { summaryText += " · showing " + shown.length; }
    block.appendChild(mk("div", { class: "slot-summary muted", text: summaryText }));

    var scroll = mk("div", { class: "slot-scroll", key: "lib" + coerceNumber(lib.id) + "/slots" });
    if (!slots.length) {
      scroll.appendChild(mk("p", { class: "muted", text: "No storage slots." }));
    } else if (!shown.length) {
      scroll.appendChild(mk("p", { class: "muted", text: "No slots match the current search/filter." }));
    } else if (libView.table) {
      scroll.appendChild(slotTableView(lib, shown));
    } else {
      scroll.appendChild(slotGridView(shown));
    }
    block.appendChild(scroll);
    return block;
  }

  function renderLibraries(data) {
    preserve($("library-rack"), function () { drawLibraries(data); });
  }
  function drawLibraries(data) {
    lastLibData = data; // cache so toolbar controls can re-render without refetch
    var libs = coerceArray(data && data.libraries);
    $("lib-count").textContent = libs.length ? "(" + libs.length + ")" : "";
    var rack = $("library-rack");
    var toolbar = $("lib-toolbar");
    var nav = $("library-nav");
    var selector = $("library-selector");
    clear(rack);

    if (!libs.length) {
      if (toolbar) { toolbar.hidden = true; }
      rack.appendChild(mk("p", { class: "muted", text: "No libraries configured." }));
      return;
    }
    if (toolbar) { toolbar.hidden = false; }

    // US-F6 multi-library navigation: a selector appears only when >1 library;
    // otherwise a single library renders directly with the selector hidden.
    if (nav) { nav.hidden = libs.length <= 1; }
    if (selector) {
      clear(selector);
      libs.forEach(function (lib) {
        var id = String(coerceNumber(lib.id));
        selector.appendChild(mk("option", {
          text: "#" + id + " — " + (lib.vendor || "") + " " + (lib.product || ""),
          attrs: { value: id },
        }));
      });
    }

    // Resolve the active library from the current selection, defaulting to the
    // first and repairing a stale selection.
    var active = null;
    if (libView.selected != null) {
      libs.forEach(function (lib) { if (String(coerceNumber(lib.id)) === String(libView.selected)) { active = lib; } });
    }
    if (!active) { active = libs[0]; }
    libView.selected = String(coerceNumber(active.id));
    if (selector) { selector.value = libView.selected; }

    rack.appendChild(renderActiveLibrary(active));
  }

  // rerenderLibraries re-renders from cached data when a toolbar control
  // (search / filter / table toggle / library selector) changes.
  function rerenderLibraries() {
    if (lastLibData) { renderLibraries(lastLibData); }
  }

  // diskStatusInfo maps the backend diskDTO.status enum to a TRUTHFUL label and
  // the format eligibility (US-F8). Only no_mvtl (format) and mvtl (reformat)
  // are formattable; in_use and probe_failed are blocked with a reason.
  function diskStatusInfo(d) {
    switch (String(d.status || "")) {
      case "mvtl":
        return { label: "MVTL cartridge", tone: "mvtl", action: "reformat" };
      case "no_mvtl":
        return { label: "No MVTL (unformatted)", tone: "none", action: "format" };
      case "probe_failed":
        return { label: "Probe failed", tone: "err", action: null,
          reason: "probe failed — the device could not be read, so it cannot be formatted" };
      case "in_use":
        return { label: "In use (mounted)", tone: "inuse", action: null,
          reason: "device is in use (mounted) — unmount it before formatting" };
      default:
        // No/unknown status: fall back to the mvtl_formatted flag.
        return d.mvtl_formatted
          ? { label: "MVTL cartridge", tone: "mvtl", action: "reformat" }
          : { label: "No MVTL (unformatted)", tone: "none", action: "format" };
    }
  }

  function renderDisks(data) {
    preserve($("disk-dock"), function () { drawDisks(data); });
  }
  function drawDisks(data) {
    var renderGen = NodeState.generation;
    var disks = coerceArray(data && data.disks);
    $("disk-count").textContent = disks.length ? "(" + disks.length + ")" : "";
    var dock = $("disk-dock");
    clear(dock);
    if (!disks.length) {
      dock.appendChild(mk("p", { class: "muted", text: "No candidate disks found." }));
      return;
    }
    disks.forEach(function (d) {
      var mvtl = d.mvtl_formatted && d.mvtl ? d.mvtl : null;
      var info = diskStatusInfo(d);
      var fmtKey = "disk/" + String(d.path || d.name || "") + "/format";
      var row = mk("div", { class: "disk" });

      var head = mk("div", { class: "head" });
      head.appendChild(mk("span", { class: "name", text: d.name || d.path || "?" }));
      // Distinct, truthful status label (US-F8).
      head.appendChild(mk("span", { class: "tag status " + info.tone, text: info.label }));
      head.appendChild(mk("span", { class: "muted", text: fmtBytes(d.size_bytes) }));
      if (mvtl) {
        head.appendChild(mk("span", {
          class: "muted mono",
          text: (mvtl.barcode || "") + " · " + (mvtl.vendor_id || "") + " " + (mvtl.product_id || ""),
        }));
      }

      // Format action: offered only for eligible media (US-F8).
      var fmtBtn;
      if (info.action === "format") {
        fmtBtn = mk("button", { class: "btn sm", text: "Format…", key: fmtKey, attrs: { type: "button", "aria-label": "Format " + (d.path || d.name || "disk") } });
        fmtBtn.disabled = !mutationsEnabled;
        fmtBtn.addEventListener("click", function () { openFormatDialog(d, renderGen); });
      } else if (info.action === "reformat") {
        fmtBtn = mk("button", { class: "btn sm", text: "Reformat…", key: fmtKey, attrs: { type: "button", "aria-label": "Reformat (erase) " + (d.path || d.name || "disk") } });
        fmtBtn.disabled = !mutationsEnabled;
        fmtBtn.addEventListener("click", function () { openFormatDialog(d, renderGen); });
      } else {
        fmtBtn = mk("button", { class: "btn sm", text: "Format…", key: fmtKey, attrs: { type: "button", title: info.reason, "aria-label": info.reason } });
        fmtBtn.disabled = true; // in_use / probe_failed: not formattable
      }
      head.appendChild(fmtBtn);
      row.appendChild(head);

      // Capacity relabel (US-F7): explicit "provisioned <X> / device <Y>", never
      // a misleading "used %". The bar is only shown when a cartridge provisions
      // a known capacity; its ARIA names it as provisioned-vs-device.
      if (mvtl) {
        var prov = coerceNumber(mvtl.total_capacity_bytes);
        var dev = coerceNumber(d.size_bytes);
        row.appendChild(mk("div", {
          class: "cap-line muted mono",
          text: "provisioned " + fmtBytes(prov) + " / device " + fmtBytes(dev),
        }));
        var pct = dev > 0 ? Math.min(100, Math.round((prov / dev) * 100)) : 0;
        var bar = mk("div", {
          class: "bar",
          attrs: {
            role: "progressbar",
            "aria-valuenow": String(prov),
            "aria-valuemin": "0",
            "aria-valuemax": String(dev),
            "aria-label": "cartridge provisioned capacity relative to device size",
          },
        });
        bar.appendChild(mk("span", { attrs: { style: "width:" + pct + "%" } }));
        row.appendChild(bar);
      }
      dock.appendChild(row);
    });
  }

  // renderTransports draws the Transport Map from GET /transports: a table
  // of LUNs and one of ACLs per target portal group, read-only.
  function renderTransports(data) {
    preserve($("transport-map"), function () { drawTransports(data); });
  }
  function onOff(v) { return v == null ? null : mk("span", { class: "badge " + (v ? "st-active" : "unknown"), text: v ? "enabled" : "disabled" }); }
  function drawTransports(data) {
    data = data || {};
    var view = core.transportView(data);
    var active = coerceArray(data.active_transports).map(String);
    $("transport-count").textContent = view.tpgs.length ? "(" + view.tpgs.length + ")" : "";
    var box = $("transport-map");
    clear(box);
    box.appendChild(mk("p", { class: "muted", text: "Active: " + (active.length ? active.join(", ") : "none") }));
    if (!data.configfs) {
      box.appendChild(mk("p", { class: "muted", text: "No LIO target in configfs (/sys/kernel/config/target): nothing is exported through TCMU, iSCSI, Fibre Channel or USB." }));
    } else if (!view.tpgs.length) {
      box.appendChild(mk("p", { class: "muted", text: "No fabric target is configured." }));
    }
    view.tpgs.forEach(function (g) {
      var sec = mk("div", { class: "transport-tpg", key: "tpg/" + g.key });
      var head = mk("div", { class: "head" });
      head.appendChild(mk("span", { class: "badge", text: g.transport }));
      head.appendChild(mk("span", { class: "name", text: g.wwn }));
      head.appendChild(mk("span", { class: "muted", text: g.fabric + " · TPG " + g.tag }));
      var en = onOff(g.enabled);
      if (en) { head.appendChild(en); }
      sec.appendChild(head);
      if (g.portals.length) {
        sec.appendChild(mk("div", { class: "muted mono cap-line", text: "Portals: " + g.portals.join(", ") }));
      }
      var lunRows = g.luns.map(function (l) {
        var st = onOff(l.enabled);
        return mk("tr", { children: [
          mk("td", { class: "mono", text: String(l.lun) }),
          mk("td", { class: "mono", text: l.backstore || "—" }),
          mk("td", { text: l.device || "—" }),
          mk("td", { children: st ? [st] : [] }),
        ] });
      });
      sec.appendChild(mk("div", { class: "svc-scroll", key: "luns/" + g.key, children: [
        mk("table", { class: "svc-table", attrs: { "aria-label": "LUNs of " + g.wwn }, children: [
          mk("thead", { children: [mk("tr", { children: [
            mk("th", { text: "LUN" }), mk("th", { text: "Backstore" }), mk("th", { text: "Device" }), mk("th", { text: "Backstore state" }),
          ] })] }),
          mk("tbody", { children: lunRows.length ? lunRows : [mk("tr", { children: [mk("td", { class: "muted", text: "No LUNs", attrs: { colspan: "4" } })] })] }),
        ] }),
      ] }));
      if (g.acls.length) {
        sec.appendChild(mk("div", { class: "svc-scroll", key: "acls/" + g.key, children: [
          mk("table", { class: "svc-table", attrs: { "aria-label": "Initiators allowed on " + g.wwn }, children: [
            mk("thead", { children: [mk("tr", { children: [
              mk("th", { text: "Initiator" }), mk("th", { text: "Mapped LUNs" }), mk("th", { text: "Session" }),
            ] })] }),
            mk("tbody", { children: g.acls.map(function (a) {
              return mk("tr", { children: [
                mk("td", { class: "mono", text: a.initiator }),
                mk("td", { class: "mono", text: a.luns.length ? a.luns.join(", ") : "—" }),
                mk("td", { children: [mk("span", { class: a.active ? "badge st-active" : "muted", text: a.session })] }),
              ] });
            }) }),
          ] }),
        ] }));
      }
      if (g.hidden.length) {
        sec.appendChild(mk("p", { class: "muted mono cap-line", text: "LUNs not shown (number too large): " + g.hidden.join(", ") }));
      }
      if (g.dynamic.length) {
        sec.appendChild(mk("p", { class: "muted mono cap-line", text: "Sessions without an ACL: " + g.dynamic.join(", ") }));
      }
      box.appendChild(sec);
    });
    if (view.unexported.length) {
      box.appendChild(mk("p", { class: "muted", text: "Backstores on no LUN: " + view.unexported.join(", ") }));
    }
    coerceArray(data.warnings).forEach(function (w) {
      box.appendChild(mk("p", { class: "warn", text: "Not read: " + String(w) }));
    });
  }

  // drawFCPorts draws the FC ports of GET /transports/fabrics/status (st)
  // under the map: per port its link, state and ACLs, read-only. Nothing
  // when fabrics.conf has no FC records.
  function drawFCPorts(st, m) {
    var v = core.fcPortsView(st, m);
    var box = $("fc-ports");
    clear(box);
    if (!v.show) { return; }
    box.appendChild(mk("h3", { text: "Fibre Channel ports" }));
    if (v.reason) {
      box.appendChild(mk("p", { class: "muted", text: "FC port status not available: " + v.reason }));
      return;
    }
    v.ports.forEach(function (p) {
      var sec = mk("div", { class: "transport-tpg", key: p.key });
      var head = mk("div", { class: "head" });
      head.appendChild(mk("span", { class: "badge", text: "fc" }));
      head.appendChild(mk("span", { class: "name", text: p.wwpn }));
      head.appendChild(mk("span", { class: "muted", text: p.driver + (p.host ? " · " + p.host : "") }));
      head.appendChild(mk("span", { class: "badge " + (p.linkUp ? "st-active" : "unknown"), text: p.link }));
      var en = onOff(p.enabled);
      head.appendChild(en || mk("span", { class: "badge unknown", text: "no target" }));
      if (p.degraded) { head.appendChild(mk("span", { class: "badge st-failed", text: "degraded" })); }
      if (p.experimental) { head.appendChild(mk("span", { class: "badge unknown", text: "experimental" })); }
      if (p.fcTape) { head.appendChild(mk("span", { class: "badge", text: "FC-Tape" })); }
      sec.appendChild(head);
      if (p.reason) { sec.appendChild(mk("p", { class: "warn cap-line", text: p.reason })); }
      if (p.fence) { sec.appendChild(mk("p", { class: "warn cap-line", text: "Fence stuck at " + p.fence })); }
      sec.appendChild(mk("div", { class: "muted mono cap-line", text: "LUNs linked: " + p.luns + " of " + p.plannedLuns }));
      sec.appendChild(mk("div", { class: "svc-scroll", key: "fcacls/" + p.key, children: [
        mk("table", { class: "svc-table", attrs: { "aria-label": "Initiators allowed on FC port " + p.wwpn }, children: [
          mk("thead", { children: [mk("tr", { children: [
            mk("th", { text: "Initiator WWPN" }), mk("th", { text: "Mapped LUNs" }), mk("th", { text: "Session" }), mk("th", { text: "Note" }),
          ] })] }),
          mk("tbody", { children: p.acls.length ? p.acls.map(function (a) {
            return mk("tr", { children: [
              mk("td", { class: "mono", text: a.name }),
              mk("td", { class: "mono", text: a.luns }),
              mk("td", { children: [mk("span", { class: a.active ? "badge st-active" : "muted", text: a.login })] }),
              mk("td", { class: a.note ? "warn" : "muted", text: a.note || "—" }),
            ] });
          }) : [mk("tr", { children: [mk("td", { class: "muted", text: "No initiators", attrs: { colspan: "4" } })] })] }),
        ] }),
      ] }));
      box.appendChild(sec);
    });
    if (v.stale.length) {
      box.appendChild(mk("p", { class: "muted mono cap-line", text: "No longer configured, removed at the next apply: " + v.stale.join(", ") }));
    }
    v.warnings.forEach(function (w) { box.appendChild(mk("p", { class: "warn", text: w })); });
  }

  /* ---- iSCSI export (fabrics.conf) -------------------------------------- *
   * One row per device.conf library and standalone drive, with Export, Edit
   * and Stop exporting, and the shared settings. Every change is a dry run
   * first (Preview: the diff and what the export service does), then the
   * apply. Offered only while capabilities.writes is "ok", as the
   * configuration editor. CHAP secrets stay in the dialog's password inputs,
   * which are cleared when it closes; nothing drawn shows one.            */
  var lastTransports = null; // GET /transports, null when not read
  var lastFabricsStatus = null; // GET /transports/fabrics/status, null when not read
  var iscsiState = { cfg: null, error: null, busy: false };
  // { mode: "bind" | "settings" | "unbind", row, gen, previewed, preview: {body, sha} of the last good preview }
  var iscsiCtx = null;

  function iscsiGate() {
    return core.iscsiAllowed({ caps: lastCfg && lastCfg.caps, reachable: mutationsEnabled, cfg: iscsiState.cfg,
      cfgError: iscsiState.error, busy: iscsiState.busy });
  }
  // iscsiGateFor is the gate of one action: Stop exporting may stay open
  // for a target with a plan problem while the others are closed.
  function iscsiGateFor(mode, row) {
    var gate = iscsiGate();
    return mode === "unbind" ? core.iscsiUnbindAllowed(gate, row) : gate;
  }
  function iscsiRowList() {
    return core.iscsiRows(lastCfg && lastCfg.config, iscsiState.cfg, lastTransports);
  }
  function renderISCSI() {
    preserve($("iscsi-export"), drawISCSI);
  }
  function redrawISCSI() {
    drawn.iscsi = null;
    renderISCSI();
  }
  function iscsiButton(text, label, key, gate, onClick) {
    var b = mk("button", { class: "btn sm", text: text, key: key, attrs: { type: "button", "aria-label": label } });
    b.disabled = !gate.ok;
    if (gate.reason) { b.title = gate.reason; }
    b.addEventListener("click", onClick);
    return b;
  }
  function iscsiLiveCell(r) {
    if (!r.exported) { return mk("td", { class: "muted", text: "—" }); }
    if (r.present === null) { return mk("td", { class: "muted", text: "not read" }); }
    if (!r.present) { return mk("td", { children: [mk("span", { class: "badge unknown", text: "not in configfs" })] }); }
    var td = mk("td", { children: [mk("span", { class: "badge st-active", text: "present" })] });
    if (r.enabled === false) { td.appendChild(mk("span", { class: "badge unknown", text: "disabled" })); }
    td.appendChild(mk("div", { class: "muted", text: r.luns + " LUN" + (r.luns === 1 ? "" : "s") + ", " +
      r.sessions + " session" + (r.sessions === 1 ? "" : "s") }));
    return td;
  }
  function drawISCSI() {
    var box = $("iscsi-export");
    if (!box) { return; }
    clear(box);
    var gate = iscsiGate();
    var cfg = iscsiState.cfg;
    var head = mk("div", { class: "iscsi-head", children: [mk("h3", { text: "iSCSI export" })] });
    box.appendChild(head);
    if (gate.hide) {
      box.appendChild(mk("p", { class: "muted", text: gate.reason }));
      return;
    }
    var iscsi = cfg.iscsi || {};
    head.appendChild(iscsiButton("Edit settings…", "Edit the iSCSI portals and base name", "iscsi-settings", gate,
      function () { iscsiOpen("settings", null); }));
    if (!gate.ok) { box.appendChild(mk("p", { class: "muted", text: "Changes unavailable: " + gate.reason })); }
    if (!cfg.exists) {
      box.appendChild(mk("p", { class: "muted", text: "fabrics.conf does not exist yet: the first change creates it." }));
    } else if (!iscsi.present) {
      box.appendChild(mk("p", { class: "muted", text: "fabrics.conf has no iSCSI section yet." }));
    }
    var portals = coerceArray(iscsi.portals).map(String);
    box.appendChild(mk("p", { class: "muted mono cap-line", text: "Portals: " + (portals.length ? portals.join(", ") : "none set") }));
    box.appendChild(mk("p", { class: "muted mono cap-line", text: "Base name: " + (iscsi.base_name ? String(iscsi.base_name) : "none set") }));
    if (!lastCfg) {
      box.appendChild(mk("p", { class: "muted", text: "device.conf not read yet: only the exported devices are listed." }));
    }
    var rows = iscsiRowList().map(function (r) {
      var acts = [];
      if (!r.exported) {
        acts.push(iscsiButton("Export…", "Export " + r.label + " over iSCSI", r.key + "-export", gate, function () { iscsiOpen("bind", r); }));
      } else {
        if (!r.orphan) {
          acts.push(iscsiButton("Edit…", "Edit the iSCSI export of " + r.label, r.key + "-edit", gate, function () { iscsiOpen("bind", r); }));
        }
        acts.push(iscsiButton("Stop exporting", "Stop exporting " + r.label + " over iSCSI", r.key + "-unbind",
          iscsiGateFor("unbind", r), function () { iscsiUnbind(r); }));
      }
      var chap = mk("td");
      if (r.exported) {
        chap.appendChild(mk("div", { text: r.chap }));
        chap.appendChild(mk("div", { class: "muted", text: r.mutualChap }));
      } else {
        chap.textContent = "—";
      }
      return mk("tr", { children: [
        mk("td", { text: r.label }),
        mk("td", { children: [mk("span", { class: "badge " + (r.exported ? "st-active" : "unknown"), text: r.exported ? "exported" : "not exported" })] }),
        mk("td", { class: "mono", text: r.wwn || "—" }),
        mk("td", { class: "mono", text: r.initiators.length ? r.initiators.join(", ") : (r.exported ? "none" : "—") }),
        chap,
        iscsiLiveCell(r),
        mk("td", { children: [mk("div", { class: "iscsi-actions", children: acts })] }),
      ] });
    });
    box.appendChild(mk("div", { class: "svc-scroll", key: "iscsi-rows", children: [
      mk("table", { class: "svc-table", attrs: { "aria-label": "iSCSI export per device" }, children: [
        mk("thead", { children: [mk("tr", { children: ["Device", "Export", "IQN", "Initiators", "CHAP", "configfs", ""].map(function (h) {
          return mk("th", { text: h });
        }) })] }),
        mk("tbody", { children: rows.length ? rows : [mk("tr", { children: [mk("td", { class: "muted", text: "No library or standalone drive in device.conf", attrs: { colspan: "7" } })] })] }),
      ] }),
    ] }));
  }

  // iscsiPath is the write route of a dialog mode.
  function iscsiPath(mode) {
    return "/api/v1/transports/iscsi" + (mode === "bind" ? "/bind" : mode === "unbind" ? "/unbind" : "");
  }

  // iscsiWrite sends one iSCSI change: the only request that does. It
  // refuses unless the gate is open, and answers {res, status} for every
  // answer, the error ones included (their body carries the result).
  function iscsiWrite(mode, body) {
    var gate = iscsiGateFor(mode, iscsiCtx && iscsiCtx.row);
    if (!gate.ok) { return Promise.resolve({ res: { error: { code: "refused", message: gate.reason } }, status: 403 }); }
    iscsiState.busy = true;
    redrawISCSI();
    var done = function () { iscsiState.busy = false; redrawISCSI(); };
    return api(iscsiPath(mode), { method: mode === "settings" ? "PATCH" : "POST", body: body, read: body.dry_run === true }).then(function (res) {
      done();
      return { res: res, status: 200 };
    }, function (e) {
      done();
      if (e && e.name === "AbortError") { throw e; }
      return { res: (e && e.body && Object.keys(e.body).length) ? e.body : { error: { message: String((e && e.message) || e) } }, status: (e && e.status) || 0 };
    });
  }

  function iscsiFormValues() {
    return {
      initiators: $("iscsi-initiators").value, target_name: $("iscsi-target-name").value,
      chap_name: $("iscsi-chap-name").value, chap_secret: $("iscsi-chap-secret").value,
      mutual_name: $("iscsi-mutual-name").value, mutual_secret: $("iscsi-mutual-secret").value,
      clear_chap: $("iscsi-clear-chap").checked, clear_mutual_chap: $("iscsi-clear-mutual").checked,
      portals: $("iscsi-portals").value, base_name: $("iscsi-base-name").value,
    };
  }

  // iscsiBody builds the request of the open dialog: {body} or {error, field}.
  function iscsiBody(ctx, dryRun) {
    if (ctx.mode === "unbind") { return { body: core.buildISCSIUnbindBody(ctx.row.id, dryRun) }; }
    if (ctx.mode === "settings") {
      return { body: core.buildISCSISettingsBody(iscsiState.cfg && iscsiState.cfg.iscsi, iscsiFormValues(), dryRun) };
    }
    return core.buildISCSIBindBody(ctx.row.id, iscsiFormValues(), ctx.row.target, dryRun);
  }

  // iscsiShow fills the dialog's result area: a message (tone "error" or
  // "muted"), and optionally the action, the diff and where the logs are.
  function iscsiShow(o) {
    var box = $("iscsi-preview");
    clear(box);
    $("iscsi-error").textContent = o.error || "";
    if (o.text) { box.appendChild(mk("p", { class: o.tone || "muted", text: o.text })); }
    if (o.actionText) { box.appendChild(mk("p", { children: [mk("strong", { text: "Action: " }), mk("span", { class: "mono", text: o.actionText })] })); }
    if (o.diff != null) {
      var pre = mk("pre", { class: "diff" });
      var lines = core.iscsiDiffLines(o.diff);
      if (!lines.length) { pre.appendChild(mk("span", { class: "diff-ctx", text: "(no change to fabrics.conf)\n" })); }
      lines.forEach(function (l) { pre.appendChild(mk("span", { class: l.cls, text: l.text + "\n" })); });
      box.appendChild(pre);
    }
    if (o.hint) { box.appendChild(mk("p", { class: "muted", text: o.hint })); }
  }

  // iscsiSetPreviewed enables Apply for the change previewed last; off
  // also forgets that preview, so Apply never sends anything else.
  function iscsiSetPreviewed(on) {
    if (iscsiCtx) {
      iscsiCtx.previewed = on;
      if (!on) { iscsiCtx.preview = null; }
    }
    $("iscsi-apply-btn").disabled = !on;
  }

  // iscsiReload reads the transports and fabrics.conf again; then the open
  // dialog edits the device's record as it is now.
  function iscsiReload() {
    return refreshTransports(NodeState.generation).then(function () {
      if (!iscsiCtx || !iscsiCtx.row) { return; }
      var key = iscsiCtx.row.key;
      iscsiRowList().forEach(function (r) { if (r.key === key) { iscsiCtx.row = r; } });
    });
  }

  function iscsiOpen(mode, row) {
    var gate = iscsiGateFor(mode, row);
    if (!gate.ok) { transportStatus.error(gate.reason); return; }
    iscsiCtx = { mode: mode, row: row, gen: NodeState.generation, previewed: false, preview: null };
    var title = { bind: row && row.exported ? "Edit iSCSI export" : "Export over iSCSI", settings: "iSCSI settings", unbind: "Stop exporting" }[mode];
    $("iscsi-dialog-title").textContent = title + (row ? ": " + row.label : "");
    $("iscsi-dialog-intro").textContent = mode === "unbind"
      ? "Removes the device's iSCSI target from fabrics.conf. Initiators using it lose the device."
      : mode === "settings" ? "Shared by every exported device." : "Leave the CHAP fields empty to keep the CHAP setting as it is.";
    $("iscsi-bind-fields").hidden = mode !== "bind";
    $("iscsi-settings-fields").hidden = mode !== "settings";
    ["iscsi-chap-name", "iscsi-chap-secret", "iscsi-mutual-name", "iscsi-mutual-secret"].forEach(function (id) { $(id).value = ""; });
    $("iscsi-clear-chap").checked = false;
    $("iscsi-clear-mutual").checked = false;
    var t = row && row.target;
    $("iscsi-initiators").value = t ? t.initiators.join("\n") : "";
    $("iscsi-target-name").value = t ? t.target_name : "";
    $("iscsi-chap-note").textContent = t ? (row.chap + " · " + row.mutualChap) : "";
    $("iscsi-clear-chap-label").hidden = !(t && t.chap);
    $("iscsi-clear-mutual-label").hidden = !(t && t.mutual_chap);
    var iscsi = (iscsiState.cfg && iscsiState.cfg.iscsi) || {};
    $("iscsi-portals").value = coerceArray(iscsi.portals).map(String).join("\n");
    $("iscsi-base-name").value = iscsi.base_name ? String(iscsi.base_name) : "";
    iscsiShow({ text: mode === "unbind" ? "" : "Preview the change before applying it." });
    iscsiSetPreviewed(false);
    $("iscsi-preview-btn").disabled = false;
    var dlg = $("iscsi-dialog");
    if (dlg.showModal) { dlg.showModal(); }
    if (mode === "unbind") { iscsiSend(true); }
  }

  // iscsiUnbind asks to confirm, then previews the removal.
  function iscsiUnbind(row) {
    openConfirm("Stop exporting " + row.label, "Remove the iSCSI target" + (row.wwn ? " " + row.wwn : "") +
      " from fabrics.conf? The change is previewed before it is applied.", "Continue", function () {
      setTimeout(function () { iscsiOpen("unbind", row); }, 0);
    });
  }

  // iscsiSend previews (dryRun) or applies the open dialog's change and
  // shows the outcome. An apply sends the body previewed last, not the
  // form (core.iscsiApplyBody).
  function iscsiSend(dryRun) {
    var ctx = iscsiCtx;
    if (!ctx) { return; }
    if (!canSendMutation(ctx.gen, NodeState.generation, mutationsEnabled)) {
      iscsiShow({ error: "The node changed: close this dialog and refresh." });
      return;
    }
    if (!dryRun && (!ctx.previewed || !ctx.preview)) { iscsiShow({ error: "Preview the change first." }); return; }
    var gate = iscsiGateFor(ctx.mode, ctx.row);
    if (!gate.ok) { iscsiShow({ error: gate.reason }); return; }
    var b = dryRun ? iscsiBody(ctx, true) : { body: core.iscsiApplyBody(ctx.preview.body, ctx.preview.sha) };
    if (b.error) {
      iscsiShow({ error: b.error });
      var bad = $(core.iscsiFieldInput(b.field));
      if (bad) { bad.focus(); }
      return;
    }
    iscsiSetPreviewed(false);
    $("iscsi-preview-btn").disabled = true;
    iscsiShow({ text: dryRun ? "Checking…" : "Applying…" });
    iscsiWrite(ctx.mode, b.body).then(function (r) {
      if (iscsiCtx !== ctx || isStale(ctx.gen, NodeState.generation)) { return; }
      $("iscsi-preview-btn").disabled = false;
      var o = core.iscsiOutcome(r.res, r.status);
      switch (o.kind) {
        case "validated":
          if (!dryRun) { break; }
          iscsiShow({ text: o.text, actionText: o.actionText, diff: o.diff });
          iscsiSetPreviewed(true);
          ctx.preview = { body: b.body, sha: r.res && r.res.sha256 };
          return;
        case "busy":
          // Apply stays disabled: nothing was previewed to apply.
          iscsiShow({ text: o.text });
          return;
        case "unchanged":
          iscsiShow({ text: o.text });
          if (!dryRun) { iscsiReload(); }
          return;
        case "applied":
          if (dryRun) { break; }
          closeDialog("iscsi-dialog");
          toast("iSCSI: " + o.text);
          iscsiReload();
          return;
        case "invalid":
          iscsiShow({ error: o.text });
          var el = $(core.iscsiFieldInput(o.field));
          if (el && !el.closest("[hidden]")) { el.focus(); }
          return;
        case "conflict":
        case "not_bound":
        case "rolled_back":
        case "rolled_back_stopped":
          iscsiShow({ error: o.text, hint: o.hint });
          iscsiReload();
          return;
        case "readonly":
          iscsiShow({ error: o.text });
          refreshConfig(NodeState.generation, currentAbort ? currentAbort.signal : undefined);
          return;
      }
      iscsiShow({ error: o.text, hint: o.hint });
    }).catch(function (e) {
      if (iscsiCtx !== ctx) { return; }
      $("iscsi-preview-btn").disabled = false;
      iscsiShow({ error: String((e && e.message) || e) });
    });
  }

  /* ---- changer / media mutations --------------------------------------- */
  function libPath(libId, suffix) {
    return "/api/v1/libraries/" + encodeURIComponent(coerceNumber(libId)) + suffix;
  }

  // moveText renders a {from, to, barcode} changer move for a toast.
  function moveText(mv) {
    if (!mv) { return ""; }
    return (mv.barcode ? " " + String(mv.barcode) : "") +
      (mv.from ? " from " + locText(mv.from) : "") + (mv.to ? " to " + locText(mv.to) : "");
  }

  function closeDialog(id) {
    var dlg = $(id);
    if (dlg && dlg.open && dlg.close) { dlg.close(); }
  }

  // mutate sends one library/media mutation behind the same generation gate
  // as mount/unmount, then toasts and refreshes every panel. o is
  // {renderGen, path, method (POST), body, btn, what, done(res) -> toast text,
  // status (PanelStatus, default libStatus), errEl (dialog error line: errors
  // stay in the open dialog), dialog (id closed on success)}.
  function mutate(o) {
    var status = o.status || libStatus;
    if (!canSendMutation(o.renderGen, NodeState.generation, mutationsEnabled)) {
      if (o.dialog) { closeDialog(o.dialog); }
      status.error("Node changed — refresh before " + o.what + ".");
      return;
    }
    var gen = NodeState.generation;
    if (o.btn) { o.btn.disabled = true; }
    if (o.errEl) { o.errEl.textContent = ""; }
    api(o.path, { method: o.method || "POST", body: o.body })
      .then(function (res) {
        if (isStale(gen, NodeState.generation)) { return; }
        if (o.dialog) { closeDialog(o.dialog); }
        var msg = o.done ? o.done(res) : "";
        if (msg) { toast(msg); }
        refresh();
      })
      .catch(function (e) {
        if (o.btn) { o.btn.disabled = false; }
        if (isStale(gen, NodeState.generation)) { return; }
        var m = o.what.charAt(0).toUpperCase() + o.what.slice(1) + " failed: " + e.message;
        if (o.errEl) { o.errEl.textContent = m; } else { status.error(m); }
      });
  }

  /* ---- confirm dialog (a <dialog>, never the browser prompt) ------------ */
  var confirmCtx = null; // function run on confirm
  function openConfirm(title, msg, okLabel, onOk) {
    confirmCtx = onOk;
    $("confirm-dialog-title").textContent = title;
    $("confirm-dialog-msg").textContent = msg;
    $("confirm-ok").textContent = okLabel || "OK";
    var dlg = $("confirm-dialog");
    if (dlg.showModal) { dlg.showModal(); }
  }

  /* ---- media panel ----------------------------------------------------- */
  // activeLib returns the cached /libraries entry for the selected library.
  function activeLib() {
    var found = null;
    coerceArray(lastLibData && lastLibData.libraries).forEach(function (lib) {
      if (String(coerceNumber(lib.id)) === String(libView.selected)) { found = lib; }
    });
    return found;
  }

  function mediaButton(key, text, label, title, disabled, onClick) {
    var b = mk("button", { class: "btn sm", text: text, key: key, attrs: { type: "button", "aria-label": label } });
    b.disabled = !!disabled;
    if (title) { b.title = title; }
    b.addEventListener("click", function () { onClick(b); });
    return b;
  }

  // renderMedia draws the cached /media payload of the selected library.
  function renderMedia() {
    preserve($("media-list"), drawMediaList);
  }
  function drawMediaList() {
    var box = $("media-list");
    clear(box);
    var newBtn = $("media-new-btn");
    if (!lastMedia) {
      $("media-count").textContent = "";
      if (newBtn) { newBtn.disabled = true; }
      box.appendChild(mk("p", { class: "muted", text: "No library selected." }));
      return;
    }
    var renderGen = lastMedia.gen;
    var d = lastMedia.data || {};
    var libId = lastMedia.libId;
    var lib = activeLib();
    var drives = lib ? lib.drives : [];
    var live = d.live === true;
    var mapOpen = !!(lib && lib.map_open === true);
    var carts = coerceArray(d.cartridges);
    $("media-count").textContent = "(" + carts.length + ")";
    if (newBtn) { newBtn.disabled = !mutationsEnabled; }

    var shown = filterMedia(carts, mediaView);
    box.appendChild(mk("div", {
      class: "slot-summary muted",
      text: "library #" + libId + " · media in " + String(d.home_dir || "?") +
        (shown.length !== carts.length ? " · showing " + shown.length : ""),
    }));
    if (!live) {
      box.appendChild(mk("p", {
        class: "muted",
        text: "Live changer state unavailable" + (d.live_error ? ": " + String(d.live_error) : "") +
          ". Locations are unknown; editing, import and export are disabled.",
      }));
    }
    if (!carts.length) {
      box.appendChild(mk("p", { class: "muted", text: "No media in this library's home directory." }));
      return;
    }
    if (!shown.length) {
      box.appendChild(mk("p", { class: "muted", text: "No media match the current search/filter." }));
      return;
    }
    var rows = [];
    shown.forEach(function (c) {
      var bc = String(c.barcode || "");
      var loc = c.location || null;
      var kind = loc ? loc.kind : "";
      var cap = coerceNumber(c.capacity_bytes);
      var capCell = mk("td", { class: "cap mono" });
      if (cap > 0) {
        var used = Math.max(0, cap - coerceNumber(c.remaining_bytes));
        capCell.appendChild(mk("div", { text: fmtBytes(used) + " / " + fmtBytes(cap), attrs: { title: "used as of the last unload" } }));
        var bar = mk("div", { class: "bar", attrs: {
          role: "progressbar", "aria-valuenow": String(used), "aria-valuemin": "0", "aria-valuemax": String(cap),
          "aria-label": "capacity used by " + bc,
        } });
        bar.appendChild(mk("span", { attrs: { style: "width:" + Math.min(100, Math.round(used / cap * 100)) + "%" } }));
        capCell.appendChild(bar);
      } else {
        capCell.textContent = "—";
      }

      var acts = mk("td", { class: "acts" });
      var editWhy = !live ? "changer not reachable: cannot confirm the cartridge is not in a drive"
        : kind === "drive" ? "in a drive: unload it first"
          : !c.backend ? "no media on disk"
            : c.media_absent ? "its disk is not attached"
              : c.missing === "file_absent" ? "its media files are incomplete" : "";
      acts.appendChild(mediaButton("media/" + bc + "/edit", "Edit", "Edit " + bc, editWhy || "Change write protect, type, density or size",
        !mutationsEnabled || !!editWhy, function () { openEditDialog(libId, c, renderGen); }));
      acts.appendChild(mediaButton("media/" + bc + "/attributes", "Attributes", "MAM attributes of " + bc,
        c.backend ? "Show the cartridge's MAM attributes; edit the application ones while it is in a drive" : "no media on disk",
        !c.backend, function () { openMAMDialog(libId, c, renderGen); }));
      if (kind === "shelf") {
        var importWhy = !c.backend ? "no media on disk" : c.media_absent ? "its disk is not attached"
          : c.missing === "file_absent" ? "its media files are incomplete" : "";
        acts.appendChild(mediaButton("media/" + bc + "/import", "Import", "Import " + bc + " into the library", importWhy || "Put it into the MAP",
          !mutationsEnabled || !!importWhy, function () { openImportDialog(libId, renderGen, bc); }));
      } else if (kind === "slot" || kind === "drive") {
        acts.appendChild(mediaButton("media/" + bc + "/export", "Export", "Export " + bc + " to the MAP",
          mapOpen ? "the MAP is open: close it first" : "Move to the first empty MAP slot",
          !mutationsEnabled || !live || mapOpen, function (btn) {
            mutate({
              renderGen: renderGen, btn: btn, what: "export", status: mediaStatus,
              path: libPath(libId, "/map/export"), body: { barcode: bc },
              done: function (res) { return "Exported" + moveText(res && res.move); },
            });
          }));
      }

      var locBadge = mk("span", { class: "badge loc-" + (kind || "unknown"), text: mediaLocText(loc, drives) });
      var note = c.missing === "directory_absent"
        ? "⚠ Missing: " + String(c.missing_why || "") + ". A drive cannot load it, and if library_contents lists it in a slot, the next library start creates it blank."
        : c.missing === "file_absent" ? "⚠ Incomplete: " + String(c.missing_why || "") + ". A drive cannot load it, or cannot read one of its partitions." + (c.error ? " " + String(c.error) + "." : "")
          : c.error ? "⚠ " + String(c.error)
            : c.media_absent ? "Disk not attached: the bay is empty or the disk was removed." : "";
      var tr = mk("tr", { class: note ? "has-note" : "", children: [
        mk("td", { class: "mono", text: bc }),
        mk("td", { children: [document.createTextNode(c.type || "—")].concat(c.aes_gcm_format ? [document.createTextNode(" "),
          mk("span", { class: "badge enc", text: "AES-GCM format", attrs: {
            title: "Has held AES-256-GCM blocks; drives set to simulated refuse encrypted writes to it until it is re-formatted" } })] : []) }),
        mk("td", { class: "mono", text: c.density || "—", attrs: c.description ? { title: String(c.description) } : null }),
        capCell,
        mk("td", { children: [c.write_protected ? mk("span", { class: "badge wp", text: "WP", attrs: { title: "write protected" } }) : document.createTextNode("—")] }),
        mk("td", { children: [locBadge] }),
        mk("td", { class: "mono", text: String(coerceNumber(c.load_count)) }),
        acts,
      ] });
      rows.push(tr);
      if (note) {
        rows.push(mk("tr", { class: "row-note", children: [mk("td", { text: note, attrs: { colspan: "8" } })] }));
      }
    });
    var thead = mk("thead", { children: [mk("tr", { children: [
      mk("th", { text: "Barcode" }), mk("th", { text: "Type" }), mk("th", { text: "Density" }),
      mk("th", { text: "Used / capacity" }), mk("th", { text: "WP" }), mk("th", { text: "Location" }),
      mk("th", { text: "Loads" }), mk("th", { text: "Actions" }),
    ] })] });
    box.appendChild(mk("div", { class: "media-scroll", key: "media/" + libId, children: [
      mk("table", { class: "slot-table media-table", children: [thead, mk("tbody", { children: rows })] }),
    ] }));
  }

  /* ---- create media dialog --------------------------------------------- */
  var createCtx = null; // { libId, renderGen }
  function fillSelect(sel, values, first) {
    clear(sel);
    if (first) { sel.appendChild(mk("option", { text: first.text, attrs: { value: first.value } })); }
    coerceArray(values).forEach(function (v) { sel.appendChild(mk("option", { text: String(v), attrs: { value: String(v) } })); });
  }

  function openCreateDialog() {
    if (!lastMedia || !canSendMutation(lastMedia.gen, NodeState.generation, mutationsEnabled)) {
      mediaStatus.error("Node changed — refresh before creating media.");
      return;
    }
    var d = lastMedia.data || {};
    createCtx = { libId: lastMedia.libId, renderGen: lastMedia.gen };
    $("media-create-target").textContent = "Library #" + lastMedia.libId + " · media in " + String(d.home_dir || "?");
    var typeSel = $("mc-type"), denSel = $("mc-density");
    var keepType = typeSel.value, keepDen = denSel.value;
    fillSelect(typeSel, d.types);
    fillSelect(denSel, d.densities);
    var types = coerceArray(d.types).map(String), dens = coerceArray(d.densities).map(String);
    typeSel.value = types.indexOf(keepType) >= 0 ? keepType : (types.indexOf("data") >= 0 ? "data" : types[0] || "");
    denSel.value = dens.indexOf(keepDen) >= 0 ? keepDen : (dens.indexOf("LTO8") >= 0 ? "LTO8" : dens[0] || "");
    var place = $("mc-place");
    place.disabled = d.live !== true;
    if (d.live !== true) { place.checked = false; }
    $("mc-error").textContent = "";
    updateCreatePreview();
    var dlg = $("media-create-dialog");
    if (dlg.showModal) { dlg.showModal(); }
  }

  // createRequest reads the create form: {barcodes, error, body}.
  function createRequest() {
    var range = $("mc-mode-range").checked;
    var res;
    var body = {};
    if (range) {
      body = {
        prefix: $("mc-prefix").value.trim(), suffix: $("mc-suffix").value.trim(),
        start: Number($("mc-start").value || 0), count: Number($("mc-count").value || 0), width: Number($("mc-width").value || 0),
      };
      res = expandBarcodes({ prefix: body.prefix, suffix: body.suffix, start: $("mc-start").value, count: $("mc-count").value, width: $("mc-width").value });
    } else {
      var bc = $("mc-barcode").value.trim();
      body.barcode = bc;
      res = !bc ? { barcodes: [], error: "enter a barcode" }
        : validBarcode(bc) ? { barcodes: [bc], error: null } : { barcodes: [], error: "barcode must be 1-16 letters or digits" };
    }
    var size = parseSizeMB($("mc-size").value);
    if (!res.error && size.error) { res = { barcodes: [], error: size.error }; }
    if (!res.error && !$("mc-density").value) { res = { barcodes: [], error: "choose a density" }; }
    body.type = $("mc-type").value || "data";
    body.density = $("mc-density").value;
    var typeErr = dataOnlyError(body.type, body.density, lastMedia && lastMedia.data && lastMedia.data.data_only_densities);
    if (!res.error && typeErr) { res = { barcodes: [], error: typeErr }; }
    body.size_mb = size.value || 0;
    body.place = $("mc-place").checked && !$("mc-place").disabled;
    return { barcodes: res.barcodes, error: res.error, body: body };
  }

  function updateCreatePreview() {
    var range = $("mc-mode-range").checked;
    $("mc-range").hidden = !range;
    $("mc-single").hidden = range;
    var req = createRequest();
    var pv = $("mc-preview");
    if (req.error) {
      pv.className = "preview err";
      pv.textContent = req.error;
    } else {
      var b = req.barcodes;
      pv.className = "preview";
      pv.textContent = (b.length === 1 ? "Will create " : "Will create " + b.length + ": ") +
        (b.length <= 4 ? b.join(", ") : b.slice(0, 3).join(", ") + " … " + b[b.length - 1]);
    }
    $("mc-submit").disabled = !!req.error || !mutationsEnabled;
  }

  function doCreate() {
    if (!createCtx) { return; }
    var req = createRequest();
    if (req.error) { updateCreatePreview(); return; }
    mutate({
      renderGen: createCtx.renderGen, btn: $("mc-submit"), what: "create media", status: mediaStatus,
      errEl: $("mc-error"), dialog: "media-create-dialog",
      path: libPath(createCtx.libId, "/media"), body: req.body,
      done: function (res) {
        var created = coerceArray(res && res.created);
        var msg = "Created " + created.length + " cartridge" + (created.length === 1 ? "" : "s");
        var pl = res && res.place;
        if (pl) {
          msg += ", placed " + coerceArray(pl.placed).length;
          if (pl.error) { mediaStatus.warn("Placing stopped: " + String(pl.error)); }
        }
        return msg;
      },
    });
  }

  /* ---- edit media dialog ----------------------------------------------- */
  var editCtx = null; // { libId, cart, renderGen }
  function openEditDialog(libId, cart, renderGen) {
    if (!canSendMutation(renderGen, NodeState.generation, mutationsEnabled)) {
      mediaStatus.error("Node changed — refresh before editing media.");
      return;
    }
    var d = (lastMedia && lastMedia.data) || {};
    editCtx = { libId: libId, cart: cart, renderGen: renderGen };
    $("media-edit-title").textContent = "Edit " + String(cart.barcode || "");
    var cap = coerceNumber(cart.capacity_bytes);
    $("me-current").textContent = "Now: " + (cart.type || "?") + " · " + (cart.density || "?") +
      (cart.description ? " (" + String(cart.description) + ")" : "") +
      (cap > 0 ? " · " + fmtBytes(cap) : "") + (cart.write_protected ? " · write protected" : "");
    $("me-wp").checked = !!cart.write_protected;
    fillSelect($("me-type"), d.types, { value: "", text: "keep current" + (cart.type ? " (" + cart.type + ")" : "") });
    fillSelect($("me-density"), d.densities, { value: "", text: "keep current" + (cart.density ? " (" + cart.density + ")" : "") });
    $("me-size").value = "";
    $("me-error").textContent = "";
    $("me-submit").disabled = !mutationsEnabled;
    var dlg = $("media-edit-dialog");
    if (dlg.showModal) { dlg.showModal(); }
  }

  function doEdit() {
    if (!editCtx) { return; }
    var ctx = editCtx;
    var body;
    try {
      body = buildMediaPatch(ctx.cart, {
        write_protect: $("me-wp").checked, type: $("me-type").value,
        density: $("me-density").value, size_mb: $("me-size").value,
      });
    } catch (e) {
      $("me-error").textContent = e.message;
      return;
    }
    if (!body) { $("me-error").textContent = "Nothing changed."; return; }
    // A density change keeps the cartridge's type unless the form changes it.
    var typeErr = dataOnlyError(body.type || ctx.cart.type, body.density, lastMedia && lastMedia.data && lastMedia.data.data_only_densities);
    if (typeErr) { $("me-error").textContent = typeErr; return; }
    var bc = String(ctx.cart.barcode || "");
    mutate({
      renderGen: ctx.renderGen, btn: $("me-submit"), what: "edit " + bc, status: mediaStatus,
      errEl: $("me-error"), dialog: "media-edit-dialog", method: "PATCH",
      path: libPath(ctx.libId, "/media/" + encodeURIComponent(bc)), body: body,
      done: function () { return "Updated " + bc; },
    });
  }

  /* ---- MAM attributes dialog -------------------------------------------- */
  var mamCtx = null; // { libId, barcode, renderGen, attrs, editable, seq }
  var mamSeq = 0;
  // openMAMDialog shows the MAM attributes of a cartridge (GET
  // .../attributes). The host attributes become inputs while the cartridge
  // is in a drive, as the server writes them through it.
  function openMAMDialog(libId, cart, renderGen) {
    mamCtx = { libId: libId, barcode: String(cart.barcode || ""), renderGen: renderGen, attrs: [], editable: false };
    $("mam-dialog-title").textContent = "MAM attributes · " + mamCtx.barcode;
    var dlg = $("mam-dialog");
    if (dlg.showModal && !dlg.open) { dlg.showModal(); }
    loadMAM();
  }

  function loadMAM() {
    if (!mamCtx) { return; }
    var ctx = mamCtx;
    var seq = ++mamSeq;
    var gen = NodeState.generation;
    var body = $("mam-body");
    clear(body);
    $("mam-intro").textContent = "";
    $("mam-note").textContent = "";
    $("mam-error").textContent = "";
    $("mam-submit").disabled = true;
    body.appendChild(mk("p", { class: "muted", text: "Reading attributes…" }));
    api(libPath(ctx.libId, "/media/" + encodeURIComponent(ctx.barcode) + "/attributes"))
      .then(function (r) {
        if (isStale(gen, NodeState.generation) || seq !== mamSeq) { return; }
        renderMAM(ctx, r || {});
      })
      .catch(function (e) {
        if (isStale(gen, NodeState.generation) || seq !== mamSeq) { return; }
        clear(body);
        body.appendChild(mk("p", { class: "error full", text: "Reading attributes failed: " + e.message }));
      });
  }

  function renderMAM(ctx, r) {
    var body = $("mam-body");
    clear(body);
    var lib = activeLib();
    var drives = lib && coerceNumber(lib.id) === coerceNumber(ctx.libId) ? lib.drives : [];
    var at = r.loaded_in || null;
    ctx.attrs = coerceArray(r.attributes);
    ctx.editable = !!at && mutationsEnabled;
    $("mam-intro").textContent = at
      ? "Loaded in " + (coerceNumber(at.library) === coerceNumber(ctx.libId)
        ? mediaLocText({ kind: "drive", number: at.position }, drives)
        : "drive position " + coerceNumber(at.position) + " of library #" + coerceNumber(at.library)) +
        (mutationsEnabled ? ": the application attributes can be edited." : ".")
      : "Not loaded in a drive" + (r.live_error ? " (changer state unknown: " + String(r.live_error) + ")" : "") +
        ": mount the cartridge to edit its attributes.";
    $("mam-note").textContent = String(r.note || "");
    if (r.error) { body.appendChild(mk("p", { class: "error full", text: "⚠ " + String(r.error) })); }
    if (!ctx.attrs.length) {
      body.appendChild(mk("p", { class: "muted full", text: "No attributes recorded yet." }));
    }
    mamGroups(ctx.attrs).forEach(function (g) {
      var rows = g.attrs.map(function (a) {
        var id = String(a.id || "");
        var val;
        if (ctx.editable && a.editable) {
          val = mk("input", { key: "mam/" + id, attrs: {
            type: "text", value: String(a.value == null ? "" : a.value), "data-mam-id": id,
            "aria-label": (a.name || id) + " (" + id + ")", maxlength: String(coerceNumber(a.length)),
          } });
        } else {
          val = document.createTextNode(String(a.value == null ? "" : a.value));
        }
        var fmt = String(a.format || "") + (a.read_only ? " · RO" : a.editable ? " · editable" : "");
        return mk("tr", { children: [
          mk("td", { class: "mono", text: id }),
          mk("th", { text: String(a.name || "—") }),
          mk("td", { children: [val], attrs: a.raw ? { title: "raw " + String(a.raw) } : null }),
          mk("td", { class: "muted", text: fmt }),
        ] });
      });
      var sec = mk("section", { class: "full" });
      sec.appendChild(mk("h4", { text: g.title }));
      sec.appendChild(mk("table", { children: [mk("tbody", { children: rows })] }));
      body.appendChild(sec);
    });
    $("mam-submit").disabled = !ctx.editable;
  }

  function doMAMSave() {
    if (!mamCtx || !mamCtx.editable) { return; }
    var ctx = mamCtx;
    var form = {};
    Array.prototype.forEach.call($("mam-body").querySelectorAll("input[data-mam-id]"), function (el) {
      form[el.getAttribute("data-mam-id")] = el.value;
    });
    var body;
    try {
      body = buildMAMPatch(ctx.attrs, form);
    } catch (e) {
      $("mam-error").textContent = e.message;
      return;
    }
    if (!body) { $("mam-error").textContent = "Nothing changed."; return; }
    mutate({
      renderGen: ctx.renderGen, btn: $("mam-submit"), what: "write attributes of " + ctx.barcode, status: mediaStatus,
      errEl: $("mam-error"), dialog: "mam-dialog", method: "PATCH",
      path: libPath(ctx.libId, "/media/" + encodeURIComponent(ctx.barcode) + "/attributes"), body: body,
      done: function () { return "Updated attributes of " + ctx.barcode; },
    });
  }

  /* ---- import dialog --------------------------------------------------- */
  // openImportDialog lists shelf cartridges of libId (or just `only`) from the
  // cached media list; picking one imports it through the MAP.
  function openImportDialog(libId, renderGen, only) {
    if (!canSendMutation(renderGen, NodeState.generation, mutationsEnabled)) {
      libStatus.error("Node changed — refresh before importing.");
      return;
    }
    libId = String(coerceNumber(libId));
    $("import-dialog-target").textContent = only
      ? "Put " + only + " into an empty MAP slot of library #" + libId + ". Pick it below to import it."
      : "Pick a shelf cartridge to put into an empty MAP slot of library #" + libId + ".";
    $("import-store").checked = true;
    $("import-error").textContent = "";
    var list = $("import-list");
    clear(list);
    var carts = lastMedia && lastMedia.libId === libId ? coerceArray(lastMedia.data && lastMedia.data.cartridges) : [];
    var shelf = filterMedia(carts, { where: "shelf" }).filter(function (c) {
      return c.backend && (!only || String(c.barcode) === only);
    });
    if (!lastMedia || lastMedia.libId !== libId) {
      list.appendChild(mk("p", { class: "muted", text: "The media list of this library is not loaded yet; refresh and try again." }));
    } else if (!shelf.length) {
      list.appendChild(mk("p", { class: "muted", text: "No cartridges on the shelf. Create media, or eject cartridges from the MAP." }));
    }
    shelf.forEach(function (c) {
      var bc = String(c.barcode);
      var btn = mk("button", { class: "btn slot-pick", attrs: { type: "button", "aria-label": "Import " + bc }, children: [
        mk("span", { class: "bc mono", text: bc }),
        mk("span", { class: "n mono", text: (c.type || "") + " " + (c.density || "") }),
      ] });
      btn.addEventListener("click", function () {
        var store = $("import-store").checked;
        mutate({
          renderGen: renderGen, btn: btn, what: "import " + bc, status: mediaStatus,
          errEl: $("import-error"), dialog: "import-dialog",
          path: libPath(libId, "/map/import"), body: { barcode: bc, store: store },
          done: function (res) {
            if (res && res.store_error) { mediaStatus.warn("Imported " + bc + " but not stored: " + String(res.store_error)); }
            return res && res.move ? "Imported" + moveText(res.move) : "Imported " + bc + " into the MAP";
          },
        });
      });
      list.appendChild(btn);
    });
    var dlg = $("import-dialog");
    if (dlg.showModal) { dlg.showModal(); }
  }

  /* ---- move dialog ----------------------------------------------------- */
  var moveCtx = null; // { libId, from, barcode, renderGen }
  function openMoveDialog(lib, from, renderGen) {
    if (!canSendMutation(renderGen, NodeState.generation, mutationsEnabled)) {
      libStatus.error("Node changed — refresh before moving.");
      return;
    }
    moveCtx = { libId: coerceNumber(lib.id), from: { kind: from.kind, number: from.number }, barcode: from.barcode, renderGen: renderGen };
    $("move-dialog-source").textContent = "Library #" + moveCtx.libId + ": " + (from.barcode || "(no barcode)") + " in " + locText(from) + ".";
    var sel = $("move-dest");
    clear(sel);
    var dests = emptyLocations(lib);
    dests.forEach(function (loc) {
      sel.appendChild(mk("option", { text: loc.kind === "map" ? "MAP " + loc.number + " (import/export)" : "slot " + loc.number, attrs: { value: loc.kind + ":" + loc.number } }));
    });
    $("move-error").textContent = dests.length ? "" : "No empty storage or MAP slot.";
    $("move-submit").disabled = !dests.length || !mutationsEnabled;
    var dlg = $("move-dialog");
    if (dlg.showModal) { dlg.showModal(); }
  }

  function doMove() {
    if (!moveCtx) { return; }
    var ctx = moveCtx;
    var parts = String($("move-dest").value).split(":");
    var to = { kind: parts[0], number: coerceNumber(parts[1]) };
    if ((to.kind !== "slot" && to.kind !== "map") || to.number <= 0) { return; }
    mutate({
      renderGen: ctx.renderGen, btn: $("move-submit"), what: "move",
      errEl: $("move-error"), dialog: "move-dialog",
      path: libPath(ctx.libId, "/move"), body: { from: ctx.from, to: to },
      done: function () { return "Moved " + (ctx.barcode || "") + " from " + locText(ctx.from) + " to " + locText(to); },
    });
  }

  /* ---- drive statistics ------------------------------------------------ */
  var statsCtx = null; // { libId, driveId, loaded, seq }
  var statsSeq = 0;
  // setStatsDrive records whether the drive holds a cartridge (its volume
  // statistics are stale otherwise) and titles the dialog accordingly.
  function setStatsDrive(lib, d) {
    var st = driveState(lib, d);
    statsCtx.loaded = st.state === "loaded";
    $("stats-dialog-title").textContent = "Drive " + statsCtx.driveId + " statistics" +
      (st.state === "loaded" ? " · " + (st.barcode || "(no barcode)") : st.state === "empty" ? " · empty" : "");
  }
  function openStats(lib, d) {
    statsCtx = { libId: coerceNumber(lib.id), driveId: coerceNumber(d.id), loaded: false };
    setStatsDrive(lib, d);
    var dlg = $("stats-dialog");
    if (dlg.showModal && !dlg.open) { dlg.showModal(); }
    loadStats();
  }

  function loadStats() {
    if (!statsCtx) { return; }
    var ctx = statsCtx;
    var seq = ++statsSeq;
    var gen = NodeState.generation;
    var body = $("stats-body");
    clear(body);
    body.appendChild(mk("p", { class: "muted", text: "Reading log pages…" }));
    // Re-read the drive's load state first: the cartridge may have been
    // unloaded since the dialog opened, and an empty drive's volume page
    // still carries the last cartridge's figures.
    api("/api/v1/libraries")
      .then(function (data) {
        if (isStale(gen, NodeState.generation) || seq !== statsSeq) { return; }
        coerceArray(data && data.libraries).forEach(function (lib) {
          if (coerceNumber(lib.id) !== ctx.libId) { return; }
          coerceArray(lib.drives).forEach(function (d) {
            if (coerceNumber(d.id) === ctx.driveId) { setStatsDrive(lib, d); }
          });
        });
      }, function () { /* keep the state the dialog opened with */ })
      .then(function () {
        if (isStale(gen, NodeState.generation) || seq !== statsSeq) { return null; }
        return api(libPath(ctx.libId, "/drives/" + encodeURIComponent(ctx.driveId) + "/stats"));
      })
      .then(function (s) {
        if (s === null || isStale(gen, NodeState.generation) || seq !== statsSeq) { return; }
        renderStats(s || {}, ctx.loaded);
      })
      .catch(function (e) {
        if (isStale(gen, NodeState.generation) || seq !== statsSeq) { return; }
        clear(body);
        var msg = e.status === 409 ? "The drive is reserved by another initiator: " + e.message
          : e.status === 503 ? "Statistics unavailable: " + e.message : "Reading statistics failed: " + e.message;
        body.appendChild(mk("p", { class: "error full", text: msg }));
      });
  }

  // statNum formats an optional counter; null when absent.
  function statNum(x) { return x == null ? null : coerceNumber(x).toLocaleString(); }
  function statMiB(x) { return x == null ? null : fmtBytes(coerceNumber(x) * 1048576); }
  function statBytes(x) { return x == null ? null : fmtBytes(x); }
  function statMB(x) { return x == null ? null : coerceNumber(x).toLocaleString() + " MB"; }
  function statBool(x) { return x == null ? null : (x ? "yes" : "no"); }

  // statsSection builds one titled key/value table, skipping absent values;
  // null when nothing is present.
  function statsSection(title, rows, extra) {
    var present = rows.filter(function (r) { return r[1] != null; });
    if (!present.length && !extra) { return null; }
    var sec = mk("section");
    sec.appendChild(mk("h4", { text: title }));
    if (present.length) {
      sec.appendChild(mk("table", { children: [mk("tbody", { children: present.map(function (r) { return kvRow(r[0], r[1]); }) })] }));
    }
    if (extra) { sec.appendChild(extra); }
    return sec;
  }

  function renderStats(s, loaded) {
    var body = $("stats-body");
    clear(body);
    var seq = s.sequential || {};
    var sections = [];
    sections.push(statsSection("Data", [
      ["Host written", statBytes(seq.host_bytes_written)],
      ["Medium written", statBytes(seq.medium_bytes_written)],
      ["Write compression", seq.host_bytes_written != null || seq.write_compression_ratio != null ? fmtRatio(seq.write_compression_ratio) : null],
      ["Host read", statBytes(seq.host_bytes_read)],
      ["Medium read", statBytes(seq.medium_bytes_read)],
      ["Read compression", seq.host_bytes_read != null || seq.read_compression_ratio != null ? fmtRatio(seq.read_compression_ratio) : null],
    ]));

    var posBar = null;
    if (seq.capacity_mib != null && seq.position_mib != null && coerceNumber(seq.capacity_mib) > 0) {
      var capM = coerceNumber(seq.capacity_mib), posM = coerceNumber(seq.position_mib);
      posBar = mk("div", { class: "bar", attrs: {
        role: "progressbar", "aria-valuenow": String(posM), "aria-valuemin": "0", "aria-valuemax": String(capM),
        "aria-label": "tape position relative to capacity",
      } });
      posBar.appendChild(mk("span", { attrs: { style: "width:" + Math.min(100, Math.round(posM / capM * 100)) + "%" } }));
    }
    sections.push(statsSection("Position / capacity", [
      ["Position", statMiB(seq.position_mib)],
      ["Capacity", statMiB(seq.capacity_mib)],
      ["To early warning", statMiB(seq.capacity_to_ew_mib)],
      ["Early warning to LEOP", statMiB(seq.ew_to_leop_mib)],
    ], posBar));

    if (loaded) {
      var v = s.volume || {};
      sections.push(statsSection("Volume", [
        ["Barcode", v.barcode || null],
        ["Serial", v.serial_number || null],
        ["Mounts", statNum(v.mounts)],
        ["Datasets written / read", v.datasets_written != null || v.datasets_read != null
          ? (statNum(v.datasets_written) || "—") + " / " + (statNum(v.datasets_read) || "—") : null],
        ["Last mount written", statMB(v.last_mount_mb_written)],
        ["Last mount read", statMB(v.last_mount_mb_read)],
        ["Lifetime written", statMB(v.lifetime_mb_written)],
        ["Lifetime read", statMB(v.lifetime_mb_read)],
        ["Native capacity", statMiB(v.native_capacity)],
        ["Used native capacity", statMiB(v.used_native_capacity)],
        ["Write protected", statBool(v.write_protect)],
        ["WORM", statBool(v.worm)],
      ]));
    } else if (s.volume) {
      sections.push(statsSection("Volume", [], mk("p", { class: "muted", text: "No cartridge loaded: the drive still reports the previous cartridge's volume statistics, so they are not shown." })));
    }

    var we = s.write_errors, re = s.read_errors;
    if (we || re) {
      var counters = [
        ["Corrected without delay", "corrected_without_delay"], ["Corrected with delay", "corrected_with_delay"],
        ["Retries", "retries"], ["Corrected", "corrected"], ["Algorithm invocations", "algorithm_invocations"],
        ["Bytes processed", "bytes_processed"], ["Uncorrected", "uncorrected"],
      ];
      var rows = counters.map(function (c) {
        return mk("tr", { children: [
          mk("th", { text: c[0] }),
          mk("td", { text: (we && statNum(we[c[1]])) || "—" }),
          mk("td", { text: (re && statNum(re[c[1]])) || "—" }),
        ] });
      });
      var errSec = mk("section");
      errSec.appendChild(mk("h4", { text: "Errors" }));
      errSec.appendChild(mk("table", { children: [
        mk("thead", { children: [mk("tr", { children: [mk("th", { text: "" }), mk("th", { text: "Write" }), mk("th", { text: "Read" })] })] }),
        mk("tbody", { children: rows }),
      ] }));
      sections.push(errSec);
    }

    var dev = s.device_statistics || {};
    sections.push(statsSection("Device", [
      ["Volume loads", statNum(dev.volume_loads)],
      ["Cleaning operations", statNum(dev.cleaning_operations)],
      ["Power-on hours", statNum(dev.power_on_hours)],
      ["Medium motion hours", statNum(dev.medium_motion_hours)],
      ["Metres processed", statNum(dev.metres_processed)],
      ["Temperature", s.temperature_c != null ? coerceNumber(s.temperature_c) + " °C" : null],
    ]));

    var pe = s.page_errors && typeof s.page_errors === "object" ? s.page_errors : null;
    if (pe && Object.keys(pe).length) {
      sections.push(statsSection("Unreadable log pages", Object.keys(pe).sort().map(function (k) { return ["page " + k, String(pe[k])]; })));
    }

    sections.forEach(function (sec) { if (sec) { body.appendChild(sec); } });
    if (!body.firstChild) { body.appendChild(mk("p", { class: "muted", text: "The drive reported no statistics." })); }
    body.appendChild(mk("p", {
      class: "muted full footnote",
      text: "device " + String(s.device || "?") + " · log pages " + coerceArray(s.supported_pages).map(String).join(" "),
    }));
  }

  /* ---- mount picker ---------------------------------------------------- */
  var mountCtx = null; // { libId, drive, renderGen }
  function openMountPicker(lib, drive, renderGen) {
    // Hard gate: refuse to open the picker (which would then target the current
    // node) when this control is stale or mutations are disabled.
    if (!canSendMutation(renderGen, NodeState.generation, mutationsEnabled)) {
      libStatus.error("Node changed — refresh before mounting.");
      return;
    }
    mountCtx = { libId: coerceNumber(lib.id), drive: coerceNumber(drive), renderGen: renderGen };
    var dlg = $("mount-dialog");
    $("mount-dialog-target").textContent =
      "Library #" + coerceNumber(lib.id) + " → drive " + coerceNumber(drive) +
      ". Choose an occupied storage or MAP slot to load.";
    var list = $("mount-slot-list");
    clear(list);
    var candidates = mountCandidates(lib); // live changer view only
    if (!candidates.length) {
      list.appendChild(mk("p", { class: "muted", text: "No occupied storage or MAP slots to mount." }));
    } else {
      candidates.forEach(function (c) {
        var btn = mk("button", {
          class: "btn slot-pick",
          attrs: { type: "button" },
          children: [
            mk("span", { class: "n mono", text: locText(c) }),
            mk("span", { class: "bc mono", text: c.barcode || "(no barcode)" }),
          ],
        });
        btn.addEventListener("click", function () { doMount(mountCtx, c, btn, mountCtx.renderGen); });
        list.appendChild(btn);
      });
    }
    if (dlg.showModal) { dlg.showModal(); }
  }

  // doMount moves the cartridge at source ({kind: "slot"|"map", number}) into
  // ctx.drive through the library's changer.
  function doMount(ctx, source, btn, renderGen) {
    if (!ctx) { return; }
    // Hard generation gate: drop the send if the node switched after this
    // control was rendered, so a stale previous-node button can never mount on
    // the newly-selected node.
    if (!canSendMutation(renderGen, NodeState.generation, mutationsEnabled)) {
      libStatus.error("Node changed — refresh before mounting.");
      return;
    }
    var gen = NodeState.generation;
    var libId = ctx.libId, drive = ctx.drive;
    var bodyObj;
    try {
      bodyObj = buildMountBody(drive, source.number, source.kind); // throws unless number > 0
    } catch (e) {
      libStatus.error("Mount aborted: " + e.message);
      return;
    }
    if (btn) { btn.disabled = true; }
    api("/api/v1/libraries/" + encodeURIComponent(libId) + "/mount", { method: "POST", body: bodyObj })
      .then(function () {
        if (isStale(gen, NodeState.generation)) { return; } // dropped: node changed
        var dlg = $("mount-dialog");
        if (dlg.open && dlg.close) { dlg.close(); }
        toast("Drive " + drive + " mounted " + locText(source));
        refresh();
      })
      .catch(function (e) {
        if (btn) { btn.disabled = false; }
        if (isStale(gen, NodeState.generation)) { return; }
        libStatus.error("Mount failed: " + e.message);
      });
  }

  // doUnmount returns the drive's cartridge through the changer; the server
  // picks the destination (its source slot, else the first empty slot).
  function doUnmount(libId, drive, btn, renderGen) {
    if (!canSendMutation(renderGen, NodeState.generation, mutationsEnabled)) {
      libStatus.error("Node changed — refresh before unmounting.");
      return;
    }
    var gen = NodeState.generation;
    btn.disabled = true;
    api("/api/v1/libraries/" + encodeURIComponent(coerceNumber(libId)) + "/unmount", { method: "POST", body: { drive: coerceNumber(drive) } })
      .then(function (res) {
        if (isStale(gen, NodeState.generation)) { return; }
        var mv = res && res.move;
        var dest = mv && mv.to ? " to " + locText(mv.to) : "";
        var bc = mv && mv.barcode ? " " + String(mv.barcode) : "";
        toast("Drive " + coerceNumber(drive) + " unloaded" + bc + dest);
        refresh();
      })
      .catch(function (e) {
        btn.disabled = false;
        if (isStale(gen, NodeState.generation)) { return; }
        libStatus.error("Unmount failed: " + e.message);
      });
  }

  /* ---- format dialog --------------------------------------------------- */
  var formatCtx = null; // { device, serial, force, renderGen }
  function openFormatDialog(disk, renderGen) {
    // Hard gate BEFORE opening the dialog with a device path: a stale control
    // (rendered under a previous node) must never pre-load the dialog with that
    // node's /dev/sdX and then format the newly-selected node's disk.
    if (!canSendMutation(renderGen, NodeState.generation, mutationsEnabled)) {
      diskStatus.error("Node changed — refresh before formatting.");
      return;
    }
    var device = String(disk.path || disk.name || "");
    var serial = String(disk.serial || "");
    var mvtl = disk.mvtl_formatted && disk.mvtl ? disk.mvtl : null;
    formatCtx = { device: device, serial: serial, force: !!(disk.mvtl_formatted), renderGen: renderGen };

    var details = $("format-details");
    clear(details);
    var tbody = mk("tbody", { children: [
      kvRow("Device", device || "—"),
      kvRow("Model", disk.model || "—"),
      kvRow("Serial", serial || "—"),
      kvRow("Capacity", fmtBytes(disk.size_bytes)),
      kvRow("Target node", NodeState.origin ? NodeState.origin : "Local"),
      kvRow("Current format", mvtl
        ? ("MVTL " + (mvtl.barcode || "") + " (" + (mvtl.vendor_id || "") + " " + (mvtl.product_id || "") + ")")
        : "unformatted"),
    ] });
    details.appendChild(mk("table", { children: [tbody] }));

    $("format-danger").textContent = mvtl
      ? "DATA LOSS: this device is already MVTL-formatted. Reformatting (force) permanently erases the existing cartridge, its index table and all backup blocks."
      : "DATA LOSS: formatting permanently erases ALL data on this device. This cannot be undone.";

    var input = $("format-confirm-input");
    input.value = "";
    input.placeholder = device;
    var confirmBtn = $("format-confirm-btn");
    confirmBtn.disabled = true;
    $("format-barcode").value = "";

    var dlg = $("format-dialog");
    if (dlg.showModal) { dlg.showModal(); }
    input.focus();
  }

  // Enable the confirm button only when the typed value matches the device path
  // (or the device serial, when present).
  function onFormatConfirmInput() {
    if (!formatCtx) { return; }
    var typed = $("format-confirm-input").value.trim();
    var ok = typed.length > 0 && (typed === formatCtx.device || (formatCtx.serial && typed === formatCtx.serial));
    $("format-confirm-btn").disabled = !ok;
  }

  function doFormat() {
    if (!formatCtx) { return; }
    var ctx = formatCtx;
    // Hard gate: the device captured at render time (ctx.device under
    // ctx.renderGen) must only be formatted on the node it was rendered for.
    if (!canSendMutation(ctx.renderGen, NodeState.generation, mutationsEnabled)) {
      var fdlg = $("format-dialog");
      if (fdlg && fdlg.close) { fdlg.close(); }
      diskStatus.error("Node changed — refresh before formatting.");
      return;
    }
    var gen = NodeState.generation;
    var confirmBtn = $("format-confirm-btn");
    confirmBtn.disabled = true;
    var barcode = $("format-barcode").value.trim();
    var body = { device: ctx.device, force: ctx.force };
    if (barcode) { body.barcode = barcode; }
    api("/api/v1/storage/disks/format", { method: "POST", body: body })
      .then(function () {
        if (isStale(gen, NodeState.generation)) { return; }
        var dlg = $("format-dialog");
        if (dlg.close) { dlg.close(); }
        toast("Formatted " + ctx.device);
        // Re-read the disk summary so the dock reflects the new MVTL identity.
        refreshDisks();
      })
      .catch(function (e) {
        confirmBtn.disabled = false;
        if (isStale(gen, NodeState.generation)) { return; }
        diskStatus.error("Format failed: " + formatErrorMessage(e));
      });
  }

  // Distinct messaging for the documented format error envelopes.
  function formatErrorMessage(e) {
    if (e.status === 409 && e.code === "already_formatted") {
      return "device is already MVTL-formatted — enable reformat (force) to overwrite (" + e.message + ")";
    }
    if (e.status === 409 && e.code === "device_in_use") {
      return "device is in use and cannot be formatted (" + e.message + ")";
    }
    if (e.status === 503) {
      return "raw-disk formatter is unavailable on this node (" + e.message + ")";
    }
    if (e.status >= 500) {
      return "server error (" + e.status + "): " + e.message;
    }
    return e.message;
  }

  /* ---- configuration view (read-only; AC 17) --------------------------
   * Shows device.conf and library_contents as mhvtl-control reads them, the
   * personality each library gets, and the findings of validating the
   * configuration in force. It has no control that changes anything: editing
   * needs the privileged apply helper, and the banner says how to enable it.  */
  function renderConfigNotice(caps) {
    var box = $("config-notice");
    if (!box) { return; }
    clear(box);
    var n = capabilityNotice(caps);
    box.className = "cfg-notice " + n.tone;
    n.lines.forEach(function (l) { box.appendChild(mk("p", { text: l })); });
    if (n.command) { box.appendChild(mk("code", { class: "cfg-command", text: n.command })); }
    var facts = mk("p", { class: "cfg-facts muted" });
    n.facts.forEach(function (f, i) {
      if (i) { facts.appendChild(document.createTextNode(" · ")); }
      facts.appendChild(document.createTextNode(f[0] + ": " + f[1]));
    });
    box.appendChild(facts);
  }

  function hex4(n) { return "0x" + ("0000" + coerceNumber(n).toString(16)).slice(-4); }

  // windowText describes one element type's window: its first address and
  // how many elements fit before the next type.
  function windowText(start, limit, what) {
    return what + " from " + hex4(start) + ", up to " + coerceNumber(limit);
  }

  function configLibrarySummary(lib) {
    var p = lib.personality || {};
    var st = p.start || {}, lim = p.limits || {};
    var rows = [
      ["Address", scsiAddr(lib).addr],
      ["Vendor / product", String(lib.vendor || "") + " " + String(lib.product || "")],
      ["Serial", String(lib.serial || "—")],
      ["NAA", String(lib.naa || "—")],
      ["Media home", String(lib.home || "—") + (lib.home_dir ? "" : " (MHVTL_HOME_PATH)")],
      ["Personality", String(p.name || "?") + " (" + String(p.init_fn || "?") + ", selected at " + String(p.rule_source || "?") + ")"],
      ["VPD page 83h", p.vpd83 ? "yes" : "no"],
      ["Element windows", [
        windowText(st.drive, lim.drives, "drives"),
        windowText(st.storage, lim.slots, "storage slots"),
        windowText(st.map, lim.maps, "MAP slots"),
        windowText(st.picker, lim.pickers, "pickers"),
      ].join(" · ") + " (" + String(p.window_source || "?") + ")"],
    ];
    return mk("table", { class: "cfg-kv", children: [mk("tbody", { children: rows.map(function (r) { return kvRow(r[0], r[1]); }) })] });
  }

  // configDrivesTable lists drives; actions(d), when given, returns the
  // edit buttons of a row.
  function configDrivesTable(lib, actions) {
    var drives = coerceArray(lib.drives);
    if (!drives.length) { return mk("p", { class: "muted", text: "No drives." }); }
    var cols = ["ID", "Slot", "Address", "Vendor / product", "Rev", "Serial", "NAA", "Compression"].concat(actions ? [""] : []);
    var head = mk("thead", { children: [mk("tr", { children: cols.map(function (h) { return mk("th", { text: h }); }) })] });
    var rows = drives.map(function (d) {
      var comp = d.compression_enabled
        ? String(d.compression_type || "on") + " (factor " + coerceNumber(d.compression_factor) + ")"
        : "off";
      return mk("tr", { children: [
        mk("td", { class: "mono", text: coerceNumber(d.id) }),
        mk("td", { class: "mono", text: coerceNumber(d.slot) }),
        mk("td", { class: "mono", text: scsiAddr(d).addr }),
        mk("td", { text: String(d.vendor || "") + " " + String(d.product || "") }),
        mk("td", { class: "mono", text: String(d.revision || "") }),
        mk("td", { class: "mono", text: String(d.serial || "") }),
        mk("td", { class: "mono", text: String(d.naa || "") }),
        mk("td", { text: comp }),
        actions ? mk("td", { class: "acts", children: actions(d) }) : null,
      ] });
    });
    return mk("table", { class: "slot-table", children: [head, mk("tbody", { children: rows })] });
  }

  // configSlotsTable lists every storage slot vtllibrary makes and every MAP
  // slot: the cartridge library_contents puts there and, with the changer
  // readable, the one there now.
  // actions(kind, sl), when given, returns the edit buttons of a row.
  function configSlotsTable(data, actions) {
    var live = !!(data && data.live);
    var cols = ["Element", "library_contents"].concat(live ? ["Live"] : []).concat(actions ? [""] : []);
    var head = mk("thead", { children: [mk("tr", { children: cols.map(function (h) { return mk("th", { text: h }); }) })] });
    var rows = [];
    function add(kind, sl) {
      var file = sl.listed === false ? "(not listed: empty)" : (String(sl.barcode || "") || "empty");
      var cells = [mk("td", { class: "mono", text: kind + " " + coerceNumber(sl.number) }), mk("td", { class: "mono", text: file })];
      if (live) {
        var lb = sl.live_barcode == null ? "?" : (String(sl.live_barcode) || "empty");
        var differs = sl.live_barcode != null && String(sl.live_barcode) !== String(sl.barcode || "");
        cells.push(mk("td", { class: "mono" + (differs ? " warn" : ""), text: lb }));
      }
      if (actions) { cells.push(mk("td", { class: "acts", children: actions(kind === "MAP" ? "map" : "slot", sl) })); }
      rows.push(mk("tr", { children: cells }));
    }
    coerceArray(data && data.maps).forEach(function (sl) { if (sl) { add("MAP", sl); } });
    coerceArray(data && data.slots).forEach(function (sl) { if (sl) { add("Slot", sl); } });
    if (!rows.length) { return mk("p", { class: "muted", text: "No storage or MAP slots." }); }
    return mk("table", { class: "slot-table", children: [head, mk("tbody", { children: rows })] });
  }

  function personalitiesBlock(pers) {
    var libs = coerceArray(pers && pers.libraries);
    var det = mk("details", { class: "cfg-section", key: "cfg/personalities" });
    det.appendChild(mk("summary", { key: "cfg/personalities/summary", text: "Library personalities (" + libs.length + ")" }));
    var head = mk("thead", { children: [mk("tr", { children: ["Personality", "Selected by vendor / product prefix", "VPD 83h", "Drives", "Storage", "MAP"].map(function (h) { return mk("th", { text: h }); }) })] });
    var rows = libs.map(function (p) {
      var rules = coerceArray(p.rules).map(function (r) {
        return (String(r.vendor || "*") + " / " + String(r.product_prefix || "*"));
      }).join("; ");
      var lim = p.limits || {};
      return mk("tr", { children: [
        mk("td", { text: String(p.name || "") + " (" + String(p.init_fn || "") + ")" }),
        mk("td", { class: "mono", text: rules }),
        mk("td", { text: p.vpd83 ? "yes" : "no" }),
        mk("td", { class: "mono", text: coerceNumber(lim.drives) }),
        mk("td", { class: "mono", text: coerceNumber(lim.slots) }),
        mk("td", { class: "mono", text: coerceNumber(lim.maps) }),
      ] });
    });
    det.appendChild(mk("div", { class: "slot-scroll", key: "cfg/personalities/scroll", children: [mk("table", { class: "slot-table", children: [head, mk("tbody", { children: rows })] })] }));
    return det;
  }

  function renderConfig() {
    preserve($("config-view"), drawConfig);
  }
  function drawConfig() {
    var view = $("config-view");
    if (!view || !lastCfg) { return; }
    clear(view);
    renderConfigNotice(lastCfg.caps);
    var mode = $("config-mode");
    if (mode) { mode.textContent = cfgStage && cfgStage.applying ? "applying" : (cfgEditable() ? "editable" : "read-only"); }
    var libs = coerceArray(lastCfg.config && lastCfg.config.libraries);
    var sel = $("config-library");
    if (sel) {
      clear(sel);
      libs.forEach(function (lib) {
        var id = String(coerceNumber(lib.id));
        sel.appendChild(mk("option", { text: "#" + id + " — " + String(lib.vendor || "") + " " + String(lib.product || ""), attrs: { value: id } }));
      });
    }
    var appSel = $("config-target-app");
    if (appSel) {
      clear(appSel);
      appSel.appendChild(mk("option", { text: "Any application (warnings only)", attrs: { value: "" } }));
      coerceArray(lastCfg.personalities && lastCfg.personalities.target_apps).forEach(function (a) {
        appSel.appendChild(mk("option", { text: String(a.name || a.id), attrs: { value: String(a.id || "") } }));
      });
      appSel.value = cfgView.app;
      if (appSel.value !== cfgView.app) { cfgView.app = ""; appSel.value = ""; }
    }
    if (cfgEditable()) {
      view.appendChild(mk("div", { class: "drive-actions", children: [
        editButton("New library…", "Create a library", function () { wizardDialog(); }),
        editButton("System settings…", "Edit mhvtl.conf settings", function () { systemDialog(); }),
      ] }));
    }
    if (!libs.length) {
      view.appendChild(mk("p", { class: "muted", text: "No libraries configured (" + String(lastCfg.config && lastCfg.config.config_dir || "") + "/device.conf)." }));
    } else {
      var lib = null;
      libs.forEach(function (l) { if (String(coerceNumber(l.id)) === String(cfgView.selected)) { lib = l; } });
      if (!lib) {
        // A library that is gone takes its application with it: the first
        // library is not checked for an application nobody chose for it.
        lib = libs[0];
        cfgView.app = "";
        if (appSel) { appSel.value = ""; }
      }
      cfgView.selected = String(coerceNumber(lib.id));
      if (sel) { sel.value = cfgView.selected; }

      // GET /config carries every library's slots, from the same changer
      // read as its live_content, so a refresh reads each changer once.
      var allSlots = lastCfg.config && lastCfg.config.slots;
      var slots = allSlots && typeof allSlots === "object" && Object.prototype.hasOwnProperty.call(allSlots, cfgView.selected)
        ? allSlots[cfgView.selected] : null;
      var editable = cfgEditable();
      var theLib = lib;
      view.appendChild(configLibrarySummary(lib));
      if (editable) {
        view.appendChild(mk("div", { class: "drive-actions", children: [
          editButton("Edit library…", "Edit library " + cfgView.selected, function () {
            attrDialog("Edit library " + coerceNumber(theLib.id), libraryAttrFields(theLib), libCfgPath(theLib.id));
          }),
          editButton("Delete library…", "Delete library " + cfgView.selected, function () { deleteLibrary(theLib, slots); }),
        ] }));
      }
      view.appendChild(mk("h4", { class: "cfg-h", text: "Drives (device.conf)" }));
      view.appendChild(mk("div", { class: "cfg-scroll", children: [configDrivesTable(lib, editable ? function (d) {
        return [
          editButton("Edit…", "Edit drive " + coerceNumber(d.id), function () {
            attrDialog("Edit drive " + coerceNumber(d.id), driveAttrFields(d), libCfgPath(theLib.id, "/drives/" + encodeURIComponent(coerceNumber(d.id))));
          }),
          editButton("Delete…", "Delete drive " + coerceNumber(d.id), function () { deleteDrive(theLib, d); }),
        ];
      } : null)] }));
      view.appendChild(mk("h4", { class: "cfg-h", text: "Slots (library_contents." + cfgView.selected + ")" }));
      if (editable) {
        view.appendChild(mk("div", { class: "drive-actions", children: [
          editButton("Add slots…", "Add storage slots", function () { slotsAddDialog(theLib.id, "slot"); }),
          editButton("Add MAP slots…", "Add MAP slots", function () { slotsAddDialog(theLib.id, "map"); }),
        ] }));
      }
      if (!slots) {
        view.appendChild(mk("p", { class: "muted", text: "No slot data." }));
      } else {
        if (!slots.live) {
          view.appendChild(mk("p", { class: "muted", text: "Live changer state unavailable" + (slots.live_error ? ": " + String(slots.live_error) : "") + ". Showing library_contents only." }));
        }
        if (slots.warning) {
          view.appendChild(mk("p", { class: "cfg-notice warn", text: "Note: " + String(slots.warning) + "." }));
        }
        if (Array.isArray(slots.drives) && slots.drives.length) {
          view.appendChild(mk("p", { class: "muted", text: "In drives now: " + slots.drives.map(function (d) {
            return "drive slot " + coerceNumber(d && d.number) + " (" + String(d && d.barcode) + ")";
          }).join(", ") + "." }));
        }
        view.appendChild(mk("div", { class: "slot-scroll", children: [configSlotsTable(slots, editable ? function (kind, sl) {
          var name = (kind === "map" ? "MAP " : "slot ") + coerceNumber(sl.number);
          return [
            editButton("Set…", "Set " + name, function () { slotDialog(theLib.id, kind, sl, slots); }),
            editButton("Delete…", "Delete " + name, function () { slotDeleteDialog(theLib.id, kind, sl, slots); }),
          ];
        } : null)] }));
      }
    }
    var standalone = coerceArray(lastCfg.config && lastCfg.config.standalone_drives);
    if (standalone.length) {
      view.appendChild(mk("h4", { class: "cfg-h", text: "Drives without a library" }));
      view.appendChild(mk("div", { class: "cfg-scroll", children: [configDrivesTable({ drives: standalone })] }));
    }
    view.appendChild(personalitiesBlock(lastCfg.personalities));
  }

  /* ---- configuration editing (plan 4.2) --------------------------------
   * Each edit goes to a write route, which stages it on the daemon; the
   * stage panel shows the files it would write as a diff, a dry run says
   * what the apply does (units, libraries offline, #43 warnings, findings),
   * and the apply runs only after that. Editing is offered only while
   * capabilities.writes is "ok".                                         */
  function cfgEditable() {
    return stageEditable(!!lastCfg && writesEditable(lastCfg.caps) && mutationsEnabled, cfgStage);
  }

  // setApplying marks st's apply in flight, or done: while it is, nothing
  // edits, checks, applies or discards the stage.
  function setApplying(st, on) {
    st.applying = on;
    renderStage();
    renderConfig();
  }

  // dropServerStage drops st on the daemon too; a failure leaves it to
  // expire there.
  function dropServerStage(st) {
    api(cfgPath("/stages/" + encodeURIComponent(st.id)), { method: "DELETE" }).catch(function () {});
  }

  // stageId is the stage edits add to, if it belongs to this node.
  function stageId() {
    return cfgStage && cfgStage.gen === NodeState.generation ? cfgStage.id : "";
  }

  function cfgPath(suffix) { return "/api/v1/config" + suffix; }

  function libCfgPath(libId, suffix) {
    return cfgPath("/libraries/" + encodeURIComponent(coerceNumber(libId)) + (suffix || ""));
  }

  // formDialog opens a dialog built for one edit. o is {title, intro,
  // fields: [{name, label, value, type ("text" | "number" | "select"),
  // options: [[value, label]], placeholder}], submit, onSubmit(values, done)},
  // where done(err) closes it on success or shows err. The dialog is removed
  // when it closes.
  function formDialog(o) {
    var dlg = mk("dialog", { attrs: { "aria-label": o.title } });
    var form = mk("form", { attrs: { method: "dialog" } });
    form.appendChild(mk("h3", { text: o.title, attrs: { style: "margin:0 0 6px" } }));
    if (o.intro) { form.appendChild(mk("p", { class: "muted", text: o.intro, attrs: { style: "margin:0 0 12px" } })); }
    var grid = mk("div", { class: "form-grid" });
    var inputs = {};
    coerceArray(o.fields).forEach(function (f) {
      var input;
      if (f.type === "select") {
        input = mk("select");
        coerceArray(f.options).forEach(function (opt) {
          input.appendChild(mk("option", { text: opt[1], attrs: { value: opt[0] } }));
        });
        input.value = String(f.value == null ? "" : f.value);
      } else {
        input = mk("input", { attrs: { type: f.type === "number" ? "number" : "text", autocomplete: "off", spellcheck: "false" } });
        if (f.placeholder) { input.placeholder = f.placeholder; }
        input.value = String(f.value == null ? "" : f.value);
      }
      inputs[f.name] = input;
      grid.appendChild(mk("label", { children: [document.createTextNode(f.label), input] }));
    });
    var err = mk("p", { class: "dialog-error", attrs: { role: "alert" } });
    grid.appendChild(err);
    form.appendChild(grid);
    var ok = mk("button", { class: "btn primary", text: o.submit || "Stage", attrs: { type: "button" } });
    var cancel = mk("button", { class: "btn", text: "Cancel", attrs: { value: "cancel" } });
    form.appendChild(mk("div", { class: "dialog-buttons", children: [cancel, ok] }));
    dlg.appendChild(form);
    dlg.addEventListener("close", function () { if (dlg.parentNode) { dlg.parentNode.removeChild(dlg); } });
    ok.addEventListener("click", function () {
      var values = {};
      Object.keys(inputs).forEach(function (k) { values[k] = inputs[k].value; });
      err.textContent = "";
      ok.disabled = true;
      o.onSubmit(values, function (e) {
        ok.disabled = false;
        if (e) { err.textContent = e.message || String(e); } else if (dlg.open) { dlg.close(); }
      });
    });
    document.body.appendChild(dlg);
    if (dlg.showModal) { dlg.showModal(); }
    return dlg;
  }

  // cfgFailed handles a failed staging or apply request (applyErrorAction)
  // and returns the message to show where it was made.
  function cfgFailed(e) {
    switch (applyErrorAction(e)) {
      case "readonly":
        // The gate closed: the banner, re-read, says why.
        refreshConfig(NodeState.generation, currentAbort ? currentAbort.signal : undefined);
        return "Read-only now: " + e.message;
      case "applied":
        cfgStage = null;
        renderStage();
        refresh();
        return "These changes were applied; make new ones on the configuration as it is now.";
      case "reload":
        if (e.code === "stage_not_found") {
          cfgStage = null;
          renderStage();
          return "The pending changes expired or the daemon restarted; make them again.";
        }
        return e.message;
      default:
        return e.message;
    }
  }

  // stageEdit sends one edit. On success the stage is the answer and its
  // dry run, if any, no longer stands.
  function stageEdit(method, path, body, done) {
    var gen = NodeState.generation;
    if (cfgStage && cfgStage.applying) { done(new Error("An apply is running; wait for its outcome.")); return; }
    if (!cfgEditable()) { done(new Error("Editing is not available now.")); return; }
    api(path, { method: method, body: body }).then(function (res) {
      if (isStale(gen, NodeState.generation)) { done(new Error("The node changed.")); return; }
      // The library a wizard staged for an application stays the one the
      // view selects after the apply, across later edits of the same stage.
      var target = cfgStage && cfgStage.id === String(res && res.stage || "") ? cfgStage.target : null;
      cfgStage = { id: String(res && res.stage || ""), data: res || {}, gen: gen, plan: null, result: null, target: target };
      done(null);
      renderStage();
    }).catch(function (e) {
      if (isStale(gen, NodeState.generation)) { done(new Error("The node changed.")); return; }
      done(new Error(cfgFailed(e)));
    });
  }

  function attrDialog(title, fields, path) {
    formDialog({
      title: title,
      intro: "An emptied field is removed from device.conf.",
      fields: fields.map(function (f) { return { name: f.key, label: f.key, value: f.value }; }),
      onSubmit: function (values, done) {
        var attrs = buildAttrPatch(fields, values);
        if (!attrs) { done(new Error("Nothing changed.")); return; }
        var body = { attrs: attrs };
        if (stageId()) { body.stage = stageId(); }
        stageEdit("PATCH", path, body, done);
      },
    });
  }

  // cartridgesOf lists the barcodes a library holds in its slots and MAP,
  // live when the changer was read.
  function cartridgesOf(slots) {
    var out = [];
    [slots && slots.slots, slots && slots.maps].forEach(function (arr) {
      coerceArray(arr).forEach(function (sl) {
        var bc = slotBarcode(slots, sl);
        if (bc) { out.push(bc); }
      });
    });
    coerceArray(slots && slots.drives).forEach(function (d) { if (d && d.barcode) { out.push(String(d.barcode)); } });
    return out;
  }

  // slotBarcode is what a slot holds: the live barcode when the changer
  // was read (what the stage edits), else library_contents'.
  function slotBarcode(slots, sl) {
    if (!sl) { return ""; }
    if (slots && slots.live && sl.live_barcode != null) { return String(sl.live_barcode); }
    return String(sl.barcode || "");
  }

  function deleteLibrary(lib, slots) {
    var carts = cartridgesOf(slots);
    var msg = "Library " + coerceNumber(lib.id) + ", its " + coerceArray(lib.drives).length + " drives and library_contents." + coerceNumber(lib.id) + " are removed when the change is applied.";
    if (carts.length) { msg += " Its " + carts.length + " cartridges stay in their home, out of any library (shelf)."; }
    openConfirm("Delete library " + coerceNumber(lib.id), msg, "Stage delete", function () {
      var body = { dispositions: carts.map(function (bc) { return { barcode: bc, to: "shelf" }; }) };
      if (stageId()) { body.stage = stageId(); }
      stageEdit("DELETE", libCfgPath(lib.id), body, function (e) { if (e) { configStatus.error(e.message); } });
    });
  }

  function deleteDrive(lib, d) {
    openConfirm("Delete drive " + coerceNumber(d.id), "Drive " + coerceNumber(d.id) + " (drive slot " + coerceNumber(d.slot) + ") is removed when the change is applied. A loaded drive needs a forced apply, which puts its cartridge back first.", "Stage delete", function () {
      var body = stageId() ? { stage: stageId() } : {};
      stageEdit("DELETE", libCfgPath(lib.id, "/drives/" + encodeURIComponent(coerceNumber(d.id))), body, function (e) { if (e) { configStatus.error(e.message); } });
    });
  }

  function slotDialog(libId, kind, sl, slots) {
    var name = (kind === "map" ? "MAP " : "Slot ") + coerceNumber(sl.number);
    formDialog({
      title: "Set " + name,
      intro: "The cartridge library_contents puts here. Empty it with a blank barcode.",
      fields: [{ name: "barcode", label: "Barcode", value: slotBarcode(slots, sl) }],
      onSubmit: function (v, done) {
        var body;
        try { body = buildSlotPatch(stageId(), kind, v.barcode); } catch (e) { done(e); return; }
        stageEdit("PATCH", libCfgPath(libId, "/slots/" + encodeURIComponent(coerceNumber(sl.number))), body, done);
      },
    });
  }

  function slotDeleteDialog(libId, kind, sl, slots) {
    var name = (kind === "map" ? "MAP " : "Slot ") + coerceNumber(sl.number);
    var bc = slotBarcode(slots, sl);
    var fields = [];
    if (bc) {
      fields.push({ name: "to", label: "Where " + bc + " goes", type: "select", value: "shelf",
        options: [["shelf", "Out of the library (stays in its home)"], ["slot", "To another storage slot"], ["export", "To a MAP slot"]] });
      fields.push({ name: "slot", label: "Storage slot (when moving to one)", type: "number", value: "" });
    }
    formDialog({
      title: "Delete " + name,
      intro: bc ? name + " holds " + bc + "." : name + " is empty.",
      fields: fields,
      submit: "Stage delete",
      onSubmit: function (v, done) {
        var body;
        try { body = buildSlotDelete(stageId(), kind, bc, bc ? { to: v.to, slot: v.slot } : null); } catch (e) { done(e); return; }
        stageEdit("DELETE", libCfgPath(libId, "/slots/" + encodeURIComponent(coerceNumber(sl.number))), body, done);
      },
    });
  }

  function slotsAddDialog(libId, kind) {
    formDialog({
      title: kind === "map" ? "Add MAP slots" : "Add storage slots",
      intro: "Empty slots, numbered after the last. The personality's window limits apply.",
      fields: [{ name: "count", label: "How many", type: "number", value: "1" }],
      onSubmit: function (v, done) {
        var body;
        try { body = buildSlotsAdd(stageId(), kind, v.count); } catch (e) { done(e); return; }
        stageEdit("POST", libCfgPath(libId, "/slots"), body, done);
      },
    });
  }

  function editButton(text, label, onClick) {
    var b = mk("button", { class: "btn sm", text: text, attrs: { type: "button", "aria-label": label } });
    b.addEventListener("click", onClick);
    return b;
  }

  /* ---- create wizard and system settings (plan 4.2) -------------------- */

  // stageSequence sends reqs ({method, path, body}) one after another into
  // one stage, each with the stage the previous answer gave. done(err,
  // sent) gets how many were staged. A failure part way through a stage
  // the sequence made itself deletes that stage, on the daemon too, so no
  // half library is left pending; in a stage that held other edits, the
  // parts staged stay, which the pending changes panel shows.
  function stageSequence(reqs, done) {
    var i = 0, fresh = !stageId();
    function next() {
      if (i >= reqs.length) { done(null, i); return; }
      var r = reqs[i];
      var body = Object.assign({}, r.body);
      if (stageId()) { body.stage = stageId(); }
      stageEdit(r.method, r.path, body, function (e) {
        if (e) {
          if (dropsPartialStage(fresh, i, stageId())) {
            dropServerStage(cfgStage);
            cfgStage = null;
            renderStage();
            done(e, 0);
            return;
          }
          done(e, i);
          return;
        }
        i++;
        next();
      });
    }
    next();
  }

  // checkForApp validates the stage for the backup application a new
  // library is meant for (POST /config/validate with its target_apps) and
  // keeps that application's findings on the stage.
  function checkForApp(libID, app) {
    var st = cfgStage, gen = NodeState.generation;
    if (!st || !app) { return; }
    var apps = coerceArray(lastCfg && lastCfg.personalities && lastCfg.personalities.target_apps);
    var name = app;
    apps.forEach(function (a) { if (a && a.id === app) { name = String(a.name || a.id); } });
    api(cfgPath("/validate"), { method: "POST", body: {
      files: validateFiles(st.data.files), dispositions: coerceArray(st.data.dispositions), target_apps: buildValidateBody(libID, app).target_apps,
    } }).then(function (res) {
      if (isStale(gen, NodeState.generation) || cfgStage !== st) { return; }
      st.appCheck = { name: name, app: app, library: libID, rows: findingRows(res).filter(function (r) { return r.code.indexOf("preset.") === 0 && r.library === libID; }) };
      renderStage();
    }).catch(function (e) {
      if (isStale(gen, NodeState.generation) || cfgStage !== st) { return; }
      st.appCheck = { name: name, app: app, library: libID, error: e.message, rows: [] };
      renderStage();
    });
  }

  // wizardDialog builds a new library: its model (vendor and product, which
  // select the personality and so the element limits), ID and serial,
  // storage and MAP slots, drives, home and the backup application it is
  // for. It stages the library and its drives; the pending changes panel
  // checks and applies them.
  function wizardDialog() {
    var pers = (lastCfg && lastCfg.personalities) || {};
    var config = (lastCfg && lastCfg.config) || {};
    var dlg = mk("dialog", { class: "wide", attrs: { "aria-label": "New library" } });
    var form = mk("form", { attrs: { method: "dialog" } });
    form.appendChild(mk("h3", { text: "New library", attrs: { style: "margin:0 0 6px" } }));
    form.appendChild(mk("p", { class: "muted", text: "The library and its drives are staged; check and apply them under Pending changes.", attrs: { style: "margin:0 0 12px" } }));
    var grid = mk("div", { class: "form-grid" });
    function field(label, input, hint) {
      var kids = [document.createTextNode(label), input];
      if (hint) { kids.push(hint); }
      grid.appendChild(mk("label", { children: kids }));
      return input;
    }
    function input(type, value) {
      var el = mk("input", { attrs: { type: type, autocomplete: "off", spellcheck: "false" } });
      el.value = String(value == null ? "" : value);
      return el;
    }
    function hint() { return mk("small", { class: "muted" }); }

    var presets = modelPresets(pers);
    var model = mk("select");
    model.appendChild(mk("option", { text: "Type a vendor and product", attrs: { value: "" } }));
    presets.forEach(function (p, i) {
      model.appendChild(mk("option", { text: p.vendor + " " + p.product + " (" + p.name + ")", attrs: { value: String(i) } }));
    });
    field("Model", model);
    // IBM 03584 reports VPD page 83h, which Proxmox Backup Server needs.
    var first = presets.filter(function (p) { return p.vendor === "IBM" && p.product === "03584"; })[0] || presets[0] || { vendor: "", product: "" };
    model.value = String(presets.indexOf(first));
    var vendor = field("Vendor identification", input("text", first.vendor));
    var product = field("Product identification", input("text", first.product));
    var persLine = mk("p", { class: "muted", attrs: { style: "grid-column:1/-1;margin:0" } });
    grid.appendChild(persLine);

    // What the stage already adds is taken too: a second run in one stage.
    // It is read when used, as a failed run may have added to it.
    function staged() { return cfgStage && cfgStage.data; }
    var defaults = wizardDefaults(config, resolvePersonality(pers, first.vendor, first.product), staged());
    var idHint = hint();
    var libID = field("Library ID", input("number", defaults.id == null ? "" : defaults.id), idHint);
    var serial = field("Unit serial number", input("text", librarySerial(defaults.id)));
    var serialEdited = false;
    var slotsHint = hint(), mapsHint = hint(), drivesHint = hint();
    var slots = field("Storage slots", input("number", defaults.slots), slotsHint);
    var maps = field("MAP slots", input("number", defaults.maps), mapsHint);
    var drives = field("Drives", input("number", defaults.drives), drivesHint);
    var driveModel = mk("select");
    driveModel.appendChild(mk("option", { text: "Choose…", attrs: { value: "" } }));
    coerceArray(pers.drives).forEach(function (d) {
      driveModel.appendChild(mk("option", { text: String(d.product), attrs: { value: String(d.product) } }));
    });
    driveModel.value = "ULT3580-TD8";
    field("Drive model", driveModel);
    var driveVendor = field("Drive vendor", input("text", driveVendorFor(driveModel.value)));
    var defHome = wizardDefaultHome(config, cfgStage && cfgStage.data);
    var home = field("Home directory", input("text", ""), mk("small", { class: "muted",
      text: wizardHomeHint(config, cfgStage && cfgStage.data) }));
    home.placeholder = defHome;
    var app = mk("select");
    app.appendChild(mk("option", { text: "Any application", attrs: { value: "" } }));
    coerceArray(pers.target_apps).forEach(function (a) {
      app.appendChild(mk("option", { text: String(a.name || a.id), attrs: { value: String(a.id || "") } }));
    });
    app.value = cfgView.app || "";
    field("For", app);
    // The target app's finding, shown before staging; it does not block.
    var appWarn = mk("p", { class: "cfg-notice warn", attrs: { role: "status", style: "grid-column:1/-1;margin:0" } });
    appWarn.hidden = true;
    grid.appendChild(appWarn);
    var errs = mk("ul", { class: "dialog-error", attrs: { role: "alert", style: "grid-column:1/-1" } });
    grid.appendChild(errs);
    form.appendChild(grid);
    var ok = mk("button", { class: "btn primary", text: "Stage library", attrs: { type: "button" } });
    form.appendChild(mk("div", { class: "dialog-buttons", children: [mk("button", { class: "btn", text: "Cancel", attrs: { value: "cancel" } }), ok] }));
    dlg.appendChild(form);

    // values reads the form; limits and personality follow the vendor,
    // product and ID typed.
    function values() {
      var p = resolvePersonality(pers, vendor.value, product.value);
      var n = intField(drives.value);
      return {
        p: p,
        lim: createLimits(p, intField(libID.value)),
        w: {
          id: intField(libID.value), vendor: vendor.value, product: product.value, serial: serial.value, home: home.value,
          slots: intField(slots.value), maps: intField(maps.value), drives: n,
          driveProduct: driveModel.value, driveVendor: driveVendor.value.trim(),
          targets: freeTargets(usedAddresses(config, staged()), 1 + (n > 0 ? n : 0), 0),
        },
      };
    }
    function update() {
      var v = values();
      persLine.textContent = v.p
        ? "Personality: " + String(v.p.name) + " (" + String(v.p.init_fn) + "). Up to " + v.lim.slots + " storage slots, " + v.lim.maps +
          " MAP slots and " + v.lim.drives + " drives here; " + (v.p.vpd83 ? "reports" : "has no") + " VPD page 83h."
        : "No personality matches.";
      slots.max = String(v.lim.slots); maps.max = String(v.lim.maps); drives.max = String(v.lim.drives);
      slotsHint.textContent = "max " + v.lim.slots;
      mapsHint.textContent = "max " + v.lim.maps;
      drivesHint.textContent = "max " + v.lim.drives + (v.w.drives > 0 ? "; IDs " + (v.w.id + 1) + "–" + (v.w.id + v.w.drives) : "");
      idHint.textContent = "drives take the IDs after it";
      if (!serialEdited) { serial.value = librarySerial(v.w.id); }
      var warn = presetWarning(pers, app.value, v.w.vendor, v.w.product, v.w.id);
      appWarn.textContent = warn;
      appWarn.hidden = !warn;
      clear(errs);
      return v;
    }
    model.addEventListener("change", function () {
      var p = presets[intField(model.value)];
      if (model.value !== "" && p) { vendor.value = p.vendor; product.value = p.product; }
      update();
    });
    serial.addEventListener("input", function () { serialEdited = true; });
    driveModel.addEventListener("change", function () { driveVendor.value = driveVendorFor(driveModel.value); update(); });
    form.addEventListener("input", update);
    ok.addEventListener("click", function () {
      var v = update();
      var st = staged();
      var problems = wizardErrors(v.w, v.lim, { ids: usedIDs(config, st), serials: usedSerials(config, st), naas: usedNAAs(config, st) });
      problems.forEach(function (m) { errs.appendChild(mk("li", { text: m })); });
      if (problems.length) { return; }
      ok.disabled = true;
      var reqs = wizardRequests(v.w);
      stageSequence(reqs, function (e, sent) {
        ok.disabled = false;
        if (e) {
          errs.appendChild(mk("li", { text: (sent ? "Staged " + sent + " of " + reqs.length + " parts, then: " : "") + (e.message || String(e)) }));
          return;
        }
        if (dlg.open) { dlg.close(); }
        // The stage panel checks the new library for its application. The
        // view's application stays: it applies to the selected library, which
        // is not the new one until the apply, when the view selects it
        // (mhvtl-control#100).
        if (cfgStage) { cfgStage.target = app.value ? { library: v.w.id, app: app.value } : null; }
        if (app.value) { checkForApp(v.w.id, app.value); }
      });
    });
    dlg.addEventListener("close", function () { if (dlg.parentNode) { dlg.parentNode.removeChild(dlg); } });
    update();
    document.body.appendChild(dlg);
    if (dlg.showModal) { dlg.showModal(); }
  }

  // systemDialog edits mhvtl.conf's CAPACITY, VERBOSE and VTL_DEBUG (PATCH
  // /config/system); its other keys are edited by hand, and the media home
  // moves with mhvtl-move-home.
  function systemDialog() {
    var fields = systemFields(lastCfg && lastCfg.config && lastCfg.config.system);
    var labels = { CAPACITY: "CAPACITY (MiB of new media)", VERBOSE: "VERBOSE (0-3)", VTL_DEBUG: "VTL_DEBUG (0 or 1)", MHVTL_BACKEND: "MHVTL_BACKEND (transport)" };
    formDialog({
      title: "System settings (mhvtl.conf)",
      intro: "A VERBOSE or MHVTL_BACKEND change restarts every library and drive. A blank field is not in mhvtl.conf; mhVTL ships the value shown.",
      fields: fields.map(function (f) {
        if (f.choices) {
          var options = [["", "(unset — ships " + f.shipped + ")"]].concat(f.choices.map(function (c) { return [c, c]; }));
          return { name: f.key, label: labels[f.key], type: "select", value: f.value, options: options };
        }
        return { name: f.key, label: labels[f.key], value: f.value, placeholder: f.shipped };
      }),
      onSubmit: function (form, done) {
        var values;
        try { values = buildSystemPatch(fields, form); } catch (e) { done(e); return; }
        if (!values) { done(new Error("Nothing changed.")); return; }
        var body = { values: values };
        if (stageId()) { body.stage = stageId(); }
        stageEdit("PATCH", cfgPath("/system"), body, done);
      },
    });
  }

  /* ---- stage panel ----------------------------------------------------- */
  var stageStatus = PanelStatus("stage-status");
  var forceTimer = null;

  function diffBlock(row) {
    var pre = mk("pre", { class: "diff" });
    if (!row.hunks.length) { pre.appendChild(mk("span", { class: "diff-ctx", text: "(no line changes)\n" })); }
    row.hunks.forEach(function (h) {
      pre.appendChild(mk("span", { class: "diff-hunk", text: "@@ -" + h.oldStart + " +" + h.newStart + " @@\n" }));
      h.lines.forEach(function (l) {
        var cls = l.op === "+" ? "diff-add" : (l.op === "-" ? "diff-del" : "diff-ctx");
        pre.appendChild(mk("span", { class: cls, text: (l.op === "=" ? " " : l.op) + l.text + "\n" }));
      });
    });
    return pre;
  }

  function listBlock(title, items, cls) {
    if (!items.length) { return null; }
    return mk("div", { class: "stage-block " + (cls || ""), children: [
      mk("h4", { class: "cfg-h", text: title }),
      mk("ul", { children: items.map(function (t) { return mk("li", { class: cls === "units" ? "mono" : "", text: t }); }) }),
    ] });
  }

  function renderPlan(box, plan) {
    if (!plan) { return; }
    if (plan.error) { box.appendChild(mk("p", { class: "cfg-notice " + (plan.force ? "warn" : "error"), text: plan.error })); }
    [
      listBlock("Read before applying", plan.warnings, "warnings"),
      listBlock("Offline to hosts", plan.offline, "offline"),
      listBlock("Units stopped and started", plan.units, "units"),
      listBlock("Applied without a restart", plan.notes, ""),
    ].forEach(function (b) { if (b) { box.appendChild(b); } });
    if (plan.findings.length) {
      var head = mk("thead", { children: [mk("tr", { children: ["", "Library", "Code", "Finding", "Elements"].map(function (h) { return mk("th", { text: h }); }) })] });
      box.appendChild(mk("h4", { class: "cfg-h", text: "Findings" }));
      box.appendChild(mk("div", { class: "media-scroll", children: [mk("table", { class: "slot-table findings-table", children: [head, mk("tbody", { children: plan.findings.map(function (r) {
        return mk("tr", { class: "finding " + r.severity, children: [
          mk("td", { children: [mk("span", { class: "badge sev-" + r.severity, text: r.severity === "error" ? "blocking" : "warning" })] }),
          mk("td", { class: "mono", text: r.library ? String(r.library) : "—" }),
          mk("td", { class: "mono", text: r.code }),
          mk("td", { text: r.message }),
          mk("td", { class: "mono", text: r.where }),
        ] });
      }) })] })] }));
    }
    if (plan.canApply && !plan.units.length) {
      box.appendChild(mk("p", { class: "muted", text: "No unit restarts." }));
    }
  }

  // renderAppCheck shows what the backup application a new library is for
  // needs of it, as POST /config/validate found.
  function renderAppCheck(box, chk) {
    if (!chk) { return; }
    var title = "Library " + chk.library + " for " + chk.name;
    if (chk.error) {
      box.appendChild(mk("p", { class: "cfg-notice error", text: title + ": not checked: " + chk.error }));
    } else if (!chk.rows.length) {
      box.appendChild(mk("p", { class: "cfg-notice", text: title + ": meets its requirements." }));
    } else {
      var b = listBlock(title, chk.rows.map(function (r) { return r.message; }), "warnings");
      if (b) { box.appendChild(b); }
    }
  }

  // dispositionBlocks lists where the stage sends cartridges leaving their
  // element, each with Change… and Remove while the stage is editable, and
  // the dispositions held for a library the stage deletes, which count again
  // if it creates the library anew (mhvtl-control#104).
  function dispositionBlocks(box, editable) {
    var rows = function (list, change) {
      return list.map(function (d) {
        var li = mk("li", { text: core.dispositionText(d) });
        if (editable) {
          var acts = [];
          if (change) { acts.push(editButton("Change…", "Change where " + String(d.barcode) + " goes", function () { dispositionDialog(d); })); }
          acts.push(editButton("Remove", "Remove the disposition of " + String(d.barcode), function () { removeDisposition(d); }));
          li.appendChild(mk("span", { class: "drive-actions", children: acts }));
        }
        return li;
      });
    };
    var disp = coerceArray(cfgStage.data.dispositions), held = coerceArray(cfgStage.data.held_dispositions);
    if (disp.length) {
      box.appendChild(mk("div", { class: "stage-block", children: [
        mk("h4", { class: "cfg-h", text: "Cartridges leaving their element" }), mk("ul", { children: rows(disp, true) }),
      ] }));
    }
    if (held.length) {
      box.appendChild(mk("div", { class: "stage-block", children: [
        mk("h4", { class: "cfg-h", text: "Kept while their library is deleted" }),
        mk("p", { class: "muted", text: "They count again if the pending changes create the library anew." }),
        mk("ul", { children: rows(held, false) }),
      ] }));
    }
    if (editable) {
      box.appendChild(mk("div", { class: "drive-actions", children: [
        editButton("Where a cartridge goes…", "Say where a cartridge leaving a library goes", function () { dispositionDialog(null); }),
      ] }));
    }
  }

  // dispositionDialog sets where a cartridge goes: d's, or one the user
  // names (a cartridge Check reports as leaving, removal.leaves).
  function dispositionDialog(d) {
    var fields = [];
    if (!d) {
      fields.push({ name: "library", label: "Library", type: "number", value: "" });
      fields.push({ name: "barcode", label: "Barcode", value: "" });
    }
    fields.push({ name: "to", label: "Where it goes", type: "select", value: d ? String(d.to) : "shelf",
      options: [["shelf", "Out of the library (stays in its home)"], ["slot", "To a storage slot"], ["export", "To a MAP slot"]] });
    fields.push({ name: "slot", label: "Storage slot (when moving to one)", type: "number", value: d && d.to === "slot" ? String(coerceNumber(d.slot)) : "" });
    formDialog({
      title: d ? "Where " + String(d.barcode) + " goes" : "Where a cartridge goes",
      intro: (d ? String(d.barcode) + " leaves its element in library " + coerceNumber(d.library) + "." : "For a cartridge that leaves its element in a library.") + " Check confirms it leaves.",
      fields: fields,
      submit: "Stage",
      onSubmit: function (v, done) {
        var path, body;
        try {
          path = core.dispositionPath(stageId(), d ? d.library : v.library, d ? d.barcode : v.barcode);
          body = core.buildDisposition(d ? d.barcode : v.barcode, { to: v.to, slot: v.slot });
        } catch (e) { done(e); return; }
        stageEdit("PUT", path, body, done);
      },
    });
  }

  function removeDisposition(d) {
    var path;
    try { path = core.dispositionPath(stageId(), d.library, d.barcode); } catch (e) { stageStatus.error(e.message); return; }
    stageEdit("DELETE", path, null, function (e) { if (e) { stageStatus.error(e.message); } });
  }

  // renderResult shows what a failed apply reported: the unit that failed
  // and its journal, or where its logs are when the node answers none
  // (core.logsHint), and the cartridges a rollback left aside.
  function renderResult(box, res) {
    if (!res) { return; }
    var lines = [];
    if (res.failed_unit) { lines.push("Failed unit: " + String(res.failed_unit)); }
    if (core.logsHint(res)) { lines.push(core.logsHint(res)); }
    coerceArray(res.orphaned_media).forEach(function (b) { lines.push("Created, kept in its home, in no slot: " + String(b)); });
    coerceArray(res.unplaced).forEach(function (b) { lines.push("No slot was free, kept on the shelf: " + String(b)); });
    coerceArray(res.forced_unloads).forEach(function (u) {
      lines.push("Unloaded from library " + coerceNumber(u.library) + " drive " + coerceNumber(u.drive) + (u.barcode ? ": " + String(u.barcode) : ""));
    });
    var b = listBlock("Last apply", lines, "result");
    if (b) { box.appendChild(b); }
    if (res.journal_tail) { box.appendChild(mk("pre", { class: "diff", text: String(res.journal_tail) })); }
  }

  function renderStage() {
    preserve($("stage-view"), drawStage);
  }
  function drawStage() {
    var panel = $("stage-panel"), box = $("stage-view");
    if (!panel || !box) { return; }
    if (cfgStage && cfgStage.gen !== NodeState.generation) { cfgStage = null; }
    if (!cfgStage) {
      panel.hidden = true;
      clear(box);
      return;
    }
    panel.hidden = false;
    clear(box);
    // The files on disk the stage is diffed against: device.conf and
    // library_contents, and mhvtl.conf from the system settings.
    var cfg = (lastCfg && lastCfg.config) || {};
    var files = stageFileRows(cfgStage.data, coerceArray(cfg.files).concat(cfg.system && cfg.system.file ? [cfg.system.file] : []));
    $("stage-count").textContent = "(" + files.length + " file" + (files.length === 1 ? "" : "s") + ")";
    if (!files.length) { box.appendChild(mk("p", { class: "muted", text: "The edits so far change no file." })); }
    files.forEach(function (row) {
      box.appendChild(mk("h4", { class: "cfg-h", children: [
        mk("span", { class: "mono", text: row.name }), document.createTextNode(" "),
        mk("span", { class: "badge", text: row.kind === "create" ? "new" : (row.kind === "delete" ? "deleted" : "changed") }),
      ] }));
      if (row.kind !== "delete") { box.appendChild(diffBlock(row)); }
    });
    var editable = cfgEditable();
    dispositionBlocks(box, editable);
    // A library that is not running keeps its file's placement (notes).
    var nb = listBlock("Placement", coerceArray(cfgStage.data.notes).map(String), "");
    if (nb) { box.appendChild(nb); }
    box.appendChild(mk("p", { class: "muted", text: "library_contents of a running library is written with the live placement, so the diff includes cartridges moved since the file was written." }));

    var check = editButton("Check", "Check the pending changes with the apply helper", function () { checkStage(); });
    var plan = cfgStage.plan;
    var apply = editButton(plan && plan.force ? "Apply with unload…" : "Apply…", "Apply the pending changes", function () { applyStage(); });
    apply.className = "btn sm primary";
    apply.disabled = !editable || !plan || !(plan.canApply || plan.force);
    check.disabled = !editable || !files.length;
    var discard = editButton("Discard", "Discard the pending changes", function () { discardStage(); });
    discard.disabled = !editable;
    box.appendChild(mk("div", { class: "drive-actions", children: [check, apply, discard] }));
    if (!editable) { box.appendChild(mk("p", { class: "muted", text: "Read-only now: see the banner above." })); }
    renderAppCheck(box, cfgStage.appCheck);
    renderPlan(box, plan);
    renderResult(box, cfgStage.result);
  }

  // checkStage asks the helper for a plan of the stage (a dry run).
  function checkStage(then) {
    if (!cfgStage) { return; }
    var gen = NodeState.generation, st = cfgStage;
    stageStatus.loading();
    api(cfgPath("/apply"), { method: "POST", body: { stage: st.id, dry_run: true } }).then(function (res) {
      if (isStale(gen, NodeState.generation) || cfgStage !== st) { return; }
      st.plan = planSummary(res);
      st.result = null;
      stageStatus.ok();
      renderStage();
      if (then) { then(); }
    }).catch(function (e) {
      if (isStale(gen, NodeState.generation) || cfgStage !== st) { return; }
      st.plan = e.body && e.body.result ? planSummary(e.body) : null;
      if (applyErrorAction(e) !== "force") {
        stageFailed(e);
        renderStage();
        return;
      }
      // A drive_loaded plan is a plan: the force dialog offers its apply.
      stageStatus.ok();
      renderStage();
      if (then) { then(); }
    });
  }

  // stageFailed reports a failed check or apply in the stage panel.
  function stageFailed(e) {
    var action = applyErrorAction(e);
    var msg = cfgFailed(e);
    if (action === "reload" && cfgStage) {
      stageStatus.error(msg);
      var region = $("stage-status");
      var st = cfgStage;
      var reload = editButton("Reload", "Reload the configuration and drop the pending changes", function () {
        dropServerStage(st);
        cfgStage = null;
        renderStage();
        refresh();
      });
      if (region) { region.appendChild(reload); }
      return;
    }
    stageStatus.error(msg);
  }

  function applyStage() {
    var plan = cfgStage && cfgStage.plan;
    if (!plan) { return; }
    if (plan.force) { openForceDialog(plan.force); return; }
    var parts = [];
    parts.push(plan.units.length ? plan.units.length + (plan.units.length === 1 ? " unit stops and starts." : " units stop and start.") : "No unit restarts.");
    if (plan.offline.length) { parts.push(plan.offline.join(" ")); }
    if (plan.warnings.length) { parts.push("Read the " + (plan.warnings.length === 1 ? "warning" : plan.warnings.length + " warnings") + " above first."); }
    openConfirm("Apply the pending changes", parts.join(" "), "Apply", function () { doApply(""); });
  }

  // openForceDialog offers the forced run of a drive_loaded plan: the
  // drives it unloads and how long its token lasts. opts are what differs
  // from the configuration apply's dialog, the default: title, intro (the
  // line above the drives), detail (a paragraph before it), okLabel and
  // onOk, called with the token.
  function openForceDialog(force, opts) {
    opts = opts || {};
    var title = opts.title || "Apply with unload";
    var dlg = mk("dialog", { class: "wide", attrs: { "aria-label": title } });
    var form = mk("form", { attrs: { method: "dialog" } });
    form.appendChild(mk("h3", { text: title, attrs: { style: "margin:0 0 6px" } }));
    form.appendChild(mk("p", { text: force.message }));
    if (opts.detail) { form.appendChild(mk("p", { text: opts.detail })); }
    form.appendChild(mk("p", { class: "muted", text: opts.intro || "The apply puts each loaded cartridge back in its slot, then stops and restarts these drives:" }));
    form.appendChild(mk("ul", { children: force.drives.map(function (u) { return mk("li", { class: "mono", text: u }); }) }));
    var left = mk("p", { class: "mono" });
    form.appendChild(left);
    var ok = mk("button", { class: "btn primary", text: opts.okLabel || "Unload and apply", attrs: { type: "button" } });
    form.appendChild(mk("div", { class: "dialog-buttons", children: [mk("button", { class: "btn", text: "Cancel", attrs: { value: "cancel" } }), ok] }));
    dlg.appendChild(form);
    function tick() {
      var sec = forceRemaining(force.expires, Date.now());
      left.textContent = sec ? "The confirmation expires in " + fmtCountdown(sec) + "." : "The confirmation expired: check again.";
      ok.disabled = !sec;
    }
    tick();
    if (forceTimer) { clearInterval(forceTimer); }
    forceTimer = setInterval(tick, 1000);
    dlg.addEventListener("close", function () {
      clearInterval(forceTimer);
      forceTimer = null;
      if (dlg.parentNode) { dlg.parentNode.removeChild(dlg); }
    });
    ok.addEventListener("click", function () {
      dlg.close();
      (opts.onOk || doApply)(force.token);
    });
    document.body.appendChild(dlg);
    if (dlg.showModal) { dlg.showModal(); }
  }

  // discardStage drops the stage on the daemon (DELETE
  // /config/stages/{id}) and here. One already gone is dropped here too;
  // one an apply uses is kept.
  function discardStage() {
    if (!cfgStage) { return; }
    var gen = NodeState.generation, st = cfgStage;
    api(cfgPath("/stages/" + encodeURIComponent(st.id)), { method: "DELETE" }).then(function () {
      if (isStale(gen, NodeState.generation) || cfgStage !== st) { return; }
      cfgStage = null;
      renderStage();
    }).catch(function (e) {
      if (isStale(gen, NodeState.generation) || cfgStage !== st) { return; }
      var action = applyErrorAction(e);
      if (action === "reload") {
        cfgStage = null;
        renderStage();
      } else if (action === "applied") {
        learnOutcome(st, gen);
      } else {
        stageStatus.error(cfgFailed(e));
      }
    });
  }

  // applied ends the stage after an apply that applied (res is its answer,
  // or the tombstone's last_apply).
  function applied(res) {
    var after = core.viewAfterApply(cfgView, cfgStage && cfgStage.target);
    cfgView.selected = after.selected;
    cfgView.app = after.app;
    cfgStage = null;
    renderStage();
    var n = coerceArray(res && res.plan && res.plan.units).length;
    toast("Applied" + (n ? ": " + n + (n === 1 ? " unit" : " units") + " restarted" : ""));
    var warn = coerceArray(res && res.warnings).concat(coerceArray(res && res.placement_drift)).map(String);
    if (warn.length) { configStatus.warn("Applied, with warnings: " + warn.join("; ")); }
    refresh();
  }

  // learnOutcome asks the daemon what became of an apply whose answer did
  // not arrive, or of a stage another request applied: the stage's state
  // and last apply (GET /config/stages/{id}).
  function learnOutcome(st, gen) {
    stageStatus.loading();
    api(cfgPath("/stages/" + encodeURIComponent(st.id))).then(function (dto) {
      if (isStale(gen, NodeState.generation) || cfgStage !== st) { return; }
      var out = stageOutcome(dto);
      if (out.state === "applied") {
        applied(dto.last_apply);
        return;
      }
      st.plan = null;
      st.result = dto && dto.last_apply ? dto.last_apply : null;
      // Still running: edits wait for the next answer.
      st.applying = out.state === "busy";
      renderStage();
      renderConfig();
      if (out.state === "busy") {
        stageStatus.error("The apply is still running.");
        offerCheckAgain(st, gen);
      } else if (out.result === "unknown") {
        stageStatus.error("The apply helper did not answer the last apply" + (out.message ? " (" + out.message + ")" : "") + "; it may have run. Check the plan again before applying.");
      } else if (out.result) {
        stageStatus.error("The last apply ended " + out.result + (out.message ? ": " + out.message : "") + ". Check again before applying.");
      } else {
        stageStatus.error("The apply did not run. Check again before applying.");
      }
    }).catch(function (e) {
      if (isStale(gen, NodeState.generation) || cfgStage !== st) { return; }
      // Not read: the outcome is still unknown, so edits stay held.
      if (outcomeUnread(e)) {
        setApplying(st, true);
        stageStatus.error("What became of the apply could not be read (" + e.message + "); it may have run.");
        offerCheckAgain(st, gen);
        return;
      }
      setApplying(st, false);
      stageFailed(e);
    });
  }

  // offerCheckAgain adds a button to the stage status that reads the
  // apply's outcome again.
  function offerCheckAgain(st, gen) {
    var region = $("stage-status");
    if (region) { region.appendChild(editButton("Check again", "Ask whether the apply finished", function () { learnOutcome(st, gen); })); }
  }

  // doApply applies the stage, expecting the units of its dry run (the
  // daemon sends them). plan_required means the stage changed since: it is
  // checked again for the user to confirm afresh. With no answer, the
  // stage says how the apply ended.
  function doApply(token) {
    if (!cfgStage) { return; }
    var gen = NodeState.generation, st = cfgStage;
    var body = { stage: st.id };
    if (token) { body.force_token = token; }
    stageStatus.loading();
    setApplying(st, true);
    api(cfgPath("/apply"), { method: "POST", body: body }).then(function (res) {
      if (isStale(gen, NodeState.generation) || cfgStage !== st) { return; }
      applied(res);
    }).catch(function (e) {
      if (isStale(gen, NodeState.generation) || cfgStage !== st) { return; }
      var action = applyErrorAction(e, true);
      if (action === "lost" || action === "applied") {
        learnOutcome(st, gen);
        return;
      }
      setApplying(st, false);
      st.plan = null;
      st.result = e.body && e.body.result ? e.body : null;
      if (action === "replan") {
        var why = e.message;
        checkStage(function () { stageStatus.error(why.replace(/\.?$/, ".") + " Checked again: review the plan and apply."); });
        return;
      }
      stageFailed(e);
      renderStage();
    });
  }

  function renderFindings(problems, result) {
    preserve($("config-findings"), function () { drawFindings(problems, result); });
  }
  function drawFindings(problems, result) {
    var box = $("config-findings");
    if (!box) { return; }
    clear(box);
    var rows = findingRows(result);
    var errs = rows.filter(function (r) { return r.severity === "error"; }).length;
    var count = $("findings-count");
    if (count) { count.textContent = "(" + errs + " blocking · " + (rows.length - errs) + " warnings)"; }

    problems = coerceArray(problems);
    if (problems.length) {
      box.appendChild(mk("h4", { class: "cfg-h", text: "Lines mhVTL does not read as written" }));
      box.appendChild(mk("ul", { class: "cfg-problems", children: problems.map(function (p) { return mk("li", { class: "mono", text: problemText(p) }); }) }));
    }
    var liveErrs = result && result.live_errors && typeof result.live_errors === "object" ? result.live_errors : {};
    Object.keys(liveErrs).forEach(function (id) {
      box.appendChild(mk("p", { class: "muted", text: "Library " + coerceNumber(id) + ": live state not read (" + String(liveErrs[id]) + "); its library_contents stands in for it." }));
    });
    if (!rows.length) {
      box.appendChild(mk("p", { class: "ok", text: "No findings: the configuration in force passes validation." }));
      return;
    }
    var head = mk("thead", { children: [mk("tr", { children: ["", "Library", "Code", "Finding", "Elements"].map(function (h) { return mk("th", { text: h }); }) })] });
    var trs = rows.map(function (r) {
      var sev = r.severity === "error" ? "blocking" : (r.tag === "pre-existing" ? "pre-existing" : "warning");
      return mk("tr", { class: "finding " + r.severity, children: [
        mk("td", { children: [mk("span", { class: "badge sev-" + r.severity, text: sev })] }),
        mk("td", { class: "mono", text: r.library ? String(r.library) : "—" }),
        mk("td", { class: "mono", text: r.code }),
        mk("td", { text: r.message }),
        mk("td", { class: "mono", text: r.where }),
      ] });
    });
    box.appendChild(mk("div", { class: "media-scroll", key: "findings", children: [mk("table", { class: "slot-table findings-table", children: [head, mk("tbody", { children: trs })] })] }));
  }

  // refreshConfigLibrary validates the configuration in force for the
  // application the selected library is checked for. Validation proposes no
  // file and never writes; it reuses the changer reads GET /config made.
  // findingsFg numbers the foreground validate requests: only the latest
  // one clears the panel's busy state and its loading status.
  var findingsFg = 0;
  function refreshConfigLibrary(gen, signal, bg) {
    if (gen === undefined) { gen = NodeState.generation; }
    if (!lastCfg || isStale(gen, NodeState.generation)) { return Promise.resolve(); }
    var libId = cfgView.selected;
    var problems = lastCfg.config && lastCfg.config.problems;
    var seq = bg ? 0 : ++findingsFg;
    if (!bg) {
      findingsStatus.loading();
      busy("findings-panel", true);
    }
    var app = cfgView.app;
    // last: this is the latest foreground request. An answer for a library
    // or application no longer selected is dropped (mhvtl-control#100). When
    // it is the latest foreground one, the selection changed under it without
    // a request of its own (a poll found the library gone), so the current
    // selection is asked for in the foreground: its answer ends the loading
    // state, and a poll's error for it is not reported as fixed.
    var last = function () { return !bg && seq === findingsFg; };
    var current = function () { return core.findingsCurrent({ lib: libId, app: app }, cfgView); };
    return api("/api/v1/config/validate", { method: "POST", body: buildValidateBody(libId, app), signal: signal, read: true }).then(function (res) {
      if (last()) { busy("findings-panel", false); }
      if (isStale(gen, NodeState.generation)) { return; }
      if (!current()) {
        if (last()) { return refreshConfigLibrary(gen, signal, false); }
        return;
      }
      if (drawPanel("findings", $("config-findings"), bg, res, [gen, problems, libId, app], function () { renderFindings(problems, res); })) {
        setPanelGrey("config-findings", false);
      }
      (bg ? findingsStatus.quietOk() : findingsStatus.ok());
    }).catch(function (e) {
      if (last()) { busy("findings-panel", false); }
      if (e.name === "AbortError" || isStale(gen, NodeState.generation)) { return; }
      if (!current()) {
        if (last()) { return refreshConfigLibrary(gen, signal, false); }
        return;
      }
      findingsStatus.error("validate: " + e.message, bg ? "poll" : "load");
    });
  }

  function refreshConfig(gen, signal, bg) {
    if (!bg) {
      configStatus.loading();
      setPanelGrey("config-view", true);
      setPanelGrey("config-findings", true);
      busy("config-panel", true);
    }
    return Promise.all([
      api("/api/v1/config/capabilities", { signal: signal }),
      api("/api/v1/config", { signal: signal }),
      api("/api/v1/config/personalities", { signal: signal }),
    ]).then(function (r) {
      if (!bg) { busy("config-panel", false); }
      if (isStale(gen, NodeState.generation)) { return; }
      var cfg = { caps: r[0] || {}, config: r[1] || {}, personalities: r[2] || {} };
      if (drawPanel("config", $("config-view"), bg, cfg, [gen, mutationsEnabled], function () {
        lastCfg = cfg;
        renderConfig();
        renderStage();
        // The iSCSI export rows list device.conf's devices and its actions
        // follow the write gate.
        redrawISCSI();
      })) {
        setPanelGrey("config-view", false);
      }
      (bg ? configStatus.quietOk() : configStatus.ok());
      return refreshConfigLibrary(gen, signal, bg);
    }).catch(function (e) {
      if (!bg) { busy("config-panel", false); }
      if (e.name === "AbortError" || isStale(gen, NodeState.generation)) { return; }
      configStatus.error("configuration: " + e.message, bg ? "poll" : "load");
      // The findings are validated after this load: an earlier request of
      // theirs, aborted for this one, is not followed by another.
      findingsStatus.error("configuration: " + e.message, bg ? "poll" : "load");
    });
  }

  /* ---- refresh cycle (generation-guarded, abortable) ------------------- *
   * A refresh draws every panel; a background refresh (bg, from the poll
   * loop) leaves the panels interactive while it runs, never aborts another
   * refresh, and skips a panel whose data is unchanged.                     */

  // selectionIn reports whether the operator has text selected inside root,
  // which a rebuild would drop.
  function selectionIn(root) {
    var sel = window.getSelection ? window.getSelection() : null;
    if (!root || !sel || sel.isCollapsed || !sel.rangeCount) { return false; }
    return root.contains(sel.anchorNode) || root.contains(sel.focusNode);
  }

  // drawPanel draws panel from payload unless a background refresh finds it
  // already drawn from the same payload and extras (the other state the
  // render reads), or would drop a text selection in root; the next refresh
  // then tries again. It returns whether the panel shows this data, so a
  // caller ungreys it only then (a deferred draw may leave the previous
  // node's panel in place).
  function drawPanel(panel, root, bg, payload, extras, draw) {
    var sig = core.viewSignature(payload, extras);
    if (bg && drawn[panel] === sig) { return true; }
    if (bg && selectionIn(root)) { return false; }
    draw();
    drawn[panel] = sig;
    return true;
  }

  function refreshSystem(gen, signal, bg) {
    if (!bg) {
      sysStatus.loading();
      setPanelGrey("system-status", true); // loading/greyed until THIS panel's data lands
      busy("system-panel", true);
    }
    // The Service table is read apart, so a slow or failing GET /service
    // (a wedged helper, or a daemon older than mhvtl-control#14) never
    // holds back or greys the system table.
    var svc = refreshService(gen, signal, bg);
    var sys = api("/api/v1/system", { signal: signal }).then(function (s) {
      if (!bg) { busy("system-panel", false); }
      if (isStale(gen, NodeState.generation)) { return; }
      if (drawPanel("system", $("system-status"), bg, s, [gen], function () { renderSystem(s); })) {
        setPanelGrey("system-status", false); // new-node content rendered: interactive again
      }
      (bg ? sysStatus.quietOk() : sysStatus.ok());
    }).catch(function (e) {
      if (!bg) { busy("system-panel", false); }
      if (e.name === "AbortError" || isStale(gen, NodeState.generation)) { return; }
      sysStatus.error("system: " + e.message, bg ? "poll" : "load");
    });
    return Promise.all([sys, svc]);
  }
  // refreshService draws the Service table; a failed read is shown in the
  // table's place, never in the panel's status region.
  function refreshService(gen, signal, bg) {
    if (!bg) { setPanelGrey("service-status", true); }
    // The capabilities gate the buttons; without them they stay disabled.
    var caps = api("/api/v1/config/capabilities", { signal: signal }).catch(function (e) {
      if (e.name === "AbortError") { throw e; }
      return null;
    });
    return Promise.all([api("/api/v1/service", { signal: signal }).catch(function (e) {
      if (e.name === "AbortError") { throw e; }
      return { error: e.message };
    }), caps]).then(function (r) {
      var svc = r[0];
      if (isStale(gen, NodeState.generation)) { return; }
      svcLast = svc;
      svcCaps = r[1];
      if (drawPanel("service", $("service-status"), bg, svc, [gen, svcCaps, svcBusy, svcResult, mutationsEnabled], function () { renderService(svc); })) {
        setPanelGrey("service-status", false);
      }
    }).catch(function (e) {
      if (e.name === "AbortError" || isStale(gen, NodeState.generation)) { return; }
      // A fault drawing the table: say so in its place, not as a grey box.
      console.error("service table:", e);
      drawn.service = null;
      drawService({ error: String((e && e.message) || e) });
      setPanelGrey("service-status", false);
    });
  }
  function refreshLibraries(gen, signal, bg) {
    if (!bg) {
      libStatus.loading();
      setPanelGrey("library-rack", true); // loading/greyed until THIS panel's data lands
      busy("library-panel", true);
    }
    return api("/api/v1/libraries", { signal: signal }).then(function (d) {
      if (!bg) { busy("library-panel", false); }
      if (isStale(gen, NodeState.generation)) { return; }
      if (drawPanel("libraries", $("library-rack"), bg, d, [gen, mutationsEnabled], function () { renderLibraries(d); })) {
        setPanelGrey("library-rack", false); // new-node content rendered: interactive again
      }
      (bg ? libStatus.quietOk() : libStatus.ok());
    }).catch(function (e) {
      if (!bg) { busy("library-panel", false); }
      if (e.name === "AbortError" || isStale(gen, NodeState.generation)) { return; }
      libStatus.error("libraries: " + e.message, bg ? "poll" : "load");
    });
  }
  function refreshDisks(gen, signal, bg) {
    if (gen === undefined) { gen = NodeState.generation; }
    if (!bg) {
      diskStatus.loading();
      setPanelGrey("disk-dock", true); // loading/greyed until THIS panel's data lands
      busy("disk-panel", true);
    }
    return api("/api/v1/storage/disks", { signal: signal }).then(function (d) {
      if (!bg) { busy("disk-panel", false); }
      if (isStale(gen, NodeState.generation)) { return; }
      if (drawPanel("disks", $("disk-dock"), bg, d, [gen, mutationsEnabled], function () { renderDisks(d); })) {
        setPanelGrey("disk-dock", false); // new-node content rendered: interactive again
      }
      (bg ? diskStatus.quietOk() : diskStatus.ok());
    }).catch(function (e) {
      if (!bg) { busy("disk-panel", false); }
      if (e.name === "AbortError" || isStale(gen, NodeState.generation)) { return; }
      diskStatus.error("disks: " + e.message, bg ? "poll" : "load");
    });
  }
  function refreshTransports(gen, signal, bg) {
    if (!bg) {
      transportStatus.loading();
      setPanelGrey("transport-map", true);
      setPanelGrey("fc-ports", true);
      busy("transport-panel", true);
    }
    // fabrics.conf for the iSCSI export section; a daemon without the
    // route (404) or a failed read leaves the section without actions.
    var iscsiRead = api("/api/v1/transports/iscsi/config", { signal: signal }).then(function (c) {
      return { cfg: c || {}, error: null };
    }, function (e) {
      if (e.name === "AbortError") { throw e; }
      return { cfg: null, error: { status: e.status || 0, message: e.message } };
    });
    var mapRead = api("/api/v1/transports", { signal: signal }).then(function (d) {
      if (!bg) { busy("transport-panel", false); }
      if (isStale(gen, NodeState.generation)) { return; }
      lastTransports = d || {};
      if (drawPanel("transports", $("transport-map"), bg, d, [gen], function () { renderTransports(d); })) {
        setPanelGrey("transport-map", false);
      }
      (bg ? transportStatus.quietOk() : transportStatus.ok());
    }).catch(function (e) {
      if (!bg) { busy("transport-panel", false); }
      if (e.name === "AbortError" || isStale(gen, NodeState.generation)) { return; }
      lastTransports = null;
      // A node older than GET /transports: say so in the panel, as the
      // Service table does for one older than GET /service, instead of
      // raising the same error on every poll.
      var unsupported = core.transportsUnsupportedText(e);
      if (unsupported) {
        if (drawPanel("transports", $("transport-map"), bg, { unsupported: unsupported }, [gen], function () {
          $("transport-count").textContent = "";
          var box = $("transport-map");
          clear(box);
          box.appendChild(mk("p", { class: "muted", text: unsupported }));
        })) {
          setPanelGrey("transport-map", false);
        }
        (bg ? transportStatus.quietOk() : transportStatus.ok());
        return;
      }
      transportStatus.error("transports: " + e.message, bg ? "poll" : "load");
    });
    // mhvtl-fabrics status for the FC ports; a daemon without the route
    // (404) or a failed read draws no FC section.
    var fcRead = api("/api/v1/transports/fabrics/status", { signal: signal }).then(function (st) {
      return st || null;
    }, function (e) {
      if (e.name === "AbortError") { throw e; }
      return null;
    });
    return Promise.all([iscsiRead, mapRead, fcRead]).then(function (r) {
      if (isStale(gen, NodeState.generation)) { return; }
      lastFabricsStatus = r[2];
      if (drawPanel("fcports", $("fc-ports"), bg, lastFabricsStatus, [gen, lastTransports], function () {
        preserve($("fc-ports"), function () { drawFCPorts(lastFabricsStatus, lastTransports); });
      })) {
        setPanelGrey("fc-ports", false);
      }
      iscsiState.cfg = r[0].cfg;
      iscsiState.error = r[0].error;
      transportStatus.notes(core.iscsiNotes(iscsiState.cfg));
      if (drawPanel("iscsi", $("iscsi-export"), bg, iscsiState.cfg, [gen, iscsiState.error, lastTransports, lastCfg && lastCfg.caps,
        lastCfg && lastCfg.config && lastCfg.config.libraries, lastCfg && lastCfg.config && lastCfg.config.standalone_drives,
        mutationsEnabled, iscsiState.busy], renderISCSI)) {
        setPanelGrey("iscsi-export", false);
      }
    }).catch(function (e) {
      if (e.name === "AbortError" || isStale(gen, NodeState.generation)) { return; }
      console.error("iSCSI export:", e);
    });
  }

  // drawMedia draws the media of libId (payload d) through drawPanel. The
  // rows also read the library's drives and MAP state, so the cached
  // libraries entry is part of the signature.
  function drawMedia(bg, gen, libId, d) {
    return drawPanel("media", $("media-list"), bg, d, [gen, mutationsEnabled, libId, activeLib()], function () {
      lastMedia = { libId: libId, gen: gen, data: d };
      renderMedia();
    });
  }

  // refreshMedia reads the media of the library selected in the rack. A
  // response for a library that is no longer selected is dropped.
  function refreshMedia(gen, signal, bg) {
    if (gen === undefined) { gen = NodeState.generation; }
    if (isStale(gen, NodeState.generation) || (signal && signal.aborted)) { return Promise.resolve(); }
    var libId = libView.selected == null ? null : String(libView.selected);
    if (libId === null) {
      lastMedia = null;
      renderMedia();
      return Promise.resolve();
    }
    if (!bg) {
      mediaStatus.loading();
      setPanelGrey("media-list", true);
      busy("media-panel", true);
    }
    return api(libPath(libId, "/media"), { signal: signal }).then(function (d) {
      if (!bg) { busy("media-panel", false); }
      if (isStale(gen, NodeState.generation) || String(libView.selected) !== libId) { return; }
      // The media rows also read the library's drives and MAP state.
      if (drawMedia(bg, gen, libId, d || {})) { setPanelGrey("media-list", false); }
      (bg ? mediaStatus.quietOk() : mediaStatus.ok());
    }).catch(function (e) {
      if (!bg) { busy("media-panel", false); }
      if (e.name === "AbortError" || isStale(gen, NodeState.generation)) { return; }
      mediaStatus.error("media: " + e.message, bg ? "poll" : "load");
    });
  }

  // refresh reads and draws the panels. opts.background marks a poll tick:
  // it reads only the panels in opts.panels (all when absent) under
  // backgroundSignal, which a node switch still cancels.
  // Anything else (the Refresh button, an action, a node switch) redraws
  // every panel. Resolves when every panel has settled, with true when a
  // background refresh was cut short.
  function refresh(opts) {
    var bg = !!(opts && opts.background === true);
    var due = function (p) { return !bg || !opts.panels || opts.panels.indexOf(p) >= 0; };
    var gen = NodeState.generation;
    var signal, tick = null;
    if (!bg) {
      if (currentAbort) { currentAbort.abort(); }
      currentAbort = new AbortController();
      signal = currentAbort.signal;
    } else {
      tick = backgroundSignal();
      signal = tick.signal;
    }
    // Concurrent, independently-reported refreshes. Media follows the
    // libraries because it is read for the library they resolve as selected.
    var all = [];
    if (due("system")) { all.push(refreshSystem(gen, signal, bg)); }
    if (due("libraries")) {
      all.push(refreshLibraries(gen, signal, bg).then(function () {
        if (due("media")) { return refreshMedia(gen, signal, bg); }
        // Media is not read on this tick, but its rows show the library's
        // drives and MAP state: redraw them from the cached media, or read
        // it when another library is now selected.
        if (!lastMedia || lastMedia.gen !== gen || isStale(gen, NodeState.generation)) { return null; }
        if (lastMedia.libId !== String(libView.selected)) { return refreshMedia(gen, signal, bg); }
        drawMedia(bg, gen, lastMedia.libId, lastMedia.data);
        return null;
      }));
    } else if (due("media")) {
      all.push(refreshMedia(gen, signal, bg));
    }
    if (due("disks")) { all.push(refreshDisks(gen, signal, bg)); }
    if (due("transports")) { all.push(refreshTransports(gen, signal, bg)); }
    if (due("config")) { all.push(refreshConfig(gen, signal, bg)); }
    refreshesInFlight++;
    var settled = function () {
      refreshesInFlight--;
      return tick ? tick.done() : false;
    };
    return Promise.all(all).then(settled, settled);
  }

  // backgroundSignal gives a background refresh its own AbortController: a
  // node switch or a manual refresh (which abort the cycle's controller)
  // cancels it, so does a change sent meanwhile (its rebuild could re-enable
  // the button of that change), and so does BG_TIMEOUT_MS, so one hung read
  // cannot stop the polling.
  var BG_TIMEOUT_MS = 20000;
  var bgAbort = null;
  function backgroundSignal() {
    var ctl = new AbortController();
    var parent = currentAbort ? currentAbort.signal : null;
    var onParent = function () { ctl.abort(); };
    if (parent) {
      if (parent.aborted) { ctl.abort(); } else { parent.addEventListener("abort", onParent); }
    }
    // A TimeoutError, unlike the AbortError of a cancel, reaches the panel's
    // error line: the panel would otherwise go on showing old data.
    var timer = setTimeout(function () {
      ctl.abort(new DOMException("no answer in " + (BG_TIMEOUT_MS / 1000) + " s", "TimeoutError"));
    }, BG_TIMEOUT_MS);
    bgAbort = ctl;
    return {
      signal: ctl.signal,
      // done releases the controller and reports whether the refresh was
      // cut short (cancelled or timed out), when it read nothing reliable.
      done: function () {
        clearTimeout(timer);
        if (parent) { parent.removeEventListener("abort", onParent); }
        if (bgAbort === ctl) { bgAbort = null; }
        return ctl.signal.aborted;
      },
    };
  }

  /* ---- auto-refresh (#76) ----------------------------------------------- *
   * A background refresh every core.POLL_SECONDS while the tab is visible,
   * the node answers and the viewer has not paused it. A tick is skipped
   * while a dialog is open (the operator is in the middle of something),
   * while a refresh or a change is still in flight, and while the tab is
   * hidden; the first tick after the tab is shown again reads every panel.  */
  var poll = { on: lsGet(LS_AUTO) !== "0", tick: 0, timer: null, missed: false, last: null };

  function updateAutoStatus() {
    var st = $("auto-status"), btn = $("auto-toggle");
    if (st) { st.textContent = core.autoRefreshText(poll.on, poll.last); }
    if (btn) { btn.setAttribute("aria-pressed", poll.on ? "true" : "false"); }
  }

  function pollSkipped() {
    if (!poll.on || NodeState.health !== "ok") { return true; }
    if (document.hidden) { poll.missed = true; return true; }
    return !!document.querySelector("dialog[open]") || refreshesInFlight > 0 || writesInFlight > 0;
  }

  // pollNow runs one tick; all reads every panel (the catch-up after the tab
  // was hidden).
  function pollNow(all) {
    if (pollSkipped()) { return; }
    poll.tick++;
    var gen = NodeState.generation;
    refresh({ background: true, panels: all ? null : core.pollPanels(poll.tick) }).then(function (cut) {
      if (cut || isStale(gen, NodeState.generation)) { return; }
      poll.last = new Date();
      updateAutoStatus();
    });
  }

  // restartPoll starts the cadence over, as after a node switch: the switch
  // itself reads every panel.
  function restartPoll() {
    if (poll.timer) { clearInterval(poll.timer); }
    poll.tick = 0;
    poll.last = null;
    poll.timer = setInterval(function () { pollNow(false); }, core.POLL_SECONDS * 1000);
    updateAutoStatus();
  }

  function toggleAuto() {
    poll.on = !poll.on;
    try { lsSet(LS_AUTO, poll.on ? "1" : "0"); } catch (e) { /* per-viewer convenience; works for this page anyway */ }
    updateAutoStatus();
    if (poll.on) { pollNow(true); }
  }

  /* ---- node switching + health probe ----------------------------------- */
  // setPanelGrey toggles the greyed (pointer-events:none, dimmed) state on ONE
  // panel body. Fix A: a panel stays greyed — its mutating controls uninteractive
  // — until ITS post-switch data actually re-renders, closing the window in which
  // the previous node's buttons were live while the new node's data was still in
  // flight.
  function setPanelGrey(domId, on) {
    var p = $(domId);
    if (p) { p.classList.toggle("greyed", !!on); }
  }
  function greyPanels() {
    sysStatus.grey(); libStatus.grey(); diskStatus.grey(); mediaStatus.grey();
    configStatus.grey(); findingsStatus.grey(); transportStatus.grey();
    setPanelGrey("transport-map", true);
    setPanelGrey("fc-ports", true);
    setPanelGrey("iscsi-export", true);
    lastTransports = null;
    iscsiState = { cfg: null, error: null, busy: false };
    setPanelGrey("system-status", true);
    setPanelGrey("service-status", true);
    setPanelGrey("library-rack", true);
    setPanelGrey("disk-dock", true);
    setPanelGrey("media-list", true);
    setPanelGrey("config-view", true);
    setPanelGrey("config-findings", true);
    ["media-create-dialog", "media-edit-dialog", "mam-dialog", "import-dialog", "move-dialog", "confirm-dialog", "stats-dialog"].forEach(closeDialog);
    // The pending changes were staged on the previous node; their dialogs
    // (built per edit) go with them.
    stageStatus.grey();
    cfgStage = null;
    renderStage();
    Array.prototype.forEach.call(document.querySelectorAll("dialog[open]"), function (d) { if (d.close) { d.close(); } });
  }

  // Probe a candidate node WITHOUT mutating NodeState. Resolves true/false.
  function probe(origin, token, signal) {
    var headers = {};
    if (token) { headers["Authorization"] = "Bearer " + token; }
    var base = origin ? origin.replace(/\/+$/, "") : "";
    function hit(path) {
      return fetch(base + path, { headers: headers, signal: signal }).then(function (r) { return r.ok; });
    }
    return hit("/healthz").then(function (ok) {
      return ok ? true : hit("/api/v1/system");
    }).catch(function () { return false; });
  }

  // Apply a new target: bump generation, abort in-flight, grey + disable, then
  // verify the new node before re-enabling mutations and refreshing.
  function switchTarget(origin, token, remember) {
    NodeState.generation++;
    var gen = NodeState.generation;
    if (currentAbort) { currentAbort.abort(); }
    currentAbort = new AbortController();

    NodeState.origin = origin;
    NodeState.token = token;
    NodeState.remember = remember;
    NodeState.health = "unknown";
    mutationsEnabled = false;

    greyPanels();
    updateBadge();
    restartPoll();

    probe(origin, token, currentAbort.signal).then(function (ok) {
      if (isStale(gen, NodeState.generation)) { return; } // another switch superseded us
      if (ok) {
        NodeState.health = "ok";
        mutationsEnabled = true;
        updateBadge();
        // Fix A: do NOT ungrey here. refresh() keeps each panel greyed (its stale
        // controls uninteractive) and ungreys it only when ITS new-node data
        // actually re-renders — closing the cross-node mutation window.
        refresh();
      } else {
        NodeState.health = "err";
        mutationsEnabled = false;
        updateBadge();
        // Panels stay greyed (controls uninteractive) while the node is down.
        var m = "node unreachable — controls disabled until it responds";
        sysStatus.error(m); libStatus.error(m); diskStatus.error(m); mediaStatus.error(m);
        configStatus.error(m); findingsStatus.error(m); transportStatus.error(m);
      }
    });
  }

  /* ---- persistence of target ------------------------------------------- */
  function persistTarget(origin, token, remember) {
    // origin + remember flag persist (not sensitive); token only when remember.
    try {
      lsSet(LS_ORIGIN, origin);
      lsSet(LS_REMEMBER, remember ? "1" : "0");
      if (remember) {
        lsSet(LS_TOKEN, token);
      } else {
        lsDel(LS_TOKEN);
      }
      return { ok: true };
    } catch (e) {
      return { ok: false, error: e };
    }
  }

  function forgetTarget() {
    lsDel(LS_ORIGIN); lsDel(LS_TOKEN); lsDel(LS_REMEMBER);
    NodeState.token = "";
    NodeState.remember = false;
    $("target-token").value = "";
    $("target-remember").checked = false;
    var res = $("target-test-result");
    if (res) { res.textContent = "Saved token forgotten."; res.className = "test-result ok"; }
  }

  function restoreTarget() {
    var origin = lsGet(LS_ORIGIN) || "";
    var remember = lsGet(LS_REMEMBER) === "1";
    NodeState.origin = origin;
    NodeState.remember = remember;
    NodeState.token = remember ? (lsGet(LS_TOKEN) || "") : "";
  }

  /* ---- wiring ---------------------------------------------------------- */
  document.addEventListener("DOMContentLoaded", function () {
    applyTheme(lsGet(LS_THEME) || "modern");
    $("theme-select").addEventListener("change", function (e) { applyTheme(e.target.value); });
    $("refresh-btn").addEventListener("click", function () { refresh(); });
    $("auto-toggle").addEventListener("click", toggleAuto);
    document.addEventListener("visibilitychange", function () {
      if (!document.hidden && poll.missed) {
        poll.missed = false;
        pollNow(true);
      }
    });

    // US-F6 library toolbar: search / state filter / table toggle / selector.
    // Each updates libView and re-renders from cached data (no refetch).
    var slotSearch = $("slot-search");
    if (slotSearch) { slotSearch.addEventListener("input", function (e) { libView.query = e.target.value; rerenderLibraries(); }); }
    var stateFilter = $("slot-state-filter");
    if (stateFilter) { stateFilter.addEventListener("change", function (e) { libView.state = e.target.value; rerenderLibraries(); }); }
    var viewToggle = $("view-mode-toggle");
    if (viewToggle) { viewToggle.addEventListener("change", function (e) { libView.table = !!e.target.checked; rerenderLibraries(); }); }
    var librarySelector = $("library-selector");
    if (librarySelector) {
      librarySelector.addEventListener("change", function (e) {
        libView.selected = e.target.value;
        rerenderLibraries();
        refreshMedia(NodeState.generation, currentAbort ? currentAbort.signal : undefined);
      });
    }

    // Media panel toolbar: search / location filter re-render from cache.
    $("media-search").addEventListener("input", function (e) { mediaView.query = e.target.value; renderMedia(); });
    $("media-where").addEventListener("change", function (e) { mediaView.where = e.target.value; renderMedia(); });
    $("media-new-btn").addEventListener("click", openCreateDialog);

    // Configuration view: the library shown and the application it is
    // checked for. Both only read: slots and a validation of the files as
    // they are.
    $("config-library").addEventListener("change", function (e) {
      cfgView.selected = e.target.value;
      renderConfig();
      refreshConfigLibrary(NodeState.generation, currentAbort ? currentAbort.signal : undefined);
    });
    $("config-target-app").addEventListener("change", function (e) {
      cfgView.app = e.target.value;
      refreshConfigLibrary(NodeState.generation, currentAbort ? currentAbort.signal : undefined);
    });

    // Enter in a text field runs the dialog's primary action instead of the
    // form's default (first) button, which is Cancel.
    [["media-create-form", "mc-submit"], ["media-edit-form", "me-submit"], ["mam-form", "mam-submit"], ["move-form", "move-submit"]].forEach(function (p) {
      $(p[0]).addEventListener("keydown", function (e) {
        if (e.key === "Enter" && e.target && e.target.tagName === "INPUT") {
          e.preventDefault();
          if (!$(p[1]).disabled) { $(p[1]).click(); }
        }
      });
    });
    $("media-create-form").addEventListener("input", updateCreatePreview);
    $("media-create-form").addEventListener("change", updateCreatePreview);
    $("mc-submit").addEventListener("click", doCreate);
    $("me-submit").addEventListener("click", doEdit);
    $("mam-submit").addEventListener("click", doMAMSave);
    $("mam-refresh").addEventListener("click", loadMAM);
    $("move-submit").addEventListener("click", doMove);
    $("stats-refresh").addEventListener("click", loadStats);
    $("iscsi-preview-btn").addEventListener("click", function () { iscsiSend(true); });
    $("iscsi-apply-btn").addEventListener("click", function () { iscsiSend(false); });
    // A change to the form after a preview needs a new one before Apply.
    var iscsiEdited = function () {
      if (!iscsiCtx || !iscsiCtx.previewed) { return; }
      iscsiSetPreviewed(false);
      iscsiShow({ text: "Changed since the preview: preview again." });
    };
    $("iscsi-form").addEventListener("input", iscsiEdited);
    $("iscsi-form").addEventListener("change", iscsiEdited);
    // The secrets go with the dialog.
    $("iscsi-dialog").addEventListener("close", function () {
      ["iscsi-chap-secret", "iscsi-mutual-secret", "iscsi-chap-name", "iscsi-mutual-name"].forEach(function (id) { $(id).value = ""; });
      iscsiCtx = null;
      $("iscsi-apply-btn").disabled = true;
      clear($("iscsi-preview"));
      $("iscsi-error").textContent = "";
    });
    $("confirm-form").addEventListener("submit", function (e) {
      var fn = confirmCtx;
      confirmCtx = null;
      if (fn && e.submitter && e.submitter.value === "confirm") { fn(); }
    });

    restoreTarget();
    updateBadge();

    // Target dialog.
    var dlg = $("target-dialog");
    $("target-btn").addEventListener("click", function () {
      $("target-url").value = NodeState.origin;
      $("target-token").value = NodeState.token;
      $("target-remember").checked = NodeState.remember;
      var res = $("target-test-result");
      if (res) { res.textContent = ""; res.className = "test-result"; }
      if (dlg.showModal) { dlg.showModal(); }
    });

    $("target-test").addEventListener("click", function () {
      var res = $("target-test-result");
      res.textContent = "Testing…"; res.className = "test-result";
      var origin = $("target-url").value.trim();
      var token = $("target-token").value;
      probe(origin, token).then(function (ok) {
        res.textContent = ok ? "Reachable ✓" : "Unreachable ✕";
        res.className = "test-result " + (ok ? "ok" : "err");
      });
    });

    $("target-forget").addEventListener("click", forgetTarget);

    $("target-form").addEventListener("submit", function (e) {
      if (!(e.submitter && e.submitter.value === "save")) { return; }
      var origin = $("target-url").value.trim();
      var token = $("target-token").value;
      var remember = $("target-remember").checked;
      var p = persistTarget(origin, token, remember);
      if (!p.ok) {
        // Surface the failure; do NOT imply the setting was saved.
        sysStatus.error("Could not save target to this device: " + (p.error && p.error.message || p.error));
      }
      switchTarget(origin, token, remember);
    });

    // Mount + format dialog controls.
    $("format-confirm-input").addEventListener("input", onFormatConfirmInput);
    $("format-form").addEventListener("submit", function (e) {
      if (e.submitter && e.submitter.value === "confirm") { doFormat(); }
    });

    // Initial load: same-origin node, verified via health probe.
    switchTarget(NodeState.origin, NodeState.token, NodeState.remember);
  });
})();
