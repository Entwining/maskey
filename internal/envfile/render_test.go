package envfile

import (
	"bytes"
	"testing"
)

// Writing a value and reading it back gives the value, and a portable one
// leaves no loader reading anything else.
func FuzzRender(f *testing.F) {
	for _, seed := range []string{"", "plain", "a b", "a#b", "it's", `say "hi"`, `back\slash`, `\d+`, `a\\b`, `ends\`, "$HOME", "-----BEGIN KEY-----\nabc\n-----END KEY-----\n", "a\r\nb", `'"\`} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, value []byte) {
		text, portable, err := Render(value)
		if bytes.IndexByte(value, 0) >= 0 {
			if err == nil {
				t.Fatal("a NUL byte was written")
			}
			return
		}
		file := Parse(append([]byte("KEY="), text...))
		a, ok := file.Lookup("KEY")
		if !ok || len(file.Problems()) > 0 {
			t.Fatal("the written value does not read as one assignment")
		}
		if !bytes.Equal(a.Value, value) {
			t.Fatal("the written value reads back differently")
		}
		if portable && len(a.Alternates) > 0 {
			t.Fatal("a portable value has another reading")
		}
	})
}

func TestRenderSingleQuotesABackslash(t *testing.T) {
	if text, portable, _ := Render([]byte(`\d+ x`)); string(text) != `'\d+ x'` || !portable {
		t.Fatalf("not single-quoted, or portable %v", portable)
	}
}
