package envfile

import (
	"bytes"
	"cmp"
	"errors"
	"slices"
)

// KeyDiff is how one key differs between two files.
type KeyDiff struct {
	Key string
	// Change is added, removed, or changed.
	Change string
	// FromLines and ToLines are the first lines of the key's assignments.
	FromLines, ToLines []int
}

type Changes struct {
	Keys []KeyDiff
	// OtherLinesDiffer is set when bytes differ that no key change
	// explains: comments, blank lines, the way a value is written, or
	// assignments a later one overrides.
	OtherLinesDiffer bool
}

// Diff compares the effective values of from and to, key by key, in the
// order of to and then of the keys only from has.
func Diff(from, to *File) Changes {
	var c Changes
	for _, key := range keysOf(to, from) {
		a, inFrom := from.Lookup(key)
		b, inTo := to.Lookup(key)
		d := KeyDiff{Key: key, FromLines: from.lines(key), ToLines: to.lines(key)}
		switch {
		case !inFrom:
			d.Change = "added"
		case !inTo:
			d.Change = "removed"
		case !bytes.Equal(a.Value, b.Value) || a.tag != b.tag:
			d.Change = "changed"
			if !slices.EqualFunc(from.shape(key), to.shape(key), bytes.Equal) {
				c.OtherLinesDiffer = true
			}
		default:
			if !slices.EqualFunc(from.statements(key), to.statements(key), bytes.Equal) {
				c.OtherLinesDiffer = true
			}
			continue
		}
		c.Keys = append(c.Keys, d)
	}
	if !bytes.Equal(from.rest(), to.rest()) {
		c.OtherLinesDiffer = true
	}
	return c
}

// Side is a stage of a conflicted path: 2 for the side the result is
// built on, 3 for the side merged into it.
type Side int

const (
	Ours   Side = 2
	Theirs Side = 3
)

// MergedKey is a key the two sides of a merge hold differently.
type MergedKey struct {
	Key  string
	From Side
	// Taken is set when both sides changed the key and take chose.
	Taken bool
}

type MergeReport struct {
	Keys []MergedKey
	// Unresolved are the keys both sides changed that take does not settle.
	Unresolved []string
	// CommentsIgnored is set when theirs changed lines that are not
	// assignments, or a comment or the quoting of an assignment it does not
	// apply, which the result takes from ours.
	CommentsIgnored bool
}

var ErrUnresolved = errors.New("both sides changed some keys")

// Merge applies to ours what theirs changed since base, key by key, copying
// theirs' assignment as written. take settles the keys both sides changed;
// without an answer for one, it writes nothing and names them. base is
// empty when the path has no common ancestor.
func Merge(base, ours, theirs *File, take map[string]Side) (out []byte, report MergeReport, err error) {
	for _, f := range []*File{base, ours, theirs} {
		if err := f.Editable(); err != nil {
			return nil, MergeReport{}, err
		}
	}
	var apply []string
	for _, key := range keysOf(theirs, ours, base) {
		changedOurs := !sameValue(base, ours, key)
		changedTheirs := !sameValue(base, theirs, key)
		switch {
		case sameValue(ours, theirs, key):
		case !changedTheirs:
			report.Keys = append(report.Keys, MergedKey{Key: key, From: Ours})
		case !changedOurs:
			report.Keys = append(report.Keys, MergedKey{Key: key, From: Theirs})
			apply = append(apply, key)
		case take[key] == Ours:
			report.Keys = append(report.Keys, MergedKey{Key: key, From: Ours, Taken: true})
		case take[key] == Theirs:
			report.Keys = append(report.Keys, MergedKey{Key: key, From: Theirs, Taken: true})
			apply = append(apply, key)
		default:
			report.Unresolved = append(report.Unresolved, key)
		}
	}
	if len(report.Unresolved) > 0 {
		return nil, report, ErrUnresolved
	}
	reference := base
	if len(base.src) == 0 {
		reference = ours
	}
	report.CommentsIgnored = !bytes.Equal(reference.rest(), theirs.rest())
	for _, key := range keysOf(theirs) {
		// A value theirs changed is in the report; only its writing is not.
		if !slices.Contains(apply, key) && sameValue(reference, theirs, key) && !slices.EqualFunc(reference.statements(key), theirs.statements(key), bytes.Equal) {
			report.CommentsIgnored = true
		}
	}
	out = ours.take(theirs, apply)
	// An assignment taken can change where the quotes of others close.
	if err := Parse(out).Editable(); err != nil {
		return nil, report, err
	}
	return out, report, nil
}

// take returns f with keys as theirs has them. Theirs' effective assignment
// of a key replaces f's, or follows the assignment that precedes it in
// theirs, or ends the file; without one in theirs, f loses every assignment
// of the key.
func (f *File) take(theirs *File, keys []string) []byte {
	type edit struct {
		start, end int
		text       []byte
	}
	var edits []edit
	ending := f.lineEnding()
	inserted := map[string]int{}
	for _, key := range keys {
		t, ok := theirs.Lookup(key)
		if !ok {
			for _, i := range f.index[key] {
				edits = append(edits, edit{f.assignments[i].start, f.assignments[i].end, nil})
			}
			continue
		}
		statement := theirs.src[t.start:t.end]
		if !endsLine(statement) {
			statement = append(bytes.Clone(statement), ending...)
		}
		if a, ok := f.Lookup(key); ok {
			edits = append(edits, edit{a.start, a.end, statement})
			continue
		}
		at := len(f.src)
		if i := theirs.index[key]; i[len(i)-1] > 0 {
			prev := theirs.assignments[i[len(i)-1]-1].Key
			if a, ok := f.Lookup(prev); ok {
				at = a.end
			} else if p, ok := inserted[prev]; ok {
				at = p
			}
		}
		inserted[key] = at
		edits = append(edits, edit{at, at, statement})
	}
	// Assignments inserted at one place keep their order, before what starts
	// there.
	slices.SortStableFunc(edits, func(a, b edit) int {
		return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.end, b.end))
	})
	var out []byte
	pos := 0
	for _, e := range edits {
		out = append(out, f.src[pos:e.start]...)
		if e.start == e.end && !endsLine(out) {
			out = append(out, ending...)
		}
		out = append(out, e.text...)
		pos = e.end
	}
	return append(out, f.src[pos:]...)
}

// sameValue reports whether a and b hold key the same way: both without
// it, or both with the same effective value.
func sameValue(a, b *File, key string) bool {
	x, inA := a.Lookup(key)
	y, inB := b.Lookup(key)
	return inA == inB && bytes.Equal(x.Value, y.Value)
}

// keysOf are the keys of files, each once, in the order the files give.
func keysOf(files ...*File) []string {
	var keys []string
	seen := map[string]bool{}
	for _, f := range files {
		for _, a := range f.assignments {
			if !seen[a.Key] {
				seen[a.Key] = true
				keys = append(keys, a.Key)
			}
		}
	}
	return keys
}

// lines are the first lines of key's assignments.
func (f *File) lines(key string) []int {
	var lines []int
	for _, i := range f.index[key] {
		lines = append(lines, f.assignments[i].Line)
	}
	return lines
}

// statements are key's assignments as written.
func (f *File) statements(key string) [][]byte {
	var out [][]byte
	for _, i := range f.index[key] {
		a := f.assignments[i]
		out = append(out, f.src[a.start:a.end])
	}
	return out
}

// shape is statements with the value of the one loaders apply left out.
func (f *File) shape(key string) [][]byte {
	out := f.statements(key)
	if a, ok := f.Lookup(key); ok {
		out[len(out)-1] = slices.Concat(f.src[a.start:a.valueStart], f.src[a.valueEnd:a.end])
	}
	return out
}

// rest is f without its assignments: comments, blank lines, and the lines
// that are not assignments.
func (f *File) rest() []byte {
	var out []byte
	pos := 0
	for _, a := range f.assignments {
		// YAML keys in braces share a line.
		if a.start >= pos {
			out = append(out, f.src[pos:a.start]...)
			pos = a.end
		}
	}
	return append(out, f.src[pos:]...)
}
