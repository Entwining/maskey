package envfile

import (
	"bytes"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// minMasked is the length below which Masks leaves a value visible: masking
// values such as 1 or true would make output unreadable.
const minMasked = 8

// Origin is the scheme, host, and port of a URL value, which every reading
// of a must agree on. It gives nothing when an @ follows the authority,
// since a password with an unescaped /, ?, or # would put part of itself
// in the host.
func Origin(a Assignment) (string, bool) {
	origin, ok := originOf(a.Value)
	if !ok {
		return "", false
	}
	for _, r := range a.Alternates {
		if o, ok := originOf(r); !ok || o != origin {
			return "", false
		}
	}
	return origin, true
}

// originOf reads scheme://[userinfo@]host[:port] from the start of value.
func originOf(value []byte) (string, bool) {
	s := string(value)
	scheme, rest, ok := strings.Cut(s, "://")
	if !ok || !validScheme(scheme) {
		return "", false
	}
	authority := rest
	tail := ""
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		authority, tail = rest[:i], rest[i:]
	}
	if strings.Contains(tail, "@") {
		return "", false
	}
	if i := strings.LastIndexByte(authority, '@'); i >= 0 {
		authority = authority[i+1:]
	}
	host, port := authority, ""
	if i := strings.LastIndexByte(authority, ':'); i >= 0 && !strings.HasSuffix(authority, "]") {
		host, port = authority[:i], authority[i+1:]
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || port[0] == '+' {
			return "", false
		}
	}
	if !validHost(host) {
		return "", false
	}
	if port != "" {
		host += ":" + port
	}
	return scheme + "://" + host, true
}

func validScheme(s string) bool {
	for i, c := range []byte(s) {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z':
		case i > 0 && ('0' <= c && c <= '9' || c == '+' || c == '.' || c == '-'):
		default:
			return false
		}
	}
	return s != ""
}

func validHost(s string) bool {
	if inner, ok := strings.CutPrefix(s, "["); ok {
		addr, err := netip.ParseAddr(strings.TrimSuffix(inner, "]"))
		return strings.HasSuffix(inner, "]") && err == nil && addr.Is6() && addr.Zone() == ""
	}
	for _, c := range []byte(s) {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '.', c == '-':
		default:
			return false
		}
	}
	return s != ""
}

// Masks are the values to mask in the output of a program that loads f:
// every reading of every line any loader takes for an assignment, past a
// quote that does not close too, and the password of a URL raw and
// percent-decoded. It leaves out values shorter than 8 bytes and bare
// origins, which list prints anyway. Of a YAML file it takes every scalar
// of every document as well.
func Masks(f *File) [][]byte {
	var out [][]byte
	seen := map[string]bool{}
	add := func(v []byte) {
		if len(v) >= minMasked && !seen[string(v)] {
			seen[string(v)] = true
			out = append(out, v)
		}
	}
	sources := [][]byte{f.src}
	if bytes.IndexByte(bytes.ReplaceAll(f.src, []byte("\r\n"), nil), '\r') >= 0 {
		// Node removes every CR before it parses.
		sources = append(sources, bytes.ReplaceAll(f.src, []byte("\r"), nil))
	}
	reading := func(r []byte) {
		if !bareOrigin(r) {
			add(r)
		}
		for _, password := range passwords(r) {
			add(password)
			if decoded, err := url.PathUnescape(string(password)); err == nil {
				add([]byte(decoded))
			}
		}
	}
	if f.yaml != nil {
		f.yamlScalars(reading)
	}
	// For YAML too: a block of text can hold assignments.
	for _, src := range sources {
		for _, a := range parse(src, true).assignments {
			for _, r := range append([][]byte{a.Value}, a.Alternates...) {
				reading(r)
			}
		}
	}
	return out
}

// bareOrigin reports whether value is a URL with nothing but an origin and
// an optional /.
func bareOrigin(value []byte) bool {
	origin, ok := originOf(value)
	if !ok {
		return false
	}
	rest := strings.TrimPrefix(string(value), origin)
	return (rest == "" || rest == "/") && !bytes.Contains(value, []byte("@"))
}

// passwords are what could be the password of a URL value: the text after
// the first : of the userinfo, taking each @ as the userinfo's end, since a
// password may hold an unescaped @, /, or ?.
func passwords(value []byte) [][]byte {
	_, rest, ok := bytes.Cut(value, []byte("://"))
	if !ok {
		return nil
	}
	var out [][]byte
	for i, c := range rest {
		if c != '@' {
			continue
		}
		if _, password, ok := bytes.Cut(rest[:i], []byte(":")); ok && len(password) > 0 {
			out = append(out, password)
		}
	}
	return out
}

func containsBytes(list [][]byte, v []byte) bool {
	for _, l := range list {
		if bytes.Equal(l, v) {
			return true
		}
	}
	return false
}
