package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const deployment = `app:
  env:
    APP_ENV: development
    VENDOR_CLIENT_ID: 'synthetic-id'   # public
    VENDOR_CLIENT_SECRET: synthetic-secret
    VENDOR_URL: https://user:synthetic-pw@relay.example.test/callback
    EMPTY: ''
`

func TestEnvYAML(t *testing.T) {
	h := newHarness(t)
	h.set(t, "vendor/VENDOR_CLIENT_SECRET")
	dir := repo(t)
	t.Chdir(dir)
	const file = "env.dev.yaml"
	writeEnv(t, file, deployment)
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "-c", "commit.gpgsign=false", "commit", "-qm", "synthetic")

	run := func(code int, wantOut, wantErr string, args ...string) {
		t.Helper()
		outcome, stdout, stderr := h.run(t, "synthetic-stdin", append([]string{"env"}, args...)...)
		noValue(t, stdout+stderr, "synthetic-id", "synthetic-secret", "synthetic-pw", "synthetic-stdin")
		if outcome.Code != code || stdout != wantOut || !strings.Contains(stderr, wantErr) {
			t.Fatalf("%q: exit %d\n%s%s", args, outcome.Code, stdout, stderr)
		}
	}
	list := "  tracked\n" +
		"  3  app.env.APP_ENV               set\n" +
		"  4  app.env.VENDOR_CLIENT_ID      set\n" +
		"  5  app.env.VENDOR_CLIENT_SECRET  set\n" +
		"  6  app.env.VENDOR_URL            set  https://relay.example.test\n" +
		"  7  app.env.EMPTY                 empty\n"
	run(0, file+list, "", "list", file)
	run(0, "HEAD:"+file+strings.Replace(list, "tracked", "revision", 1), "", "list", "HEAD:"+file)
	run(0, "added app.env.VENDOR_SCOPES to env.dev.yaml (line 8)\n", "mk env undo env.dev.yaml", "set", file, "VENDOR_SCOPES", "--value", "openid $x")
	run(0, "replaced app.env.VENDOR_CLIENT_ID in env.dev.yaml (line 4)\n", "", "set", file, "app.env.VENDOR_CLIENT_ID", "--value", "new-id")
	run(0, "removed app.env.EMPTY from env.dev.yaml (line 7)\n", "", "unset", file, "EMPTY")
	run(0, "app.env.VENDOR_CLIENT_ID  changed  line 4\napp.env.VENDOR_SCOPES     added    line 7\napp.env.EMPTY             removed  was line 7\n", "", "diff", file)
	want := strings.NewReplacer("synthetic-id", "new-id", "    EMPTY: ''\n", "    VENDOR_SCOPES: openid $x\n").Replace(deployment)
	if readEnv(t, file) != want {
		t.Fatal("the file differs in more than the three edits")
	}

	run(0, "restored env.dev.yaml as it was before mk env unset app.env.EMPTY\n", "", "undo", file)
	run(2, "", "first value of its mapping", "set", file, "app.evn.NEW", "--value", "x")
	run(2, "", "a secret goes only into a file named .env", "set", file, "NEW", "--stdin")
	run(2, "", "first value of its mapping", "set", "new.yml", "NEW", "--value", "x")
	run(2, "", "not on YAML", "split", file, "APP_ENV")
	run(2, "", ":2:./<file> :3:./<file>", "resolve", file)

	writeEnv(t, ".gitignore", ".env*\n")
	writeEnv(t, ".env.yaml", "a:\n  TOKEN: synthetic-secret\n")
	run(0, "unchanged a.TOKEN in .env.yaml (line 2)\n", "", "set", ".env.yaml", "TOKEN", "--generate", "32")

	writeEnv(t, ".env.local", "")
	run(0, "added SECRET to .env.local (line 1)\n", "", "set", ".env.local", "SECRET", "--from", file, "--key", "VENDOR_CLIENT_SECRET")
	if readEnv(t, ".env.local") != "SECRET=synthetic-secret\n" {
		t.Fatal(".env.local does not hold the YAML key's value")
	}
}

func TestMaskEnvYAML(t *testing.T) {
	h := newHarness(t)
	file := filepath.Join(t.TempDir(), "env.dev.yaml")
	writeEnv(t, file, deployment)
	outcome, stdout, stderr := h.run(t, "", "run", "--mask-env", file, "--", "/bin/cat", file)
	noValue(t, stdout+stderr, "synthetic")
	if outcome.Code != 0 || !strings.Contains(stdout, "VENDOR_CLIENT_ID: '***'") {
		t.Fatalf("%+v %s", outcome, stderr)
	}
	for _, src := range []string{"A: *synthetic\n", "A: ENC[synthetic]\nsops:\n  mac: x\n", "A: 1\n---\nB: ENC[synthetic]\nsops:\n  mac: x\n"} {
		writeEnv(t, file, src)
		outcome, stdout, stderr := h.run(t, "", "run", "--mask-env", file, "--", "/bin/cat", file)
		if outcome.Code != 125 || stdout != "" || !strings.Contains(stderr, "did not start") || strings.Contains(stderr, "synthetic") {
			t.Fatalf("%q: %+v", src, outcome)
		}
	}
}

func TestSetFromYAML(t *testing.T) {
	h := newHarness(t)
	file := filepath.Join(t.TempDir(), "env.dev.yaml")
	writeEnv(t, file, deployment)
	if outcome, stdout, stderr := h.run(t, "", "set", "--from", file, "vendor/VENDOR_CLIENT_SECRET"); outcome.Code != 0 {
		t.Fatalf("%+v %s%s", outcome, stdout, stderr)
	}
	if err := os.WriteFile(file, []byte(deployment+"    EMPTY: synthetic-again\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if outcome, _, stderr := h.run(t, "", "set", "--from", file, "vendor/VENDOR_CLIENT_ID"); outcome.Code != 2 || !strings.Contains(stderr, "(line 8)") {
		t.Fatalf("a file with a key twice: %+v %s", outcome, stderr)
	}
}
