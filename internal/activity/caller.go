package activity

import (
	"cmp"
	"math"
	"os"
	"strings"
	"unicode/utf8"
)

// Bounds that keep a record far below the size one write appends whole.
const (
	maxAncestors = 8
	maxPath      = 256
)

const launchdPID = 1

// process is what the kernel reports of one process.
type process struct {
	parent int
	// start orders processes by when they started.
	start int64
	// path is the executable's path, empty when the kernel withholds it;
	// name is the kernel's short name for it.
	path, name string
}

// Invoker describes the program that started process pid, which acts for
// it, and pid's controlling terminal.
func Invoker(pid int) Caller {
	c := invoker(pid, lookup)
	c.TTY = terminal(pid)
	return c
}

// Process describes process pid itself, which acts for the person using it,
// as Maskey's window does.
func Process(pid int) Caller {
	c := lineage(pid, math.MaxInt64, lookup)
	c.TTY = terminal(pid)
	return c
}

// Self describes this process.
func Self() Caller { return Process(os.Getpid()) }

func invoker(pid int, lookup func(int) (process, bool)) Caller {
	p, ok := lookup(pid)
	if !ok {
		return Caller{Chain: []string{}}
	}
	return lineage(p.parent, p.start, lookup)
}

// lineage describes pid, which started no later than notAfter, and its
// ancestors. An ancestor that started after its child holds a pid reused
// since the child's parent exited, and ends the chain, as launchd does.
func lineage(pid int, notAfter int64, lookup func(int) (process, bool)) Caller {
	c := Caller{Chain: []string{}}
	p, ok := lookup(pid)
	if !ok || p.start > notAfter {
		return c
	}
	c.Exe = cmp.Or(p.path, p.name)
	for len(c.Chain) < maxAncestors && p.parent > launchdPID {
		parent, ok := lookup(p.parent)
		if !ok || parent.start > p.start {
			break
		}
		c.Chain = append(c.Chain, cmp.Or(parent.path, parent.name))
		p = parent
	}
	if p.parent > launchdPID {
		// A partial chain cannot identify a repeat of a confirmed use.
		c.Chain = append(c.Chain, "")
	}
	return c
}

// Programs is the full identity for confirmation. An empty path marks
// a gap, including a path that would not survive the window's JSON input.
func (c Caller) Programs() []string {
	paths := append([]string{c.Exe}, c.Chain...)
	for i, path := range paths {
		if !utf8.ValidString(path) {
			paths[i] = ""
		}
	}
	return paths
}

// Only the log shortens a path. Keep the head, which names the app bundle.
func logged(program string) string {
	if len(program) <= maxPath {
		return program
	}
	return strings.ToValidUTF8(program[:maxPath], "")
}
