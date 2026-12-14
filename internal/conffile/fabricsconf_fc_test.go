package conffile

import (
	"os"
	"strings"
	"testing"
)

func readFCMixed(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/fabrics/fc-mixed.conf")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// FC records are accepted and kept as they are; the iSCSI model ignores
// them.
func TestFabricsFCRecordsAccepted(t *testing.T) {
	in := readFCMixed(t)
	c := mustFabrics(t, in)
	if got := string(c.Render()); got != in {
		t.Errorf("render differs\ngot:\n%s\nwant:\n%s", got, in)
	}
	if err := c.Writable(); err != nil {
		t.Errorf("Writable() = %v", err)
	}
	ts := c.Targets()
	if len(ts) != 1 || ts[0].ID != 30 {
		t.Errorf("Targets() = %+v, want the iSCSI target 30 only", ts)
	}
	for name, s := range map[string]string{
		"FC only":               "FC:\n Port: 21:00:00:24:ff:00:00:01\nFC target: 10\n Initiator WWPN: 10:00:00:10:9b:00:10:01\n",
		"FC target id as iSCSI": "iSCSI:\niSCSI target: 10\nFC:\n Port: 21:00:00:24:ff:00:00:01\nFC target: 10\n",
		"odd case":              "fc :\n\tport : 21:00:00:24:ff:00:00:01\nFc  Target: +10\n",
	} {
		t.Run(name, func(t *testing.T) { mustFabrics(t, s) })
	}
}

// Mirrors fab_conf_parse's FC header checks (markh794/mhvtl#383).
func TestFabricsFCParseErrors(t *testing.T) {
	const fc = "FC:\n Port: 21:00:00:24:ff:00:00:01\n"
	var many strings.Builder
	many.WriteString(fc)
	for i := 0; i < 33; i++ {
		many.WriteString("FC target: " + itoa(i) + "\n")
	}
	cases := []struct {
		name, in string
		line     int
		msg      string
	}{
		{"second FC record", fc + "FC:\n", 3, "second FC record"},
		{"FC with a value", "FC: x\n", 1, "unknown record 'fc'"},
		{"non numeric id", fc + "FC target: x\n", 3, "FC target needs a device.conf Library or Drive ID"},
		{"negative id", fc + "FC target: -1\n", 3, "FC target needs a device.conf"},
		{"duplicate FC target", fc + "FC target: 10\nFC target: 10\n", 4, "second FC target record for 10"},
		{"too many FC targets", many.String(), 35, "more than 32 FC targets"},
		{"empty FC target field", fc + "FC target: 10\n LUN base:\n", 4, "lun base has no value"},
		{"FC target without FC record", "FC target: 10\n Initiator WWPN: 10:00:00:10:9b:00:10:01\n", 1, "FC target records need an FC record"},
		{"FC record without Port", "FC:\n", 1, "FC record lists no Port"},
		{"FC record with an empty Port", "FC:\n Port:\n", 1, "FC record lists no Port"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := ParseFabricsConf([]byte(tc.in))
			if len(c.Problems) == 0 {
				t.Fatal("no problems")
			}
			p := c.Problems[0]
			if p.Line != tc.line || !strings.Contains(p.Msg, tc.msg) {
				t.Errorf("first problem %v, want %q on line %d", p, tc.msg, tc.line)
			}
			if string(c.Render()) != tc.in {
				t.Error("not round-tripped")
			}
		})
	}
}

// fcLines returns the lines of s from the first FC record on.
func fcLines(t *testing.T, s string) string {
	t.Helper()
	i := strings.Index(s, "# Two target-mode ports")
	if i < 0 {
		t.Fatalf("no FC records in:\n%s", s)
	}
	return s[i:]
}

// Every iSCSI edit leaves the FC records byte for byte.
func TestFabricsEditKeepsFC(t *testing.T) {
	in := readFCMixed(t)
	edits := map[string]func(c *FabricsConf) error{
		"portals": func(c *FabricsConf) error { return c.SetISCSI([]string{"192.0.2.11"}, nil) },
		"base name": func(c *FabricsConf) error {
			return c.SetISCSI(nil, strp("iqn.2024-01.com.example:vtl2"))
		},
		"target edited": func(c *FabricsConf) error {
			return c.UpsertTarget(30, TargetEdit{CHAP: &CHAPCreds{Name: "pbs", Secret: "abcdefghijkl"}})
		},
		"target added": func(c *FabricsConf) error {
			return c.UpsertTarget(40, TargetEdit{Initiators: []string{"iqn.2024-01.com.example:pbs2"}})
		},
		"target removed": func(c *FabricsConf) error { return c.RemoveTarget(30) },
	}
	for name, edit := range edits {
		t.Run(name, func(t *testing.T) {
			c := mustFabrics(t, in)
			if err := edit(c); err != nil {
				t.Fatal(err)
			}
			out := string(c.Render())
			mustFabrics(t, out)
			if name == "target added" {
				// Appended after the last record, the FC target 20.
				if !strings.HasPrefix(fcLines(t, out), fcLines(t, in)) {
					t.Errorf("FC records changed:\n%s", out)
				}
				return
			}
			if got, want := fcLines(t, out), fcLines(t, in); got != want {
				t.Errorf("FC records changed\ngot:\n%s\nwant:\n%s", got, want)
			}
		})
	}

	// An iSCSI record created in a file with only FC records goes after
	// VERSION, and the FC lines stay.
	const fcOnly = "VERSION: 1\nFC:\n Port: 21:00:00:24:ff:00:00:01\n\nFC target: 10\n Initiator WWPN: 10:00:00:10:9b:00:10:01\n"
	c := mustFabrics(t, fcOnly)
	if err := c.SetISCSI([]string{"192.0.2.10"}, strp("iqn.2024-01.com.example:vtl")); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertTarget(30, TargetEdit{Initiators: []string{"iqn.2024-01.com.example:pbs1"}}); err != nil {
		t.Fatal(err)
	}
	out := string(c.Render())
	mustFabrics(t, out)
	if !strings.Contains(out, fcOnly[len("VERSION: 1\n"):]) {
		t.Errorf("FC records changed:\n%s", out)
	}
}
