// Package envfile reads and edits env files in memory, keeping every byte
// outside an edit as it was. It never reports source text: problems carry a
// line and a kind, so that a caller cannot pass a value on by mistake.
package envfile

import (
	"bytes"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// Assignment is one KEY=value statement.
type Assignment struct {
	Key string
	// Line and End are the 1-based lines on which the statement starts and
	// ends; they differ for a quoted value that spans lines.
	Line, End int
	// Value is what most loaders read, and Alternates what others read when
	// that differs, which a caller masks too.
	Value      []byte
	Alternates [][]byte
	Quote      byte
	Export     bool
	// Holds is what a YAML key holds when that is not a scalar.
	Holds string
	// tag is the YAML tag of a value that is not text.
	tag string

	// start and end delimit the statement's lines, line endings included;
	// valueStart and valueEnd the value as written, quotes included, without
	// a following comment.
	start, end, valueStart, valueEnd int
}

// ProblemKind names something on a line that is not a readable assignment.
type ProblemKind string

const (
	// NotAssignment is a line that is neither an assignment, a comment, nor
	// blank, such as KEY: value or a fragment glued onto a line.
	NotAssignment ProblemKind = "not_assignment"
	// Unterminated is a quoted value that never closes, or that loaders
	// close on different lines. Nothing after it is read, since its lines
	// could be part of the value.
	Unterminated ProblemKind = "unterminated_quote"
	// ConflictMarker is a line Git writes around a merge conflict.
	ConflictMarker ProblemKind = "conflict_marker"
	// ByteOrderMark is a UTF-8 BOM at the start of the file, which some
	// loaders read as part of the first key.
	ByteOrderMark ProblemKind = "bom"
)

type Problem struct {
	Line int
	Kind ProblemKind
}

type File struct {
	src         []byte
	assignments []Assignment
	problems    []Problem
	// pem is set while lines of an unquoted PEM block are being read.
	pem bool
	// loose reads every line any loader could load a value from, for
	// masking: wider keys, a quote that does not close as a value of the
	// rest of its line, and each line of a value that spans lines.
	loose bool
	// index holds the positions in assignments of each key's assignments.
	index map[string][]int
	// yaml is the document of a YAML file.
	yaml *yaml.Node
}

var bom = []byte("\xef\xbb\xbf")

// Parse reads src. It never fails: what it cannot read becomes a Problem.
func Parse(src []byte) *File { return parse(src, false) }

func parse(src []byte, loose bool) *File {
	f := &File{src: src, loose: loose}
	pos, line := 0, 1
	if bytes.HasPrefix(src, bom) {
		f.problems = append(f.problems, Problem{Line: 1, Kind: ByteOrderMark})
		pos = len(bom)
	}
	for pos < len(src) {
		next, nextLine, ok := f.statement(pos, line)
		if !ok {
			break
		}
		pos, line = next, nextLine
	}
	f.index = map[string][]int{}
	for i, a := range f.assignments {
		f.index[a.Key] = append(f.index[a.Key], i)
	}
	return f
}

// statement reads the statement that starts at pos, on line, and returns
// where the next one starts; ok is false when nothing after it can be read.
func (f *File) statement(pos, line int) (next, nextLine int, ok bool) {
	lineEnd := endOfLine(f.src, pos)
	text := trimEnding(f.src[pos:lineEnd])
	i := pos + skipBlanks(text, 0)
	switch {
	case i == pos+len(text) || f.src[i] == '#':
		return lineEnd, line + 1, true
	case f.pem && !f.loose:
		// The lines of a key pasted without quotes can look like
		// assignments, such as AbCd12==, and would print key material as a
		// key name.
		f.pem = !bytes.Contains(text, []byte("-----END"))
		f.problems = append(f.problems, Problem{Line: line, Kind: NotAssignment})
		return lineEnd, line + 1, true
	case isConflictMarker(text):
		f.problems = append(f.problems, Problem{Line: line, Kind: ConflictMarker})
		return lineEnd, line + 1, true
	}
	a := Assignment{Line: line, start: pos}
	if rest := f.src[i:]; bytes.HasPrefix(rest, []byte("export")) && len(rest) > 6 && (rest[6] == ' ' || rest[6] == '\t') {
		a.Export = true
		i += 6
		i += skipBlanks(f.src[i:lineEnd], 0)
	}
	keyEnd := i
	for keyEnd < lineEnd && isKeyByte(f.src[keyEnd], keyEnd == i) {
		keyEnd++
	}
	eq := keyEnd + skipBlanks(f.src[keyEnd:lineEnd], 0)
	// Keys that only some loaders read: python-dotenv's, and motdotla/
	// dotenv's KEY: value. Parse skips the lines of their values, which
	// could look like assignments; loose reads them.
	wide, colon := false, false
	if keyEnd == i || byteAt(f.src, eq) != '=' {
		if end := looseKeyEnd(f.src[:lineEnd], i); end > i && byteAt(f.src, end+skipBlanks(f.src[end:lineEnd], 0)) == '=' {
			keyEnd, wide = end, true
		} else if end := colonKeyEnd(f.src[:lineEnd], i); end > i {
			keyEnd, wide, colon = end, true, true
		}
		eq = keyEnd + skipBlanks(f.src[keyEnd:lineEnd], 0)
	}
	if keyEnd == i || eq >= lineEnd || f.src[eq] != '=' && !colon {
		f.problems = append(f.problems, Problem{Line: line, Kind: NotAssignment})
		f.pem = !f.loose && opensPEM(text)
		return lineEnd, line + 1, true
	}
	a.Key = string(f.src[i:keyEnd])
	afterEquals := eq + 1
	a.valueStart = afterEquals + skipBlanks(f.src[afterEquals:lineEnd], 0)

	q := byteAt(f.src, a.valueStart)
	quoted := q == '\'' || q == '"' || q == '`'
	var ends [3]int
	if quoted {
		ends = closings(f.src, a.valueStart+1, q)
	}
	switch {
	case !quoted:
		f.unquoted(&a, lineEnd, afterEquals)
		f.quoteAfterSpace(&a, afterEquals, line)
	case sameLine(f.src, ends):
		a.Quote = q
		a.valueEnd = slices.Max(ends[:]) + 1
		a.Value, a.Alternates = readQuoted(f.src[a.valueStart+1:ends[0]], q)
		for _, c := range ends[1:] {
			if c != ends[0] {
				value, others := readQuoted(f.src[a.valueStart+1:c], q)
				a.Alternates = alternates(a.Value, append(append(a.Alternates, value), others...)...)
			}
		}
		a.end = endOfLine(f.src, a.valueEnd)
		a.End = line + lineBreaks(f.src[a.valueStart:a.valueEnd])
		if q == '`' && a.End > a.Line {
			// python-dotenv and godotenv read a backquote as part of an
			// unquoted value, which ends with its line.
			first, others := unquotedReadings(trimEnding(f.src[a.valueStart:lineEnd]), false)
			a.Alternates = alternates(a.Value, append(append(a.Alternates, first), others...)...)
		}
		if !f.loose {
			f.markConflicts(f.src[a.valueStart:a.valueEnd], line)
		}
	case !f.loose:
		f.problems = append(f.problems, Problem{Line: line, Kind: Unterminated})
		return 0, 0, false
	default:
		// Node reads the line as written; the others read up to the quote
		// that closes the value for them, if any.
		f.unquoted(&a, lineEnd, afterEquals)
		a.Alternates = append(a.Alternates, a.Value[1:])
		for _, c := range ends {
			if c >= 0 {
				value, others := readQuoted(f.src[a.valueStart+1:c], q)
				a.Alternates = append(append(a.Alternates, value), others...)
			}
		}
	}
	switch {
	case f.loose:
		// A loader that reads no value across lines reads each line.
		f.assignments = append(f.assignments, a)
		return lineEnd, line + 1, true
	case wide:
		for l := a.Line; l <= a.End; l++ {
			f.problems = append(f.problems, Problem{Line: l, Kind: NotAssignment})
		}
	default:
		f.assignments = append(f.assignments, a)
	}
	return a.end, a.End + 1, true
}

// unquoted reads an unquoted value, which ends with its line, or for Parse
// with the END line of a PEM block it opens.
func (f *File) unquoted(a *Assignment, lineEnd, afterEquals int) {
	a.Value, a.Alternates = unquotedReadings(trimEnding(f.src[a.valueStart:lineEnd]), a.valueStart > afterEquals)
	a.valueEnd = a.valueStart + len(a.Value)
	a.end, a.End = lineEnd, a.Line
	if f.loose || !opensPEM(a.Value) {
		return
	}
	// The lines of a key pasted without quotes belong to the assignment, so
	// that an edit takes them with it. Without an END line an edit takes
	// only the first, and the rest stay hidden as lines of a block.
	end, valueEnd, line, problems := a.end, a.valueEnd, a.End, len(f.problems)
	for pos := lineEnd; pos < len(f.src); {
		next := endOfLine(f.src, pos)
		text := trimEnding(f.src[pos:next])
		line++
		switch {
		case isConflictMarker(text):
			f.problems = append(f.problems, Problem{Line: line, Kind: ConflictMarker})
		case len(bytes.TrimSpace(text)) > 0:
			f.problems = append(f.problems, Problem{Line: line, Kind: NotAssignment})
		}
		if bytes.Contains(text, []byte("-----END")) {
			a.end, a.valueEnd, a.End = next, pos+len(text), line
			return
		}
		pos = next
	}
	a.end, a.valueEnd = end, valueEnd
	f.problems, f.pem = f.problems[:problems], true
}

// unquotedReadings are what loaders read from raw, the rest of the line
// after an unquoted value's leading blanks, which follow the = when
// blankBefore is set.
func unquotedReadings(raw []byte, blankBefore bool) ([]byte, [][]byte) {
	value := raw
	// A # after a blank starts a comment, or for most loaders a # right
	// after the = when blanks precede it.
	if cut := commentStart(raw, blankBefore); cut >= 0 {
		value = raw[:cut]
	}
	value = bytes.TrimRight(value, " \t")
	// python-dotenv keeps that #; motdotla/dotenv and Node cut at any #.
	python := raw
	if cut := commentStart(raw, false); cut >= 0 {
		python = raw[:cut]
	}
	anyHash := value
	if cut := bytes.IndexByte(value, '#'); cut >= 0 {
		anyHash = value[:cut]
	}
	return value, alternates(value, bytes.TrimRight(python, " \t"), bytes.TrimRight(anyHash, " \t"))
}

// quoteAfterSpace reads a quoted value that follows the = past whitespace
// other than blanks: motdotla/dotenv skips line endings and Unicode spaces
// before a quote, and python-dotenv Unicode spaces on the line of the =. Its
// readings are alternates. For Parse the statement takes the value's lines,
// which other loaders read one by one, and each is a problem.
func (f *File) quoteAfterSpace(a *Assignment, afterEquals, line int) {
	if a.End > a.Line || f.pem {
		return
	}
	i := afterEquals
	for n := spaceAt(f.src, i); n > 0; n = spaceAt(f.src, i) {
		i += n
	}
	q := byteAt(f.src, i)
	if q != '\'' && q != '"' && q != '`' {
		return
	}
	// motdotla/dotenv reads the quote only when a comment at most follows.
	closing := closings(f.src, i+1, q)[1]
	if closing < 0 {
		return
	}
	rest := trimEnding(f.src[closing+1 : endOfLine(f.src, closing+1)])
	for n := spaceAt(rest, 0); n > 0; n = spaceAt(rest, 0) {
		rest = rest[n:]
	}
	if len(rest) > 0 && rest[0] != '#' {
		return
	}
	value, others := readQuoted(f.src[i+1:closing], q)
	a.Alternates = alternates(a.Value, append(append(a.Alternates, value), others...)...)
	a.valueEnd = max(a.valueEnd, closing+1)
	if f.loose {
		return
	}
	a.end = endOfLine(f.src, closing)
	a.End = line + lineBreaks(f.src[a.valueStart:a.valueEnd])
	for l, text := range splitLines(f.src[a.valueStart:a.valueEnd])[1:] {
		switch {
		case isConflictMarker(text):
			f.problems = append(f.problems, Problem{Line: line + 1 + l, Kind: ConflictMarker})
		case len(bytes.TrimSpace(text)) > 0:
			f.problems = append(f.problems, Problem{Line: line + 1 + l, Kind: NotAssignment})
		}
	}
}

// markConflicts reports the conflict markers on the lines of value after
// its first, which starts on line.
func (f *File) markConflicts(value []byte, line int) {
	for l, text := range splitLines(value)[1:] {
		if isConflictMarker(text) {
			f.problems = append(f.problems, Problem{Line: line + 1 + l, Kind: ConflictMarker})
		}
	}
}

// closings are where loaders end a value quoted with q whose body starts at
// from, -1 for one that never ends: first where a backslash escapes the next
// byte within double quotes, as most loaders read it; then where
// python-dotenv and motdotla/dotenv end it, at the first quote no backslash
// precedes or else the last one; then where Node ends it, at the first.
func closings(src []byte, from int, q byte) [3]int {
	ends := [3]int{closingQuote(src, from, q), -1, -1}
	if i := bytes.IndexByte(src[from:], q); i >= 0 {
		ends[2] = from + i
	}
	for i := from; i < len(src); i++ {
		if src[i] == q {
			ends[1] = i
			if i == from || src[i-1] != '\\' {
				break
			}
		}
	}
	return ends
}

// sameLine reports whether every loader ends a quoted value, and on the
// same line.
func sameLine(src []byte, ends [3]int) bool {
	low, high := slices.Min(ends[:]), slices.Max(ends[:])
	return low >= 0 && !bytes.ContainsAny(src[low:high], "\r\n")
}

// looseKeyEnd is where the key that starts at i ends for python-dotenv,
// which takes any bytes but =, #, and blanks, or a single-quoted key.
func looseKeyEnd(src []byte, i int) int {
	if byteAt(src, i) == '\'' {
		if end := bytes.IndexByte(src[i+1:], '\''); end >= 0 {
			return i + end + 2
		}
	}
	end := i
	for end < len(src) && strings.IndexByte("=# \t\r\n", src[end]) < 0 {
		end++
	}
	return end
}

// colonKeyEnd is where the key of motdotla/dotenv's KEY: value that starts
// at i ends, or i.
func colonKeyEnd(src []byte, i int) int {
	end := i
	for end < len(src) && isKeyByte(src[end], false) {
		end++
	}
	if byteAt(src, end) == ':' && (byteAt(src, end+1) == ' ' || byteAt(src, end+1) == '\t') {
		return end
	}
	return i
}

// commentStart is where a comment begins in an unquoted value, or -1. A #
// that opens the value starts one when blanks separated it from the =.
func commentStart(raw []byte, blankBefore bool) int {
	for i, b := range raw {
		if b != '#' {
			continue
		}
		if i == 0 && blankBefore || i > 0 && (raw[i-1] == ' ' || raw[i-1] == '\t') {
			return i
		}
	}
	return -1
}

// readQuoted is what loaders read from body, the text between quotes q.
func readQuoted(body []byte, q byte) ([]byte, [][]byte) {
	value, others := readNormalized(normalizeLines(body), q)
	if bytes.IndexByte(bytes.ReplaceAll(body, []byte("\r\n"), nil), '\r') >= 0 {
		// A loader that reads a lone CR as written.
		raw, rawOthers := readNormalized(body, q)
		others = alternates(value, append(append(others, raw), rawOthers...)...)
	}
	return value, others
}

func readNormalized(body []byte, q byte) ([]byte, [][]byte) {
	switch q {
	case '\'':
		// python-dotenv and compose-go take \\ and \' as escapes.
		return body, alternates(body, unescape(body, "\\'"))
	case '`':
		// godotenv reads a backquoted value as an unquoted one.
		return body, [][]byte{quote(body, '`')}
	case '"':
		// Loaders decode these, python-dotenv a few more, motdotla/dotenv
		// \n and \r, Node only \n, and some none.
		value := unescape(body, `nr"\$`)
		return value, alternates(value, unescape(body, `\'"abfnrtv`), unescape(body, "nr"), unescape(body, "n"), body)
	}
	return body, nil
}

// alternates are the readings that differ from value, each once.
func alternates(value []byte, readings ...[]byte) [][]byte {
	var out [][]byte
	for _, r := range readings {
		if !bytes.Equal(r, value) && !containsBytes(out, r) {
			out = append(out, r)
		}
	}
	return out
}

// unescape decodes a backslash before each byte in escapes, the letters of
// C's control escapes, such as \n, into those bytes; other backslashes stay.
func unescape(body []byte, escapes string) []byte {
	var out []byte
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' || i+1 == len(body) || strings.IndexByte(escapes, body[i+1]) < 0 {
			out = append(out, body[i])
			continue
		}
		i++
		if decoded := strings.IndexByte("abfnrtv", body[i]); decoded >= 0 {
			out = append(out, "\a\b\f\n\r\t\v"[decoded])
		} else {
			out = append(out, body[i])
		}
	}
	return out
}

// closingQuote is the position of the quote q that closes a value whose
// body starts at from, or -1. A backslash escapes the next byte only within
// double quotes.
func closingQuote(src []byte, from int, q byte) int {
	for i := from; i < len(src); i++ {
		switch {
		case src[i] == '\\' && q == '"':
			i++
		case src[i] == q:
			return i
		}
	}
	return -1
}

// opensPEM reports whether unquoted text starts a PEM block that it does
// not end.
func opensPEM(text []byte) bool {
	begin := bytes.Index(text, []byte("-----BEGIN"))
	return begin >= 0 && !bytes.Contains(text[begin:], []byte("-----END"))
}

func isConflictMarker(text []byte) bool {
	for _, marker := range []string{"<<<<<<<", "|||||||", "=======", ">>>>>>>"} {
		if bytes.HasPrefix(text, []byte(marker)) && (len(text) == len(marker) || text[len(marker)] == ' ') {
			return true
		}
	}
	return false
}

// Pasted reports whether a is an unquoted key pasted across lines, of
// which loaders read only the first line.
func (a Assignment) Pasted() bool {
	return a.Quote == 0 && (a.End > a.Line || opensPEM(a.Value))
}

// ValidKey reports whether Parse reads key as a key.
func ValidKey(key string) bool {
	for i := range len(key) {
		if !isKeyByte(key[i], i == 0) {
			return false
		}
	}
	return key != ""
}

func isKeyByte(b byte, first bool) bool {
	switch {
	case b == '_' || 'A' <= b && b <= 'Z' || 'a' <= b && b <= 'z':
		return true
	case first:
		return false
	}
	return '0' <= b && b <= '9' || b == '.' || b == '-'
}

// Assignments are the file's assignments in order, repeated keys included.
func (f *File) Assignments() []Assignment { return f.assignments }

func (f *File) Problems() []Problem { return f.problems }

// Lookup is the assignment of key that loaders apply, the last one.
func (f *File) Lookup(key string) (Assignment, bool) {
	if i := f.index[key]; len(i) > 0 {
		return f.assignments[i[len(i)-1]], true
	}
	return Assignment{}, false
}
