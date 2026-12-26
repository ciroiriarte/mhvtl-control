package conffile

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func readFabricsSample(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/fabrics/fabrics.conf.sample")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mustFabrics(t *testing.T, s string) *FabricsConf {
	t.Helper()
	c := ParseFabricsConf([]byte(s))
	if len(c.Problems) > 0 {
		t.Fatalf("problems in a valid file: %v\n%s", c.Problems, s)
	}
	return c
}

func strp(s string) *string { return &s }

// TestFabricsSampleMatchesMhvtl fails when the fixture drifts from mhVTL's
// etc/fabrics.conf.sample, when that tree is at hand.
func TestFabricsSampleMatchesMhvtl(t *testing.T) {
	etc := mhvtlEtc(t)
	want, err := os.ReadFile(filepath.Join(etc, "fabrics.conf.sample"))
	if err != nil {
		t.Skipf("mhVTL tree has no fabrics.conf.sample: %v", err)
	}
	if got := readFabricsSample(t); got != string(want) {
		t.Errorf("testdata/fabrics/fabrics.conf.sample drifted from %s", etc)
	}
}

func TestFabricsRoundTrip(t *testing.T) {
	sample := readFabricsSample(t)
	valid := map[string]string{
		"sample":            sample,
		"sample CRLF":       strings.ReplaceAll(sample, "\n", "\r\n"),
		"sample no final":   strings.TrimSuffix(sample, "\n"),
		"empty":             "",
		"only comments":     "# nothing yet\n\n#\n",
		"blank in records":  "iSCSI:\n\n   \n Portal: 192.0.2.1\n\t\n\niSCSI target: 10\n\n Initiator name: iqn.2024-01.com.example:a\n",
		"odd case":          "version: 1\nIscsi :\n\tPORTAL :  192.0.2.1:3261  \n BASE   name: iqn.2024-01.com.example:vtl\nISCSI   TARGET: 10\n  initiator   NAME: iqn.2024-01.com.example:a\n  chap name: PBS\n  chap secret: Secret123456\n",
		"trailing comments": "VERSION: 1 # format\niSCSI: # all targets\n Portal: 192.0.2.1 # storage\n # indented comment\niSCSI target: 10 # lib 10\n Initiator name: iqn.2024-01.com.example:a\t# PBS\n CHAP name: pbs\n CHAP secret: abcdefghijkl#x\n",
	}
	for name, in := range valid {
		t.Run(name, func(t *testing.T) {
			c := mustFabrics(t, in)
			if got := c.Render(); !bytes.Equal(got, []byte(in)) {
				t.Errorf("render differs\ngot:  %q\nwant: %q", got, in)
			}
		})
	}
	// Files with problems round-trip too.
	for _, in := range []string{"FC:\n bogus\n", "iSCSI:\n Portal 1.2.3.4\r\n", " field: outside\nx", "a\x00b\n"} {
		c := ParseFabricsConf([]byte(in))
		if len(c.Problems) == 0 {
			t.Errorf("%q: no problems", in)
		}
		if string(c.Render()) != in {
			t.Errorf("%q: not round-tripped", in)
		}
	}
}

// Mirrors test_parse_full in mhvtl tests/test_fabrics.c.
func TestFabricsParseFull(t *testing.T) {
	c := mustFabrics(t, "VERSION: 1\n"+
		"# comment\n"+
		"iSCSI:\n"+
		" Portal: 192.0.2.10:3261\n"+
		" Portal: [2001:db8::1]\n"+
		" Base name: iqn.2024-01.com.example:vtl\n"+
		"\n"+
		"iSCSI target: 10\n"+
		" Initiator name: iqn.2024-01.com.example:pbs1   # PBS\n"+
		" Initiator name: iqn.2024-01.com.example:pbs2\n"+
		" CHAP name: pbs\n"+
		" CHAP secret: abcdefghijkl#x\n"+
		" Mutual CHAP name: vtl\n"+
		" Mutual CHAP secret: mnopqrstuvwx\n")
	portals, base, ok := c.ISCSI()
	if !ok || !reflect.DeepEqual(portals, []string{"192.0.2.10:3261", "[2001:db8::1]"}) || base != "iqn.2024-01.com.example:vtl" {
		t.Errorf("ISCSI() = %v %q %v", portals, base, ok)
	}
	if n := c.find(fabISCSI, 0).networks; n != nil {
		t.Errorf("networks = %+v, want none", n)
	}
	want := []FabricsTarget{{
		ID: 10, Line: 8,
		Initiators: []string{"iqn.2024-01.com.example:pbs1", "iqn.2024-01.com.example:pbs2"},
		CHAPName:   "pbs", HasCHAP: true, MutualCHAPName: "vtl", HasMutualCHAP: true,
	}}
	if got := c.Targets(); !reflect.DeepEqual(got, want) {
		t.Errorf("Targets() = %+v, want %+v", got, want)
	}
	if !c.HasSecret() {
		t.Error("HasSecret false")
	}
	if !c.records[2].hasAuth("abcdefghijkl#x") {
		t.Error("'#' without a blank before it is part of the value")
	}
}

func (r fabRecord) hasAuth(secret string) bool { return r.auth[1] == secret }

// Mirrors test_per_initiator_chap.
func TestFabricsPerInitiatorCHAP(t *testing.T) {
	c := mustFabrics(t, "iSCSI:\n"+
		"iSCSI target: 10\n"+
		" CHAP name: shared\n"+
		" CHAP secret: abcdefghijklmnop\n"+
		" Initiator name: iqn.2024-01.com.example:a\n"+
		"  Initiator CHAP name: a\n"+
		"  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n"+
		"  Initiator mutual CHAP name: vtl\n"+
		"  Initiator mutual CHAP secret: tttttttttttttttt\n"+
		" Initiator name: iqn.2024-01.com.example:b\n"+
		" Initiator name: iqn.2024-01.com.example:c\n"+
		"  initiator chap NAME: c\n"+
		"  Initiator CHAP secret: cccccccccccccccc\n")
	r := c.records[1]
	if a := r.initiatorAuth(0); a[0] != "a" || a[3] != "tttttttttttttttt" {
		t.Errorf("initiator a: %q", a)
	}
	if r.initiatorAuth(1) != r.auth {
		t.Error("initiator b without lines of its own does not use the record's")
	}
	if a := r.initiatorAuth(2); a[1] != "cccccccccccccccc" || a[2] != "" {
		t.Errorf("initiator c: own lines must replace the record's, mutual included: %q", a)
	}
	want := []InitiatorCHAP{
		{Initiator: "iqn.2024-01.com.example:a", CHAPName: "a", HasCHAP: true, MutualCHAPName: "vtl", HasMutualCHAP: true},
		{Initiator: "iqn.2024-01.com.example:c", CHAPName: "c", HasCHAP: true},
	}
	ts := c.Targets()
	if len(ts) != 1 || !ts[0].HasCHAP || ts[0].CHAPName != "shared" || !reflect.DeepEqual(ts[0].InitiatorCHAP, want) {
		t.Errorf("Targets() = %+v", ts)
	}

	// Only per-initiator CHAP: still a secret.
	c = mustFabrics(t, "iSCSI:\niSCSI target: 10\n Initiator name: iqn.2024-01.com.example:a\n"+
		"  Initiator CHAP name: a\n  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n")
	if !c.HasSecret() {
		t.Error("HasSecret false with only an initiator's secret")
	}
	if ts := c.Targets(); ts[0].HasCHAP || len(ts[0].InitiatorCHAP) != 1 || !ts[0].InitiatorCHAP[0].HasCHAP {
		t.Errorf("Targets() = %+v", ts)
	}
}

// Mirrors test_parse_field_names_are_loose.
func TestFabricsLooseNames(t *testing.T) {
	c := mustFabrics(t, "iscsi:\n\tportal:\t192.0.2.1\nISCSI   TARGET: 10\n  initiator   NAME: iqn.2024-01.com.example:a\n  chap name: PBS\n  chap secret: Secret123456\n")
	ts := c.Targets()
	if len(ts) != 1 || ts[0].CHAPName != "PBS" || !ts[0].HasCHAP {
		t.Errorf("Targets() = %+v", ts)
	}
	if ParseFabricsConf([]byte("iSCSI:\n")).HasSecret() {
		t.Error("HasSecret on a file without secrets")
	}
}

func TestFabricsParseErrors(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	var portals, inits, targets strings.Builder
	portals.WriteString("iSCSI:\n")
	for i := 0; i < 17; i++ {
		portals.WriteString(" Portal: 192.0.2.1:" + itoa(3000+i) + "\n")
	}
	inits.WriteString("iSCSI:\niSCSI target: 10\n")
	for i := 0; i < 33; i++ {
		inits.WriteString(" Initiator name: iqn.2024-01.com.example:i" + itoa(i) + "\n")
	}
	var nets strings.Builder
	nets.WriteString("iSCSI:\n")
	for i := 0; i < 33; i++ {
		nets.WriteString(" Allowed network: 10.0." + itoa(i) + ".0/24\n")
	}
	targets.WriteString("iSCSI:\n")
	for i := 0; i < 33; i++ {
		targets.WriteString("iSCSI target: " + itoa(i) + "\n")
	}
	const tgt = "iSCSI:\niSCSI target: 10\n"
	cases := []struct {
		name, in string
		line     int
		msg      string
	}{
		// test_parse_errors, in order
		{"typo in field", "iSCSI:\n Portl: 1.2.3.4\n", 2, "unknown iSCSI field 'portl'"},
		{"typo in initiator field", tgt + " Initator name: iqn.2024-01.x:y\n", 3, "unknown iSCSI target field 'initator name'"},
		{"unknown record", "FC:\n", 1, "unknown record 'fc'"},
		{"port 0", "iSCSI:\n Portal: 1.2.3.4:0\n", 2, "is not ADDRESS[:PORT]"},
		{"port too large", "iSCSI:\n Portal: 1.2.3.4:70000\n", 2, "is not ADDRESS[:PORT]"},
		{"host name portal", "iSCSI:\n Portal: host.example:3260\n", 2, "is not ADDRESS[:PORT]"},
		{"IPv6 without brackets", "iSCSI:\n Portal: 2001:db8::1\n", 2, "is not ADDRESS[:PORT]"},
		{"target without iSCSI record", "iSCSI target: 10\n Initiator name: iqn.2024-01.x:y\n", 1, "need an iSCSI record"},
		{"non numeric id", "iSCSI:\niSCSI target: x\n", 2, "needs a device.conf Library or Drive ID"},
		{"duplicate target", "iSCSI:\niSCSI target: 10\niSCSI target: 10\n", 3, "second iSCSI target record for 10"},
		{"upper case iSCSI name", tgt + " Initiator name: IQN.2024-01.x:y\n", 3, "is not an iSCSI name"},
		{"slash in iSCSI name", tgt + " Initiator name: iqn.2024-01.x/../y\n", 3, "is not an iSCSI name"},
		{"duplicate initiator", tgt + " Initiator name: iqn.2024-01.x:y\n Initiator name: iqn.2024-01.x:y\n", 4, "listed twice"},
		{"CHAP name without secret", tgt + " CHAP name: a\n", 2, "CHAP name and CHAP secret go together"},
		{"blank in secret", tgt + " CHAP secret: a b\n", 3, "chap secret must be printable"},
		{"NULL prefix", tgt + " CHAP name: NULLuser\n CHAP secret: abcdefghijkl\n", 3, "chap name must be printable"},
		{"same secret both directions", tgt + " CHAP name: a\n CHAP secret: abcdefghijkl\n Mutual CHAP name: b\n Mutual CHAP secret: abcdefghijkl\n", 2, "target 10: a CHAP secret is a mutual CHAP secret of target 10"},
		{"mutual without CHAP", tgt + " Mutual CHAP name: b\n Mutual CHAP secret: abcdefghijkl\n", 2, "mutual CHAP needs CHAP"},
		// test_chap_secret_length
		{"11-octet CHAP secret", tgt + " CHAP name: a\n CHAP secret: abcdefghijk\n", 4, "chap secret is shorter than 12 octets (96 bits); generate one with: openssl rand -base64 12"},
		{"11-octet mutual CHAP secret", tgt + " CHAP name: a\n CHAP secret: abcdefghijkl\n Mutual CHAP name: b\n Mutual CHAP secret: mnopqrstuvw\n", 6, "mutual chap secret is shorter than 12 octets"},
		// test_chap_secret_one_direction
		{"CHAP secret is another record's mutual secret", "iSCSI:\n" +
			"iSCSI target: 10\n CHAP name: a\n CHAP secret: abcdefghijklmnop\n" +
			"iSCSI target: 30\n CHAP name: b\n CHAP secret: 0123456789abcdef\n" +
			" Mutual CHAP name: t\n Mutual CHAP secret: abcdefghijklmnop\n", 2, "target 10: a CHAP secret is a mutual CHAP secret of target 30"},
		{"mutual secret is a later record's CHAP secret", "iSCSI:\n" +
			"iSCSI target: 10\n CHAP name: a\n CHAP secret: abcdefghijklmnop\n" +
			" Mutual CHAP name: t\n Mutual CHAP secret: 0123456789abcdef\n" +
			"iSCSI target: 30\n CHAP name: b\n CHAP secret: 0123456789abcdef\n", 7, "target 30: a CHAP secret is a mutual CHAP secret of target 10"},
		// test_per_initiator_chap_errors
		{"initiator CHAP before any Initiator name", tgt + " Initiator CHAP name: a\n Initiator CHAP secret: aaaaaaaaaaaaaaaa\n", 3, "initiator chap name needs an Initiator name line before it"},
		{"initiator CHAP name without secret", tgt + " Initiator name: iqn.2024-01.x:a\n Initiator CHAP name: a\n", 2, "target 10, initiator iqn.2024-01.x:a: CHAP name and CHAP secret go together"},
		{"short initiator secret", tgt + " Initiator name: iqn.2024-01.x:a\n Initiator CHAP secret: aaaaaaaaaaa\n", 4, "initiator chap secret is shorter than 12 octets"},
		{"initiator mutual CHAP without CHAP", tgt + " CHAP name: r\n CHAP secret: rrrrrrrrrrrrrrrr\n Initiator name: iqn.2024-01.x:a\n" +
			" Initiator mutual CHAP name: t\n Initiator mutual CHAP secret: tttttttttttttttt\n", 2, "an initiator's own credentials replace the record's; add Initiator CHAP name/secret"},
		{"typo in initiator CHAP field", tgt + " Initiator name: iqn.2024-01.x:a\n Initiator CHAP nme: a\n", 4, "unknown iSCSI target field 'initiator chap nme'"},
		{"one initiator with CHAP, one without", tgt + " Initiator name: iqn.2024-01.x:a\n Initiator name: iqn.2024-01.x:b\n" +
			"  Initiator CHAP name: b\n  Initiator CHAP secret: bbbbbbbbbbbbbbbb\n", 2, "target 10: initiator iqn.2024-01.x:b has CHAP and iqn.2024-01.x:a has none; give every initiator CHAP or none"},
		{"initiator CHAP secret is another initiator's mutual secret", "iSCSI:\n" +
			"iSCSI target: 10\n Initiator name: iqn.2024-01.x:a\n" +
			"  Initiator CHAP name: a\n  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n" +
			"iSCSI target: 30\n Initiator name: iqn.2024-01.x:b\n" +
			"  Initiator CHAP name: b\n  Initiator CHAP secret: bbbbbbbbbbbbbbbb\n" +
			"  Initiator mutual CHAP name: t\n  Initiator mutual CHAP secret: aaaaaaaaaaaaaaaa\n", 2, "target 10: a CHAP secret is a mutual CHAP secret of target 30"},
		{"initiator mutual secret is the record's CHAP secret", tgt + " CHAP name: r\n CHAP secret: rrrrrrrrrrrrrrrr\n" +
			" Initiator name: iqn.2024-01.x:a\n" +
			"  Initiator CHAP name: a\n  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n" +
			"  Initiator mutual CHAP name: t\n  Initiator mutual CHAP secret: rrrrrrrrrrrrrrrr\n" +
			" Initiator name: iqn.2024-01.x:b\n", 2, "target 10: a CHAP secret is a mutual CHAP secret of target 10"},
		{"future version", "VERSION: 2\n", 1, "unsupported VERSION 2"},
		{"field outside a record", " Portal: 1.2.3.4\n", 1, "field 'portal' outside a record"},
		{"no colon", "iSCSI:\n Portal 1.2.3.4\n", 2, "expected 'Name: value'"},
		{"same portal twice", "iSCSI:\n Portal: 1.2.3.4\n Portal: 1.2.3.4:3260\n", 3, "repeats or overlaps another portal on port 3260"},
		{"wildcard and specific", "iSCSI:\n Portal: 0.0.0.0\n Portal: 192.0.2.1\n", 3, "repeats or overlaps"},
		{"IPv6 wildcard and specific", "iSCSI:\n Portal: [2001:db8::1]\n Portal: [::]:3260\n", 3, "repeats or overlaps"},
		// further rules of fab_conf_parse
		{"second iSCSI record", "iSCSI:\niSCSI:\n", 2, "second iSCSI record"},
		{"iSCSI with a value", "iSCSI: x\n", 1, "unknown record 'iscsi'"},
		{"VERSION ends a record", "iSCSI:\nVERSION: 1\n Portal: 1.2.3.4\n", 3, "outside a record"},
		{"negative id", "iSCSI:\niSCSI target: -1\n", 2, "needs a device.conf"},
		{"id with junk", "iSCSI:\niSCSI target: 10x\n", 2, "needs a device.conf"},
		{"empty target field", tgt + " Target name:\n", 3, "target name has no value"},
		{"target name twice", "iSCSI:\niSCSI target: 10\n Target name: iqn.2024-01.x:t\niSCSI target: 30\n Target name: iqn.2024-01.x:t\n", 4, "target name iqn.2024-01.x:t is used twice"},
		{"mutual name alone", tgt + " CHAP name: a\n CHAP secret: abcdefghijkl\n Mutual CHAP name: b\n", 2, "mutual CHAP name and secret go together"},
		{"secret too long", tgt + " CHAP name: a\n CHAP secret: " + long(256) + "\n", 4, "chap secret is longer than 255 bytes"},
		{"name too long", tgt + " Target name: " + fabLongIQN(224) + "\n", 3, "is not an iSCSI name"},
		{"bare prefix name", tgt + " Initiator name: iqn.\n", 3, "is not an iSCSI name"},
		{"bad base name", "iSCSI:\n Base name: IQN.2024-01.x\n", 2, "base name 'IQN.2024-01.x' is not a lower case iqn. name"},
		{"eui. base name", "iSCSI:\n Base name: eui.02004567a425678d\n", 2, "is not a lower case iqn. name (iqn.YYYY-MM.reversed.domain[:suffix])"},
		{"naa. base name", "iSCSI:\n Base name: naa.52004567ba64678d\n", 2, "is not a lower case iqn. name"},
		{"malformed iqn. base name", "iSCSI:\n Base name: iqn.2024.example\n", 2, "is not a lower case iqn. name"},
		{"malformed eui. target name", tgt + " Target name: eui.xyz\n", 3, "target name 'eui.xyz' is not an iSCSI name (in lower case: iqn."},
		{"invalid month in initiator name", tgt + " Initiator name: iqn.2024-13.x:y\n", 3, "is not an iSCSI name (in lower case:"},
		{"empty base name", "iSCSI:\n Base name:\n", 2, "base name '' is not a lower case iqn. name"},
		{"empty portal", "iSCSI:\n Portal:\n", 2, "is not ADDRESS"},
		{"portal too long", "iSCSI:\n Portal: [" + strings.Repeat("0:", 34) + ":1]\n", 2, "is not ADDRESS"},
		{"junk after bracket", "iSCSI:\n Portal: [2001:db8::1]x\n", 2, "is not ADDRESS"},
		{"IPv6 zone", "iSCSI:\n Portal: [fe80::1%eth0]\n", 2, "is not ADDRESS"},
		{"IPv4 in brackets", "iSCSI:\n Portal: [192.0.2.1]\n", 2, "is not ADDRESS"},
		{"IPv4 leading zero", "iSCSI:\n Portal: 192.0.2.01\n", 2, "is not ADDRESS"},
		{"empty port", "iSCSI:\n Portal: 192.0.2.1:\n", 2, "is not ADDRESS"},
		// parse_portal of mhVTL #374: IPv4-mapped refused, addresses canonical
		{"IPv4-mapped portal", "iSCSI:\n Portal: [::ffff:192.0.2.1]\n", 2, "portal '[::ffff:192.0.2.1]' is IPv4-mapped; write the IPv4 address"},
		{"IPv4-mapped before the port", "iSCSI:\n Portal: [::ffff:192.0.2.1]:0\n", 2, "is IPv4-mapped"},
		{"[0::0] is the wildcard", "iSCSI:\n Portal: [0::0]\n Portal: [2001:db8::1]\n", 3, "repeats or overlaps"},
		{"[::0] is the wildcard", "iSCSI:\n Portal: [::0]\n Portal: [2001:db8::1]\n", 3, "portal '[2001:db8::1]' repeats or overlaps another portal on port 3260"},
		{"same address, other case", "iSCSI:\n Portal: [2001:DB8::1]\n Portal: [2001:db8::1]\n", 3, "repeats or overlaps"},
		{"same address, other spelling", "iSCSI:\n Portal: [::1.2.3.4]\n Portal: [::102:304]\n", 3, "repeats or overlaps"},
		{"too many portals", portals.String(), 18, "more than 16 portals"},
		// test_parse_allowed_network
		{"network prefix too long", "iSCSI:\n Allowed network: 192.0.2.0/33\n", 2, "allowed network '192.0.2.0/33' is not ADDRESS[/PREFIX]"},
		{"network prefix overflow", "iSCSI:\n Allowed network: 192.0.2.0/4294967320\n", 2, "is not ADDRESS[/PREFIX]"},
		{"network empty prefix", "iSCSI:\n Allowed network: 192.0.2.0/\n", 2, "is not ADDRESS[/PREFIX]"},
		{"network junk in prefix", "iSCSI:\n Allowed network: 192.0.2.0/2x\n", 2, "is not ADDRESS[/PREFIX]"},
		{"network negative prefix", "iSCSI:\n Allowed network: 2001:db8::/-1\n", 2, "is not ADDRESS[/PREFIX]"},
		{"network signed prefix", "iSCSI:\n Allowed network: 2001:db8::/+32\n", 2, "is not ADDRESS[/PREFIX]"},
		{"network host name", "iSCSI:\n Allowed network: storage.example\n", 2, "is not ADDRESS[/PREFIX]"},
		{"network IPv6 zone", "iSCSI:\n Allowed network: fe80::1%eth0\n", 2, "is not ADDRESS[/PREFIX]"},
		{"network IPv4 leading zero", "iSCSI:\n Allowed network: 192.0.2.01\n", 2, "is not ADDRESS[/PREFIX]"},
		{"network in brackets", "iSCSI:\n Allowed network: [2001:db8::]/32\n", 2, "is not ADDRESS[/PREFIX]"},
		{"network too long", "iSCSI:\n Allowed network: " + strings.Repeat("0:", 35) + ":/128\n", 2, "is not ADDRESS[/PREFIX]"},
		{"network host bits", "iSCSI:\n Allowed network: 192.0.2.1/24\n", 2, "allowed network '192.0.2.1/24' has host bits set"},
		{"network /0 host bits", "iSCSI:\n Allowed network: 192.0.2.0/0\n", 2, "has host bits set"},
		{"network IPv4-mapped", "iSCSI:\n Allowed network: ::ffff:192.0.2.0/120\n", 2, "allowed network '::ffff:192.0.2.0/120' is IPv4-mapped; write the IPv4 network"},
		{"network listed twice", "iSCSI:\n Allowed network: 2001:db8::/32\n Allowed network: 2001:DB8:0::/32\n", 3, "allowed network 2001:db8::/32 is listed twice"},
		{"network compatible twice", "iSCSI:\n Allowed network: ::1.2.3.4\n Allowed network: ::102:304/128\n", 3, "allowed network ::1.2.3.4/128 is listed twice"},
		{"too many networks", nets.String(), 34, "more than 32 allowed networks"},
		{"network outside iSCSI", tgt + " Allowed network: 192.0.2.0/24\n", 3, "unknown iSCSI target field 'allowed network'"},
		{"network prefix with zero", "iSCSI:\n Allowed network: 192.0.2.0/24\n Allowed network: 192.0.2.0/024\n", 3, "allowed network 192.0.2.0/24 is listed twice"},
		{"too many initiators", inits.String(), 35, "more than 32 initiators"},
		{"too many targets", targets.String(), 34, "more than 32 targets"},
		{"line too long", "iSCSI:\n#" + long(1022) + "\n", 2, "line too long"},
		{"last line too long", "iSCSI:\n#" + long(1022), 2, "line too long"},
		{"NUL", "iSCSI:\n Portal: 1.2.3.4\x00\n", 2, "NUL"},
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
			if err := c.Writable(); err == nil || !strings.Contains(err.Error(), tc.msg) {
				t.Errorf("Writable() = %v", err)
			}
		})
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for ; i > 0; i /= 10 {
		b = append([]byte{byte('0' + i%10)}, b...)
	}
	return string(b)
}

// Forms upstream accepts, some of them only because it mirrors strtol and
// compares addresses as text.
func TestFabricsParseAccepts(t *testing.T) {
	for name, in := range map[string]string{
		"portals that coexist":  "iSCSI:\n Portal: 0.0.0.0:3260\n Portal: 192.0.2.1:3261\n Portal: [2001:db8::1]:3260\n",
		"blank before the port": "iSCSI:\n Portal: 192.0.2.1: 3260\n",
		"plus sign id":          "iSCSI:\niSCSI target: +5\n",
		"longest line":          "iSCSI:\n#" + strings.Repeat("a", 1021) + "\n",
		"longest last line":     "iSCSI:\n#" + strings.Repeat("a", 1021),
		"longest name":          "iSCSI:\n Base name: " + fabLongIQN(223) + "\n",
		"longest secret":        "iSCSI:\niSCSI target: 1\n CHAP name: a\n CHAP secret: " + strings.Repeat("s", 255) + "\n",
		"repeated base name":    "iSCSI:\n Base name: iqn.2024-01.x:a\n Base name: iqn.2024-01.x:b\n",
		"same secret, same direction, two records": "iSCSI:\niSCSI target: 10\n CHAP name: a\n CHAP secret: abcdefghijklmnop\n" +
			"iSCSI target: 30\n CHAP name: a\n CHAP secret: abcdefghijklmnop\n",
		"record lines every initiator overrides are not compared": "iSCSI:\niSCSI target: 10\n CHAP name: r\n CHAP secret: rrrrrrrrrrrrrrrr\n" +
			" Initiator name: iqn.2024-01.x:a\n  Initiator CHAP name: a\n  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n" +
			"  Initiator mutual CHAP name: t\n  Initiator mutual CHAP secret: rrrrrrrrrrrrrrrr\n",
		"shortest secret":     "iSCSI:\niSCSI target: 1\n CHAP name: a\n CHAP secret: abcdefghijkl\n",
		"eui. and naa. names": "iSCSI:\niSCSI target: 10\n Target name: naa.52004567ba64678d\n Initiator name: eui.02004567a425678d\n",
	} {
		t.Run(name, func(t *testing.T) { mustFabrics(t, in) })
	}
	_, base, _ := mustFabrics(t, "iSCSI:\n Base name: iqn.2024-01.x:a\n Base name: iqn.2024-01.x:b\n").ISCSI()
	if base != "iqn.2024-01.x:b" {
		t.Errorf("repeated Base name: got %q, upstream keeps the last", base)
	}
}

// Mirrors test_secret_never_in_error.
func TestFabricsSecretNeverInProblem(t *testing.T) {
	for _, in := range []string{
		"iSCSI:\niSCSI target: 10\n CHAP secret: hunter2 x\n",
		"iSCSI:\niSCSI target: 10\n CHAP name: a\n CHAP secret: hunter2\n Mutual CHAP name: b\n Mutual CHAP secret: hunter2\n",
		"iSCSI:\niSCSI target: 10\n CHAP name: hunter2\n",
	} {
		c := ParseFabricsConf([]byte(in))
		if err := c.Writable(); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("Writable() = %v", err)
		}
		for _, p := range c.Problems {
			if strings.Contains(p.Msg, "hunter2") {
				t.Errorf("problem leaks a CHAP value: %v", p)
			}
		}
	}
}

// fabLongIQN is a valid iqn. name of n bytes (n >= 24).
func fabLongIQN(n int) string {
	return "iqn.2024-01.com.example:" + strings.Repeat("a", n-24)
}

// Mirrors test_iscsi_names.
func TestValidISCSIName(t *testing.T) {
	good := []string{
		"iqn.2024-01.com.example",
		"iqn.2024-01.com.example:pbs1",
		"iqn.1994-05.com.redhat:5c6e2e6c8ba6",
		"iqn.2004-10.com.ubuntu:01:abcdef:x.y-z",
		"iqn.1991-05.com.microsoft:host.domain",
		"iqn.2024-12.x",
		"eui.02004567a425678d",
		"naa.52004567ba64678d",
		"naa.62004567ba64678d0123456789abcdef",
		fabLongIQN(223), // RFC 7143 section 4.2.7.1: up to 223 bytes
	}
	bad := []string{
		"iqn.x",
		"iqn.2024.com.example", // no month
		"iqn.2024-1.com.example",
		"iqn.2024-00.com.example",
		"iqn.2024-13.com.example",
		"iqn.2024-01", // no naming authority
		"iqn.2024-01.",
		"iqn.2024-01:x",
		"iqn.2024-01.com..example",
		"iqn.2024-01.com.example.:x",
		"iqn.2024-01.-com.example",
		"iqn.2024-01.com-.example",
		"iqn.2024-01.com.example:a/b",
		"iqn.2024-01.com.Example", // upper case is not folded
		"IQN.2024-01.com.example",
		"eui.02004567A425678D",
		"eui.02004567a425678", // 15 digits
		"eui.02004567a425678d0",
		"eui.02004567a425678g",
		"eui.02004567a425678d.lib10",
		"naa.52004567ba64678d01", // neither 16 nor 32
		"naa.",
		"iqm.2024-01.com.example",
		"",
		"iqn.2024-01.x_y",
		"iqn.2024-01.x y",
		fabLongIQN(224),
	}
	for _, s := range good {
		if !ValidISCSIName(s) {
			t.Errorf("ValidISCSIName(%q) = false", s)
		}
	}
	for _, s := range bad {
		if ValidISCSIName(s) {
			t.Errorf("ValidISCSIName(%q) = true", s)
		}
	}
}

// The device.conf of mhvtl tests/test_fabrics.c.
const fabDeviceConf = "VERSION: 5\n\n" +
	"Library: 10 CHANNEL: 00 TARGET: 00 LUN: 00\n Vendor identification: STK\n NAA: 10:22:33:44:ab:00:00:00\n\n" +
	"Drive: 11 CHANNEL: 00 TARGET: 01 LUN: 00\n Library ID: 10 Slot: 01\n\n" +
	"Drive: 12 CHANNEL: 00 TARGET: 02 LUN: 00\n Library ID: 10 Slot: 02\n\n" +
	"Library: 30 CHANNEL: 00 TARGET: 08 LUN: 00\n\n" +
	"Drive: 31 CHANNEL: 00 TARGET: 09 LUN: 00\n Library ID: 30 Slot: 04\n\n" +
	"Drive: 50 CHANNEL: 00 TARGET: 10 LUN: 00\n Vendor identification: IBM\n"

const (
	fabBase = "iqn.2003-01.org.linux-iscsi.host-a:mhvtl"
	fabW10  = fabBase + ".lib10"
)

// Mirrors test_plan_library, test_plan_errors and test_plan_base_name_required.
func TestFabricsCheckPlan(t *testing.T) {
	dev := ParseDeviceConf([]byte(fabDeviceConf))
	cases := []struct {
		name, in string
		line     int
		msg      string // "" when the plan succeeds
	}{
		{"library", "iSCSI:\n Base name: " + fabBase + "\n" +
			"iSCSI target: 10\n Initiator name: iqn.2024-01.com.example:pbs1\n" +
			"iSCSI target: 30\n Target name: iqn.2024-01.com.example:custom\n Initiator name: iqn.2024-01.com.example:pbs1\n" +
			"iSCSI target: 50\n Initiator name: iqn.2024-01.com.example:pbs1\n", 0, ""},
		{"no such device", "iSCSI:\niSCSI target: 99\n", 2, "no Library or Drive 99 in device.conf"},
		{"drive inside a library", "iSCSI:\niSCSI target: 11\n", 2, "drive belongs to library 10; export the library"},
		{"same name twice", "iSCSI:\n Base name: " + fabBase + "\niSCSI target: 10\niSCSI target: 30\n Target name: " + fabW10 + "\n", 4, "target name " + fabW10 + " is used twice"},
		{"same name, standalone later", "iSCSI:\n Base name: " + fabBase + "\niSCSI target: 10\n Target name: " + fabBase + ".tape50\niSCSI target: 50\n", 5, "is used twice"},
		{"base name required", "iSCSI:\niSCSI target: 10\n", 2, "Base name"},
		{"not needed when named", "iSCSI:\niSCSI target: 10\n Target name: " + fabW10 + "\n", 0, ""},
		{"derived name too long", "iSCSI:\n Base name: " + fabLongIQN(218) + "\niSCSI target: 10\n", 3, "derived name is too long or invalid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ps := mustFabrics(t, tc.in).CheckPlan(dev)
			switch {
			case tc.msg == "" && len(ps) > 0:
				t.Errorf("plan failed: %v", ps)
			case tc.msg != "" && (len(ps) == 0 || ps[0].Line != tc.line || !strings.Contains(ps[0].Msg, tc.msg)):
				t.Errorf("plan problems %v, want %q on line %d", ps, tc.msg, tc.line)
			}
		})
	}

	slots := ParseDeviceConf([]byte("Library: 10 CHANNEL: 00 TARGET: 00 LUN: 00\n\n" +
		"Drive: 11 CHANNEL: 00 TARGET: 01 LUN: 00\n Library ID: 10 Slot: 01\n\n" +
		"Drive: 12 CHANNEL: 00 TARGET: 02 LUN: 00\n Library ID: 10 Slot: 01\n"))
	ps := mustFabrics(t, "iSCSI:\n Base name: "+fabBase+"\niSCSI target: 10\n").CheckPlan(slots)
	if len(ps) != 1 || !strings.Contains(ps[0].Msg, "two devices on LUN 1") {
		t.Errorf("duplicate slot: %v", ps)
	}
	// Slot is read with %d into an int: glibc keeps the low 32 bits, so
	// 4294967297 is Slot 1 to mhvtl-fabrics.
	wide := ParseDeviceConf([]byte("Library: 10 CHANNEL: 00 TARGET: 00 LUN: 00\n\n" +
		"Drive: 11 CHANNEL: 00 TARGET: 01 LUN: 00\n Library ID: 10 Slot: 1\n\n" +
		"Drive: 12 CHANNEL: 00 TARGET: 02 LUN: 00\n Library ID: 10 Slot: 4294967297\n"))
	ps = mustFabrics(t, "iSCSI:\n Base name: "+fabBase+"\niSCSI target: 10\n").CheckPlan(wide)
	if len(ps) != 1 || !strings.Contains(ps[0].Msg, "two devices on LUN 1") {
		t.Errorf("slot 4294967297: %v, want LUN 1 twice", ps)
	}
	noSlot := ParseDeviceConf([]byte("Library: 10 CHANNEL: 00 TARGET: 00 LUN: 00\n\n" +
		"Drive: 11 CHANNEL: 00 TARGET: 01 LUN: 00\n Library ID: 10 Slot: 0\n"))
	ps = mustFabrics(t, "iSCSI:\n Base name: "+fabBase+"\niSCSI target: 10\n").CheckPlan(noSlot)
	if len(ps) != 1 || !strings.Contains(ps[0].Msg, "drive 11 in library 10 has no Slot") {
		t.Errorf("slot 0: %v", ps)
	}
}

// TestFabricsPlannedWWNs: the names fab_plan gives, derived or set, in
// file order, without the targets CheckPlan refuses.
func TestFabricsPlannedWWNs(t *testing.T) {
	dev := ParseDeviceConf([]byte(fabDeviceConf))
	got := mustFabrics(t, "iSCSI:\n Base name: "+fabBase+"\n"+
		"iSCSI target: 10\n"+
		"iSCSI target: 30\n Target name: iqn.2024-01.com.example:custom\n"+
		"iSCSI target: 50\n"+
		"iSCSI target: 99\n").PlannedWWNs(dev)
	want := []string{fabW10, "iqn.2024-01.com.example:custom", fabBase + ".tape50"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("PlannedWWNs = %q, want %q", got, want)
	}
}

// TestFabricsLastLineNUL: a last line without a newline that holds a NUL
// is read up to the NUL, as fab_conf_parse reads it (feof is set, so the
// fgets check passes, and the string functions stop at the NUL), and is an
// ambiguous problem; with a newline after it the line is refused.
func TestFabricsLastLineNUL(t *testing.T) {
	dev := ParseDeviceConf([]byte(fabDeviceConf))
	valid := "iSCSI:\n Base name: " + fabBase + "\niSCSI target: 10\n"
	c := ParseFabricsConf([]byte(valid + "# comment\x00"))
	if len(c.Problems) != 1 || !c.Problems[0].Ambiguous || c.Problems[0].Line != 4 || !strings.Contains(c.Problems[0].Msg, "NUL") {
		t.Errorf("problems %v", c.Problems)
	}
	if c.Writable() == nil {
		t.Error("writable")
	}
	if got, err := c.OwnershipWWNs(dev); err != nil || !slices.Contains(got, fabW10) {
		t.Errorf("OwnershipWWNs = %q, %v", got, err)
	}
	// The part before the NUL counts: here a Target name.
	c = ParseFabricsConf([]byte(valid + " Target name: iqn.2024-01.com.example:custom\x00junk"))
	if got := c.PlannedWWNs(dev); len(got) != 1 || got[0] != "iqn.2024-01.com.example:custom" {
		t.Errorf("PlannedWWNs = %q", got)
	}
	c = ParseFabricsConf([]byte(valid + "# comment\x00\n"))
	if len(c.Problems) != 1 || c.Problems[0].Ambiguous || !strings.Contains(c.Problems[0].Msg, "too long") {
		t.Errorf("NUL before a newline: %v", c.Problems)
	}
}

// TestFabricsOwnershipWWNs: a file with problems gives every name a target
// record could get, problems ignored, or an error when one cannot be told.
func TestFabricsOwnershipWWNs(t *testing.T) {
	dev := ParseDeviceConf([]byte(fabDeviceConf))
	for _, c := range []struct {
		name, in string
		want     []string // nil with err
		err      string
	}{
		{"no problems", "iSCSI:\n Base name: " + fabBase + "\niSCSI target: 10\n", []string{fabW10}, ""},
		{"bogus line", "iSCSI:\n Base name: " + fabBase + "\niSCSI target: 10\nbogus\n", []string{fabW10, fabBase + ".tape10"}, ""},
		{"bad Target name", "iSCSI:\n Base name: " + fabBase + "\niSCSI target: 30\n Target name: BAD\n",
			[]string{"BAD", fabBase + ".lib30", fabBase + ".tape30"}, ""},
		{"named, ID bad", "iSCSI:\niSCSI target: x\n Target name: iqn.2024-01.com.example:custom\n", []string{"iqn.2024-01.com.example:custom"}, ""},
		{"ID bad", "iSCSI:\n Base name: " + fabBase + "\niSCSI target: x\n", nil, "line 3: an iSCSI target record has no Target name and no ID"},
		{"no Base name", "iSCSI:\niSCSI target: 10\nbogus\n", nil, "line 2: an iSCSI target record has no Target name, the file no Base name"},
		{"no target", "iSCSI:\nbogus\n", nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := ParseFabricsConf([]byte(c.in)).OwnershipWWNs(dev)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Errorf("err %v, want %q", err, c.err)
				}
				return
			}
			if err != nil || !slices.Equal(got, c.want) {
				t.Errorf("OwnershipWWNs = %q, %v, want %q", got, err, c.want)
			}
		})
	}
}

// TestFabricsOwnershipWWNsDeviceConf: a device.conf that
// fab_topology_parse may read differently from the model gives every name
// each target record could get, without device.conf. Upstream reads it in
// fgets calls into a 1024-byte buffer, so the tail of a longer comment
// line is read as a line: here "Drive: 99", which plans target 99 as
// tape99 upstream while the model sees no Drive 99.
func TestFabricsOwnershipWWNsDeviceConf(t *testing.T) {
	long99 := "# " + strings.Repeat("x", 1021) + "Drive: 99\n"
	clean := ParseDeviceConf([]byte(fabDeviceConf))
	dev := ParseDeviceConf([]byte(fabDeviceConf + long99))
	if !FabricsTopologyExact(clean) || FabricsTopologyExact(dev) {
		t.Fatalf("FabricsTopologyExact clean %v, long comment %v", FabricsTopologyExact(clean), FabricsTopologyExact(dev))
	}
	for _, c := range []struct {
		name, in string
		want     []string
	}{
		{"base name", "iSCSI:\n Base name: " + fabBase + "\niSCSI target: 99\n", []string{fabBase + ".lib99", fabBase + ".tape99"}},
		{"target name", "iSCSI:\n Base name: " + fabBase + "\niSCSI target: 99\n Target name: iqn.2024-01.com.example:custom\n",
			[]string{"iqn.2024-01.com.example:custom", fabBase + ".lib99", fabBase + ".tape99"}},
		// fab_plan refuses a target with no Target name and no Base
		// name, and mhvtl-fabrics then creates none.
		{"no name", "iSCSI:\niSCSI target: 99\n", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			conf := ParseFabricsConf([]byte(c.in))
			if len(conf.Problems) > 0 {
				t.Fatalf("problems %v", conf.Problems)
			}
			if got := conf.PlannedWWNs(dev); len(got) != 0 {
				t.Errorf("PlannedWWNs = %q: the model should not see Drive 99", got)
			}
			if got, err := conf.OwnershipWWNs(dev); err != nil || !slices.Equal(got, c.want) {
				t.Errorf("OwnershipWWNs = %q, %v, want %q", got, err, c.want)
			}
		})
	}
	// The buffer test does not rely on device.conf's Problems: 1023 bytes
	// with the newline is read whole, 1024 are not, nor is a NUL.
	for _, c := range []struct {
		name, line string
		exact      bool
	}{
		{"1023 bytes", "#" + strings.Repeat("x", 1021) + "\n", true},
		{"1024 bytes", "#" + strings.Repeat("x", 1022) + "\n", false},
		{"1023 bytes CRLF", "#" + strings.Repeat("x", 1021) + "\r\n", false},
		{"1023 bytes, last line", "#" + strings.Repeat("x", 1022), true},
		{"NUL", "# x\x00Drive: 99\n", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := ParseDeviceConf([]byte(fabDeviceConf + c.line))
			d.Problems = nil
			if got := FabricsTopologyExact(d); got != c.exact {
				t.Errorf("FabricsTopologyExact = %v, want %v", got, c.exact)
			}
		})
	}
}

func TestFabricsEditCreate(t *testing.T) {
	const want = "VERSION: 1\n\n" +
		"iSCSI:\n Portal: 192.0.2.10:3260\n Base name: iqn.2003-01.org.linux-iscsi.vtl1:mhvtl\n\n" +
		"iSCSI target: 10\n Initiator name: iqn.2024-01.com.example:pbs1\n CHAP name: pbs1\n CHAP secret: change-me-0123\n"
	for name, in := range map[string]string{"empty": "", "VERSION only": "VERSION: 1\n"} {
		t.Run(name, func(t *testing.T) {
			c := ParseFabricsConf([]byte(in))
			if err := c.SetISCSI([]string{"192.0.2.10:3260"}, strp("iqn.2003-01.org.linux-iscsi.vtl1:mhvtl")); err != nil {
				t.Fatal(err)
			}
			if err := c.UpsertTarget(10, TargetEdit{
				Initiators: []string{"iqn.2024-01.com.example:pbs1"},
				CHAP:       &CHAPCreds{Name: "pbs1", Secret: "change-me-0123"},
			}); err != nil {
				t.Fatal(err)
			}
			w := want
			if in == "" {
				w = strings.TrimPrefix(want, "VERSION: 1\n\n")
			}
			if got := string(c.Render()); got != w {
				t.Errorf("got:\n%s\nwant:\n%s", got, w)
			}
		})
	}

	// Only comments: appended after them.
	c := mustFabrics(t, "# header\n")
	if err := c.SetISCSI(nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := string(c.Render()); got != "# header\n\niSCSI:\n" {
		t.Errorf("got %q", got)
	}
}

const fabEditBase = "VERSION: 1\n" +
	"iSCSI:\n" +
	" Portal: 192.0.2.10   # storage net\n" +
	" # old: 192.0.2.9\n" +
	" Base name: iqn.2024-01.com.example:vtl # main\n" +
	"\n" +
	"# PBS\n" +
	"iSCSI target: 10\n" +
	" initiator NAME: iqn.2024-01.com.example:pbs1   # first\n" +
	" Initiator name: iqn.2024-01.com.example:pbs2\n" +
	" CHAP name: pbs\n" +
	" CHAP secret: abcdefghijkl\n" +
	" # rotate yearly\n" +
	" Mutual CHAP name: vtl\n" +
	" Mutual CHAP secret: mnopqrstuvwx\n" +
	"\n" +
	"# tape 50\n" +
	"iSCSI target: 50\n" +
	" Initiator name: iqn.2024-01.com.example:pbs1\n"

func TestFabricsEditExisting(t *testing.T) {
	r := strings.NewReplacer
	cases := []struct {
		name string
		edit func(c *FabricsConf) error
		want string
	}{
		{"portals replaced", func(c *FabricsConf) error {
			return c.SetISCSI([]string{"192.0.2.11", "[2001:db8::1]"}, nil)
		}, r(" Portal: 192.0.2.10   # storage net\n", " Portal: 192.0.2.11\n Portal: [2001:db8::1]\n").Replace(fabEditBase)},
		{"portal kept, one added", func(c *FabricsConf) error {
			return c.SetISCSI([]string{"192.0.2.10", "192.0.2.11"}, nil)
		}, r("# storage net\n", "# storage net\n Portal: 192.0.2.11\n").Replace(fabEditBase)},
		{"portals removed", func(c *FabricsConf) error { return c.SetISCSI([]string{}, nil) },
			r(" Portal: 192.0.2.10   # storage net\n", "").Replace(fabEditBase)},
		{"base name rewritten in place", func(c *FabricsConf) error {
			return c.SetISCSI(nil, strp("iqn.2024-01.com.example:vtl2"))
		}, r(":vtl # main", ":vtl2 # main").Replace(fabEditBase)},
		{"base name removed", func(c *FabricsConf) error { return c.SetISCSI(nil, strp("")) },
			r(" Base name: iqn.2024-01.com.example:vtl # main\n", "").Replace(fabEditBase)},
		{"initiators, CHAP kept", func(c *FabricsConf) error {
			return c.UpsertTarget(10, TargetEdit{Initiators: []string{"iqn.2024-01.com.example:pbs1", "iqn.2024-01.com.example:pbs3"}})
		}, r(":pbs2\n", ":pbs3\n").Replace(fabEditBase)},
		{"CHAP rewritten", func(c *FabricsConf) error {
			return c.UpsertTarget(10, TargetEdit{CHAP: &CHAPCreds{Name: "pbs-new", Secret: "s3cret-012345"}})
		}, r(" CHAP name: pbs\n", " CHAP name: pbs-new\n", " CHAP secret: abcdefghijkl\n", " CHAP secret: s3cret-012345\n").Replace(fabEditBase)},
		{"mutual cleared", func(c *FabricsConf) error { return c.UpsertTarget(10, TargetEdit{ClearMutualCHAP: true}) },
			r(" Mutual CHAP name: vtl\n Mutual CHAP secret: mnopqrstuvwx\n", "").Replace(fabEditBase)},
		{"CHAP cleared clears mutual", func(c *FabricsConf) error { return c.UpsertTarget(10, TargetEdit{ClearCHAP: true}) },
			r(" CHAP name: pbs\n CHAP secret: abcdefghijkl\n", "", " Mutual CHAP name: vtl\n Mutual CHAP secret: mnopqrstuvwx\n", "").Replace(fabEditBase)},
		{"CHAP added to a target", func(c *FabricsConf) error {
			return c.UpsertTarget(50, TargetEdit{CHAP: &CHAPCreds{Name: "t50", Secret: "abcdefghijkl"}, TargetName: strp("iqn.2024-01.com.example:t50")})
		}, fabEditBase + " Target name: iqn.2024-01.com.example:t50\n CHAP name: t50\n CHAP secret: abcdefghijkl\n"},
		{"target name removed", func(c *FabricsConf) error { return c.UpsertTarget(50, TargetEdit{TargetName: strp("")}) }, fabEditBase},
		{"new target appended", func(c *FabricsConf) error {
			return c.UpsertTarget(30, TargetEdit{Initiators: []string{"iqn.2024-01.com.example:pbs2"}})
		}, fabEditBase + "\niSCSI target: 30\n Initiator name: iqn.2024-01.com.example:pbs2\n"},
		{"empty edit", func(c *FabricsConf) error { return c.UpsertTarget(10, TargetEdit{}) }, fabEditBase},
		// Removing a target keeps the comments above it.
		{"remove last target", func(c *FabricsConf) error { return c.RemoveTarget(50) },
			strings.TrimSuffix(fabEditBase, "iSCSI target: 50\n Initiator name: iqn.2024-01.com.example:pbs1\n")},
		{"remove middle target", func(c *FabricsConf) error { return c.RemoveTarget(10) },
			fabEditBase[:strings.Index(fabEditBase, "# PBS\n")+len("# PBS\n")] + "\n# tape 50\niSCSI target: 50\n Initiator name: iqn.2024-01.com.example:pbs1\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := mustFabrics(t, fabEditBase)
			if err := tc.edit(c); err != nil {
				t.Fatal(err)
			}
			if got := string(c.Render()); got != tc.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
			}
			mustFabrics(t, tc.want)
		})
	}

	c := mustFabrics(t, fabEditBase)
	if err := c.UpsertTarget(10, TargetEdit{Initiators: []string{"iqn.2024-01.com.example:pbs1"}}); err != nil {
		t.Fatal(err)
	}
	if ts := c.Targets(); !ts[0].HasCHAP || !ts[0].HasMutualCHAP || len(ts[0].Initiators) != 1 {
		t.Errorf("CHAP not kept: %+v", ts[0])
	}
	if err := c.RemoveTarget(99); !errors.Is(err, ErrNotFound) {
		t.Errorf("RemoveTarget(99) = %v", err)
	}
}

const fabEditPerInit = "iSCSI:\n" +
	"iSCSI target: 10\n" +
	" CHAP name: shared\n" +
	" CHAP secret: rrrrrrrrrrrrrrrr\n" +
	" Initiator name: iqn.2024-01.com.example:a\n" +
	"  Initiator CHAP name: a\n" +
	"  # own secret\n" +
	"  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n" +
	"  Initiator mutual CHAP name: vtl\n" +
	"  Initiator mutual CHAP secret: tttttttttttttttt\n" +
	" Initiator name: iqn.2024-01.com.example:b\n" +
	" Initiator name: iqn.2024-01.com.example:c\n" +
	"  Initiator CHAP name: c\n" +
	"  Initiator CHAP secret: cccccccccccccccc\n" +
	" Mutual CHAP name: vtl\n" +
	" Mutual CHAP secret: mmmmmmmmmmmmmmmm\n"

// TestFabricsEditPerInitiator: an initiator's own CHAP lines go and stay
// with its Initiator name line, new initiators come after them, and the
// clears turn CHAP or mutual CHAP off for every initiator.
func TestFabricsEditPerInitiator(t *testing.T) {
	const (
		a = "iqn.2024-01.com.example:a"
		b = "iqn.2024-01.com.example:b"
		c = "iqn.2024-01.com.example:c"
		d = "iqn.2024-01.com.example:d"
	)
	ownA := "  Initiator CHAP name: a\n  # own secret\n  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n" +
		"  Initiator mutual CHAP name: vtl\n  Initiator mutual CHAP secret: tttttttttttttttt\n"
	ownC := "  Initiator CHAP name: c\n  Initiator CHAP secret: cccccccccccccccc\n"
	r := strings.NewReplacer
	cases := []struct {
		name string
		edit TargetEdit
		want string
	}{
		{"initiator removed with its lines", TargetEdit{Initiators: []string{b, c}},
			r(" Initiator name: "+a+"\n"+ownA, "").Replace(fabEditPerInit)},
		{"last initiator removed with its lines", TargetEdit{Initiators: []string{a, b}},
			r(" Initiator name: "+c+"\n"+ownC, "").Replace(fabEditPerInit)},
		{"initiator added after the last one's lines", TargetEdit{Initiators: []string{a, b, c, d}},
			r(ownC, ownC+" Initiator name: "+d+"\n").Replace(fabEditPerInit)},
		{"last one replaced", TargetEdit{Initiators: []string{a, b, d}},
			r(" Initiator name: "+c+"\n"+ownC, " Initiator name: "+d+"\n").Replace(fabEditPerInit)},
		{"record CHAP rewritten, initiators' kept", TargetEdit{CHAP: &CHAPCreds{Name: "shared2", Secret: "ssssssssssssssss"},
			MutualCHAP: &CHAPCreds{Name: "vtl", Secret: "nnnnnnnnnnnnnnnn"}},
			r(" CHAP name: shared\n", " CHAP name: shared2\n", " CHAP secret: rrrrrrrrrrrrrrrr\n", " CHAP secret: ssssssssssssssss\n",
				" Mutual CHAP secret: mmmmmmmmmmmmmmmm\n", " Mutual CHAP secret: nnnnnnnnnnnnnnnn\n").Replace(fabEditPerInit)},
		{"CHAP cleared for every initiator", TargetEdit{ClearCHAP: true},
			"iSCSI:\niSCSI target: 10\n Initiator name: " + a + "\n  # own secret\n Initiator name: " + b + "\n Initiator name: " + c + "\n"},
		{"mutual CHAP cleared for every initiator", TargetEdit{ClearMutualCHAP: true},
			r("  Initiator mutual CHAP name: vtl\n  Initiator mutual CHAP secret: tttttttttttttttt\n", "",
				" Mutual CHAP name: vtl\n Mutual CHAP secret: mmmmmmmmmmmmmmmm\n", "").Replace(fabEditPerInit)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conf := mustFabrics(t, fabEditPerInit)
			if err := conf.UpsertTarget(10, tc.edit); err != nil {
				t.Fatal(err)
			}
			if got := string(conf.Render()); got != tc.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
			}
			mustFabrics(t, tc.want)
		})
	}

	// A new initiator falls back to the record's CHAP; without any, the
	// edit is refused: every initiator has CHAP or none has.
	conf := mustFabrics(t, "iSCSI:\niSCSI target: 10\n Initiator name: "+a+"\n"+ownC)
	err := conf.UpsertTarget(10, TargetEdit{Initiators: []string{a, d}})
	if err == nil || !strings.Contains(err.Error(), "initiator "+a+" has CHAP and "+d+" has none") {
		t.Errorf("err = %v", err)
	}
	// The secrets of removed lines are gone from the file.
	conf = mustFabrics(t, fabEditPerInit)
	if err := conf.UpsertTarget(10, TargetEdit{ClearCHAP: true}); err != nil {
		t.Fatal(err)
	}
	if conf.HasSecret() {
		t.Error("HasSecret after clearing CHAP")
	}
}

// TestFabricsEditInitiatorComments: a removed initiator takes the comments
// directly after its last own line, which would be left above the next
// initiator, but not one before a record line, between its lines or after
// them, nor one above the next record's header.
func TestFabricsEditInitiatorComments(t *testing.T) {
	const (
		a = "iqn.2024-01.com.example:a"
		b = "iqn.2024-01.com.example:b"
	)
	ownB := "  Initiator CHAP name: b\n  Initiator CHAP secret: bbbbbbbbbbbbbbbb\n"
	cases := []struct{ name, in, want string }{
		{"comment after the last own line goes",
			"iSCSI:\niSCSI target: 10\n Initiator name: " + a + "\n  Initiator CHAP name: a\n  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n" +
				"  # rotated 2026-11\n  # by hand\n Initiator name: " + b + "\n" + ownB + "\n# next record\n",
			"iSCSI:\niSCSI target: 10\n Initiator name: " + b + "\n" + ownB + "\n# next record\n"},
		{"comment after an initiator without CHAP goes, the blank line stops it",
			"iSCSI:\niSCSI target: 10\n Initiator name: " + b + "\n Initiator name: " + a + "\n # a's note\n\n# next record\n",
			"iSCSI:\niSCSI target: 10\n Initiator name: " + b + "\n\n# next record\n"},
		{"comment of a record line after the last own line stays",
			"iSCSI:\niSCSI target: 10\n Initiator name: " + b + "\n Initiator name: " + a + "\n # custom name\n Target name: iqn.2024-01.com.example:t10\n",
			"iSCSI:\niSCSI target: 10\n Initiator name: " + b + "\n # custom name\n Target name: iqn.2024-01.com.example:t10\n"},
		{"comment above the next record's header stays",
			"iSCSI:\niSCSI target: 10\n Initiator name: " + b + "\n Initiator name: " + a + "\n# library 20: the backup library\niSCSI target: 20\n Initiator name: " + b + "\n",
			"iSCSI:\niSCSI target: 10\n Initiator name: " + b + "\n# library 20: the backup library\niSCSI target: 20\n Initiator name: " + b + "\n"},
		{"comment of a record line between the lines stays",
			"iSCSI:\niSCSI target: 10\n Initiator name: " + a + "\n # record mutual\n Target name: iqn.2024-01.com.example:t10\n" +
				"  Initiator CHAP name: a\n  # a's secret\n  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n Initiator name: " + b + "\n" + ownB,
			"iSCSI:\niSCSI target: 10\n # record mutual\n Target name: iqn.2024-01.com.example:t10\n Initiator name: " + b + "\n" + ownB},
		{"indented comment above the next record's comment block goes",
			"iSCSI:\niSCSI target: 10\n Initiator name: " + b + "\n" + ownB + " Initiator name: " + a + "\n  Initiator CHAP name: a\n  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n" +
				" # a1 aaaaaaaaaaaaaaaa\n# lib20\niSCSI target: 20\n Initiator name: " + b + "\n",
			"iSCSI:\niSCSI target: 10\n Initiator name: " + b + "\n" + ownB + "# lib20\niSCSI target: 20\n Initiator name: " + b + "\n"},
		{"indented comments only above the next header go",
			"iSCSI:\niSCSI target: 10\n Initiator name: " + b + "\n Initiator name: " + a + "\n # a1\n  # a2\niSCSI target: 20\n Initiator name: " + b + "\n",
			"iSCSI:\niSCSI target: 10\n Initiator name: " + b + "\niSCSI target: 20\n Initiator name: " + b + "\n"},
		{"comment directly above an own line goes, that of a record line stays",
			"iSCSI:\niSCSI target: 10\n Initiator name: " + a + "\n  Initiator CHAP name: a\n # tn\n Target name: iqn.2024-01.com.example:t10\n" +
				"  # sec aaaaaaaaaaaaaaaa\n  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n Initiator name: " + b + "\n" + ownB,
			"iSCSI:\niSCSI target: 10\n # tn\n Target name: iqn.2024-01.com.example:t10\n Initiator name: " + b + "\n" + ownB},
		{"comments above an own line go back to the blank line",
			"iSCSI:\niSCSI target: 10\n Initiator name: " + a + "\n  Initiator CHAP name: a\n # tn\n Target name: iqn.2024-01.com.example:t10\n" +
				"\n  # old aaaaaaaaaaaaaaaa\n  # sec\n  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n Initiator name: " + b + "\n" + ownB,
			"iSCSI:\niSCSI target: 10\n # tn\n Target name: iqn.2024-01.com.example:t10\n\n Initiator name: " + b + "\n" + ownB},
		{"comment above the Initiator name after a kept initiator goes",
			"iSCSI:\niSCSI target: 10\n Initiator name: " + b + "\n" + ownB + " # a: secret aaaaaaaaaaaaaaaa\n Initiator name: " + a +
				"\n  Initiator CHAP name: a\n  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n Target name: iqn.2024-01.com.example:t10\n",
			"iSCSI:\niSCSI target: 10\n Initiator name: " + b + "\n" + ownB + " Target name: iqn.2024-01.com.example:t10\n"},
		{"comment directly after the header stays",
			"iSCSI:\niSCSI target: 10\n # library 10\n Initiator name: " + a + "\n Initiator name: " + b + "\n",
			"iSCSI:\niSCSI target: 10\n # library 10\n Initiator name: " + b + "\n"},
		{"last initiator goes with the comment above it",
			"iSCSI:\niSCSI target: 10\n Initiator name: " + b + "\n # a's host\n Initiator name: " + a + "\n",
			"iSCSI:\niSCSI target: 10\n Initiator name: " + b + "\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conf := mustFabrics(t, tc.in)
			if err := conf.UpsertTarget(10, TargetEdit{Initiators: []string{b}}); err != nil {
				t.Fatal(err)
			}
			if got := string(conf.Render()); got != tc.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
			}
			mustFabrics(t, tc.want)
		})
	}
}

func TestFabricsEditSample(t *testing.T) {
	sample := readFabricsSample(t)
	const init = " Initiator name: iqn.2024-01.com.example:pbs1\n"

	c := mustFabrics(t, sample)
	if err := c.UpsertTarget(10, TargetEdit{CHAP: &CHAPCreds{Name: "pbs1", Secret: "s3cret-012345"}}); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(sample, init, init+" CHAP name: pbs1\n CHAP secret: s3cret-012345\n", 1)
	if got := string(c.Render()); got != want {
		t.Errorf("CHAP added:\n%s", got)
	}

	// Removing the only target takes the commented-out CHAP lines after it
	// but keeps the comment block above it, which documents the record
	// format and its SECURITY warning.
	c = mustFabrics(t, sample)
	if err := c.RemoveTarget(10); err != nil {
		t.Fatal(err)
	}
	end := strings.Index(sample, "iSCSI target: 10\n")
	got := string(c.Render())
	if got != sample[:end] {
		t.Errorf("target removed:\n%s", got)
	}
	if !strings.Contains(got, "An Initiator name is an identity, not a credential") {
		t.Error("the sample's SECURITY comment was removed with the target")
	}
}

func TestFabricsEditLineEndings(t *testing.T) {
	c := mustFabrics(t, "iSCSI:\n Portal: 192.0.2.1")
	if err := c.UpsertTarget(10, TargetEdit{Initiators: []string{"iqn.2024-01.x:a"}}); err != nil {
		t.Fatal(err)
	}
	if got, w := string(c.Render()), "iSCSI:\n Portal: 192.0.2.1\n\niSCSI target: 10\n Initiator name: iqn.2024-01.x:a"; got != w {
		t.Errorf("no final newline: got %q", got)
	}
	if err := c.RemoveTarget(10); err != nil {
		t.Fatal(err)
	}
	if got := string(c.Render()); got != "iSCSI:\n Portal: 192.0.2.1" {
		t.Errorf("no final newline after remove: got %q", got)
	}

	c = mustFabrics(t, "iSCSI:\r\n Portal: 192.0.2.1\r\n")
	if err := c.SetISCSI(nil, strp("iqn.2024-01.x:vtl")); err != nil {
		t.Fatal(err)
	}
	if got, w := string(c.Render()), "iSCSI:\r\n Portal: 192.0.2.1\r\n Base name: iqn.2024-01.x:vtl\r\n"; got != w {
		t.Errorf("CRLF: got %q", got)
	}
}

func TestFabricsEditRefused(t *testing.T) {
	cases := []struct {
		name string
		edit func(c *FabricsConf) error
		msg  string
	}{
		{"bad portal", func(c *FabricsConf) error { return c.SetISCSI([]string{"host.example"}, nil) }, "is not ADDRESS"},
		{"portal conflict", func(c *FabricsConf) error { return c.SetISCSI([]string{"192.0.2.10", "0.0.0.0"}, nil) }, "repeats or overlaps"},
		{"portal twice", func(c *FabricsConf) error { return c.SetISCSI([]string{"192.0.2.1", "192.0.2.1"}, nil) }, "listed twice"},
		{"comment in value", func(c *FabricsConf) error { return c.SetISCSI([]string{"192.0.2.1 #x"}, nil) }, "starts a comment"},
		{"newline in value", func(c *FabricsConf) error { return c.SetISCSI(nil, strp("iqn.2024-01.x:a\nFC:")) }, "control character"},
		{"bad base name", func(c *FabricsConf) error { return c.SetISCSI(nil, strp("IQN.x")) }, "is not a lower case iqn. name"},
		{"upper-case initiator", func(c *FabricsConf) error {
			return c.UpsertTarget(10, TargetEdit{Initiators: []string{"IQN.2024-01.x:a"}})
		}, "is not an iSCSI name"},
		{"initiator twice", func(c *FabricsConf) error {
			return c.UpsertTarget(10, TargetEdit{Initiators: []string{"iqn.2024-01.x:a", "iqn.2024-01.x:a"}})
		}, "listed twice"},
		{"blank in secret", func(c *FabricsConf) error {
			return c.UpsertTarget(10, TargetEdit{CHAP: &CHAPCreds{Name: "a", Secret: "hunt er2"}})
		}, "chap secret must be printable"},
		{"secret without name", func(c *FabricsConf) error {
			return c.UpsertTarget(10, TargetEdit{CHAP: &CHAPCreds{Secret: "abcdefghijkl"}})
		}, "needs both a name and a secret"},
		{"same mutual secret", func(c *FabricsConf) error {
			return c.UpsertTarget(10, TargetEdit{MutualCHAP: &CHAPCreds{Name: "m", Secret: "abcdefghijkl"}})
		}, "a CHAP secret is a mutual CHAP secret of target 10"},
		{"short secret", func(c *FabricsConf) error {
			return c.UpsertTarget(10, TargetEdit{CHAP: &CHAPCreds{Name: "a", Secret: "abcdefghijk"}})
		}, "chap secret is shorter than 12 octets (96 bits)"},
		{"mutual secret is another target's CHAP secret", func(c *FabricsConf) error {
			return c.UpsertTarget(50, TargetEdit{CHAP: &CHAPCreds{Name: "a", Secret: "zyxwvutsrqpo"},
				MutualCHAP: &CHAPCreds{Name: "m", Secret: "abcdefghijkl"}})
		}, "target 10: a CHAP secret is a mutual CHAP secret of target 50"},
		{"mutual without CHAP", func(c *FabricsConf) error {
			return c.UpsertTarget(50, TargetEdit{MutualCHAP: &CHAPCreds{Name: "m", Secret: "mnopqrstuvwx"}})
		}, "mutual CHAP needs CHAP"},
		{"mutual set while CHAP cleared", func(c *FabricsConf) error {
			return c.UpsertTarget(10, TargetEdit{ClearCHAP: true, MutualCHAP: &CHAPCreds{Name: "m", Secret: "mnopqrstuvwx"}})
		}, "both set and cleared"},
		{"CHAP set and cleared", func(c *FabricsConf) error {
			return c.UpsertTarget(10, TargetEdit{ClearCHAP: true, CHAP: &CHAPCreds{Name: "a", Secret: "abcdefghijkl"}})
		}, "both set and cleared"},
		{"negative id", func(c *FabricsConf) error { return c.UpsertTarget(-1, TargetEdit{}) }, "needs a device.conf"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := mustFabrics(t, fabEditBase)
			before := string(c.Render())
			err := tc.edit(c)
			if err == nil || !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("err = %v, want %q", err, tc.msg)
			}
			if strings.Contains(err.Error(), "hunt er2") || strings.Contains(err.Error(), "mnopqrstuvwx") {
				t.Errorf("error leaks a secret: %v", err)
			}
			if got := string(c.Render()); got != before {
				t.Errorf("file changed by a refused edit:\n%s", got)
			}
			if c.Writable() != nil {
				t.Errorf("model left with problems: %v", c.Problems)
			}
			// Only checkDirections' refusal is marked Direction.
			var refused *EditRefusedError
			isRefused := errors.As(err, &refused)
			direction := strings.Contains(tc.msg, "mutual CHAP secret of target")
			if isRefused && (refused.Direction != direction || refused.AnyDirection != direction) || direction && !isRefused {
				t.Errorf("refused %v, Direction %v, want %v", isRefused, isRefused && refused.Direction, direction)
			}
		})
	}

	// A Target name another target has.
	c := mustFabrics(t, fabEditBase+" Target name: iqn.2024-01.x:t\n")
	if err := c.UpsertTarget(10, TargetEdit{TargetName: strp("iqn.2024-01.x:t")}); err == nil || !strings.Contains(err.Error(), "is used twice") {
		t.Errorf("duplicate target name: %v", err)
	}
	// With a direction problem after it, the refusal is per the first
	// problem, but AnyDirection is set.
	c = mustFabrics(t, fabEditBase+" Target name: iqn.2024-01.x:t\n")
	var refused *EditRefusedError
	err := c.UpsertTarget(10, TargetEdit{TargetName: strp("iqn.2024-01.x:t"), MutualCHAP: &CHAPCreds{Name: "m", Secret: "abcdefghijkl"}})
	if !errors.As(err, &refused) || refused.Direction || !refused.AnyDirection || !strings.Contains(err.Error(), "is used twice") {
		t.Errorf("duplicate target name and direction: %v %+v", err, refused)
	}
	// A target needs an iSCSI record.
	c = mustFabrics(t, "VERSION: 1\n")
	if err := c.UpsertTarget(10, TargetEdit{}); err == nil || !strings.Contains(err.Error(), "need an iSCSI record") {
		t.Errorf("target without iSCSI record: %v", err)
	}
	// No edit on a file with problems.
	bad := ParseFabricsConf([]byte("iSCSI:\n Portl: 1.2.3.4\niSCSI target: 10\n"))
	for _, err := range []error{
		bad.SetISCSI(nil, nil),
		bad.UpsertTarget(10, TargetEdit{}),
		bad.RemoveTarget(10),
	} {
		if err == nil || !strings.Contains(err.Error(), "line 2") || !strings.Contains(err.Error(), "portl") {
			t.Errorf("edit on a bad file: %v", err)
		}
	}
}

func TestRedactFabrics(t *testing.T) {
	in := "iSCSI target: 10\n" +
		" chap SECRET: abcdefghijkl\n" +
		"\tMutual  CHAP Secret:mnopqrstuvwx # c\r\n" +
		"# CHAP secret: change-me-0123\n" +
		" CHAP name: pbs\n" +
		" CHAP secret hunter2\n" +
		" CHAP secret:\n" +
		"#   CHAP name, CHAP secret:\n" +
		"# Keep this file mode 0600 when it holds a CHAP secret; mhvtl-fabrics refuses\n" +
		"garbage line\n" +
		"CHAP Secret: col1secret"
	want := "iSCSI target: 10\n" +
		" chap SECRET: ********\n" +
		"\tMutual  CHAP Secret:********\r\n" +
		"# CHAP secret: ********\n" +
		" CHAP name: pbs\n" +
		" CHAP secret ********\n" +
		" CHAP secret:\n" +
		"#   CHAP name, CHAP secret:\n" +
		"# Keep this file mode 0600 when it holds a CHAP secret; mhvtl-fabrics refuses\n" +
		"garbage line\n" +
		"CHAP Secret: ********"
	if got := string(RedactFabrics([]byte(in))); got != want {
		t.Errorf("got:\n%q\nwant:\n%q", got, want)
	}

	// The sample: only its commented-out secret changes.
	sample := readFabricsSample(t)
	if got, w := string(RedactFabrics([]byte(sample))), strings.Replace(sample, "#  Initiator CHAP secret: <output of: openssl rand -base64 12>", "#  Initiator CHAP secret: ********", 1); got != w {
		t.Errorf("sample redaction changed other lines:\n%s", got)
	}
	// A file without secrets is unchanged.
	if got := RedactFabrics([]byte(fabEditBase[:40])); string(got) != fabEditBase[:40] {
		t.Errorf("changed: %q", got)
	}
	if got := string(RedactFabrics([]byte(fabEditBase))); strings.Contains(got, "abcdefghijkl") || strings.Contains(got, "mnopqrstuvwx") {
		t.Errorf("secret left: %s", got)
	}
}

// TestFabricsDiff: the diff masks secrets and still shows a secret-only
// change, as a masked line removed and added.
func TestFabricsDiff(t *testing.T) {
	a := "iSCSI target: 10\n Initiator name: iqn.2024-01.com.example:a\n CHAP name: a\n CHAP secret: old-secret-0123\n"
	b := strings.Replace(a, "old-secret-0123", "new-secret-4567", 1)
	got := FabricsDiff([]byte(a), []byte(b))
	want := "--- fabrics.conf\n+++ fabrics.conf\n@@ line 4 @@\n- CHAP secret: ********\n+ CHAP secret: ********\n"
	if got != want {
		t.Errorf("FabricsDiff = %q, want %q", got, want)
	}
}

// TestRedactFabricsAnySpace: split_field collapses any isspace() byte in a
// field name, so " CHAP\vsecret:" names a secret and is masked.
func TestRedactFabricsAnySpace(t *testing.T) {
	for _, sep := range []string{" ", "\t", "\v", "\f", "\r", " \v "} {
		in := "iSCSI target: 10\n Mutual" + sep + "CHAP" + sep + "secret: OLDSECRET11\n"
		got := string(RedactFabrics([]byte(in)))
		if strings.Contains(got, "OLDSECRET11") {
			t.Errorf("sep %q: not masked: %q", sep, got)
		}
		if s := FabricsSecrets([]byte(in)); len(s) == 0 || s[0] != "OLDSECRET11" {
			t.Errorf("sep %q: FabricsSecrets = %q", sep, s)
		}
	}
}

// TestRedactFabricsInitiatorSecrets: the per-initiator secret lines of
// fabrics.conf(5) are masked like the record's, in any case and spacing,
// commented out or not, in the redaction, the secrets list, the diff and
// MaskFileLine's input.
func TestRedactFabricsInitiatorSecrets(t *testing.T) {
	for _, line := range []string{
		"  Initiator CHAP secret: OLDSECRET11xx",
		"  Initiator mutual CHAP secret: OLDSECRET11xx",
		"\tinitiator  MUTUAL\vchap secret:OLDSECRET11xx # c",
		"#  Initiator CHAP secret: OLDSECRET11xx",
		" Initiator CHAP secret OLDSECRET11xx",
		" InitiatorCHAPsecret: OLDSECRET11xx",
	} {
		in := "iSCSI target: 10\n Initiator name: iqn.2024-01.com.example:a\n" + line + "\n"
		if got := string(RedactFabrics([]byte(in))); strings.Contains(got, "OLDSECRET11") || !strings.Contains(got, SecretMask) {
			t.Errorf("%q: not masked: %q", line, got)
		}
		if s := FabricsSecrets([]byte(in)); len(s) == 0 || !strings.HasPrefix(s[0], "OLDSECRET11xx") {
			t.Errorf("%q: FabricsSecrets = %q", line, s)
		}
		if d := FabricsDiff(nil, []byte(in)); strings.Contains(d, "OLDSECRET11") {
			t.Errorf("%q: diff shows the secret: %q", line, d)
		}
		if got := MaskFileLine(line, FabricsSecrets([]byte(in))); strings.Contains(got, "OLDSECRET11") {
			t.Errorf("%q: MaskFileLine = %q", line, got)
		}
	}
	// A malformed line is reported under the canonical name.
	for line, want := range map[string]string{
		"  Initiator CHAP secret hunter2:":        "initiator chap secret",
		"  Initiator mutual CHAP secret hunter2:": "initiator mutual chap secret",
	} {
		c := ParseFabricsConf([]byte("iSCSI:\niSCSI target: 10\n Initiator name: iqn.2024-01.com.example:a\n" + line + "\n"))
		if len(c.Problems) == 0 {
			t.Errorf("%q: no problem", line)
		}
		for _, p := range c.Problems {
			if strings.Contains(p.Msg, "hunter2") || !strings.Contains(p.Msg, want) {
				t.Errorf("%q: problem %q", line, p.Msg)
			}
		}
	}
}

// A secret that contains another is masked whole, whatever the order the
// secrets come in.
func TestMaskSecrets(t *testing.T) {
	const short, long = "abcdefghijkl", "abcdefghijkl-mnop"
	for _, secrets := range [][]string{{short, long}, {long, short}} {
		if got := MaskSecrets("x "+long+" y "+short, secrets); got != "x "+SecretMask+" y "+SecretMask {
			t.Errorf("MaskSecrets(%q) = %q", secrets, got)
		}
	}
	if got := MaskSecrets("abc", []string{""}); got != "abc" {
		t.Errorf("empty secret: %q", got)
	}
}

// TestMaskFileLine: stored secrets are masked in comments, trailing
// comments and lines of unknown kind, not in the value of a field a client
// sets and reads in clear.
func TestMaskFileLine(t *testing.T) {
	const sec = "hunter2-Secret"
	secrets := []string{sec}
	for _, c := range []struct{ in, want string }{
		{" CHAP name: x" + sec + "y", " CHAP name: x" + sec + "y"},
		{" Initiator name: iqn.2024-01.com.example:" + sec, " Initiator name: iqn.2024-01.com.example:" + sec},
		{" Target name: iqn.2024-01.com.example:t # was " + sec, " Target name: iqn.2024-01.com.example:t # was " + SecretMask},
		{"\tMutual CHAP name:\t" + sec + "\t# " + sec, "\tMutual CHAP name:\t" + sec + "\t# " + SecretMask},
		{"iSCSI target: 10 # " + sec, "iSCSI target: 10 # " + SecretMask},
		{"# CHAP name: " + sec, "# CHAP name: " + SecretMask},
		{" Unknown field: " + sec, " Unknown field: " + SecretMask},
		{" CHAP secret: " + sec, " CHAP secret: " + SecretMask},
		{"Portal: " + sec, "Portal: " + SecretMask}, // column 1: not a field
		{"garbage " + sec, "garbage " + SecretMask},
	} {
		if got := MaskFileLine(c.in, secrets); got != c.want {
			t.Errorf("MaskFileLine(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestRedactComment: whole-line and trailing comments, as fab_conf_parse
// and split_field find them, keep their indentation and '#' and lose their
// text; a '#' not after a blank is part of the value.
func TestRedactComment(t *testing.T) {
	ph := "# " + CommentPlaceholder
	for _, c := range []struct{ in, want string }{
		{"# was: hunter2-Secret", ph},
		{" \t# old", " \t" + ph},
		{"#", ph},
		{" Target name: iqn.2024-01.com.example:t # was x", " Target name: iqn.2024-01.com.example:t " + ph},
		{"iSCSI target: 10\t#x", "iSCSI target: 10\t" + ph},
		{" CHAP name: a#b", " CHAP name: a#b"},
		{" Portal: 192.0.2.1:3260", " Portal: 192.0.2.1:3260"},
		{"", ""},
	} {
		if got := RedactComment(c.in); got != c.want {
			t.Errorf("RedactComment(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// Mirrors test_parse_allowed_networks: each value kept with its canonical
// address (inet_ntop), prefix and family, in file order.
func TestFabricsAllowedNetworks(t *testing.T) {
	long := "10.0.0.0/" + strings.Repeat("0", 71-len("10.0.0.0/")-1) + "8" // 71 bytes, the longest accepted
	c := mustFabrics(t, "iSCSI:\n"+
		" Portal: [::0]\n"+
		" Allowed network: 192.0.2.0/24\n"+
		" allowed   NETWORK: 2001:DB8:0::/32 # site B\n"+
		" Allowed network: 192.0.2.7\n"+
		" Allowed network: ::1.2.3.4\n"+
		" Allowed network: "+long+"\n")
	want := []fabNetwork{
		{"192.0.2.0/24", "192.0.2.0", 24, false},
		{"2001:DB8:0::/32", "2001:db8::", 32, true},
		{"192.0.2.7", "192.0.2.7", 32, false},
		{"::1.2.3.4", "::1.2.3.4", 128, true},
		{long, "10.0.0.0", 8, false},
	}
	if got := c.find(fabISCSI, 0).networks; !reflect.DeepEqual(got, want) {
		t.Errorf("networks = %+v, want %+v", got, want)
	}
}

// TestFabricsClearValues: the values of the fields a client sets and
// reads in clear, not a secret, a comment or a commented-out line.
func TestFabricsClearValues(t *testing.T) {
	vals := FabricsClearValues([]byte("iSCSI:\n Base name: iqn.b\n Allowed network: 192.0.2.0/24\niSCSI target: 10\n CHAP name: n1 # c\n CHAP secret: s\n# Initiator name: iqn.c\n"))
	if strings.Join(vals, ",") != "iqn.b,192.0.2.0/24,10,n1" {
		t.Errorf("FabricsClearValues = %q", vals)
	}
}

// TestFabricsProblemSecretName: a malformed secret line whose secret runs
// into the field name is reported under the canonical name, with a colon
// or blanks of any kind between the words.
func TestFabricsProblemSecretName(t *testing.T) {
	for _, line := range []string{
		" CHAP secret hunter2:",
		" CHAP\vsecret hunter2:",
		" CHAP secret hunter2: more",
		" Mutual CHAP secret hunter2:",
		" mutual\vchap\fsecret hunter2: x",
	} {
		c := ParseFabricsConf([]byte("iSCSI:\niSCSI target: 10\n" + line + "\n"))
		if len(c.Problems) == 0 {
			t.Errorf("%q: no problem", line)
			continue
		}
		for _, p := range c.Problems {
			if strings.Contains(p.Msg, "hunter2") || !strings.Contains(p.Msg, "chap secret") {
				t.Errorf("%q: problem %q", line, p.Msg)
			}
		}
	}
	// Outside a target too.
	for _, in := range []string{"CHAP secret hunter2: x\n", " CHAP secret hunter2: x\n", "iSCSI:\n CHAP secret hunter2: x\n"} {
		for _, p := range ParseFabricsConf([]byte(in)).Problems {
			if strings.Contains(p.Msg, "hunter2") {
				t.Errorf("%q: problem %q", in, p.Msg)
			}
		}
	}
}

// TestPlaceholdSecrets: the secret lines asked for get the placeholder,
// with their spacing and comment; other lines and targets stay.
func TestPlaceholdSecrets(t *testing.T) {
	in := "iSCSI:\n Base name: " + fabBase + "\n" +
		"iSCSI target: 10\n Initiator name: iqn.2024-01.com.example:pbs1\n CHAP name: a\n CHAP  secret:  s1-secret-0001 # kept\n" +
		" Mutual CHAP name: b\n Mutual CHAP secret: s2-secret-0002\n" +
		"iSCSI target: 30\n Target name: iqn.2024-01.com.example:t30\n Initiator name: iqn.2024-01.com.example:pbs1\n CHAP name: c\n CHAP secret: s3-secret-0003\n"
	got := string(PlaceholdSecrets([]byte(in), 10, true, false))
	want := strings.Replace(in, "s1-secret-0001", secretPlaceholder, 1)
	if got != want {
		t.Errorf("chap of 10:\n%s\nwant\n%s", got, want)
	}
	got = string(PlaceholdSecrets([]byte(in), 10, false, true))
	if got != strings.Replace(in, "s2-secret-0002", secretPlaceholder, 1) {
		t.Errorf("mutual of 10:\n%s", got)
	}
	if got := string(PlaceholdSecrets([]byte(in), 99, true, true)); got != in {
		t.Errorf("no such target changed the file:\n%s", got)
	}
	if validCHAP(secretPlaceholder) {
		t.Error("the placeholder is a valid secret")
	}
}

// TestRedactFabricsLeadingSpace: indentation is any isspace() byte to the
// parser, so " \vCHAP secret:" and "#\fCHAP secret:" are secret lines
// (Codex re-review 2026-11-13).
func TestRedactFabricsLeadingSpace(t *testing.T) {
	for _, lead := range []string{"\v", " \v", "\f", "\r ", "#\v", " #\f"} {
		in := "iSCSI target: 10\n" + lead + "CHAP secret: OLDSECRET11\n"
		if got := string(RedactFabrics([]byte(in))); strings.Contains(got, "OLDSECRET11") {
			t.Errorf("lead %q: not masked: %q", lead, got)
		}
		if s := FabricsSecrets([]byte(in)); len(s) == 0 || s[0] != "OLDSECRET11" {
			t.Errorf("lead %q: FabricsSecrets = %q", lead, s)
		}
	}
}

// Demo mode: yes/no in any case, a repeat must agree, anything else is
// refused (fab target_field in upstream mhVTL 9b57d4d).
func TestFabricsDemoMode(t *testing.T) {
	const head = "iSCSI:\n Base name: iqn.2024-01.x:a\niSCSI target: 1\n"
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{head + " Demo mode: yes\n", true},
		{head + " demo   MODE: YES\n", true},
		{head + " Demo mode: no\n", false},
		{head + " Demo mode: yes\n Demo mode: Yes\n", true},
		{head, false},
	} {
		ts := mustFabrics(t, tc.in).Targets()
		if len(ts) != 1 || ts[0].DemoMode != tc.want {
			t.Errorf("%q: Targets() = %+v, want DemoMode %v", tc.in, ts, tc.want)
		}
	}
	for _, tc := range []struct {
		in   string
		line int
		msg  string
	}{
		{head + " Demo mode: maybe\n", 4, "Demo mode must be 'yes' or 'no'"},
		// strcasecmp folds ASCII only: U+017F LATIN SMALL LETTER LONG S
		// is not 's' to mhvtl-fabrics.
		{head + " Demo mode: yeſ\n", 4, "Demo mode must be 'yes' or 'no'"},
		{head + " Demo mode: YEſ\n", 4, "Demo mode must be 'yes' or 'no'"},
		{head + " Demo mode: yes\n Demo mode: no\n", 5, "Multiple conflicting demo modes in this target"},
		{head + " Demo mode: no\n Demo mode: yes\n", 5, "Multiple conflicting demo modes in this target"},
	} {
		c := ParseFabricsConf([]byte(tc.in))
		if len(c.Problems) != 1 || c.Problems[0].Msg != tc.msg || c.Problems[0].Line != tc.line {
			t.Errorf("%q: Problems = %v, want %q on line %d", tc.in, c.Problems, tc.msg, tc.line)
		}
	}
	// Two targets are independent.
	mustFabrics(t, head+" Demo mode: yes\niSCSI target: 2\n Demo mode: no\n")
}

// TestFabricsDemoModeCHAP is test_demo_mode_chap of mhVTL 6b22cc8
// (https://github.com/markh794/mhvtl/pull/393): LIO authenticates demo
// mode (dynamic ACL) sessions with the TPG's auth/ group, which
// mhvtl-fabrics writes from the record's CHAP lines, so those count as
// used and a demo mode target with CHAP needs them.
func TestFabricsDemoModeCHAP(t *testing.T) {
	const tgt = "iSCSI:\niSCSI target: 10\n Demo mode: yes\n"
	for _, tc := range []struct {
		name, in string
		line     int
		msg      string
	}{
		{"record secret is an initiator's mutual secret", tgt +
			" CHAP name: r\n CHAP secret: rrrrrrrrrrrr\n" +
			" Initiator name: iqn.2024-01.x:a\n" +
			"  Initiator CHAP name: a\n  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n" +
			"  Initiator mutual CHAP name: t\n  Initiator mutual CHAP secret: rrrrrrrrrrrr\n",
			2, "target 10: a CHAP secret is a mutual CHAP secret of target 10; one secret must not authenticate both initiators and targets"},
		{"record mutual secret is another target's CHAP secret", tgt +
			" CHAP name: r\n CHAP secret: rrrrrrrrrrrr\n Mutual CHAP name: m\n Mutual CHAP secret: bbbbbbbbbbbb\n" +
			" Initiator name: iqn.2024-01.x:a\n" +
			"  Initiator CHAP name: a\n  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n" +
			"iSCSI target: 30\n Initiator name: iqn.2024-01.x:b\n CHAP name: b\n CHAP secret: bbbbbbbbbbbb\n",
			11, "target 30: a CHAP secret is a mutual CHAP secret of target 10"},
		{"initiator CHAP, no record CHAP", tgt +
			" Initiator name: iqn.2024-01.x:a\n" +
			"  Initiator CHAP name: a\n  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n",
			2, "target 10: demo mode with CHAP needs the record's CHAP name and secret for initiators that are not listed"},
		{"Demo mode line after the initiators", "iSCSI:\niSCSI target: 10\n" +
			" Initiator name: iqn.2024-01.x:a\n" +
			"  Initiator CHAP name: a\n  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n Demo mode: YES\n",
			2, "demo mode with CHAP needs the record's CHAP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := ParseFabricsConf([]byte(tc.in))
			if len(c.Problems) != 1 || c.Problems[0].Line != tc.line || !strings.Contains(c.Problems[0].Msg, tc.msg) {
				t.Errorf("Problems = %v, want %q on line %d", c.Problems, tc.msg, tc.line)
			}
			if err := c.Writable(); err == nil || !strings.Contains(err.Error(), tc.msg) {
				t.Errorf("Writable() = %v", err)
			}
		})
	}
	for name, in := range map[string]string{
		"no CHAP":                   tgt + " Initiator name: iqn.2024-01.x:y\n",
		"no initiator, no CHAP":     tgt,
		"no initiator, record CHAP": tgt + " CHAP name: r\n CHAP secret: rrrrrrrrrrrrrrrr\n",
		"record CHAP, listed initiators with their own or the record's": tgt +
			" CHAP name: r\n CHAP secret: rrrrrrrrrrrrrrrr\n" +
			" Initiator name: iqn.2024-01.x:a\n" +
			"  Initiator CHAP name: a\n  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n" +
			" Initiator name: iqn.2024-01.x:b\n",
		"record CHAP, every listed initiator with its own": tgt +
			" CHAP name: r\n CHAP secret: rrrrrrrrrrrrrrrr\n" +
			" Initiator name: iqn.2024-01.x:a\n" +
			"  Initiator CHAP name: a\n  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n" +
			"  Initiator mutual CHAP name: t\n  Initiator mutual CHAP secret: mmmmmmmmmmmmmmmm\n",
		// Without demo mode the record's lines are unused: not compared,
		// not needed.
		"Demo mode: no, unused record secret is a mutual secret": "iSCSI:\niSCSI target: 10\n Demo mode: no\n" +
			" CHAP name: r\n CHAP secret: rrrrrrrrrrrr\n" +
			" Initiator name: iqn.2024-01.x:a\n" +
			"  Initiator CHAP name: a\n  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n" +
			"  Initiator mutual CHAP name: t\n  Initiator mutual CHAP secret: rrrrrrrrrrrr\n",
		"no demo mode, initiator CHAP only": "iSCSI:\niSCSI target: 10\n" +
			" Initiator name: iqn.2024-01.x:a\n" +
			"  Initiator CHAP name: a\n  Initiator CHAP secret: aaaaaaaaaaaaaaaa\n",
	} {
		t.Run(name, func(t *testing.T) { mustFabrics(t, in) })
	}
}

// A field edit leaves the Demo mode line, its comment and its position alone.
func TestFabricsDemoModeRoundTrip(t *testing.T) {
	in := "iSCSI:\n Base name: iqn.2024-01.x:a\niSCSI target: 1\n Demo mode: yes # lab only\n Initiator name: iqn.2024-01.x:i\n"
	c := mustFabrics(t, in)
	if string(c.Render()) != in {
		t.Fatalf("round trip changed the file:\n%s", c.Render())
	}
	if err := c.UpsertTarget(1, TargetEdit{Initiators: []string{"iqn.2024-01.x:j"}}); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(in, "iqn.2024-01.x:i", "iqn.2024-01.x:j", 1)
	if string(c.Render()) != want {
		t.Errorf("after edit:\n%s\nwant:\n%s", c.Render(), want)
	}
	if !c.Targets()[0].DemoMode {
		t.Error("DemoMode lost by an edit")
	}
}
