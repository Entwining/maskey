package cli

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Entwining/maskey/internal/store"
)

// repo is a synthetic Git repository that ignores .env.local, with git's
// own configuration kept out.
func repo(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, v := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(v, "synthetic@example.test")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "init", "-q", "-b", "main")
	writeEnv(t, filepath.Join(dir, ".gitignore"), ".env.local\n")
	return dir
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %q: %v %s", args, err, output)
	}
}

func writeEnv(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readEnv(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// noValue fails if output holds any of the synthetic values, without
// printing it.
func noValue(t *testing.T, output string, values ...string) {
	t.Helper()
	for _, v := range values {
		if strings.Contains(output, v) {
			t.Fatal("a value reached the output")
		}
	}
}

func TestEnvList(t *testing.T) {
	h := newHarness(t)
	dir := repo(t)
	t.Chdir(dir)
	writeEnv(t, ".env.local", "DATABASE_URL=postgres://user:synthetic-pw@db.example.test:5432/app\n"+
		"EMPTY=\n"+
		"KEY: synthetic-colon\n"+
		"PEM=-----BEGIN PRIVATE KEY-----\nSyntheticKeyLine==\n-----END PRIVATE KEY-----\n"+
		"EMPTY=synthetic-later\n")
	outcome, stdout, stderr := h.run(t, "", "env", "list")
	want := ".env.local  ignored\n" +
		"  1    DATABASE_URL  set  postgres://db.example.test:5432\n" +
		"  2,7  EMPTY         set\n" +
		"  3    -             not an assignment\n" +
		"  4    PEM           set\n" +
		"  5    -             not an assignment\n" +
		"  6    -             not an assignment\n"
	if outcome.Code != 0 || stdout != want || stderr != "" {
		t.Fatalf("%+v\n%s\nwant\n%s%s", outcome, stdout, want, stderr)
	}
	noValue(t, stdout, "synthetic", "Synthetic")

	_, stdout, _ = h.run(t, "", "env", "list", "--json", ".env.local", "missing.env")
	files := decode(t, stdout)["files"].([]any)
	if len(files) != 2 || files[1].(map[string]any)["status"] != "missing" {
		t.Fatalf("%s", stdout)
	}
	noValue(t, stdout, "synthetic", "Synthetic")
}

func TestEnvSetFromAnEntry(t *testing.T) {
	h := newHarness(t)
	h.set(t, "stripe/STRIPE_KEY")
	dir := repo(t)
	file := filepath.Join(dir, ".env.local")
	writeEnv(t, file, "# keep\nexport STRIPE_KEY = old # note\nOTHER=1\n")

	outcome, stdout, stderr := h.run(t, "", "env", "set", file, "STRIPE_KEY", "--entry", "stripe/STRIPE_KEY")
	if outcome.Code != 0 || stdout != "replaced STRIPE_KEY in "+file+" (line 2)\n" || !strings.Contains(stderr, "mk env undo "+file) {
		t.Fatalf("%+v %q %q", outcome, stdout, stderr)
	}
	if got := readEnv(t, file); got != "# keep\nexport STRIPE_KEY = synthetic-stripe/STRIPE_KEY # note\nOTHER=1\n" {
		t.Fatalf("file %q", got)
	}
	outcome, stdout, _ = h.run(t, "", "env", "set", "--json", file, "STRIPE_KEY", "--entry", "stripe/STRIPE_KEY")
	result := decode(t, stdout)["results"].([]any)[0].(map[string]any)
	if outcome.Code != 0 || result["action"] != "unchanged" || result["line"] != 2.0 {
		t.Fatalf("%+v %s", outcome, stdout)
	}
	noValue(t, stdout+stderr, "synthetic")

	if outcome, stdout, _ := h.run(t, "", "env", "undo", file); outcome.Code != 0 || !strings.HasPrefix(stdout, "restored ") || readEnv(t, file) != "# keep\nexport STRIPE_KEY = old # note\nOTHER=1\n" {
		t.Fatalf("undo: %+v %s", outcome, stdout)
	}
	if outcome, stdout, _ := h.run(t, "", "env", "clean", file); outcome.Code != 0 || stdout != "cleaned 0 backups of "+file+"\n" {
		t.Fatalf("clean: %+v %q", outcome, stdout)
	}
	// A store that fails gets a hint that probes no other store.
	h.backend.Before = func(string, string) error {
		return &store.Error{Kind: store.KindPrerequisite, Message: "synthetic prerequisite"}
	}
	if outcome, _, stderr := h.run(t, "", "env", "set", file, "STRIPE_KEY", "--entry", "stripe/STRIPE_KEY"); outcome.Code != 6 || strings.Contains(stderr, "mk doctor") || !strings.Contains(stderr, "mk: hint: ") {
		t.Fatalf("a failed store: %+v %s", outcome, stderr)
	}
}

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

// A relative path is checked from the file's own directory and backed up
// under the file, wherever mk runs.
func TestEnvRelativePaths(t *testing.T) {
	h := newHarness(t)
	dir := repo(t)
	app := filepath.Join(dir, "app")
	if err := os.Mkdir(app, 0o700); err != nil {
		t.Fatal(err)
	}
	writeEnv(t, filepath.Join(app, ".env.dev"), "A=1\n")
	gitIn(t, dir, "add", "app/.env.dev")
	t.Chdir(app)
	if outcome, _, stderr := h.run(t, "synthetic-secret\n", "env", "set", ".env.dev", "K", "--stdin"); outcome.Code != 18 {
		t.Fatalf("a tracked file named relatively: %+v %s", outcome, stderr)
	}
	other, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{dir, other} {
		writeEnv(t, filepath.Join(d, ".env.local"), "A=1\n")
		t.Chdir(d)
		if outcome, _, stderr := h.run(t, "", "env", "set", ".env.local", "B", "--value", "2"); outcome.Code != 0 {
			t.Fatalf("%+v %s", outcome, stderr)
		}
	}
	t.Chdir(dir)
	if outcome, _, stderr := h.run(t, "", "env", "undo", ".env.local"); outcome.Code != 0 || readEnv(t, filepath.Join(dir, ".env.local")) != "A=1\n" {
		t.Fatalf("undo: %+v %s", outcome, stderr)
	}
	if readEnv(t, filepath.Join(other, ".env.local")) != "A=1\nB=2\n" {
		t.Fatal("undo changed the file of the same name in another directory")
	}
}

// --generate leaves a key that is set alone, without a backup.
func TestEnvSetGenerate(t *testing.T) {
	h := newHarness(t)
	file := filepath.Join(repo(t), ".env.local")
	outcome, stdout, _ := h.run(t, "", "env", "set", file, "SECRET", "--generate", "32")
	first := readEnv(t, file)
	if outcome.Code != 0 || !strings.HasPrefix(stdout, "added SECRET to ") || len(first) != len("SECRET=")+64+1 {
		t.Fatalf("%+v %s", outcome, stdout)
	}
	if err := os.RemoveAll(filepath.Join(h.home, "Library")); err != nil {
		t.Fatal(err)
	}
	outcome, stdout, _ = h.run(t, "", "env", "set", file, "SECRET", "--generate", "32")
	if outcome.Code != 0 || !strings.HasPrefix(stdout, "unchanged SECRET") || readEnv(t, file) != first {
		t.Fatalf("%+v %s", outcome, stdout)
	}
	if _, err := os.Stat(filepath.Join(h.home, "Library")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("an unchanged key changed the backup directory")
	}
	if outcome, _, _ := h.run(t, "", "env", "set", file, "SECRET", "--generate", "8"); outcome.Code != 2 {
		t.Fatal("8 bytes were generated")
	}
	writeEnv(t, file, "SECRET=synthetic\nOTHER=\"unclosed\n")
	if outcome, _, _ := h.run(t, "", "env", "set", file, "SECRET", "--generate", "32"); outcome.Code != 2 {
		t.Fatalf("a file with an unclosed quote: %+v", outcome)
	}
}

func TestEnvSetFromAnotherFile(t *testing.T) {
	h := newHarness(t)
	dir := repo(t)
	writeEnv(t, filepath.Join(dir, "api.env"), "DATABASE_URL='synthetic url'\n")
	file := filepath.Join(dir, ".env.local")
	outcome, _, stderr := h.run(t, "", "env", "set", file, "API_DATABASE_URL", "--from", filepath.Join(dir, "api.env"), "--key", "DATABASE_URL")
	if outcome.Code != 0 || readEnv(t, file) != "API_DATABASE_URL='synthetic url'\n" {
		t.Fatalf("%+v %s", outcome, stderr)
	}
	outcome, _, stderr = h.run(t, "", "env", "set", file, "MISSING", "--from", filepath.Join(dir, "api.env"))
	if outcome.Code != 3 || !strings.Contains(stderr, "mk env list ") {
		t.Fatalf("%+v %s", outcome, stderr)
	}
	if outcome, _, stderr := h.run(t, "", "env", "set", file, "API.URL", "--value", "x"); outcome.Code != 2 {
		t.Fatalf("a key with a dot: %+v %s", outcome, stderr)
	}
	if outcome, _, stderr := h.run(t, "synthetic-secret\n", "env", "set", file, "S", "--stdin=false"); errorKind(stderr) != "usage" || strings.Contains(readEnv(t, file), "S=") {
		t.Fatalf("--stdin=false: %+v", outcome)
	}
	// A key pasted without quotes is read whole or not at all.
	pasted := filepath.Join(dir, "pasted.env")
	writeEnv(t, pasted, "PEM=-----BEGIN PRIVATE KEY-----\nSyntheticKeyLine==\n-----END PRIVATE KEY-----\n")
	for _, args := range [][]string{{"env", "set", file, "PEM", "--from", pasted}, {"set", "--from", pasted, "app/PEM"}} {
		if outcome, _, stderr := h.run(t, "", args...); errorKind(stderr) != "invalid" {
			t.Fatalf("%q: %+v %s", args, outcome, stderr)
		}
	}
	// A value given as --key by mistake is not repeated.
	outcome, _, stderr = h.run(t, "", "env", "set", file, "K", "--from", filepath.Join(dir, "api.env"), "--key", "synthetic value")
	if outcome.Code != 2 || strings.Contains(stderr, "synthetic") {
		t.Fatalf("an invalid --key: %+v", outcome)
	}
}

func TestEnvSetRefusesSSHEntries(t *testing.T) {
	h := newHarness(t)
	h.backend.Put("app/DEPLOY_SSH_KEY", []byte("synthetic"))
	file := filepath.Join(repo(t), ".env.local")
	outcome, _, stderr := h.run(t, "", "env", "set", file, "KEY", "--entry", "app/DEPLOY_SSH_KEY")
	if outcome.Code != 2 || !strings.Contains(stderr, "kind ssh goes into no file") {
		t.Fatalf("%+v %s", outcome, stderr)
	}
	if _, err := os.Stat(file); err == nil {
		t.Fatal("the file was created")
	}
}

func TestEnvUnsetAndSplit(t *testing.T) {
	h := newHarness(t)
	file := filepath.Join(repo(t), ".env.local")
	writeEnv(t, file, "A=1\nB=fooC=bar\nA=2\n")
	outcome, stdout, _ := h.run(t, "", "env", "split", file, "C")
	if outcome.Code != 0 || readEnv(t, file) != "A=1\nB=foo\nC=bar\nA=2\n" || !strings.Contains(stdout, "from the line of B") {
		t.Fatalf("split: %+v %s", outcome, stdout)
	}
	outcome, stdout, _ = h.run(t, "", "env", "unset", file, "A", "Z")
	if outcome.Code != 0 || readEnv(t, file) != "B=foo\nC=bar\n" || !strings.Contains(stdout, "unchanged Z") {
		t.Fatalf("unset: %+v %s", outcome, stdout)
	}
	if outcome, _, stderr := h.run(t, "", "env", "split", file, "C"); outcome.Code != 3 || strings.Contains(stderr, "mk list") {
		t.Fatalf("split without a glued key: %+v %s", outcome, stderr)
	}
}

func TestEnvDiff(t *testing.T) {
	h := newHarness(t)
	dir := repo(t)
	file := filepath.Join(dir, ".env.dev")
	writeEnv(t, file, "A=synthetic-1\nB=synthetic-2\n")
	gitIn(t, dir, "add", ".env.dev")
	gitIn(t, dir, "commit", "-q", "-m", "synthetic")
	writeEnv(t, file, "A=synthetic-changed\n# note\nC=synthetic-3\n")
	outcome, stdout, stderr := h.run(t, "", "env", "diff", file)
	want := "A  changed  line 1\nC  added    line 3\nB  removed  was line 2\nother lines differ\n"
	if outcome.Code != 0 || stdout != want {
		t.Fatalf("%+v\n%s%s", outcome, stdout, stderr)
	}
	// A Git source is read in the current directory.
	t.Chdir(dir)
	outcome, stdout, _ = h.run(t, "", "env", "diff", "--json", "HEAD:.env.dev", file)
	if outcome.Code != 0 || len(decode(t, stdout)["keys"].([]any)) != 3 {
		t.Fatalf("%+v %s", outcome, stdout)
	}
	noValue(t, stdout, "synthetic")

	// An object Git cannot read is no missing version.
	object, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD:.env.dev").Output()
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimSpace(string(object))
	if err := os.Remove(filepath.Join(dir, ".git", "objects", id[:2], id[2:])); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{file}, {"HEAD:.env.dev", file}} {
		if outcome, stdout, stderr := h.run(t, "", append([]string{"env", "diff"}, args...)...); errorKind(stderr) != "prerequisite" || stdout != "" {
			t.Fatalf("%q with an unreadable HEAD: %+v %s", args, outcome, stdout)
		}
	}
	if outcome, _, stderr := h.run(t, "", "env", "diff", "HEAD:.env.none", file); errorKind(stderr) != "not_found" {
		t.Fatalf("a path HEAD lacks: %+v %s", outcome, stderr)
	}
	// A quote that never closes hides the keys after it.
	unclosed := filepath.Join(dir, "unclosed.env")
	writeEnv(t, unclosed, "A=\"synthetic\nC=synthetic-3\n")
	if outcome, stdout, stderr := h.run(t, "", "env", "diff", unclosed, file); errorKind(stderr) != "invalid" || stdout != "" {
		t.Fatalf("a source with an unclosed quote: %+v %s", outcome, stdout)
	}
}

// list leaves out only the files mk env stages.
func TestEnvListStagedFiles(t *testing.T) {
	h := newHarness(t)
	t.Chdir(t.TempDir())
	writeEnv(t, ".env.dev.tmp", "A=1\n")
	writeEnv(t, ".env.dev.mk-0123456789abcdef.tmp", "A=1\n")
	if outcome, stdout, _ := h.run(t, "", "env", "list"); outcome.Code != 0 || !strings.HasPrefix(stdout, ".env.dev.tmp  outside\n") || strings.Contains(stdout, ".mk-") {
		t.Fatalf("%+v %s", outcome, stdout)
	}
}

// resolve rebuilds a conflicted file from stage 2 and stage 3's changes,
// and needs a side for a key both changed.
func TestEnvResolve(t *testing.T) {
	h := newHarness(t)
	dir := repo(t)
	file := filepath.Join(dir, ".env.dev")
	writeEnv(t, file, "A=base\nB=base\nC=base\n")
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-q", "-m", "base")
	gitIn(t, dir, "checkout", "-q", "-b", "side")
	writeEnv(t, file, "A=base\nB=side\nC=side\nN=side\n")
	gitIn(t, dir, "commit", "-q", "-am", "side")
	gitIn(t, dir, "checkout", "-q", "main")
	writeEnv(t, file, "A=main\nB=base\nC=main\n")
	gitIn(t, dir, "commit", "-q", "-am", "main")
	if err := exec.Command("git", "-C", dir, "merge", "-q", "side").Run(); err == nil {
		t.Fatal("the merge did not conflict")
	}

	outcome, stdout, stderr := h.run(t, "", "env", "resolve", "--json", file)
	body := decode(t, stderr)["error"].(map[string]any)
	if outcome.Code != 5 || stdout != "" || body["kind"] != "conflict" || len(body["keys"].([]any)) != 1 || body["stages"].(map[string]any)["2"] != "HEAD" {
		t.Fatalf("%+v %s", outcome, stderr)
	}
	outcome, stdout, stderr = h.run(t, "", "env", "resolve", file, "--take", "C=3")
	if outcome.Code != 0 || readEnv(t, file) != "A=main\nB=side\nC=side\nN=side\n" || !strings.Contains(stderr, "git add -- "+file) {
		t.Fatalf("%+v %s %s", outcome, stdout, stderr)
	}
	if outcome, _, _ := h.run(t, "", "env", "undo", file); outcome.Code != 0 || !strings.Contains(readEnv(t, file), "<<<<<<<") {
		t.Fatal("undo did not restore the conflict")
	}
	outcome, stdout, _ = h.run(t, "", "env", "resolve", "--json", file, "--take", "C=3")
	if result := decode(t, stdout)["results"].([]any)[0].(map[string]any); outcome.Code != 0 || result["stages"].(map[string]any)["2"] != "HEAD" {
		t.Fatalf("%+v %s", outcome, stdout)
	}
	if outcome, _, _ := h.run(t, "", "env", "undo", file); outcome.Code != 0 {
		t.Fatal("undo after --json")
	}
	// A file that already holds the result gets no backup to undo.
	writeEnv(t, file, "A=main\nB=side\nC=side\nN=side\n")
	if outcome, _, stderr := h.run(t, "", "env", "resolve", file, "--take", "C=3"); outcome.Code != 0 || !strings.Contains(stderr, "git add -- ") || strings.Contains(stderr, "mk env undo") {
		t.Fatalf("an unchanged file: %+v %s", outcome, stderr)
	}

	// A stage Git lists and cannot read is no missing ancestor.
	object, err := exec.Command("git", "-C", dir, "rev-parse", ":1:.env.dev").Output()
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimSpace(string(object))
	if err := os.Remove(filepath.Join(dir, ".git", "objects", id[:2], id[2:])); err != nil {
		t.Fatal(err)
	}
	conflicted := readEnv(t, file)
	outcome, _, stderr = h.run(t, "", "env", "resolve", file, "--take", "C=3")
	if errorKind(stderr) != "prerequisite" || readEnv(t, file) != conflicted {
		t.Fatalf("an unreadable stage 1: %+v %s", outcome, stderr)
	}
}

// During a rebase, stage 3 is the commit replayed; an unresolved key
// leaves the file and the index alone, and a comment only stage 3 changed
// gets a warning that shows no value.
func TestEnvResolveRebase(t *testing.T) {
	h := newHarness(t)
	dir := repo(t)
	file := filepath.Join(dir, ".env.dev")
	writeEnv(t, file, "A=base\nB=base\n")
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-q", "-m", "base")
	gitIn(t, dir, "checkout", "-q", "-b", "feature")
	writeEnv(t, file, "# synthetic-note\nA=base\nB=feature\n")
	gitIn(t, dir, "commit", "-q", "-am", "feature")
	gitIn(t, dir, "checkout", "-q", "main")
	writeEnv(t, file, "A=base\nB=main\n")
	gitIn(t, dir, "commit", "-q", "-am", "main")
	gitIn(t, dir, "checkout", "-q", "feature")
	if err := exec.Command("git", "-C", dir, "rebase", "-q", "main").Run(); err == nil {
		t.Fatal("the rebase did not conflict")
	}
	index := func() string {
		out, err := exec.Command("git", "-C", dir, "ls-files", "--stage").Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	conflicted, staged := readEnv(t, file), index()
	outcome, _, stderr := h.run(t, "", "env", "resolve", "--json", file)
	body := decode(t, stderr)["error"].(map[string]any)
	if outcome.Code != 5 || body["stages"].(map[string]any)["3"] != "the commit being replayed" || readEnv(t, file) != conflicted || index() != staged {
		t.Fatalf("%+v %s", outcome, stderr)
	}
	outcome, _, stderr = h.run(t, "", "env", "resolve", file, "--take", "B=2")
	if outcome.Code != 0 || readEnv(t, file) != "A=base\nB=main\n" {
		t.Fatalf("%+v %s", outcome, stderr)
	}
	if !strings.Contains(stderr, "stage 3 changed comments") || strings.Contains(stderr, "git diff") {
		t.Fatalf("the comment warning: %s", stderr)
	}
	noValue(t, stderr, "feature", "main", "synthetic")
}

func TestSetFromEnvFile(t *testing.T) {
	h := newHarness(t)
	var reads []string
	h.store = store.New(taggedReads{h.backend, &reads}, nil)
	h.set(t, "app/SAME", "app/OTHER")
	h.backend.Put("app/DEPLOY_SSH_KEY", []byte("synthetic"))
	file := filepath.Join(t.TempDir(), "source.env")
	writeEnv(t, file, "SAME=synthetic-app/SAME\nOTHER=synthetic-new\nNEW=synthetic-created\nDEPLOY_SSH_KEY=x\n")

	reads = nil
	outcome, stdout, stderr := h.run(t, "", "set", "--from", file, "app/SAME", "app/NEW")
	if outcome.Code != 0 || stdout != "unchanged app/SAME\ncreated app/NEW\n" || !slices.Equal(reads, []string{"env"}) {
		t.Fatalf("%+v %q %s reads %q", outcome, stdout, stderr, reads)
	}
	reads = nil
	outcome, _, stderr = h.run(t, "", "set", "--from", file, "app/SAME", "app/OTHER")
	if outcome.Code != 4 || !strings.Contains(stderr, "add --yes to replace it") || len(reads) != 1 || h.value("app/OTHER") != "synthetic-app/OTHER" {
		t.Fatalf("%+v %s reads %q", outcome, stderr, reads)
	}
	if outcome, _, stderr := h.run(t, "", "set", "--from", file, "--key", "synthetic value", "app/NEW"); outcome.Code != 2 || strings.Contains(stderr, "synthetic") {
		t.Fatalf("an invalid --key: %+v", outcome)
	}
	reads = nil
	outcome, _, stderr = h.run(t, "", "set", "--from", file, "app/DEPLOY_SSH_KEY")
	if outcome.Code != 4 || len(reads) != 0 {
		t.Fatalf("an ssh entry was read to compare: %+v %s %q", outcome, stderr, reads)
	}
	if outcome, _, _ := h.run(t, "", "set", "--from", file, "--yes", "app/OTHER"); outcome.Code != 0 || h.value("app/OTHER") != "synthetic-new" {
		t.Fatalf("--yes: %+v", outcome)
	}
	outcome, _, stderr = h.run(t, "", "set", "--from", file, "app/MISSING")
	if outcome.Code != 3 || !strings.Contains(stderr, "mk set --stdin <namespace>/<NAME> < <file>") {
		t.Fatalf("%+v %s", outcome, stderr)
	}
}

// A batch's write keeps the hint its failure carries.
func TestSetFromKeepsTheHint(t *testing.T) {
	err := atArgument(withHint(&store.Error{Kind: store.KindExists}, "run the command again to compare it"), 2)
	var h *hinted
	var e *store.Error
	if !errors.As(err, &h) || h.hint != "run the command again to compare it" || !errors.As(err, &e) || e.Argument != 2 {
		t.Fatalf("%#v", err)
	}
}

// clean names the files it cleaned before one failed.
func TestEnvCleanReportsProgress(t *testing.T) {
	h := newHarness(t)
	file := filepath.Join(repo(t), ".env.local")
	writeEnv(t, file, "A=1\n")
	outcome, _, stderr := h.run(t, "", "env", "clean", file, filepath.Join(t.TempDir(), "missing", ".env"))
	if errorKind(stderr) != "not_found" || !strings.Contains(stderr, "cleaned the backups of "+file+" before it failed") {
		t.Fatalf("%+v %s", outcome, stderr)
	}
}

// --mask-env masks the values of a file the command loads itself, without
// setting them or opening a store.
func TestRunMaskEnv(t *testing.T) {
	h := newHarness(t)
	file := filepath.Join(t.TempDir(), ".env")
	writeEnv(t, file, "LONG=12345678\nSHORT=1234567\n")
	script := filepath.Join(t.TempDir(), "print")
	writeEnv(t, script, "#!/bin/sh\necho 12345678 1234567\n[ -z \"${LONG+x}\" ] && echo unset\n")
	if err := os.Chmod(script, 0o700); err != nil {
		t.Fatal(err)
	}
	opened := 0
	env := h.env(stdinHolding(t, ""), nil, nil)
	open := env.OpenStore
	env.OpenStore = func(ctx context.Context, id string) (StoreAccess, error) { opened++; return open(ctx, id) }
	var stdout, stderr strings.Builder
	env.Stdout, env.Stderr = &stdout, &stderr
	outcome := Run(context.Background(), []string{"run", "--mask-env", file, "--", script}, env)
	if outcome.Code != 0 || opened != 0 || stdout.String() != "*** 1234567\nunset\n" {
		t.Fatalf("%+v opened %d %q %s", outcome, opened, stdout.String(), stderr.String())
	}
	if outcome, _, stderr := h.run(t, "", "run", "--mask-env", filepath.Join(t.TempDir(), "missing"), "--", script); outcome.Code != 125 || errorKind(stderr) != "not_found" {
		t.Fatalf("a missing file: %+v %s", outcome, stderr)
	}
	if outcome, _, stderr := h.run(t, "", "run", "--store", "work", "--mask-env", filepath.Join(t.TempDir(), "missing"), "--", script); outcome.Code != 125 || errorKind(stderr) != "usage" {
		t.Fatalf("--store without selectors: %+v %s", outcome, stderr)
	}
}

// Only a .git that is surely absent puts a file outside every repository.
func TestRepositoryNeedsProof(t *testing.T) {
	notDir := filepath.Join(t.TempDir(), "file")
	writeEnv(t, notDir, "")
	if repo, err := repository(filepath.Join(notDir, "sub", ".env")); err == nil || repo != "" {
		t.Fatalf("%q %v", repo, err)
	}
	if repo, err := repository(filepath.Join(t.TempDir(), ".env")); err != nil || repo != "" {
		t.Fatalf("%q %v", repo, err)
	}
}
