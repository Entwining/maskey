package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Entwining/maskey/internal/activity"
	"github.com/Entwining/maskey/internal/store"
	"github.com/Entwining/maskey/internal/store/storetest"
)

func TestActivity(t *testing.T) {
	h := newHarness(t)
	now := time.Now().UTC().Truncate(time.Second)
	agent := activity.Caller{Exe: "/bin/zsh", Chain: []string{"/usr/local/bin/claude", "/Applications/Rex.app/Contents/MacOS/Rex"}}
	person := activity.Caller{Exe: "/bin/zsh", Chain: []string{"/usr/bin/login", "/System/Applications/Utilities/Terminal.app/Contents/MacOS/Terminal"}, TTY: "ttys003"}
	window := activity.Caller{Exe: "/Applications/Maskey.app/Contents/MacOS/Maskey", Chain: []string{}}
	records := []activity.Record{
		{Op: "edit", Entry: "app/A", To: "other/B", Result: "ok", Caller: agent},
		{Op: "read", Entry: "app/A", Result: "ok", Via: "run", Auth: "window", Caller: agent},
		{Op: "get", Entry: "github/TOKEN", Result: "ok", Caller: person},
		{Op: "get", Entry: "github/TOKEN", Result: "ok", Auth: "reused", Caller: agent},
		{Op: "get", Entry: "github/TOKEN", Result: "ok", Caller: agent},
		{Op: "grant", Entry: "github/TOKEN", Result: "ok", Auth: "dialog", Caller: person},
		{Op: "read", Entry: "app/A", Result: "ok", Via: "reveal", Caller: window},
		// Older than the default week.
		{Op: "get", Entry: "github/OLD", Result: "not_granted", Caller: agent},
	}
	times := make([]time.Time, len(records))
	files := map[string][]string{}
	for i, r := range records {
		times[i] = now.Add(-time.Duration(i+1) * time.Hour)
		if r.Entry == "github/OLD" {
			times[i] = now.AddDate(0, 0, -10)
		}
		r.V, r.Time = 1, times[i].Format("2006-01-02T15:04:05.000Z07:00")
		line, _ := json.Marshal(r)
		name := times[i].Format("activity-2006-01.jsonl")
		// Files hold the oldest record first.
		files[name] = append([]string{string(line)}, files[name]...)
	}
	current := now.Format("activity-2006-01.jsonl")
	files[current] = append(files[current], "not a record")
	// Only a read reaching back three months finds these.
	older := now.AddDate(0, -3, 0)
	files[older.Format("activity-2006-01.jsonl")] = []string{"{}", fmt.Sprintf(`{"v":2,"time":%q}`, older.Format(time.RFC3339))}
	os.MkdirAll(h.logs, 0700)
	for name, lines := range files {
		if err := os.WriteFile(filepath.Join(h.logs, name), []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	at := func(i int) string { return times[i].Local().Format(timeLayout) }
	cells := func(stdout string) [][]string {
		var rows [][]string
		for _, row := range strings.Split(strings.TrimSuffix(stdout, "\n"), "\n") {
			rows = append(rows, regexp.MustCompile(`\s{2,}`).Split(strings.TrimSpace(row), -1))
		}
		return rows
	}

	// Completion offers what the record names, whichever store holds it.
	if _, stdout, _ := h.run(t, "", "__complete", "activity", "app", ""); !strings.HasPrefix(stdout, "app/A\ngithub\ngithub/OLD\ngithub/TOKEN\nother\nother/B\n:4\n") {
		t.Errorf("completion: %q", stdout)
	}

	// Groups, newest first, split by any difference in the caller's chain.
	outcome, stdout, stderr := h.run(t, "", "activity")
	want := [][]string{
		{"LATEST", "COUNT", "ENTRY", "OP", "RESULT", "CALLER"},
		{at(0), "1", "icloud:app/A -> other/B", "edit", "ok", "zsh < claude < Rex"},
		{at(1), "1", "icloud:app/A", "read (run)", "ok", "zsh < claude < Rex"},
		{at(2), "1", "icloud:github/TOKEN", "get", "ok", "zsh < login < Terminal"},
		{at(3), "2", "icloud:github/TOKEN", "get", "ok", "zsh < claude < Rex"},
		{at(5), "1", "icloud:github/TOKEN", "grant", "ok", "zsh < login < Terminal"},
		{at(6), "1", "icloud:app/A", "read (reveal)", "ok", "Maskey"},
	}
	if outcome.Code != 0 || !slices.EqualFunc(cells(stdout), want, slices.Equal) || stderr != "mk: warning: skipped 1 unreadable line\n" {
		t.Fatalf("activity: %+v %q\n%s", outcome, stderr, stdout)
	}

	// Each record, newest first, with full paths, the terminal, and the approval.
	_, stdout, _ = h.run(t, "", "activity", "--full", "github")
	want = [][]string{
		{"TIME", "OP", "ENTRY", "RESULT", "CALLER"},
		{times[2].Local().Format(time.DateTime), "get", "icloud:github/TOKEN", "ok", "/bin/zsh < /usr/bin/login < /System/Applications/Utilities/Terminal.app/Contents/MacOS/Terminal on ttys003"},
		{times[3].Local().Format(time.DateTime), "get (reused)", "icloud:github/TOKEN", "ok", "/bin/zsh < /usr/local/bin/claude < /Applications/Rex.app/Contents/MacOS/Rex"},
		{times[4].Local().Format(time.DateTime), "get", "icloud:github/TOKEN", "ok", "/bin/zsh < /usr/local/bin/claude < /Applications/Rex.app/Contents/MacOS/Rex"},
		{times[5].Local().Format(time.DateTime), "grant (dialog)", "icloud:github/TOKEN", "ok", "/bin/zsh < /usr/bin/login < /System/Applications/Utilities/Terminal.app/Contents/MacOS/Terminal on ttys003"},
	}
	if got := cells(stdout); !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("activity --full github:\n%s", stdout)
	}
	if _, stdout, _ = h.run(t, "", "activity", "--full", "app"); !strings.Contains(stdout, "  read (run, window)  ") {
		t.Errorf("activity --full app:\n%s", stdout)
	}

	if _, _, stderr := h.run(t, "", "activity", "--since", "120d"); stderr != "mk: warning: skipped 2 unreadable lines and 1 record of a later Maskey\n" {
		t.Errorf("activity --since 120d: %q", stderr)
	}
	_, stdout, _ = h.run(t, "", "activity", "--since", "30d", "github")
	if !strings.Contains(stdout, "github/OLD") || strings.Contains(stdout, "app/") {
		t.Errorf("activity --since 30d github:\n%s", stdout)
	}
	// A rename matches by either reference; JSON is the record itself, newest first.
	_, stdout, _ = h.run(t, "", "activity", "--json", "other/B")
	if strings.Count(stdout, "\n") != 1 || !strings.HasPrefix(stdout, `{"v":1,"time":"`) || !strings.Contains(stdout, `"op":"edit","entry":"app/A","to":"other/B"`) {
		t.Errorf("activity --json other/B: %q", stdout)
	}
	_, stdout, _ = h.run(t, "", "activity", "--json", "app")
	if lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n"); len(lines) != 3 || !strings.Contains(lines[0], `"op":"edit"`) || !strings.Contains(lines[1], `"via":"run"`) || !strings.Contains(lines[2], `"via":"reveal"`) {
		t.Errorf("activity --json app: %q", stdout)
	}
	if outcome, stdout, stderr := h.run(t, "", "activity", "missing"); outcome.Code != 0 || stdout != "" || !strings.HasSuffix(stderr, "mk: no activity\n") {
		t.Errorf("no activity: %+v %q %q", outcome, stdout, stderr)
	}
	if outcome, _, stderr := h.run(t, "", "activity", "--since", "yesterday"); outcome.Code != 2 || !strings.HasPrefix(stderr, "mk: error[usage]: invalid value for --since\n") {
		t.Errorf("--since yesterday: %+v %q", outcome, stderr)
	}
}

// A record that cannot be read fails with its cause and where to look.
func TestActivityReadFailure(t *testing.T) {
	h := newHarness(t)
	now := time.Now().UTC()
	path := filepath.Join(h.logs, now.Format("activity-2006-01.jsonl"))
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	outcome, _, stderr := h.run(t, "", "activity")
	if outcome.Code != 12 || !strings.HasPrefix(stderr, "mk: error[io]: cannot read the activity record: ") || !strings.Contains(stderr, path) || !strings.Contains(stderr, "~/Library/Logs/"+store.Service) {
		t.Errorf("activity: %+v %q", outcome, stderr)
	}
}

func TestActivityFiltersByRecordedStore(t *testing.T) {
	h := newHarness(t)
	t.Cleanup(func() { h.activity.Remove() })
	ctx := context.Background()
	h.activity.Record(ctx, activity.Record{Op: "get", Entry: "app/TOKEN", Result: "ok"})
	h.activity.Record(activity.WithStore(ctx, "former"), activity.Record{Op: "get", Entry: "app/TOKEN", Result: "ok"})
	h.activity.Record(activity.WithStore(ctx, "former"), activity.Record{Op: "get", Entry: "app/OTHER", Result: "ok"})
	for _, test := range []struct{ name, want string }{{"former", "former:app/TOKEN"}, {"icloud", "icloud:app/TOKEN"}} {
		t.Run(test.name, func(t *testing.T) {
			outcome, stdout, stderr := h.run(t, "", "activity", "--store", test.name, "app/TOKEN")
			if outcome.Code != 0 || stderr != "" || strings.Count(stdout, "\n") != 2 || !strings.Contains(stdout, test.want) {
				t.Fatalf("%+v %q %q", outcome, stdout, stderr)
			}
		})
	}
	outcome, stdout, stderr := h.run(t, "", "activity", "--store=", "app/TOKEN")
	if outcome.Code != 2 || stdout != "" || stderr != "mk: error[usage]: --store needs a name\nmk: hint: give --store a name from the activity record\n" {
		t.Fatalf("empty --store: %+v %q %q", outcome, stdout, stderr)
	}
}

func TestActivityCompletesRecordedStores(t *testing.T) {
	h := newHarness(t)
	t.Cleanup(func() { h.activity.Remove() })
	h.connect()
	ctx := context.Background()
	h.activity.Record(ctx, activity.Record{Op: "get", Entry: "app/TOKEN", Result: "ok"})
	h.activity.Record(activity.WithStore(ctx, "former"), activity.Record{Op: "get", Entry: "app/TOKEN", Result: "ok"})
	h.activity.Record(activity.WithStore(ctx, "former"), activity.Record{Op: "get", Entry: "app/OTHER", Result: "ok"})
	outcome, stdout, _ := h.run(t, "", "__complete", "activity", "--store", "")
	if outcome.Code != 0 || stdout != "former\nicloud\n:4\n" {
		t.Fatalf("%+v store completion %q", outcome, stdout)
	}
}

func TestActivityCompletesSelectorsInRecordedStore(t *testing.T) {
	h := newHarness(t)
	t.Cleanup(func() { h.activity.Remove() })
	ctx := context.Background()
	h.activity.Record(ctx, activity.Record{Op: "get", Entry: "personal/TOKEN", Result: "ok"})
	h.activity.Record(activity.WithStore(ctx, "former"), activity.Record{Op: "get", Entry: "app/TOKEN", Result: "ok"})
	outcome, stdout, _ := h.run(t, "", "__complete", "activity", "--store", "former", "")
	if outcome.Code != 0 || stdout != "app\napp/TOKEN\n:4\n" {
		t.Fatalf("%+v selector completion %q", outcome, stdout)
	}
}

// reportingBackend reports failure after each get, as the Keychain client
// reports a failure to record.
type reportingBackend struct {
	*storetest.Backend
	log     *activity.Log
	failure error
}

func (b reportingBackend) Get(ctx context.Context, account string) ([]byte, error) {
	value, err := b.Backend.Get(ctx, account)
	b.log.ReportFailure(b.failure)
	return value, err
}

// A failure to record warns on stderr, as JSON with --json, and leaves the
// value on stdout and the exit status alone. Only a failure after the
// service was unavailable carries a recovery, unavailable's.
func TestRecordFailureWarns(t *testing.T) {
	h := newHarness(t)
	h.set(t, "app/TOKEN")
	h.backend.SetProgramAccess(context.Background(), "app/TOKEN", "", true)
	diskFull := errors.New("an operation was not recorded: synthetic disk failure")
	unreachable := fmt.Errorf("%w (%w)", diskFull, &store.Error{Kind: store.KindUnavailable, Message: "the Maskey service is not reachable"})
	hint := recoveries[store.KindUnavailable]
	for _, test := range []struct {
		failure error
		json    bool
		want    string
	}{
		{diskFull, false, "mk: warning: " + diskFull.Error() + "\n"},
		{diskFull, true, `{"warning":{"message":"` + diskFull.Error() + `"}}` + "\n"},
		{unreachable, false, "mk: warning: " + unreachable.Error() + "\nmk: hint: " + hint + "\n"},
		{unreachable, true, `{"warning":{"message":"` + unreachable.Error() + `","recovery":"` + hint + `"}}` + "\n"},
	} {
		h.activity = activity.New(t.TempDir(), nil)
		h.store = store.New(reportingBackend{h.backend, h.activity, test.failure}, nil)
		args := []string{"get", "app/TOKEN"}
		if test.json {
			args = []string{"get", "--json", "app/TOKEN"}
		}
		outcome, stdout, stderr := h.run(t, "", args...)
		if outcome.Code != 0 || stdout != "synthetic-app/TOKEN" || stderr != test.want {
			t.Errorf("%q with %v: %+v %q %q", args, test.failure, outcome, stdout, stderr)
		}
	}
}
