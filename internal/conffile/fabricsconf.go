package conffile

// fabrics.conf, read by mhvtl-fabrics (fabrics.conf(5)). Citations refer to
// upstream mhVTL master 19b71bd; the parser mirrored here is fab_conf_parse
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_conf.c#L350-L462),
// the planner fab_plan
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_conf.c#L537-L611).
// The iSCSI name and CHAP rules (per-initiator credentials, secrets of 12
// octets or more, no secret in both directions) follow mhVTL master
// f80b2ec (markh794/mhvtl#376 and #378), where fab_conf_parse is
// https://github.com/markh794/mhvtl/blob/f80b2ec6ada6d836d15e82e0bd913c26b19c18a4/usr/fabrics_conf.c#L711-L825.
// Demo mode uses the record's CHAP lines since mhVTL 6b22cc8
// (markh794/mhvtl#393).

import (
	"fmt"
	"math"
	"net/netip"
	"regexp"
	"sort"
	"strings"
)

// Limits from include/fabrics.h
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/include/fabrics.h#L20-L30),
// and fab_conf_parse's line and field-name buffers
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_conf.c#L352).
const (
	fabNameMax       = 224
	fabSecretMax     = 256
	fabSecretMin     = 12 // FAB_SECRET_MIN, mhVTL f80b2ec include/fabrics.h
	fabAddrMax       = 64
	fabMaxPortals    = 16
	fabMaxNetworks   = 32 // FAB_MAX_NETWORKS, include/fabrics.h of mhVTL f7b04c4 (#374)
	fabMaxInitiators = 32
	fabMaxTargets    = 32
	fabMaxLUNs       = 64
	fabMaxDevs       = 256
	fabLineBuf       = 1024
	fabFieldNameBuf  = 64
)

// Record kinds. fabBad is a column-1 line upstream rejects (unknown record,
// second iSCSI record, bad or repeated target ID); its fields are kept but
// not checked, the header's Problem covers them.
const (
	fabVersion = iota + 1
	fabISCSI
	fabTarget
	fabBad
)

// chapFields are the CHAP field names in fab_auth order. Each also comes
// as "initiator " and the name: the credentials of the Initiator name line
// before it (mhVTL f80b2ec, fabrics.conf(5)).
var chapFields = [4]string{"chap name", "chap secret", "mutual chap name", "mutual chap secret"}

// initiatorField is the prefix of the per-initiator CHAP field names.
const initiatorField = "initiator "

// fabCanonical is the spelling of each field in fabrics.conf(5), used for
// lines an edit adds.
var fabCanonical = map[string]string{
	"portal":             "Portal",
	"base name":          "Base name",
	"initiator name":     "Initiator name",
	"target name":        "Target name",
	"chap name":          "CHAP name",
	"chap secret":        "CHAP secret",
	"mutual chap name":   "Mutual CHAP name",
	"mutual chap secret": "Mutual CHAP secret",
	"demo mode":          "Demo mode",
}

// fabField is one indented "Name: value" line: name lower-cased with blanks
// collapsed, value without comment and trimmed, as split_field returns them.
type fabField struct {
	name, value string
	line        int // index into the file's lines
}

type fabPortal struct {
	text, addr string
	port       int64
	ipv6       bool
}

// fabNetwork is one Allowed network: the address with the host bits clear,
// canonical as inet_ntop writes it, and the prefix length.
type fabNetwork struct {
	text, addr string
	prefix     int64
	ipv6       bool
}

// fabRecord is one column-1 record and the field lines up to the next one.
// The other fields hold what upstream keeps of it: only values it accepts,
// the last one for a field given twice (upstream overwrites).
type fabRecord struct {
	kind   int
	id     int64
	header int // index of the header line
	fields []fabField
	// isTarget: an "iSCSI target" header, a fabBad one included, whose
	// ID, when it parses (idOK), is id.
	isTarget, idOK bool

	portals    []fabPortal  // iSCSI
	networks   []fabNetwork // iSCSI: Allowed network
	baseName   string       // iSCSI
	initiators []string     // target
	wwn        string       // target: Target name
	auth       [4]string    // target: chapFields values
	demo       bool         // target: Demo mode is yes
	demoSeen   bool         // target: a Demo mode line was read
	// target: per initiator, its "Initiator CHAP ..." values; when all
	// four are empty the initiator uses auth (fab_initiator_auth)
	initAuth [][4]string
}

// FabricsConf is a lossless fabrics.conf. Parsing never fails; every line
// fab_conf_parse would reject is a Problem, and upstream refuses the whole
// file on any of them. The one Ambiguous problem is a last line without a
// newline that holds a NUL, which upstream accepts and reads only up to the
// NUL (fabLineProblem); the model reads it the same way.
//
// Upstream stops at its first error; the model goes on, skipping the bad
// line (or the fields of a bad record), so Problems[0] is the error
// mhvtl-fabrics reports. Problem messages are upstream's, with the line
// numbers of this file, and never contain a CHAP name or secret.
type FabricsConf struct {
	lines    []Line
	records  []fabRecord
	Problems []Problem
	// direction is the problem of checkDirections among Problems, if any.
	direction *Problem
}

// EditRefusedError is the error of an edit whose result would have a
// problem. Error() quotes the first problem as before. Direction is set
// when that problem is checkDirections': a CHAP secret that is also a
// mutual CHAP secret. Its message names the other target, which a write
// that sent the secret must not be told (the API answers a message of its
// own). AnyDirection is set when checkDirections' problem is among the
// result's problems, first or not.
type EditRefusedError struct {
	Problem                 Problem
	Direction, AnyDirection bool
}

func (e *EditRefusedError) Error() string {
	return "edit refused, the result would have " + e.Problem.Error()
}

func (e *EditRefusedError) Unwrap() error { return e.Problem }

// ParseFabricsConf parses fabrics.conf.
func ParseFabricsConf(data []byte) *FabricsConf {
	c := &FabricsConf{lines: splitLines(data)}
	c.index()
	return c
}

// Writable is DeviceConf.Writable for fabrics.conf.
func (c *FabricsConf) Writable() error { return writable("fabrics.conf", c.Problems) }

// Render returns the file's bytes.
func (c *FabricsConf) Render() []byte { return renderLines(c.lines) }

// fabLineProblem is fab_conf_parse's fgets check
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_conf.c#L359-L366):
// a line that does not fit the 1024-byte buffer with its '\n' is refused,
// and so is one with a NUL before its '\n', where strchr stops looking for
// the '\n' and feof is not yet set. A last line without a newline that
// fits is read to the end of the file, so feof is set and the line is
// accepted; the string functions after it then stop at its first NUL.
// That line is read up to the NUL (nul is its index), and is an ambiguous
// problem: mhvtl-fabrics reads less than the line shows.
func fabLineProblem(l Line) (msg string, nul int) {
	n := len(l.Text)
	if l.EOL == "\r\n" {
		n++
	}
	nl := l.EOL != ""
	if nl {
		n++
	}
	nul = strings.IndexByte(l.Text, 0)
	switch {
	case n > fabLineBuf-1 || (n == fabLineBuf-1 && !nl):
		return "line too long", -1
	case nul >= 0 && nl:
		return "line contains a NUL byte: mhvtl-fabrics reads it as too long", -1
	case nul >= 0:
		return "last line contains a NUL byte: mhvtl-fabrics reads it only up to the NUL", nul
	}
	return "", -1
}

func fabIndent(text string) int {
	p := 0
	for p < len(text) && (text[p] == ' ' || text[p] == '\t') {
		p++
	}
	return p
}

// isFabComment reports a comment line: '#' after the indentation.
func isFabComment(text string) bool {
	p := fabIndent(text)
	return p < len(text) && text[p] == '#'
}

// splitFabField is split_field
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_conf.c#L52-L90)
// on a line without indentation or trailing white space: a '#' after a blank
// starts a comment; the name, up to the first ':', is lower-cased with each
// run of white space one space (and cut at 63 bytes, the size of its
// buffer); the value is trimmed.
func splitFabField(rest string) (name, value string, ok bool) {
	for k := 0; k+1 < len(rest); k++ {
		if (rest[k] == ' ' || rest[k] == '\t') && rest[k+1] == '#' {
			rest = rest[:k]
			break
		}
	}
	colon := strings.IndexByte(rest, ':')
	if colon < 0 {
		return "", "", false
	}
	var b []byte
	blank := false
	for k := 0; k < colon && len(b)+1 < fabFieldNameBuf; k++ {
		ch := rest[k]
		if isCSpace(rune(ch)) {
			blank = len(b) > 0
			continue
		}
		if blank && len(b)+2 < fabFieldNameBuf {
			b = append(b, ' ')
		}
		blank = false
		if ch >= 'A' && ch <= 'Z' {
			ch += 'a' - 'A'
		}
		b = append(b, ch)
	}
	return string(b), cTrim(rest[colon+1:]), true
}

// cStrtol is strtol(s, &end, 10): leading white space, a sign, digits,
// clamped on overflow. ok is false when there are no digits, and rest is
// then all of s.
func cStrtol(s string) (v int64, rest string, ok bool) {
	i := 0
	for i < len(s) && isCSpace(rune(s[i])) {
		i++
	}
	neg := false
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		neg = s[i] == '-'
		i++
	}
	start := i
	var u uint64
	over := false
	for ; i < len(s) && s[i] >= '0' && s[i] <= '9'; i++ {
		d := uint64(s[i] - '0')
		if u > (math.MaxUint64-d)/10 {
			over = true
		} else {
			u = u*10 + d
		}
	}
	if i == start {
		return 0, s, false
	}
	switch {
	case neg && (over || u > 1<<63):
		v = math.MinInt64
	case neg:
		v = -int64(u)
	case over || u > math.MaxInt64:
		v = math.MaxInt64
	default:
		v = int64(u)
	}
	return v, s[i:], true
}

// parseFabID is parse_id
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_conf.c#L210-L216).
func parseFabID(s string) (int64, bool) {
	v, rest, _ := cStrtol(s)
	return v, s != "" && strings.TrimRightFunc(rest, isCSpace) == "" && v >= 0
}

// fabIQNFormat and fabNameFormat are IQN_FORMAT and NAME_FORMAT of
// mhVTL's usr/fabrics_conf.c, the forms its name errors quote.
const (
	fabIQNFormat  = "iqn.YYYY-MM.reversed.domain[:suffix]"
	fabNameFormat = "in lower case: " + fabIQNFormat + ", eui. and 16 hex digits, or naa. and 16 or 32 hex digits"
)

// ValidISCSIName is fab_valid_iscsi_name of mhVTL's usr/fabrics_conf.c
// (mhVTL f80b2ec): an iSCSI name of RFC 7143
// section 4.2.7 (https://www.rfc-editor.org/rfc/rfc7143#section-4.2.7) of
// at most 223 bytes, of lower-case letters, digits, '.', '-' and ':' only
// (the ASCII subset RFC 3722 stringprep leaves; upper case is refused, not
// folded), and either "iqn." with a valid date and naming authority
// (validIQN), "eui." and 16 hex digits (section 4.2.7.5) or "naa." and 16
// or 32 hex digits (section 4.2.7.6).
func ValidISCSIName(s string) bool {
	if len(s) > fabNameMax-1 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == ':') {
			return false
		}
	}
	switch {
	case strings.HasPrefix(s, "iqn."):
		return validIQN(s[4:])
	case strings.HasPrefix(s, "eui."):
		return hexTail(s[4:], 16)
	case strings.HasPrefix(s, "naa."):
		return hexTail(s[4:], 16) || hexTail(s[4:], 32)
	}
	return false
}

// hexTail is hex_tail: s is n lower-case hex digits.
func hexTail(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < n; i++ {
		if !(s[i] >= '0' && s[i] <= '9' || s[i] >= 'a' && s[i] <= 'f') {
			return false
		}
	}
	return true
}

// validIQN is valid_iqn on what follows "iqn.": "yyyy-mm." with a month 01
// to 12, then a reversed domain name up to the first ':' or the end, of
// dot-separated labels that are not empty and neither start nor end with
// '-' (RFC 3720 section 3.2.6.3.1,
// https://www.rfc-editor.org/rfc/rfc3720#section-3.2.6.3.1). The suffix
// after the ':' is free.
func validIQN(c string) bool {
	if len(c) < 8 || c[4] != '-' || c[7] != '.' {
		return false
	}
	for i := 0; i < 7; i++ {
		if i != 4 && !(c[i] >= '0' && c[i] <= '9') {
			return false
		}
	}
	if m := int(c[5]-'0')*10 + int(c[6]-'0'); m < 1 || m > 12 {
		return false
	}
	domain := c[8:]
	if k := strings.IndexByte(domain, ':'); k >= 0 {
		domain = domain[:k]
	}
	for _, label := range strings.Split(domain, ".") {
		if label == "" || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
	}
	return true
}

// validCHAP is valid_chap
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_conf.c#L125-L139):
// non-empty, printable ASCII without blanks (isgraph), and not starting
// with "NULL", which clears the value in LIO.
func validCHAP(s string) bool {
	if s == "" || strings.HasPrefix(s, "NULL") {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] >= 0x7f {
			return false
		}
	}
	return true
}

// Results of parsePortal, as parse_portal returns them.
const (
	portalOK     = 0
	portalBad    = -1
	portalMapped = -2 // an IPv4-mapped IPv6 address
)

// parsePortal is parse_portal
// (https://github.com/markh794/mhvtl/blob/f80b2ec6ada6d836d15e82e0bd913c26b19c18a4/usr/fabrics_conf.c#L193-L242, from mhVTL #374):
// "192.0.2.10", "192.0.2.10:3260", "[2001:db8::1]:3260" or "[2001:db8::1]",
// the address as inet_pton reads it and kept as inet_ntop writes it, so
// "[::0]" is the wildcard "::"; the port 1 to 65535 (default 3260). An
// IPv4-mapped address is refused before the port is read.
func parsePortal(s string) (fabPortal, int) {
	if len(s) >= fabAddrMax+8 {
		return fabPortal{}, portalBad
	}
	p := fabPortal{text: s, port: 3260}
	var port string
	hasPort := false
	var a netip.Addr
	var err error
	if strings.HasPrefix(s, "[") {
		end := strings.IndexByte(s, ']')
		if end < 0 {
			return fabPortal{}, portalBad
		}
		switch after := s[end+1:]; {
		case strings.HasPrefix(after, ":"):
			port, hasPort = after[1:], true
		case after != "":
			return fabPortal{}, portalBad
		}
		p.ipv6 = true
		if a, err = netip.ParseAddr(s[1:end]); err != nil || !a.Is6() || a.Zone() != "" {
			return fabPortal{}, portalBad
		}
		if a.Is4In6() {
			return fabPortal{}, portalMapped
		}
	} else {
		addr := s
		if k := strings.IndexByte(s, ':'); k >= 0 {
			addr, port, hasPort = s[:k], s[k+1:], true
		}
		if a, err = netip.ParseAddr(addr); err != nil || !a.Is4() {
			return fabPortal{}, portalBad
		}
	}
	p.addr = inetNtop(a)
	if hasPort {
		n, rest, _ := cStrtol(port)
		if port == "" || rest != "" || n < 1 || n > 65535 {
			return fabPortal{}, portalBad
		}
		p.port = n
	}
	return p, portalOK
}

// portalAny is portal_any
// (https://github.com/markh794/mhvtl/blob/f80b2ec6ada6d836d15e82e0bd913c26b19c18a4/usr/fabrics_conf.c#L244-L248):
// the wildcard address, canonical, so "[0::0]" is one too.
func portalAny(p fabPortal) bool {
	if p.ipv6 {
		return p.addr == "::"
	}
	return p.addr == "0.0.0.0"
}

// portalConflict is portal_conflict
// (https://github.com/markh794/mhvtl/blob/f80b2ec6ada6d836d15e82e0bd913c26b19c18a4/usr/fabrics_conf.c#L250-L267):
// same family and port, and the same canonical address or either a
// wildcard.
func (r *fabRecord) portalConflict(p fabPortal) bool {
	for _, q := range r.portals {
		if q.port != p.port || q.ipv6 != p.ipv6 {
			continue
		}
		if q.addr == p.addr || portalAny(q) || portalAny(p) {
			return true
		}
	}
	return false
}

// inetNtop is inet_ntop's text for a: Go's for IPv4 and nearly all IPv6,
// but glibc writes an IPv6 address whose first 96 bits are zero, other
// than :: and ::0.0.x.y, in the deprecated IPv4-compatible form "::a.b.c.d"
// (inet_ntop6). IPv4-mapped addresses never get here.
func inetNtop(a netip.Addr) string {
	b := a.As16()
	if a.Is6() && [12]byte(b[:12]) == [12]byte{} && (b[12] != 0 || b[13] != 0) {
		return "::" + netip.AddrFrom4([4]byte(b[12:])).String()
	}
	return a.String()
}

// addNetwork is add_network
// (https://github.com/markh794/mhvtl/blob/f7b04c40c3309ef0f0e5609217590c288b51db96/usr/fabrics_conf.c#L266-L324):
// "192.0.2.0/24", "2001:db8::/32", or a bare address (/32, /128); host bits
// set, an IPv4-mapped network and a network listed twice are refused. A
// value that is not an IPv4 address is read as IPv6.
func (r *fabRecord) addNetwork(value string) string {
	if len(r.networks) == fabMaxNetworks {
		return fmt.Sprintf("more than %d allowed networks", fabMaxNetworks)
	}
	bad := fmt.Sprintf("allowed network '%s' is not ADDRESS[/PREFIX]", value)
	if len(value) >= fabAddrMax+8 {
		return bad
	}
	addr, pfx, slash := strings.Cut(value, "/")
	n := fabNetwork{text: value}
	a, err := netip.ParseAddr(addr)
	n.ipv6 = err != nil || !a.Is4()
	bits := int64(32)
	if n.ipv6 {
		bits = 128
		if err != nil || !a.Is6() || a.Zone() != "" {
			return bad
		}
	}
	n.prefix = bits
	if slash {
		// strtol after an isdigit check: no sign, no blank
		v, rest, _ := cStrtol(pfx)
		if pfx == "" || pfx[0] < '0' || pfx[0] > '9' || rest != "" || v > bits {
			return bad
		}
		n.prefix = v
	}
	if p, _ := a.Prefix(int(n.prefix)); p.Addr() != a {
		return fmt.Sprintf("allowed network '%s' has host bits set", value)
	}
	if a.Is4In6() {
		return fmt.Sprintf("allowed network '%s' is IPv4-mapped; write the IPv4 network", value)
	}
	n.addr = inetNtop(a)
	for _, q := range r.networks {
		if q.prefix == n.prefix && q.addr == n.addr {
			return fmt.Sprintf("allowed network %s/%d is listed twice", n.addr, n.prefix)
		}
	}
	r.networks = append(r.networks, n)
	return ""
}

// iscsiField is iscsi_field
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_conf.c#L218-L256),
// with the Allowed network case of mhVTL f7b04c4
// (https://github.com/markh794/mhvtl/blob/f7b04c40c3309ef0f0e5609217590c288b51db96/usr/fabrics_conf.c#L369-L370).
// It returns upstream's error, or "".
func (r *fabRecord) iscsiField(name, value string) string {
	switch name {
	case "portal":
		if len(r.portals) == fabMaxPortals {
			return fmt.Sprintf("more than %d portals", fabMaxPortals)
		}
		p, res := parsePortal(value)
		if res == portalMapped {
			return fmt.Sprintf("portal '%s' is IPv4-mapped; write the IPv4 address", value)
		}
		if res != portalOK {
			return fmt.Sprintf("portal '%s' is not ADDRESS[:PORT] or [IPv6]:PORT", value)
		}
		if r.portalConflict(p) {
			return fmt.Sprintf("portal '%s' repeats or overlaps another portal on port %d", value, p.port)
		}
		r.portals = append(r.portals, p)
	case "allowed network":
		if msg := r.addNetwork(value); msg != "" {
			return msg
		}
	case "base name":
		// copy_value cannot fail on a valid name: it is shorter than
		// FAB_NAME_MAX. ".lib<ID>" is appended to it, which only an
		// iqn. name can take: eui. and naa. names have a fixed length.
		if !strings.HasPrefix(value, "iqn.") || !ValidISCSIName(value) {
			return fmt.Sprintf("base name '%s' is not a lower case iqn. name (%s)", value, fabIQNFormat)
		}
		r.baseName = value
	default:
		return fmt.Sprintf("unknown iSCSI field '%s'", name)
	}
	return ""
}

// targetField is target_field
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_conf.c#L258-L319).
// Its messages name the field, never a CHAP value.
func (r *fabRecord) targetField(name, value string) string {
	switch name {
	case "initiator name":
		if !ValidISCSIName(value) {
			return fmt.Sprintf("initiator name '%s' is not an iSCSI name (%s)", value, fabNameFormat)
		}
		for _, i := range r.initiators {
			if i == value {
				return fmt.Sprintf("initiator %s is listed twice", value)
			}
		}
		if len(r.initiators) == fabMaxInitiators {
			return fmt.Sprintf("more than %d initiators", fabMaxInitiators)
		}
		r.initiators = append(r.initiators, value)
		r.initAuth = append(r.initAuth, [4]string{})
		return ""
	case "target name":
		if !ValidISCSIName(value) {
			return fmt.Sprintf("target name '%s' is not an iSCSI name (%s)", value, fabNameFormat)
		}
		r.wwn = value
		return ""
	case "demo mode":
		// Upstream compares with strcasecmp, which folds ASCII letters
		// only ("yeſ" is not "yes"); a repeat must agree.
		// (https://github.com/markh794/mhvtl/blob/f80b2ec6ada6d836d15e82e0bd913c26b19c18a4/usr/fabrics_conf.c#L401-L420)
		var yes bool
		switch asciiLower(value) {
		case "yes":
			yes = true
		case "no":
		default:
			return "Demo mode must be 'yes' or 'no'"
		}
		if r.demoSeen && r.demo != yes {
			return "Multiple conflicting demo modes in this target"
		}
		r.demo, r.demoSeen = yes, true
		return ""
	}
	// "Initiator CHAP name:" etc. belong to the Initiator name above.
	field := strings.TrimPrefix(name, initiatorField)
	for k, f := range chapFields {
		if field != f {
			continue
		}
		dst := &r.auth
		if field != name {
			if len(r.initiators) == 0 {
				return fmt.Sprintf("%s needs an Initiator name line before it", name)
			}
			dst = &r.initAuth[len(r.initAuth)-1]
		}
		if !validCHAP(value) {
			return fmt.Sprintf("%s must be printable, without blanks, and not start with NULL", name)
		}
		// RFC 7143 section 9.2.1: 96 bits or more
		// (https://www.rfc-editor.org/rfc/rfc7143#section-9.2.1)
		if strings.Contains(field, "secret") && len(value) < fabSecretMin {
			return fmt.Sprintf("%s is shorter than %d octets (96 bits); generate one with: openssl rand -base64 12", name, fabSecretMin)
		}
		if len(value) >= fabSecretMax {
			return fmt.Sprintf("%s is longer than %d bytes", name, fabSecretMax-1)
		}
		dst[k] = value
		return ""
	}
	return fmt.Sprintf("unknown iSCSI target field '%s'", name)
}

func authSet(a [4]string) bool { return a != [4]string{} }

// authAt is auth_at: the record's CHAP values (k < 0) or initiator k's.
func (r *fabRecord) authAt(k int) [4]string {
	if k < 0 {
		return r.auth
	}
	return r.initAuth[k]
}

// initiatorAuth is fab_initiator_auth: initiator i's own CHAP values, else
// the record's.
func (r *fabRecord) initiatorAuth(i int) [4]string {
	if authSet(r.initAuth[i]) {
		return r.initAuth[i]
	}
	return r.auth
}

// targetCHAP is fab_target_chap: whether the target portal group requires
// CHAP, which LIO sets per TPG; every initiator has CHAP or none has
// (checkTarget).
// (https://github.com/markh794/mhvtl/blob/6b22cc8b796e1c9cad9793ce8b85e12d8d634428/usr/fabrics_conf.c#L515-L519)
func (r *fabRecord) targetCHAP() bool {
	if len(r.initiators) > 0 {
		return r.initiatorAuth(0)[0] != ""
	}
	return r.auth[0] != ""
}

// recordAuthUsed is record_auth_used: demo mode authenticates unlisted
// initiators with the record's CHAP values (markh794/mhvtl#393), some
// initiator falls back to them, or the record has no initiator.
// (https://github.com/markh794/mhvtl/blob/6b22cc8b796e1c9cad9793ce8b85e12d8d634428/usr/fabrics_conf.c#L521-L536)
func (r *fabRecord) recordAuthUsed() bool {
	if r.demo {
		return true
	}
	for _, a := range r.initAuth {
		if !authSet(a) {
			return true
		}
	}
	return len(r.initiators) == 0
}

// checkTarget is check_target and check_auth of mhVTL's
// usr/fabrics_conf.c (mhVTL f80b2ec): the record's
// and each initiator's CHAP values are complete, and every initiator has
// CHAP, its own or the record's, or none has (LIO turns authentication on
// per target portal group). Since mhVTL 6b22cc8 (markh794/mhvtl#393) a
// demo mode target with CHAP also needs the record's CHAP lines: LIO
// authenticates unlisted initiators with the TPG's auth/ group, which
// mhvtl-fabrics writes from them
// (https://github.com/markh794/mhvtl/blob/6b22cc8b796e1c9cad9793ce8b85e12d8d634428/usr/fabrics_conf.c#L583-L589).
func (r *fabRecord) checkTarget() string {
	for k := -1; k < len(r.initiators); k++ {
		a, what := r.authAt(k), ""
		switch {
		case (a[0] != "") != (a[1] != ""):
			what = "CHAP name and CHAP secret go together"
		case (a[2] != "") != (a[3] != ""):
			what = "mutual CHAP name and secret go together"
		case a[2] != "" && a[0] == "" && k < 0:
			what = "mutual CHAP needs CHAP"
		case a[2] != "" && a[0] == "":
			what = "an initiator's own credentials replace the record's; add Initiator CHAP name/secret"
		}
		switch {
		case what == "":
		case k < 0:
			return fmt.Sprintf("target %d: %s", r.id, what)
		default:
			return fmt.Sprintf("target %d, initiator %s: %s", r.id, r.initiators[k], what)
		}
	}
	for k := 1; k < len(r.initiators); k++ {
		has := r.initiatorAuth(k)[0] != ""
		if has == (r.initiatorAuth(0)[0] != "") {
			continue
		}
		with, without := 0, k
		if has {
			with, without = k, 0
		}
		return fmt.Sprintf("target %d: initiator %s has CHAP and %s has none; give every initiator CHAP or none",
			r.id, r.initiators[with], r.initiators[without])
	}
	if r.demo && r.targetCHAP() && r.auth[0] == "" {
		return fmt.Sprintf("target %d: demo mode with CHAP needs the record's CHAP name and secret for initiators that are not listed", r.id)
	}
	return ""
}

// checkDirections is check_directions: RFC 7143 section 9.2.1
// (https://www.rfc-editor.org/rfc/rfc7143#section-9.2.1) forbids a secret
// that authenticates initiators (a CHAP secret) to be configured to
// authenticate a target (a mutual CHAP secret), in any record or for any
// initiator. Record values no initiator falls back to are not compared,
// unless the target is in demo mode (recordAuthUsed).
// It returns the problem and the header line of the record it is on.
func (c *FabricsConf) checkDirections() (string, int) {
	for i := range c.records {
		a := &c.records[i]
		if a.kind != fabTarget {
			continue
		}
		for k := -1; k < len(a.initiators); k++ {
			if k < 0 && !a.recordAuthUsed() || a.authAt(k)[1] == "" {
				continue
			}
			for j := range c.records {
				b := &c.records[j]
				if b.kind != fabTarget {
					continue
				}
				for l := -1; l < len(b.initiators); l++ {
					if l < 0 && !b.recordAuthUsed() || a.authAt(k)[1] != b.authAt(l)[3] {
						continue
					}
					return fmt.Sprintf("target %d: a CHAP secret is a mutual CHAP secret of target %d; one secret must not authenticate both initiators and targets",
						a.id, b.id), a.header
				}
			}
		}
	}
	return "", 0
}

// index rebuilds the records from the lines, as fab_conf_parse reads them
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_conf.c#L350-L462).
func (c *FabricsConf) index() {
	c.records, c.Problems, c.direction = nil, nil, nil
	problem := func(i int, format string, a ...any) {
		c.Problems = append(c.Problems, Problem{Line: i + 1, Msg: fmt.Sprintf(format, a...)})
	}
	cur, iscsi, targets := -1, -1, 0
	for i, l := range c.lines {
		text := cText(l)
		if msg, nul := fabLineProblem(l); nul >= 0 {
			c.Problems = append(c.Problems, Problem{Line: i + 1, Msg: msg, Ambiguous: true})
			text = text[:nul]
		} else if msg != "" {
			problem(i, "%s", msg)
			continue
		}
		p := fabIndent(text)
		rest := strings.TrimRightFunc(text[p:], isCSpace)
		if rest == "" || rest[0] == '#' {
			continue
		}
		name, value, ok := splitFabField(rest)
		if !ok {
			problem(i, "expected 'Name: value'")
			continue
		}
		// A malformed secret line can run the secret into the name
		// (" CHAP secret hunter2:"): problems name such a field by its
		// canonical name.
		problem := func(i int, format string, a ...any) {
			msg := fmt.Sprintf(format, a...)
			if shown := shownName(name); shown != name {
				msg = strings.ReplaceAll(msg, name, shown)
			}
			problem(i, "%s", msg)
		}
		if p == 0 { // column 1: a new record (L377-L423)
			r := fabRecord{kind: fabBad, header: i}
			switch {
			case name == "version":
				if value != "1" {
					problem(i, "unsupported VERSION %s", value)
				}
				r.kind = fabVersion
			case name == "iscsi" && value == "":
				if iscsi >= 0 {
					problem(i, "second iSCSI record")
					break
				}
				r.kind, iscsi = fabISCSI, len(c.records)
			case name == "iscsi target":
				id, ok := parseFabID(value)
				r.isTarget, r.idOK, r.id = true, ok, id
				dup := false
				for _, o := range c.records {
					dup = dup || (o.kind == fabTarget && o.id == id)
				}
				switch {
				case !ok:
					problem(i, "iSCSI target needs a device.conf Library or Drive ID")
				case dup:
					problem(i, "second iSCSI target record for %d", id)
				case targets == fabMaxTargets:
					problem(i, "more than %d targets", fabMaxTargets)
				default:
					r.kind, r.id = fabTarget, id
					targets++
				}
			default:
				problem(i, "unknown record '%s'", name)
			}
			c.records = append(c.records, r)
			cur = len(c.records) - 1
			continue
		}
		if cur < 0 {
			problem(i, "field '%s' outside a record", name)
			continue
		}
		r := &c.records[cur]
		r.fields = append(r.fields, fabField{name: name, value: value, line: i})
		switch r.kind {
		case fabVersion: // VERSION ends the record before it (L385)
			problem(i, "field '%s' outside a record", name)
		case fabISCSI:
			if msg := r.iscsiField(name, value); msg != "" {
				problem(i, "%s", msg)
			}
		case fabTarget:
			if value == "" {
				problem(i, "%s has no value", name)
			} else if msg := r.targetField(name, value); msg != "" {
				problem(i, "%s", msg)
			}
		}
	}

	// L445-L460. Upstream reports "need an iSCSI record" with no line; it
	// is put on the first target here.
	first := -1
	for k := range c.records {
		t := &c.records[k]
		if t.kind != fabTarget {
			continue
		}
		if msg := t.checkTarget(); msg != "" {
			problem(t.header, "%s", msg)
		}
		for _, o := range c.records[:k] {
			if o.kind == fabTarget && t.wwn != "" && t.wwn == o.wwn {
				problem(t.header, "target name %s is used twice", t.wwn)
				break
			}
		}
		if first < 0 {
			first = t.header
		}
	}
	if msg, line := c.checkDirections(); msg != "" {
		problem(line, "%s", msg)
		p := c.Problems[len(c.Problems)-1]
		c.direction = &p
	}
	if first >= 0 && iscsi < 0 {
		problem(first, "iSCSI target records need an iSCSI record")
	}
}

func (c *FabricsConf) find(kind int, id int64) *fabRecord {
	for k := range c.records {
		if r := &c.records[k]; r.kind == kind && (kind != fabTarget || r.id == id) {
			return r
		}
	}
	return nil
}

// ISCSI returns the iSCSI record: its portals as written, in file order,
// and its base name. present is false when there is no iSCSI record. On a
// file with Problems, only the values upstream accepted are returned.
func (c *FabricsConf) ISCSI() (portals []string, baseName string, present bool) {
	r := c.find(fabISCSI, 0)
	if r == nil {
		return nil, "", false
	}
	for _, p := range r.portals {
		portals = append(portals, p.text)
	}
	return portals, r.baseName, true
}

// FabricsTarget is one "iSCSI target:" record. CHAP secrets are not part of
// the read model. The CHAP fields are the record's, which the initiators
// without lines of their own use; InitiatorCHAP lists the others, in file
// order (nil when there are none).
type FabricsTarget struct {
	ID             int
	Line           int // 1-based line of the record header
	Initiators     []string
	TargetName     string // "" when the name is derived from the Base name
	CHAPName       string
	HasCHAP        bool
	MutualCHAPName string
	HasMutualCHAP  bool
	// DemoMode: "Demo mode: yes", any initiator may discover the target
	// and log in (CHAP still applies), so the record is exported even
	// without an Initiator name (fabrics.conf(5)). It is read only: no
	// edit sets or clears it, and an edit keeps the line as it is.
	DemoMode      bool
	InitiatorCHAP []InitiatorCHAP
}

// InitiatorCHAP is the CHAP state of an initiator with "Initiator CHAP"
// lines of its own, which replace the record's for it, mutual CHAP
// included. Names only, never secrets.
type InitiatorCHAP struct {
	Initiator      string
	CHAPName       string
	HasCHAP        bool
	MutualCHAPName string
	HasMutualCHAP  bool
}

// Targets returns the iSCSI target records in file order (a repeated ID
// only once, its first record).
func (c *FabricsConf) Targets() []FabricsTarget {
	var out []FabricsTarget
	for _, r := range c.records {
		if r.kind != fabTarget {
			continue
		}
		t := FabricsTarget{
			ID:             int(r.id),
			Line:           r.header + 1,
			Initiators:     append([]string(nil), r.initiators...),
			TargetName:     r.wwn,
			CHAPName:       r.auth[0],
			HasCHAP:        r.auth[0] != "" && r.auth[1] != "",
			MutualCHAPName: r.auth[2],
			HasMutualCHAP:  r.auth[2] != "" && r.auth[3] != "",
			DemoMode:       r.demo,
		}
		for k, a := range r.initAuth {
			if authSet(a) {
				t.InitiatorCHAP = append(t.InitiatorCHAP, InitiatorCHAP{
					Initiator: r.initiators[k],
					CHAPName:  a[0], HasCHAP: a[0] != "" && a[1] != "",
					MutualCHAPName: a[2], HasMutualCHAP: a[2] != "" && a[3] != "",
				})
			}
		}
		out = append(out, t)
	}
	return out
}

// HasSecret reports a CHAP or mutual CHAP secret in any target, the
// record's or an initiator's: upstream
// then refuses the file unless it is mode 0600 (has_secret,
// https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_conf.c#L312-L313).
func (c *FabricsConf) HasSecret() bool {
	for _, r := range c.records {
		if r.kind != fabTarget {
			continue
		}
		for k := -1; k < len(r.initiators); k++ {
			if a := r.authAt(k); a[1] != "" || a[3] != "" {
				return true
			}
		}
	}
	return false
}

// ---- edits ----

// CHAPCreds is a CHAP name and secret; both are required.
type CHAPCreds struct{ Name, Secret string }

// TargetEdit is a change to one "iSCSI target:" record. A nil field is left
// as it is.
type TargetEdit struct {
	Initiators      []string   // nil: unchanged; empty: remove all
	TargetName      *string    // nil: unchanged; "": remove
	CHAP            *CHAPCreds // nil: unchanged
	ClearCHAP       bool       // removes CHAP and mutual CHAP
	MutualCHAP      *CHAPCreds // nil: unchanged
	ClearMutualCHAP bool
}

// fabEdit collects line changes against the current lines, applied in one
// pass so indices stay those of the parse.
type fabEdit struct {
	c   *FabricsConf
	del map[int]bool
	set map[int]string
	ins map[int][]string // new lines inserted before this index
}

func (e *fabEdit) insert(at int, texts ...string) { e.ins[at] = append(e.ins[at], texts...) }

// apply builds the new lines. A missing final newline stays missing, as
// with insertLines and deleteLines.
func (e *fabEdit) apply() {
	c := e.c
	nl := eol(c.lines)
	noFinal := len(c.lines) > 0 && c.lines[len(c.lines)-1].EOL == ""
	var out []Line
	for i := 0; i <= len(c.lines); i++ {
		for _, t := range e.ins[i] {
			out = append(out, Line{Text: t, EOL: nl})
		}
		if i == len(c.lines) || e.del[i] {
			continue
		}
		l := c.lines[i]
		if t, ok := e.set[i]; ok {
			l.Text = t
		}
		out = append(out, l)
	}
	if noFinal && len(out) > 0 {
		for k := range out {
			if out[k].EOL == "" {
				out[k].EOL = nl
			}
		}
		out[len(out)-1].EOL = ""
	}
	c.lines = out
}

// edit runs an edit and keeps it only if the result parses without
// Problems; otherwise the file is left as it was and the first Problem of
// the edited text is returned. An edit on a file that already has Problems
// is refused.
func (c *FabricsConf) edit(f func(e *fabEdit) error) error {
	if err := c.Writable(); err != nil {
		return err
	}
	e := &fabEdit{c: c, del: map[int]bool{}, set: map[int]string{}, ins: map[int][]string{}}
	if err := f(e); err != nil {
		return fmt.Errorf("fabrics.conf: %w", err)
	}
	old := c.lines
	e.apply()
	c.index()
	if len(c.Problems) > 0 {
		refused := &EditRefusedError{Problem: c.Problems[0], AnyDirection: c.direction != nil}
		refused.Direction = c.direction != nil && *c.direction == refused.Problem
		c.lines = old
		c.index()
		return fmt.Errorf("fabrics.conf: %w", refused)
	}
	return nil
}

func fieldText(name, value string) string { return " " + fabCanonical[name] + ": " + value }

// checkFabValue refuses a value the file cannot carry as written: control
// characters (a line break would start a new line), leading or trailing
// blanks (trimmed), or a '#' after a blank (a comment). The message never
// contains the value, which may be a secret. What upstream would refuse
// beyond that is caught by parsing the edited file.
func checkFabValue(name, v string) error {
	for i := 0; i < len(v); i++ {
		if v[i] < ' ' || v[i] == 0x7f {
			return fmt.Errorf("invalid %s: contains a control character", fabCanonical[name])
		}
	}
	switch {
	case strings.Trim(v, " ") != v:
		return fmt.Errorf("invalid %s: leading or trailing blanks", fabCanonical[name])
	case strings.Contains(v, " #"):
		return fmt.Errorf("invalid %s: a '#' after a blank starts a comment", fabCanonical[name])
	}
	return nil
}

func checkFabList(name string, vs []string) error {
	seen := map[string]bool{}
	for _, v := range vs {
		if err := checkFabValue(name, v); err != nil {
			return err
		}
		if seen[v] {
			return fmt.Errorf("%s %s is listed twice", fabCanonical[name], v)
		}
		seen[v] = true
	}
	return nil
}

func checkCreds(kind string, cr *CHAPCreds) error {
	if cr == nil {
		return nil
	}
	if cr.Name == "" || cr.Secret == "" {
		return fmt.Errorf("%s needs both a name and a secret", kind)
	}
	if err := checkFabValue(kind+" name", cr.Name); err != nil {
		return err
	}
	return checkFabValue(kind+" secret", cr.Secret)
}

// fabValueSpan locates the value of a field line: the first ':', and the
// value between the blanks after it and the blanks before a comment or the
// end of the line.
func fabValueSpan(text string) (colon, vs, ve int) {
	p := fabIndent(text)
	cut := len(text)
	for k := p; k+1 < len(text); k++ {
		if (text[k] == ' ' || text[k] == '\t') && text[k+1] == '#' {
			cut = k
			break
		}
	}
	colon = p + strings.IndexByte(text[p:cut], ':')
	vs = colon + 1
	for vs < cut && isCSpace(rune(text[vs])) {
		vs++
	}
	ve = cut
	for ve > vs && isCSpace(rune(text[ve-1])) {
		ve--
	}
	return colon, vs, ve
}

// rewriteValue replaces a field line's value, keeping its indentation,
// name spelling, spacing and trailing comment.
func rewriteValue(text, value string) string {
	colon, vs, ve := fabValueSpan(text)
	prefix := text[:vs]
	if vs == colon+1 {
		prefix += " "
	}
	return prefix + value + text[ve:]
}

// end is the index after the record's last field line (after the header
// when it has none): where new fields go.
func (r *fabRecord) end() int {
	end := r.header + 1
	for _, f := range r.fields {
		if f.line+1 > end {
			end = f.line + 1
		}
	}
	return end
}

// setMulti makes the record's lines of a repeatable field hold values: the
// lines of values that stay are kept with their comments, the others go,
// and new values are added after the field's last line. For "initiator
// name", the "Initiator CHAP ..." lines after an Initiator name line, up
// to the next one, are that initiator's (fab_conf_parse attaches them to
// the nearest Initiator name above, record lines between them
// notwithstanding): they stay and go with it, and new initiators are added
// after the last initiator's lines. A removed initiator also takes the
// comment lines between two of its own lines with no other field between
// them, and those directly above one of its own lines, which may quote its
// secrets; and those directly after its last own line when the end of the
// file, a blank line or an Initiator name of the record follows them. A
// comment between two initiators goes when either of them is removed: the
// file format cannot tell which one it describes, and it may quote the
// removed one's secret. A comment run directly under the record header
// stays: it is the record's own comment block. A comment directly above a
// record line such as a Target name, between or after the initiator's
// lines, belongs to that line and stays. Before the next
// record's header, only that header's comment block stays (leadingStart,
// from the first comment in column 0): the indented comments above it
// follow the removed initiator's last line and go.
func (e *fabEdit) setMulti(r *fabRecord, name string, values []string) {
	want := map[string]bool{}
	for _, v := range values {
		want[v] = true
	}
	// own are the lines of the initiator being read, in order, the
	// Initiator name line first; field marks every field line, true for
	// an Initiator name.
	var own []int
	dropped := false
	field := map[int]bool{}
	for _, f := range r.fields {
		field[f.line] = f.name == name
	}
	drop := func() {
		if name != "initiator name" || !dropped || len(own) == 0 {
			return
		}
		for i, k := range own {
			e.del[k] = true
			if i == 0 {
				j := k
				for j > 0 && isFabComment(e.c.lines[j-1].Text) {
					j--
				}
				for top := j; j < k && top-1 != r.header; j++ {
					e.del[j] = true
				}
				continue
			}
			between := true
			for j := own[i-1] + 1; j < k; j++ {
				_, isField := field[j]
				between = between && !isField
			}
			for j := own[i-1] + 1; between && j < k; j++ {
				e.del[j] = e.del[j] || isFabComment(e.c.lines[j].Text)
			}
			for j := k - 1; j > own[i-1] && isFabComment(e.c.lines[j].Text); j-- {
				e.del[j] = true
			}
		}
		last := own[len(own)-1]
		j := last + 1
		for j < len(e.c.lines) && isFabComment(e.c.lines[j].Text) {
			j++
		}
		// What follows the comments: the end of the file, a blank line or
		// an Initiator name of this record, and they all go. Before a
		// record line they stay. Before anything else, such as the next
		// record's header, its comment block (leadingStart) stays and the
		// indented comments above that block go.
		to := last + 1
		_, isField := field[j]
		switch {
		case j == len(e.c.lines) || strings.TrimSpace(e.c.lines[j].Text) == "" || field[j]:
			to = j
		case !isField:
			to = max(e.c.leadingStart(j), last+1)
		}
		for k := last + 1; k < to; k++ {
			e.del[k] = true
		}
	}
	at := -1
	for _, f := range r.fields {
		if name == "initiator name" && f.name != name && strings.HasPrefix(f.name, initiatorField) {
			if len(own) > 0 {
				own = append(own, f.line)
				at = f.line + 1
			}
			continue
		}
		if f.name != name {
			continue
		}
		drop()
		own = []int{f.line}
		at = f.line + 1
		dropped = !want[f.value]
		if want[f.value] {
			delete(want, f.value)
		} else {
			e.del[f.line] = true
		}
	}
	drop()
	if at < 0 {
		at = r.end()
	}
	for _, v := range values {
		if want[v] {
			e.insert(at, fieldText(name, v))
			delete(want, v)
		}
	}
}

// setSingle sets a single-valued field: "" removes every line of it; else
// the last line (the one upstream keeps) gets the value and earlier ones go.
func (e *fabEdit) setSingle(r *fabRecord, name, value string) {
	var lines []int
	for _, f := range r.fields {
		if f.name == name {
			lines = append(lines, f.line)
		}
	}
	if value == "" {
		for _, k := range lines {
			e.del[k] = true
		}
		return
	}
	if len(lines) == 0 {
		e.insert(r.end(), fieldText(name, value))
		return
	}
	for _, k := range lines[:len(lines)-1] {
		e.del[k] = true
	}
	k := lines[len(lines)-1]
	e.set[k] = rewriteValue(e.c.lines[k].Text, value)
}

// appendRecord adds a record at the end of the file, after a blank line.
func (e *fabEdit) appendRecord(texts []string) {
	n := len(e.c.lines)
	if n > 0 && !isBlank(e.c.lines[n-1].Text) {
		texts = append([]string{""}, texts...)
	}
	e.insert(n, texts...)
}

// leadingStart is the first line of the comment block right above a
// header, with no blank line between: from the first comment of that run
// that starts in column 0 (the header itself when there is none). An
// indented comment before it is the previous record's, below its last
// line.
func (c *FabricsConf) leadingStart(header int) int {
	k := header
	for k > 0 && isFabComment(c.lines[k-1].Text) {
		k--
	}
	for k < header && fabIndent(c.lines[k].Text) > 0 {
		k++
	}
	return k
}

// SetISCSI edits the iSCSI record. portals nil leaves the Portal lines,
// an empty slice removes them all; baseName nil leaves the Base name, ""
// removes it. A missing iSCSI record is created after the VERSION line, or
// else at the end of the file (in a valid file without an iSCSI record,
// only VERSION lines can be records, so nothing else can come first).
//
// Like every edit, it returns an error and changes nothing when the file as
// read has Problems, an argument is malformed, or the edited file would
// have a Problem (an invalid portal or name, a portal conflict, more than
// 16 portals).
func (c *FabricsConf) SetISCSI(portals []string, baseName *string) error {
	return c.edit(func(e *fabEdit) error {
		if err := checkFabList("portal", portals); err != nil {
			return err
		}
		if baseName != nil {
			if err := checkFabValue("base name", *baseName); err != nil {
				return err
			}
		}
		r := c.find(fabISCSI, 0)
		if r != nil {
			if portals != nil {
				e.setMulti(r, "portal", portals)
			}
			if baseName != nil {
				e.setSingle(r, "base name", *baseName)
			}
			return nil
		}
		texts := []string{"iSCSI:"}
		for _, p := range portals {
			texts = append(texts, fieldText("portal", p))
		}
		if baseName != nil && *baseName != "" {
			texts = append(texts, fieldText("base name", *baseName))
		}
		if v := c.find(fabVersion, 0); v != nil {
			at := v.end()
			texts = append([]string{""}, texts...)
			if at < len(c.lines) && !isBlank(c.lines[at].Text) {
				texts = append(texts, "")
			}
			e.insert(at, texts...)
		} else {
			e.appendRecord(texts)
		}
		return nil
	})
}

// UpsertTarget edits the "iSCSI target:" record of a device.conf ID, or
// appends a new one. Field lines it does not change stay as they are, with
// their comments. CHAP and MutualCHAP set the record's credentials, which
// the initiators without "Initiator CHAP" lines of their own use; an
// initiator's own lines stay, and go when the initiator is removed.
// ClearCHAP turns CHAP off for the target: it removes the record's CHAP
// and mutual CHAP lines (upstream does not accept mutual CHAP alone) and
// every initiator's own ones, since LIO authenticates all initiators of a
// target or none. ClearMutualCHAP likewise removes every mutual CHAP line
// of the record, the initiators' included. A new target needs an iSCSI record (SetISCSI) to
// be valid. Errors as for SetISCSI; a CHAP change and a clear of the same
// thing in one edit is an error.
func (c *FabricsConf) UpsertTarget(id int, te TargetEdit) error {
	return c.edit(func(e *fabEdit) error {
		switch {
		case te.CHAP != nil && te.ClearCHAP:
			return fmt.Errorf("iSCSI target %d: CHAP both set and cleared", id)
		case te.MutualCHAP != nil && (te.ClearMutualCHAP || te.ClearCHAP):
			return fmt.Errorf("iSCSI target %d: mutual CHAP both set and cleared", id)
		}
		if err := checkFabList("initiator name", te.Initiators); err != nil {
			return err
		}
		if te.TargetName != nil {
			if err := checkFabValue("target name", *te.TargetName); err != nil {
				return err
			}
		}
		if err := checkCreds("chap", te.CHAP); err != nil {
			return err
		}
		if err := checkCreds("mutual chap", te.MutualCHAP); err != nil {
			return err
		}
		r := c.find(fabTarget, int64(id))
		if r == nil {
			texts := []string{fmt.Sprintf("iSCSI target: %d", id)}
			for _, i := range te.Initiators {
				texts = append(texts, fieldText("initiator name", i))
			}
			if te.TargetName != nil && *te.TargetName != "" {
				texts = append(texts, fieldText("target name", *te.TargetName))
			}
			if te.CHAP != nil {
				texts = append(texts, fieldText("chap name", te.CHAP.Name), fieldText("chap secret", te.CHAP.Secret))
			}
			if te.MutualCHAP != nil {
				texts = append(texts, fieldText("mutual chap name", te.MutualCHAP.Name),
					fieldText("mutual chap secret", te.MutualCHAP.Secret))
			}
			e.appendRecord(texts)
			return nil
		}
		if te.Initiators != nil {
			e.setMulti(r, "initiator name", te.Initiators)
		}
		if te.TargetName != nil {
			e.setSingle(r, "target name", *te.TargetName)
		}
		switch {
		case te.ClearCHAP:
			for _, f := range chapFields {
				e.setSingle(r, f, "")
				e.setSingle(r, initiatorField+f, "")
			}
		case te.CHAP != nil:
			e.setSingle(r, "chap name", te.CHAP.Name)
			e.setSingle(r, "chap secret", te.CHAP.Secret)
		}
		switch {
		case te.ClearMutualCHAP:
			for _, f := range chapFields[2:] {
				e.setSingle(r, f, "")
				e.setSingle(r, initiatorField+f, "")
			}
		case te.MutualCHAP != nil:
			e.setSingle(r, "mutual chap name", te.MutualCHAP.Name)
			e.setSingle(r, "mutual chap secret", te.MutualCHAP.Secret)
		}
		return nil
	})
}

// RemoveTarget removes an "iSCSI target:" record: its lines up to the last
// field, the comments after that up to a blank line (such as commented-out
// CHAP lines) unless the next record follows with no blank line, and one
// blank line next to it. Unlike RemoveStanza it keeps the comments above
// the record: in mhVTL's sample fabrics.conf the block above the first
// target documents the record format and its SECURITY warning
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/etc/fabrics.conf.sample),
// and unexporting a library must not remove that. A missing target is
// ErrNotFound.
func (c *FabricsConf) RemoveTarget(id int) error {
	return c.edit(func(e *fabEdit) error {
		r := c.find(fabTarget, int64(id))
		if r == nil {
			return fmt.Errorf("iSCSI target %d: %w", id, ErrNotFound)
		}
		n := len(c.lines)
		from, to := r.header, r.end()
		j := to
		for j < n && isFabComment(c.lines[j].Text) {
			j++
		}
		if j == n || isBlank(c.lines[j].Text) {
			to = j
		}
		if to == n || isBlank(c.lines[to].Text) {
			switch {
			case from > 0 && isBlank(c.lines[from-1].Text):
				from--
			case from == 0 && to < n:
				to++
			}
		}
		for k := from; k < to; k++ {
			e.del[k] = true
		}
		return nil
	})
}

// ---- plan ----

type fabDev struct {
	id, libID, slot int64
	isLib           bool
}

// fabTopology is fab_topology_parse
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_conf.c#L466-L502),
// which reads device.conf with its own sscanf calls, not conf_value. The
// IDs are %ld into a long; the Slot is %d into an int, which glibc stores
// by truncating the converted long to 32 bits (cInt).
func fabTopology(dev *DeviceConf) ([]fabDev, string) {
	var devs []fabDev
	cur := -1
	for i, l := range dev.Lines() {
		b := cText(l)
		n, v := cScan(b, "Library: %ld")
		if n != 1 {
			n, v = cScan(b, "Drive: %ld")
		}
		switch {
		case n == 1:
			if len(devs) == fabMaxDevs {
				return nil, fmt.Sprintf("device.conf line %d: device.conf has more than %d devices", i+1, fabMaxDevs)
			}
			devs = append(devs, fabDev{id: v[0], isLib: b[0] == 'L', libID: -1})
			cur = len(devs) - 1
		case b == "" || (b[0] != ' ' && b[0] != '\t'):
			cur = -1
		case cur >= 0 && !devs[cur].isLib:
			if n, v := cScan(b, " Library ID: %ld Slot: %d"); n == 2 {
				devs[cur].libID, devs[cur].slot = v[0], cInt(v[1])
			}
		}
	}
	return devs, ""
}

// CheckPlan runs fab_plan's checks
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_conf.c#L537-L611)
// against device.conf: each target names a Library or standalone Drive,
// has a Target name or a Base name to derive one from (no default: the
// naming authority is the administrator's), derived names are valid and
// unique, and the library's drives have distinct Slots, at most 64 LUNs.
// mhvtl-fabrics runs these at apply time, not when it parses, so they are
// not in Problems. Call it on a file without Problems. Problems are on this
// file's target header lines; a device.conf limit has Line 0. Upstream
// stops at the first; this goes on with the next target.
func (c *FabricsConf) CheckPlan(dev *DeviceConf) []Problem {
	ps, _ := c.plan(dev)
	return ps
}

// PlannedWWNs returns the target names mhvtl-fabrics apply would create or
// adopt for this file and device.conf, as fab_plan derives them: the
// Target name, else the Base name and ".lib<ID>" or ".tape<ID>". Targets
// CheckPlan refuses are left out.
func (c *FabricsConf) PlannedWWNs(dev *DeviceConf) []string {
	_, wwns := c.plan(dev)
	return wwns
}

// fabTopoLineMax is the longest line fab_topology_parse reads whole: fgets
// into its 1024-byte buffer reads at most 1023 bytes, the line ending
// included, and the rest of a longer line comes back from the next fgets
// as a line of its own
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_conf.c#L469-L475).
const fabTopoLineMax = 1023

// FabricsTopologyExact reports whether fabTopology reads dev as
// fab_topology_parse does: dev has no Problems, and no line is longer
// than fabTopoLineMax (its tail would be read as a line, so a long
// comment can end in "Drive: 34" that upstream sees and the model does
// not) or holds a NUL (sscanf stops there). The first test is the wider
// today (lineProblem flags lines over 510 bytes and every NUL); the
// second does not rely on that.
func FabricsTopologyExact(dev *DeviceConf) bool {
	if len(dev.Problems) > 0 {
		return false
	}
	for _, l := range dev.Lines() {
		if len(l.Text)+len(l.EOL) > fabTopoLineMax || strings.IndexByte(l.Text, 0) >= 0 {
			return false
		}
	}
	return true
}

// OwnershipWWNs returns the name of every target mhvtl-fabrics could
// create from the file and dev, for the checks that refuse to have it
// adopt a target it does not own. A file without problems, with a dev
// FabricsTopologyExact takes, gives PlannedWWNs.
//
// Otherwise it gives, without dev, every name each "iSCSI target" record
// could get: each Target name value the record gives, and each Base name
// value of the file with ".lib<ID>" and ".tape<ID>" appended. That is a
// superset of what upstream creates whatever it reads in device.conf:
// fab_plan creates targets only for the "iSCSI target" records of
// fabrics.conf, each named by its Target name or else by the Base name,
// ".lib" or ".tape" and the record's ID, and device.conf only picks
// between lib and tape or refuses the target
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_conf.c#L537-L611).
//
// A file with problems should be refused whole by mhvtl-fabrics, but the
// check does not rely on that: problems are ignored, and err names a
// target record that gives no Target name where the ID does not parse or
// the file gives no Base name. In a file without problems such a record
// has an ID, and with no Target name and no Base name fab_plan refuses it
// and mhvtl-fabrics creates no target at all
// (https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/cmd/mhvtl-fabrics.c#L112-L117),
// so it gives no name. err never depends on dev.
func (c *FabricsConf) OwnershipWWNs(dev *DeviceConf) ([]string, error) {
	clean := len(c.Problems) == 0
	if clean && FabricsTopologyExact(dev) {
		return c.PlannedWWNs(dev), nil
	}
	var bases []string
	for _, r := range c.records {
		if r.isTarget {
			continue
		}
		for _, f := range r.fields {
			if f.name == "base name" && f.value != "" {
				bases = append(bases, f.value)
			}
		}
	}
	var out []string
	for _, r := range c.records {
		if !r.isTarget {
			continue
		}
		named := false
		for _, f := range r.fields {
			if f.name == "target name" && f.value != "" {
				out = append(out, f.value)
				named = true
			}
		}
		if r.idOK {
			for _, b := range bases {
				out = append(out, fmt.Sprintf("%s.lib%d", b, r.id), fmt.Sprintf("%s.tape%d", b, r.id))
			}
		}
		switch {
		case named || clean:
		case !r.idOK:
			return nil, fmt.Errorf("line %d: an iSCSI target record has no Target name and no ID that parses, and the file has problems (first %v)", r.header+1, c.Problems[0])
		case len(bases) == 0:
			return nil, fmt.Errorf("line %d: an iSCSI target record has no Target name, the file no Base name, and the file has problems (first %v)", r.header+1, c.Problems[0])
		}
	}
	return out, nil
}

func (c *FabricsConf) plan(dev *DeviceConf) ([]Problem, []string) {
	devs, msg := fabTopology(dev)
	if msg != "" {
		return []Problem{{Msg: msg}}, nil
	}
	_, base, _ := c.ISCSI()
	var ps []Problem
	var names, wwns []string
	for _, t := range c.records {
		if t.kind != fabTarget {
			continue
		}
		problem := func(format string, a ...any) {
			ps = append(ps, Problem{Line: t.header + 1, Msg: fmt.Sprintf(format, a...)})
		}
		var d *fabDev
		for k := range devs {
			if devs[k].id == t.id {
				d = &devs[k]
				break
			}
		}
		if d == nil {
			problem("iSCSI target %d: no Library or Drive %d in device.conf", t.id, t.id)
			continue
		}
		if !d.isLib && d.libID >= 0 {
			problem("iSCSI target %d: drive belongs to library %d; export the library", t.id, d.libID)
			continue
		}
		wwn := t.wwn
		if wwn == "" && base == "" {
			problem("iSCSI target %d has no Target name and the iSCSI record no Base name", t.id)
			continue
		}
		if wwn == "" {
			kind := "tape"
			if d.isLib {
				kind = "lib"
			}
			wwn = fmt.Sprintf("%s.%s%d", base, kind, t.id)
			if len(wwn) >= fabNameMax || !ValidISCSIName(wwn) {
				problem("iSCSI target %d: derived name is too long or invalid", t.id)
				continue
			}
		}
		dup := false
		for _, n := range names {
			dup = dup || n == wwn
		}
		names = append(names, wwn)
		if dup {
			problem("target name %s is used twice", wwn)
			continue
		}
		wwns = append(wwns, wwn)
		if !d.isLib {
			continue // one LUN, 0
		}
		// add_lun (L514-L535): LUN 0 is the changer, each drive its Slot.
		luns := map[int64]bool{0: true}
		for _, drv := range devs {
			if drv.isLib || drv.libID != d.id {
				continue
			}
			if drv.slot < 1 {
				problem("drive %d in library %d has no Slot", drv.id, d.id)
				break
			}
			if luns[drv.slot] {
				problem("target %d: two devices on LUN %d (check the drive Slot values in device.conf)", t.id, drv.slot)
				break
			}
			if len(luns) == fabMaxLUNs {
				problem("target %d: more than %d LUNs", t.id, fabMaxLUNs)
				break
			}
			luns[drv.slot] = true
		}
	}
	return ps, wwns
}

// ---- redaction ----

// SecretMask replaces a CHAP secret wherever one would be shown.
const SecretMask = "********"

const fabMask = SecretMask

// MaskSecrets replaces each secret in s with SecretMask, longest first so
// a secret that contains another is masked whole.
func MaskSecrets(s string, secrets []string) string {
	sorted := append([]string(nil), secrets...)
	sort.Slice(sorted, func(i, j int) bool { return len(sorted[i]) > len(sorted[j]) })
	for _, v := range sorted {
		if v != "" {
			s = strings.ReplaceAll(s, v, SecretMask)
		}
	}
	return s
}

// fabSecretField matches the start of a line naming a secret, commented out
// or not, in any case and spacing: "CHAP secret", "Mutual CHAP secret" and
// their per-initiator forms "Initiator CHAP secret" and "Initiator mutual
// CHAP secret". Before and between the words it takes any isspace() byte,
// since split_field collapses them all to one blank (" CHAP\vsecret:" is a
// CHAP secret to mhvtl-fabrics), or none, which masks more than upstream
// reads as a secret.
var fabSecretField = regexp.MustCompile(`^[ \t\v\f\r#]*(?i:(?:initiator[ \t\v\f\r]*)?(?:mutual[ \t\v\f\r]*)?chap[ \t\v\f\r]*secret)`)

// shownName is the field name a Problem shows: the canonical secret field
// name for a name fabSecretField matches, which may hold the start of a
// secret, else the name.
func shownName(name string) string {
	m := fabSecretField.FindStringIndex(name)
	if m == nil {
		return name
	}
	head := strings.ToLower(name[:m[1]])
	shown := chapFields[1]
	if strings.Contains(head, "mutual") {
		shown = chapFields[3]
	}
	if strings.Contains(head, "initiator") {
		shown = "initiator " + shown
	}
	return shown
}

// clearFields are the fields whose values GET /transports/iscsi/config
// shows as they are: configuration, not credentials, most of which a client
// sets. The record headers (by their column-1 names) and the indented
// fields other than the secrets.
var clearFields = map[bool]map[string]bool{
	true: {"version": true, "iscsi": true, "iscsi target": true},
	false: {"portal": true, "allowed network": true, "base name": true, "initiator name": true, "target name": true, "chap name": true, "mutual chap name": true,
		"initiator chap name": true, "initiator mutual chap name": true},
}

// clearValueSpan locates the value of line when it is one of clearFields;
// ok is false for any other line: a comment, a secret, an unknown field, a
// line that is not "Name: value".
func clearValueSpan(line string) (vs, ve int, ok bool) {
	p := fabIndent(line)
	rest := strings.TrimRightFunc(line[p:], isCSpace)
	if rest == "" || rest[0] == '#' {
		return 0, 0, false
	}
	name, _, ok := splitFabField(rest)
	if !ok || !clearFields[p == 0][name] {
		return 0, 0, false
	}
	_, vs, ve = fabValueSpan(line)
	return vs, ve, true
}

// MaskFileLine masks secrets in one fabrics.conf line except in the value
// of a field the client sets and reads in clear (clearFields): there a
// masked guess would tell the client that a stored secret is part of its
// value. Comments, trailing comments and lines of any other kind are
// masked whole, as they may quote a secret.
func MaskFileLine(line string, secrets []string) string {
	_, ve, ok := clearValueSpan(line)
	if !ok {
		return MaskSecrets(line, secrets)
	}
	return line[:ve] + MaskSecrets(line[ve:], secrets)
}

// CommentPlaceholder stands for the text of a comment in RedactComment.
const CommentPlaceholder = "(comment not shown)"

// RedactComment returns one fabrics.conf line with the text of its comment
// replaced by CommentPlaceholder, keeping the indentation and the '#': a
// whole-line comment, '#' after the indentation (fab_conf_parse,
// https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_conf.c#L367-L370),
// or a trailing one, from the first '#' after a blank or tab (split_field,
// https://github.com/markh794/mhvtl/blob/19b71bd98d8ac2371db1e23a4af8dc17e3b089f3/usr/fabrics_conf.c#L63-L67).
// A comment is free text that may quote an old secret: shown, or masked
// only when it holds a secret stored now, it would tell a client that
// rotated a secret to a guess whether the guess was the old one.
func RedactComment(line string) string {
	p := fabIndent(line)
	if p < len(line) && line[p] == '#' {
		return line[:p] + "# " + CommentPlaceholder
	}
	for k := p; k+1 < len(line); k++ {
		if (line[k] == ' ' || line[k] == '\t') && line[k+1] == '#' {
			return line[:k+1] + "# " + CommentPlaceholder
		}
	}
	return line
}

// FabricsClearValues returns the values of the clearFields lines of data:
// names a client sets and reads in clear.
func FabricsClearValues(data []byte) []string {
	var out []string
	for _, l := range splitLines(data) {
		if vs, ve, ok := clearValueSpan(l.Text); ok && ve > vs {
			out = append(out, l.Text[vs:ve])
		}
	}
	return out
}

// RedactFabrics returns data with the value of every secret line (CHAP,
// mutual CHAP, and their Initiator forms) replaced by "********", every other byte as it
// was. It works on any text, parseable or not, for audit diffs and
// previews. A line counts as a secret line when it starts (after blanks
// and '#') with a secret field name (fabSecretField) in any case, so a
// commented-out secret and a mistyped one ("CHAP secret abc", no colon) are
// masked too. Everything after the name and its ':' is masked, a trailing
// comment included: in a file being fixed the "comment" may be the tail of
// a secret.
func RedactFabrics(data []byte) []byte {
	out, _ := redactFabrics(data)
	return out
}

// FabricsDiff is the change from before to after as the fabrics.conf lines
// removed and added between their common head and tail, under a header
// naming the file, with every CHAP secret masked in the lines it shows. It
// diffs the real lines, so a changed secret still shows, as a masked line
// removed and added. The helper's audit and the API's previews use it.
func FabricsDiff(before, after []byte) string {
	al, bl := strings.SplitAfter(string(before), "\n"), strings.SplitAfter(string(after), "\n")
	i := 0
	for i < len(al) && i < len(bl) && al[i] == bl[i] {
		i++
	}
	j := 0
	for j < len(al)-i && j < len(bl)-i && al[len(al)-1-j] == bl[len(bl)-1-j] {
		j++
	}
	var d strings.Builder
	fmt.Fprintf(&d, "--- fabrics.conf\n+++ fabrics.conf\n@@ line %d @@\n", i+1)
	for _, side := range []struct {
		sign  string
		lines []string
	}{{"-", al[i : len(al)-j]}, {"+", bl[i : len(bl)-j]}} {
		for _, l := range side.lines {
			if l != "" {
				d.WriteString(side.sign + string(RedactFabrics([]byte(strings.TrimSuffix(l, "\n")))) + "\n")
			}
		}
	}
	return d.String()
}

// FabricsSecrets returns the values RedactFabrics masks, each also cut at
// its first blank (a secret has none), for masking text that may quote
// them, such as a command's error output.
func FabricsSecrets(data []byte) []string {
	_, secrets := redactFabrics(data)
	return secrets
}

func redactFabrics(data []byte) ([]byte, []string) {
	var secrets []string
	lines := splitLines(data)
	for i, l := range lines {
		m := fabSecretField.FindStringIndex(l.Text)
		if m == nil {
			continue
		}
		t := l.Text
		v := m[1]
		for v < len(t) && isCSpace(rune(t[v])) {
			v++
		}
		if v < len(t) && t[v] == ':' {
			v++
		}
		for v < len(t) && isCSpace(rune(t[v])) {
			v++
		}
		if v < len(t) {
			secrets = append(secrets, t[v:])
			if f := strings.Fields(t[v:]); len(f) > 0 && f[0] != t[v:] {
				secrets = append(secrets, f[0])
			}
			lines[i].Text = t[:v] + fabMask
		}
	}
	return renderLines(lines), secrets
}

// secretPlaceholder stands for a secret in PlaceholdSecrets. It has a
// blank, so no valid secret (validCHAP) equals it.
const secretPlaceholder = "(previous secret)"

// PlaceholdSecrets returns data with the value of each CHAP secret line
// (chap) and Mutual CHAP secret line (mutual) of target id replaced by a
// placeholder that no valid secret equals. A preview diffed against it
// shows a secret line the edit sets as removed and added whether or not
// the value changed, so it does not tell whether a sent secret is the
// stored one. data that has Problems is returned as it is.
func PlaceholdSecrets(data []byte, id int, chap, mutual bool) []byte {
	c := ParseFabricsConf(data)
	r := c.find(fabTarget, int64(id))
	if len(c.Problems) > 0 || r == nil {
		return data
	}
	for _, f := range r.fields {
		if chap && f.name == chapFields[1] || mutual && f.name == chapFields[3] {
			c.lines[f.line].Text = rewriteValue(c.lines[f.line].Text, secretPlaceholder)
		}
	}
	return c.Render()
}
