package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mhvtl-control/internal/apply"
)

// statusFixture is one of internal/transports' mhvtl-fabrics status
// fixtures.
func statusFixture(t *testing.T, name string) json.RawMessage {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "transports", "testdata", "fabrics-status", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// fabricsStatusEnv is newWriteEnv with a helper answering fabrics_status
// with answer.
func fabricsStatusEnv(t *testing.T, answer apply.Response) *writeEnv {
	t.Helper()
	e := newWriteEnv(t, nil)
	e.h.answer = func(req apply.Request) apply.Response {
		if req.Op != apply.OpFabricsStatus {
			t.Errorf("unexpected op %q", req.Op)
		}
		return answer
	}
	return e
}

type fabricsStatusBody struct {
	Available bool            `json:"available"`
	Reason    string          `json:"reason"`
	Schema    int             `json:"schema"`
	Targets   json.RawMessage `json:"targets"`
	Ports     []struct {
		WWPN           string  `json:"wwpn"`
		Driver         *string `json:"driver"`
		LinkState      *string `json:"link_state"`
		Speed          *string `json:"speed"`
		Enabled        bool    `json:"enabled"`
		Degraded       bool    `json:"degraded"`
		DegradedReason *string `json:"degraded_reason"`
		ACLs           []struct {
			Name           string `json:"name"`
			LoggedIn       *bool  `json:"logged_in"`
			MappedLUNCount int    `json:"mapped_lun_count"`
		} `json:"acls"`
	} `json:"ports"`
}

func TestFabricsStatusSchema2(t *testing.T) {
	e := fabricsStatusEnv(t, apply.Response{Result: apply.ResultOK, FabricsStatus: statusFixture(t, "schema2-two-ports.json")})
	rec := e.call(http.MethodGet, "/api/v1/transports/fabrics/status", nil)
	b := decodeBody[fabricsStatusBody](t, rec)
	if rec.Code != http.StatusOK || !b.Available || b.Schema != 2 || len(b.Ports) != 2 || string(b.Targets) != "[]" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	q := b.Ports[0]
	if q.WWPN != "21:00:00:24:ff:00:00:01" || *q.Driver != "qla2xxx" || *q.LinkState != "Online" || *q.Speed != "16 Gbit" ||
		!q.Enabled || q.Degraded || len(q.ACLs) != 2 || q.ACLs[1].MappedLUNCount != 5 || !*q.ACLs[1].LoggedIn {
		t.Errorf("port: %+v", q)
	}
	if b.Ports[1].ACLs[0].LoggedIn != nil {
		t.Errorf("efct logged_in: %+v", b.Ports[1].ACLs[0])
	}
}

func TestFabricsStatusSchema1(t *testing.T) {
	e := fabricsStatusEnv(t, apply.Response{Result: apply.ResultOK, FabricsStatus: statusFixture(t, "schema1-iscsi.json")})
	rec := e.call(http.MethodGet, "/api/v1/transports/fabrics/status", nil)
	b := decodeBody[fabricsStatusBody](t, rec)
	if rec.Code != http.StatusOK || !b.Available || b.Schema != 1 || b.Ports == nil || len(b.Ports) != 0 || !strings.Contains(string(b.Targets), `"id":30`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

// What cannot be had or read is available false with a reason, never an
// error status: the dashboard shows the reason in the map.
func TestFabricsStatusUnavailable(t *testing.T) {
	for name, tc := range map[string]struct {
		resp   apply.Response
		reason string
	}{
		"schema 3":     {apply.Response{Result: apply.ResultOK, FabricsStatus: statusFixture(t, "schema3.json")}, "unsupported mhvtl-fabrics status schema 3"},
		"status error": {apply.Response{Result: apply.ResultError, Error: apply.ErrFabricsStatus, Message: "mhvtl-fabrics is not installed"}, "answered error: mhvtl-fabrics is not installed"},
		"old helper":   {apply.Response{Result: apply.ResultRefused, Error: apply.ErrBadRequest, Message: `unknown op "fabrics_status"`}, "unknown op"},
		"not JSON":     {apply.Response{Result: notJSON}, "did not answer"},
	} {
		t.Run(name, func(t *testing.T) {
			e := fabricsStatusEnv(t, tc.resp)
			rec := e.call(http.MethodGet, "/api/v1/transports/fabrics/status", nil)
			b := decodeBody[fabricsStatusBody](t, rec)
			if rec.Code != http.StatusOK || b.Available || !strings.Contains(b.Reason, tc.reason) || b.Ports != nil {
				t.Errorf("%d %s, want reason %q", rec.Code, rec.Body, tc.reason)
			}
		})
	}
	// No helper socket.
	e := newWriteEnv(t, nil)
	e.h.ln.Close()
	os.Remove(e.socket)
	rec := e.call(http.MethodGet, "/api/v1/transports/fabrics/status", nil)
	if b := decodeBody[fabricsStatusBody](t, rec); rec.Code != http.StatusOK || b.Available || !strings.Contains(b.Reason, "not enabled") {
		t.Errorf("no helper: %d %s", rec.Code, rec.Body)
	}
}
