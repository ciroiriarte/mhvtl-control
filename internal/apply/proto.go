package apply

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
	"unicode"

	"mhvtl-control/internal/validate"
)

// Request limits (plan 3.2, proto.go).
const (
	// MaxRequest bounds the whole request as sent, content in base64
	// included.
	MaxRequest = 1 << 20
	// MaxFiles bounds the files written plus the files deleted.
	MaxFiles = 64
	// MaxFileSize bounds one file's content, and a file read from the
	// configuration directory.
	MaxFileSize = 256 << 10
	// maxActor bounds the free-text actor recorded in the audit.
	maxActor = 256
)

// Version is the protocol version, Request.V and Response.V.
const Version = 1

// Operations. A request is one JSON object on its own connection, and the
// answer one JSON object back on it. Every op goes through the same peer
// check (CheckPeer). hello and units answer before exclusive.lock, so they
// never wait behind an apply, and are not audited; plan, apply, recover,
// service_plan and service take the lock and are audited.
const (
	// OpHello reports the helper's state and changes nothing.
	OpHello = "hello"
	// OpPlan checks a change set and reports what an apply would do.
	OpPlan = "plan"
	// OpApply checks and applies a change set.
	OpApply = "apply"
	// OpRecover recovers an apply that died, and does nothing else.
	OpRecover = "recover"
	// OpUnits reports the ActiveState of each library's vtllibrary@
	// instance (Response.LibraryStates), and the state of mhvtl.target, its
	// support units and every vtllibrary@ and vtltape@ instance of
	// device.conf (Response.UnitStates). It changes nothing. The daemon's
	// unit keeps it away from systemd, so it asks here whether a library
	// runs. It takes no input but its name: the libraries are those of the
	// helper's own device.conf. Its one systemctl call is bounded
	// (unitsTimeout), and a unit an apply is stopping or starting shows as
	// deactivating or activating.
	OpUnits = "units"
	// OpServicePlan checks a service action on one library (Action,
	// Library) or on mhvtl.target (Action, Target) and reports what it
	// would do, as plan does for a change set; OpService checks and carries
	// it out (mhvtl-control#14). Both
	// take the lock; service is audited as "service:<action>", and a
	// service_plan only when it is refused.
	OpServicePlan = "service_plan"
	OpService     = "service"
	// OpFabricsPlan checks a new fabrics.conf (one File, nothing else) and
	// reports how mhvtl-fabrics.service would apply it (FabricsAction);
	// OpFabrics writes it root:root 0600 and reloads or starts the unit,
	// restoring the file when that fails (fabrics.go, mhvtl-control#6).
	// Both take the lock; fabrics is audited with a diff whose CHAP
	// secrets are masked, and a fabrics_plan only when it is refused.
	OpFabricsPlan = "fabrics_plan"
	OpFabrics     = "fabrics"
	// OpFabricsStatus reports what mhvtl-fabrics status prints
	// (Response.FabricsStatus), run as root: the iSCSI targets and, with FC
	// records, the FC ports (schema 2, mhvtl-fabrics(1)). It changes
	// nothing, takes no input but its name, no lock, and is not audited,
	// as units; its one mhvtl-fabrics call is bounded
	// (fabricsStatusTimeout).
	OpFabricsStatus = "fabrics_status"
)

// Service actions. A restart and a stop run the apply sequence on the
// library's units with no file changed but the placement: guardedStop,
// the live placement merged into library_contents.<N> and written if it
// changed, then for a restart the start held offline. A stop leaves the
// units down, not disabled: they start again at boot. A start of a
// library that is not running starts its units held offline, with no
// guardedStop and no write. On the target, a restart and a stop do the
// same for every library and standalone drive, then stop mhvtl.target
// and, for a restart, start its support units, the instances and the
// target again; a start is systemctl start mhvtl.target.
const (
	ActionRestart = "restart"
	ActionStop    = "stop"
	ActionStart   = "start"
)

// Request is one call to the helper: a JSON object, decoded strictly.
type Request struct {
	V  int    `json:"v"`
	Op string `json:"op"`
	// Files are the files to write, whole.
	Files []File `json:"files,omitempty"`
	// Delete are the files to remove: only a library_contents.<N> whose
	// library the new device.conf no longer has.
	Delete []Delete `json:"delete,omitempty"`
	// Dispositions say where the cartridges leaving a library go
	// (validate.Disposition).
	Dispositions []validate.Disposition `json:"dispositions,omitempty"`
	// ExpectUnits are the units the daemon expects the apply to stop and
	// start. Each must be a vtllibrary@N or vtltape@N instance.
	ExpectUnits []string `json:"expect_units,omitempty"`
	// ForceToken is the confirmation of a forced apply (plan 3.4).
	ForceToken string `json:"force_token,omitempty"`
	// Actor says who asked, for the audit: the daemon's authenticated
	// user, or a description of the client.
	Actor string `json:"actor,omitempty"`
	// Action and Library, or Target, name a service op's action and what
	// it acts on: one library, or mhvtl.target with every library and
	// standalone drive. The helper derives the units from them.
	Action  string `json:"action,omitempty"`
	Library *int   `json:"library,omitempty"`
	Target  bool   `json:"target,omitempty"`
}

// File is a file to write. Content is base64 in JSON, so any bytes go
// through unchanged: mhVTL's files are not guaranteed to be UTF-8.
type File struct {
	Name string `json:"name"`
	// BaseSHA256 is the hex SHA-256 of the file the change was made
	// against; empty means the file must not exist yet.
	BaseSHA256 string `json:"base_sha256"`
	Content    []byte `json:"content"`
}

// Delete is a file to remove. BaseSHA256 is checked as for a File, so a
// file edited by hand since it was read is not removed.
type Delete struct {
	Name       string `json:"name"`
	BaseSHA256 string `json:"base_sha256"`
}

// Results.
const (
	// ResultOK answers hello, and recover when there was nothing to do.
	ResultOK = "ok"
	// ResultValidated answers a plan that passed every check.
	ResultValidated = "validated"
	// ResultRefused answers a request the helper will not carry out; Error
	// says why.
	ResultRefused = "refused"
	// ResultConflict answers a request whose base hash no longer matches
	// the file (the daemon's 409).
	ResultConflict = "conflict"
	// ResultInProgress answers while another apply (or the move-home CLI)
	// holds the helper's lock.
	ResultInProgress = "apply_in_progress"
	// ResultRecovered answers a request that found an apply that had died
	// and recovered it. Nothing else was done: the client must plan again.
	ResultRecovered = "recovered"
	// ResultError answers a failure that is not a refusal.
	ResultError = "error"
	// ResultApplied answers an apply that wrote the files and restarted
	// the units.
	ResultApplied = "applied"
	// ResultRolledBack answers an apply that failed after it stopped units
	// and put the configuration and units back as they were; Error says
	// why.
	ResultRolledBack = "rolled_back"
)

// States of a hello.
const (
	StateReady = "ready"
	// StateLegacyEnv: /etc/mhvtl/mhvtl-control.env exists, and the helper
	// refuses every change while it does.
	StateLegacyEnv = "legacy_env_blocks"
	// StateInProgress: an apply, a plan or the move-home CLI holds the
	// helper's lock.
	StateInProgress = "apply_in_progress"
	// StateIncomplete: an apply died and left its intent; the next plan,
	// apply or recover recovers it.
	StateIncomplete = "incomplete_apply"
	// StateIntentUnreadable: an apply died and left an intent.json the
	// helper cannot read or does not trust; every change is refused with
	// ErrIntentUnreadable until the operator recovers by hand.
	StateIntentUnreadable = "intent_unreadable"
)

// Response is the helper's answer.
type Response struct {
	V      int    `json:"v"`
	Result string `json:"result"`
	// State and Version answer hello.
	State   string `json:"state,omitempty"`
	Version string `json:"version,omitempty"`
	// LibraryStates answer units: the ActiveState of vtllibrary@N for
	// each library N of device.conf.
	LibraryStates map[int]string `json:"library_states,omitempty"`
	// UnitStates answer units: mhvtl.target, then its support units, then
	// the vtllibrary@ and vtltape@ instances in device.conf's order.
	UnitStates []UnitStatus `json:"unit_states,omitempty"`
	// Error is a machine-readable reason (one of the Err* codes) for
	// refused and error results; Message says it in words.
	Error   string `json:"error,omitempty"`
	Message string `json:"message,omitempty"`
	// File and CurrentSHA256 describe a conflict: the file and its hash
	// now, "" when it no longer exists.
	File          string  `json:"file,omitempty"`
	CurrentSHA256 *string `json:"current_sha256,omitempty"`
	// Findings are the validation results of a plan or a refused apply.
	Findings *validate.Result `json:"findings,omitempty"`
	// Units are the instances the apply stops or starts, as the helper
	// derives them (expect_units must equal this set); Notes say what
	// applies without a restart. A plan refused with drive_loaded lists
	// the units of the forced apply: with the vtltape@ of each drive it
	// would unload, which the force token binds.
	Units []string `json:"units,omitempty"`
	Notes []string `json:"notes,omitempty"`
	// Conflicts are the files a recovery left alone because they changed
	// after the apply died.
	Conflicts []Conflict `json:"conflicts,omitempty"`
	// RollbackDir is, for a recovery, the directory holding copies of the
	// files as they were before the interrupted apply.
	RollbackDir string `json:"rollback_dir,omitempty"`
	// ForceToken answers a plan refused only for drive_loaded: an apply of
	// the same change with it unloads those drives (plan 3.4). It expires
	// at ForceExpires.
	ForceToken   string     `json:"force_token,omitempty"`
	ForceExpires *time.Time `json:"force_expires,omitempty"`
	// ForcedUnloads are the cartridges a forced apply, or a rollback,
	// unloaded, with the slot each went to.
	ForcedUnloads []ForcedUnload `json:"forced_unloads,omitempty"`
	// Warnings are what the apply did that may not be meant: a Slot
	// cartridge missing from its home, which mhvtl-media.service creates
	// blank at the library's start (mhvtl-control#43).
	Warnings []string `json:"warnings,omitempty"`
	// PlacementDrift is advisory: where READ ELEMENT STATUS after the
	// restart differs from the placement written. Hosts are online by
	// then, so a host move can cause it.
	PlacementDrift []string `json:"placement_drift,omitempty"`
	// FailedUnit, JournalTail, OrphanedMedia and Unplaced describe a
	// rollback: the unit whose start failed and its last journal lines,
	// the cartridges the apply created that the restored configuration
	// does not list (kept in their home), and the cartridges no slot of
	// the restored layout was free for (kept on the shelf). JournalTail is
	// given only for a unit whose journal cannot quote fabrics.conf
	// (journalTail); never for mhvtl-fabrics.service.
	FailedUnit    string   `json:"failed_unit,omitempty"`
	JournalTail   string   `json:"journal_tail,omitempty"`
	OrphanedMedia []string `json:"orphaned_media,omitempty"`
	Unplaced      []string `json:"unplaced,omitempty"`
	// FabricsAction answers the fabrics ops: reload, start, or none when
	// mhvtl.target is not running and the unit applies the file when it
	// starts.
	FabricsAction string `json:"fabrics_action,omitempty"`
	// FabricsStatus answers fabrics_status: the JSON mhvtl-fabrics status
	// printed, as it printed it.
	FabricsStatus json.RawMessage `json:"fabrics_status,omitempty"`
	// Detail is text from outside the helper that the answer leaves out,
	// such as what systemctl and mhvtl-fabrics.service printed when a
	// reload failed: it may quote fabrics.conf. It goes to the audit log
	// only, never to the client.
	Detail string `json:"-"`
}

// UnitStatus is a unit as systemctl show reports it. A unit systemd does
// not know has LoadState not-found and ActiveState inactive.
type UnitStatus struct {
	Name        string `json:"name"`
	LoadState   string `json:"load_state"`
	ActiveState string `json:"active_state"`
	SubState    string `json:"sub_state"`
	// Result is a service's last result ("success", "exit-code", ...); a
	// target has none.
	Result  string `json:"result,omitempty"`
	MainPID int    `json:"main_pid,omitempty"`
	// ActiveEnterMonotonicUS is CLOCK_MONOTONIC, in microseconds, when the
	// unit last entered the active state; 0 when it never did.
	ActiveEnterMonotonicUS uint64 `json:"active_enter_monotonic_us,omitempty"`
	// UptimeUS is how long an active unit has been active, from
	// ActiveEnterMonotonicUS and the helper's CLOCK_MONOTONIC; 0 when the
	// unit is not active or the clock could not be read.
	UptimeUS uint64 `json:"uptime_us,omitempty"`
}

// Conflict is a file a recovery did not restore.
type Conflict struct {
	File          string `json:"file"`
	CurrentSHA256 string `json:"current_sha256"`
}

// Error codes of refused and error results.
const (
	ErrBadRequest     = "bad_request"
	ErrOversize       = "oversize"
	ErrName           = "name"
	ErrUnit           = "unit"
	ErrPeer           = "peer"
	ErrLegacyEnv      = "legacy_env"
	ErrConfigPath     = "config_path"
	ErrMhvtlConfKey   = "mhvtl_conf_key"
	ErrMhvtlConfValue = "mhvtl_conf_value"
	// ErrMhvtlConfDerived: the new mhvtl.conf is not the current one with
	// only editable values changed (DeriveMhvtlConf).
	ErrMhvtlConfDerived = "mhvtl_conf_not_derived"
	ErrHomeForbidden    = "home_forbidden"
	ErrHomeInUse        = "home_in_use"
	// ErrBudget: the apply and its rollback would not fit in the helper's
	// RuntimeMaxSec= (plan 3.1).
	ErrBudget = "budget"
	// ErrBusy: the daemon holds apply.lock for a move or media write.
	ErrBusy = "busy"
	// ErrMoveHome: a mhvtl-move-home journal is planned or not settled.
	ErrMoveHome = "move_home_in_progress"
	// ErrDriveLoaded: a drive the apply stops holds a cartridge; a force
	// token overrides it.
	ErrDriveLoaded = "drive_loaded"
	// ErrForce: the force token is malformed, expired, used, or bound to
	// other values.
	ErrForce = "force_token"
	// ErrRaced: a library changed between the reads and the stop.
	ErrRaced = "raced"
	// ErrPersistMismatch: a trusted .persist disagrees with READ ELEMENT
	// STATUS (plan Q7); the apply rolled back keeping the .persist
	// placements.
	ErrPersistMismatch = "persist_mismatch"
	// ErrMedia: make_vtl_media cannot create the new cartridges right, or
	// did not.
	ErrMedia = "media"
	// ErrLive: the live placement could not be read.
	ErrLive = "live_state"
	// ErrStart: a unit did not start.
	ErrStart = "start_failed"
	// ErrUseRestart: a library start found vtllibrary@N running (plan
	// D6): restart the library instead, which brings its drives back with
	// it.
	ErrUseRestart = "use_restart"
	// ErrPlacement: the placement cannot be merged.
	ErrPlacement        = "placement"
	ErrNotWritable      = "not_writable"
	ErrInvalid          = "invalid"
	ErrInternal         = "internal"
	ErrIntentUnreadable = "intent_unreadable"
)

// refusal is a request the helper will not carry out.
type refusal struct {
	code, msg string
	// detail is Response.Detail.
	detail string
}

func (r *refusal) Error() string { return r.code + ": " + r.msg }

func refuse(code, format string, a ...any) error {
	return &refusal{code: code, msg: fmt.Sprintf(format, a...)}
}

// Refused returns the code and message of a refusal, for callers outside
// the helper that run its checks (DeriveMhvtlConf, CheckHomes).
func Refused(err error) (code, msg string, ok bool) {
	var r *refusal
	if !errors.As(err, &r) {
		return "", "", false
	}
	return r.code, r.msg, true
}

// DecodeRequest reads one request from r: at most MaxRequest bytes, no
// field the Request does not have, nothing after it but blanks, and within
// the limits. Every error is a refusal.
func DecodeRequest(r io.Reader) (*Request, error) {
	lr := &io.LimitedReader{R: r, N: MaxRequest + 1}
	dec := json.NewDecoder(lr)
	dec.DisallowUnknownFields()
	var req Request
	err := dec.Decode(&req)
	if err == nil {
		// Reads to EOF: the client half-closes after the request.
		if _, terr := dec.Token(); !errors.Is(terr, io.EOF) {
			err = errors.New("data after the request")
		}
	}
	if lr.N <= 0 {
		return nil, refuse(ErrOversize, "request larger than %d bytes", MaxRequest)
	}
	if err != nil {
		return nil, refuse(ErrBadRequest, "%v", err)
	}
	if req.V != Version {
		return nil, refuse(ErrBadRequest, "protocol version %d, want %d", req.V, Version)
	}
	switch req.Op {
	case OpHello, OpPlan, OpApply, OpRecover, OpUnits, OpFabricsStatus:
		if req.Action != "" || req.Library != nil || req.Target {
			return nil, refuse(ErrBadRequest, "%s takes no action, library or target", req.Op)
		}
	case OpServicePlan, OpService:
		if err := checkServiceRequest(&req); err != nil {
			return nil, err
		}
	case OpFabricsPlan, OpFabrics:
		if err := checkFabricsRequest(&req); err != nil {
			return nil, err
		}
	default:
		return nil, refuse(ErrBadRequest, "unknown op %q", req.Op)
	}
	if n := len(req.Files) + len(req.Delete); n > MaxFiles {
		return nil, refuse(ErrOversize, "%d files, at most %d", n, MaxFiles)
	}
	for _, f := range req.Files {
		if len(f.Content) > MaxFileSize {
			return nil, refuse(ErrOversize, "%q: %d bytes, at most %d", f.Name, len(f.Content), MaxFileSize)
		}
	}
	if len(req.Actor) > maxActor {
		return nil, refuse(ErrBadRequest, "actor longer than %d bytes", maxActor)
	}
	for _, c := range req.Actor {
		if !unicode.IsPrint(c) {
			return nil, refuse(ErrBadRequest, "actor has a non-printable character")
		}
	}
	return &req, nil
}
