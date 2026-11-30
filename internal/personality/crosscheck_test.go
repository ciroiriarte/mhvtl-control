package personality

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The cross-checks below read mhVTL's C sources and fail on any difference
// in value or dispatch order from the Go tables, naming the C line. CI runs
// them against upstream master ($MHVTL_SRC), so a drift there fails the
// build. A cited line that merely moved is logged as citation drift and only
// fails once it is more than maxCitationDrift lines off
// (TestCitationsWithinReach), so a citation cannot end up pointing at a
// different function.

// mhvtlRepo locates the mhVTL source: $MHVTL_SRC, else the sibling submodule
// of the superproject.
func mhvtlRepo(t *testing.T) string {
	t.Helper()
	src := os.Getenv("MHVTL_SRC")
	if src == "" {
		src = "../../../mhvtl"
	}
	abs, err := filepath.Abs(src)
	if err != nil {
		t.Fatalf("abs: %v", err)
	}
	if _, err := os.Stat(filepath.Join(abs, "usr", "cmd", "vtllibrary.c")); err != nil {
		t.Skipf("mhvtl submodule not found at %s: %v", abs, err)
	}
	return abs
}

// cfile is a C source split into lines; line n is lines[n-1].
type cfile struct {
	rel   string
	lines []string
}

func readC(t *testing.T, root, rel string) cfile {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	return cfile{rel: rel, lines: strings.Split(string(b), "\n")}
}

func (f cfile) at(n int) string { return fmt.Sprintf("%s:%d", f.rel, n) }

// maxCitationDrift is how far a cited line may be from where the C source has
// it now before the citation counts as wrong.
const maxCitationDrift = 50

// splitCitation parses "file:line".
func splitCitation(c string) (string, int) {
	i := strings.LastIndexByte(c, ':')
	if i < 0 {
		return c, -1
	}
	n, err := strconv.Atoi(c[i+1:])
	if err != nil {
		return c, -1
	}
	return c[:i], n
}

// logDrift logs a citation that no longer names the line the C source has.
func logDrift(t *testing.T, cited, found string) {
	t.Helper()
	if cited != found {
		t.Logf("citation drift: table says %s, found at %s", cited, found)
	}
}

// body returns the 1-based line range of the function named fn: the line
// after its definition through the line before the closing brace in column 1.
// ok is false when fn is not defined in f.
func (f cfile) body(fn string) (first, last int, ok bool) {
	def := regexp.MustCompile(`^(static )?void ` + regexp.QuoteMeta(fn) + `\(struct lu_phy_attr \*lu\) \{`)
	for i, l := range f.lines {
		if !def.MatchString(l) {
			continue
		}
		for j := i + 1; j < len(f.lines); j++ {
			if strings.HasPrefix(f.lines[j], "}") {
				return i + 2, j, true
			}
		}
	}
	return 0, 0, false
}

// pmFiles returns every usr/pm/*_pm.c.
func pmFiles(t *testing.T, root string) []cfile {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(root, "usr", "pm", "*_pm.c"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no usr/pm/*_pm.c under %s: %v", root, err)
	}
	sort.Strings(paths)
	files := make([]cfile, 0, len(paths))
	for _, p := range paths {
		rel, _ := filepath.Rel(root, p)
		files = append(files, readC(t, root, rel))
	}
	return files
}

// findInit returns the file defining fn and the range of its body.
func findInit(t *testing.T, files []cfile, fn string) (cfile, int, int) {
	t.Helper()
	for _, f := range files {
		if first, last, ok := f.body(fn); ok {
			return f, first, last
		}
	}
	t.Fatalf("%s is not defined in any usr/pm/*_pm.c", fn)
	return cfile{}, 0, 0
}

var (
	termRe   = regexp.MustCompile(`strncasecmp\(lu->(vendor|product)_id,\s*"([^"]*)",\s*(\d+)\)`)
	actionRe = regexp.MustCompile(`\b((?:init|customise)_\w+)\(lu\);`)
)

type term struct {
	field, prefix string
	line          int
}

// dispatch flattens the if/else-if chain of fn into rules, following
// customise_*_lu helpers. outer holds the terms that led into fn.
func dispatch(t *testing.T, f cfile, fn string, outer []term) []Rule {
	t.Helper()
	first, last, ok := f.body(fn)
	if !ok {
		t.Fatalf("%s: %s not found", f.rel, fn)
	}
	var rules []Rule
	var pending []term
	for n := first; n <= last; n++ {
		l := f.lines[n-1]
		for _, m := range termRe.FindAllStringSubmatch(l, -1) {
			k, _ := strconv.Atoi(m[3])
			p := m[2]
			if k < len(p) {
				p = p[:k] // strncasecmp compares k characters only
			}
			pending = append(pending, term{field: m[1], prefix: p, line: n})
		}
		m := actionRe.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		alts := pending
		if len(alts) == 0 {
			alts = []term{{line: n}} // else branch
		}
		for _, tm := range alts {
			terms := append(append([]term(nil), outer...), tm)
			if strings.HasPrefix(m[1], "customise_") {
				rules = append(rules, dispatch(t, f, m[1], terms)...)
				continue
			}
			r := Rule{InitFn: m[1], Source: f.at(tm.line)}
			for _, x := range terms {
				switch x.field {
				case "vendor":
					r.Vendor = x.prefix
				case "product":
					r.ProductPrefix = x.prefix
				}
			}
			rules = append(rules, r)
		}
		pending = nil
	}
	return rules
}

func TestCrossCheckLibraryDispatch(t *testing.T) {
	root := mhvtlRepo(t)
	f := readC(t, root, "usr/cmd/vtllibrary.c")
	got := dispatch(t, f, "customise_lu", nil)
	for i := 0; i < max(len(got), len(Rules)); i++ {
		switch {
		case i >= len(got):
			t.Errorf("Rules[%d] %+v has no counterpart in customise_lu", i, Rules[i])
		case i >= len(Rules):
			t.Errorf("%s: dispatch rule %+v is missing from Rules", got[i].Source, got[i])
		default:
			g, w := got[i], Rules[i]
			g.Source, w.Source = "", ""
			if g != w {
				t.Errorf("%s: dispatch rule %+v; Rules[%d] = %+v", got[i].Source, got[i], i, Rules[i])
				continue
			}
			logDrift(t, Rules[i].Source, got[i].Source)
		}
	}
}

var (
	assignRe = regexp.MustCompile(`smc_pm\.(\w+)\s*=\s*([^;]+);`)
	initRe   = regexp.MustCompile(`^\s*\.(\w+)\s*=\s*([^,]+),`)
	callRe   = regexp.MustCompile(`\b(\w+)\(lu\)`)
	allocRe  = regexp.MustCompile(`\balloc_vpd\(`) // not dealloc_vpd
)

type cvalue struct {
	v    int64
	line int
}

func parseCValue(s string) (int64, error) {
	switch s = strings.TrimSpace(s); s {
	case "TRUE":
		return 1, nil
	case "FALSE":
		return 0, nil
	}
	return strconv.ParseInt(s, 0, 64)
}

// smcFields returns each smc_pm field the personality ends up with: the last
// assignment in its init function, else the file's static initializer.
func smcFields(t *testing.T, f cfile, first, last int) map[string]cvalue {
	t.Helper()
	vals := map[string]cvalue{}
	in := false
	for n, l := range f.lines {
		switch {
		case strings.HasPrefix(l, "static struct smc_personality_template smc_pm = {"):
			in = true
		case in && strings.HasPrefix(l, "};"):
			in = false
		case in:
			if m := initRe.FindStringSubmatch(l); m != nil {
				if v, err := parseCValue(m[2]); err == nil {
					vals[m[1]] = cvalue{v, n + 1}
				}
			}
		}
	}
	for n := first; n <= last; n++ {
		if m := assignRe.FindStringSubmatch(f.lines[n-1]); m != nil {
			if v, err := parseCValue(m[2]); err == nil {
				vals[m[1]] = cvalue{v, n}
			}
		}
	}
	return vals
}

// windowSource is the line of the first start_* value a personality uses.
func windowSource(f cfile, vals map[string]cvalue) string {
	ws := 0
	for _, k := range []string{"start_picker", "start_map", "start_drive", "start_storage"} {
		if v, ok := vals[k]; ok && (ws == 0 || v.line < ws) {
			ws = v.line
		}
	}
	return f.at(ws)
}

// hasVPD83 reports whether the init function, or a function it calls in the
// same file, allocates VPD page 83h.
func hasVPD83(f cfile, first, last int) bool {
	allocs := func(a, b int) bool {
		text := strings.Join(f.lines[a-1:b], "\n")
		return strings.Contains(text, "PCODE_OFFSET(0x83)") && allocRe.MatchString(text)
	}
	if allocs(first, last) {
		return true
	}
	for n := first; n <= last; n++ {
		for _, m := range callRe.FindAllStringSubmatch(f.lines[n-1], -1) {
			if a, b, ok := f.body(m[1]); ok && allocs(a, b) {
				return true
			}
		}
	}
	return false
}

// naaRe finds code that writes an NAA designator into VPD page 83h: the
// shared update_vpd_83, or a personality's own copy of it, which reads the
// device.conf NAA.
var naaRe = regexp.MustCompile(`\bupdate_vpd_83\(|lu->naa\b`)

// sendsNAA reports whether the init function, or any function it reaches
// through calls of the form f(lu) within the same file, writes an NAA
// designator.
func sendsNAA(f cfile, first, last int) bool {
	visited := map[int]bool{}
	var writes func(a, b int) bool
	writes = func(a, b int) bool {
		if visited[a] {
			return false
		}
		visited[a] = true
		if naaRe.MatchString(strings.Join(f.lines[a-1:b], "\n")) {
			return true
		}
		for n := a; n <= b; n++ {
			for _, m := range callRe.FindAllStringSubmatch(f.lines[n-1], -1) {
				if ca, cb, ok := f.body(m[1]); ok && writes(ca, cb) {
					return true
				}
			}
		}
		return false
	}
	return writes(first, last)
}

func TestCrossCheckLibraryModels(t *testing.T) {
	root := mhvtlRepo(t)
	files := pmFiles(t, root)
	used := map[string]bool{}
	for _, r := range Rules {
		used[r.InitFn] = true
	}
	for fn := range Models {
		if !used[fn] {
			t.Errorf("Models[%q] is not selected by any rule", fn)
		}
	}
	for fn := range used {
		m, ok := Models[fn]
		if !ok {
			t.Errorf("Models has no entry for %s", fn)
			continue
		}
		f, first, last := findInit(t, files, fn)
		vals := smcFields(t, f, first, last)
		check := func(field string, want int64) {
			got := vals[field] // absent: zero, as in a static struct
			if got.v != want {
				where := f.at(first - 1)
				if got.line != 0 {
					where = f.at(got.line)
				}
				t.Errorf("%s: %s %s = %d; Models[%q] has %d", where, fn, field, got.v, fn, want)
			}
		}
		b := func(x bool) int64 {
			if x {
				return 1
			}
			return 0
		}
		check("start_picker", int64(m.StartPicker))
		check("start_map", int64(m.StartMAP))
		check("start_drive", int64(m.StartDrive))
		check("start_storage", int64(m.StartStorage))
		check("dvcid_len", int64(m.DvcidLen))
		check("dvcid_serial_only", b(m.DvcidSerialOnly))
		check("dvcid_nul_terminated", b(m.DvcidNulTerminated))
		check("stk_dte_layout", b(m.StkDteLayout))

		logDrift(t, m.WindowSource, windowSource(f, vals))
		if got := hasVPD83(f, first, last); got != m.VPD83 {
			t.Errorf("%s: %s allocates VPD 83h: %v; Models[%q].VPD83 = %v", f.at(first-1), fn, got, fn, m.VPD83)
		}
		if got := sendsNAA(f, first, last); got != m.SendsNAA {
			t.Errorf("%s: %s writes an NAA designator: %v; Models[%q].SendsNAA = %v", f.at(first-1), fn, got, fn, m.SendsNAA)
		}
	}
}

var (
	driveRowRe   = regexp.MustCompile(`\{"([^"]+)",\s*(init_\w+)\}`)
	driveInitRe  = regexp.MustCompile(`drive_init\)\(struct lu_phy_attr \*\) = (\w+);`)
	mediaCallRe  = regexp.MustCompile(`add_drive_media_list\(lu, LOAD_(RW|RO), "([^"]+)"\)`)
	arraySizeRe  = regexp.MustCompile(`ARRAY_SIZE\((\w+)\)`)
	genMediaRe   = regexp.MustCompile(`\{&\w+,\s*([01]),\s*"([^"]+)",\s*([01])\}`)
	genArrayDefR = regexp.MustCompile(`^static const struct ult_gen_media (\w+)\[\] = \{`)
)

// driveProducts parses tape_drives[] and the default drive_init of vtltape.c.
func driveProducts(t *testing.T, root string) (rows []DriveProduct, def string) {
	t.Helper()
	f := readC(t, root, "usr/cmd/vtltape.c")
	for n, l := range f.lines {
		if m := driveRowRe.FindStringSubmatch(l); m != nil {
			rows = append(rows, DriveProduct{Product: strings.TrimRight(m[1], " "), InitFn: m[2], Source: f.at(n + 1)})
		}
		if m := driveInitRe.FindStringSubmatch(l); m != nil {
			def = m[1]
		}
	}
	return rows, def
}

func TestCrossCheckDriveProducts(t *testing.T) {
	root := mhvtlRepo(t)
	got, def := driveProducts(t, root)
	if def != DefaultDriveInit {
		t.Errorf("vtltape.c drive_init defaults to %q; DefaultDriveInit = %q", def, DefaultDriveInit)
	}
	for i := 0; i < max(len(got), len(DriveProducts)); i++ {
		switch {
		case i >= len(got):
			t.Errorf("DriveProducts[%d] %+v is not in tape_drives", i, DriveProducts[i])
		case i >= len(DriveProducts):
			t.Errorf("%s: tape_drives row %+v is missing from DriveProducts", got[i].Source, got[i])
		default:
			g, w := got[i], DriveProducts[i]
			g.Source, w.Source = "", ""
			if g != w {
				t.Errorf("%s: tape_drives row %+v; DriveProducts[%d] = %+v", got[i].Source, got[i], i, DriveProducts[i])
				continue
			}
			logDrift(t, DriveProducts[i].Source, got[i].Source)
		}
	}
}

// cmedia is an add_drive_media_list() call and the line it comes from.
type cmedia struct {
	Media
	line int
}

// genArrays returns the ult_gen_media tables of f by name, each entry
// expanded the way init_ult3580_lbp adds it.
func genArrays(f cfile) map[string][]cmedia {
	arrays := map[string][]cmedia{}
	name := ""
	for n, l := range f.lines {
		if m := genArrayDefR.FindStringSubmatch(l); m != nil {
			name = m[1]
			continue
		}
		if name == "" {
			continue
		}
		if strings.HasPrefix(l, "};") {
			name = ""
			continue
		}
		if m := genMediaRe.FindStringSubmatch(l); m != nil {
			e := []cmedia{{Media{m[2], Load(m[1] == "1")}, n + 1}}
			if m[3] == "1" {
				e = append(e,
					cmedia{Media{m[2] + " Clean", RO}, n + 1},
					cmedia{Media{m[2] + " WORM", RW}, n + 1},
					cmedia{Media{m[2] + " ENCR", RW}, n + 1})
			}
			arrays[name] = append(arrays[name], e...)
		}
	}
	return arrays
}

// checkLBPHelper fails if init_ult3580_lbp no longer adds the media of its
// table the way genArrays expands them.
func checkLBPHelper(t *testing.T, f cfile) {
	t.Helper()
	first, last, ok := f.body("init_ult3580_lbp")
	if !ok {
		first, last, ok = bodyAnyProto(f, "init_ult3580_lbp")
	}
	if !ok {
		t.Fatalf("%s: init_ult3580_lbp not found", f.rel)
	}
	want := []struct{ snippet, load string }{
		{"media[i].writable ? LOAD_RW : LOAD_RO", ""},
		{`"%s Clean"`, "LOAD_RO"},
		{`"%s WORM"`, "LOAD_RW"},
		{`"%s ENCR"`, "LOAD_RW"},
	}
	n := first
	for _, w := range want {
		for ; n <= last && !strings.Contains(f.lines[n-1], w.snippet); n++ {
		}
		if n > last {
			t.Fatalf("%s: init_ult3580_lbp no longer has %s in the expected order", f.at(first-1), w.snippet)
		}
		if w.load == "" {
			continue
		}
		for ; n <= last && !strings.Contains(f.lines[n-1], "add_drive_media_list("); n++ {
		}
		if n > last || !strings.Contains(f.lines[n-1], w.load) {
			t.Fatalf("%s: init_ult3580_lbp adds %s without %s", f.at(n), w.snippet, w.load)
		}
	}
}

// bodyAnyProto finds a static function whose prototype spans several lines.
func bodyAnyProto(f cfile, fn string) (int, int, bool) {
	start := regexp.MustCompile(`^static void ` + regexp.QuoteMeta(fn) + `\(`)
	for i, l := range f.lines {
		if !start.MatchString(l) {
			continue
		}
		for j := i; j < len(f.lines); j++ {
			if strings.HasSuffix(strings.TrimSpace(f.lines[j]), "{") {
				for k := j + 1; k < len(f.lines); k++ {
					if strings.HasPrefix(f.lines[k], "}") {
						return j + 2, k, true
					}
				}
			}
		}
	}
	return 0, 0, false
}

var (
	setWORMRe    = regexp.MustCompile(`\bssc_pm\.set_WORM\s*=`)
	anyCallRe    = regexp.MustCompile(`\b(\w+)\(`)
	sscPMStartRe = regexp.MustCompile(`^static struct ssc_personality_template ssc_pm = \{`)
)

// setsWORM reports whether the drive init function, or a function of the
// same file it reaches through calls, assigns ssc_pm.set_WORM, or the file's
// static ssc_pm initializer sets .set_WORM.
func setsWORM(f cfile, first, last int) bool {
	for i, l := range f.lines {
		if !sscPMStartRe.MatchString(l) {
			continue
		}
		for j := i + 1; j < len(f.lines) && !strings.HasPrefix(f.lines[j], "};"); j++ {
			if strings.Contains(f.lines[j], ".set_WORM") {
				return true
			}
		}
	}
	visited := map[int]bool{}
	var sets func(a, b int) bool
	sets = func(a, b int) bool {
		if visited[a] {
			return false
		}
		visited[a] = true
		for n := a; n <= b; n++ {
			if setWORMRe.MatchString(f.lines[n-1]) {
				return true
			}
			for _, m := range anyCallRe.FindAllStringSubmatch(f.lines[n-1], -1) {
				ca, cb, ok := f.body(m[1])
				if !ok {
					ca, cb, ok = bodyAnyProto(f, m[1])
				}
				if ok && sets(ca, cb) {
					return true
				}
			}
		}
		return false
	}
	return sets(first, last)
}

var setSPRe = regexp.MustCompile(`\bssc_pm\.drive_supports_SP\s*=\s*(\w+)\s*;`)

// supportsSP returns the value the drive init function leaves in
// ssc_pm.drive_supports_SP: the last assignment, in the order of its lines
// and of the functions of the same file it calls, after the static ssc_pm
// initializer.
func supportsSP(t *testing.T, f cfile, first, last int) bool {
	t.Helper()
	sp := false
	set := func(n int, v string) {
		switch v {
		case "TRUE", "1":
			sp = true
		case "FALSE", "0":
			sp = false
		default:
			t.Fatalf("%s: drive_supports_SP set to %q", f.at(n), v)
		}
	}
	for i, l := range f.lines {
		if !sscPMStartRe.MatchString(l) {
			continue
		}
		for j := i + 1; j < len(f.lines) && !strings.HasPrefix(f.lines[j], "};"); j++ {
			if m := regexp.MustCompile(`\.drive_supports_SP\s*=\s*(\w+)`).FindStringSubmatch(f.lines[j]); m != nil {
				set(j+1, m[1])
			}
		}
	}
	visited := map[int]bool{}
	var walk func(a, b int)
	walk = func(a, b int) {
		if visited[a] {
			return
		}
		visited[a] = true
		for n := a; n <= b; n++ {
			if m := setSPRe.FindStringSubmatch(f.lines[n-1]); m != nil {
				set(n, m[1])
			}
			for _, m := range anyCallRe.FindAllStringSubmatch(f.lines[n-1], -1) {
				ca, cb, ok := f.body(m[1])
				if !ok {
					ca, cb, ok = bodyAnyProto(f, m[1])
				}
				if ok {
					walk(ca, cb)
				}
			}
		}
	}
	walk(first, last)
	return sp
}

func TestCrossCheckDriveMedia(t *testing.T) {
	root := mhvtlRepo(t)
	files := pmFiles(t, root)
	want := map[string]bool{DefaultDriveInit: true}
	for _, d := range DriveProducts {
		want[d.InitFn] = true
	}
	seen := map[string]bool{}
	for _, dm := range DriveModels {
		if seen[dm.InitFn] {
			t.Errorf("DriveModels lists %s twice", dm.InitFn)
		}
		seen[dm.InitFn] = true
		if !want[dm.InitFn] {
			t.Errorf("DriveModels has %s, which no tape_drives row selects", dm.InitFn)
		}
	}
	for fn := range want {
		if !seen[fn] {
			t.Errorf("DriveModels has no entry for %s", fn)
		}
	}
	for _, dm := range DriveModels {
		f, first, last := findInit(t, files, dm.InitFn)
		logDrift(t, dm.Source, f.at(first-1))
		if got := setsWORM(f, first, last); got != dm.WORM {
			t.Errorf("%s: %s sets set_WORM: %v; DriveModels has WORM %v", f.at(first-1), dm.InitFn, got, dm.WORM)
		}
		if got := supportsSP(t, f, first, last); got != dm.SP {
			t.Errorf("%s: %s leaves drive_supports_SP %v; DriveModels has SP %v", f.at(first-1), dm.InitFn, got, dm.SP)
		}
		arrays := genArrays(f)
		var got []cmedia
		for n := first; n <= last; n++ {
			l := f.lines[n-1]
			if m := mediaCallRe.FindStringSubmatch(l); m != nil {
				got = append(got, cmedia{Media{m[2], Load(m[1] == "RW")}, n})
			}
			if m := arraySizeRe.FindStringSubmatch(l); m != nil {
				if !strings.Contains(strings.Join(f.lines[max(first, n-2)-1:n], " "), "init_ult3580_lbp(") {
					t.Fatalf("%s: ARRAY_SIZE outside an init_ult3580_lbp call", f.at(n))
				}
				checkLBPHelper(t, f)
				arr, ok := arrays[m[1]]
				if !ok {
					t.Fatalf("%s: ult_gen_media table %s not found", f.at(n), m[1])
				}
				got = append(got, arr...)
			}
		}
		for i := 0; i < max(len(got), len(dm.Media)); i++ {
			switch {
			case i >= len(got):
				t.Errorf("%s: DriveModels %s media[%d] %+v is not added by mhVTL", f.at(last+1), dm.InitFn, i, dm.Media[i])
			case i >= len(dm.Media):
				t.Errorf("%s: %s adds %+v, missing from DriveModels", f.at(got[i].line), dm.InitFn, got[i].Media)
			case got[i].Media != dm.Media[i]:
				t.Errorf("%s: %s adds %+v; DriveModels has %+v", f.at(got[i].line), dm.InitFn, got[i].Media, dm.Media[i])
			}
		}
	}
}

var (
	densityRe   = regexp.MustCompile(`str(?:n)?cmp\(density, "([^"]+)"`)
	mediaTypeRe = regexp.MustCompile(`mamp->MediaType\s*=\s*(Media_\w+);`)
	nameTypeRe  = regexp.MustCompile(`\{"([^"]+)",\s*(Media_\w+),`)
)

// TestCrossCheckDensityMedia checks that each density mktape accepts maps to
// the media_handling name of the same media type: vtllib.c sets the MAM
// MediaType from the density, and the drive personalities name the types
// they load in their name_to_media_info tables.
func TestCrossCheckDensityMedia(t *testing.T) {
	root := mhvtlRepo(t)
	f := readC(t, root, "usr/vtllib.c")
	type den struct {
		typ  string
		line int
	}
	dens := map[string]den{}
	cur := ""
	for n, l := range f.lines {
		if m := densityRe.FindStringSubmatch(l); m != nil {
			cur = m[1]
			dens[cur] = den{line: n + 1}
			continue
		}
		if m := mediaTypeRe.FindStringSubmatch(l); m != nil && cur != "" && dens[cur].typ == "" {
			dens[cur] = den{m[1], dens[cur].line}
		}
	}
	if len(dens) == 0 {
		t.Fatal("no density branches found in usr/vtllib.c")
	}
	names := map[string]map[string]bool{} // name → media types
	for _, pf := range pmFiles(t, root) {
		for _, l := range pf.lines {
			if m := nameTypeRe.FindStringSubmatch(l); m != nil {
				if names[m[1]] == nil {
					names[m[1]] = map[string]bool{}
				}
				names[m[1]][m[2]] = true
			}
		}
	}
	for d, v := range dens {
		name, ok := DensityMedia[d]
		if !ok {
			t.Errorf("%s: density %q (%s) is missing from DensityMedia", f.at(v.line), d, v.typ)
			continue
		}
		if !names[name][v.typ] {
			t.Errorf("%s: density %q is %s, but no media_handling table names %q with that type", f.at(v.line), d, v.typ, name)
		}
	}
	for d := range DensityMedia {
		if _, ok := dens[d]; !ok {
			t.Errorf("DensityMedia has %q, which usr/vtllib.c does not accept", d)
		}
	}
}

// TestCrossCheckBarcodeRules runs make_vtl_media's own set_density and
// set_media_type on a corpus of barcodes and compares them with the Go port.
func TestCrossCheckBarcodeRules(t *testing.T) {
	root := mhvtlRepo(t)
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found; cannot run make_vtl_media's functions")
	}
	b, err := os.ReadFile(filepath.Join(root, "usr", "cmd", "make_vtl_media.in"))
	if err != nil {
		t.Fatal(err)
	}
	script := shellFunc(t, string(b), "set_media_type") + shellFunc(t, string(b), "set_density")

	var corpus []string
	const chars = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	for _, k := range "SLXTJDPMQ" {
		for _, c := range chars {
			corpus = append(corpus, "E01001"+string(k)+string(c))
		}
	}
	corpus = append(corpus, "CLN001L4", "CLN101L8", "W00001L6", "WORM01JA", "A1L6", "E01001L", "e01001l6",
		"ABCDEFGHL8", "ABCDEFGHIL8", "TAPE01LA", "TAPE01LH", "TAPE01PA", "TAPE01PB", "E01001JW", "W00001M8", "CLN001M8")
	script += "for b in " + strings.Join(corpus, " ") + "; do set_density $b; set_media_type $b; echo \"$b $DENSITY $MEDIA_TYPE\"; done\n"
	cmd := exec.Command(bash, "-c", script)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("bash: %v: %s", err, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != len(corpus) {
		t.Fatalf("bash printed %d lines for %d barcodes", len(lines), len(corpus))
	}
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) != 3 {
			t.Fatalf("bash output %q", l)
		}
		if got := BarcodeDensity(f[0]); got != f[1] {
			t.Errorf("make_vtl_media.in set_density(%s) = %s; BarcodeDensity = %s", f[0], f[1], got)
		}
		if got := BarcodeMediaType(f[0]); got != f[2] {
			t.Errorf("make_vtl_media.in set_media_type(%s) = %s; BarcodeMediaType = %s", f[0], f[2], got)
		}
	}
}

// shellFunc returns the shell function name() { ... } from script.
func shellFunc(t *testing.T, script, name string) string {
	t.Helper()
	lines := strings.Split(script, "\n")
	for i, l := range lines {
		if strings.TrimSpace(l) != name+"()" {
			continue
		}
		for j := i + 1; j < len(lines); j++ {
			if lines[j] == "}" {
				return strings.Join(lines[i:j+1], "\n") + "\n"
			}
		}
	}
	t.Fatalf("make_vtl_media.in: function %s not found", name)
	return ""
}

// TestCitationsWithinReach fails when a citation names another file, or a
// line more than maxCitationDrift lines from where the C source has the cited
// statement now: at that distance it likely points into another function.
func TestCitationsWithinReach(t *testing.T) {
	root := mhvtlRepo(t)
	type pair struct{ what, cited, found string }
	var pairs []pair

	rules := dispatch(t, readC(t, root, "usr/cmd/vtllibrary.c"), "customise_lu", nil)
	for i := 0; i < min(len(rules), len(Rules)); i++ {
		pairs = append(pairs, pair{fmt.Sprintf("Rules[%d]", i), Rules[i].Source, rules[i].Source})
	}
	files := pmFiles(t, root)
	for fn, m := range Models {
		f, first, last := findInit(t, files, fn)
		pairs = append(pairs, pair{fmt.Sprintf("Models[%q].WindowSource", fn), m.WindowSource, windowSource(f, smcFields(t, f, first, last))})
	}
	rows, _ := driveProducts(t, root)
	for i := 0; i < min(len(rows), len(DriveProducts)); i++ {
		pairs = append(pairs, pair{fmt.Sprintf("DriveProducts[%d]", i), DriveProducts[i].Source, rows[i].Source})
	}
	for _, dm := range DriveModels {
		f, first, _ := findInit(t, files, dm.InitFn)
		pairs = append(pairs, pair{fmt.Sprintf("DriveModels %s", dm.InitFn), dm.Source, f.at(first - 1)})
	}

	for _, p := range pairs {
		cf, cl := splitCitation(p.cited)
		ff, fl := splitCitation(p.found)
		switch {
		case cl < 0:
			t.Errorf("%s: citation %q is not file:line", p.what, p.cited)
		case cf != ff:
			t.Errorf("%s cites %s, but the C source has it in %s", p.what, p.cited, p.found)
		case cl-fl > maxCitationDrift || fl-cl > maxCitationDrift:
			t.Errorf("%s cites %s, %d lines from where the C source has it (%s); update the citation", p.what, p.cited, abs(cl-fl), p.found)
		}
	}
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// commentCitations are lines of mhVTL that comments of this module cite
// (packages personality, ident and validate), with text the cited line
// holds at upstream master 2c40a93, the commit CI checks against. The
// comments themselves may name the older commit they were written against.
// TestCommentCitations fails when the text
// moves more than maxCitationDrift lines away, and logs any smaller move.
var commentCitations = []struct{ cite, text string }{
	{"usr/vtllib.c:2482", "void update_vpd_83("},
	{"usr/vtllib.c:2508", "NAA IEEE registered identifier (faked)"},
	{"usr/vtllib.c:2541", "d[num + 4] &= 0x0f;"},
	{"usr/vtllib.c:2433", "void ibm_lto_serial_pad("},
	{"usr/vtllib.c:1715", "void find_media_home_directory("},
	{"usr/vtllib.c:1765", `" Home directory: %s"`},
	{"usr/vtllib.c:1192", "void conf_clamp_string("},
	{"usr/cmd/make_vtl_media.in:120", "regex='[A-Z0-9]{6,8}([SLXTJDPM])"},
	{"usr/cmd/make_vtl_media.in:77", "set_media_type()"},
	{"usr/cmd/make_vtl_media.in:58", "library_home()"},
	{"usr/cmd/make_vtl_media.in:369", "awk '/^Slot/ {print $3}'"},
	{"usr/cmd/vtllibrary.c:808", `" Library ID: %ld Slot: %d"`},
	{"usr/cmd/vtllibrary.c:996", "smc_p->num_drives++;"},
	{"usr/cmd/vtllibrary.c:1196", "Linked list data needs to be built in slot order"},
	{"usr/cmd/vtllibrary.c:346", "if (strlen(barcode) > MAX_BARCODE_LEN)"},
	{"usr/cmd/vtltape.c:1598", "if (!lu_ssc.pm->set_WORM)"},
	{"usr/cmd/vtltape.c:2744", "if ((my_id < 0) || (my_id >= MAXPRIOR))"},
	{"usr/cmd/vtllibrary.c:1808", "if ((my_id < 0) || (my_id >= MAXPRIOR))"},
	{"kernel/mhvtl.c:126", "#define DEF_MAX_LUNS 32"},
	{"kernel/mhvtl.c:630", "if (SCpnt->device->lun >= mhvtl_max_luns)"},
	{"include/utils/q.h:51", "#define MAXPRIOR 1024"},
	// conffile.valueProblem (mhvtl-control#80).
	{"usr/cmd/vtltape.c:2457", `v = conf_value(b, "Backoff");`},
	{"usr/cmd/vtltape.c:2464", `v = conf_value(b, "Compression type");`},
	{"usr/cmd/vtltape.c:2477", `v = conf_value(b, "Encryption");`},
	{"usr/cmd/vtltape.c:2556", "if ((backoff < 10) || (backoff > 10000))"},
	{"usr/cmd/vtllibrary.c:1469", `v = conf_value(b, "Backoff");`},
	{"include/vtllib.h:101", "#define DEFLT_BACKOFF_VALUE 400"},
	// MAM attributes: media.Attributes, scsi.WriteAttributeParams,
	// drivestats.WriteAttributes (mhvtl-control#82).
	{"usr/vtllib.c:179", "void init_mam(struct MAM *mamp)"},
	{"usr/vtllib.c:1952", "put_unaligned_be32(2048, &mamp->media_info.bits_per_mm);"},
	{"include/vtllib.h:190", "#define MAM_COHERENCY_LEN 0x46"},
	{"include/vtllib.h:205", "#define MAM_VENDOR_ATTR_FIRST"},
	{"usr/vtlcart.c:917", "len  = attr->length + 1;"},
	{"usr/ssc.c:1423", "uint8_t ssc_write_attributes(struct scsi_cmd *cmd)"},
	{"usr/ssc.c:1433", "sam_not_ready(E_MEDIUM_NOT_PRESENT, sam_stat);"},
	{"usr/ssc.c:1463", "rewriteMAM(sam_stat);"},
	{"usr/cmd/vtltape.c:442", "static void *mam_attr_value("},
	{"usr/vtllib.c:2317", "put_unaligned_be64(native, &mamp->max_capacity);"},
	{"usr/cmd/vtltape.c:1381", "put_unaligned_be64(bw, &mam.WrittenInMediumLife);"},
	{"usr/cmd/mktape.c:207", "mam.MediumTypeInformation = 20;"},
	{"usr/cmd/vtltape.c:534", "attrib	  = get_unaligned_be16(&cdb[8]);"},
	{"usr/ssc.c:1573", "uint8_t ssc_read_attributes(struct scsi_cmd *cmd)"},
	{"usr/cmd/vtltape.c:607", "int resp_write_attribute(struct scsi_cmd *cmd)"},
	{"usr/cmd/vtltape.c:657", "(buf[byte_index] == 0x80)) {"},
	{"usr/cmd/vtltape.c:677", "if (len > attribute_length)"},
	{"usr/cmd/mktape.c:235", "sprintf((char *)mam.MediumSerialNumber, \"%s_%d\", pcl, (int)gettime());"},
	{"usr/vtlcart_raw.c:1087", "snprintf((char *)mam.MediumSerialNumber, sizeof(mam.MediumSerialNumber),"},
	{"usr/ssc.c:2068", "and mhVTL keeps no per-I_T-nexus unit attention"},
	{"usr/cmd/vtltape.c:1977", "The library's unload is never prevented"},
	{"usr/cmd/vtltape.c:1355", "load_count = get_unaligned_be64(&mam.LoadCount);"},
	{"usr/cmd/vtltape.c:1388", "rewriteMAM(sam_stat);"},
	{"usr/cmd/vtltape.c:1399", "static int ua_exempt(const uint8_t *cdb) {"},
	{"usr/cmd/vtltape.c:1476", "if (lu_ssc.pending_ua && !ua_exempt(cdb)) {"},
}

func TestCommentCitations(t *testing.T) {
	root := mhvtlRepo(t)
	// The comments describe mhVTL from 993b193 on (per-library media
	// homes, markh794/mhvtl#275 and #276); an older checkout cannot match.
	if mk := readC(t, root, "usr/cmd/make_vtl_media.in"); !strings.Contains(strings.Join(mk.lines, "\n"), "library_home()") {
		t.Skipf("%s predates upstream 993b193 (no library_home in make_vtl_media.in); the comment citations describe 993b193 or later", root)
	}
	for _, c := range commentCitations {
		file, line := splitCitation(c.cite)
		f := readC(t, root, file)
		found := -1
		for i, l := range f.lines {
			if strings.Contains(l, c.text) && (found < 0 || abs(i+1-line) < abs(found-line)) {
				found = i + 1
			}
		}
		switch {
		case found < 0:
			t.Errorf("%s: %q not found in %s", c.cite, c.text, file)
		case abs(found-line) > maxCitationDrift:
			t.Errorf("%s: %q is now at %s; update the comments citing it", c.cite, c.text, f.at(found))
		default:
			logDrift(t, c.cite, f.at(found))
		}
	}
}

var (
	vpd80CallRe = regexp.MustCompile(`\b(update_\w+_vpd_80\([^)]*\))`)
	cCommentRe  = regexp.MustCompile(`(?s)/\*.*?\*/|//[^\n]*`)
)

// cFunc returns the definition of C function fn in f, from its signature to
// its closing brace, with comments dropped and white space collapsed to
// one blank, or "" when f has none.
func cFunc(f cfile, fn string) string {
	def := regexp.MustCompile(`^(static )?[\w ]+?\*?\b` + regexp.QuoteMeta(fn) + `\(`)
	for i, l := range f.lines {
		if !def.MatchString(l) {
			continue
		}
		for j := i + 1; j < len(f.lines); j++ {
			if strings.HasPrefix(f.lines[j], "}") {
				return normC(strings.Join(f.lines[i:j+1], "\n"))
			}
		}
	}
	return ""
}

func normC(s string) string {
	return strings.Join(strings.Fields(cCommentRe.ReplaceAllString(s, "")), " ")
}

// unitSerialBuilders are the page 80h builders UnitSerialPage mirrors, as
// cFunc returns them at 852b78a: any change to one, even a statement
// added, fails TestCrossCheckUnitSerial until UnitSerialPage is checked
// against it and the copy here updated.
var unitSerialBuilders = map[string]string{
	"update_ibm_3584_vpd_80": `static void update_ibm_3584_vpd_80(struct lu_phy_attr *lu) { struct vpd **lu_vpd; struct smc_priv *smc_p; uint8_t *d; int pg; lu_vpd = lu->lu_vpd; smc_p = lu->lu_private; pg = PCODE_OFFSET(0x80); if (lu_vpd[pg]) dealloc_vpd(lu_vpd[pg]); lu_vpd[pg] = alloc_vpd(0x16); if (!lu_vpd[pg]) { MHVTL_ERR("Could not malloc(0x16) bytes, line %d", __LINE__); return; } d = lu_vpd[pg]->data; snprintf((char *)&d[0], 11, "%-10.10s", lu->lu_serial_no); snprintf((char *)&d[12], 5, "%04x", smc_p->pm->start_storage); }`,
	"update_ibm_3100_vpd_80": `static void update_ibm_3100_vpd_80(struct lu_phy_attr *lu) { struct vpd **lu_vpd = lu->lu_vpd; uint8_t *d; int pg; pg = PCODE_OFFSET(0x80); if (lu_vpd[pg]) dealloc_vpd(lu_vpd[pg]); lu_vpd[pg] = alloc_vpd(0x10); if (!lu_vpd[pg]) { MHVTL_ERR("Could not malloc(0x10) bytes, line %d", __LINE__); return; } d = lu_vpd[pg]->data; snprintf((char *)&d[0], 13, "%-12.12s", lu->lu_serial_no); memcpy(&d[12], "_LL0", 4); }`,
	"update_eml_vpd_80":      `static void update_eml_vpd_80(struct lu_phy_attr *lu) { struct vpd **lu_vpd = lu->lu_vpd; uint8_t *d; int pg; pg = PCODE_OFFSET(0x80); if (lu_vpd[pg]) dealloc_vpd(lu_vpd[pg]); lu_vpd[pg] = alloc_vpd(0x12); if (lu_vpd[pg]) { d = lu_vpd[pg]->data; snprintf((char *)&d[0], 11, "%-10.10s", lu->lu_serial_no); } else { MHVTL_ERR("Could not malloc(0x12) bytes, line %d", __LINE__); } }`,
	"update_scalar_vpd_80":   `static void update_scalar_vpd_80(struct lu_phy_attr *lu) { struct vpd **lu_vpd = &lu->lu_vpd[PCODE_OFFSET(0x80)]; char serial[VPD_80_LEN + 1]; if (*lu_vpd) { dealloc_vpd(*lu_vpd); *lu_vpd = NULL; } *lu_vpd = alloc_vpd(VPD_80_LEN); if (!*lu_vpd) { MHVTL_ERR("Could not malloc(%d) bytes, line %d", VPD_80_LEN, __LINE__); return; } snprintf(serial, sizeof(serial), "%-8.8s%-16.16s", lu->vendor_id, lu->lu_serial_no); memcpy((*lu_vpd)->data, serial, VPD_80_LEN); }`,
	"update_stk_l_vpd_80":    `static void update_stk_l_vpd_80(struct lu_phy_attr *lu, uint8_t sn_len) { struct vpd **lu_vpd; lu_vpd = &lu->lu_vpd[PCODE_OFFSET(0x80)]; if (*lu_vpd) { dealloc_vpd(*lu_vpd); *lu_vpd = NULL; } *lu_vpd = alloc_vpd(sn_len); if (*lu_vpd) { memset((*lu_vpd)->data, ' ', sn_len); memcpy((*lu_vpd)->data, lu->lu_serial_no, strnlen(lu->lu_serial_no, sn_len)); } else { MHVTL_ERR("Could not malloc(%u) bytes, line %d", sn_len, __LINE__); } }`,
	// vtllib.c, shared by vtllibrary's own page and vtltape's.
	"update_vpd_80":      `void update_vpd_80(struct lu_phy_attr *lu, void *p) { struct vpd *vpd_pg = lu->lu_vpd[PCODE_OFFSET(0x80)]; assert(vpd_pg); memcpy(vpd_pg->data, p, strlen((const char *)p)); }`,
	"ibm_lto_serial_pad": `void ibm_lto_serial_pad(const char *vendor, const char *product, char *sn, size_t size) { size_t len = strlen(sn); size_t vlen; vlen = strlen(vendor); while (vlen && vendor[vlen - 1] == ' ') vlen--; if (vlen != 3 || strncmp(vendor, "IBM", 3)) return; if (strncmp(product, "ULT3580-", 8) && strncmp(product, "ULTRIUM-", 8)) return; while (len && sn[len - 1] == ' ') len--; if (!len || len >= 10 || size < 11) return; memmove(&sn[10 - len], sn, len); memset(sn, '0', 10 - len); sn[10] = '\0'; }`,
}

// serialFacts are the statements of vtllibrary, vtltape and the headers
// that UnitSerialPage and DriveUnitSerialPage mirror, inside functions too
// long to keep whole; normalized as cFunc normalizes.
var serialFacts = map[string][]string{
	"usr/cmd/vtllibrary.c": {
		`conf_clamp_string(v, SCSI_SN_LEN, linecount); snprintf(lu->lu_serial_no, SCSI_SN_LEN, "%-14s", v);`,
		`conf_clamp_string(v, VENDOR_ID_LEN, linecount); snprintf(lu->vendor_id, VENDOR_ID_LEN + 1, "%-8s", v);`,
		`lu_vpd[PCODE_OFFSET(0x80)] = alloc_vpd(strlen(lu->lu_serial_no)); update_vpd_80(lu, lu->lu_serial_no);`,
	},
	"usr/cmd/vtltape.c": {
		`conf_clamp_string(v, MAX_DRIVE_SN_LEN, linecount); snprintf(lu->lu_serial_no, sizeof(lu->lu_serial_no), "%-10s", v);`,
		`snprintf(lu->vendor_id, VENDOR_ID_LEN + 1, "%-8s", v);`,
		`snprintf(lu->product_id, PRODUCT_ID_LEN + 1, "%-16s", v);`,
		`ibm_lto_serial_pad(lu->vendor_id, lu->product_id, lu->lu_serial_no, sizeof(lu->lu_serial_no)); lu_vpd[PCODE_OFFSET(0x80)] = alloc_vpd(strlen(lu->lu_serial_no)); update_vpd_80(lu, lu->lu_serial_no);`,
	},
	"include/vtllib.h": {
		fmt.Sprintf("#define SCSI_SN_LEN %d", scsiSNLen),
		fmt.Sprintf("#define MAX_DRIVE_SN_LEN %d", maxDriveSNLen),
		"char lu_serial_no[MAX_DRIVE_SN_LEN + 1];",
	},
	"include/common/vtl_common.h": {
		fmt.Sprintf("#define VENDOR_ID_LEN %d", vendorIDLen),
		"#define PRODUCT_ID_LEN 16",
	},
	"usr/pm/scalar_pm.c": {"#define VPD_80_LEN 24"},
}

// TestCrossCheckUnitSerial checks Models[].UnitSerialCall against the page
// 80h builder each init function calls, every builder (and the shared
// helpers) whole against unitSerialBuilders, the statements of
// serialFacts, and that no drive personality writes page 80h.
func TestCrossCheckUnitSerial(t *testing.T) {
	root := mhvtlRepo(t)
	files := pmFiles(t, root)
	for file, facts := range serialFacts {
		text := normC(strings.Join(readC(t, root, file).lines, "\n"))
		for _, s := range facts {
			if !strings.Contains(text, s) {
				t.Errorf("%s no longer has %s", file, s)
			}
		}
	}
	vtllib := readC(t, root, "usr/vtllib.c")
	for _, fn := range []string{"update_vpd_80", "ibm_lto_serial_pad"} {
		if got := cFunc(vtllib, fn); got != unitSerialBuilders[fn] {
			t.Errorf("usr/vtllib.c: %s changed:\n got %s\nwant %s", fn, got, unitSerialBuilders[fn])
		}
	}
	changers := map[string]bool{}
	for fn, m := range Models {
		f, first, last := findInit(t, files, fn)
		changers[f.rel] = true
		var calls []string
		for n := first; n <= last; n++ {
			for _, c := range vpd80CallRe.FindAllStringSubmatch(f.lines[n-1], -1) {
				calls = append(calls, c[1])
			}
		}
		got := ""
		if len(calls) > 0 {
			got = calls[len(calls)-1]
		}
		if got != m.UnitSerialCall {
			t.Errorf("%s: %s calls %q; Models[%q].UnitSerialCall = %q", f.at(first-1), fn, calls, fn, m.UnitSerialCall)
			continue
		}
		if got == "" {
			continue
		}
		name := got[:strings.Index(got, "(")]
		want, ok := unitSerialBuilders[name]
		if !ok {
			t.Errorf("%s: no copy of %s", fn, name)
			continue
		}
		if body := cFunc(f, name); body != want {
			t.Errorf("%s: %s changed:\n got %s\nwant %s", f.rel, name, body, want)
		}
	}
	for _, f := range files {
		if changers[f.rel] {
			continue
		}
		if text := strings.Join(f.lines, "\n"); strings.Contains(text, "PCODE_OFFSET(0x80)") || strings.Contains(text, "vpd_80(") {
			t.Errorf("%s, a drive personality, writes VPD page 80h", f.rel)
		}
	}
}
