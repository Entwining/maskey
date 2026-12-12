// Package redact masks exact byte occurrences of protected values in a
// stream as it passes through.
package redact

import (
	"bytes"
	"errors"
	"io"
	"slices"
)

// Writer masks protected values in what is written to it before passing it
// on. Every byte covered by an occurrence of any value, overlapping
// occurrences included, belongs to a masked run, and each run becomes one
// marker. Writer keeps back only a trailing part of the stream that begins
// some value, so output such as a prompt flows as it arrives and memory
// stays bounded by the longest value. After a write fails it passes nothing
// on.
type Writer struct {
	w      io.Writer
	values *matcher
	marker []byte
	// pending holds bytes not yet decided: a trailing part of the stream
	// that is a proper prefix of some value.
	pending []byte
	// covered counts the leading pending bytes inside an occurrence that
	// began in bytes already passed on.
	covered int
	// masking reports whether the last output was a marker, so a run that
	// continues past a write boundary stays one marker.
	masking bool
	err     error
}

// NewWriter returns a Writer that passes masked output to w. Values must be
// nonempty and free of NUL bytes.
func NewWriter(w io.Writer, values [][]byte) (*Writer, error) {
	var unique [][]byte
	seen := map[string]bool{}
	for _, v := range values {
		if len(v) == 0 || bytes.IndexByte(v, 0) >= 0 {
			return nil, errors.New("a protected value is empty or contains a NUL byte")
		}
		if !seen[string(v)] {
			seen[string(v)] = true
			unique = append(unique, v)
		}
	}
	return &Writer{w: w, values: newMatcher(unique), marker: Marker(unique)}, nil
}

// ForOutput starts an independent stream with the same masking rules.
func (w *Writer) ForOutput(out io.Writer) *Writer {
	return &Writer{w: out, values: w.values, marker: w.marker}
}

// Marker returns the replacement for masked runs. It repeats a byte that
// occurs in none of the values: the masked output then cannot contain a
// value, because an occurrence would either include a marker byte or lie
// entirely within unmasked bytes that were contiguous in the input, where
// it would have been masked. NUL is the last resort and always qualifies.
func Marker(values [][]byte) []byte {
	candidates := []byte("*#~%^")
	for b := byte('!'); b <= '~'; b++ {
		candidates = append(candidates, b)
	}
	for _, b := range append(candidates, 0) {
		if !slices.ContainsFunc(values, func(v []byte) bool { return bytes.IndexByte(v, b) >= 0 }) {
			return bytes.Repeat([]byte{b}, 3)
		}
	}
	panic("unreachable: values cannot contain NUL")
}

func (w *Writer) Write(p []byte) (int, error) {
	if err := w.process(p, false); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Close passes on the bytes kept back at the end of the stream. It does not
// close the underlying writer.
func (w *Writer) Close() error { return w.process(nil, true) }

func (w *Writer) process(p []byte, final bool) error {
	if w.err != nil {
		return w.err
	}
	buf := p
	if len(w.pending) > 0 {
		buf = append(w.pending, p...)
	}
	// ends[i] is where the longest occurrence that starts at i ends. Kept
	// nil when nothing needs masking, so that output can reuse buf without
	// a copy.
	var ends []int
	if w.covered > 0 {
		ends = make([]int, len(buf))
	}
	state := w.values.scan(buf, func(start, end int) {
		if ends == nil {
			ends = make([]int, len(buf))
		}
		ends[start] = max(ends[start], end)
	})
	// An occurrence starting before decided would otherwise leave a longer
	// value prefix at the end of buf, so every such occurrence lies within
	// buf and the coverage of the bytes before decided is complete.
	decided := len(buf)
	if !final {
		decided -= w.values.open(state)
	}

	var out []byte
	coverEnd := w.covered
	if ends == nil {
		out = buf[:decided]
		if decided > 0 {
			w.masking = false
		}
	} else {
		for i := range decided {
			coverEnd = max(coverEnd, ends[i])
			if i < coverEnd {
				if !w.masking {
					out = append(out, w.marker...)
					w.masking = true
				}
				continue
			}
			out = append(out, buf[i])
			w.masking = false
		}
	}
	w.covered = max(coverEnd-decided, 0)
	w.pending = append([]byte(nil), buf[decided:]...)

	if len(out) > 0 {
		if _, err := w.w.Write(out); err != nil {
			w.err = err
			return err
		}
	}
	return nil
}

// matcher finds every value at once (Aho-Corasick), so that masking many
// values costs about as much per byte as masking one.
type matcher struct {
	nodes []node
	// root is the root's transition for every byte.
	root [256]int32
}

// node is a prefix of some value. Its children follow in keys and next.
type node struct {
	keys []byte
	next []int32
	// fail is the longest proper suffix of the node's prefix that is a node.
	fail int32
	// match is the length of the longest value that ends the prefix, and
	// open the length of the longest suffix of it that is a proper prefix
	// of some value: a node with children.
	match, open int
	depth       int
}

func newMatcher(values [][]byte) *matcher {
	m := &matcher{nodes: []node{{}}}
	for _, v := range values {
		s := int32(0)
		for _, b := range v {
			n := &m.nodes[s]
			if i := bytes.IndexByte(n.keys, b); i >= 0 {
				s = n.next[i]
				continue
			}
			child := int32(len(m.nodes))
			n.keys, n.next = append(n.keys, b), append(n.next, child)
			m.nodes = append(m.nodes, node{depth: m.nodes[s].depth + 1})
			s = child
		}
		m.nodes[s].match = len(v)
	}
	for i, b := range m.nodes[0].keys {
		m.root[b] = m.nodes[0].next[i]
	}
	// Breadth first, so that a node's fail is complete before its children's.
	queue := []int32{0}
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		n := &m.nodes[s]
		if s != 0 {
			fail := &m.nodes[n.fail]
			n.match = max(n.match, fail.match)
			n.open = fail.open
			if len(n.keys) > 0 {
				n.open = n.depth
			}
		}
		for i, b := range n.keys {
			child := n.next[i]
			if s != 0 {
				m.nodes[child].fail = m.step(n.fail, b)
			}
			queue = append(queue, child)
		}
	}
	return m
}

// step is the node after s and b: the longest suffix of s's prefix and b
// that is a node.
func (m *matcher) step(s int32, b byte) int32 {
	for s != 0 {
		n := &m.nodes[s]
		if i := bytes.IndexByte(n.keys, b); i >= 0 {
			return n.next[i]
		}
		s = n.fail
	}
	return m.root[b]
}

// scan calls found with the start and end of the longest occurrence that
// ends at each position of buf, and returns the node buf ends in.
func (m *matcher) scan(buf []byte, found func(start, end int)) int32 {
	s := int32(0)
	for i, b := range buf {
		if s = m.step(s, b); m.nodes[s].match > 0 {
			found(i+1-m.nodes[s].match, i+1)
		}
	}
	return s
}

// open is the length of the longest suffix of what ended in s that is a
// proper prefix of some value.
func (m *matcher) open(s int32) int { return m.nodes[s].open }
