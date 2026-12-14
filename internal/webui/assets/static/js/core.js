/*
 * mhvtl-control dashboard — pure, framework-free helpers.
 *
 * Security-critical: these are the ONLY sanctioned encoders for API-derived
 * data. app.js must route every interpolated value through esc()/attr() when a
 * template string is unavoidable, and prefer textContent/setAttribute otherwise.
 *
 * This module is dependency-free and side-effect-free so Node's built-in test
 * runner can require() it directly (see internal/webui/jstest/core.test.cjs).
 * The UMD tail exposes the same API as CommonJS exports AND as a browser global
 * (window.VTL), so the embedded page needs no bundler/build step.
 */
(function () {
  "use strict";

  // HTML-escape ALL FIVE significant characters. The previous esc() omitted the
  // single quote, which let `onerror='...'` and `');alert(1)//` style payloads
  // survive inside single-quoted attributes. Order matters: & first.
  var HTML_ESCAPE = {
    "&": "&amp;",
    "<": "&lt;",
    ">": "&gt;",
    '"': "&quot;",
    "'": "&#39;",
  };

  function esc(s) {
    return String(s == null ? "" : s).replace(/[&<>"']/g, function (c) {
      return HTML_ESCAPE[c];
    });
  }

  // Safe attribute-value encoding. Escapes the same five characters as esc() so
  // a value is safe inside either single- or double-quoted attributes.
  function attr(s) {
    return String(s == null ? "" : s).replace(/[&<>"']/g, function (c) {
      return HTML_ESCAPE[c];
    });
  }

  // coerceNumber validates untrusted numeric API data. Returns a finite number
  // or 0; never NaN/Infinity.
  function coerceNumber(x) {
    var n = Number(x);
    return Number.isFinite(n) ? n : 0;
  }

  // coerceArray validates untrusted array API data. Returns x if it is an array,
  // otherwise an empty array, so callers can always .forEach safely.
  function coerceArray(x) {
    return Array.isArray(x) ? x : [];
  }

  // buildMountBody returns the POST body for a MOUNT: the cartridge in storage
  // slot n ({drive, slot}) or, with kind "map", in MAP slot n ({drive, map}).
  // n MUST be a positive integer: the API refuses a mount that names no
  // source, and a body is never produced for one. Throws RangeError otherwise.
  function buildMountBody(drive, n, kind) {
    var d = Number(drive);
    var num = Number(n);
    var k = kind == null ? "slot" : kind;
    if (k !== "slot" && k !== "map") {
      throw new RangeError("mount source must be \"slot\" or \"map\"; got " + String(kind));
    }
    if (!Number.isInteger(num) || num <= 0) {
      throw new RangeError("mount requires a positive integer " + k + "; got " + String(n));
    }
    if (!Number.isInteger(d) || d < 0) {
      throw new RangeError("mount requires a valid drive id; got " + String(drive));
    }
    var body = { drive: d };
    body[k] = num;
    return body;
  }

  // driveState derives a drive's load state from a /libraries entry. Only a
  // live library (changer reachable) reports load state; otherwise the state
  // is "unknown" and nothing is claimed. drive.slot is the drive's POSITION in
  // the library, never a storage slot, and is not used here.
  // Returns {state: "loaded"|"empty"|"unknown", barcode, source} where source
  // is {kind: "slot"|"map", number} or null.
  function driveState(lib, d) {
    if (!lib || lib.live !== true || !d || typeof d.loaded !== "boolean") {
      return { state: "unknown", barcode: "", source: null };
    }
    if (!d.loaded) {
      return { state: "empty", barcode: "", source: null };
    }
    var source = null;
    if (coerceNumber(d.source_slot) > 0) {
      source = { kind: "slot", number: coerceNumber(d.source_slot) };
    } else if (coerceNumber(d.source_map) > 0) {
      source = { kind: "map", number: coerceNumber(d.source_map) };
    }
    return { state: "loaded", barcode: d.barcode == null ? "" : String(d.barcode), source: source };
  }

  // firstEmptyDrive returns the id of the first drive the changer reports
  // empty, or null when none is (or the library is not live).
  function firstEmptyDrive(lib) {
    var found = null;
    coerceArray(lib && lib.drives).forEach(function (d) {
      if (found === null && driveState(lib, d).state === "empty") { found = coerceNumber(d.id); }
    });
    return found;
  }

  // mountCandidates lists what can be mounted from a live library: occupied
  // storage slots, then occupied MAP slots, as {kind, number, barcode}. A
  // library without live state yields none, so the UI never offers a mount
  // based on configured (possibly stale) contents.
  function mountCandidates(lib) {
    if (!lib || lib.live !== true) { return []; }
    var out = [];
    [["slot", lib.slots], ["map", lib.maps]].forEach(function (pair) {
      coerceArray(pair[1]).forEach(function (sl) {
        if (slotIsOccupied(sl) && coerceNumber(sl.number) > 0) {
          out.push({ kind: pair[0], number: coerceNumber(sl.number), barcode: sl.barcode == null ? "" : String(sl.barcode) });
        }
      });
    });
    return out;
  }

  // emptyLocations lists where a cartridge can be moved in a live library:
  // empty storage slots, then empty MAP slots, as {kind, number}. Like
  // mountCandidates it offers nothing without live state.
  function emptyLocations(lib) {
    if (!lib || lib.live !== true) { return []; }
    var out = [];
    [["slot", lib.slots], ["map", lib.maps]].forEach(function (pair) {
      coerceArray(pair[1]).forEach(function (sl) {
        if (sl && !slotIsOccupied(sl) && coerceNumber(sl.number) > 0) {
          out.push({ kind: pair[0], number: coerceNumber(sl.number) });
        }
      });
    });
    return out;
  }

  // isStale reports whether a response captured at requestGen should be
  // discarded because the active node generation has since advanced.
  function isStale(requestGen, currentGen) {
    return requestGen !== currentGen;
  }

  // canSendMutation is the hard generation gate guarding every mutating request
  // (mount / unmount / MAP load / format). It returns true ONLY when mutations
  // are enabled AND the generation a control was RENDERED under still matches the
  // active node generation. A stale control (rendered under a previous node whose
  // DOM has not yet been replaced) therefore can never send that node's
  // identifiers to a newly-selected node — the destructive cross-node window.
  function canSendMutation(renderGen, currentGen, mutationsEnabled) {
    return mutationsEnabled === true && renderGen === currentGen;
  }

  function fmtBytes(n) {
    n = coerceNumber(n);
    var u = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"], i = 0;
    while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
    return n.toFixed(i ? 1 : 0) + " " + u[i];
  }

  // slotIsOccupied is the single source of truth for "a slot holds a cartridge":
  // the live `full` flag when the changer reported one (a full slot may carry
  // no readable barcode), else a non-empty configured barcode. Used by
  // filterSlots, countSlots and mountCandidates so they never disagree.
  function slotIsOccupied(sl) {
    if (!sl) { return false; }
    if (typeof sl.full === "boolean") { return sl.full; }
    return sl.barcode != null && String(sl.barcode).length > 0;
  }

  // filterSlots narrows an (untrusted) slot array by a barcode substring query
  // (case-insensitive) and an occupancy state ("all" | "occupied" | "empty").
  // Pure: returns a new array and never mutates its input.
  function filterSlots(slots, opts) {
    opts = opts || {};
    var query = String(opts.query == null ? "" : opts.query).trim().toLowerCase();
    var state = opts.state === "occupied" || opts.state === "empty" ? opts.state : "all";
    return coerceArray(slots).filter(function (sl) {
      var occ = slotIsOccupied(sl);
      if (state === "occupied" && !occ) { return false; }
      if (state === "empty" && occ) { return false; }
      if (query) {
        var bc = sl && sl.barcode != null ? String(sl.barcode).toLowerCase() : "";
        if (bc.indexOf(query) < 0) { return false; }
      }
      return true;
    });
  }

  // countSlots returns {total, occupied, empty} for an (untrusted) slot array.
  function countSlots(slots) {
    var arr = coerceArray(slots);
    var occupied = 0;
    arr.forEach(function (sl) { if (slotIsOccupied(sl)) { occupied++; } });
    return { total: arr.length, occupied: occupied, empty: arr.length - occupied };
  }

  // nodeRows lists a device's nodes (API "nodes": sg, st, nst, sch, by_id,
  // by_path) as {label, path} in the order a backup application wants them:
  // the non-rewinding tape node first, the changer node, then sg. Links come
  // back separately. Non-string or empty values are dropped.
  function nodeRows(nodes) {
    var n = (nodes && typeof nodes === "object") ? nodes : {};
    var str = function (v) { return typeof v === "string" && v !== ""; };
    var rows = [];
    ["nst", "st", "sch", "sg"].forEach(function (k) {
      if (str(n[k])) { rows.push({ label: k, path: n[k] }); }
    });
    var links = [];
    [["by_id", "by-id"], ["by_path", "by-path"]].forEach(function (kl) {
      coerceArray(n[kl[0]]).forEach(function (p) {
        if (str(p)) { links.push({ label: kl[1], path: p }); }
      });
    });
    return { rows: rows, links: links };
  }

  // fmtRatio renders a compression ratio as "x.xx:1"; absent or non-positive
  // ratios (no data moved yet) render as "—".
  function fmtRatio(x) {
    if (x == null) { return "—"; }
    var n = Number(x);
    if (!Number.isFinite(n) || n <= 0) { return "—"; }
    return n.toFixed(2) + ":1";
  }

  // validBarcode mirrors the server rule: 1-16 ASCII letters and digits.
  function validBarcode(s) {
    return typeof s === "string" && /^[A-Za-z0-9]{1,16}$/.test(s);
  }

  // intField reads a form value as an integer: blank -> 0, otherwise it must
  // be an integer. Returns NaN when it is not.
  function intField(v) {
    if (v == null || String(v).trim() === "") { return 0; }
    var n = Number(String(v).trim());
    return Number.isInteger(n) ? n : NaN;
  }

  // expandBarcodes mirrors the server's range expansion for POST /media:
  // prefix + start..start+count-1 zero-padded to width + suffix, where width is
  // max(width, digits of the last number). Returns {barcodes, error}; on error
  // barcodes is empty and error carries the server's wording.
  function expandBarcodes(o) {
    o = o || {};
    var prefix = o.prefix == null ? "" : String(o.prefix);
    var suffix = o.suffix == null ? "" : String(o.suffix);
    var start = intField(o.start), count = intField(o.count), width = intField(o.width);
    function fail(msg) { return { barcodes: [], error: msg }; }
    if (Number.isNaN(start) || Number.isNaN(count) || Number.isNaN(width)) {
      return fail("start, count and width must be whole numbers");
    }
    if (count < 1 || count > 500) { return fail("count must be 1-500"); }
    if (start < 0) { return fail("start must not be negative"); }
    if (width < 0 || width > 16) { return fail("width must be 0-16"); }
    var w = Math.max(width, String(start + count - 1).length);
    var out = [];
    for (var i = 0; i < count; i++) {
      var num = String(start + i);
      while (num.length < w) { num = "0" + num; }
      var bc = prefix + num + suffix;
      if (!validBarcode(bc)) {
        return fail("barcode \"" + bc + "\" is not 1-16 letters or digits");
      }
      out.push(bc);
    }
    return { barcodes: out, error: null };
  }

  // parseSizeMB reads a "size MB" form field: blank -> value null (keep /
  // unset), otherwise a non-negative integer (0 = the density's native
  // capacity). Returns {value, error}.
  function parseSizeMB(s) {
    var t = s == null ? "" : String(s).trim();
    if (t === "") { return { value: null, error: null }; }
    if (!/^[0-9]+$/.test(t)) { return { value: null, error: "size must be a whole number of MB (0 = native)" }; }
    return { value: Number(t), error: null };
  }

  // dataOnlyError returns why a cartridge of this type cannot have this
  // density, or null. dataOnly is GET /media's data_only_densities: mktape and
  // edit_tape make those (M8) only as data cartridges. An empty type or
  // density is "keep current" in the edit dialog, which edit_tape checks.
  function dataOnlyError(type, density, dataOnly) {
    if (!type || !density || type === "data") { return null; }
    if (coerceArray(dataOnly).map(String).indexOf(String(density)) < 0) { return null; }
    return String(density) + " media exists only as a data cartridge";
  }

  // buildMediaPatch returns the PATCH body for a cartridge edit holding only
  // the fields that change, or null when nothing does. form is
  // {write_protect: bool, type: "" (keep) | name, density: "" (keep) | mktape
  // name, size_mb: "" (keep) | digits}. The cartridge reports its MAM density
  // ("U-832"), never the mktape name, so any chosen density is sent. Throws
  // RangeError on an invalid size.
  function buildMediaPatch(original, form) {
    original = original || {};
    form = form || {};
    var body = {};
    if (typeof form.write_protect === "boolean" && form.write_protect !== !!original.write_protected) {
      body.write_protect = form.write_protect;
    }
    if (form.type && form.type !== original.type) { body.type = String(form.type); }
    if (form.density) { body.density = String(form.density); }
    var size = parseSizeMB(form.size_mb);
    if (size.error) { throw new RangeError(size.error); }
    if (size.value !== null) { body.size_mb = size.value; }
    return Object.keys(body).length ? body : null;
  }

  // MAM_GROUPS orders and titles the attribute groups of GET
  // /media/{barcode}/attributes.
  var MAM_GROUPS = [
    ["host", "Host (application)"], ["host_vendor", "Host vendor specific"],
    ["medium", "Medium"], ["device", "Device"],
    ["device_vendor", "Device vendor specific"], ["medium_vendor", "Medium vendor specific"],
    ["mhvtl", "mhVTL private"],
  ];

  // mamGroups splits the attributes of GET /media/{barcode}/attributes into
  // [{group, title, attrs}] in MAM_GROUPS order, leaving out empty groups;
  // an unknown group comes last under its own name.
  function mamGroups(attrs) {
    var by = {};
    var order = MAM_GROUPS.map(function (g) { return g[0]; });
    coerceArray(attrs).forEach(function (a) {
      var g = String((a && a.group) || "other");
      if (!by[g]) { by[g] = []; if (order.indexOf(g) < 0) { order.push(g); } }
      by[g].push(a);
    });
    var titles = {};
    MAM_GROUPS.forEach(function (g) { titles[g[0]] = g[1]; });
    return order.filter(function (g) { return by[g]; }).map(function (g) {
      return { group: g, title: titles[g] || g, attrs: by[g] };
    });
  }

  // utf8Length is the byte length of s in UTF-8.
  function utf8Length(s) {
    var n = 0;
    for (var i = 0; i < s.length; i++) {
      var c = s.charCodeAt(i);
      if (c < 0x80) { n += 1; } else if (c < 0x800) { n += 2; } else if (c >= 0xd800 && c <= 0xdbff) { n += 4; i++; } else { n += 3; }
    }
    return n;
  }

  // buildMAMPatch returns the PATCH /media/{barcode}/attributes body for the
  // editable attributes whose value form ({id: value}) changes, or null when
  // none does. It checks what the server checks: the value fits the field
  // (length in bytes), ASCII is printable 0x20-0x7E, TEXT has no NUL. The
  // server also limits TEXT to ASCII unless the cartridge says UTF-8.
  // Throws RangeError naming the attribute otherwise.
  function buildMAMPatch(attrs, form) {
    form = form || {};
    var out = {};
    coerceArray(attrs).forEach(function (a) {
      if (!a || !a.editable || !Object.prototype.hasOwnProperty.call(form, a.id)) { return; }
      var v = String(form[a.id]);
      if (v === String(a.value == null ? "" : a.value)) { return; }
      var label = String(a.id) + (a.name ? " (" + a.name + ")" : "");
      if (a.format === "ascii" && !/^[\x20-\x7e]*$/.test(v)) {
        throw new RangeError(label + ": ASCII allows only printable characters 0x20-0x7E");
      }
      if (a.format === "text" && v.indexOf("\u0000") >= 0) {
        throw new RangeError(label + ": text must not contain NUL");
      }
      var max = coerceNumber(a.length);
      if (utf8Length(v) > max) {
        throw new RangeError(label + ": at most " + max + " bytes fit");
      }
      out[a.id] = v;
    });
    return Object.keys(out).length ? { attributes: out } : null;
  }

  // mediaLocText renders a cartridge location from GET /media. Drive locations
  // carry the drive POSITION; drives (the library's drives[]) maps it to the
  // drive id when known.
  function mediaLocText(loc, drives) {
    if (!loc || !loc.kind) { return "—"; }
    var n = coerceNumber(loc.number);
    switch (loc.kind) {
      case "slot": return "slot " + n;
      case "map": return "MAP " + n;
      case "picker": return "picker " + n;
      case "shelf": return "shelf";
      case "drive":
        var id = null;
        coerceArray(drives).forEach(function (d) {
          if (id === null && d && coerceNumber(d.slot) === n) { id = coerceNumber(d.id); }
        });
        return id === null ? "drive position " + n : "drive " + id;
      default: return String(loc.kind);
    }
  }

  // filterMedia narrows cartridges by a barcode substring (case-insensitive)
  // and where: "all" | "library" (slot, MAP, drive or picker) | "shelf".
  function filterMedia(carts, opts) {
    opts = opts || {};
    var query = String(opts.query == null ? "" : opts.query).trim().toLowerCase();
    var where = opts.where === "library" || opts.where === "shelf" ? opts.where : "all";
    return coerceArray(carts).filter(function (c) {
      var kind = c && c.location ? c.location.kind : "";
      if (where === "shelf" && kind !== "shelf") { return false; }
      if (where === "library" && kind !== "slot" && kind !== "map" && kind !== "drive" && kind !== "picker") { return false; }
      if (query && String(c && c.barcode || "").toLowerCase().indexOf(query) < 0) { return false; }
      return true;
    });
  }

  /* ---- configuration view (read-only; plan 2.4, AC 17) ---------------- */

  // HELPER_ENABLE is how the apply helper is enabled once it is installed
  // (plan 3.1: the socket unit, never enabled by packaging).
  var HELPER_ENABLE = "systemctl enable --now mhvtl-control-apply.socket";

  // HELPER_STATE is the apply helper's state directory (plan 3.1:
  // StateDirectory=mhvtl-control-apply).
  var HELPER_STATE = "/var/lib/mhvtl-control-apply";

  // capabilityNotice turns GET /config/capabilities into the configuration
  // view's banner: whether the configuration can be edited here, and if not,
  // why and what enables editing. command is a shell command to show, or
  // null.
  function capabilityNotice(caps) {
    caps = caps || {};
    var lines = [];
    var command = null;
    var tone = "info";
    switch (String(caps.helper || "")) {
      case "present":
        lines.push(caps.writes === "ok"
          ? "The apply helper is enabled: changes are staged here, checked by the helper, then applied."
          : "Read-only. The apply helper is enabled, but this daemon refuses changes:");
        break;
      case "legacy_env_blocks":
        tone = "warn";
        lines.push("Read-only. The apply helper refuses to run while /etc/mhvtl/mhvtl-control.env exists.");
        lines.push("Move it to /etc/mhvtl-control/mhvtl-control.env and restart mhvtl-control.");
        break;
      case "in_progress":
        lines.push("An apply is running now; the configuration shown may change when it ends.");
        break;
      case "incomplete_apply":
        tone = "warn";
        lines.push("Read-only. An earlier apply did not finish; the apply helper recovers it before any new change.");
        break;
      case "intent_unreadable":
        tone = "error";
        lines.push("An earlier apply died and left " + HELPER_STATE + "/intent.json, which the apply helper cannot read. It refuses every change until it is recovered by hand.");
        lines.push("Restore the files from the copies under " + HELPER_STATE + "/rollback, then remove " + HELPER_STATE + "/intent.json.");
        break;
      case "unreachable":
        tone = "warn";
        lines.push("Read-only. The apply helper's socket exists, but the helper did not answer: " + String(caps.helper_error || "no reason given") + ".");
        break;
      default:
        lines.push("Read-only. Editing the configuration needs the privileged apply helper, mhvtl-control-apply, which is not enabled on this host.");
        lines.push("Once it is installed, enable it with:");
        command = HELPER_ENABLE;
    }
    if (caps.writes === "tls_required") {
      if (tone === "info") tone = "warn";
      lines.push("This daemon listens on a non-loopback address without TLS, so it would refuse changes: start it with --tls-cert and --tls-key, or listen on loopback.");
    } else if (caps.writes === "token_required") {
      if (tone === "info") tone = "warn";
      lines.push("Changes need an API token, which this daemon does not have: set MHVTL_CONTROL_API_TOKEN in /etc/mhvtl-control/mhvtl-control.env and restart mhvtl-control.");
    }
    var facts = [
      ["mhVTL systemd generator", caps.generator === true ? "installed" : "not installed"],
      ["make_vtl_media per-library home", caps.per_library_home_media === true ? "supported" : "not supported (mhVTL before markh794/mhvtl#276)"],
    ];
    return { tone: tone, lines: lines, command: command, facts: facts };
  }

  var ELEMENT_NAMES = { library: "library", drive: "drive", slot: "slot", map: "MAP", picker: "picker", drive_line: "Drive line" };

  // elementText names one element a finding concerns, e.g. "MAP 2".
  function elementText(el) {
    if (!el) { return ""; }
    var name = Object.prototype.hasOwnProperty.call(ELEMENT_NAMES, el.kind) ? ELEMENT_NAMES[el.kind] : String(el.kind || "element");
    return name + " " + coerceNumber(el.number);
  }

  // findingRows flattens a POST /config/validate result into display rows,
  // errors first. The library element itself is left out of "where": the
  // row names the library already.
  function findingRows(res) {
    var rows = [];
    [["error", res && res.errors], ["warning", res && res.warnings]].forEach(function (p) {
      coerceArray(p[1]).forEach(function (f) {
        if (!f) { return; }
        var where = coerceArray(f.elements)
          .filter(function (el) { return el && el.kind !== "library"; })
          .map(elementText);
        rows.push({
          severity: p[0],
          code: String(f.code || ""),
          library: coerceNumber(f.library),
          message: String(f.message || ""),
          tag: String(f.tag || ""),
          where: where.join(", "),
        });
      });
    });
    return rows;
  }

  // problemText renders a Problem of GET /config: "file:line: message".
  function problemText(p) {
    p = p || {};
    return String(p.file || "?") + ":" + coerceNumber(p.line) + ": " + String(p.message || "");
  }

  // buildValidateBody is the POST /config/validate body that checks the
  // configuration in force, with library libId set up for target
  // application app ("" for none). It proposes no file: validation then
  // reads the files as they are and the live placement.
  function buildValidateBody(libId, app) {
    var body = {};
    var id = Number(libId);
    // Library IDs are 1..1023 (validate.MaxID): 0 is the System V message
    // type no daemon can receive on, so it is never a library.
    if (app && Number.isInteger(id) && id > 0) {
      body.target_apps = {};
      body.target_apps[String(id)] = String(app);
    }
    return body;
  }

  // findingsCurrent is whether a POST /config/validate answer the findings
  // panel asked for (asked: the library and the application it was checked
  // for) still answers the view's selection. An answer to a poll sent before
  // the selection changed can arrive after the newer one and would draw over
  // it (mhvtl-control#100).
  function findingsCurrent(asked, view) {
    return String(asked.lib) === String(view.selected) && String(asked.app || "") === String(view.app || "");
  }

  // viewAfterApply is the library and application the Configuration view
  // selects once a stage is applied: the library the wizard last staged for
  // a backup application (the stage's target), checked for it, so the
  // findings panel shows what the stage's check showed. Otherwise the view
  // keeps its selection.
  function viewAfterApply(view, target) {
    if (target && target.app && Number(target.library) > 0) {
      return { selected: String(Number(target.library)), app: String(target.app) };
    }
    return { selected: view.selected, app: view.app };
  }

  /* ---- configuration editing (plan 4.2) ------------------------------- */

  // writesEditable is whether the dashboard offers edits: only when the
  // daemon's gate is open (capabilities.writes "ok"). helper_absent,
  // tls_required, token_required and helper_blocked all leave the view
  // read-only, with the banner saying why.
  function writesEditable(caps) {
    return !!caps && caps.writes === "ok";
  }

  // stageEditable is whether the configuration takes edits: editable (the
  // gate is open) and no apply of the stage st in flight, whose outcome is
  // not known yet.
  function stageEditable(editable, st) {
    return !!editable && !(st && st.applying);
  }

  // splitLines splits a file into lines. A final newline ends the last line
  // rather than starting an empty one; a file without one keeps its last
  // line distinct ("a" and "a\n" differ, as they do to mhVTL's readline).
  function splitLines(text) {
    var t = text == null ? "" : String(text);
    if (t === "") { return []; }
    var lines = t.split("\n");
    if (lines[lines.length - 1] === "") {
      lines.pop();
      return lines;
    }
    lines[lines.length - 1] += "\u0000"; // no final newline: never equal to a terminated line
    return lines;
  }

  function unmark(line) { return line.replace(/\u0000$/, ""); }

  // MAX_DIFF_CELLS bounds the LCS table; larger files diff as a whole
  // replacement. mhVTL's files are a few hundred lines.
  var MAX_DIFF_CELLS = 4000000;

  // lineDiff is the line diff of a and b, as {op: "=" | "-" | "+", text},
  // by longest common subsequence: deletions before insertions in a change.
  function lineDiff(a, b) {
    var x = splitLines(a), y = splitLines(b);
    var n = x.length, m = y.length, out = [], i, j;
    if (n * m > MAX_DIFF_CELLS) {
      x.forEach(function (l) { out.push({ op: "-", text: unmark(l) }); });
      y.forEach(function (l) { out.push({ op: "+", text: unmark(l) }); });
      return out;
    }
    // lcs[i][j] is the LCS length of x[i:] and y[j:].
    var lcs = [];
    for (i = 0; i <= n; i++) { lcs.push(new Array(m + 1).fill(0)); }
    for (i = n - 1; i >= 0; i--) {
      for (j = m - 1; j >= 0; j--) {
        lcs[i][j] = x[i] === y[j] ? lcs[i + 1][j + 1] + 1 : Math.max(lcs[i + 1][j], lcs[i][j + 1]);
      }
    }
    i = 0; j = 0;
    while (i < n || j < m) {
      if (i < n && j < m && x[i] === y[j]) {
        out.push({ op: "=", text: unmark(x[i]) }); i++; j++;
      } else if (j >= m || (i < n && lcs[i + 1][j] >= lcs[i][j + 1])) {
        out.push({ op: "-", text: unmark(x[i]) }); i++;
      } else {
        out.push({ op: "+", text: unmark(y[j]) }); j++;
      }
    }
    return out;
  }

  // diffHunks groups a lineDiff into hunks with ctx unchanged lines around
  // each change, as {oldStart, newStart (1-based), lines}. Changes closer
  // than 2*ctx lines share a hunk. No change gives no hunk.
  function diffHunks(ops, ctx) {
    ops = coerceArray(ops);
    ctx = Math.max(0, coerceNumber(ctx));
    var changed = [];
    ops.forEach(function (o, k) { if (o.op !== "=") { changed.push(k); } });
    if (!changed.length) { return []; }
    var ranges = [];
    changed.forEach(function (k) {
      var from = Math.max(0, k - ctx), to = Math.min(ops.length - 1, k + ctx);
      var last = ranges[ranges.length - 1];
      if (last && from <= last[1] + 1) { last[1] = Math.max(last[1], to); } else { ranges.push([from, to]); }
    });
    // Line numbers at each op: old lines are "=" and "-", new "=" and "+".
    var oldNo = [], newNo = [], o = 1, nn = 1;
    ops.forEach(function (op) {
      oldNo.push(o); newNo.push(nn);
      if (op.op !== "+") { o++; }
      if (op.op !== "-") { nn++; }
    });
    return ranges.map(function (r) {
      return { oldStart: oldNo[r[0]], newStart: newNo[r[0]], lines: ops.slice(r[0], r[1] + 1) };
    });
  }

  // stageFileRows lists the files a stage changes, by name, each with its
  // kind (modify, create, delete) and its diff against the file on disk
  // (GET /config files).
  function stageFileRows(stage, files) {
    var staged = stage && stage.files && typeof stage.files === "object" ? stage.files : {};
    var disk = Object.create(null);
    coerceArray(files).forEach(function (f) {
      if (f && typeof f.name === "string") { disk[f.name] = String(f.content == null ? "" : f.content); }
    });
    var has = function (o, k) { return Object.prototype.hasOwnProperty.call(o, k); };
    return Object.keys(staged).sort().map(function (name) {
      var next = staged[name];
      var old = has(disk, name) ? disk[name] : null;
      var kind = next === null ? "delete" : (old === null ? "create" : "modify");
      return { name: name, kind: kind, hunks: diffHunks(lineDiff(old || "", next === null ? "" : String(next)), 3) };
    });
  }

  // planSummary reads a POST /config/apply dry run (the 200 answer, or the
  // body of a refusal) for display: the units, a note per library offline to
  // hosts during the apply, the warnings to read before confirming
  // (mhvtl-control#43), the findings, and for a drive_loaded refusal the
  // force offer, with the vtltape@ units of the drives it unloads.
  function planSummary(res) {
    res = res || {};
    var plan = res.plan || {};
    var units = coerceArray(plan.units).map(String);
    var code = res.error && res.error.code ? String(res.error.code) : "";
    var force = null;
    if (code === "drive_loaded" && res.force_token) {
      force = {
        token: String(res.force_token),
        expires: String(res.force_expires || ""),
        drives: units.filter(function (u) { return u.indexOf("vtltape@") === 0; }),
        message: String(res.error.message || ""),
      };
    }
    return {
      canApply: res.result === "validated",
      units: units,
      notes: coerceArray(plan.notes).map(String),
      offline: coerceArray(plan.offline_libraries).map(function (id) {
        return "Library " + coerceNumber(id) + " is offline to hosts during the apply.";
      }),
      warnings: coerceArray(res.warnings).map(String),
      findings: findingRows(res.findings),
      force: force,
      error: res.error && res.error.message ? String(res.error.message) : "",
    };
  }

  // forceRemaining is how many whole seconds a force token has left at
  // nowMs; 0 when it expired or the time cannot be read.
  function forceRemaining(expires, nowMs) {
    var t = Date.parse(String(expires || ""));
    if (!Number.isFinite(t)) { return 0; }
    return Math.max(0, Math.floor((t - coerceNumber(nowMs)) / 1000));
  }

  function fmtCountdown(sec) {
    sec = Math.max(0, Math.floor(coerceNumber(sec)));
    if (!sec) { return "expired"; }
    var s = sec % 60;
    return Math.floor(sec / 60) + ":" + (s < 10 ? "0" : "") + s;
  }

  // READONLY_CODES are the answers that mean the daemon or the helper will
  // not take changes now: the view turns read-only and the banner says why.
  var READONLY_CODES = { helper_absent: 1, helper_unreachable: 1, tls_required: 1, token_required: 1, helper_blocked: 1, intent_unreadable: 1, legacy_env: 1 };

  // applyErrorAction says what the UI does with a failed staging or apply
  // request: reload (the files changed under the stage, or it is gone),
  // replan (the stage needs a dry run first, the helper recovered an
  // apply, or an apply found a drive loaded), readonly, force (a dry run
  // refused for drive_loaded, which carries the token), applied (the stage
  // was applied, maybe by a request whose answer was lost), lost (no
  // answer: GET /config/stages/{id} says what happened) or show the
  // message. applying is true for an apply that is not a dry run: the
  // helper may have run it without answering (helper_unreachable).
  function applyErrorAction(err, applying) {
    if (!err) { return "show"; }
    var code = err.code ? String(err.code) : "";
    if (!err.status) { return err.name === "AbortError" ? "show" : "lost"; }
    if (applying && code === "helper_unreachable") { return "lost"; }
    if (code === "conflict" || code === "stage_not_found") { return "reload"; }
    if (code === "plan_required" || code === "recovered") { return "replan"; }
    if (code === "stage_applied") { return "applied"; }
    if (Object.prototype.hasOwnProperty.call(READONLY_CODES, code)) { return "readonly"; }
    if (code === "drive_loaded") { return err.body && err.body.force_token ? "force" : "replan"; }
    return "show";
  }

  var STAGE_STATES = { open: 1, busy: 1, applied: 1 };

  // stageOutcome reads GET /config/stages/{id}: the stage's state (open,
  // busy while an apply runs, applied) and its last apply's result.
  function stageOutcome(dto) {
    var st = dto && Object.prototype.hasOwnProperty.call(STAGE_STATES, dto.state) ? dto.state : "unknown";
    var last = (dto && dto.last_apply) || {};
    return {
      state: st,
      result: last.result ? String(last.result) : "",
      message: last.error && last.error.message ? String(last.error.message) : "",
      units: coerceArray(last.plan && last.plan.units).map(String),
    };
  }

  // outcomeUnread is whether GET /config/stages/{id}, read to learn a lost
  // apply's outcome, failed without saying anything of the stage: no answer
  // or a 5xx. The outcome is still unknown, so edits stay held.
  function outcomeUnread(err) {
    return !!err && (!err.status || err.status >= 500);
  }

  // libraryAttrFields and driveAttrFields are the device.conf keys the edit
  // dialogs offer, with the values GET /config reports.
  function libraryAttrFields(lib) {
    lib = lib || {};
    return [
      { key: "Vendor identification", value: String(lib.vendor || "") },
      { key: "Product identification", value: String(lib.product || "") },
      { key: "Unit serial number", value: String(lib.serial || "") },
      { key: "NAA", value: String(lib.naa || "") },
      { key: "Home directory", value: String(lib.home_dir || "") },
    ];
  }

  function driveAttrFields(d) {
    d = d || {};
    return [
      { key: "Vendor identification", value: String(d.vendor || "") },
      { key: "Product identification", value: String(d.product || "") },
      { key: "Product revision level", value: String(d.revision || "") },
      { key: "Unit serial number", value: String(d.serial || "") },
      { key: "NAA", value: String(d.naa || "") },
    ];
  }

  // buildAttrPatch is the attrs of a PATCH: each offered field whose trimmed
  // value changed, null for one emptied (the key is deleted). null when
  // nothing changes.
  function buildAttrPatch(fields, form) {
    form = form || {};
    var out = {}, any = false;
    coerceArray(fields).forEach(function (f) {
      if (!f || !Object.prototype.hasOwnProperty.call(form, f.key)) { return; }
      var v = String(form[f.key] == null ? "" : form[f.key]).trim();
      if (v === String(f.value || "")) { return; }
      out[f.key] = v === "" ? null : v;
      any = true;
    });
    return any ? out : null;
  }

  function withStage(stage, body) {
    if (stage) { body.stage = String(stage); }
    return body;
  }

  // buildSlotPatch pre-fills (or with "" empties) a Slot or MAP slot. A
  // barcode library_contents could not hold whole is refused.
  function buildSlotPatch(stage, kind, barcode) {
    var bc = String(barcode == null ? "" : barcode).trim();
    if (bc !== "" && !/^[\x21-\x7e]{1,32}$/.test(bc)) {
      throw new RangeError("a barcode is one word of printable characters");
    }
    return withStage(stage, { kind: kind === "map" ? "map" : "slot", barcode: bc });
  }

  // buildSlotDelete removes a Slot or MAP slot. One that holds a cartridge
  // needs a disposition: to a storage slot, the MAP (export) or the shelf.
  function buildSlotDelete(stage, kind, barcode, disposition) {
    var body = withStage(stage, { kind: kind === "map" ? "map" : "slot" });
    if (!barcode) { return body; }
    body.disposition = buildDisposition(barcode, disposition);
    return body;
  }

  // buildDisposition is where the cartridge barcode goes: { to } for
  // "export" or "shelf", { to, slot } for a storage slot. It is the body of
  // PUT /config/stages/{id}/dispositions/{library}/{barcode} and a slot
  // delete's disposition.
  function buildDisposition(barcode, disposition) {
    if (!disposition || !disposition.to) {
      throw new RangeError("say where the cartridge " + String(barcode) + " goes");
    }
    var d = { to: String(disposition.to) };
    if (d.to !== "slot" && d.to !== "export" && d.to !== "shelf") {
      throw new RangeError("a cartridge goes to a slot, a MAP slot (export) or the shelf");
    }
    if (d.to === "slot") {
      var n = intField(disposition.slot);
      if (!(n > 0)) { throw new RangeError("the slot must be a positive number"); }
      d.slot = n;
    }
    return d;
  }

  // dispositionPath is the path of one disposition of stage: the cartridge
  // barcode leaving library (mhvtl-control#104). The barcode is one word of
  // printable characters, at most 16 (library_contents).
  function dispositionPath(stage, library, barcode) {
    var id = intField(library), bc = String(barcode == null ? "" : barcode).trim();
    if (!stage) { throw new RangeError("there are no pending changes"); }
    if (!(id > 0)) { throw new RangeError("the library must be a positive number"); }
    if (!/^[\x21-\x7e]{1,16}$/.test(bc)) { throw new RangeError("a barcode is one word of up to 16 printable characters"); }
    // fetch resolves "." and ".." path segments before sending.
    if (bc === "." || bc === "..") { throw new RangeError("the barcode " + bc + " cannot be named in a path"); }
    return "/api/v1/config/stages/" + encodeURIComponent(stage) + "/dispositions/" + id + "/" + encodeURIComponent(bc);
  }

  // dispositionText says where a disposition sends its cartridge.
  function dispositionText(d) {
    return String(d.barcode) + " (library " + coerceNumber(d.library) + "): " +
      (d.to === "slot" ? "to slot " + coerceNumber(d.slot) : d.to === "export" ? "to a MAP slot" : "out of the library");
  }

  // buildSlotsAdd adds count Slot or MAP lines after the last.
  function buildSlotsAdd(stage, kind, count) {
    var n = intField(count);
    if (!(n > 0 && n <= 4096)) { throw new RangeError("count must be 1-4096"); }
    return withStage(stage, { kind: kind === "map" ? "map" : "slot", count: n });
  }

  /* ---- create wizard and system settings (plan 4.2) ------------------- */

  // MAX_ID is the highest device.conf ID (validate.MaxID); MAX_NEW the most
  // Slot or MAP lines one create request adds (maxNewElements in
  // internal/api); MAX_SERIAL mhvtl-control's serial policy
  // (validate.MaxSerialLen).
  var MAX_ID = 1023, MAX_NEW = 4096, MAX_SERIAL = 10;

  function hasPrefixFold(s, prefix) {
    s = String(s || ""); prefix = String(prefix || "");
    return s.length >= prefix.length && s.slice(0, prefix.length).toLowerCase() === prefix.toLowerCase();
  }

  // allRules flattens the personalities' rules with their personality, in
  // vtllibrary's evaluation order.
  function allRules(pers) {
    var out = [];
    coerceArray(pers && pers.libraries).forEach(function (p) {
      coerceArray(p && p.rules).forEach(function (r) { out.push({ rule: r, p: p }); });
    });
    return out.sort(function (a, b) { return coerceNumber(a.rule.order) - coerceNumber(b.rule.order); });
  }

  // resolvePersonality is the personality vtllibrary gives a library of
  // this vendor and product: the first rule whose vendor and product
  // prefixes both match, case-insensitively (personality.Lookup).
  function resolvePersonality(pers, vendor, product) {
    var m = resolveRule(pers, vendor, product);
    return m ? m.p : null;
  }

  // resolveRule is that first matching rule, with its personality.
  function resolveRule(pers, vendor, product) {
    var rules = allRules(pers);
    for (var i = 0; i < rules.length; i++) {
      var r = rules[i].rule;
      if (hasPrefixFold(vendor, r.vendor) && hasPrefixFold(product, r.product_prefix)) { return rules[i]; }
    }
    return null;
  }

  // presetWarning is the finding validation will give a library of this
  // vendor and product set up for target app (validate.Presets): for
  // Proxmox Backup Server, a personality without VPD page 83h. "" when it
  // suits.
  function presetWarning(pers, app, vendor, product, libID) {
    if (app !== "pbs") { return ""; }
    var m = resolveRule(pers, vendor, product);
    if (!m || m.p.vpd83) { return ""; }
    var name = "Proxmox Backup Server";
    coerceArray(pers && pers.target_apps).forEach(function (a) { if (a && a.id === app && a.name) { name = String(a.name); } });
    return "library " + coerceNumber(libID) + " is set up for " + name + ", but it finds changers by udev's ID_SCSI_SERIAL, which comes from VPD page 83h, " +
      "and the " + String(m.p.name || "") + " personality (" + String(m.p.init_fn || "") + ", selected at " + String(m.rule.source || "") + ") has no such page; " +
      "use a model that has it, such as IBM 03584 or Quantum Scalar";
  }

  // wizardDefaultHome is the home a blank "Home directory" gets: the
  // stage's mhvtl.conf when it has one, else the file on disk, as the
  // helper reads them (default_home_effective); default_home from a daemon
  // that does not report it. "" when mhvtl.conf cannot be read.
  function wizardDefaultHome(config, stageData) {
    if (stageData && stageData.default_home_effective) { return String(stageData.default_home_effective); }
    if (config && config.system && config.system.file_error) { return ""; }
    if (config && config.default_home_effective) { return String(config.default_home_effective); }
    return config && config.default_home ? String(config.default_home) : "";
  }

  // wizardHomeHint is the hint under the wizard's "Home directory": the
  // home a blank one gets (wizardDefaultHome) or, when that is unknown
  // because mhvtl.conf cannot be read, the read error.
  function wizardHomeHint(config, stageData) {
    var home = wizardDefaultHome(config, stageData);
    var err = config && config.system && config.system.file_error;
    var what = home || (err ? "unknown (mhvtl.conf: " + String(err) + ")" : "unknown");
    return "Blank: the default home, " + what + ". Another must be a new, empty directory.";
  }

  // modelPresets are the models the wizard offers to fill in: each rule
  // that names both a vendor and a product, in rule order.
  function modelPresets(pers) {
    return allRules(pers).filter(function (x) { return x.rule.vendor && x.rule.product_prefix; }).map(function (x) {
      return { vendor: String(x.rule.vendor).toUpperCase(), product: String(x.rule.product_prefix), name: String(x.p.name || "") };
    });
  }

  // createLimits are the most storage slots, MAP slots and drives a new
  // library of personality p can have: its element windows
  // (personality.Model.Limits), the slots one create request adds, and
  // for drives also the IDs left after libID.
  function createLimits(p, libID) {
    var l = (p && p.limits) || {};
    var drives = Math.max(0, coerceNumber(l.drives));
    if (libID) { drives = Math.min(drives, Math.max(0, MAX_ID - coerceNumber(libID))); }
    return {
      slots: Math.min(Math.max(0, coerceNumber(l.slots)), MAX_NEW),
      maps: Math.min(Math.max(0, coerceNumber(l.maps)), MAX_NEW),
      drives: drives,
    };
  }

  // nextLibraryID is the first multiple of ten whose ID and the drives'
  // after it are free, as mhVTL's own device.conf numbers them; else the
  // first free run of that length; null when there is none.
  function nextLibraryID(used, drives) {
    var taken = {};
    coerceArray(used).forEach(function (id) { taken[coerceNumber(id)] = true; });
    drives = Math.max(0, coerceNumber(drives));
    function free(id) {
      if (id < 1 || id + drives > MAX_ID) { return false; }
      for (var i = id; i <= id + drives; i++) { if (taken[i]) { return false; } }
      return true;
    }
    for (var t = 10; t <= MAX_ID; t += 10) { if (free(t)) { return t; } }
    for (var id = 1; id <= MAX_ID; id++) { if (free(id)) { return id; } }
    return null;
  }

  // freeTargets are count targets on channel whose LUN 0 no device uses,
  // lowest first.
  function freeTargets(used, count, channel) {
    var taken = {};
    coerceArray(used).forEach(function (a) {
      if (a && coerceNumber(a.channel) === coerceNumber(channel) && coerceNumber(a.lun) === 0) { taken[coerceNumber(a.target)] = true; }
    });
    var out = [];
    for (var t = 0; out.length < count; t++) { if (!taken[t]) { out.push(t); } }
    return out;
  }

  // dropsPartialStage is whether a create sequence that failed after
  // staging sent of its parts drops the stage, on the daemon too: only a
  // stage the sequence made itself (fresh) and still current (stage, its
  // ID), which holds nothing but those parts.
  function dropsPartialStage(fresh, sent, stage) {
    return !!fresh && sent > 0 && !!stage;
  }

  // validateFiles are the stage's files POST /config/validate takes:
  // device.conf, and library_contents.<id> with the ID written as mhVTL
  // names the file (validContentsName in internal/api/config.go). The
  // validation refuses any other, such as a staged mhvtl.conf.
  function validateFiles(files) {
    var out = {};
    if (!files || typeof files !== "object") { return out; }
    Object.keys(files).forEach(function (name) {
      var m = /^library_contents\.([0-9]{1,5})$/.exec(name);
      if (name === "device.conf" ? files[name] != null : !!m && name === "library_contents." + Number(m[1])) {
        out[name] = files[name];
      }
    });
    return out;
  }

  // devices lists every library and drive of GET /config.
  // stagedDevices are the devices of the stage's device.conf (stageData is
  // its GET /config/stages answer): each Library or Drive header's ID and
  // address, with the stanza's serial and NAA. Only a staged device.conf is
  // read; one the stage leaves alone is GET /config's.
  function stagedDevices(stageData) {
    var conf = stageData && stageData.files && stageData.files["device.conf"];
    var out = [], cur = null;
    if (typeof conf !== "string") { return out; }
    conf.split("\n").forEach(function (line) {
      var h = /^(?:Library|Drive):\s*(\d+)\s+CHANNEL:\s*(\d+)\s+TARGET:\s*(\d+)\s+LUN:\s*(\d+)/.exec(line);
      if (h) {
        cur = { id: Number(h[1]), channel: Number(h[2]), target: Number(h[3]), lun: Number(h[4]), serial: "", naa: "" };
        out.push(cur);
        return;
      }
      var a = /^\s+(Unit serial number|NAA):\s*(.*?)\s*$/.exec(line);
      if (cur && a) { cur[a[1] === "NAA" ? "naa" : "serial"] = a[2]; }
    });
    return out;
  }

  // devices are config's devices, then those the stage's device.conf has:
  // what the wizard must not reuse. A device in both takes the stage's
  // address, serial and NAA, which an edit in the stage may have changed.
  function devices(config, stageData) {
    var out = [];
    coerceArray(config && config.libraries).forEach(function (l) {
      if (!l) { return; }
      out.push(l);
      coerceArray(l.drives).forEach(function (d) { if (d) { out.push(d); } });
    });
    coerceArray(config && config.standalone_drives).forEach(function (d) { if (d) { out.push(d); } });
    var staged = {};
    stagedDevices(stageData).forEach(function (d) { staged[d.id] = d; });
    out = out.map(function (d) {
      var s = staged[coerceNumber(d.id)];
      if (!s) { return d; }
      delete staged[s.id];
      return Object.assign({}, d, s);
    });
    stagedDevices(stageData).forEach(function (d) { if (staged[d.id]) { out.push(d); } });
    return out;
  }

  function usedIDs(config, stageData) {
    return devices(config, stageData).map(function (d) { return coerceNumber(d.id); });
  }

  function usedAddresses(config, stageData) {
    return devices(config, stageData).map(function (d) {
      return { channel: coerceNumber(d.channel), target: coerceNumber(d.target), lun: coerceNumber(d.lun) };
    });
  }

  function usedSerials(config, stageData) {
    return devices(config, stageData).map(function (d) { return String(d.serial || ""); }).filter(function (s) { return s !== ""; });
  }

  function usedNAAs(config, stageData) {
    return devices(config, stageData).map(function (d) { return String(d.naa || ""); }).filter(function (s) { return s !== ""; });
  }

  // wizardDefaults are the wizard's starting values: a free library ID,
  // and 20 storage slots, 4 MAP slots and 2 drives, within personality
  // p's limits.
  function wizardDefaults(config, p, stageData) {
    var lim = createLimits(p);
    var drives = Math.min(2, lim.drives);
    var id = nextLibraryID(usedIDs(config, stageData), drives);
    return { id: id, slots: Math.min(20, lim.slots), maps: Math.min(4, lim.maps), drives: Math.min(drives, createLimits(p, id).drives) };
  }

  function pad(n, width) {
    var s = String(n);
    while (s.length < width) { s = "0" + s; }
    return s;
  }

  // librarySerial and driveSerial are serials unique by ID and drive slot,
  // within the 10-character policy for IDs up to 1023 and 999 drives.
  function librarySerial(id) { return "MHV" + pad(coerceNumber(id), 4); }

  function driveSerial(libID, slot, count) {
    return librarySerial(libID) + pad(coerceNumber(slot), Math.max(2, String(coerceNumber(count)).length));
  }

  function dec2(n) { return pad(coerceNumber(n), 2); }

  // naaFor is the NAA mhVTL's generate_device_conf writes: the library ID,
  // then the device's channel, target and LUN, which no two devices share,
  // each printed "%02d", in decimal digits
  // (https://github.com/markh794/mhvtl/blob/852b78a7ae3add53ffdc418add5f14999762d788/etc/generate_device_conf.in#L86).
  function naaFor(libID, channel, target, lun) {
    return [dec2(libID), "22", "33", "44", "ab", dec2(channel), dec2(target), dec2(lun)].join(":");
  }

  // driveVendorFor is the vendor a drive product is sold under, for its
  // Vendor identification.
  function driveVendorFor(product) {
    var p = String(product || "");
    if (/^(ULT3580|ULTRIUM|0359)/.test(p)) { return "IBM"; }
    if (/^Ultrium /.test(p)) { return "HP"; }
    if (/^T(10000|9[89]40)/.test(p)) { return "STK"; }
    if (/^S?DLT/.test(p)) { return "QUANTUM"; }
    if (/^SDX-/.test(p)) { return "SONY"; }
    return "";
  }

  // wizardErrors checks the wizard's values w (id, vendor, product,
  // serial, home, slots, maps, drives, driveProduct, targets) against the
  // limits and what device.conf and the stage already use (taken: {ids,
  // serials, naas}).
  function wizardErrors(w, lim, taken) {
    var errs = [];
    var ids = {}, serials = {}, naas = {};
    coerceArray(taken && taken.ids).forEach(function (i) { ids[coerceNumber(i)] = true; });
    coerceArray(taken && taken.serials).forEach(function (s) { serials[String(s)] = true; });
    coerceArray(taken && taken.naas).forEach(function (s) { naas[String(s).toLowerCase()] = true; });
    var id = coerceNumber(w.id);
    if (!(Number.isInteger(id) && id >= 1 && id <= MAX_ID)) { errs.push("The library ID must be 1 to " + MAX_ID + "."); }
    if (!String(w.vendor || "").trim()) { errs.push("Vendor identification is required."); }
    if (!String(w.product || "").trim()) { errs.push("Product identification is required."); }
    var slots = coerceNumber(w.slots), maps = coerceNumber(w.maps), drives = coerceNumber(w.drives);
    var lim1 = Math.min(1, lim.slots);
    if (!(Number.isInteger(slots) && slots >= lim1 && slots <= lim.slots)) { errs.push("Storage slots must be " + lim1 + " to " + lim.slots + "."); }
    if (!(Number.isInteger(maps) && maps >= 0 && maps <= lim.maps)) { errs.push("MAP slots must be 0 to " + lim.maps + "."); }
    var drivesOK = Number.isInteger(drives) && drives >= 0 && drives <= lim.drives;
    if (!drivesOK) { errs.push("Drives must be 0 to " + lim.drives + "."); }
    var serial = String(w.serial || "").trim();
    if (!serial) {
      errs.push("The library serial is required.");
    } else if (serial.length > MAX_SERIAL) {
      errs.push("The library serial is longer than " + MAX_SERIAL + " characters.");
    }
    var home = String(w.home || "").trim();
    if (home && home.charAt(0) !== "/") { errs.push("The home directory must be an absolute path."); }
    if (errs.length) { return errs; }
    if (ids[id]) { errs.push("ID " + id + ", for the library, is taken."); }
    if (serials[serial]) { errs.push("Serial " + serial + ", for the library, is taken."); }
    if (drives > 0 && !w.driveProduct) { errs.push("Choose a drive model."); }
    if (drives > 0 && w.driveProduct && !String(w.driveVendor || driveVendorFor(w.driveProduct)).trim()) {
      errs.push("Drive vendor identification is required.");
    }
    var targets = coerceArray(w.targets);
    var libNAA = targets.length ? naaFor(id, 0, targets[0], 0) : "";
    if (libNAA && naas[libNAA]) { errs.push("NAA " + libNAA + ", for the library, is taken."); }
    for (var i = 1; i <= drives; i++) {
      if (ids[id + i]) { errs.push("ID " + (id + i) + ", for drive " + i + ", is taken."); }
      var ds = driveSerial(id, i, drives);
      if (serials[ds]) { errs.push("Serial " + ds + ", for drive " + i + ", is taken."); }
      var dn = i < targets.length ? naaFor(id, 0, targets[i], 0) : "";
      if (dn && naas[dn]) { errs.push("NAA " + dn + ", for drive " + i + ", is taken."); }
    }
    if (targets.length < 1 + drives) { errs.push("Not enough free SCSI targets on channel 0."); }
    return errs;
  }

  // wizardRequests are the write requests that stage the wizard's library
  // (w as wizardErrors takes it, without errors): the library, on the
  // first target, then each drive in slot order on the next ones, all on
  // channel 0 LUN 0. The caller adds the stage.
  function wizardRequests(w) {
    var id = coerceNumber(w.id), drives = coerceNumber(w.drives), targets = coerceArray(w.targets);
    var attrs = [
      { key: "Vendor identification", value: String(w.vendor).trim() },
      { key: "Product identification", value: String(w.product).trim() },
      { key: "Unit serial number", value: String(w.serial).trim() },
      { key: "NAA", value: naaFor(id, 0, targets[0], 0) },
    ];
    if (String(w.home || "").trim()) { attrs.push({ key: "Home directory", value: String(w.home).trim() }); }
    var reqs = [{ method: "POST", path: "/api/v1/config/libraries",
      body: { id: id, channel: 0, target: targets[0], lun: 0, slots: coerceNumber(w.slots), maps: coerceNumber(w.maps), attrs: attrs } }];
    for (var i = 1; i <= drives; i++) {
      reqs.push({ method: "POST", path: "/api/v1/config/libraries/" + id + "/drives", body: {
        id: id + i, channel: 0, target: targets[i], lun: 0, slot: i, attrs: [
          { key: "Vendor identification", value: String(w.driveVendor || driveVendorFor(w.driveProduct)) },
          { key: "Product identification", value: String(w.driveProduct) },
          { key: "Unit serial number", value: driveSerial(id, i, drives) },
          { key: "NAA", value: naaFor(id, 0, targets[i], 0) },
        ] } });
    }
    return reqs;
  }

  // SYSTEM_KEYS are the mhvtl.conf keys PATCH /config/system sets, with
  // the values mhVTL's etc/mhvtl.conf.in ships and what each takes
  // (apply's editableKeys).
  var SYSTEM_KEYS = [
    { key: "CAPACITY", shipped: "500", valid: function (v) { return /^[1-9][0-9]*$/.test(v) && Number(v) <= 4294967296; }, says: "a size in MiB, 1 to 4294967296" },
    { key: "VERBOSE", shipped: "1", valid: function (v) { return /^[0-3]$/.test(v); }, says: "0 to 3" },
    { key: "VTL_DEBUG", shipped: "0", valid: function (v) { return /^[01]$/.test(v); }, says: "0 or 1" },
    { key: "MHVTL_BACKEND", shipped: "mhvtl", valid: function (v) { return v === "mhvtl" || v === "tcmu"; }, says: "mhvtl or tcmu", choices: ["mhvtl", "tcmu"] },
  ];

  // systemFields are the settings form's fields from GET /config's system:
  // the file's value, or "" with the shipped one to show when it has none.
  function systemFields(system) {
    var vals = (system && system.values) || {};
    return SYSTEM_KEYS.map(function (k) {
      var set = Object.prototype.hasOwnProperty.call(vals, k.key);
      var f = { key: k.key, value: set ? String(vals[k.key]) : "", set: set, shipped: k.shipped };
      if (k.choices) { f.choices = k.choices; }
      return f;
    });
  }

  // buildSystemPatch is PATCH /config/system's values: each field whose
  // trimmed value changed, checked as the helper checks it. null when
  // nothing changes. A value cannot be removed.
  function buildSystemPatch(fields, form) {
    form = form || {};
    var out = {}, any = false;
    coerceArray(fields).forEach(function (f) {
      if (!f || !Object.prototype.hasOwnProperty.call(form, f.key)) { return; }
      var v = String(form[f.key] == null ? "" : form[f.key]).trim();
      if (v === f.value) { return; }
      var k = SYSTEM_KEYS.filter(function (x) { return x.key === f.key; })[0];
      if (v === "") { throw new RangeError(f.key + " cannot be removed here; give it a value"); }
      if (!k.valid(v)) { throw new RangeError(f.key + " must be " + k.says); }
      out[f.key] = v;
      any = true;
    });
    return any ? out : null;
  }

  // kernelChNote explains the kernel ch driver's reference leak when this
  // host shows it (GET /api/v1/system kernel_ch), or returns "".
  function kernelChNote(ch) {
    // Without mhvtl.ko (the TCMU backend) mhVTL never removes a device.
    if (!ch || ch.kernel_fixed || ch.mhvtl_module_refcount == null) { return ""; }
    var libs = coerceArray(ch.changers).map(function (c) {
      return c.library ? "library " + coerceNumber(c.library) + "'s changer" : "the changer at " + String(c.hctl);
    });
    var refs = ch.mhvtl_module_refcount != null ? coerceNumber(ch.mhvtl_module_refcount) : null;
    var msg = "";
    if (ch.leaked) {
      msg = "⚠ mhvtl.ko holds " + refs + " references with no mhVTL device left, which is what the kernel ch driver's leak looks like: unless an application still holds a /dev/sg* open, only a reboot releases them.";
    }
    var where = libs.length ? "is bound to " + libs.join(", ")
      : ch.ch_loaded ? "is loaded and binds to every changer mhVTL adds" : "";
    if (where) {
      msg += (msg ? " " : "⚠ ") + "The kernel ch driver " + where +
        ", and this kernel is not known to have the fix for its reference leak (Linux 7.3-rc7): each time ch attaches to a changer it keeps a reference to every drive the changer reports, so drives mhVTL removes stay allocated until a reboot. Blacklist ch in /etc/modprobe.d; mhVTL's changers work through /dev/sg* without it.";
    }
    return msg;
  }

  // fmtUptime formats a unit's uptime in microseconds (GET /api/v1/service
  // uptime_us) to its two largest units, or "" when there is none.
  function fmtUptime(us) {
    var s = Math.floor(coerceNumber(us) / 1e6);
    if (s <= 0) { return ""; }
    var d = Math.floor(s / 86400), h = Math.floor(s % 86400 / 3600), m = Math.floor(s % 3600 / 60);
    if (d) { return d + " d" + (h ? " " + h + " h" : ""); }
    if (h) { return h + " h" + (m ? " " + m + " min" : ""); }
    if (m) { return m + " min"; }
    return s + " s";
  }

  // unitRow is a row of the Service table for a unit of GET
  // /api/v1/service: its state as systemd reports it, with the badge class
  // that colours it. A unit systemd does not know is "not installed".
  function unitRow(key, name, u) {
    if (!u) { return { key: key, name: name, state: "unknown", cls: "", pid: "", uptime: "", notes: [] }; }
    var active = String(u.active_state || ""), sub = String(u.sub_state || "");
    var state = u.load_state === "not-found" ? "not installed"
      : active + (sub && sub !== active ? " (" + sub + ")" : "");
    var cls = active === "active" ? "st-active"
      : active === "failed" ? "st-failed"
      : /^(activating|deactivating|reloading)$/.test(active) ? "st-transition" : "";
    return {
      key: key, name: name, state: state, cls: cls,
      pid: coerceNumber(u.main_pid) > 0 ? String(coerceNumber(u.main_pid)) : "",
      uptime: fmtUptime(u.uptime_us), notes: [],
    };
  }

  // serviceRows is the Service table of the System panel for GET
  // /api/v1/service: mhvtl.target, its support units, each library with
  // how many of its drives are active, PERSIST and the ch leak exposure,
  // then the standalone drives. Without a service manager (no apply
  // helper) the units are unknown and only the libraries are listed.
  function serviceRows(svc) {
    svc = svc || {};
    var rows = [];
    if (svc.manager === "systemd") {
      rows.push(unitRow("svc-target", "mhvtl.target", svc.target));
      coerceArray(svc.support).forEach(function (u) {
        rows.push(unitRow("svc-" + String(u.name), String(u.name).replace(/\.service$/, ""), u));
      });
    }
    coerceArray(svc.libraries).forEach(function (l) {
      var id = coerceNumber(l.id);
      var r = unitRow("svc-lib-" + id, "library " + id, l.unit);
      var drives = coerceArray(l.drives);
      if (svc.manager === "systemd") {
        var up = drives.filter(function (d) { return d.unit && d.unit.active_state === "active"; }).length;
        r.notes.push("drives " + up + "/" + drives.length + " active");
      } else {
        r.notes.push(drives.length + (drives.length === 1 ? " drive" : " drives"));
      }
      if (l.persist) { r.notes.push("PERSIST"); }
      if (l.ch_exposed) { r.notes.push("ch exposed"); }
      rows.push(r);
    });
    coerceArray(svc.standalone_drives).forEach(function (d) {
      var id = coerceNumber(d.id);
      var r = unitRow("svc-drive-" + id, "drive " + id, d.unit);
      r.notes.push("standalone");
      rows.push(r);
    });
    return rows;
  }

  // serviceBackendText is the backend line under the Service table: the
  // backend mhvtl.conf configures, what the kernel has loaded, and the
  // message queue.
  function serviceBackendText(svc) {
    var b = (svc && svc.backend) || {}, km = b.kernel_module || {};
    var loaded = [];
    if (km.loaded) {
      loaded.push("mhvtl.ko" + (km.refcount != null ? " (" + coerceNumber(km.refcount) + " refs)" : ""));
    }
    if (b.tcmu && b.tcmu.target_core_user) { loaded.push("target_core_user"); }
    return "Backend " + String(b.configured || "mhvtl") + "; loaded: " +
      (loaded.length ? loaded.join(", ") : "none") +
      "; queue " + (svc && svc.queue && svc.queue.exists ? "present" : "absent");
  }

  var SERVICE_ACTIONS = { start: "Start", stop: "Stop", restart: "Restart" };

  // unitDown is whether a unit of GET /api/v1/service is inactive or
  // failed: what systemctl start would start.
  function unitDown(u) {
    var a = u ? String(u.active_state || "") : "";
    return a === "inactive" || a === "failed";
  }
  function unitBusy(u) {
    return !!u && /^(activating|deactivating|reloading)$/.test(String(u.active_state || ""));
  }

  // serviceLibrary is library id of GET /api/v1/service, or null.
  function serviceLibrary(svc, id) {
    var found = null;
    coerceArray(svc && svc.libraries).forEach(function (l) {
      if (coerceNumber(l.id) === coerceNumber(id)) { found = l; }
    });
    return found;
  }

  // serviceActionAllowed says whether the Service table offers action
  // ("start", "stop", "restart") on scope ("target", or a library id), as
  // {ok, reason, suggest}. Service actions are configuration writes: they
  // need capabilities.writes "ok" and the units from the apply helper. A
  // start follows D6 (mhvtl-control#14): never of a running library, and
  // one running with drives down suggests a restart, since a drive started
  // alone stays out of its library until the library starts.
  function serviceActionAllowed(caps, svc, scope, action) {
    var no = function (reason, suggest) { return { ok: false, reason: reason, suggest: suggest || "" }; };
    if (!Object.prototype.hasOwnProperty.call(SERVICE_ACTIONS, action)) { return no("Unknown action"); }
    if (!writesEditable(caps)) {
      return no("Service actions are configuration writes: " + (caps && caps.writes ? "writes are " + String(caps.writes) : "capabilities not known"));
    }
    if (!svc || svc.manager !== "systemd") { return no("Unit states need the apply helper"); }
    var libs = coerceArray(svc.libraries);
    var downDrives = function (l) {
      return coerceArray(l.drives).filter(function (d) { return unitDown(d.unit); }).map(function (d) { return coerceNumber(d.id); });
    };
    if (scope === "target") {
      var units = [svc.target];
      libs.forEach(function (l) {
        units.push(l.unit);
        coerceArray(l.drives).forEach(function (d) { units.push(d.unit); });
      });
      coerceArray(svc.standalone_drives).forEach(function (d) { units.push(d.unit); });
      if (units.some(unitBusy)) { return no("A unit is starting or stopping"); }
      if (action === "start") {
        for (var i = 0; i < libs.length; i++) {
          if (!unitDown(libs[i].unit) && downDrives(libs[i]).length) {
            return no("Library " + coerceNumber(libs[i].id) + " runs with drives " + downDrives(libs[i]).join(", ") + " down: restart it", "restart");
          }
        }
        if (!units.some(unitDown)) { return no("Everything already runs"); }
      }
      if (action === "stop" && units.every(unitDown)) { return no("Everything is already stopped"); }
      return { ok: true, reason: "", suggest: "" };
    }
    var lib = serviceLibrary(svc, scope);
    if (!lib) { return no("Library " + String(scope) + " is not in device.conf"); }
    var id = coerceNumber(lib.id);
    if (unitBusy(lib.unit) || coerceArray(lib.drives).some(function (d) { return unitBusy(d.unit); })) {
      return no("Library " + id + " is starting or stopping");
    }
    var down = downDrives(lib);
    if (action === "start") {
      if (!unitDown(lib.unit)) {
        return down.length
          ? no("Library " + id + " runs with drives " + down.join(", ") + " down: restart it, which brings them back with it", "restart")
          : no("Library " + id + " already runs");
      }
      return { ok: true, reason: "", suggest: "" };
    }
    if (action === "stop" && unitDown(lib.unit) && down.length === coerceArray(lib.drives).length) {
      return no("Library " + id + " is already stopped");
    }
    return { ok: true, reason: "", suggest: "" };
  }

  // servicePath is the POST route of action on scope ("target" or a
  // library id). It builds only /api/v1/service/... paths: it throws on an
  // action other than restart, stop and start, or a scope that is neither.
  function servicePath(scope, action) {
    if (!Object.prototype.hasOwnProperty.call(SERVICE_ACTIONS, action)) {
      throw new Error("unknown service action " + String(action));
    }
    if (scope === "target") { return "/api/v1/service/" + action; }
    if (!Number.isSafeInteger(scope) || scope < 0) {
      throw new Error("bad service scope " + String(scope));
    }
    return "/api/v1/service/libraries/" + scope + "/" + action;
  }

  // serviceConfirmText is the confirmation of a service action from its
  // dry run res (POST /service/... with dry_run): {ok, title, text,
  // okLabel}. A refused dry run gives ok false and the reason, with what to
  // do instead; drive_loaded is not a refusal here, the force dialog
  // offers it. scope is "target" or a library id; svc is GET /service, for
  // each library's PERSIST.
  function serviceConfirmText(action, scope, res, svc) {
    res = res || {};
    var verb = SERVICE_ACTIONS[action] || String(action);
    var what = scope === "target" ? "mhvtl.target" : "library " + coerceNumber(scope);
    var title = verb + " " + what;
    var code = res.error && res.error.code ? String(res.error.code) : "";
    var msg = res.error && res.error.message ? String(res.error.message) : "";
    if (code && code !== "drive_loaded") {
      var hint = code === "budget" ? " Act on the libraries one at a time."
        : code === "use_restart" ? " Use Restart instead."
        : code === "unit" ? " The units changed: try again."
        : "";
      var reason = msg || code;
      if (hint && !/[.!?]$/.test(reason)) { reason += "."; }
      return { ok: false, title: title, text: reason + hint, okLabel: "" };
    }
    var plan = res.plan || {};
    var units = coerceArray(plan.units).map(String);
    var parts = [];
    var n = units.length + (units.length === 1 ? " unit" : " units");
    parts.push(action === "start" ? n + " start." : action === "stop" ? n + " stop." : n + " stop and start.");
    if (code === "drive_loaded") {
      parts.push(msg + ". Each cartridge goes back to its slot first.");
    }
    var ids = [];
    units.forEach(function (u) {
      var m = /^vtllibrary@(\d+)\.service$/.exec(u);
      if (m) { ids.push(Number(m[1])); }
    });
    if (action !== "start") {
      ids.forEach(function (id) {
        var l = serviceLibrary(svc, id);
        parts.push(l && l.persist
          ? "PERSIST on: the placement library " + id + " saves at its stop is written to library_contents." + id + "."
          : "PERSIST off: the current placement is written to library_contents." + id + " first.");
      });
    }
    if (action !== "stop") {
      coerceArray(plan.offline_libraries).forEach(function (id) {
        parts.push("Library " + coerceNumber(id) + " is offline to hosts until all its units run.");
      });
    }
    if (action === "stop") {
      parts.push(scope === "target"
        ? "Stop leaves mhVTL down until started; it starts again at boot. The kernel modules stay loaded."
        : "Stop leaves the library down until started; it starts again at boot.");
    }
    coerceArray(res.warnings).forEach(function (w) { parts.push(String(w)); });
    return { ok: true, title: title, text: parts.join(" "), okLabel: verb };
  }

  // logsHint points at a failed unit's logs when the answer has no journal
  // lines for it: the node answers them only for vtllibrary@, vtltape@ and
  // mhvtl-media.service, never for a unit whose output may quote
  // fabrics.conf. "" without a unit, or when there are lines.
  function logsHint(res) {
    if (!res || !res.failed_unit || res.journal_tail) { return ""; }
    return "See journalctl -u " + String(res.failed_unit) + " and the audit log /var/lib/mhvtl-control-apply/audit.jsonl on the node.";
  }

  // serviceResultText is how the Service table shows a service action's
  // answer, or the error of a failed call (its body): {tone, text, tail},
  // tail being the failed unit's journal when the node answers it; else the
  // text points at the logs (logsHint).
  function serviceResultText(res) {
    res = res || {};
    var code = res.error && res.error.code ? String(res.error.code) : "";
    var msg = res.error && res.error.message ? String(res.error.message) : "";
    var what = (SERVICE_ACTIONS[res.action] || "Action") + " of " + (res.target ? "mhvtl.target" : "library " + coerceNumber(res.library));
    var tail = res.journal_tail ? String(res.journal_tail) : "";
    var hint = logsHint(res);
    if (hint) { msg = msg ? msg + (/[.!?]$/.test(msg) ? " " : ". ") + hint : hint; }
    var failed = res.failed_unit ? " " + String(res.failed_unit) + " did not start." : "";
    switch (String(res.result || "")) {
      case "applied":
        var extra = coerceArray(res.warnings).concat(coerceArray(res.placement_drift)).map(String);
        coerceArray(res.forced_unloads).forEach(function (f) {
          extra.push(String(f.barcode || "a cartridge") + " went back from drive " + coerceNumber(f.drive) + " to slot " + coerceNumber(f.source_slot));
        });
        return { tone: extra.length ? "warn" : "ok", text: what + " done." + (extra.length ? " " + extra.join("; ") : ""), tail: "" };
      case "rolled_back":
        if (code === "fabrics_recovery_required") {
          // The unwind left mhvtl.target stopped rather than have
          // mhvtl-fabrics adopt a target it does not own: not as it was.
          return { tone: "error", text: what + " failed and was rolled back; mhvtl.target was left stopped." + failed + (msg ? " " + msg : ""), tail: tail };
        }
        return { tone: "error", text: what + " failed and was rolled back: the units are back as they were." + failed + (msg ? " " + msg : ""), tail: tail };
      case "recovered":
        return { tone: "warn", text: "The helper first recovered an earlier action that had died and did nothing else: " + (msg || "try again") + ".", tail: "" };
      case "error":
        return { tone: "error", text: what + " failed." + failed + (msg ? " " + msg : ""), tail: tail };
    }
    return { tone: "error", text: what + " failed: " + (msg || code || "no answer"), tail: tail };
  }

  // encryptionBadge is the drive card's encryption badge for a drive of GET
  // /api/v1/libraries ({cls, text, title}), or null: a drive whose
  // personality cannot encrypt ("none") or that reports nothing gets none.
  function encryptionBadge(d) {
    var kind = d ? d.encryption : "";
    if (kind === "simulated") {
      return {
        cls: "badge enc simulated", text: "encryption simulated",
        title: d.encryption_legacy
          ? "This mhVTL predates AES-GCM (markh794/mhvtl#328): any encryption is simulated, with the key stored in the clear in each block header"
          : "Simulated encryption: the key is stored in the clear in each block header, so the data is not protected",
      };
    }
    if (kind === "aes-gcm") {
      return {
        cls: "badge enc", text: "encryption aes-gcm",
        title: "AES-256-GCM drive encryption, used when the backup application sets a key (mhVTL built without OpenSSL offers none)",
      };
    }
    if (kind === "unknown") {
      return {
        cls: "badge", text: "encryption unknown",
        title: "vtltape could not be found or read, so whether it has AES-GCM encryption is unknown",
      };
    }
    return null;
  }

  /* ---- view state across re-renders (#77) ------------------------------ *
   * Panels are rebuilt from scratch, each control bound to the data it was
   * drawn from. These keep what the operator was doing across a rebuild:
   * elements carry a data-view-key, captureView reads their scroll offsets,
   * <details> state and the focused key before the panel is cleared, and
   * restoreView puts them back on the rebuilt elements with the same keys.
   * They only touch the element interface below, so tests pass plain
   * objects.                                                               */

  // stableJSON is JSON.stringify with object keys sorted, so two payloads
  // that differ only in key order give the same string.
  function stableJSON(v) {
    if (v === null || typeof v !== "object") {
      return v === undefined ? "null" : JSON.stringify(v);
    }
    if (Array.isArray(v)) { return "[" + v.map(stableJSON).join(",") + "]"; }
    return "{" + Object.keys(v).sort().filter(function (k) { return v[k] !== undefined; }).map(function (k) {
      return JSON.stringify(k) + ":" + stableJSON(v[k]);
    }).join(",") + "}";
  }

  // viewSignature identifies what a panel was drawn from: its payload and
  // the other state the render reads (extras). Equal signatures draw the
  // same panel, so a refresh can skip the rebuild.
  function viewSignature(payload, extras) {
    return stableJSON([payload, extras === undefined ? null : extras]);
  }

  function keyedElements(root) {
    return root && root.querySelectorAll ? Array.prototype.slice.call(root.querySelectorAll("[data-view-key]")) : [];
  }

  // captureView records, for every keyed element under root, its scroll
  // offsets and (for <details>) whether it is open, and the key of active
  // (document.activeElement) when it is a keyed element inside root.
  function captureView(root, active) {
    var saved = { scroll: {}, open: {}, focus: null };
    keyedElements(root).forEach(function (el) {
      var key = el.getAttribute("data-view-key");
      if (el.scrollTop || el.scrollLeft) { saved.scroll[key] = { top: el.scrollTop || 0, left: el.scrollLeft || 0 }; }
      if (String(el.tagName).toUpperCase() === "DETAILS") { saved.open[key] = !!el.open; }
    });
    if (active && active !== root && root && root.contains && root.contains(active) && active.getAttribute) {
      saved.focus = active.getAttribute("data-view-key");
    }
    return saved;
  }

  // restoreView applies saved to the keyed elements of the rebuilt root.
  // Keys that are gone (the data changed) are skipped; focus moves only when
  // it was inside root before the rebuild.
  function restoreView(root, saved) {
    if (!saved) { return; }
    var focused = false;
    keyedElements(root).forEach(function (el) {
      var key = el.getAttribute("data-view-key");
      if (Object.prototype.hasOwnProperty.call(saved.open, key)) { el.open = saved.open[key]; }
      var s = saved.scroll[key];
      if (s) { el.scrollTop = s.top; el.scrollLeft = s.left; }
      if (!focused && saved.focus && key === saved.focus && el.focus) {
        el.focus({ preventScroll: true });
        focused = true;
      }
    });
  }

  /* ---- auto-refresh (#76) ---------------------------------------------- */
  // POLL_SECONDS is the poll loop's tick. System and libraries are read on
  // every tick, media, disks and transports on every third (disks probes
  // block devices), and the configuration, whose findings POST a
  // validation, on every sixth.
  var POLL_SECONDS = 10;

  // pollPanels returns the panels due on tick n (1, 2, …).
  function pollPanels(n) {
    n = coerceNumber(n);
    var p = ["system", "libraries"];
    if (n % 3 === 0) { p.push("media", "disks", "transports"); }
    if (n % 6 === 0) { p.push("config"); }
    return p;
  }

  // autoRefreshText is the indicator next to Refresh: on, with the time of
  // the last background refresh (a Date) when there was one, or paused.
  function autoRefreshText(on, last) {
    if (!on) { return "Auto-refresh paused"; }
    if (!last) { return "Auto-refresh every " + POLL_SECONDS + " s"; }
    return "Auto-refreshed " + last.toLocaleTimeString();
  }

  // transportDeviceText names the device.conf device of a TCMU backstore
  // (GET /api/v1/transports backstores[].device).
  function transportDeviceText(d) {
    if (!d) { return ""; }
    if (d.kind === "library") { return "Library " + coerceNumber(d.id); }
    return "Drive " + coerceNumber(d.id) +
      (d.library_id != null ? " (library " + coerceNumber(d.library_id) + ")" : " (standalone)");
  }

  // transportSessionText summarizes an ACL's iSCSI session: "not reported"
  // when the fabric reports no sessions (reported false: only iSCSI ACLs
  // have the info attribute), "none", or its state and the addresses it
  // connects from.
  function transportSessionText(s, reported) {
    if (!s && reported === false) { return "not reported"; }
    if (!s) { return "none"; }
    // The kernel prints TARG_SESS_STATE_<X>, and TARG_SESS_FREE for a
    // session being freed (iscsi_target_configfs.c lio_target_nacl_info_show).
    var state = String(s.state || "").replace(/^TARG_SESS_(STATE_)?/, "").replace(/_/g, " ").toLowerCase();
    var addrs = coerceArray(s.connections).map(function (c) { return String(c.address || ""); })
      .filter(function (a) { return a; });
    return (state || "session") + (addrs.length ? " from " + addrs.join(", ") : "");
  }

  // transportsUnsupportedText is the Transport Map's content when GET
  // /api/v1/transports failed because the node predates it (404), or ""
  // for any other failure, which stays an error.
  function transportsUnsupportedText(err) {
    return err && err.status === 404
      ? "This node does not report transports (mhvtl-control older than this version)" : "";
  }

  // transportView flattens GET /api/v1/transports for the Transport Map:
  // one entry per TPG with its LUNs resolved to their backstore and device,
  // and the TCMU backstores no LUN exports.
  function transportView(m) {
    m = m || {};
    var bsKey = function (hba, name) { return String(hba || "") + "/" + String(name || ""); };
    var byKey = {};
    coerceArray(m.backstores).forEach(function (b) { byKey[bsKey(b.hba, b.name)] = b; });
    var linked = {};
    var tpgs = [];
    coerceArray(m.fabrics).forEach(function (f) {
      coerceArray(f.targets).forEach(function (t) {
        coerceArray(t.tpgs).forEach(function (g) {
          // A LUN whose number the map cannot carry exactly is listed by
          // name only; its backstore is still on a LUN.
          coerceArray(g.hidden_luns).forEach(function (h) {
            if (h && h.backstore) { linked[bsKey(h.hba, h.backstore)] = true; }
          });
          var luns = coerceArray(g.luns).map(function (l) {
            var key = bsKey(l.hba, l.backstore);
            var b = byKey[key];
            linked[key] = true;
            return {
              lun: coerceNumber(l.lun),
              backstore: l.backstore ? String(l.backstore) : "",
              device: b ? transportDeviceText(b.device) : "",
              enabled: b && b.enabled != null ? !!b.enabled : null,
            };
          });
          var acls = coerceArray(g.acls).map(function (a) {
            return {
              initiator: String(a.initiator || ""),
              luns: coerceArray(a.mapped_luns).map(function (ml) {
                var n = coerceNumber(ml.lun);
                // No tpg_lun: the mapped LUN has no link yet (an apply in
                // progress, or one that failed), so it maps to nothing.
                var to = ml.tpg_lun != null ? "→" + coerceNumber(ml.tpg_lun) : " (unlinked)";
                if (to === "→" + n) { to = ""; }
                return String(n) + to + (ml.write_protect ? " (ro)" : "");
              }),
              session: transportSessionText(a.session, !!(a.session || a.session_reported)),
              // Only a logged-in session is active: the kernel also prints
              // TARG_SESS_FREE, TARG_SESS_STATE_ACTIVE (login in progress),
              // _FAILED and _IN_CONTINUE (iscsi_target_configfs.c
              // lio_target_nacl_info_show,
              // https://github.com/torvalds/linux/blob/master/drivers/target/iscsi/iscsi_target_configfs.c).
              active: !!a.session && a.session.state === "TARG_SESS_STATE_LOGGED_IN",
            };
          });
          tpgs.push({
            key: String(f.name) + "/" + String(t.wwn) + "/" + coerceNumber(g.tag),
            fabric: String(f.name || ""),
            transport: String(f.transport || ""),
            wwn: String(t.wwn || ""),
            tag: coerceNumber(g.tag),
            enabled: g.enabled != null ? !!g.enabled : null,
            portals: coerceArray(g.portals).map(String),
            luns: luns,
            hidden: coerceArray(g.hidden_luns).map(function (h) { return String(h && h.name || ""); }),
            acls: acls,
            dynamic: coerceArray(g.dynamic_sessions).map(String),
          });
        });
      });
    });
    var unexported = coerceArray(m.backstores).filter(function (b) {
      return !linked[bsKey(b.hba, b.name)];
    }).map(function (b) {
      var dev = transportDeviceText(b.device);
      return String(b.name) + (dev ? " (" + dev + ")" : "");
    });
    return { tpgs: tpgs, unexported: unexported };
  }

  // fcPortsView reads GET /api/v1/transports/fabrics/status (st, mhvtl-fabrics
  // status run by the apply helper) for the Transport Map's FC ports,
  // read-only. m is GET /transports: when st is not available, the reason
  // is shown only if configfs has an FC target, so a host without FC gets
  // no line about it. show is false when there is nothing to draw.
  function fcPortsView(st, m) {
    st = st || {};
    var fcInMap = coerceArray(m && m.fabrics).some(function (f) {
      return f && f.transport === "fc" && coerceArray(f.targets).length > 0;
    });
    if (!st.available) {
      var reason = st.reason ? String(st.reason) : "";
      return { show: fcInMap && reason !== "", reason: reason, ports: [], stale: [], warnings: [] };
    }
    var txt = function (v) { return v == null || v === "" ? "" : String(v); };
    var ports = coerceArray(st.ports).map(function (p) {
      var link = txt(p.link_state);
      var speed = txt(p.speed);
      return {
        key: "fc/" + txt(p.wwpn),
        wwpn: txt(p.wwpn),
        driver: txt(p.driver) || "no driver",
        host: txt(p.host),
        link: link ? link + (speed && speed !== "unknown" ? " · " + speed : "") : "unknown",
        linkUp: link === "Online",
        present: !!p.present,
        enabled: p.present ? !!p.enabled : null,
        degraded: !!p.degraded_reason,
        reason: txt(p.degraded_reason),
        experimental: !!p.experimental,
        fcTape: p.fc_tape === true,
        fence: txt(p.fence_stuck),
        luns: coerceArray(p.luns).filter(function (l) { return l && l.mapped; }).length,
        plannedLuns: coerceArray(p.luns).length,
        acls: coerceArray(p.acls).map(function (a) {
          var notes = [];
          if (!a.configured) { notes.push("dropped" + (a.acl_retained ? ", kept: " + String(a.acl_retained) : "")); }
          if (a.configured && !a.present) { notes.push("not created yet"); }
          if (a.fence_stuck) { notes.push("fence stuck at " + String(a.fence_stuck)); }
          var mapped = a.mapped_lun_count != null ? coerceNumber(a.mapped_lun_count) : coerceArray(a.mapped_luns).length;
          var planned = a.planned_lun_count != null ? coerceNumber(a.planned_lun_count) : coerceArray(a.planned_luns).length;
          return {
            name: txt(a.name),
            login: a.logged_in == null ? "unknown" : a.logged_in ? "logged in" : "not logged in",
            active: a.logged_in === true,
            luns: mapped === planned ? String(mapped) : mapped + " of " + planned,
            note: notes.join("; "),
          };
        }),
      };
    });
    var stale = coerceArray(st.fc_stale).map(function (x) { return txt(x && x.fabric) + "/" + txt(x && x.wwpn); });
    return { show: ports.length > 0 || stale.length > 0, reason: "", ports: ports, stale: stale,
      warnings: coerceArray(st.warnings).map(String) };
  }

  /* ---- iSCSI export (fabrics.conf, /api/v1/transports/iscsi) ----------- *
   * CHAP secrets live only in the dialog's password inputs: the request
   * bodies carry them, nothing derived here (rows, outcome text) does.     */

  // iscsiList splits a textarea into its non-empty trimmed lines.
  function iscsiList(text) {
    return String(text == null ? "" : text).split(/\r?\n/).map(function (l) { return l.trim(); })
      .filter(function (l) { return l !== ""; });
  }

  function sameList(a, b) {
    a = coerceArray(a); b = coerceArray(b);
    return a.length === b.length && a.every(function (x, i) { return String(x) === String(b[i]); });
  }

  // buildISCSISettingsBody is the PATCH /transports/iscsi body for form
  // {portals (one per line), base_name}: only the fields that differ from
  // cur (GET /iscsi/config's iscsi), which the API leaves unchanged when
  // omitted. Without cur both are sent.
  function buildISCSISettingsBody(cur, form, dryRun) {
    form = form || {};
    var body = {};
    var portals = iscsiList(form.portals);
    var base = String(form.base_name == null ? "" : form.base_name).trim();
    if (!cur || !sameList(portals, cur.portals)) { body.portals = portals; }
    if (!cur || base !== String(cur.base_name || "")) { body.base_name = base; }
    body.dry_run = !!dryRun;
    return body;
  }

  // chapPart reads one CHAP pair of the form: null when both are empty
  // (unchanged), {creds} when both are set, or {error} for half a pair.
  function chapPart(name, secret, label) {
    name = String(name == null ? "" : name).trim();
    secret = String(secret == null ? "" : secret);
    if (name === "" && secret === "") { return null; }
    if (name === "" || secret === "") {
      return { error: label + " needs both a name and a secret; leave both empty to keep it as it is." };
    }
    return { creds: { name: name, secret: secret } };
  }

  // buildISCSIBindBody is the POST /transports/iscsi/bind body exporting
  // device.conf device id (a Library or a standalone Drive) from form
  // {initiators (one per line), target_name, chap_name, chap_secret,
  // mutual_name, mutual_secret, clear_chap, clear_mutual_chap}. existing is
  // the device's fabrics.conf target (iscsiRows' target), or null for a new
  // export. Omitted fields stay unchanged: empty CHAP fields keep the CHAP
  // as it is, the initiators are sent when listed, and the target name when
  // it differs from the record's. Emptying an existing list is refused here:
  // a record without an initiator exports nothing (fabrics.conf(5)), and
  // the API refuses an empty list.
  // Returns {body} or {error, field}, field naming the request field.
  function buildISCSIBindBody(id, form, existing, dryRun) {
    form = form || {};
    var n = Number(id);
    if (!Number.isInteger(n) || n <= 0) { return { error: "No device to export.", field: "library" }; }
    var body = { library: n };
    var inits = iscsiList(form.initiators);
    if (inits.length) {
      body.initiators = inits;
    } else if (existing && coerceArray(existing.initiators).length) {
      return { error: "List at least one initiator: a record without one exports nothing. To stop exporting the device, use Stop exporting.", field: "initiators" };
    }
    var name = String(form.target_name == null ? "" : form.target_name).trim();
    if (name !== (existing ? String(existing.target_name || "") : "")) { body.target_name = name; }
    var pairs = [
      ["chap", "clear_chap", form.chap_name, form.chap_secret, form.clear_chap, "CHAP"],
      ["mutual_chap", "clear_mutual_chap", form.mutual_name, form.mutual_secret, form.clear_mutual_chap, "Mutual CHAP"],
    ];
    for (var i = 0; i < pairs.length; i++) {
      var p = pairs[i];
      if (p[4]) {
        body[p[1]] = true;
        continue;
      }
      var c = chapPart(p[2], p[3], p[5]);
      if (c && c.error) { return { error: c.error, field: p[0] }; }
      if (c) { body[p[0]] = c.creds; }
    }
    body.dry_run = !!dryRun;
    return { body: body };
  }

  // buildISCSIUnbindBody is the POST /transports/iscsi/unbind body.
  function buildISCSIUnbindBody(id, dryRun) {
    return { library: coerceNumber(id), dry_run: !!dryRun };
  }

  // iscsiApplyBody is the apply of a previewed change: the very body that
  // was previewed, with dry_run false and base_sha256 the sha256 the
  // preview answered, so the daemon refuses it (409) if fabrics.conf
  // changed in between. It is never rebuilt from the form.
  function iscsiApplyBody(previewed, sha) {
    var body = {};
    Object.keys(previewed || {}).forEach(function (k) { body[k] = previewed[k]; });
    body.dry_run = false;
    body.base_sha256 = String(sha == null ? "" : sha);
    return body;
  }

  // chapText is a target's CHAP state for display: on with the user name,
  // or off. A secret is never part of it.
  function chapText(on, name, label) {
    if (!on) { return label + ": off"; }
    return label + ": on" + (name ? " (" + String(name) + ")" : "");
  }

  // iscsiRows lists one row per device.conf library and standalone drive
  // (config: GET /config), with its iSCSI export from fabrics.conf (cfg: GET
  // /transports/iscsi/config) and whether configfs shows the target (m: GET
  // /transports; null when not read; only its fabrics of transport "iscsi",
  // as a loopback or FC target may have the same name), then the
  // fabrics.conf targets whose device is not in device.conf. Rows carry no
  // secret.
  function iscsiRows(config, cfg, m) {
    var byDev = {};
    coerceArray(cfg && cfg.targets).forEach(function (t) {
      if (!t) { return; }
      var id = t.device ? coerceNumber(t.device.id) : coerceNumber(t.id);
      byDev[id] = t;
    });
    var live = null;
    if (m) {
      live = {};
      coerceArray(m.fabrics).forEach(function (f) {
        if (!f || f.transport !== "iscsi") { return; }
        coerceArray(f.targets).forEach(function (t) {
          if (!t || !t.wwn) { return; }
          var tpgs = coerceArray(t.tpgs);
          live[String(t.wwn)] = {
            enabled: tpgs.length ? tpgs.some(function (g) { return g && g.enabled; }) : null,
            luns: tpgs.reduce(function (s, g) { return s + coerceArray(g && g.luns).length; }, 0),
            sessions: tpgs.reduce(function (s, g) {
              return s + coerceArray(g && g.acls).filter(function (a) { return a && a.session; }).length +
                coerceArray(g && g.dynamic_sessions).length;
            }, 0),
          };
        });
      });
    }
    var row = function (kind, id, label, t) {
      var r = { key: "iscsi-" + kind + "-" + id, kind: kind, id: id, label: label, exported: !!t, orphan: false,
        wwn: "", targetName: "", initiators: [], chap: "", mutualChap: "", present: null, enabled: null, luns: 0, sessions: 0,
        target: null };
      if (!t) { return r; }
      r.wwn = String(t.wwn || "");
      r.targetName = String(t.target_name || "");
      r.initiators = coerceArray(t.initiators).map(String);
      r.chap = chapText(!!t.chap, t.chap_name, "CHAP");
      r.mutualChap = chapText(!!t.mutual_chap, t.mutual_chap_name, "Mutual CHAP");
      // The dialog's prefill: the non-secret fields only.
      r.target = { target_name: r.targetName, initiators: r.initiators.slice(), chap: !!t.chap, mutual_chap: !!t.mutual_chap };
      if (live) {
        var l = r.wwn ? live[r.wwn] : null;
        r.present = !!l;
        if (l) { r.enabled = l.enabled; r.luns = l.luns; r.sessions = l.sessions; }
      }
      return r;
    };
    var rows = [], seen = {};
    coerceArray(config && config.libraries).forEach(function (l) {
      if (!l) { return; }
      var id = coerceNumber(l.id);
      seen[id] = true;
      rows.push(row("library", id, "Library " + id, byDev[id]));
    });
    coerceArray(config && config.standalone_drives).forEach(function (d) {
      if (!d) { return; }
      var id = coerceNumber(d.id);
      seen[id] = true;
      rows.push(row("drive", id, "Drive " + id + " (standalone)", byDev[id]));
    });
    Object.keys(byDev).map(Number).sort(function (a, b) { return a - b; }).forEach(function (id) {
      if (seen[id]) { return; }
      var t = byDev[id];
      var kind = t.device && t.device.kind === "drive" ? "drive" : "library";
      var r = row(kind, id, (kind === "drive" ? "Drive " : "Library ") + id + " (not in device.conf)", t);
      r.orphan = true;
      rows.push(r);
    });
    return rows;
  }

  // iscsiNotes are the panel status lines for GET /iscsi/config's problems
  // and warnings.
  function iscsiNotes(cfg) {
    var out = [];
    coerceArray(cfg && cfg.problems).forEach(function (p) {
      out.push("fabrics.conf:" + coerceNumber(p && p.line) + ": " + String((p && p.message) || ""));
    });
    coerceArray(cfg && cfg.warnings).forEach(function (w) {
      out.push("fabrics.conf: " + String(w && typeof w === "object" ? (w.message || "") : w));
    });
    return out;
  }

  var ISCSI_WRITES = {
    helper_absent: "the apply helper is not enabled (see the Configuration panel)",
    tls_required: "this daemon listens without TLS on a non-loopback address",
    token_required: "this daemon has no API token",
    helper_blocked: "the apply helper refuses changes (see the Configuration panel)",
  };

  // iscsiAllowed says whether the iSCSI export actions are offered: s is
  // {caps, reachable (mutationsEnabled), cfg, cfgError ({status, message}
  // when GET /iscsi/config failed), busy}. hide is true when the section
  // cannot show actions at all (no config read); reason says why. A parse
  // problem of fabrics.conf blocks every action. When every problem is a
  // plan problem (kind "plan": a target mhvtl-fabrics reads but would not
  // export), only Stop exporting stays open, for the targets named (unbind:
  // {ids}; iscsiUnbindAllowed). The daemon and the helper accept an unbind
  // that removes a broken target and adds no problem, and the helper
  // writes the file without reloading while other problems remain (action
  // not_applied), so the broken targets can be unbound one at a time. They
  // refuse any other change while a problem remains, an unbind of a healthy
  // target included (it would stay exported), so a problem that names no
  // target (a device.conf limit, which no unbind removes) leaves every
  // action closed.
  function iscsiAllowed(s) {
    s = s || {};
    var no = function (reason, hide) { return { ok: false, hide: !!hide, reason: reason }; };
    if (s.cfgError) {
      if (s.cfgError.status === 404) { return no("This mhvtl-control does not offer the iSCSI export API.", true); }
      return no("fabrics.conf not read: " + String(s.cfgError.message || "no reason given"), true);
    }
    if (!s.cfg) { return no("fabrics.conf not read yet.", true); }
    if (!s.reachable) { return no("The node is not reachable."); }
    if (!s.caps) { return no("The write capabilities were not read."); }
    if (s.caps.writes !== "ok") {
      var w = String(s.caps.writes || "");
      return no("Read-only: " + (ISCSI_WRITES[w] || ("writes are " + (w || "off"))) + ".");
    }
    if (s.busy) { return no("An iSCSI change is in progress."); }
    var problems = coerceArray(s.cfg.problems);
    if (problems.length) {
      var plan = problems.every(function (p) { return p && p.kind === "plan"; });
      if (!plan) { return no("fabrics.conf has lines mhvtl-fabrics would not read; fix them first."); }
      var unbind = { ids: {} };
      var limit = false;
      problems.forEach(function (p) {
        if (p.target === undefined || p.target === null) { limit = true; } else { unbind.ids[coerceNumber(p.target)] = true; }
      });
      if (limit) { return no("device.conf has a problem mhvtl-fabrics would stop at whatever fabrics.conf exports: fix device.conf first."); }
      var r = no("fabrics.conf has targets mhvtl-fabrics would not export against device.conf: stop exporting them, or fix device.conf.");
      r.unbind = unbind;
      return r;
    }
    return { ok: true, hide: false, reason: "" };
  }

  // iscsiUnbindAllowed is the gate of a row's Stop exporting: gate (from
  // iscsiAllowed) itself, or, when only plan problems block the actions,
  // open for a target they name.
  function iscsiUnbindAllowed(gate, row) {
    if (gate.ok || !gate.unbind || !row) { return gate; }
    if (gate.unbind.ids[coerceNumber(row.id)]) { return { ok: true, hide: false, reason: "" }; }
    return gate;
  }

  // iscsiActionText says what applying a change does to the export
  // service, from a write response's action.
  function iscsiActionText(action) {
    switch (String(action || "")) {
      case "reload": return "reload: sessions to other targets stay up";
      case "start": return "start: the export service starts and exports the targets";
      case "none": return "none: applied when mhVTL starts";
      case "not_applied": return "not applied yet: fabrics.conf still has other targets mhvtl-fabrics would not export; the change that leaves none applies it";
      default: return action ? String(action) : "";
    }
  }

  // iscsiDiffLines classifies a write response's diff text (secrets already
  // masked by the daemon) for display with the stage panel's diff colours.
  function iscsiDiffLines(text) {
    var t = String(text == null ? "" : text);
    if (t === "") { return []; }
    var lines = t.split("\n");
    if (lines[lines.length - 1] === "") { lines.pop(); }
    return lines.map(function (l) {
      var cls = "diff-ctx";
      if (/^@@/.test(l)) { cls = "diff-hunk"; }
      else if (/^(\+\+\+|---)( |$)/.test(l)) { cls = "diff-hunk"; }
      else if (l.charAt(0) === "+") { cls = "diff-add"; }
      else if (l.charAt(0) === "-") { cls = "diff-del"; }
      return { cls: cls, text: l };
    });
  }

  var ISCSI_INPUTS = {
    initiators: "iscsi-initiators", target_name: "iscsi-target-name",
    chap: "iscsi-chap-name", clear_chap: "iscsi-clear-chap",
    mutual_chap: "iscsi-mutual-name", clear_mutual_chap: "iscsi-clear-mutual",
    portals: "iscsi-portals", base_name: "iscsi-base-name",
  };

  // iscsiFieldInput is the dialog input id for a request field named by a
  // 422's error.field ("chap", "chap.secret", "initiators[1]" ...), or "".
  function iscsiFieldInput(field) {
    var f = String(field || "").replace(/[.[].*$/, "");
    if (/secret/.test(String(field || ""))) {
      if (f === "chap") { return "iscsi-chap-secret"; }
      if (f === "mutual_chap") { return "iscsi-mutual-secret"; }
    }
    return Object.prototype.hasOwnProperty.call(ISCSI_INPUTS, f) ? ISCSI_INPUTS[f] : "";
  }

  var ISCSI_READONLY = { helper_absent: 1, helper_unreachable: 1, tls_required: 1, token_required: 1, helper_blocked: 1, legacy_env: 1 };

  // iscsiOutcome maps a write's answer to what the UI does: res is the
  // response body (any status), status its HTTP status (0: no answer). kind
  // is validated (a preview to confirm), busy (a preview without a version,
  // made while another change was applied: not to confirm), unchanged (nothing to apply),
  // applied, rolled_back, rolled_back_stopped (a rollback that left
  // mhvtl.target stopped: fabrics_recovery_required), invalid (field: the
  // request field to fix),
  // conflict (409: reload and redo), not_bound, readonly, refused or error.
  // text is built from the daemon's message, never from the request. The
  // node answers no journal lines for mhvtl-fabrics.service: hint points at
  // them when the message does not already.
  function iscsiOutcome(res, status) {
    res = res && typeof res === "object" ? res : {};
    status = coerceNumber(status);
    var err = res.error && typeof res.error === "object" ? res.error : {};
    var code = String(err.code || "");
    var msg = String(err.message || res.message || "");
    var out = { kind: "error", text: "", field: "", hint: "", diff: String(res.diff || ""),
      action: String(res.action || ""), actionText: iscsiActionText(res.action), rollbackDir: String(res.rollback_dir || "") };
    var result = String(res.result || "");
    if (!status) {
      out.text = "No answer from the node" + (msg ? ": " + msg : "") + ". Reload the iSCSI configuration to see whether the change was made.";
      return out;
    }
    if (status === 409 || result === "conflict" || code === "conflict") {
      out.kind = "conflict";
      if (result === "unknown") {
        // An apply another request to the helper overlapped: its answer is
        // not passed on, and the change may have been made.
        out.text = "Another request reached the apply helper while this change was sent, so the change may have been made. The configuration was reloaded: check it before making the change again.";
        return out;
      }
      switch (code) {
        case "conflict":
          out.text = "fabrics.conf changed since it was read. The configuration was reloaded: check it and make the change again.";
          break;
        case "apply_in_progress":
        case "in_progress":
          if (res.dry_run) {
            // A preview that came while, or was overlapped by, another
            // request to the helper: nothing to apply, and nothing changed.
            out.kind = "busy";
            out.text = "A change is being applied; preview again when it finishes.";
            break;
          }
          out.text = "Another change is being applied. Try again in a moment.";
          break;
        case "recovered":
          out.text = "The helper first recovered a change that had been interrupted, and made none. The configuration was reloaded: check it and make the change again.";
          break;
        default:
          out.text = "The change was refused" + (msg ? ": " + msg : ".") + " The configuration was reloaded: check it and try again.";
      }
      return out;
    }
    if (status >= 200 && status < 300 && result === "unchanged") {
      out.kind = "unchanged";
      out.text = "No change to fabrics.conf.";
      return out;
    }
    if (result === "rolled_back") {
      out.kind = "rolled_back";
      var head = "The change was rolled back";
      if (code === "fabrics_recovery_required") {
        out.kind = "rolled_back_stopped";
        head = "Rolled back; mhvtl.target left stopped";
      }
      out.text = head + (msg ? ": " + msg : ".") + (out.rollbackDir ? " The files it replaced are in " + out.rollbackDir + "." : "");
      if (msg.indexOf("journalctl") < 0) { out.hint = logsHint(res); }
      return out;
    }
    if (status === 422 || err.field) {
      out.kind = "invalid";
      out.field = String(err.field || "");
      out.text = msg || "The request was refused as invalid.";
      return out;
    }
    if (status === 404 && code === "not_bound") {
      out.kind = "not_bound";
      out.text = "This device is not exported over iSCSI (any more).";
      return out;
    }
    if (status === 401 || status === 403 || Object.prototype.hasOwnProperty.call(ISCSI_READONLY, code)) {
      out.kind = "readonly";
      out.text = "Read-only now: " + (msg || ("HTTP " + status));
      return out;
    }
    if (status >= 200 && status < 300) {
      if (result === "applied" || (!res.dry_run && result === "")) {
        out.kind = "applied";
        out.text = "Applied" + (out.action ? " (" + out.actionText + ")" : "") + ".";
        return out;
      }
      if ((result === "validated" || res.dry_run) && typeof res.sha256 !== "string") {
        // No version: another change was in flight, and an apply of this
        // preview could only be refused as changed since read.
        out.kind = "busy";
        out.text = "A change is being applied; preview again when it finishes.";
        return out;
      }
      if (result === "validated" || res.dry_run) {
        out.kind = "validated";
        out.text = msg || "Checked: apply to make this change.";
        return out;
      }
    }
    if (result === "refused") {
      out.kind = "refused";
      out.text = msg || "The change was refused.";
      return out;
    }
    out.text = msg || ("The change failed" + (result ? " (" + result + ")" : "") + ": HTTP " + status + ".");
    if (msg.indexOf("journalctl") < 0) { out.hint = logsHint(res); }
    return out;
  }

  var API = {
    POLL_SECONDS: POLL_SECONDS,
    pollPanels: pollPanels,
    autoRefreshText: autoRefreshText,
    viewSignature: viewSignature,
    captureView: captureView,
    restoreView: restoreView,
    writesEditable: writesEditable,
    lineDiff: lineDiff,
    diffHunks: diffHunks,
    stageFileRows: stageFileRows,
    planSummary: planSummary,
    forceRemaining: forceRemaining,
    fmtCountdown: fmtCountdown,
    applyErrorAction: applyErrorAction,
    stageEditable: stageEditable,
    wizardHomeHint: wizardHomeHint,
    stagedDevices: stagedDevices,
    dropsPartialStage: dropsPartialStage,
    validateFiles: validateFiles,
    usedNAAs: usedNAAs,
    stageOutcome: stageOutcome,
    outcomeUnread: outcomeUnread,
    intField: intField,
    resolvePersonality: resolvePersonality,
    presetWarning: presetWarning,
    wizardDefaultHome: wizardDefaultHome,
    modelPresets: modelPresets,
    createLimits: createLimits,
    nextLibraryID: nextLibraryID,
    freeTargets: freeTargets,
    usedIDs: usedIDs,
    usedAddresses: usedAddresses,
    usedSerials: usedSerials,
    wizardDefaults: wizardDefaults,
    librarySerial: librarySerial,
    driveSerial: driveSerial,
    naaFor: naaFor,
    driveVendorFor: driveVendorFor,
    wizardErrors: wizardErrors,
    wizardRequests: wizardRequests,
    systemFields: systemFields,
    buildSystemPatch: buildSystemPatch,
    libraryAttrFields: libraryAttrFields,
    driveAttrFields: driveAttrFields,
    buildAttrPatch: buildAttrPatch,
    buildSlotPatch: buildSlotPatch,
    buildSlotDelete: buildSlotDelete,
    buildDisposition: buildDisposition,
    dispositionPath: dispositionPath,
    dispositionText: dispositionText,
    buildSlotsAdd: buildSlotsAdd,
    esc: esc,
    fmtRatio: fmtRatio,
    validBarcode: validBarcode,
    expandBarcodes: expandBarcodes,
    parseSizeMB: parseSizeMB,
    buildMediaPatch: buildMediaPatch,
    mamGroups: mamGroups,
    buildMAMPatch: buildMAMPatch,
    dataOnlyError: dataOnlyError,
    mediaLocText: mediaLocText,
    filterMedia: filterMedia,
    attr: attr,
    buildMountBody: buildMountBody,
    driveState: driveState,
    firstEmptyDrive: firstEmptyDrive,
    mountCandidates: mountCandidates,
    emptyLocations: emptyLocations,
    isStale: isStale,
    canSendMutation: canSendMutation,
    coerceArray: coerceArray,
    coerceNumber: coerceNumber,
    fmtBytes: fmtBytes,
    slotIsOccupied: slotIsOccupied,
    filterSlots: filterSlots,
    countSlots: countSlots,
    nodeRows: nodeRows,
    capabilityNotice: capabilityNotice,
    elementText: elementText,
    findingRows: findingRows,
    problemText: problemText,
    buildValidateBody: buildValidateBody,
    findingsCurrent: findingsCurrent,
    viewAfterApply: viewAfterApply,
    kernelChNote: kernelChNote,
    fmtUptime: fmtUptime,
    serviceRows: serviceRows,
    serviceBackendText: serviceBackendText,
    serviceActionAllowed: serviceActionAllowed,
    servicePath: servicePath,
    serviceConfirmText: serviceConfirmText,
    serviceResultText: serviceResultText,
    logsHint: logsHint,
    encryptionBadge: encryptionBadge,
    transportDeviceText: transportDeviceText,
    transportSessionText: transportSessionText,
    transportView: transportView,
    fcPortsView: fcPortsView,
    iscsiList: iscsiList,
    buildISCSISettingsBody: buildISCSISettingsBody,
    buildISCSIBindBody: buildISCSIBindBody,
    buildISCSIUnbindBody: buildISCSIUnbindBody,
    iscsiApplyBody: iscsiApplyBody,
    chapText: chapText,
    iscsiRows: iscsiRows,
    iscsiNotes: iscsiNotes,
    iscsiAllowed: iscsiAllowed,
    iscsiUnbindAllowed: iscsiUnbindAllowed,
    iscsiActionText: iscsiActionText,
    iscsiDiffLines: iscsiDiffLines,
    iscsiFieldInput: iscsiFieldInput,
    iscsiOutcome: iscsiOutcome,
    transportsUnsupportedText: transportsUnsupportedText,
  };

  /* ---- UMD tail ------------------------------------------------------- */
  if (typeof module !== "undefined" && module.exports) {
    module.exports = API;
  }
  // Browser global. Under strict-mode CommonJS `this` is undefined, so fall
  // back to globalThis; the browser still gets window.VTL.
  var glob = (typeof window !== "undefined") ? window
    : (typeof globalThis !== "undefined") ? globalThis
    : this;
  if (glob) { glob.VTL = API; }
})();
