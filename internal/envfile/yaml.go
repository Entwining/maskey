package envfile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

const (
	InvalidYAML     ProblemKind = "invalid_yaml"
	UnsupportedYAML ProblemKind = "unsupported_yaml"
	EncryptedYAML   ProblemKind = "encrypted_yaml"
)

// Refused can name keys in its text and never holds a value.
type Refused struct{ Message, Hint string }

func (e *Refused) Error() string { return e.Message }

// IsYAML goes by the name a program opens, since KEY: value is a line some
// dotenv loaders read too.
func IsYAML(name string) bool {
	ext := strings.ToLower(path.Ext(name))
	return ext == ".yaml" || ext == ".yml"
}

func ParseNamed(name string, src []byte) *File {
	if IsYAML(name) {
		return parseYAML(src)
	}
	return Parse(src)
}

func parseYAML(src []byte) *File {
	var second yaml.Node
	f := &File{src: src, index: map[string][]int{}, yaml: new(yaml.Node)}
	decoder := yaml.NewDecoder(bytes.NewReader(src))
	err := decoder.Decode(f.yaml)
	if err == nil {
		err = decoder.Decode(&second)
	}
	switch {
	case err == nil:
		return f.problem(second.Line, UnsupportedYAML)
	case !errors.Is(err, io.EOF):
		if i := slices.IndexFunc(splitLines(src), isConflictMarker); i >= 0 {
			return f.problem(i+1, ConflictMarker)
		}
		return f.problem(errorLine(err), InvalidYAML)
	case f.yaml.IsZero():
		return f
	case f.yaml.Content[0].Kind != yaml.MappingNode:
		return f.problem(f.yaml.Content[0].Line, UnsupportedYAML)
	}
	f.keys("", f.yaml.Content[0], lineStarts(src))
	f.endLast(len(src))
	// Only decoding finds a key twice in a mapping.
	if err := f.yaml.Decode(new(any)); err != nil {
		f.problem(errorLine(err), InvalidYAML)
	}
	return f
}

func (f *File) problem(line int, kind ProblemKind) *File {
	f.problems = append(f.problems, Problem{Line: max(line, 1), Kind: kind})
	return f
}

var errorPrefix = regexp.MustCompile(`^yaml: (?:unmarshal errors:\n  )?line (\d+): `)

// errorLine is all that is kept of a parser's error, whose text can quote the
// file.
func errorLine(err error) int {
	n := 0
	if m := errorPrefix.FindStringSubmatch(err.Error()); m != nil {
		n, _ = strconv.Atoi(m[1])
	}
	return n
}

// keys adds an assignment for each key of the mapping n, and of those inside
// it, that holds no further keys. Its key is the path of names.
func (f *File) keys(parent string, n *yaml.Node, lines []int) {
	for i := 0; i < len(n.Content); i += 2 {
		key, v := n.Content[i], n.Content[i+1]
		name, start := joinPath(parent, key.Value), position(f.src, lines, key.Line, 1)
		f.endLast(start)
		if v.Kind == yaml.MappingNode && len(v.Content) > 0 {
			if name == "sops" {
				f.problem(key.Line, EncryptedYAML)
			} else {
				f.keys(name, v, lines)
			}
			continue
		}
		a := Assignment{Key: name, Line: key.Line, start: start, Quote: '"'}
		a.valueStart, a.valueEnd = written(f.src, v, position(f.src, lines, v.Line, v.Column))
		if v.Kind == yaml.AliasNode {
			v = v.Alias
		}
		switch v.Kind {
		case yaml.ScalarNode:
			if v.Tag != "!!str" {
				a.tag = v.Tag
			}
			if v.Tag != "!!null" {
				a.Value = []byte(loaded(v))
			} else if v.Value == "" {
				end := start + len(trimEnding(f.src[start:endOfLine(f.src, start)]))
				a.valueStart = min(a.valueStart, end)
				a.valueEnd = a.valueStart
			}
		default:
			a.Holds = map[yaml.Kind]string{yaml.SequenceNode: "list", yaml.MappingNode: "map"}[v.Kind]
			// Only Diff compares it.
			var held any
			_ = v.Decode(&held)
			a.Value = fmt.Appendf(nil, "%#v", held)
		}
		f.index[name] = append(f.index[name], len(f.assignments))
		f.assignments = append(f.assignments, a)
	}
}

// loaded is the text of the scalar n, decoded where its tag is !!binary.
func loaded(n *yaml.Node) (text string) {
	_ = n.Decode(&text)
	return text
}

// written is where the source has the node n, which the parser places at at.
// The end is 0 when only the next key shows it.
func written(src []byte, n *yaml.Node, at int) (start, end int) {
	switch {
	case n.Style&yaml.DoubleQuotedStyle != 0:
		at += bytes.IndexByte(src[at:], '"') // past an anchor or tag
		return at, closingQuote(src, at+1, '"') + 1
	case n.Style&yaml.SingleQuotedStyle != 0:
		at += bytes.IndexByte(src[at:], '\'')
		for end = at + 1; ; end += 2 {
			end = closingQuote(src, end, '\'')
			if byteAt(src, end+1) != '\'' {
				return at, end + 1
			}
		}
	case n.Kind == yaml.ScalarNode && n.Style == 0 && bytes.HasPrefix(src[at:], []byte(n.Value)):
		return at, at + len(n.Value)
	}
	return at, 0
}

// endLast ends the last assignment, before limit, where the next key starts,
// if its value does not show where it ends. It leaves out the blank lines and
// comments before limit.
func (f *File) endLast(limit int) {
	if len(f.assignments) == 0 || f.assignments[len(f.assignments)-1].end > 0 {
		return
	}
	a := &f.assignments[len(f.assignments)-1]
	indent := skipBlanks(f.src, a.start) - a.start
	a.end = endOfLine(f.src, max(a.valueEnd, a.start))
	for pos := a.end; pos < limit && a.valueEnd == 0; {
		next := endOfLine(f.src, pos)
		text := bytes.TrimLeft(f.src[pos:next], " \t")
		// A # indented past the key can be text of a block.
		comment := bytes.HasPrefix(text, []byte("#")) && next-pos-len(text) <= indent
		if len(trimEnding(text)) > 0 && !comment {
			a.end = next
		}
		pos = next
	}
	statement := bytes.TrimRight(f.src[a.start:a.end], "\r\n")
	a.End = a.Line + lineBreaks(statement)
	if a.valueEnd == 0 {
		a.valueEnd = max(a.start+len(statement), a.valueStart)
	}
}

func joinPath(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "." + name
}

func parentOf(key string) string { return key[:max(strings.LastIndexByte(key, '.'), 0)] }

// yamlBreak is what the parser counts as the end of a line.
var yamlBreak = regexp.MustCompile("\r\n|[\r\n\u0085\u2028\u2029]")

func lineStarts(src []byte) []int {
	starts := []int{0}
	for _, m := range yamlBreak.FindAllIndex(src, -1) {
		starts = append(starts, m[1])
	}
	return starts
}

// position is the byte at the parser's line and column, which counts
// characters.
func position(src []byte, lines []int, line, column int) int {
	at := lines[min(line, len(lines))-1]
	for ; column > 1 && at < len(src); column-- {
		_, n := utf8.DecodeRune(src[at:])
		at += n
	}
	return at
}

var yamlRefusals = map[ProblemKind][2]string{
	ConflictMarker:  {"the file has a Git conflict marker", "mk env diff :2:./<file> :3:./<file> shows the keys the two sides hold differently; settle the conflict by hand if the file holds no secret, or ask the owner"},
	InvalidYAML:     {"the file is not valid YAML, or a mapping in it holds a key twice", "if mk env made the last change, mk env undo <file> reverts it; otherwise fix the line by hand if the file holds no secret, or ask the owner"},
	UnsupportedYAML: {"mk reads only YAML of one document with a mapping at its top level", "use the tools the project has for this file"},
	EncryptedYAML:   {"the file is encrypted with SOPS, so mk can only list its keys", "use sops, as the project documents"},
}

// Readable refuses a YAML file that mk cannot take values from, change, or
// mask.
func (f *File) Readable() error {
	if f.yaml == nil || len(f.problems) == 0 {
		return nil
	}
	p := f.problems[0]
	return &Refused{fmt.Sprintf("%s (line %d)", yamlRefusals[p.Kind][0], p.Line), yamlRefusals[p.Kind][1]}
}

// Resolve is the full key of name. A YAML key is its dotted path; a name
// alone stands for the one mapping that holds values, if there is just one.
func (f *File) Resolve(name string) (string, error) {
	if f.yaml == nil || len(f.index[name]) > 0 || strings.Contains(name, ".") {
		return name, nil
	}
	var candidates []string
	for _, a := range f.assignments {
		if key := joinPath(parentOf(a.Key), name); !slices.Contains(candidates, key) {
			candidates = append(candidates, key)
		}
	}
	switch len(candidates) {
	case 0:
		return name, nil
	case 1:
		return candidates[0], nil
	}
	return "", &Refused{
		"the file's values do not lie in one mapping, so mk cannot tell where " + name + " belongs",
		"name it by its full path: " + strings.Join(slices.DeleteFunc(candidates, func(c string) bool { return c == name }), ", "),
	}
}

func (f *File) setYAML(name string, value []byte) ([]byte, Change, error) {
	key, err := f.Resolve(name)
	if err != nil {
		return nil, Change{}, err
	}
	a, ok := f.Lookup(key)
	switch {
	case !ok:
		return f.addYAML(key, value)
	case a.Holds != "":
		return nil, Change{}, &Refused{key + " holds a " + a.Holds + ", and mk sets only text", "edit the file by hand if it holds no secret, or ask the owner"}
	case a.tag != "!!null" && bytes.Equal(a.Value, value):
		return f.src, Change{Key: key, Action: Unchanged, Line: a.Line}, nil
	}
	text := a.render(f.src, value)
	if a.valueStart > 0 && f.src[a.valueStart-1] == ':' {
		text = append([]byte{' '}, text...)
	}
	out := splice(f.src, a.valueStart, a.valueEnd, text)
	return out, Change{Key: key, Action: Replaced, Line: a.Line}, f.verify(out, []string{key}, value)
}

func (f *File) addYAML(key string, value []byte) ([]byte, Change, error) {
	parent := parentOf(key)
	var after *Assignment
	for i := range f.assignments {
		if parentOf(f.assignments[i].Key) == parent {
			after = &f.assignments[i]
		}
	}
	if after == nil {
		return nil, Change{}, &Refused{
			key + " would be the first value of its mapping, and mk adds a key only beside others",
			"check the path with mk env list, or add the mapping and a first key by hand",
		}
	}
	line := slices.Concat(f.src[after.start:skipBlanks(f.src, after.start)], []byte(strings.TrimPrefix(key[len(parent):], ".")+": "), quoteYAML(value, 0), f.lineEnding())
	if !endsLine(f.src[:after.end]) {
		line = slices.Concat(f.lineEnding(), line)
	}
	out := splice(f.src, after.end, after.end, line)
	return out, Change{Key: key, Action: Added, Line: after.End + 1}, f.verify(out, []string{key}, value)
}

func (f *File) unsetYAML(names []string) ([]byte, []Change, error) {
	var keys []string
	for _, name := range names {
		key, err := f.Resolve(name)
		if err != nil {
			return nil, nil, err
		}
		keys = append(keys, key)
	}
	out, changes := f.without(keys)
	return out, changes, f.verify(out, keys, nil)
}

// verify refuses an edit after which a loader reads anything else than
// before at another key than keys, or not value at them. That covers what
// the edit itself does not look at, such as anchors other keys refer to.
func (f *File) verify(out []byte, keys []string, value []byte) error {
	var was, is any
	after := parseYAML(out)
	_ = f.yaml.Decode(&was)
	same := after.yaml.Decode(&is) == nil && after.Readable() == nil
	for _, key := range keys {
		names := strings.Split(key, ".")
		drop(was, names)
		drop(is, names)
		a, ok := after.Lookup(key)
		same = same && ok == (value != nil) && bytes.Equal(a.Value, value)
	}
	if same && reflect.DeepEqual(was, is) {
		return nil
	}
	return &Refused{
		"mk cannot change " + strings.Join(keys, ", ") + " without changing something else in the file",
		"another key can share the value through an anchor, or the mapping can be in braces or left without a key; edit the file by hand if it holds no secret, or ask the owner",
	}
}

func drop(tree any, names []string) {
	m, ok := tree.(map[string]any)
	switch {
	case !ok:
	case len(names) == 1:
		delete(m, names[0])
	default:
		drop(m[names[0]], names[1:])
	}
}

// yamlScalars calls add with every scalar value, as a program loads it and
// as the file writes it, which a diff of the file prints.
func (f *File) yamlScalars(add func([]byte)) {
	var scalars []*yaml.Node
	keys := map[*yaml.Node]bool{}
	var visit func(*yaml.Node)
	visit = func(n *yaml.Node) {
		if n.Kind == yaml.ScalarNode {
			scalars = append(scalars, n)
		}
		for i, c := range n.Content {
			keys[c] = n.Kind == yaml.MappingNode && i%2 == 0
			visit(c)
		}
	}
	visit(f.yaml)
	lines, next := lineStarts(f.src), len(f.src)
	for _, n := range slices.Backward(scalars) {
		at := position(f.src, lines, n.Line, n.Column)
		start, end := written(f.src, n, at)
		if end == 0 {
			end = max(next, start)
		}
		next = at
		if keys[n] {
			continue
		}
		if name, value, ok := strings.Cut(loaded(n), "="); ok && ValidKey(name) {
			add([]byte(value)) // of - NAME=value, as compose files write it
		}
		for _, text := range [][]byte{[]byte(loaded(n)), bytes.Trim(f.src[start:end], `'"`)} {
			add(text)
			for _, line := range splitLines(text) {
				add(bytes.TrimSpace(line))
			}
		}
	}
}

// plainNumber is a number short enough that a Helm template, which reads it
// as a float, prints it as written: 1048576 comes out as 1.048576e+06.
var plainNumber = regexp.MustCompile(`^-?(0|[1-9][0-9]{0,5})(\.[0-9]{1,6})?$`)

// render keeps the quotes of the value it replaces, and an unquoted boolean
// or number where value is one too.
func (a Assignment) render(src, value []byte) []byte {
	switch quote := byteAt(src, a.valueStart); {
	case quote == '"':
		return quoteYAML(value, yaml.DoubleQuotedStyle)
	case quote == '\'':
		return quoteYAML(value, yaml.SingleQuotedStyle)
	case a.tag == "!!bool" && (string(value) == "true" || string(value) == "false"),
		(a.tag == "!!int" || a.tag == "!!float") && plainNumber.Match(value):
		return value
	}
	return quoteYAML(value, 0)
}

// quoteYAML is value as text on one line, in quotes of style or, without
// one, where a loader would take it for something else.
func quoteYAML(value []byte, style yaml.Style) []byte {
	var text any = string(value)
	if bytes.ContainsRune(value, '\n') {
		style = yaml.DoubleQuotedStyle
	}
	if style != 0 {
		text = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: string(value), Style: style}
	}
	out, _ := yaml.Marshal(text) // verify refuses what it cannot write
	return bytes.TrimSuffix(out, []byte("\n"))
}
