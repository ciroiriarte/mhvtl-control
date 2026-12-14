package apply

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"mhvtl-control/internal/validate"
)

// fabrics_status answers what mhvtl-fabrics status prints, takes no lock,
// is not audited, and takes no input but its name.
func TestFabricsStatus(t *testing.T) {
	e := newEnv(t)
	const out = `{"schema":2,"targets":[],"stale":[],"fc_targets":[],"ports":[],"fc_stale":[],"warnings":[]}` + "\n"
	calls := 0
	e.cfg.FabricsStatus = func(context.Context) ([]byte, error) { calls++; return []byte(out), nil }
	e.rebuild()
	release := e.holdLock()
	resp := e.do(Request{Op: OpFabricsStatus})
	release()
	if resp.Result != ResultOK || string(resp.FabricsStatus) != out || calls != 1 {
		t.Errorf("fabrics_status: %+v, %d calls", resp, calls)
	}
	if l := e.auditLines(); l != nil {
		t.Errorf("fabrics_status was audited: %v", l)
	}
	// Over the socket the status is the JSON value itself, not a string.
	resp = serveOnce(t, e.h, `{"v":1,"op":"fabrics_status"}`)
	var probe struct {
		Schema int `json:"schema"`
	}
	if resp.Result != ResultOK || json.Unmarshal(resp.FabricsStatus, &probe) != nil || probe.Schema != 2 {
		t.Errorf("fabrics_status over the socket: %+v", resp)
	}
	for name, req := range map[string]Request{
		"files":        {Op: OpFabricsStatus, Files: []File{{Name: "fabrics.conf"}}},
		"delete":       {Op: OpFabricsStatus, Delete: []Delete{{Name: "library_contents.40"}}},
		"dispositions": {Op: OpFabricsStatus, Dispositions: []validate.Disposition{{Library: 10, Barcode: "E01001L8", To: "shelf"}}},
		"expect_units": {Op: OpFabricsStatus, ExpectUnits: []string{"vtllibrary@10.service"}},
		"force_token":  {Op: OpFabricsStatus, ForceToken: "x"},
	} {
		if resp := e.do(req); resp.Result != ResultRefused || resp.Error != ErrBadRequest || resp.FabricsStatus != nil {
			t.Errorf("fabrics_status with %s: %+v", name, resp)
		}
	}
	if _, err := DecodeRequest(strings.NewReader(`{"v":1,"op":"fabrics_status","library":10}`)); err == nil {
		t.Error("fabrics_status with a library decoded")
	}
}

// What mhvtl-fabrics status does wrong is an error naming only how it
// ended: its stderr and stdout may quote fabrics.conf.
func TestFabricsStatusErrors(t *testing.T) {
	defer func(d time.Duration) { fabricsStatusTimeout = d }(fabricsStatusTimeout)
	fabricsStatusTimeout = 50 * time.Millisecond
	exitErr := exec.Command("sh", "-c", "echo 'CHAP secret: hunter2hunter2' >&2; exit 1").Run()
	cases := []struct {
		name string
		run  func(context.Context) ([]byte, error)
		msg  string
	}{
		{"not installed", func(context.Context) ([]byte, error) {
			return nil, &exec.Error{Name: "mhvtl-fabrics", Err: exec.ErrNotFound}
		}, "not installed"},
		{"exit status", func(context.Context) ([]byte, error) { return []byte("{}"), exitErr }, "exit status 1; run it as root"},
		{"hung", func(ctx context.Context) ([]byte, error) { <-ctx.Done(); return nil, ctx.Err() }, "timed out"},
		{"not JSON", func(context.Context) ([]byte, error) {
			return []byte("fabrics.conf line 3: CHAP secret hunter2hunter2"), nil
		}, "did not print JSON"},
		{"too large", func(context.Context) ([]byte, error) {
			return []byte(`"` + strings.Repeat("a", maxFabricsStatus) + `"`), nil
		}, "more than"},
		{"other", func(context.Context) ([]byte, error) { return nil, errors.New("fork: hunter2hunter2") }, "did not run to its end"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.cfg.FabricsStatus = tc.run
			e.rebuild()
			resp := e.do(Request{Op: OpFabricsStatus})
			if resp.Result != ResultError || resp.Error != ErrFabricsStatus || !strings.Contains(resp.Message, tc.msg) || resp.FabricsStatus != nil {
				t.Errorf("%+v, want %q", resp, tc.msg)
			}
			if strings.Contains(resp.Message, "hunter2") {
				t.Errorf("message quotes the output: %q", resp.Message)
			}
		})
	}
	e := newEnv(t)
	e.cfg.FabricsStatus = nil
	e.rebuild()
	if resp := e.do(Request{Op: OpFabricsStatus}); resp.Result != ResultError || resp.Error != ErrFabricsStatus {
		t.Errorf("without FabricsStatus: %+v", resp)
	}
}

// The installed command reads the configuration directory's files.
func TestRunFabricsStatusArgs(t *testing.T) {
	cfg := DefaultConfig("/etc/mhvtl", "test")
	if cfg.FabricsStatus == nil {
		t.Fatal("no FabricsStatus")
	}
	// Run with a PATH holding no mhvtl-fabrics: the command is looked up,
	// not run from a fixed path.
	t.Setenv("PATH", t.TempDir())
	if _, err := cfg.FabricsStatus(context.Background()); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("err = %v, want not found", err)
	}
}
