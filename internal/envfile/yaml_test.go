package envfile

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

const deployment = `# Development
app:
  env:
    APP_ENV: development
    APP_DEBUG: true
    SESSION_LIFETIME: 120

    # Vendor A
    VENDOR_A_CLIENT_ID: 'abc'   # public
    VENDOR_A_CLIENT_SECRET: "synthetic"
    VENDOR_A_REDIRECT_URI: https://relay.example.test/callback

    VENDOR_B_CLIENT_ID: ''
    VENDOR_B_NOTE:   # none yet
    # the end
`

func yamlFacts(src string) string {
	var out strings.Builder
	f := parseYAML([]byte(src))
	for _, a := range f.Assignments() {
		state := "set"
		switch {
		case a.Holds != "":
			state = a.Holds
		case len(a.Value) == 0:
			state = "empty"
		}
		fmt.Fprintf(&out, "%s %d-%d %s\n", a.Key, a.Line, a.End, state)
	}
	for _, p := range f.Problems() {
		fmt.Fprintf(&out, "%d %s\n", p.Line, p.Kind)
	}
	return out.String()
}

func TestParseYAML(t *testing.T) {
	for name, test := range map[string]struct{ src, want string }{
		"values of other shapes": {"A: |\n  KEY: text\n  # text\n\n# note\nB:\n- one\n- two\nC: {D: 1, E: {}}\nF: &x 1\nG: *x\nH: ~\n<<: {}\n1: 2\n",
			"A 1-3 set\nB 6-8 list\nC.D 9-9 set\nC.E 9-9 map\nF 10-10 set\nG 11-11 set\nH 12-12 empty\n<< 13-13 map\n1 14-14 set\n"},
		"a key twice":         {"a:\n  B: 1\n  B: 2\n", "a.B 2-2 set\na.B 3-3 set\n3 invalid_yaml\n"},
		"a value in an error": {"A: 1\nB: !!int \"line 77: x\"\n", "A 1-1 set\nB 2-2 empty\n1 invalid_yaml\n"},
		"SOPS":                {"A: ENC[x]\nsops:\n  mac: ENC[y]\n", "A 1-1 set\n2 encrypted_yaml\n"},
		"nothing":             {"# only a comment\n", ""},
		"two documents":       {"A: 1\n---\nB: 2\n", "2 unsupported_yaml\n"},
		"a list at the top":   {"- A\n", "1 unsupported_yaml\n"},
		"conflict markers":    {"A: 1\n<<<<<<< HEAD\nB: 1\n=======\nB: 2\n>>>>>>> x\n", "2 conflict_marker\n"},
		"CRLF":                {"---\r\nA: 1\r\nB: 2\r\n", "A 2-2 set\nB 3-3 set\n"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := yamlFacts(test.src); got != test.want {
				t.Errorf("got\n%swant\n%s", got, test.want)
			}
		})
	}
}

func TestSetYAML(t *testing.T) {
	for _, test := range []struct{ key, value, old, new string }{
		{"app.env.VENDOR_A_CLIENT_ID", "it's", "'abc'   # public", "'it''s'   # public"},
		{"app.env.VENDOR_A_CLIENT_ID", "a\nb", "'abc'   # public", `"a\nb"   # public`},
		{"app.env.VENDOR_A_CLIENT_SECRET", `a"\`, `"synthetic"`, `"a\"\\"`},
		{"app.env.APP_DEBUG", "false", "DEBUG: true", "DEBUG: false"},
		{"app.env.APP_DEBUG", "yes", "DEBUG: true", `DEBUG: "yes"`},
		{"app.env.SESSION_LIFETIME", "240", ": 120", ": 240"},
		{"app.env.SESSION_LIFETIME", "1048576", ": 120", `: "1048576"`},
		{"app.env.APP_ENV", "", ": development", `: ""`},
		{"app.env.VENDOR_B_NOTE", "x", "NOTE:   #", "NOTE: x   #"},
		{"APP_ENV", "test", ": development", ": test"},
		{"SCOPES", "openid email", "none yet\n", "none yet\n    SCOPES: openid email\n"},
		{"app.env.OTHER", "true", "none yet\n", "none yet\n    OTHER: \"true\"\n"},
	} {
		want := strings.Replace(deployment, test.old, test.new, 1)
		out, change, err := parseYAML([]byte(deployment)).Set(test.key, []byte(test.value))
		if err != nil || string(out) != want {
			t.Errorf("%s=%q: %v\n%s", test.key, test.value, err, out)
		}
		if a, ok := parseYAML(out).Lookup(change.Key); !ok || a.Line != change.Line {
			t.Errorf("%s: line %d, change %+v", test.key, a.Line, change)
		}
	}
	for _, test := range []struct{ src, key, want string }{
		{"A: |\n  text\n  # text\n\nB: 1\n", "A", "A: x\n\nB: 1\n"},
		{"A: \"first\n  second\" # note\nB: 1\n", "A", "A: \"x\" # note\nB: 1\n"},
		{"A:\n  'long' # note\nB: 1\n", "A", "A:\n  'x' # note\nB: 1\n"},
		{"A: {B: 1, C: 2}\n", "A.C", "A: {B: 1, C: x}\n"},
		{"a: &x\n  B: 1\nc:\n  <<: *x\n  B: 2\n", "c.B", "a: &x\n  B: 1\nc:\n  <<: *x\n  B: x\n"},
		{"a:\n    B: 1\n# after\nc:\n    D: 2\n", "a.E", "a:\n    B: 1\n    E: x\n# after\nc:\n    D: 2\n"},
		{"A: 1\r\nB:\r\n- 2", "C", "A: 1\r\nB:\r\n- 2\r\nC: x\r\n"},
	} {
		if out, _, err := parseYAML([]byte(test.src)).Set(test.key, []byte("x")); err != nil || string(out) != test.want {
			t.Errorf("%q: %q %v", test.src, out, err)
		}
	}
}

func TestUnsetYAML(t *testing.T) {
	out, changes, err := parseYAML([]byte("a:\n  B: |\n    text\n    # text\n\n  # note\n  C:\n  - 1\n  D: 1\n")).Unset("a.B", "a.C", "a.E")
	if err != nil || string(out) != "a:\n\n  # note\n  D: 1\n" || changes[0].Action != Removed || changes[2].Action != Unchanged {
		t.Errorf("%q %+v %v", out, changes, err)
	}
}

func TestYAMLRefusals(t *testing.T) {
	const two = "app:\n  PORT: 1\nworker:\n  PORT: 2\n"
	for _, test := range []struct{ src, key, want string }{
		{two, "PORT", "app.PORT, worker.PORT"},
		{two, "web.PORT", "first value of its mapping"},
		{"A:\n- 1\n", "A", "holds a list"},
		{"A: &x \"1\"\nB: *x\n", "A", "anchor"},
		{"a: &x\n  b:\n    C: 1\nd: *x\n", "a.b.C", "anchor"},
		{"a: &x\n  B: 1\nd: *x\n", "a.C", "anchor"},
		{"A: {B: 1}\n", "A.C", "braces"},
		{"A: 1\n<<<<<<< HEAD\n", "A", "mk env diff :2:"},
		{"A: 1\nA: 2\nB: 1\n", "B", "holds a key twice"},
		{"A: 1\nsops:\n  mac: x\n", "A", "SOPS"},
		{"A: 1\nB: *synthetic\n", "A", "not valid YAML"},
		{"A: 1\n---\nB: 1\n", "A", "(line 2)"},
	} {
		_, _, err := parseYAML([]byte(test.src)).Set(test.key, []byte("x"))
		var refused *Refused
		if !errors.As(err, &refused) || !strings.Contains(refused.Message+refused.Hint, test.want) || strings.Contains(refused.Message+refused.Hint, "synthetic") {
			t.Errorf("%q %s: %+v", test.src, test.key, err)
		}
	}
	if _, _, err := ParseNamed("values.json", []byte("{\n")).Set("A", []byte("1")); !errors.As(err, new(*Refused)) {
		t.Errorf("JSON took a key: %v", err)
	}
	for _, src := range []string{"a:\n  B: 1\nc: 1\n", "a: {B: 1, c: 2, B: 3}\nd: 1\n", "a:\n  B: &x 1\n  c: *x\n"} {
		if _, _, err := parseYAML([]byte(src)).Unset("a.B"); !errors.As(err, new(*Refused)) {
			t.Errorf("%q: unset a.B: %v", src, err)
		}
	}
}

func TestDiffYAML(t *testing.T) {
	diff := func(from, to string) string {
		c := Diff(parseYAML([]byte(from)), parseYAML([]byte(to)))
		var out []string
		for _, k := range c.Keys {
			out = append(out, k.Key+" "+k.Change)
		}
		return fmt.Sprint(strings.Join(out, ", "), c.OtherLinesDiffer)
	}
	for _, test := range []struct{ from, to, want string }{
		{"a:\n  B: x\n", "a:\n  B: 'x'\n", "true"},
		// A template takes 'false' for true.
		{"a:\n  B: false\n", "a:\n  B: 'false'\n", "a.B changedfalse"},
		{"a:\n  B:\n", "a:\n  B: ''\n", "a.B changedtrue"},
		{"A: [1, 2]\n", "A:\n  - 1\n  - 2\n", "true"},
		{"A: [1, 2]\n", "A: [1, 3]\n", "A changedfalse"},
		{"a: &x\n  B: 1\nc: *x\n", "a: &x\n  B: 2\nc: *x\n", "a.B changed, c changedfalse"},
		{"a: {B: 1}\n", "a: {B: 2, C: 3}\n", "a.B changed, a.C addedtrue"},
	} {
		if got := diff(test.from, test.to); got != test.want {
			t.Errorf("%q to %q: %s", test.from, test.to, got)
		}
	}
	if c := Diff(Parse([]byte("A=x\n")), parseYAML([]byte("A: x\n"))); len(c.Keys) > 0 {
		t.Errorf("the same text in both formats: %+v", c.Keys)
	}
}

func TestMasksYAML(t *testing.T) {
	masks := Masks(parseYAML([]byte("LONG_NAME: 'it''s-synthetic' # don't\n" +
		"FOLDED: >-\n  synthetic-one\n  synthetic-two\n" +
		"URL: >-\n  postgres://user:synthetic%40pw@db.example.test/app\n" +
		"LIST:\n  - synthetic-item\n  - TOKEN=synthetic-listed\n  - &x \"tab\\tsynthetic\"\n  - {B: 'it''s-nested'}\n" +
		"BINARY: !!binary c3ludGhldGljLWJ5dGVz\n" +
		"ORIGIN: https://example.test\n")))
	for _, want := range []string{"it's-synthetic", "it''s-synthetic", "synthetic-one synthetic-two", "synthetic-one", "synthetic-two", "synthetic%40pw", "synthetic@pw",
		"synthetic-item", "synthetic-listed", `tab\tsynthetic`, "tab\tsynthetic", "it''s-nested", "synthetic-bytes", "!!binary c3ludGhldGljLWJ5dGVz"} {
		if !containsBytes(masks, []byte(want)) {
			t.Errorf("%s is not masked", want)
		}
	}
	for _, m := range masks {
		if s := string(m); strings.HasPrefix(s, "LONG_NAME") || s == "https://example.test" {
			t.Errorf("%s is masked", s)
		}
	}
}

func FuzzSetYAML(f *testing.F) {
	for _, src := range []string{deployment, "a: {b: 1}\nc: |\n  x\n", "a:\n- b: 1\nc: &x y\nd: *x\n", "? a\n: b\n", "a: &x\n  b:\n    c: 1\nd: *x\n", "a: 'b\n\n  c'\r\nd: 1"} {
		f.Add([]byte(src), []byte("va: lue"))
	}
	f.Add([]byte("\u0085A:"), []byte("0"))
	f.Add([]byte("\ufeffA: 1\nB: 2"), []byte("0"))
	f.Add([]byte("A: 1\n"), []byte("\u0085\u2028\ufeff\x01\t'\"\\"))
	f.Fuzz(func(t *testing.T, src, value []byte) {
		file := parseYAML(src)
		_ = Masks(file)
		for _, a := range append(file.Assignments(), Assignment{Key: "NEW_KEY"}) {
			out, change, err := file.Set(a.Key, value)
			if err != nil {
				continue
			}
			for _, k := range Diff(file, parseYAML(out)).Keys {
				if k.Key != change.Key {
					t.Errorf("setting %s changed %s: %q", change.Key, k.Key, out)
				}
			}
			var tree any
			if err := yaml.Unmarshal(out, &tree); err != nil && yaml.Unmarshal(src, &tree) == nil {
				t.Errorf("a loader refuses %q: %v", out, err)
			}
		}
	})
}
