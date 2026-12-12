package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Entwining/maskey/internal/store"
	"github.com/Entwining/maskey/internal/store/storetest"
)

// A secret goes only into an env file Git ignores, or one no repository
// holds; text that is not secret goes anywhere.
func TestEnvSetTargets(t *testing.T) {
	h := newHarness(t)
	dir := repo(t)
	tracked := filepath.Join(dir, ".env.dev")
	writeEnv(t, tracked, "A=1\n")
	gitIn(t, dir, "add", ".env.dev", ".gitignore")
	gitIn(t, dir, "commit", "-q", "-m", "synthetic")
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		file, kind string
		code       int
	}{
		{tracked, "not_ignored", 18},
		{filepath.Join(dir, ".env.untracked"), "not_ignored", 18},
		{filepath.Join(dir, "prod.env"), "invalid", 2},
		{filepath.Join(dir, ".env.example"), "invalid", 2},
		{filepath.Join(dir, "missing", ".env"), "not_found", 3},
		{filepath.Join(outside, ".env"), "", 0},
		{filepath.Join(dir, ".env.local"), "", 0},
	} {
		outcome, _, stderr := h.run(t, "synthetic-secret\n", "env", "set", test.file, "K", "--stdin")
		if outcome.Code != test.code || errorKind(stderr) != test.kind && test.kind != "" {
			t.Errorf("%s: %+v %s", test.file, outcome, stderr)
		}
		if test.kind != "" && (strings.Contains(stderr, "mk list") || strings.Contains(stderr, "mk doctor") || !strings.Contains(stderr, "mk: hint: ")) {
			t.Errorf("%s: the error's hint %q", test.file, stderr)
		}
	}
	// The hint names the file's own repository, wherever mk runs.
	if _, _, stderr := h.run(t, "synthetic-secret\n", "env", "set", filepath.Join(dir, ".env.untracked"), "K", "--stdin"); !strings.Contains(stderr, "/.env.untracked to the file git -C "+dir+" rev-parse --path-format=absolute") {
		t.Errorf("the hint for an untracked file: %s", stderr)
	}
	// The line it names ignores a file in a subdirectory.
	sub := filepath.Join(dir, "app with space")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(sub, ".env.untracked")
	_, _, stderr := h.run(t, "synthetic-secret\n", "env", "set", nested, "K", "--stdin")
	if !strings.Contains(stderr, "add the line /app with space/.env.untracked to the file git -C '"+sub+"' rev-parse") {
		t.Fatalf("the hint for a file in a subdirectory: %s", stderr)
	}
	exclude, err := exec.Command("git", "-C", dir, "rev-parse", "--path-format=absolute", "--git-path", "info/exclude").Output()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(strings.TrimSpace(string(exclude)), []byte("/app with space/.env.untracked\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if outcome, _, stderr := h.run(t, "synthetic-secret\n", "env", "set", nested, "K", "--stdin"); outcome.Code != 0 || !strings.Contains(stderr, "mk env undo '"+nested+"'") {
		t.Fatalf("after following the hint: %+v %s", outcome, stderr)
	}
	if readEnv(t, tracked) != "A=1\n" {
		t.Fatal("a secret went into a tracked file")
	}
	if readEnv(t, filepath.Join(dir, ".env.local")) != "K=synthetic-secret\n" {
		t.Fatal("the ignored file did not get the secret")
	}
	if outcome, _, stderr := h.run(t, "", "env", "set", tracked, "ORIGIN", "--value", "https://api.example.test"); outcome.Code != 0 || readEnv(t, tracked) != "A=1\nORIGIN=https://api.example.test\n" {
		t.Fatalf("--value: %+v %s", outcome, stderr)
	}
}

// hookedReads calls before ahead of each read of the store.
type hookedReads struct {
	*storetest.Backend
	before func()
}

func (b hookedReads) Read(ctx context.Context, accounts []string) (map[string]store.Stored, error) {
	b.before()
	return b.Backend.Read(ctx, accounts)
}

// A secret goes into a file only while Git ignores it, and undo restores
// a file that held secrets only while it does.
func TestEnvKeepsSecretsOutOfTrackedFiles(t *testing.T) {
	h := newHarness(t)
	dir := repo(t)
	file := filepath.Join(dir, ".env.local")
	writeEnv(t, file, "A=1\n")
	h.set(t, "app/S")
	// Git starts tracking the file while mk reads the entry.
	h.store = store.New(hookedReads{h.backend, func() { gitIn(t, dir, "add", "-f", ".env.local") }}, nil)
	outcome, _, stderr := h.run(t, "", "env", "set", file, "S", "--entry", "app/S")
	if outcome.Code != 18 || errorKind(stderr) != "not_ignored" || readEnv(t, file) != "A=1\n" {
		t.Fatalf("a secret written into a file Git started tracking: %+v", outcome)
	}
	gitIn(t, dir, "rm", "-q", "--cached", ".env.local")

	if outcome, _, stderr := h.run(t, "synthetic-secret", "env", "set", file, "S", "--stdin"); outcome.Code != 0 {
		t.Fatalf("set: %+v %s", outcome, stderr)
	}
	if outcome, _, stderr := h.run(t, "", "env", "unset", file, "S"); outcome.Code != 0 {
		t.Fatalf("unset: %+v %s", outcome, stderr)
	}
	gitIn(t, dir, "add", "-f", ".env.local")
	outcome, _, stderr = h.run(t, "", "env", "undo", file)
	if outcome.Code != 18 || errorKind(stderr) != "not_ignored" || strings.Contains(readEnv(t, file), "S=") {
		t.Fatalf("undo restored a secret into a tracked file: %+v", outcome)
	}
	gitIn(t, dir, "rm", "-q", "--cached", ".env.local")
	if outcome, _, stderr := h.run(t, "", "env", "undo", file); outcome.Code != 0 || !strings.Contains(readEnv(t, file), "S=") {
		t.Fatalf("undo once Git ignores the file again: %+v %s", outcome, stderr)
	}

	// An edit of a file whose status Git cannot give is guarded too.
	broken := t.TempDir()
	writeEnv(t, filepath.Join(broken, ".git"), "gitdir: "+filepath.Join(broken, "missing")+"\n")
	brokenFile := filepath.Join(broken, ".env.local")
	writeEnv(t, brokenFile, "S=synthetic-secret\n")
	if outcome, _, stderr := h.run(t, "", "env", "unset", brokenFile, "S"); outcome.Code != 0 {
		t.Fatalf("unset where Git fails: %+v %s", outcome, stderr)
	}
	if outcome, _, stderr := h.run(t, "", "env", "undo", brokenFile); errorKind(stderr) != "prerequisite" || readEnv(t, brokenFile) != "" {
		t.Fatalf("undo where Git cannot say whether it tracks the file: %+v", outcome)
	}

	// An edit of a file Git tracked all along still undoes.
	tracked := filepath.Join(dir, ".env.dev")
	writeEnv(t, tracked, "A=1\n")
	gitIn(t, dir, "add", ".env.dev")
	if outcome, _, stderr := h.run(t, "", "env", "set", tracked, "B", "--value", "2"); outcome.Code != 0 {
		t.Fatalf("set --value: %+v %s", outcome, stderr)
	}
	if outcome, _, stderr := h.run(t, "", "env", "undo", tracked); outcome.Code != 0 || readEnv(t, tracked) != "A=1\n" {
		t.Fatalf("undo of an edit of a tracked file: %+v %s", outcome, stderr)
	}

	// Nor does undo put back what an untracked file held once Git tracks it.
	untracked := filepath.Join(dir, ".env.staging")
	writeEnv(t, untracked, "S=synthetic-secret\n")
	if outcome, _, stderr := h.run(t, "", "env", "unset", untracked, "S"); outcome.Code != 0 {
		t.Fatalf("unset in an untracked file: %+v %s", outcome, stderr)
	}
	gitIn(t, dir, "add", ".env.staging")
	if outcome, _, stderr := h.run(t, "", "env", "undo", untracked); errorKind(stderr) != "not_ignored" || readEnv(t, untracked) != "" {
		t.Fatalf("undo restored an untracked file's bytes into a tracked file: %+v", outcome)
	}
	// A record an older mk wrote, without a status, counts as one of an
	// ignored file.
	if err := undoCheck(context.Background(), untracked)(""); !store.IsKind(err, kindNotIgnored) {
		t.Fatalf("undo of a record without a status into a tracked file: %v", err)
	}
}

// list asks Git about the files of one directory together.
func TestEnvListAsksGitOnce(t *testing.T) {
	h := newHarness(t)
	dir := repo(t)
	t.Chdir(dir)
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin, calls := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	writeEnv(t, filepath.Join(bin, "git"), "#!/bin/sh\necho >> "+calls+"\nexec "+real+" \"$@\"\n")
	if err := os.Chmod(filepath.Join(bin, "git"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, name := range []string{".env.a", ".env.b", ".env.c", ".env.local"} {
		writeEnv(t, name, "A=1\n")
	}
	outcome, stdout, stderr := h.run(t, "", "env", "list", "--json")
	if outcome.Code != 0 || strings.Count(stdout, `"untracked"`) != 3 || strings.Count(stdout, `"ignored"`) != 1 {
		t.Fatalf("%+v %s", outcome, stderr)
	}
	if n := strings.Count(readEnv(t, calls), "\n"); n != 2 {
		t.Fatalf("list ran git %d times", n)
	}
}
