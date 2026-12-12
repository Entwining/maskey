package envfile

import (
	"bytes"
	"strings"
	"unicode"
	"unicode/utf8"
)

// spaceAt is the length of the whitespace character at i that a loader
// skips before a quote, or 0: JavaScript's \s or Python's.
func spaceAt(src []byte, i int) int {
	if i >= len(src) {
		return 0
	}
	r, n := utf8.DecodeRune(src[i:])
	if r == '\ufeff' || r < utf8.RuneSelf && strings.IndexByte("\t\n\v\f\r \x1c\x1d\x1e\x1f", byte(r)) >= 0 || r >= utf8.RuneSelf && unicode.IsSpace(r) {
		return n
	}
	return 0
}

// endOfLine is the position after the line ending of the line holding pos.
// Loaders read a lone CR as a line ending too.
func endOfLine(src []byte, pos int) int {
	i := bytes.IndexAny(src[pos:], "\r\n")
	if i < 0 {
		return len(src)
	}
	i += pos
	if src[i] == '\r' && byteAt(src, i+1) == '\n' {
		return i + 2
	}
	return i + 1
}

func lineBreaks(b []byte) int {
	return bytes.Count(b, []byte("\n")) + bytes.Count(b, []byte("\r")) - bytes.Count(b, []byte("\r\n"))
}

// normalizeLines writes every line ending in b as LF.
func normalizeLines(b []byte) []byte {
	return bytes.ReplaceAll(bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")), []byte("\r"), []byte("\n"))
}

func splitLines(b []byte) [][]byte { return bytes.Split(normalizeLines(b), []byte("\n")) }

// endsLine reports whether b is empty or ends with a line ending.
func endsLine(b []byte) bool {
	return len(b) == 0 || b[len(b)-1] == '\n' || b[len(b)-1] == '\r'
}

func trimEnding(line []byte) []byte {
	line = bytes.TrimSuffix(line, []byte("\n"))
	return bytes.TrimSuffix(line, []byte("\r"))
}

func skipBlanks(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t') {
		i++
	}
	return i
}

func byteAt(b []byte, i int) byte {
	if i < len(b) {
		return b[i]
	}
	return 0
}
