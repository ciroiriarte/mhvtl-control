package transports

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

// The fixtures are mhvtl-fabrics status output from test machines, with
// the WWPNs, names and addresses replaced: schema 1 from the iSCSI
// provisioner, schema 2 from the FC engine (markh794/mhvtl#383) with a
// tcm_qla2xxx and an efct port, both up (two-ports), and with the
// qla2xxx link down and the efct port gone (ports-down).
func readStatus(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/fabrics-status/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func ptr(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func TestParseFabricsStatusSchema1(t *testing.T) {
	s, err := ParseFabricsStatus(readStatus(t, "schema1-iscsi.json"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Schema != 1 || len(s.ISCSITargets) != 2 || len(s.FCPorts) != 0 || s.FCPorts == nil || s.Warnings == nil {
		t.Fatalf("%+v", s)
	}
	tg := s.ISCSITargets[0]
	if tg.ID != 30 || !tg.Present || !tg.Enabled || len(tg.LUNs) != 5 || tg.Endpoints[0].MTU == nil || *tg.Endpoints[0].MTU != 1500 ||
		tg.Initiators[0].Name != "iqn.2026-12.test.example:init1" || tg.Initiators[0].LoggedIn {
		t.Errorf("target 30: %+v", tg)
	}
	// Encoded, the FC members are [] for the dashboard, never null.
	b, _ := json.Marshal(s)
	for _, k := range []string{`"ports":[]`, `"fc_targets":[]`, `"fc_stale":[]`, `"warnings":[]`} {
		if !strings.Contains(string(b), k) {
			t.Errorf("no %s in %s", k, b)
		}
	}
}

func TestParseFabricsStatusSchema2(t *testing.T) {
	s, err := ParseFabricsStatus(readStatus(t, "schema2-two-ports.json"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Schema != 2 || len(s.ISCSITargets) != 0 || len(s.FCTargets) != 1 || len(s.FCPorts) != 2 {
		t.Fatalf("%+v", s)
	}
	if ft := s.FCTargets[0]; ft.ID != 10 || ft.LUNBase != 0 || len(ft.Ports) != 2 || len(ft.Initiators) != 2 {
		t.Errorf("FC target: %+v", ft)
	}
	q, e := s.FCPorts[0], s.FCPorts[1]
	if q.WWPN != "21:00:00:24:ff:00:00:01" || ptr(q.Driver) != "qla2xxx" || ptr(q.LinkState) != "Online" || ptr(q.Speed) != "16 Gbit" ||
		q.Degraded || q.DegradedReason != nil || !q.Enabled || q.Experimental || q.FCTape == nil || !*q.FCTape || q.DemoAttributes != nil {
		t.Errorf("qla2xxx port: %+v", q)
	}
	if len(q.LUNs) != 5 || q.LUNs[0].Backstore != "lib10" || len(q.ACLs) != 2 {
		t.Fatalf("qla2xxx LUNs/ACLs: %+v", q)
	}
	a0, a1 := q.ACLs[0], q.ACLs[1]
	if a0.Name != "10:00:00:10:9b:00:10:01" || a0.LoggedIn == nil || *a0.LoggedIn || a1.LoggedIn == nil || !*a1.LoggedIn ||
		a0.MappedLUNCount != 5 || a0.PlannedLUNCount != 5 || a0.MappedLUNs[1] != (LUNMapping{MappedLUN: 1, TPGLUN: 11}) {
		t.Errorf("qla2xxx ACLs: %+v %+v", a0, a1)
	}
	if ptr(e.Driver) != "efct" || !e.Experimental || ptr(e.DemoAttributes) != "verified" || e.ACLs[0].LoggedIn != nil {
		t.Errorf("efct port: %+v", e)
	}
}

func TestParseFabricsStatusPortsDown(t *testing.T) {
	s, err := ParseFabricsStatus(readStatus(t, "schema2-ports-down.json"))
	if err != nil {
		t.Fatal(err)
	}
	q, e := s.FCPorts[0], s.FCPorts[1]
	// A target-mode port has no link until its target is enabled, so a
	// down link alone does not degrade it.
	if ptr(q.LinkState) != "Linkdown" || q.Degraded || q.Present || q.Enabled {
		t.Errorf("qla2xxx port: %+v", q)
	}
	if !e.Degraded || ptr(e.DegradedReason) != "no FC host has this port name" || e.Driver != nil || e.Fabric != nil || e.Host != nil {
		t.Errorf("missing port: %+v", e)
	}
	if a := e.ACLs[0]; a.Present || a.MappedLUNCount != 0 || a.PlannedLUNCount == 0 {
		t.Errorf("missing port's ACL: %+v", a)
	}
}

func TestParseFabricsStatusRejects(t *testing.T) {
	cases := map[string]struct {
		in     string
		schema bool
		msg    string
	}{
		"schema 3":         {string(readStatus(t, "schema3.json")), true, "schema 3"},
		"schema 0":         {`{"schema":0}`, true, "schema 0"},
		"schema as string": {`{"schema":"2"}`, true, `schema "2"`},
		"schema fraction":  {`{"schema":2.5}`, true, "schema 2.5"},
		"no schema":        {`{"targets":[]}`, false, "neither"},
		"other fabric":     {`{"fabric":"fc","targets":[]}`, false, "neither"},
		"null schema":      {`{"schema":null}`, false, "neither"},
		"array":            {`[]`, false, "not a JSON object"},
		"empty":            {``, false, "not a JSON object"},
		"truncated":        {`{"schema":2,"ports":[`, false, "mhvtl-fabrics status"},
		"wrong type":       {`{"schema":2,"ports":{}}`, false, "schema 2"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s, err := ParseFabricsStatus([]byte(tc.in))
			if err == nil || s != nil {
				t.Fatalf("parsed: %+v", s)
			}
			if errors.Is(err, ErrStatusSchema) != tc.schema || !strings.Contains(err.Error(), tc.msg) {
				t.Errorf("err = %v, want %q (schema error %v)", err, tc.msg, tc.schema)
			}
		})
	}
}

// Members a later schema 2 adds are ignored; members it leaves out are
// empty, not nil.
func TestParseFabricsStatusTolerant(t *testing.T) {
	s, err := ParseFabricsStatus([]byte(`{"schema":2,"new_member":{"x":1},"ports":[{"wwpn":"21:00:00:24:ff:00:00:01","new":true,"acls":[{"name":"a"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	p := s.FCPorts[0]
	if p.LUNs == nil || p.ACLs[0].MappedLUNs == nil || s.ISCSITargets == nil || s.FCTargets == nil || p.Degraded {
		t.Errorf("%+v", s)
	}
}
