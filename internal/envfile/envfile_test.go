package envfile

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	src := "\xef\xbb\xbfA=1\n" +
		"export B = two words # note\n" +
		"C='single # kept'\n" +
		"D=\"line\\nnext\"\n" +
		"E=\"multi\r\nline\"\r\n" +
		"bad line\n" +
		"F: colon\n" +
		"A=last\n" +
		"<<<<<<< HEAD\n" +
		"G=`back`\n"
	f := Parse([]byte(src))
	type got struct {
		key, value string
		line, end  int
	}
	var all []got
	for _, a := range f.Assignments() {
		all = append(all, got{a.Key, string(a.Value), a.Line, a.End})
	}
	want := []got{
		{"A", "1", 1, 1},
		{"B", "two words", 2, 2},
		{"C", "single # kept", 3, 3},
		{"D", "line\nnext", 4, 4},
		{"E", "multi\nline", 5, 6},
		{"A", "last", 9, 9},
		{"G", "back", 11, 11},
	}
	if !slices.Equal(all, want) {
		t.Fatalf("assignments = %+v", all)
	}
	wantProblems := []Problem{{1, ByteOrderMark}, {7, NotAssignment}, {8, NotAssignment}, {10, ConflictMarker}}
	if !slices.Equal(f.Problems(), wantProblems) {
		t.Fatalf("problems = %+v", f.Problems())
	}
	if a, _ := f.Lookup("A"); string(a.Value) != "last" {
		t.Fatal("Lookup did not give the last assignment")
	}
	if !errors.Is(f.Editable(), ErrNotEditable) {
		t.Fatal("a file with conflict markers is editable")
	}
}

// No line of a key pasted without quotes, nor after a quote that never
// closes or that loaders close on different lines, gives a key name.
func TestParseHidesKeyMaterial(t *testing.T) {
	for _, src := range []string{
		"KEY=-----BEGIN PRIVATE KEY-----\nAbCd12==\nEfGh=34\n-----END PRIVATE KEY-----\nNEXT=1\n",
		"-----BEGIN PRIVATE KEY-----\nAbCd12==\n\n-----END PRIVATE KEY-----\nNEXT=1\n",
		"KEY=\"open\nAbCd12==\n",
		"KEY='a\\'\nPART=b'\nNEXT=1\n",
		// Keys only some loaders read, whose values span lines.
		"1KEY=\"a\nPART=b\"\nNEXT=1\n",
		"'KEY'=\"a\nPART=b\"\nNEXT=1\n",
		"KEY: \"a\nPART=b\"\nNEXT=1\n",
	} {
		for _, a := range Parse([]byte(src)).Assignments() {
			if a.Key != "KEY" && a.Key != "NEXT" {
				t.Fatalf("%q gives the key name %q", src, a.Key)
			}
		}
	}
}

func TestReadings(t *testing.T) {
	for _, tc := range []struct {
		src, value string
		alternates []string
	}{
		{"K=a#b", "a#b", []string{"a"}},
		{"K= #x", "", []string{"#x"}},
		{`K='a\'b'`, `a\`, []string{`a\'b`, `a'b`}},
		{`K="a\tb"`, `a\tb`, []string{"a\tb"}},
		{`K="a\"b"`, `a"b`, []string{`a\"b`, `a\`}},
		{`K='a\\b'`, `a\\b`, []string{`a\b`}},
		{`K="a\$b"`, "a$b", []string{`a\$b`}},
		{"K=`a`", "a", []string{"`a`"}},
	} {
		a, ok := Parse([]byte(tc.src)).Lookup("K")
		if !ok {
			t.Fatalf("%s: no assignment", tc.src)
		}
		var alternates []string
		for _, r := range a.Alternates {
			alternates = append(alternates, string(r))
		}
		if string(a.Value) != tc.value || !slices.Equal(alternates, tc.alternates) {
			t.Fatalf("%s: value %q, alternates %q", tc.src, a.Value, alternates)
		}
	}
}

func TestSet(t *testing.T) {
	for _, tc := range []struct {
		name, src, value, want string
		action                 Action
		line                   int
		others                 []int
	}{
		{"keeps the line's shape", "  export K = old # note\n", "new", "  export K = new # note\n", Replaced, 1, nil},
		{"keeps the comment after an empty value", "K= #note\n", "v", "K= v #note\n", Replaced, 1, nil},
		{"changes the last of repeated keys", "K=1\nK=2\n", "3", "K=1\nK=3\n", Replaced, 2, []int{1}},
		{"appends with the file's line ending", "A=1\r\nB=2", "x y", "A=1\r\nB=2\r\nK='x y'\r\n", Added, 3, nil},
		{"appends export when every line has it", "export A=1\n", "v", "export A=1\nexport K=v\n", Added, 2, nil},
		{"creates", "", "v", "K=v\n", Added, 1, nil},
		{"leaves an equal value", "K='a b'\n", "a b", "K='a b'\n", Unchanged, 1, nil},
		{"rewrites an ambiguous equal value", "K=a#b\n", "a#b", "K='a#b'\n", Replaced, 1, nil},
		{"leaves a value it cannot write unambiguously", "K=\"a'b\\\"c\"\n", "a'b\"c", "K=\"a'b\\\"c\"\n", Unchanged, 1, nil},
		{"replaces what any loader reads", "K='a\\'b c' # n\n", "new", "K=new # n\n", Replaced, 1, nil},
		{"keeps a comment right after the quote", "K='old'#n\n", "new", "K=new #n\n", Replaced, 1, nil},
		{"replaces a key pasted without quotes", "K=-----BEGIN KEY-----\nAbCd12==\n-----END KEY-----\nN=1\n", "new", "K=new\nN=1\n", Replaced, 1, nil},
	} {
		out, change, err := Parse([]byte(tc.src)).Set("K", []byte(tc.value))
		if err != nil || string(out) != tc.want || change.Action != tc.action || change.Line != tc.line || !slices.Equal(change.Others, tc.others) {
			t.Fatalf("%s: %q %+v %v", tc.name, out, change, err)
		}
	}
	if _, _, err := Parse([]byte("K=\"open\n")).Set("K", []byte("v")); !errors.Is(err, ErrNotEditable) {
		t.Fatal("an unterminated quote is editable")
	}
	if _, _, err := Parse(nil).Set("K", []byte("a\x00b")); !errors.Is(err, ErrNUL) {
		t.Fatal("a NUL byte was written")
	}
}

func TestUnset(t *testing.T) {
	out, _, err := Parse([]byte("A=-----BEGIN KEY-----\nAbCd12==\n-----END KEY-----\nB=2\n")).Unset("A")
	if err != nil || string(out) != "B=2\n" {
		t.Fatalf("unset of a key pasted without quotes: %q %v", out, err)
	}
	out, changes, err := Parse([]byte("A=1\n# c\nB=2\nA=3\n")).Unset("A", "Z")
	want := []Change{{Key: "A", Action: Removed, Line: 4}, {Key: "Z", Action: Unchanged}}
	if err != nil || string(out) != "# c\nB=2\n" || !slices.EqualFunc(changes, want, func(a, b Change) bool { return a.Key == b.Key && a.Action == b.Action && a.Line == b.Line }) {
		t.Fatalf("%q %+v %v", out, changes, err)
	}
}

func TestSplit(t *testing.T) {
	for _, tc := range []struct{ src, want, from string }{
		{"A=1\nC=fooB=bar\n", "A=1\nC=foo\nB=bar\n", "C"},
		{"C=\"q\"B=bar", "C=\"q\"\nB=bar", "C"},
		{"C=x\r\nD=yB=z\r\n", "C=x\r\nD=y\r\nB=z\r\n", "D"},
	} {
		out, change, err := Parse([]byte(tc.src)).Split("B")
		if err != nil || string(out) != tc.want || change.From != tc.from || change.Action != Split {
			t.Fatalf("%q: %q %+v %v", tc.src, out, change, err)
		}
	}
	if _, _, err := Parse([]byte("B=1\nC=\"B=2\"\n")).Split("B"); !errors.Is(err, ErrNoKey) {
		t.Fatalf("found a glued key in a quoted value: %v", err)
	}
	if _, _, err := Parse([]byte("C=xB=1\nD=yB=2\n")).Split("B"); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("split one of two places: %v", err)
	}
}

func TestOrigin(t *testing.T) {
	for _, tc := range []struct{ src, want string }{
		{"K=postgres://user:pw@db.example.test:5432/app", "postgres://db.example.test:5432"},
		{"K=https://api.example.test # prod", "https://api.example.test"},
		{"K=http://[::1]:8080/", "http://[::1]:8080"},
		{"K=postgres://user:12/34@db.example.test/app", ""},
		{"K=https://tokenpart/rest@api.example.test/v1", ""},
		{"K=https://host:99999", ""},
		{"K=https://host:-1", ""},
		{"K=https://ho_st", ""},
		{"K=https://[deadbeef]/", ""},
		{"K=https://[fe80::1%25en0]/", ""},
		{"K=jdbc:postgresql://db:5432/app", ""},
		{"K=not a url", ""},
		// Loaders that cut at any # read another host.
		{"K=https://a.example.test#b", "https://a.example.test"},
		{"K=\"https://a.example.test\\$x\"", ""},
	} {
		a, _ := Parse([]byte(tc.src)).Lookup("K")
		got, ok := Origin(a)
		if got != tc.want || ok != (tc.want != "") {
			t.Fatalf("%s: %q %v", tc.src, got, ok)
		}
	}
}

func TestMasks(t *testing.T) {
	src := "SHORT=1234567\n" +
		"LONG=12345678\n" +
		"ORIGIN=https://api.example.test/\n" +
		"DSN=postgres://user:p%40ss-word@db.example.test/app\n" +
		"CUT=abcdefgh#ijklmnop\n"
	masks := Masks(Parse([]byte(src)))
	has := func(s string) bool { return slices.ContainsFunc(masks, func(m []byte) bool { return string(m) == s }) }
	for _, s := range []string{"12345678", "postgres://user:p%40ss-word@db.example.test/app", "p%40ss-word", "p@ss-word", "abcdefgh#ijklmnop", "abcdefgh"} {
		if !has(s) {
			t.Fatalf("%q is not masked", s)
		}
	}
	for _, s := range []string{"1234567", "https://api.example.test/"} {
		if has(s) {
			t.Fatalf("%q is masked", s)
		}
	}
}

// Masks cover what any loader reads: python-dotenv's escapes, keys, and #,
// a value Node ends at a quote that a backslash precedes and the lines it
// then reads, motdotla/dotenv's colon, a quote that never closes, and the
// lines within a value or a key pasted without quotes, which a loader that
// does not read the value across lines reads as assignments.
func TestMasksFollowEveryLoader(t *testing.T) {
	src := "TAB=\"synthetic\\tvalue\"\n" +
		"'QUOTED'=quoted-key-value\n" +
		"COLON: colon-separated-value\n" +
		"PY='py\\'\ncontinued-value'\n" +
		"NODE=\"ab\\\"\nNODE_READS=node-reads-this\n\"\n" +
		"NODE_N=\"line\\nnext\\rrest\"\n" +
		"HASH= #hash-start-value\n" +
		"1COLON: digit-colon-value\n" +
		"BACKTICK=`first\nIN_BACKTICK=backtick-inner-value\n`\n" +
		"'SQ'=\"a\nIN_SQ=quoted-key-inner-value\n\"\n" +
		"PEM=-----BEGIN KEY-----\nIN_PEM=pem-inner-value\n-----END KEY-----\n" +
		"OPEN='unterminated-value\n" +
		"AFTER=after-the-quote\n"
	masks := Masks(Parse([]byte(src)))
	for _, s := range []string{"synthetic\tvalue", "quoted-key-value", "colon-separated-value", "py'\ncontinued-value", "node-reads-this", "line\nnext\\rrest",
		"#hash-start-value", "digit-colon-value", "backtick-inner-value", "quoted-key-inner-value", "pem-inner-value", "unterminated-value", "'unterminated-value", "after-the-quote"} {
		if !slices.ContainsFunc(masks, func(m []byte) bool { return string(m) == s }) {
			t.Errorf("%q is not masked", s)
		}
	}
}

func TestDiff(t *testing.T) {
	from := Parse([]byte("A=1\nB=2\nC=3\n# c\n"))
	to := Parse([]byte("A=1\nB=changed\nD=4\n# c\n"))
	c := Diff(from, to)
	var got []string
	for _, k := range c.Keys {
		got = append(got, k.Key+" "+k.Change)
	}
	if !slices.Equal(got, []string{"B changed", "D added", "C removed"}) || c.OtherLinesDiffer {
		t.Fatalf("%v %v", got, c.OtherLinesDiffer)
	}
	if !Diff(Parse([]byte("A=1\n")), Parse([]byte("A='1'\n"))).OtherLinesDiffer {
		t.Fatal("a rewritten value is not reported")
	}
}

func TestMerge(t *testing.T) {
	base := Parse([]byte("# shared\nA=1\nB=1\nC=1\nD=1\n"))
	ours := Parse([]byte("# shared\nA=2\nB=1\nC=ours\nD=1\nO=new\n"))
	theirs := Parse([]byte("# shared\nA=1\nB='3'\nC=theirs\nN=added\n"))

	_, report, err := Merge(base, ours, theirs, nil)
	if !errors.Is(err, ErrUnresolved) || !slices.Equal(report.Unresolved, []string{"C"}) {
		t.Fatalf("%+v %v", report, err)
	}
	out, report, err := Merge(base, ours, theirs, map[string]Side{"C": Theirs})
	want := "# shared\nA=2\nB='3'\nC=theirs\nN=added\nO=new\n"
	if err != nil || string(out) != want {
		t.Fatalf("%q %v", out, err)
	}
	var from []string
	for _, k := range report.Keys {
		from = append(from, k.Key+strings.Repeat("!", btoi(k.Taken))+string(rune('0'+k.From)))
	}
	if !slices.Equal(from, []string{"A2", "B3", "C!3", "N3", "D3", "O2"}) || report.CommentsIgnored {
		t.Fatalf("%v %+v", from, report)
	}

	// Without a common ancestor, a key both added differently conflicts.
	if _, report, err := Merge(Parse(nil), Parse([]byte("K=1\n")), Parse([]byte("K=2\n# note\n")), nil); !errors.Is(err, ErrUnresolved) || report.Unresolved[0] != "K" {
		t.Fatalf("%+v %v", report, err)
	}
	_, report, err = Merge(Parse([]byte("A=1\nB=1\n")), Parse([]byte("A=1\nB=2\n")), Parse([]byte("A=1 # note\nB=1\n")), nil)
	if err != nil || !report.CommentsIgnored {
		t.Fatalf("a comment stage 3 added after a value is not reported: %+v %v", report, err)
	}
	_, report, err = Merge(Parse([]byte("A=1\n")), Parse([]byte("A=2\n")), Parse([]byte("A=3\n")), map[string]Side{"A": Ours})
	if err != nil || report.CommentsIgnored {
		t.Fatalf("a value taken from stage 2 is reported as a comment: %+v %v", report, err)
	}
	out, report, err = Merge(Parse(nil), Parse([]byte("K=1")), Parse([]byte("# note\nK=1\nN=2")), nil)
	if err != nil || !bytes.Equal(out, []byte("K=1\nN=2\n")) || !report.CommentsIgnored {
		t.Fatalf("%q %+v %v", out, report, err)
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// An edit never takes lines that only look like part of a value.
func TestEditsKeepOtherLines(t *testing.T) {
	commented := Parse([]byte("K= # paste the -----BEGIN key here\nNEXT=1\n"))
	if _, ok := commented.Lookup("NEXT"); !ok {
		t.Fatal("a comment that names a PEM block hid the next line")
	}
	if out, _, err := commented.Set("K", []byte("v")); err != nil || !bytes.HasSuffix(out, []byte("\nNEXT=1\n")) {
		t.Fatalf("set after a comment that names a PEM block: %v", err)
	}
	if out, _, err := commented.Unset("K"); err != nil || string(out) != "NEXT=1\n" {
		t.Fatalf("unset after a comment that names a PEM block: %v", err)
	}
	unended := Parse([]byte("K=-----BEGIN KEY-----\nbody\nNEXT=1\n"))
	if len(unended.Assignments()) != 1 {
		t.Fatal("a line after a PEM block without an END line was read as an assignment")
	}
	if out, _, err := unended.Set("K", []byte("v")); err != nil || string(out) != "K=v\nbody\nNEXT=1\n" {
		t.Fatalf("set of a PEM block without an END line: %v", err)
	}
	conflicted := Parse([]byte("K=\"a\n<<<<<<< HEAD\nb\n=======\nc\n>>>>>>> side\n\"\n"))
	if !errors.Is(conflicted.Editable(), ErrNotEditable) {
		t.Fatal("conflict markers inside a quoted value")
	}
}

// A result whose quotes close differently than its stages' fails, and
// writes nothing.
func TestMergeChecksItsResult(t *testing.T) {
	base := Parse([]byte("A=1\nZ=1\n"))
	ours := Parse([]byte("A=1\nB=\"x\"\nZ=1\n"))
	theirs := Parse([]byte("A=\"v\\\\\"\n"))
	for _, f := range []*File{base, ours, theirs} {
		if f.Editable() != nil {
			t.Fatal("a stage is not editable")
		}
	}
	if out, _, err := Merge(base, ours, theirs, nil); !errors.Is(err, ErrNotEditable) || out != nil {
		t.Fatalf("%v", err)
	}
	// The same, from the last key taken.
	theirs = Parse([]byte("A=\"v\\\\\"\nZ=1\n"))
	if out, _, err := Merge(base, ours, theirs, nil); !errors.Is(err, ErrNotEditable) || out != nil {
		t.Fatalf("the last key: %v", err)
	}
}
