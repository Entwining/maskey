package cli

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Entwining/maskey/internal/activity"
	"github.com/Entwining/maskey/internal/store"
	"github.com/Entwining/maskey/internal/stores"
)

// A command works on the store --store names, or else on this Mac's
// default, and on no other.
func TestCommandsUseOneStore(t *testing.T) {
	h := newHarness(t)
	h.connect()
	ctx := context.Background()
	h.backend.Add(ctx, "app/TOKEN", []byte("icloud-value"), store.Details{Kind: store.ValueToken})
	h.work.Add(ctx, "app/TOKEN", []byte("work-value"), store.Details{Kind: store.ValueToken})
	h.work.SetProgramAccess(ctx, "app/TOKEN", "", true)
	h.work.Add(ctx, "deploy/KEY", []byte("deploy-value"), store.Details{Kind: store.ValueToken})

	if outcome, stdout, stderr := h.run(t, "", "get", "--store", "work", "app/TOKEN"); outcome.Code != 0 || stdout != "work-value" {
		t.Errorf("get --store work: %+v %q %s", outcome, stdout, stderr)
	}
	// mk run takes the entries of the one store it names.
	if outcome, _, stderr := h.run(t, "", "run", "--store", "work", "app", "deploy", "--", "/bin/sh", "-c", `[ "$TOKEN" = work-value ] && [ "$KEY" = deploy-value ]`); outcome.Code != 0 {
		t.Errorf("run --store work: %+v %s", outcome, stderr)
	}
	// The default store does not answer for an entry only another holds.
	if outcome, _, stderr := h.run(t, "", "list", "deploy"); outcome.Code != 3 || errorKind(stderr) != "not_found" {
		t.Errorf("list in the default store: %+v %s", outcome, stderr)
	}
	h.config.Default = "work"
	if outcome, stdout, stderr := h.run(t, "", "list", "deploy"); outcome.Code != 0 || !strings.Contains(stdout, "deploy/KEY") {
		t.Errorf("list in the default store work: %+v %q %s", outcome, stdout, stderr)
	}
	if outcome, _, stderr := h.run(t, "", "get", "--store", "icloud", "app/TOKEN"); outcome.Code == 0 {
		t.Errorf("get --store icloud read an entry without program access: %s", stderr)
	}
	if outcome, stdout, stderr := h.run(t, "", "grant", "--store", "icloud", "app/TOKEN"); outcome.Code != 0 {
		t.Errorf("grant --store icloud: %+v %q %s", outcome, stdout, stderr)
	}
	if value, err := h.backend.Get(ctx, "app/TOKEN"); string(value) != "icloud-value" {
		t.Errorf("grant --store icloud did not change the entry in iCloud Keychain: %v", err)
	}
}

func TestCheckAnUncertainBitwardenGrant(t *testing.T) {
	h := newHarness(t)
	h.connect()
	h.work.Put("app/TOKEN", []byte("first"))
	h.work.Before = func(op, _ string) error {
		if op == "grant" {
			return &store.Error{Kind: store.KindUncertain, Message: "lost answer"}
		}
		return nil
	}
	h.config.Default = "work"
	for _, args := range [][]string{{"grant", "--json", "app/TOKEN"}, {"grant", "--store", "work", "app/TOKEN"}} {
		outcome, _, stderr := h.run(t, "", args...)
		if outcome.Code != 9 || !strings.Contains(stderr, "once the batch has stopped, wait for mk store sync work to succeed, then check conflict and program_access for each entry in mk list --store work --json before retrying") {
			t.Errorf("%v: %+v %s", args, outcome, stderr)
		}
	}
}

type ambiguousListing struct{ store.Backend }

func (ambiguousListing) Items(context.Context) ([]store.Item, error) {
	ref := store.Ref{Namespace: "app", Name: "TOKEN"}
	return []store.Item{
		{Account: ref.String(), Attributes: store.Attributes{
			Details:       store.Details{Kind: store.ValueSSH},
			ProgramAccess: true,
			Conflict:      &store.Error{Kind: store.KindConflict, Ref: &ref, Message: "multiple secrets share this Maskey reference"},
		}},
		{Account: "app/OTHER"},
	}, nil
}

func TestCommandsOnConflictedReference(t *testing.T) {
	h := newHarness(t)
	h.connect()
	h.work.Put("app/OTHER", []byte("original"))
	var out, errs strings.Builder
	env := h.env(stdinHolding(t, ""), &out, &errs)
	env.OpenStore = func(_ context.Context, id string) (StoreAccess, error) {
		access, err := h.access(id)
		access.Store = store.New(ambiguousListing{h.work}, h.activity)
		return access, err
	}
	outcome := Run(t.Context(), []string{"list", "--store", "work", "--json"}, env)
	if outcome.Code != 0 {
		t.Fatalf("list: %+v, %s", outcome, errs.String())
	}
	rows := make(map[string]map[string]any)
	for _, raw := range decode(t, out.String())["entries"].([]any) {
		row := raw.(map[string]any)
		rows[row["name"].(string)] = row
	}
	token := rows["TOKEN"]
	if _, marked := rows["OTHER"]["conflict"]; rows["OTHER"] == nil || marked || token["conflict"] != true || token["program_access"] != true || token["ask_before_use"] != false {
		t.Errorf("unexpected conflicts or settings: %s", out.String())
	}
	file := filepath.Join(t.TempDir(), "source.env")
	writeEnv(t, file, "TOKEN=synthetic\n")
	for _, args := range [][]string{
		{"set", "--store", "work", "--from", file, "app/TOKEN"},
		{"delete", "--store", "work", "--yes", "app/OTHER", "app/TOKEN"},
	} {
		out.Reset()
		errs.Reset()
		outcome := Run(t.Context(), args, env)
		if outcome.Code != 5 || out.Len() != 0 || !strings.Contains(errs.String(), "mk store sync work") {
			t.Errorf("%s: %+v, %s", args[0], outcome, errs.String())
		}
	}
}

func TestBitwardenEntryConflict(t *testing.T) {
	h := newHarness(t)
	h.connect()
	h.work.Put("app/TOKEN", []byte("first"))
	h.work.Put("other/TOKEN", []byte("second"))
	h.work.Before = func(op, _ string) error {
		if op == "read" {
			return &store.Error{Kind: store.KindConflict, Ref: &store.Ref{Namespace: "app", Name: "TOKEN"}, Message: "two Bitwarden secrets have this name"}
		}
		return nil
	}
	outcome, _, stderr := h.run(t, "", "run", "--store", "work", "--json", "app/TOKEN", "--", "/usr/bin/true")
	if outcome.Code != 125 || !strings.Contains(stderr, "in Bitwarden, then run mk store sync work") {
		t.Fatalf("conflicting entry: %+v %s", outcome, stderr)
	}
	file := filepath.Join(repo(t), ".env.local")
	writeEnv(t, file, "TOKEN=old\n")
	outcome, _, stderr = h.run(t, "", "env", "set", "--store", "work", file, "TOKEN", "--entry", "app/TOKEN")
	if outcome.Code != 5 || !strings.Contains(stderr, "mk store sync work") || readEnv(t, file) != "TOKEN=old\n" {
		t.Fatalf("conflicting entry in env set: %+v %s", outcome, stderr)
	}
	outcome, _, stderr = h.run(t, "", "run", "--store", "work", "app", "other", "--", "/usr/bin/true")
	if outcome.Code != 125 || !strings.Contains(stderr, "select only the entry") {
		t.Fatalf("conflicting selectors: %+v %s", outcome, stderr)
	}
	h.work.Before = func(string, string) error {
		return &store.Error{Kind: store.KindConflict, Message: "the connection changed"}
	}
	outcome, _, stderr = h.run(t, "", "run", "--store", "work", "app", "--", "/usr/bin/true")
	if outcome.Code != 125 || !strings.Contains(stderr, "mk store list") {
		t.Fatalf("changed connection: %+v %s", outcome, stderr)
	}
}

func TestUnknownStore(t *testing.T) {
	h := newHarness(t)
	outcome, stdout, stderr := h.run(t, "", "list", "--store", "work")
	if outcome.Code != 3 || stdout != "" || stderr != "mk: error[not_found]: this Mac has no store with that name\nmk: hint: run mk store list to see this Mac's stores\n" {
		t.Fatalf("%+v %q %s", outcome, stdout, stderr)
	}
}

func TestEmptyStoreFlag(t *testing.T) {
	h := newHarness(t)
	h.connect()
	h.config.Default = "work"
	outcome, stdout, stderr := h.run(t, "", "list", "--store=", "--json")
	if outcome.Code != 2 || stdout != "" || stderr != `{"error":{"kind":"usage","message":"--store needs a name","exit_code":2,"recovery":"give --store a name from mk store list"}}`+"\n" {
		t.Fatalf("%+v %q %q", outcome, stdout, stderr)
	}
}

func TestUsageNamesTheStoreOnce(t *testing.T) {
	h := newHarness(t)
	h.connect()
	for _, test := range []struct {
		args []string
		hint string
		code int
	}{
		{[]string{"set", "--store", "work", "--stdin", "app/A", "app/B"}, "mk set --stdin --store work [--json] <namespace>/<NAME>", 2},
		// A usage error opens no store, so it names none.
		{[]string{"run", "--store", "work"}, "mk run [--store <name>] [--mask-env <file>]... [--json] [<selector>...] -- <command> [<arg>...]", 125},
	} {
		outcome, _, stderr := h.run(t, "", test.args...)
		if outcome.Code != test.code || !strings.HasSuffix(stderr, "mk: hint: usage: "+test.hint+"\n") {
			t.Errorf("%q: %+v %q", test.args, outcome, stderr)
		}
	}
}

func TestStoreList(t *testing.T) {
	h := newHarness(t)
	h.connect()
	h.config.Default = "work"
	outcome, stdout, stderr := h.run(t, "", "store", "list")
	want := "NAME    TYPE                       DEFAULT  TARGET\n" +
		"icloud  iCloud Keychain                     this Apple Account\n" +
		"work    Bitwarden Secrets Manager  yes      EU / Deploy\n"
	if outcome.Code != 0 || stdout != want || stderr != "" {
		t.Fatalf("%+v\n%s%s", outcome, stdout, stderr)
	}
	_, stdout, _ = h.run(t, "", "store", "list", "--json")
	listed := decode(t, stdout)["stores"].([]any)
	work := listed[1].(map[string]any)
	if len(listed) != 2 || work["id"] != "work" || work["type"] != "bitwarden" || work["default"] != true || work["project_name"] != "Deploy" {
		t.Fatalf("%s", stdout)
	}
}

// The access token reaches the service from standard input or the hidden
// prompt, and no argument can carry it.
func TestStoreAdd(t *testing.T) {
	h := newHarness(t)
	outcome, stdout, stderr := h.run(t, "synthetic-token\n", "store", "add", "bitwarden", "--stdin", "--name", "work", "--region", "eu", "--project", "Deploy")
	if outcome.Code != 0 || stdout != "work: added, connected to the project Deploy\n" || stderr != "" {
		t.Fatalf("%+v %q %s", outcome, stdout, stderr)
	}
	want := stores.Addition{ID: "work", Type: stores.Bitwarden, Region: "eu", Project: "Deploy", Token: []byte("synthetic-token")}
	if h.added.ID != want.ID || h.added.Type != want.Type || h.added.Region != want.Region || h.added.Project != want.Project || string(h.added.Token) != string(want.Token) {
		t.Fatalf("added %+v", h.added)
	}

	h.terminal = terminal(t, "typed-token\n")
	if outcome, _, stderr := h.runOn(h.terminal, "store", "add", "bitwarden"); outcome.Code != 0 || string(h.added.Token) != "typed-token" || h.added.ID != "" {
		t.Fatalf("at the prompt: %+v %+v %s", outcome, h.added, stderr)
	}

	if outcome, _, stderr := h.run(t, "", "store", "add", "bitwarden", "synthetic-token"); outcome.Code != 2 || errorKind(stderr) != "usage" {
		t.Fatalf("a token as an argument: %+v %s", outcome, stderr)
	}
	if outcome, _, stderr := h.run(t, "", "store", "add", "vault", "--stdin"); outcome.Code != 2 || errorKind(stderr) != "usage" {
		t.Fatalf("another type: %+v %s", outcome, stderr)
	}
}

func TestStoreChanges(t *testing.T) {
	h := newHarness(t)
	h.connect()
	for _, c := range []struct{ command, done string }{{"default", "now the default"}, {"sync", "synced"}, {"remove", "removed"}} {
		args := []string{"store", c.command, "work"}
		if c.command == "remove" {
			args = append(args, "--yes")
		}
		outcome, stdout, stderr := h.run(t, "", args...)
		if outcome.Code != 0 || stdout != "work: "+c.done+"\n" || stderr != "" {
			t.Errorf("store %s: %+v %q %s", c.command, outcome, stdout, stderr)
		}
	}
	if !slices.Equal(h.storeChanges, []string{"store_default work", "store_sync work", "store_remove work"}) {
		t.Fatalf("%v", h.storeChanges)
	}
	outcome, _, stderr := h.run(t, "", "store", "remove", "--yes", "gone")
	if outcome.Code != 3 || stderr != "mk: error[not_found]: argument 1: this Mac has no store with that name\nmk: hint: run mk store list to see this Mac's stores\n" {
		t.Fatalf("%+v %s", outcome, stderr)
	}
	// A lost answer leaves a store to check, not an entry.
	h.storeErr = &store.Error{Kind: store.KindUncertain, Message: "the Maskey service ended before it answered"}
	if _, _, stderr = h.run(t, "", "store", "default", "work"); !strings.HasSuffix(stderr, "mk: hint: run mk store list to see whether the change was made, then repeat the command if it was not\n") {
		t.Fatalf("%s", stderr)
	}
	// The list shows nothing of a sync or of a token.
	if _, _, stderr = h.run(t, "", "store", "sync", "work"); !strings.HasSuffix(stderr, "mk: hint: repeat the command, which is safe to run again\n") {
		t.Fatalf("%s", stderr)
	}
}

func TestSyncStoreRecoveries(t *testing.T) {
	h := newHarness(t)
	h.connect()
	for _, test := range []struct {
		name string
		kind store.Kind
		code int
		hint string
	}{
		{"gone", store.KindNotFound, 3, listStoresHint},
		{"work", store.KindNotFound, 3, "check that the machine account can read the project in Bitwarden"},
		{"work", store.KindPermissionDenied, 15, "check that the machine account can read the project in Bitwarden"},
	} {
		h.storeErr = &store.Error{Kind: test.kind, Message: "synthetic Bitwarden project failure"}
		outcome, stdout, stderr := h.run(t, "", "store", "sync", test.name, "--json")
		body := decode(t, stderr)["error"].(map[string]any)
		if outcome.Code != test.code || stdout != "" || body["kind"] != string(test.kind) ||
			body["recovery"] != test.hint || (body["argument"] == float64(1)) != (test.name == "gone") {
			t.Errorf("sync %s: %+v %q %s", test.name, outcome, stdout, stderr)
		}
	}
}

func TestStoreRemoveNeedsYesWithoutTerminal(t *testing.T) {
	h := newHarness(t)
	h.connect()
	outcome, stdout, stderr := h.run(t, "y\n", "store", "remove", "work")
	want := "mk: error[usage]: standard input is not a terminal and store remove needs --yes\n" +
		"mk: hint: use --yes only for the store the owner asked to remove\n"
	if outcome.Code != 2 || stdout != "" || stderr != want || len(h.storeChanges) != 0 || h.terminalOpens != 0 {
		t.Fatalf("%+v %q %q, changes %v, %d terminal opens", outcome, stdout, stderr, h.storeChanges, h.terminalOpens)
	}
}

func TestStoreRemoveConfirmsOnTerminal(t *testing.T) {
	const prompt = "Remove the store work from this Mac? Its access token and the saved copy will be removed. Entries stay in Bitwarden."
	h := newHarness(t)
	h.connect()
	h.config.Default = "work"
	outcome, stdout, stderr, onTerminal := h.runAsking(t, "\n", "store", "remove", "work", "--json")
	if outcome.Code != 130 || stdout != "" || stderr != `{"error":{"kind":"cancelled","message":"no store was removed","exit_code":130}}`+"\n" ||
		len(h.storeChanges) != 0 || !strings.Contains(onTerminal, prompt+" Commands will use icloud by default. Continue? [y/N] ") {
		t.Fatalf("declined: %+v %q %q, changes %v, terminal %q", outcome, stdout, stderr, h.storeChanges, onTerminal)
	}
	h.config.Default = stores.ICloud
	outcome, stdout, stderr, onTerminal = h.runAsking(t, "y\n", "store", "remove", "work")
	if outcome.Code != 0 || stdout != "work: removed\n" || stderr != "" ||
		!slices.Equal(h.storeChanges, []string{`store_remove work target="bitwarden/eu/org-1/p-1"`}) || !strings.Contains(onTerminal, prompt+" Continue? [y/N] ") {
		t.Fatalf("confirmed: %+v %q %q, changes %v, terminal %q", outcome, stdout, stderr, h.storeChanges, onTerminal)
	}
}

func TestStoreChangeJSON(t *testing.T) {
	h := newHarness(t)
	h.connect()
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"add", "bitwarden", "--name", "team", "--region", "eu", "--stdin"}, `{"store":"team","action":"added","connection":{"id":"team","type":"bitwarden","region":"eu","organization":"org-1","project":"p-1","project_name":"Deploy"}}`},
		{[]string{"token", "work", "--stdin"}, `{"store":"work","action":"token_replaced"}`},
		{[]string{"default", "work"}, `{"store":"work","action":"default_changed"}`},
		{[]string{"sync", "work"}, `{"store":"work","action":"synced"}`},
		{[]string{"remove", "work", "-y"}, `{"store":"work","action":"removed"}`},
	} {
		t.Run(test.args[0], func(t *testing.T) {
			args := append(append([]string{"store"}, test.args...), "--json")
			outcome, stdout, stderr := h.run(t, "synthetic-token\n", args...)
			if outcome.Code != 0 || stderr != "" || !reflect.DeepEqual(decode(t, stdout), decode(t, test.want+"\n")) {
				t.Fatalf("%+v %q %q", outcome, stdout, stderr)
			}
		})
	}
}

// A hint names the store the command was given, and a prompt about a
// Bitwarden store says where the change lands.
func TestHintsAndPromptsNameTheStore(t *testing.T) {
	h := newHarness(t)
	h.connect()
	h.work.Add(context.Background(), "app/TOKEN", []byte("work-value"), store.Details{Kind: store.ValueToken})
	_, _, stderr := h.run(t, "", "get", "--store", "work", "app/TOKEN")
	if want := "mk: hint: use mk run --store work app/TOKEN -- <command>, or ask the owner to grant program access\n"; !strings.HasSuffix(stderr, want) {
		t.Errorf("get: %s", stderr)
	}
	if _, _, stderr = h.run(t, "", "list", "--store", "work", "nosuch"); !strings.HasSuffix(stderr, "mk: hint: run mk list --store work to see the entries\n") {
		t.Errorf("list: %s", stderr)
	}
	// A warning's hint names it too.
	if _, _, stderr = h.run(t, "new-value", "set", "--stdin", "--store", "work", "app/token"); !strings.Contains(stderr, "mk delete --store work removes the one you do not need\n") {
		t.Errorf("set a name that differs in case: %s", stderr)
	}
	// Without --store the commands a hint names use the default too.
	h.config.Default = "work"
	if _, _, stderr = h.run(t, "", "list", "nosuch"); !strings.HasSuffix(stderr, "mk: hint: run mk list to see the entries\n") {
		t.Errorf("list in the default store: %s", stderr)
	}
	_, _, _, onTerminal := h.runAsking(t, "n\n", "delete", "app/TOKEN")
	if want := "Delete 1 entry from the Bitwarden project Deploy (store work), for everyone who uses it:\n  app/TOKEN\nBitwarden moves deleted entries to its trash, and Maskey cannot restore them. Continue? [y/N] "; !strings.Contains(onTerminal, want) {
		t.Errorf("delete asked %q", onTerminal)
	}
	_, _, _, onTerminal = h.runAsking(t, "n\n", "set", "app/TOKEN")
	if want := "Replace the value of 1 entry in the Bitwarden project Deploy (store work):\n  app/TOKEN\n"; !strings.Contains(onTerminal, want) {
		t.Errorf("set asked %q", onTerminal)
	}
}

// Only mk store default takes iCloud Keychain, so only it completes it.
func TestStoreCompletion(t *testing.T) {
	h := newHarness(t)
	h.connect()
	for command, want := range map[string]string{"default": "icloud\nwork\n:4\n", "sync": "work\n:4\n", "token": "work\n:4\n", "remove": "work\n:4\n"} {
		if _, stdout, _ := h.run(t, "", "__complete", "store", command, ""); !strings.HasPrefix(stdout, want) {
			t.Errorf("store %s: %q", command, stdout)
		}
	}
}

func TestStoreRegionCompletion(t *testing.T) {
	h := newHarness(t)
	if _, stdout, _ := h.run(t, "", "__complete", "store", "add", "bitwarden", "--region", ""); stdout != "eu\nus\n:4\n" {
		t.Fatalf("region completion %q", stdout)
	}
}

// Uninstall removes each remote store before the service, and nothing when
// a store stays, whose Keychain items a later uninstall could not find.
func TestUninstallRemovesStoresFirst(t *testing.T) {
	h := newHarness(t)
	h.connect()
	h.run(t, "", "skill", "install")
	outcome, stdout, stderr := h.run(t, "", "uninstall", "--yes")
	if outcome.Code != 0 || !strings.HasPrefix(stdout, "removed  store work, with its access token\nabsent   Maskey service\n") || !slices.Equal(h.storeChanges, []string{"store_remove work"}) {
		t.Fatalf("%+v %v\n%s%s", outcome, h.storeChanges, stdout, stderr)
	}

	h = newHarness(t)
	h.connect()
	h.run(t, "", "skill", "install")
	h.storeErr = &store.Error{Kind: store.KindUnavailable, Message: "the Maskey service is not running"}
	outcome, stdout, stderr = h.run(t, "", "uninstall", "--yes")
	if outcome.Code == 0 || stdout != "" || !strings.Contains(stderr, "hint: nothing was removed;") {
		t.Fatalf("%+v %q %s", outcome, stdout, stderr)
	}
	if _, err := os.Lstat(filepath.Join(h.home, ".agents", "skills", "maskey")); err != nil {
		t.Fatalf("a skill link went: %v", err)
	}

	// The hint counts the stores that went before the one that stays.
	h.config.Stores = append(h.config.Stores, stores.Connection{ID: "zeta", Type: stores.Bitwarden})
	h.failingStore = "zeta"
	if _, _, stderr = h.run(t, "", "uninstall", "--yes"); !strings.Contains(stderr, "hint: only 1 store was removed;") {
		t.Fatalf("%s", stderr)
	}

	// Only a service that was not reached surely removed nothing of the
	// store: its token goes first, so another failure may have left the
	// store partly removed.
	h.storeErr = &store.Error{Kind: store.KindKeychain, Message: "synthetic Keychain failure"}
	if _, _, stderr = h.run(t, "", "uninstall", "--yes"); !strings.Contains(stderr, "hint: the store zeta may be partly removed, and only 1 store was removed;") {
		t.Fatalf("%s", stderr)
	}
	h.failingStore = ""
	if _, _, stderr = h.run(t, "", "uninstall", "--yes"); !strings.Contains(stderr, "hint: the store work may be partly removed, and nothing else was removed;") {
		t.Fatalf("%s", stderr)
	}

	// A configuration that cannot be read may name stores whose Keychain
	// items would be left behind.
	h.storeErr, h.storeChanges = nil, nil
	h.configErr = &store.Error{Kind: store.KindPrerequisite, Message: "this Mac's store configuration cannot be read"}
	outcome, stdout, stderr = h.run(t, "", "uninstall", "--yes")
	if outcome.Code != 6 || stdout != "" || !strings.Contains(stderr, "hint: nothing was removed;") || len(h.storeChanges) != 0 {
		t.Fatalf("%+v %v %q %s", outcome, h.storeChanges, stdout, stderr)
	}
	if _, err := os.Lstat(filepath.Join(h.home, ".agents", "skills", "maskey")); err != nil {
		t.Fatalf("a skill link went: %v", err)
	}
	// So may one that only the service can read, when it is not reached.
	h.configErr = &store.Error{Kind: store.KindUnavailable, Message: "the Maskey service is not reachable"}
	outcome, stdout, stderr = h.run(t, "", "uninstall", "--yes")
	if outcome.Code != 10 || stdout != "" || !strings.Contains(stderr, "hint: nothing was removed; run mk outside the sandbox") || len(h.storeChanges) != 0 {
		t.Fatalf("%+v %v %q %s", outcome, h.storeChanges, stdout, stderr)
	}
}

// The activity listing names the store of an entry outside iCloud Keychain.
func TestActivityNamesTheStore(t *testing.T) {
	h := newHarness(t)
	t.Cleanup(func() { h.activity.Remove() })
	ctx := context.Background()
	h.activity.Record(ctx, activity.Record{Op: "get", Entry: "app/TOKEN", Result: "ok"})
	h.activity.Record(activity.WithStore(ctx, "work"), activity.Record{Op: "get", Entry: "app/TOKEN", Result: "ok"})
	_, stdout, stderr := h.run(t, "", "activity")
	if strings.Count(stdout, "work:app/TOKEN") != 1 || strings.Count(stdout, "app/TOKEN") != 2 {
		t.Fatalf("%s%s", stdout, stderr)
	}
}

// mk doctor reads each other store from its remote; only the default
// store's failure decides the exit status.
func TestDoctorChecksStores(t *testing.T) {
	h := newHarness(t)
	h.connect()
	h.work.Put("app/TOKEN", []byte("synthetic-value"))
	outcome, stdout, _ := h.run(t, "", "doctor")
	if outcome.Code != 0 || !strings.Contains(stdout, "\nok       store work   1 entry in 1 namespace, read from Bitwarden Secrets Manager now\n") || !slices.Contains(h.storeChanges, "store_sync work") {
		t.Fatalf("%+v %v\n%s", outcome, h.storeChanges, stdout)
	}
	h.storeErr = &store.Error{Kind: store.KindNetwork, Message: "Bitwarden cannot be reached"}
	outcome, stdout, _ = h.run(t, "", "doctor")
	if outcome.Code != 0 || !strings.Contains(stdout, "\nwarning  store work   Bitwarden cannot be reached\n                      hint: check the network connection, then retry\n") {
		t.Fatalf("a store that is not the default: %+v\n%s", outcome, stdout)
	}
	h.config.Default = "work"
	outcome, stdout, _ = h.run(t, "", "doctor")
	if outcome.Code != 13 || !strings.Contains(stdout, "\nerror    store work   Bitwarden cannot be reached\n") {
		t.Fatalf("the default store: %+v\n%s", outcome, stdout)
	}
	h.storeErr = &store.Error{Kind: store.KindNotFound, Message: "the machine account cannot read the project"}
	outcome, stdout, stderr := h.run(t, "", "doctor")
	if outcome.Code != 3 || stderr != "" || !strings.Contains(stdout, "\nerror    store work   the machine account cannot read the project\n"+
		"                      hint: check that the machine account can read the project in Bitwarden\n") {
		t.Errorf("missing Bitwarden project: %+v %q\n%s", outcome, stderr, stdout)
	}
	// Without the configuration no command finds its default store.
	h.configErr = &store.Error{Kind: store.KindPrerequisite, Message: "this Mac's store configuration cannot be read"}
	outcome, stdout, _ = h.run(t, "", "doctor")
	if outcome.Code != 6 || !strings.Contains(stdout, "\nerror    stores") || !strings.Contains(stdout, "until then commands need --store icloud\n") {
		t.Fatalf("an unreadable configuration: %+v\n%s", outcome, stdout)
	}
	// Where mk may not read the file, the service reads it, so without the
	// service the recovery is to reach it, not to repair the file.
	h.configErr = &store.Error{Kind: store.KindUnavailable, Message: "the Maskey service is not reachable"}
	outcome, stdout, _ = h.run(t, "", "doctor")
	if outcome.Code != 10 || !strings.Contains(stdout, "service.sock; until then commands need --store icloud\n") || strings.Contains(stdout, "repair") {
		t.Fatalf("a configuration only the service can read: %+v\n%s", outcome, stdout)
	}
}

// A new access token reaches the service as the first one does.
func TestStoreToken(t *testing.T) {
	h := newHarness(t)
	h.connect()
	outcome, stdout, stderr := h.run(t, "synthetic-renewed\n", "store", "token", "--stdin", "work")
	if outcome.Code != 0 || stdout != "work: token replaced\n" || stderr != "" || !slices.Equal(h.storeChanges, []string{`token work target="" synthetic-renewed`}) {
		t.Fatalf("%+v %q %s %v", outcome, stdout, stderr, h.storeChanges)
	}
	if outcome, _, stderr := h.run(t, "", "store", "token", "work", "synthetic-renewed"); outcome.Code != 2 || errorKind(stderr) != "usage" {
		t.Fatalf("a token as an argument: %+v %s", outcome, stderr)
	}
}
