package apply

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"mhvtl-control/internal/conffile"
)

// fabrics.conf is mhVTL's iSCSI export configuration, read by
// mhvtl-fabrics (fabrics.conf(5), markh794/mhvtl man/fabrics.conf.5.in at
// 19b71bd,
// https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/man/fabrics.conf.5.in).
// The fabrics ops write it and have mhvtl-fabrics.service apply it. They
// never write configfs themselves: the unit's own sandbox does
// (mhvtl-control#6).
const (
	fabricsConf = "fabrics.conf"
	// FabricsUnit applies fabrics.conf: ExecStart and ExecReload run
	// mhvtl-fabrics apply, ExecStopPost runs remove.
	FabricsUnit = "mhvtl-fabrics.service"
	targetUnit  = "mhvtl.target"
	// fabricsTimeout bounds the reload or start: the unit's
	// TimeoutStartSec (300 s, which also bounds a reload,
	// systemd.service(5)) and a margin.
	fabricsTimeout = 330 * time.Second
)

// Fabrics actions: what an apply does after it writes fabrics.conf.
const (
	// FabricsReload is systemctl reload of the active unit: apply
	// reconciles in place, and sessions to targets the edit leaves alone
	// survive. A restart would run ExecStopPost=remove first and drop every
	// session, so the helper never restarts it.
	FabricsReload = "reload"
	// FabricsStart is systemctl start of a unit that is inactive because
	// fabrics.conf did not exist when mhvtl.target started
	// (ConditionPathExists), or failed in an earlier first start whose
	// file the rollback removed.
	FabricsStart = "start"
	// FabricsDeferred writes the file only: mhvtl.target is not running,
	// and the unit applies the file when it starts.
	FabricsDeferred = "none"
	// FabricsNotApplied writes the file only: it still has targets
	// mhvtl-fabrics would not plan, which were there before the change, so
	// a reload or start would fail (fab_plan stops at the first problem,
	// https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_conf.c#L537-L611).
	// The change that leaves none reloads or starts the unit. This lets an
	// operator unbind broken targets one at a time.
	FabricsNotApplied = "not_applied"
)

// Fabrics refusals.
const (
	// ErrFabricsBackend: the effective MHVTL_BACKEND is not tcmu, so
	// mhvtl-fabrics apply would exit 0 without doing anything.
	ErrFabricsBackend = "fabrics_backend"
	// ErrFabricsUnit: mhvtl-fabrics.service is not installed, or cannot
	// reload (no ExecReload).
	ErrFabricsUnit = "fabrics_unit"
	// ErrFabricsState: the unit is in a state the helper does not guess
	// its way out of (failed, changing, or stopped while mhvtl.target
	// runs), or a rollback could not make the targets follow the restored
	// file.
	ErrFabricsState = "fabrics_recovery_required"
	// ErrFabricsApply: the reload or start failed; the file was restored.
	ErrFabricsApply = "fabrics_apply_failed"
)

// fabricsOp reports whether op is a fabrics op.
func fabricsOp(op string) bool { return op == OpFabricsPlan || op == OpFabrics }

// checkFabricsRequest refuses a fabrics op that carries anything but
// fabrics.conf: one file, no deletes, dispositions, units, force token,
// action, library or target.
func checkFabricsRequest(req *Request) error {
	if len(req.Files) != 1 || req.Files[0].Name != fabricsConf {
		return refuse(ErrName, "%s writes %s and nothing else", req.Op, fabricsConf)
	}
	if len(req.Delete)+len(req.Dispositions)+len(req.ExpectUnits) > 0 || req.ForceToken != "" ||
		req.Action != "" || req.Library != nil || req.Target {
		return refuse(ErrBadRequest, "%s takes only %s", req.Op, fabricsConf)
	}
	if req.Files[0].BaseSHA256 != "" && !shaRE.MatchString(req.Files[0].BaseSHA256) {
		return refuse(ErrBadRequest, "base_sha256 of %s is not a SHA-256", fabricsConf)
	}
	return nil
}

// fabrics checks fabrics.conf and, for OpFabrics, writes it and has the
// unit apply it. The caller holds exclusive.lock and found no intent.
func (h *Helper) fabrics(ctx context.Context, req *Request, rec *AuditRecord) Response {
	// As for every other write: the daemon's options file, which holds the
	// API token, must not sit in the directory the helper writes.
	if err := h.checkLegacyEnv(); err != nil {
		return responseOf(err)
	}
	// A plan does not act: while the marker exists it only says that the
	// apply retries first. Refusing it would leave the dashboard, which
	// applies only what it previewed, no way to make the retry happen.
	var markerNote, markerVerb string
	if req.Op == OpFabricsPlan {
		note, verb, err := h.peekMarker(ctx)
		if err != nil {
			return responseOf(err)
		}
		markerNote, markerVerb = note, verb
	} else if err := h.retryReconcile(ctx, rec); err != nil {
		return responseOf(err)
	}
	f := req.Files[0]
	files := newFileSet(h.cfg.ConfigDir)
	cur, err := files.current(fabricsConf)
	if err != nil {
		return responseOf(err)
	}
	next := f.Content
	rec.Files = []AuditFile{{Name: fabricsConf, Before: cur.sha, After: conffile.Hash(next)}}
	rec.Diff, rec.DiffTruncated = fabricsDiff(cur.data, next)
	if cur.sha != f.BaseSHA256 {
		return responseOf(&conffile.ConflictError{Path: filepath.Join(h.cfg.ConfigDir, fabricsConf), Current: cur.sha})
	}
	// Content equal to the file is applied like any other: refusing it
	// would tell the daemon's client that a CHAP secret it sent is the
	// stored one.
	conf := conffile.ParseFabricsConf(next)
	if err := conf.Writable(); err != nil {
		return responseOf(refuse(ErrInvalid, "%v", err))
	}
	left, curBroken, err := checkPlan(conf, cur, files)
	if err != nil {
		return responseOf(err)
	}
	if err := h.checkForeignTargets(conf, files); err != nil {
		return responseOf(err)
	}
	if err := h.checkBackend(files.current); err != nil {
		return responseOf(err)
	}
	action := FabricsNotApplied
	if len(left) == 0 {
		// A plan answers the action the apply runs after its retry: a
		// retry that stops the unit leaves it inactive.
		after := ""
		if markerVerb == fabricsStop {
			after = "inactive"
		}
		if action, err = h.fabricsAction(ctx, cur.exists, curBroken, after); err != nil {
			return responseOf(err)
		}
	}
	if action != FabricsDeferred {
		rec.Units = []string{action + " " + FabricsUnit}
	}
	if req.Op == OpFabricsPlan {
		return Response{Result: ResultValidated, FabricsAction: action, Message: markerNote}
	}

	boot, err := h.bootID()
	if err != nil {
		return responseOf(err)
	}
	it := &Intent{V: Version, BootID: boot, Started: h.cfg.Now().UTC(), Actor: req.Actor, Peer: rec.Peer, Op: rec.Op, Step: "planned"}
	// Always root:root 0600 (the helper's ids): the file may hold CHAP
	// secrets, and mhvtl-fabrics refuses one with a secret that group or
	// others can read (fabrics.conf(5) SECURITY).
	if err := h.writeFiles(ctx, it, []change{{name: fabricsConf, base: cur.sha, data: next, private: true}}, files); err != nil {
		return responseOf(err)
	}
	if action == FabricsDeferred || action == FabricsNotApplied {
		if err := h.removeIntent(); err != nil {
			return responseOf(err)
		}
		msg := targetUnit + " is not running; " + FabricsUnit + " applies " + fabricsConf + " when it starts"
		if action == FabricsNotApplied {
			msg = notAppliedText(left)
		}
		return Response{Result: ResultApplied, FabricsAction: action, Message: msg + h.pruneFabricsCopies(it.RollbackDir)}
	}
	it.Step = "applying"
	if err := h.saveIntent(it); err != nil {
		return responseOf(err)
	}
	if h.killPoint(it.Step) {
		return responseOf(errKilled)
	}
	if err := h.runFabrics(ctx, action); err != nil {
		resp := h.rollBackFabrics(ctx, it, action, err, h.fabricsKnown(cur.data, next))
		if it.RollbackDir != "" {
			resp.RollbackDir = filepath.Join(h.cfg.StateDir, rollbackDir, it.RollbackDir)
		}
		return resp
	}
	if err := h.removeIntent(); err != nil {
		return responseOf(err)
	}
	return Response{Result: ResultApplied, FabricsAction: action, Message: strings.TrimPrefix(h.pruneFabricsCopies(it.RollbackDir), "; ")}
}

// pruneFabricsCopies removes the fabrics.conf copies of every rollback
// directory but keep, this apply's, after a successful apply: they hold
// CHAP secrets the file may no longer have, and recovery never reads them
// (it restores from intent.json). keep's copy, the file just replaced,
// stays for a manual undo until the next fabrics apply succeeds. It
// returns "" or a note on what it could not remove.
func (h *Helper) pruneFabricsCopies(keep string) string {
	dir := filepath.Join(h.cfg.StateDir, rollbackDir)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return "; listing " + dir + ": " + err.Error()
	}
	var errs []string
	for _, e := range ents {
		if !e.IsDir() || e.Name() == keep {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name(), fabricsConf)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return "; removing older " + fabricsConf + " rollback copies: " + strings.Join(errs, "; ")
	}
	return ""
}

// checkBackend refuses unless mhvtl-fabrics.service would run with
// MHVTL_BACKEND=tcmu: the unit sets mhvtl and reads mhvtl.conf after it
// (Environment=, EnvironmentFile=,
// https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/etc/mhvtl-fabrics.service.in#L16-L17),
// and apply does nothing for any other value while still exiting 0
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/cmd/mhvtl-fabrics.c#L255-L260).
// The value is the one systemd passes (conffile.EnvironmentFile), not the
// shell's: systemd keeps text after an unquoted value, so
// "MHVTL_BACKEND=tcmu # TCMU" passes "tcmu # TCMU".
func (h *Helper) checkBackend(read func(string) (fileState, error)) error {
	backend, err := backendOf(read)
	if err != nil {
		return err
	}
	if backend != "tcmu" {
		return refuse(ErrFabricsBackend, "systemd passes MHVTL_BACKEND=%q from %s to %s, not tcmu: mhvtl-fabrics exports only TCMU backstores (systemd keeps text after an unquoted value; write MHVTL_BACKEND=tcmu alone on its line)",
			backend, mhvtlConf, FabricsUnit)
	}
	return nil
}

// backendOf is the MHVTL_BACKEND systemd passes mhvtl-fabrics.service
// from mhvtl.conf as read (checkBackend). An error is a file the helper
// cannot tell that of: unreadable, outside the subset it checks
// (envSubsetViolation), or not parsed.
func backendOf(read func(string) (fileState, error)) (string, error) {
	backend := "mhvtl"
	mc, err := read(mhvtlConf)
	if err != nil {
		return "", err
	}
	if mc.exists {
		if line, what := envSubsetViolation(mc.data); what != "" {
			return "", refuse(ErrFabricsBackend, "%s line %d has %s; the helper checks only what every supported systemd reads the same way, so it cannot tell what MHVTL_BACKEND %s gets: keep %s to plain ASCII lines without backslashes, under 4096 bytes",
				mhvtlConf, line, what, FabricsUnit, mhvtlConf)
		}
		vars, err := conffile.EnvironmentFile(mc.data)
		if err != nil {
			return "", refuse(ErrFabricsBackend, "%s: %v, so %s does not start", mhvtlConf, err, FabricsUnit)
		}
		if v, ok := vars["MHVTL_BACKEND"]; ok {
			backend = v
		}
	}
	return backend, nil
}

// envSubsetViolation returns the first line of an EnvironmentFile= file
// outside the subset every supported systemd (v249 to v258) reads the same
// way, and what is there: a backslash (escapes and continuations; v252 and
// v258 differ on a continued comment), a byte other than printable ASCII
// and tab (UTF-8, which systemd validates more strictly than Go: a file it
// rejects is ignored and the unit keeps MHVTL_BACKEND=mhvtl; other control
// bytes are refused to keep the subset small), or a line longer than
// envMaxLine (systemd drops an assignment over its ARG_MAX-derived limit).
// Inside the subset conffile.EnvironmentFile matches systemd. what is ""
// when the whole file is inside.
func envSubsetViolation(data []byte) (int, string) {
	line, n := 1, 0
	for _, b := range data {
		switch {
		case b == '\n':
			line, n = line+1, 0
			continue
		case b == '\\':
			return line, "a backslash"
		case b != '\t' && (b < 0x20 || b > 0x7e):
			return line, fmt.Sprintf("byte 0x%02x", b)
		}
		if n++; n > envMaxLine {
			return line, fmt.Sprintf("a line over %d bytes", envMaxLine)
		}
	}
	return 0, ""
}

// envMaxLine is far below any systemd assignment limit and far above any
// line mhvtl.conf needs.
const envMaxLine = 4096

// checkPlan runs conffile.CheckPlan against device.conf, which
// mhvtl-fabrics needs as well (load,
// https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/cmd/mhvtl-fabrics.c#L99-L118):
// a file with a plan problem the current file, cur, does not have is
// refused before anything is written. Problems are compared by message,
// not line, as an edit moves the records after it. The problems that
// were there before are returned in left (the file is then written but
// not applied, FabricsNotApplied); curBroken reports whether cur has plan
// problems at all. A file that keeps problems must have fewer than cur:
// a change written but not applied leaves configfs as it was, so one that
// removes no broken target (an unbind of a healthy one, whose target would
// stay exported, or any bind or setting) is refused.
func checkPlan(conf *conffile.FabricsConf, cur fileState, files *fileSet) (left []conffile.Problem, curBroken bool, err error) {
	dc, err := files.current(deviceConf)
	switch {
	case err != nil:
		return nil, false, refuse(ErrInvalid, "%s cannot be read (%v): mhvtl-fabrics needs it", deviceConf, err)
	case !dc.exists:
		return nil, false, refuse(ErrInvalid, "%s does not exist: mhvtl-fabrics needs it", deviceConf)
	}
	dev := conffile.ParseDeviceConf(dc.data)
	had := map[string]bool{}
	var broken []string
	if cc := conffile.ParseFabricsConf(cur.data); cur.exists && len(cc.Problems) == 0 {
		broken = brokenTargets(cc, dev)
		for _, p := range cc.CheckPlan(dev) {
			had[p.Msg] = true
		}
	}
	var msgs []string
	kept := map[string]bool{}
	for _, p := range conf.CheckPlan(dev) {
		if had[p.Msg] {
			left = append(left, p)
			kept[p.Msg] = true
			continue
		}
		msgs = append(msgs, p.Error())
	}
	if len(msgs) > 0 {
		return nil, false, refuse(ErrInvalid, "%s: %s", fabricsConf, strings.Join(msgs, "; "))
	}
	if len(kept) > 0 && len(kept) >= len(had) {
		return nil, false, refuse(ErrInvalid, "%s has targets mhvtl-fabrics would not export (%s), and the change removes none of them: it could only be written, not applied, and configfs would stay as it is; %s",
			fabricsConf, notAppliedProblems(left), unbindFirst(broken))
	}
	return left, len(had) > 0, nil
}

// brokenTargets lists the IDs of the targets of conf with a plan problem
// against dev.
func brokenTargets(conf *conffile.FabricsConf, dev *conffile.DeviceConf) []string {
	ids := map[int]int{}
	for _, t := range conf.Targets() {
		ids[t.Line] = t.ID
	}
	var out []string
	seen := map[int]bool{}
	for _, p := range conf.CheckPlan(dev) {
		if id, ok := ids[p.Line]; ok && p.Line > 0 && !seen[id] {
			seen[id] = true
			out = append(out, fmt.Sprint(id))
		}
	}
	return out
}

// unbindFirst says what makes the change possible: unbinding the broken
// targets, or, for a problem no target has (a device.conf limit), fixing
// device.conf.
func unbindFirst(broken []string) string {
	if len(broken) == 0 {
		return "fix device.conf first"
	}
	return "unbind the broken targets first (" + strings.Join(broken, ", ") + ")"
}

func notAppliedProblems(left []conffile.Problem) string {
	msgs := make([]string, len(left))
	for k, p := range left {
		msgs[k] = p.Error()
	}
	return strings.Join(msgs, "; ")
}

// notAppliedText is the answer of a FabricsNotApplied apply.
func notAppliedText(left []conffile.Problem) string {
	return fmt.Sprintf("%s written, %s not reloaded: the file still has targets mhvtl-fabrics would not export, which it had before (%s), so its apply would fail; stop exporting them or fix device.conf, and the change that leaves none applies the file",
		fabricsConf, FabricsUnit, notAppliedProblems(left))
}

// checkFabricsDevices refuses a device.conf change that leaves an iSCSI
// target of fabrics.conf without a plan: mhvtl-fabrics plans against
// device.conf on every apply (load,
// https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/cmd/mhvtl-fabrics.c#L99-L118),
// so deleting an exported library, or giving two of its drives the same
// Slot, would make the next reload or start of mhvtl-fabrics.service fail.
// Only problems the change brings are refused. It also refuses a change
// that makes the file name a target it did not name before (a derived
// name follows the device kind: ".lib<ID>" or ".tape<ID>", and a target
// that did not plan may plan now) which exists in configfs and
// mhvtl-fabrics does not own (checkForeignTargets). Without fabrics.conf,
// or when fabrics are not in use (fabricsInUse), there is nothing to
// check. A file with problems has no plan to check, but its names are
// still checked for ownership (foreignAppear). When the helper cannot tell
// the backend (unknown), only a foreign target is refused: the plan check
// would block device.conf edits of kmod users. A change that brings
// fabrics into use (MHVTL_BACKEND becomes tcmu) has every target the file
// plans checked for ownership, as none was checked while nothing applied
// the file: device.conf may have been changed in between so that the file
// names a foreign target (Library 10 turned into Drive 10). So does one
// that may bring them into use, where the backend after the change cannot
// be told (mayComeIntoUse). A unit start
// outside the helper (at boot, or by hand) is not guarded here.
func (h *Helper) checkFabricsDevices(ctx context.Context, files, next *fileSet) error {
	cur, err := files.current(deviceConf)
	if err != nil {
		return err
	}
	nd, err := next.next(deviceConf)
	if err != nil {
		return err
	}
	intoUse, err := h.mayComeIntoUse(files, next)
	if err != nil {
		return err
	}
	if nd.sha == cur.sha && !intoUse {
		return nil
	}
	fc, err := files.current(fabricsConf)
	if err != nil || !fc.exists {
		return err
	}
	conf := conffile.ParseFabricsConf(fc.data)
	inUse, unknown, err := h.fabricsInUse(ctx, files, next)
	if err != nil || !inUse && !unknown {
		return err
	}
	curDev, nextDev := conffile.ParseDeviceConf(cur.data), conffile.ParseDeviceConf(nd.data)
	if len(conf.Problems) > 0 {
		// No plan to check, but the foreign-target check still runs.
		return h.foreignAppear(conf, curDev, nextDev, intoUse)
	}
	had := map[string]bool{}
	for _, p := range conf.CheckPlan(curDev) {
		had[p.Error()] = true
	}
	ids := map[int]int{}
	for _, t := range conf.Targets() {
		ids[t.Line] = t.ID
	}
	var targets, msgs []string
	for _, p := range conf.CheckPlan(nextDev) {
		if had[p.Error()] {
			continue
		}
		msgs = append(msgs, p.Error())
		if id, ok := ids[p.Line]; ok {
			targets = append(targets, fmt.Sprint(id))
		}
	}
	// When the backend cannot be told (unknown), fabrics may not be in
	// use: a device.conf edit is not blocked for the plan, only for a
	// foreign target below.
	if len(msgs) > 0 && inUse {
		what := "fabrics.conf"
		if len(targets) > 0 {
			what = "the iSCSI target(s) " + strings.Join(targets, ", ") + " of " + fabricsConf
		}
		return refuse(ErrInvalid, "%s: the change would leave %s without a plan, and the next reload or start of %s would fail (%s: %s); stop exporting them first (iSCSI unbind), or keep the devices they export",
			deviceConf, what, FabricsUnit, fabricsConf, strings.Join(msgs, "; "))
	}
	return h.foreignAppear(conf, curDev, nextDev, intoUse)
}

// foreignAppear is checkFabricsDevices' foreign-target check: the names
// conf gives with nextDev and not with curDev (all of them when the change
// may bring fabrics into use) must not be targets mhvtl-fabrics does not
// own. A file with problems gives every name its records could get
// (OwnershipWWNs), which does not depend on device.conf; when a name
// cannot be told, only a change that may bring fabrics into use is
// refused, as no other change alters what the file gives (that error
// never depends on device.conf). A device.conf that upstream may read
// differently from the model, before or after the change
// (FabricsTopologyExact), also gives every name, without saying which
// upstream plans now: then all the names it gives after the change are
// checked, as one it gives before may not be planned until the change.
func (h *Helper) foreignAppear(conf *conffile.FabricsConf, curDev, nextDev *conffile.DeviceConf, intoUse bool) error {
	before, err := conf.OwnershipWWNs(curDev)
	var after []string
	if err == nil {
		after, err = conf.OwnershipWWNs(nextDev)
	}
	if err != nil {
		if !intoUse {
			return nil
		}
		return refuse(ErrInvalid, "%s: cannot tell which iSCSI targets %s would create from %s (%v), so with the change its next reload or start could take over a target it does not own; fix %s first",
			mhvtlConf, FabricsUnit, fabricsConf, err, fabricsConf)
	}
	named := map[string]bool{}
	exact := conffile.FabricsTopologyExact(curDev) && conffile.FabricsTopologyExact(nextDev)
	for _, w := range before {
		named[w] = !intoUse && exact
	}
	var appear []string
	for _, w := range after {
		if !named[w] {
			appear = append(appear, w)
		}
	}
	foreign, err := h.foreignTargets(appear)
	if err != nil {
		return err
	}
	if len(foreign) > 0 {
		return refuse(ErrInvalid, "%s: with the change %s names iSCSI target %s, which exists in configfs and mhvtl-fabrics does not own (not in %s): the next reload or start of %s would take it over, remove the ACLs and LUNs it does not list, and delete it on unbind; remove that target first, or keep the devices as they are",
			deviceConf, fabricsConf, strings.Join(foreign, ", "), h.cfg.FabricsState, FabricsUnit)
	}
	return nil
}

// mayComeIntoUse reports whether the request may bring fabrics into use:
// it changes mhvtl.conf, the backend before is not tcmu as far as the
// helper can tell (checkBackend), and the one after is tcmu or cannot be
// told (backendOf). Both unknown counts: systemd may pass mhvtl before and
// tcmu after the change, as with MHVTL_BACKEND=mhvtl turned into tcmu in a
// file with a backslash in a comment.
func (h *Helper) mayComeIntoUse(files, next *fileSet) (bool, error) {
	cm, err := files.current(mhvtlConf)
	if err != nil {
		return false, err
	}
	nm, err := next.next(mhvtlConf)
	if err != nil {
		return false, err
	}
	if cm.sha == nm.sha || h.checkBackend(files.current) == nil {
		return false, nil
	}
	b, err := backendOf(next.next)
	return err != nil || b == "tcmu", nil
}

// fabricsInUse reports whether mhvtl-fabrics would apply fabrics.conf at
// all: MHVTL_BACKEND is tcmu (checkBackend) in mhvtl.conf as it is or as
// the request leaves it, and mhvtl-fabrics.service is installed. Otherwise
// nothing reloads it, and a stale file must not block device.conf edits:
// the iSCSI unbind that would clear it is refused with fabrics_backend or
// fabrics_unit. unknown is an installed unit and an mhvtl.conf the helper
// cannot tell the backend of (backendOf), in neither file tcmu: systemd
// may still pass tcmu, so the checks that refuse only when a foreign
// target exists still run.
func (h *Helper) fabricsInUse(ctx context.Context, files, next *fileSet) (inUse, unknown bool, err error) {
	notTCMU := func(read func(string) (fileState, error)) bool {
		b, err := backendOf(read)
		return err == nil && b != "tcmu"
	}
	if notTCMU(files.current) && notTCMU(next.next) {
		return false, false, nil
	}
	load, err := showProp(ctx, &h.cfg, FabricsUnit, "LoadState")
	if err != nil || load != "loaded" {
		return false, false, err
	}
	if h.checkBackend(files.current) == nil || h.checkBackend(next.next) == nil {
		return true, false, nil
	}
	return false, true, nil
}

// checkForeignTargets refuses a file that plans a target which exists in
// configfs but is not in mhvtl-fabrics' state file: a target someone else
// made, with targetcli or another tool. mhvtl-fabrics apply would adopt it:
// cfs_mkdir accepts EEXIST
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_cfs.c#L138-L154),
// state_write records every configured name as owned
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_cfs.c#L461-L483),
// apply_target removes the ACLs the record does not list and the LUNs it
// does not map
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_cfs.c#L576-L688),
// and a later unbind or remove deletes the target
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_cfs.c#L690-L710).
// A target mhvtl-fabrics already owns is its own to change. A device.conf
// upstream may read differently from the model has every name the file
// could give checked (OwnershipWWNs).
func (h *Helper) checkForeignTargets(conf *conffile.FabricsConf, files *fileSet) error {
	dc, err := files.current(deviceConf)
	if err != nil {
		return err
	}
	wwns, err := conf.OwnershipWWNs(conffile.ParseDeviceConf(dc.data))
	if err != nil {
		return refuse(ErrInvalid, "cannot tell which iSCSI targets %s would create from %s (%v); fix it first", FabricsUnit, fabricsConf, err)
	}
	foreign, err := h.foreignTargets(wwns)
	if err != nil {
		return err
	}
	if len(foreign) > 0 {
		return refuse(ErrInvalid, "iSCSI target %s already exists in configfs and mhvtl-fabrics does not own it (not in %s): applying %s would take it over, remove the ACLs and LUNs it does not list, and delete it on unbind; choose another Target name or Base name, or remove that target first",
			strings.Join(foreign, ", "), h.cfg.FabricsState, fabricsConf)
	}
	return nil
}

// checkTargetFabrics refuses a start or restart of mhvtl.target through
// the helper that would start mhvtl-fabrics.service with a fabrics.conf
// planning a target that exists in configfs and mhvtl-fabrics does not
// own: its apply would adopt it (checkForeignTargets). A restart restarts
// the unit; a start starts it unless it is active. Nothing is checked when
// fabrics are not in use (MHVTL_BACKEND is not tcmu in an mhvtl.conf the
// helper can read, or the unit is not installed: fabricsInUse), or when
// fabrics.conf does not exist. A file with problems, which mhvtl-fabrics
// should refuse, is still checked, for every name its target records
// could get (OwnershipWWNs): the model of upstream's parser may be wrong,
// and a wrong guess there must not start the unit unchecked. So is a
// device.conf upstream may read differently from the model
// (FabricsTopologyExact), such as one with a line longer than
// fab_topology_parse's buffer. When a name cannot be told at all, the
// start is refused. A start outside the helper
// (at boot, or by hand) is not guarded.
func (h *Helper) checkTargetFabrics(ctx context.Context, files *fileSet, restart bool) error {
	if inUse, unknown, err := h.fabricsInUse(ctx, files, files); err != nil || !inUse && !unknown {
		return err
	}
	if !restart {
		st, err := showProp(ctx, &h.cfg, FabricsUnit, "ActiveState")
		if err != nil || st == "active" {
			return err
		}
	}
	fc, err := files.current(fabricsConf)
	if err != nil || !fc.exists {
		return err
	}
	dc, err := files.current(deviceConf)
	if err != nil {
		return err
	}
	wwns, err := conffile.ParseFabricsConf(fc.data).OwnershipWWNs(conffile.ParseDeviceConf(dc.data))
	if err != nil {
		return refuse(ErrInvalid, "cannot tell which iSCSI targets %s would create from %s (%v), so starting it with %s could take over a target it does not own; fix %s first",
			FabricsUnit, fabricsConf, err, mhvtlTarget, fabricsConf)
	}
	foreign, err := h.foreignTargets(wwns)
	if err != nil {
		return err
	}
	if len(foreign) > 0 {
		return &foreignStart{wwns: foreign, err: refuse(ErrInvalid, "%s names iSCSI target %s, which exists in configfs and mhvtl-fabrics does not own (not in %s): starting %s with %s would take it over, remove the ACLs and LUNs it does not list, and delete it on unbind; remove that target first, or stop exporting it in %s (iSCSI unbind)",
			fabricsConf, strings.Join(foreign, ", "), h.cfg.FabricsState, FabricsUnit, mhvtlTarget, fabricsConf)}
	}
	return nil
}

// foreignStart is checkTargetFabrics' refusal (err) for the foreign
// targets it found (wwns), as against one where it could not tell.
type foreignStart struct {
	wwns []string
	err  error
}

func (e *foreignStart) Error() string { return e.err.Error() }
func (e *foreignStart) Unwrap() error { return e.err }

// foreignTargets returns the names of wwns that exist in configfs as
// targets mhvtl-fabrics' state file does not list. The state file is read
// only when one of them exists.
func (h *Helper) foreignTargets(wwns []string) ([]string, error) {
	var foreign []string
	var owned map[string]bool
	for _, wwn := range wwns {
		st, err := os.Lstat(filepath.Join(h.cfg.TargetRoot, "iscsi", wwn))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return nil, err
		case !st.IsDir():
			continue
		}
		if owned == nil {
			list, err := fabricsOwned(h.cfg.FabricsState)
			if err != nil {
				return nil, fmt.Errorf("%s exists in configfs and the state file cannot be read to tell whether mhvtl-fabrics owns it: %w", wwn, err)
			}
			owned = map[string]bool{}
			for _, o := range list {
				owned[o] = true
			}
		}
		if !owned[wwn] {
			foreign = append(foreign, wwn)
		}
	}
	return foreign, nil
}

// fabricsForeign is a reload the helper did not run: fabrics.conf as it is
// on disk (a restored file, or the one a crash recovery or the marker's
// retry finds) plans targets that exist in configfs and mhvtl-fabrics does
// not own, which the reload would adopt (checkForeignTargets).
type fabricsForeign struct {
	wwns  []string
	state string
}

func (e *fabricsForeign) Error() string {
	return fmt.Sprintf("%s not reloaded: %s names iSCSI target %s, which exists in configfs and mhvtl-fabrics does not own (not in %s); a reload would take it over, remove the ACLs and LUNs it does not list, and delete it on unbind",
		FabricsUnit, fabricsConf, strings.Join(e.wwns, ", "), e.state)
}

// foreignOnDisk runs the foreign-target check on fabrics.conf and
// device.conf as they are on disk, right before the helper reloads the
// unit with them. A file that does not exist creates no target. Its caller
// does not reload a file with problems (diskProblems), which mhvtl-fabrics
// should refuse before it touches configfs (load,
// https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/cmd/mhvtl-fabrics.c#L80-L118);
// such a file is still checked here, for every name it could give
// (OwnershipWWNs), and refused when one cannot be told. So is a
// device.conf upstream may read differently from the model.
func (h *Helper) foreignOnDisk() error {
	fc, err := readTarget(h.cfg.ConfigDir, fabricsConf)
	if err != nil || !fc.exists {
		return err
	}
	dc, err := readTarget(h.cfg.ConfigDir, deviceConf)
	if err != nil {
		return err
	}
	wwns, err := conffile.ParseFabricsConf(fc.data).OwnershipWWNs(conffile.ParseDeviceConf(dc.data))
	if err != nil {
		return fmt.Errorf("%s not reloaded: cannot tell which iSCSI targets it would create from %s (%w)", FabricsUnit, fabricsConf, err)
	}
	foreign, err := h.foreignTargets(wwns)
	if err != nil {
		return err
	}
	if len(foreign) > 0 {
		return &fabricsForeign{wwns: foreign, state: h.cfg.FabricsState}
	}
	return nil
}

// fabricsAction decides how the edited file gets applied, from the state
// of mhvtl-fabrics.service and mhvtl.target. curBroken is set when the
// current file has plan problems, which the edit removes: a failed unit
// most likely failed on them, and an inactive one (stopped, or reset after
// failing) could not have started with them; either is started with the
// file that has none. after, when not "", is the unit's ActiveState the
// marker's retry leaves, for a plan, which does not run it.
func (h *Helper) fabricsAction(ctx context.Context, existed, curBroken bool, after string) (string, error) {
	out, err := h.cfg.Systemctl(ctx, "show", "--property=LoadState,ActiveState,CanReload", FabricsUnit, targetUnit)
	if err != nil {
		return "", fmt.Errorf("systemctl show: %w", err)
	}
	units, err := showBlocks(out, 2)
	if err != nil {
		return "", err
	}
	fab, target := units[0], units[1]
	if after != "" {
		fab["ActiveState"] = after
	}
	if fab["LoadState"] != "loaded" {
		return "", refuse(ErrFabricsUnit, "%s is %s: install mhVTL's TCMU package (mhvtl-tcmu)", FabricsUnit, orUnknown(fab["LoadState"]))
	}
	if fab["CanReload"] != "yes" {
		return "", refuse(ErrFabricsUnit, "%s has no ExecReload: install mhvtl-control's drop-in mhvtl-fabrics.service.d/50-mhvtl-control-reload.conf and run systemctl daemon-reload", FabricsUnit)
	}
	switch st := fab["ActiveState"]; st {
	case "active":
		return FabricsReload, nil
	case "inactive", "failed":
		// A failed first start leaves the unit failed and its file
		// removed by the rollback: systemctl start then replaces the
		// failed state, as start does for an inactive unit, now that the
		// file exists again for ConditionPathExists.
		switch {
		case st == "failed" && existed && !curBroken:
			// The failed run's ExecStopPost=mhvtl-fabrics remove took its
			// targets down, so no session is up.
			return "", refuse(ErrFabricsState, "%s failed; check journalctl -u %s, fix the cause, then systemctl restart %s, which starts it again and removes any target the failed run left behind", FabricsUnit, FabricsUnit, FabricsUnit)
		case target["ActiveState"] != "active":
			return FabricsDeferred, nil
		case !existed || st == "failed" || curBroken:
			return FabricsStart, nil
		default:
			return "", refuse(ErrFabricsState, "%s is stopped while %s runs and %s exists; check journalctl -u %s, then systemctl start %s", FabricsUnit, targetUnit, fabricsConf, FabricsUnit, FabricsUnit)
		}
	default:
		return "", refuse(ErrFabricsState, "%s is %s; try again when it settles", FabricsUnit, orUnknown(st))
	}
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

// showBlocks parses systemctl show output for n units into one map per
// unit, in order.
func showBlocks(out []byte, n int) ([]map[string]string, error) {
	var units []map[string]string
	for _, b := range bytes.Split(out, []byte("\n\n")) {
		if len(bytes.TrimSpace(b)) == 0 {
			continue
		}
		m := map[string]string{}
		for _, line := range strings.Split(string(b), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				m[k] = v
			}
		}
		units = append(units, m)
	}
	if len(units) != n {
		return nil, fmt.Errorf("systemctl show: %d units in the answer, asked for %d", len(units), n)
	}
	return units, nil
}

// fabricsStop stops the unit; ExecStopPost=mhvtl-fabrics remove removes
// its targets.
const fabricsStop = "stop"

// runFabrics runs systemctl reload, start or stop on the unit, and on no
// other, bounded by fabricsTimeout. A failed run is a *fabricsRunError.
func (h *Helper) runFabrics(ctx context.Context, action string) error {
	switch action {
	case FabricsReload, FabricsStart, fabricsStop:
	default:
		return fmt.Errorf("systemctl %s %s: not a fabrics action", action, FabricsUnit)
	}
	ctx, cancel := context.WithTimeout(ctx, fabricsTimeout)
	defer cancel()
	if _, err := h.cfg.Systemctl(ctx, action, FabricsUnit); err != nil {
		return &fabricsRunError{verb: action, status: runStatus(err), detail: "systemctl " + action + " " + FabricsUnit + ": " + errText(err)}
	}
	return nil
}

// fabricsLogs is where a fabrics failure's own output is: no answer quotes
// it (fabricsRunError).
const fabricsLogs = "see journalctl -u " + FabricsUnit + " and the audit log /var/lib/mhvtl-control-apply/audit.jsonl"

// fabricsRunError is a failed systemctl reload, start or stop of
// mhvtl-fabrics.service. Its message says only which verb failed and how
// it ended (runStatus): what systemctl and the unit print may quote
// fabrics.conf, its CHAP secrets and names a client chose included, and
// no masking of such text has held up (mhvtl-control#96). detail is that
// text, for the audit log only (auditDetail).
type fabricsRunError struct{ verb, status, detail string }

func (e *fabricsRunError) Error() string {
	return fmt.Sprintf("systemctl %s %s failed (%s)", e.verb, FabricsUnit, e.status)
}

// runStatus is how a failed command ended, in words that do not depend on
// what it printed: its exit status or signal, a timeout, or that it did
// not run to its end.
func runStatus(err error) string {
	var ee *exec.ExitError
	switch {
	case errors.As(err, &ee) && ee.ProcessState != nil:
		return ee.ProcessState.String()
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	}
	return "did not run to its end"
}

// auditDetail is the text from outside the helper that err's message
// leaves out, for the audit log: a *fabricsRunError's output or a
// *fabricsLeftover's state file. "" for any other error.
func auditDetail(err error) string {
	var re *fabricsRunError
	var lo *fabricsLeftover
	switch {
	case errors.As(err, &re):
		return re.detail
	case errors.As(err, &lo):
		return lo.detail
	}
	return ""
}

// rollBackFabrics restores fabrics.conf after a failed reload or start
// and has the targets follow the restored file (reconcileFabrics): apply
// is incremental, so the failed run may have changed some of them. It runs
// to its end even when ctx ends (the helper got SIGTERM during the reload
// or start). The intent is kept when the restore fails, so that recovery
// retries it. A failed reconcile answers fabrics_recovery_required, as
// configfs may then not match the file; reconcileFailed says what is kept
// for the retry. The answer quotes nothing the unit or systemctl printed,
// nor the unit's journal (fabricsRunError): that goes to the audit log
// only (Response.Detail), with the secrets of k's files masked.
func (h *Helper) rollBackFabrics(ctx context.Context, it *Intent, action string, runErr error, k fabricsKnown) (resp Response) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), fabricsTimeout)
	defer cancel()
	resp = Response{Result: ResultRolledBack, Error: ErrFabricsApply, FailedUnit: FabricsUnit, FabricsAction: action}
	msg := runErr.Error()
	details := []string{auditDetail(runErr)}
	if h.cfg.JournalTail != nil {
		if tail, err := h.cfg.JournalTail(ctx, FabricsUnit); err == nil {
			details = append(details, "journalctl -u "+FabricsUnit+":\n"+string(tail))
		}
	}
	defer func() { resp.Detail = k.audit(details...) }()
	conflicts, err := h.restore(it)
	resp.Conflicts = conflicts
	if err != nil {
		resp.Result, resp.Error = ResultError, ErrInternal
		resp.Message = msg + "; restoring " + fabricsConf + ": " + err.Error() + "; " + fabricsLogs
		return resp
	}
	if len(conflicts) > 0 {
		msg += "; " + restoreConflicts(conflicts).Error()
	} else {
		msg += "; " + fabricsConf + " restored"
	}
	removed := h.newFabricsRemoved(it)
	note, err := h.reconcileFabrics(ctx, removed, k)
	if err != nil {
		details = append(details, auditDetail(err))
		resp.Result, resp.Error = ResultError, ErrFabricsState
		resp.Message = msg + "; " + h.reconcileFailed(err, removed) + "; " + fabricsLogs
		return resp
	}
	msg += "; " + note
	if err := h.removeIntent(); err != nil {
		msg += "; " + err.Error()
	}
	resp.Message = msg + "; " + fabricsLogs
	return resp
}

// newFabricsRemoved reports whether the restore removed a fabrics.conf the
// apply had created: the intent records it as new, and it is gone.
func (h *Helper) newFabricsRemoved(it *Intent) bool {
	for _, f := range it.Files {
		if f.Name == fabricsConf && !f.Existed {
			cur, err := readTarget(h.cfg.ConfigDir, fabricsConf)
			return err == nil && !cur.exists
		}
	}
	return false
}

// reconcileFabrics has the targets follow fabrics.conf as it is now, and
// says what it did. An active unit is reloaded, or stopped when removed is
// set (the restore removed a file the apply had created): mhvtl-fabrics
// apply fails without fabrics.conf (load,
// https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/cmd/mhvtl-fabrics.c#L80-L83),
// while ExecStopPost=mhvtl-fabrics remove removes the targets
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/etc/mhvtl-fabrics.service.in#L20),
// and the unit was not running before that start. An inactive unit has no
// targets and is left alone, and so is a failed one unless mhvtl-fabrics'
// state file still lists targets: its ExecStopPost=remove can fail too
// ("remove left targets behind",
// https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/cmd/mhvtl-fabrics.c#L270-L276),
// and it then keeps the state file, which a clean remove deletes
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_cfs.c#L530-L551);
// that is a *fabricsLeftover. Any other state (a job still running) and a
// failed systemctl are errors: the targets may not follow the file. A
// reload is not run when the file would adopt a target mhvtl-fabrics does
// not own (a *fabricsForeign): a stop removes only owned targets. Nor is
// it run when the file has targets mhvtl-fabrics would not export against
// device.conf (diskProblems): apply would fail on them, and a marker would
// then refuse every iSCSI change, the unbind that removes them included;
// the file is left not applied, as a FabricsNotApplied apply leaves it. It
// runs to its end even when ctx ends. Its error quotes nothing from
// outside the helper: a failed systemctl is a *fabricsRunError, the state
// file a *fabricsLeftover, whose text from outside auditDetail gives.
// reconcileStep decides what it runs; k tells the state file's names a
// client knows.
func (h *Helper) reconcileFabrics(ctx context.Context, removed bool, k fabricsKnown) (string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), fabricsTimeout)
	defer cancel()
	verb, note, err := h.reconcileStep(ctx, removed, k)
	if err != nil || verb == "" {
		return note, err
	}
	if err := h.runFabrics(ctx, verb); err != nil {
		return "", fmt.Errorf("with it, %w too", err)
	}
	return note, nil
}

// reconcileStep is what reconcileFabrics runs, decided without acting: a
// verb (FabricsReload or fabricsStop) and the note that says it was done,
// or no verb and the note that says why, or the error that refuses. A
// plan (peekMarker) answers it, and an apply's retry runs it.
func (h *Helper) reconcileStep(ctx context.Context, removed bool, k fabricsKnown) (verb, note string, err error) {
	st, err := showProp(ctx, &h.cfg, FabricsUnit, "ActiveState")
	if err != nil {
		return "", "", err
	}
	switch st {
	case "failed":
		if owned, err := fabricsOwned(h.cfg.FabricsState); err != nil || len(owned) > 0 {
			lo := &fabricsLeftover{path: h.cfg.FabricsState, unreadable: err != nil}
			for _, o := range owned {
				if k.names[o] {
					lo.shown = append(lo.shown, o)
				} else {
					lo.others++
				}
			}
			lo.detail = h.cfg.FabricsState + " lists: " + strings.Join(owned, " ")
			if err != nil {
				lo.detail = "reading " + h.cfg.FabricsState + ": " + err.Error()
			}
			return "", "", lo
		}
		return "", FabricsUnit + " is " + st + ", not reloaded", nil
	case "inactive":
		return "", FabricsUnit + " is " + st + ", not reloaded", nil
	case "active":
	default:
		return "", "", &fabricsBusy{state: orUnknown(st)}
	}
	if removed {
		return fabricsStop, "stopped " + FabricsUnit + ", which removed its targets: it ran only for the start that failed", nil
	}
	ps, err := h.diskProblems()
	if err != nil {
		return "", "", err
	}
	if len(ps) > 0 {
		return "", fmt.Sprintf("%s not reloaded: %s has targets mhvtl-fabrics would not export (%s), so its apply would fail; stop exporting them or fix device.conf, and the change that leaves none applies the file",
			FabricsUnit, fabricsConf, strings.Join(ps, "; ")), nil
	}
	if err := h.foreignOnDisk(); err != nil {
		return "", "", err
	}
	return FabricsReload, "reloaded " + FabricsUnit + " with it", nil
}

// diskProblems returns the problems mhvtl-fabrics apply would stop at in
// fabrics.conf and device.conf as they are on disk: a line it cannot
// parse, or a target it would not plan (conffile.FabricsConf.CheckPlan).
// A file that does not exist has none here: reconcileFabrics reloads only
// after a restore that left one.
func (h *Helper) diskProblems() ([]string, error) {
	fc, err := readTarget(h.cfg.ConfigDir, fabricsConf)
	if err != nil || !fc.exists {
		return nil, err
	}
	conf := conffile.ParseFabricsConf(fc.data)
	ps := conf.Problems
	if len(ps) == 0 {
		dc, err := readTarget(h.cfg.ConfigDir, deviceConf)
		if err != nil {
			return nil, err
		}
		ps = conf.CheckPlan(conffile.ParseDeviceConf(dc.data))
	}
	var msgs []string
	for _, p := range ps {
		msgs = append(msgs, p.Error())
	}
	return msgs, nil
}

// fabricsBusy is a unit in a state other than active, inactive or failed:
// a job (the timed-out reload, a start or stop) still runs, and the
// targets follow whatever file that job read.
type fabricsBusy struct{ state string }

func (e *fabricsBusy) Error() string { return FabricsUnit + " is " + e.state }

// reconcileFailed answers a reconcile that failed after the file restore
// succeeded, and decides what the helper keeps for the retry:
//
//   - a *fabricsLeftover: nothing (dropForLeftovers);
//   - a *fabricsBusy unit: the intent, so that the next request's recovery
//     reconciles once the job ends; recovery then only reads the unit's
//     state while it stays busy;
//   - any other error (the reload or stop of the restored file failed):
//     the fabrics marker, and the intent is removed. A kept intent would
//     make every request, config applies and service actions included,
//     run the reload again first, each up to fabricsTimeout, and fail. The
//     marker is read only by fabrics ops (retryReconcile).
func (h *Helper) reconcileFailed(err error, removed bool) string {
	if msg, ok := h.dropForLeftovers(err); ok {
		return msg
	}
	var busy *fabricsBusy
	if errors.As(err, &busy) {
		return reconcileAdvice(err, removed)
	}
	msg := markerAdvice(err, removed)
	if merr := h.markFabrics(removed); merr != nil {
		return msg + "; recording that failed (" + merr.Error() + "), so the intent is kept and the next helper request retries it"
	}
	if rerr := h.removeIntent(); rerr != nil {
		msg += "; " + rerr.Error()
	}
	return msg
}

// fabricsMarkerFile, in StateDir, records that a rollback restored
// fabrics.conf but could not make the targets follow it: configfs may not
// match the file. Only fabrics ops read it. It holds for the boot it was
// written in: configfs starts empty at boot, and mhvtl-fabrics.service
// applies the file when mhVTL starts.
const fabricsMarkerFile = "fabrics-reconcile.json"

type fabricsMarker struct {
	V     int       `json:"v"`
	Since time.Time `json:"since"`
	// BootID is the boot the marker was written in
	// (/proc/sys/kernel/random/boot_id).
	BootID string `json:"boot_id"`
	// Removed: the restore removed a fabrics.conf the apply had created,
	// and the reconcile is a stop.
	Removed bool `json:"removed"`
}

func (h *Helper) markFabrics(removed bool) error {
	boot, err := h.bootID()
	if err != nil {
		return err
	}
	b, err := json.Marshal(fabricsMarker{V: Version, Since: h.cfg.Now().UTC(), BootID: boot, Removed: removed})
	if err != nil {
		return err
	}
	return conffile.WriteAtomic(h.cfg.StateDir, fabricsMarkerFile, b, 0o600, -1, -1)
}

// liveMarker returns the marker of this boot, nil when there is none. A
// marker of an earlier boot is ignored, and removed when remove is set.
func (h *Helper) liveMarker(remove bool) (*fabricsMarker, error) {
	m, err := h.readFabricsMarker()
	if err != nil || m == nil {
		return nil, err
	}
	boot, err := h.bootID()
	if err != nil {
		return nil, err
	}
	if m.BootID == boot {
		return m, nil
	}
	if remove {
		return nil, h.clearFabricsMarker()
	}
	return nil, nil
}

// readFabricsMarker returns the marker, nil when there is none. It does
// not follow a symbolic link.
func (h *Helper) readFabricsMarker() (*fabricsMarker, error) {
	path := filepath.Join(h.cfg.StateDir, fabricsMarkerFile)
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return nil, err
	}
	var m fabricsMarker
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &m, nil
}

func (h *Helper) clearFabricsMarker() error {
	if err := os.Remove(filepath.Join(h.cfg.StateDir, fabricsMarkerFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return syncDir(h.cfg.StateDir)
}

// retryReconcile runs before a fabrics apply (a plan only reads the
// marker, peekMarker) while the fabrics marker exists: it has the targets follow fabrics.conf as it is now
// (reconcileFabrics) and removes the marker when that succeeds, an
// inactive unit included. A marker of an earlier boot is removed without a
// retry. Otherwise the op is refused with
// fabrics_recovery_required and the marker stays; a *fabricsLeftover
// removes it, as the state file then holds what to remove. Each retry is
// audited, as it may reload or stop the unit.
func (h *Helper) retryReconcile(ctx context.Context, rec *AuditRecord) error {
	m, err := h.liveMarker(true)
	if err != nil || m == nil {
		return err
	}
	cur, err := readTarget(h.cfg.ConfigDir, fabricsConf)
	if err != nil {
		return err
	}
	removed := markerStops(m, cur)
	k := h.fabricsKnown(cur.data)
	audit := AuditRecord{TS: h.cfg.Now(), Actor: rec.Actor, Peer: rec.Peer, Op: OpRecover, Result: ResultRecovered}
	note, err := h.reconcileFabrics(ctx, removed, k)
	detail := k.audit(auditDetail(err))
	var lo *fabricsLeftover
	switch {
	case err == nil:
		if err := h.clearFabricsMarker(); err != nil {
			return err
		}
		audit.Message = "an earlier rollback left configfs possibly out of step with " + fabricsConf + ": " + note
		h.audit(audit)
		return nil
	case errors.As(err, &lo):
		err = errors.Join(&refusal{code: ErrFabricsState, msg: lo.Error(), detail: detail}, h.clearFabricsMarker())
	default:
		err = &refusal{code: ErrFabricsState, msg: "an earlier rollback restored " + fabricsConf + " but could not make the targets follow it, and retrying failed: " + markerAdvice(err, removed), detail: detail}
	}
	audit.Result, audit.Error, audit.Message, audit.Detail = ResultError, ErrFabricsState, err.Error(), detail
	h.audit(audit)
	return err
}

// peekMarker is retryReconcile for a plan, which changes nothing but
// answers: "" without the marker; with it, a note of what the apply's
// retry does (reconcileStep), and that verb ("" when it runs none). When
// the retry would be refused, a foreign target included, the plan is
// refused the same way, with fabrics_recovery_required.
func (h *Helper) peekMarker(ctx context.Context) (note, verb string, err error) {
	m, err := h.liveMarker(false)
	if err != nil || m == nil {
		return "", "", err
	}
	cur, err := readTarget(h.cfg.ConfigDir, fabricsConf)
	if err != nil {
		return "", "", err
	}
	removed := markerStops(m, cur)
	k := h.fabricsKnown(cur.data)
	verb, why, err := h.reconcileStep(ctx, removed, k)
	var lo *fabricsLeftover
	switch {
	case errors.As(err, &lo):
		return "", "", &refusal{code: ErrFabricsState, msg: lo.Error(), detail: k.audit(lo.detail)}
	case err != nil:
		return "", "", refuse(ErrFabricsState, "%s", "an earlier rollback restored "+fabricsConf+" but could not make the targets follow it, and applying a change would retry that first: "+markerAdvice(err, removed))
	case verb == "":
		return fmt.Sprintf("an earlier rollback restored %s but could not make the targets follow it: applying this change first checks again, finds that %s, and clears that record", fabricsConf, why), "", nil
	}
	return fmt.Sprintf("an earlier rollback restored %s but could not make the targets follow it: applying this change first runs systemctl %s %s again, and is refused if that fails", fabricsConf, verb, FabricsUnit), verb, nil
}

// markerStops reports whether the marker's retry is a stop: the rollback
// removed a fabrics.conf the apply had created (m.Removed) and there is
// still none. When the file exists again, someone wrote it since (and
// likely started the unit with it): the retry reloads, which makes the
// targets follow that file, rather than stop the unit and remove them.
func markerStops(m *fabricsMarker, cur fileState) bool { return m.Removed && !cur.exists }

// fabricsLeftover is a failed mhvtl-fabrics.service whose state file
// lists targets, or cannot be read (unreadable): they may still be
// exported. Its message names only the listed targets a client knows
// (shown, fabricsKnown) and counts the others: a name left from a file a
// failed apply rolled back may hold anything, and the state file and its
// read error are text from outside the helper. detail has them, for the
// audit log.
type fabricsLeftover struct {
	path       string
	shown      []string
	others     int
	unreadable bool
	detail     string
}

func (e *fabricsLeftover) Error() string {
	names := e.shown
	if e.others > 0 {
		names = append(append([]string(nil), names...), fmt.Sprintf("%d other target(s)", e.others))
	}
	what := "lists targets the failed run exported (" + strings.Join(names, ", ") + ")"
	if e.unreadable {
		what = "cannot be read, so targets the failed run exported may remain"
	}
	return fmt.Sprintf("%s failed and its state file %s %s: they stay exported until systemctl restart %s, whose apply removes the owned targets %s no longer names, or mhvtl-fabrics remove",
		FabricsUnit, e.path, what, FabricsUnit, fabricsConf)
}

// dropForLeftovers answers a reconcile that found a *fabricsLeftover: the
// intent is removed rather than kept for the next request to retry, as the
// state file, not the intent, holds what to remove, and a kept intent
// would block every request. ok is false for any other error.
func (h *Helper) dropForLeftovers(err error) (msg string, ok bool) {
	var lo *fabricsLeftover
	if !errors.As(err, &lo) {
		return "", false
	}
	msg = lo.Error() + "; the helper removed its intent rather than keep it for the next request: the state file holds what to remove"
	if err := h.removeIntent(); err != nil {
		msg += "; " + err.Error()
	}
	return msg, true
}

// fabricsMaxOwned is the size of struct owned's list: FAB_MAX_TARGETS * 2
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_cfs.c#L410-L413,
// include/fabrics.h L28).
const fabricsMaxOwned = 32 * 2

// fabricsOwned reads mhvtl-fabrics' state file as state_read does
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_cfs.c#L435-L448):
// fscanf "%31s %223s" pairs, at most fabricsMaxOwned, each kept when its
// fabric is "iscsi" and its name neither starts with '.' nor holds a '/'.
// Since mhVTL f80b2ec (markh794/mhvtl#376) state_read
// (https://github.com/markh794/mhvtl/blob/f80b2ec6ada6d836d15e82e0bd913c26b19c18a4/usr/fabrics_cfs.c#L468-L487)
// no longer asks for a valid iSCSI name, so that a target created under
// the looser name rules of earlier versions (such as "iqn.x") is still
// found and removed. A name
// that is empty up to a NUL is skipped and does not count toward
// fabricsMaxOwned, as state_read does since mhVTL commit 80ed520
// ("mhvtl-fabrics: never own an empty target name", the wwn[0] check): it
// names no target. Like open_nofollow it does not follow a symlink. A file
// that does not exist owns nothing; any other error opening or reading it
// is returned.
func fabricsOwned(path string) ([]string, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	p := 0
	// word is one %Ns conversion: white space skipped, then up to width
	// bytes that are not white space. C compares it only up to a NUL.
	word := func(width int) (string, bool) {
		for p < len(data) && isCSpaceByte(data[p]) {
			p++
		}
		if p == len(data) {
			return "", false
		}
		start := p
		for p < len(data) && p-start < width && !isCSpaceByte(data[p]) {
			p++
		}
		w, _, _ := strings.Cut(string(data[start:p]), "\x00")
		return w, true
	}
	var owned []string
	for len(owned) < fabricsMaxOwned {
		fabric, ok := word(31)
		if !ok {
			break
		}
		wwn, ok := word(223)
		if !ok {
			break
		}
		if fabric == "iscsi" && wwn != "" && wwn[0] != '.' && !strings.Contains(wwn, "/") {
			owned = append(owned, wwn)
		}
	}
	return owned, nil
}

// isCSpaceByte is C's isspace in the "C" locale.
func isCSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\v' || c == '\f' || c == '\r'
}

// reconcileAdvice is the message of a reconcile that failed: what to run
// by hand, and that the next helper request retries it.
func reconcileAdvice(err error, removed bool) string {
	verb := FabricsReload
	if removed {
		verb = fabricsStop
	}
	return fmt.Sprintf("%v; configfs may not match %s: check journalctl -u %s, then systemctl %s %s; the next helper request retries it",
		err, fabricsConf, FabricsUnit, verb, FabricsUnit)
}

// markerAdvice is the message of a reconcile that failed with the fabrics
// marker recorded: what to check, what clears the marker, and that only
// fabrics requests wait for it.
func markerAdvice(err error, removed bool) string {
	var foreign *fabricsForeign
	if errors.As(err, &foreign) {
		return fmt.Sprintf("%v; remove that target from configfs, or change %s by hand so that it no longer names it: the next iSCSI change retries the reload first and is refused while the target is there; this is cleared when that retry succeeds or finds the unit stopped, or by a reboot; other requests go ahead",
			err, fabricsConf)
	}
	verb := FabricsReload
	if removed {
		verb = fabricsStop
	}
	return fmt.Sprintf("%v; configfs may not match %s: check journalctl -u %s and fix the cause; the next iSCSI change retries systemctl %s %s first and is refused while it fails; this is cleared when that retry succeeds or finds the unit stopped, or by a reboot; other requests go ahead",
		err, fabricsConf, FabricsUnit, verb, FabricsUnit)
}

// errText is err with the stderr of a failed command, which Output keeps
// in the *exec.ExitError: a fabricsRunError's detail, for the audit log.
func errText(err error) string {
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(bytes.TrimSpace(ee.Stderr)) > 0 {
		return err.Error() + ": " + strings.TrimSpace(string(ee.Stderr))
	}
	return err.Error()
}

// fabricsDiff is conffile.FabricsDiff with every secret of either file
// masked in every line, as a hand-written comment may quote one, capped
// like auditFiles' diffs.
func fabricsDiff(before, after []byte) (string, bool) {
	d := conffile.MaskSecrets(conffile.FabricsDiff(before, after), fabricsSecrets(before, after))
	if len(d) > maxDiff {
		return d[:maxDiff], true
	}
	return d, false
}

// fabricsKnown is what a fabrics answer may tell of mhvtl-fabrics' state
// file, and what the audit log masks, for the files of the answer: the
// file a client could read before (the one the request edits, or the one
// a rollback or recovery restored) and the files a request brought (the
// edit, or the half-applied file a recovery finds). names are the names a
// client sets or derives from them: their clear values
// (conffile.FabricsClearValues) and every target name the ownership checks
// may name against device.conf as it is on disk
// (conffile.FabricsConf.OwnershipWWNs). A state-file name equal to one of
// them is shown: the client knows it already, whatever it holds. secrets
// are the files' CHAP secrets, which the audit log's text from outside
// the helper masks.
type fabricsKnown struct {
	secrets []string
	names   map[string]bool
}

func (h *Helper) fabricsKnown(files ...[]byte) fabricsKnown {
	k := fabricsKnown{secrets: fabricsSecrets(files...), names: map[string]bool{}}
	var dev *conffile.DeviceConf
	if dc, err := readTarget(h.cfg.ConfigDir, deviceConf); err == nil {
		dev = conffile.ParseDeviceConf(dc.data)
	}
	for _, f := range files {
		for _, v := range conffile.FabricsClearValues(f) {
			k.names[v] = true
		}
		if dev == nil {
			continue
		}
		if wwns, err := conffile.ParseFabricsConf(f).OwnershipWWNs(dev); err == nil {
			for _, w := range wwns {
				k.names[w] = true
			}
		}
	}
	return k
}

// audit joins the non-empty texts from outside the helper for the audit
// log (Response.Detail), with the files' secrets masked: no client reads
// the log, so a mask there tells no one whether a guess was right.
func (k fabricsKnown) audit(texts ...string) string {
	var out []string
	for _, t := range texts {
		if t != "" {
			out = append(out, t)
		}
	}
	return conffile.MaskSecrets(strings.Join(out, "\n"), k.secrets)
}

// fabricsSecrets lists the CHAP secret values of both files, for the audit
// diff.
func fabricsSecrets(files ...[]byte) []string {
	var out []string
	for _, f := range files {
		out = append(out, conffile.FabricsSecrets(f)...)
	}
	return out
}
