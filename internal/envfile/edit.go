package envfile

import (
	"bytes"
	"errors"
	"slices"
	"strings"
)

var ErrNUL = errors.New("the value contains a NUL byte")

// ErrNotEditable is the error for an edit of a file whose statements cannot
// all be told apart: a quote that never closes or that loaders close on
// different lines, or Git conflict markers.
var ErrNotEditable = errors.New("the file has an unclosed or ambiguous quote, or conflict markers")

// Editable reports whether edits can tell the file's statements apart.
func (f *File) Editable() error {
	if f.yaml != nil {
		return f.Readable()
	}
	for _, p := range f.problems {
		if p.Kind == Unterminated || p.Kind == ConflictMarker {
			return ErrNotEditable
		}
	}
	return nil
}

// Render writes value as loaders read it back. Portable is false when the
// loaders disagree on every way to write it: it contains $, a CR, or a
// backslash that single quotes cannot hold.
func Render(value []byte) (text []byte, portable bool, err error) {
	if bytes.IndexByte(value, 0) >= 0 {
		return nil, false, ErrNUL
	}
	// python-dotenv and dotenv-expand expand ${...} even in single quotes,
	// and Node drops every CR.
	portable = bytes.IndexByte(value, '$') < 0 && bytes.IndexByte(value, '\r') < 0
	// python-dotenv reads \\ and \' in single quotes as escapes.
	single := !bytes.ContainsAny(value, "'\r") && !bytes.Contains(value, []byte(`\\`)) && !bytes.HasSuffix(value, []byte(`\`))
	double := !bytes.ContainsAny(value, "\"\\$`\r")
	// A line that Git could have written around a conflict makes the file
	// one mk does not edit.
	if slices.ContainsFunc(bytes.Split(value, []byte("\n"))[1:], isConflictMarker) {
		single, double = false, false
	}
	switch {
	case isBare(value):
		return bytes.Clone(value), portable, nil
	// A value of several lines, such as a PEM key, reads the same in double
	// quotes in every loader.
	case double && bytes.IndexByte(value, '\n') >= 0:
		return quote(value, '"'), portable, nil
	case single:
		return quote(value, '\''), portable, nil
	case double:
		return quote(value, '"'), portable, nil
	}
	var escaped []byte
	for _, b := range value {
		switch b {
		case '\\', '"', '$':
			escaped = append(escaped, '\\', b)
		case '\r':
			escaped = append(escaped, `\r`...)
		case '\n':
			// Loaders that close the quote at \" would close it on another
			// line than the rest.
			escaped = append(escaped, `\n`...)
		default:
			escaped = append(escaped, b)
		}
	}
	return quote(escaped, '"'), false, nil
}

// isBare reports whether value reads the same unquoted in every loader and
// in a shell: no blank, #, quote, $, or ~.
func isBare(value []byte) bool {
	for _, b := range value {
		switch {
		case 'A' <= b && b <= 'Z', 'a' <= b && b <= 'z', '0' <= b && b <= '9':
		case strings.IndexByte("_./:@%+,=-", b) >= 0:
		default:
			return false
		}
	}
	return true
}

func quote(body []byte, q byte) []byte {
	return append(append([]byte{q}, body...), q)
}

// Action is what an edit did to a key.
type Action string

const (
	Added     Action = "added"
	Replaced  Action = "replaced"
	Removed   Action = "removed"
	Unchanged Action = "unchanged"
	Split     Action = "split"
)

// Change is what an edit did to one key.
type Change struct {
	Key    string
	Action Action
	// Line is the first line of the assignment the edit wrote, removed, or
	// split; 0 when nothing was there.
	Line int
	// Others are the first lines of earlier assignments of a key that Set
	// left alone, which loaders override.
	Others []int
	// From is the key whose line Split took the assignment from.
	From string
}

var (
	ErrNoKey     = errors.New("no assignment of the key is glued onto another line")
	ErrAmbiguous = errors.New("the key is glued onto more than one place")
)

// Set returns the file with key set to value: the assignment loaders apply
// is rewritten in place, keeping its indentation, export, blanks, and
// comment, or a new one is appended. Earlier assignments of key stay.
// The change is Unchanged when the file already reads value without
// ambiguity, or holds it as Set writes it.
func (f *File) Set(key string, value []byte) (out []byte, change Change, err error) {
	if err := f.Editable(); err != nil {
		return nil, Change{}, err
	}
	if f.yaml != nil {
		return f.setYAML(key, value)
	}
	if len(f.assignments) == 0 && slices.ContainsFunc(f.problems, func(p Problem) bool { return p.Kind == NotAssignment }) {
		return nil, Change{}, &Refused{
			Message: "the file has lines and none is KEY=value, so mk does not take it for an env file",
			Hint:    "mk env edits env files and YAML files named .yaml or .yml; edit a template or another format with its own tools",
		}
	}
	text, _, err := Render(value)
	if err != nil {
		return nil, Change{}, err
	}
	change = Change{Key: key, Others: f.lines(key)}
	if a, ok := f.Lookup(key); ok {
		change.Line, change.Others = a.Line, change.Others[:len(change.Others)-1]
		if bytes.Equal(a.Value, value) && len(a.Alternates) == 0 {
			change.Action = Unchanged
			return f.src, change, nil
		}
		// A comment can follow the value without a blank, which an unquoted
		// value would take in.
		if byteAt(f.src, a.valueEnd) == '#' {
			text = append(text, ' ')
		}
		out, change.Action = splice(f.src, a.valueStart, a.valueEnd, text), Replaced
		if bytes.Equal(out, f.src) {
			change.Action = Unchanged
		}
		return out, change, nil
	}
	ending := f.lineEnding()
	out = bytes.Clone(f.src)
	if !endsLine(out) {
		out = append(out, ending...)
	}
	change.Action, change.Line = Added, lineBreaks(out)+1
	if f.allExported() {
		out = append(out, "export "...)
	}
	out = append(out, key...)
	out = append(out, '=')
	out = append(out, text...)
	return append(out, ending...), change, nil
}

// Unset returns the file without any assignment of keys, with a change for
// each key: Removed with the line of the last assignment, or Unchanged.
func (f *File) Unset(keys ...string) (out []byte, changes []Change, err error) {
	if err := f.Editable(); err != nil {
		return nil, nil, err
	}
	if f.yaml != nil {
		return f.unsetYAML(keys)
	}
	out, changes = f.without(keys)
	return out, changes, nil
}

func (f *File) without(keys []string) (out []byte, changes []Change) {
	var removed [][2]int
	for _, key := range keys {
		change := Change{Key: key, Action: Unchanged}
		if i := f.index[key]; len(i) > 0 {
			change.Action, change.Line = Removed, f.assignments[i[len(i)-1]].Line
			for _, n := range i {
				removed = append(removed, [2]int{f.assignments[n].start, f.assignments[n].end})
			}
		}
		changes = append(changes, change)
	}
	if len(removed) == 0 {
		return f.src, changes
	}
	slices.SortFunc(removed, func(a, b [2]int) int { return a[0] - b[0] })
	pos := 0
	for _, r := range removed {
		if r[0] >= pos {
			out = append(out, f.src[pos:r[0]]...)
			pos = r[1]
		}
	}
	return append(out, f.src[pos:]...), changes
}

// Split returns the file with an assignment of key that was glued onto the
// end of another assignment's line, such as B=2 in A=1B=2, moved onto a
// line of its own. It looks for key= after the other assignment's =, outside
// its quotes, and needs exactly one.
func (f *File) Split(key string) (out []byte, change Change, err error) {
	if err := f.Editable(); err != nil {
		return nil, Change{}, err
	}
	needle := []byte(key + "=")
	at := -1
	for _, a := range f.assignments {
		// The rest of the line after a quoted value, or the whole unquoted
		// value and comment.
		from := a.valueStart
		if a.Quote != 0 {
			from = a.valueEnd
		}
		rest := trimEnding(f.src[from:endOfLine(f.src, from)])
		for i := 0; i < len(rest); i++ {
			if !bytes.HasPrefix(rest[i:], needle) {
				continue
			}
			if at >= 0 {
				return nil, Change{}, ErrAmbiguous
			}
			at = from + i
			change = Change{Key: key, Action: Split, Line: a.End, From: a.Key}
		}
	}
	if at < 0 {
		return nil, Change{}, ErrNoKey
	}
	return splice(f.src, at, at, f.lineEnding()), change, nil
}

// lineEnding is the file's first line ending, or LF.
func (f *File) lineEnding() []byte {
	i := bytes.IndexAny(f.src, "\r\n")
	if i < 0 {
		return []byte("\n")
	}
	return f.src[i:endOfLine(f.src, i)]
}

func (f *File) allExported() bool {
	for _, a := range f.assignments {
		if !a.Export {
			return false
		}
	}
	return len(f.assignments) > 0
}

func splice(src []byte, start, end int, text []byte) []byte {
	out := make([]byte, 0, len(src)-(end-start)+len(text))
	out = append(out, src[:start]...)
	out = append(out, text...)
	return append(out, src[end:]...)
}
