package owner

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Entwining/maskey/internal/store"
)

// window returns a Confirm whose window is a shell script.
func window(t *testing.T, script string) (Confirm, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "maskey")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return InWindow(path, Clock), path
}

// A window can fail after printing a complete answer. Only its output
// decides whether the owner allowed the use.
func TestInWindow(t *testing.T) {
	ctx := context.Background()
	use := Use{Programs: []string{"/bin/zsh", "/sbin/launchd"}, Store: "icloud", Entries: []string{"ns/A"}, Command: []string{"run", "--", "deploy"}, Dir: "/work"}
	for _, test := range []struct {
		name, script string
		want         store.Kind
	}{
		{"allowed, by a window that then failed", `echo allowed; exit 1`, ""},
		{"denied", `echo denied`, store.KindCancelled},
		{"more than an answer", `echo allowed; echo allowed`, store.KindPrerequisite},
		{"no answer", `exit 0`, store.KindPrerequisite},
	} {
		confirm, path := window(t, `echo "$@" > "$0.args"; cat > "$0.use"; `+test.script)
		if how, err := confirm(ctx, use); store.KindOf(err) != test.want || (err == nil) != (test.want == "") || (how == Window) != (err == nil) {
			t.Errorf("%s: %q, %v, want kind %q", test.name, how, err, test.want)
		}
		args, _ := os.ReadFile(path + ".args")
		shown, _ := os.ReadFile(path + ".use")
		var got Use
		if err := json.Unmarshal(shown, &got); err != nil || !reflect.DeepEqual(got, use) || string(args) != ConfirmArg+"\n" {
			t.Errorf("%s: the window started with %q and was given %s, %v", test.name, args, shown, err)
		}
	}
	if _, err := InWindow(filepath.Join(t.TempDir(), "missing"), Clock)(ctx, use); !store.IsKind(err, store.KindPrerequisite) {
		t.Errorf("a window that cannot start: %v", err)
	}

	// A request that ends closes its window.
	confirm, path := window(t, `touch "$0.open"; exec sleep 30`)
	ending, end := context.WithCancel(ctx)
	go func() {
		for {
			if _, err := os.Stat(path + ".open"); err == nil {
				end()
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	started := time.Now()
	if _, err := confirm(ending, use); !store.IsKind(err, store.KindCancelled) || time.Since(started) > 10*time.Second {
		t.Errorf("a request that ended: %v after %v", err, time.Since(started))
	}

	// One window shows at a time.
	confirm, path = window(t, `echo open >> "$0.log"; sleep 0.2; echo closed >> "$0.log"; echo allowed`)
	var asking sync.WaitGroup
	for range 2 {
		asking.Go(func() {
			if _, err := confirm(ctx, use); err != nil {
				t.Error(err)
			}
		})
	}
	asking.Wait()
	if log, _ := os.ReadFile(path + ".log"); string(log) != "open\nclosed\nopen\nclosed\n" {
		t.Errorf("two windows:\n%s", log)
	}
}

func TestWindowKeepsHomeAfterTheServiceClearsItsEnvironment(t *testing.T) {
	t.Setenv("HOME", "/Users/owner")
	confirm, _ := window(t, `cat >/dev/null; test "$HOME" = /Users/owner && echo allowed`)
	t.Setenv("HOME", "")
	if _, err := confirm(t.Context(), Use{}); err != nil {
		t.Fatal(err)
	}
}

func TestKeptAnswerStartsBeforeTheWindowCloses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maskey")
	script := `#!/bin/sh
cat >/dev/null
if test -e "$0.closed"; then echo denied; exit; fi
touch "$0.open"
echo 'allowed and kept'
for i in $(seq 1 100); do
    test -e "$0.received" && break
    sleep 0.01
done
touch "$0.closed"
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	confirm := InWindow(path, func() (time.Duration, bool) {
		if _, err := os.Stat(path + ".closed"); err == nil {
			return KeepFor, true
		}
		if _, err := os.Stat(path + ".open"); err == nil {
			if err := os.WriteFile(path+".received", nil, 0o600); err != nil {
				t.Error(err)
			}
		}
		return 0, true
	})
	use := Use{Programs: []string{"/bin/sh"}, Store: "icloud", Entries: []string{"ns/A"}, Command: []string{"get", "ns/A"}, Dir: "/work"}
	if how, err := confirm(t.Context(), use); err != nil || how != Window {
		t.Fatal(how, err)
	}
	if how, err := confirm(t.Context(), use); !store.IsKind(err, store.KindCancelled) || how != "" {
		t.Errorf("after the window took the whole interval to close: %q, %v", how, err)
	}
}

func TestIncompleteUseAsksEveryTime(t *testing.T) {
	confirm, _ := window(t, `cat >/dev/null; echo 'allowed and kept'`)
	for _, use := range []Use{
		{Dir: "/work", Programs: []string{""}},
		{Dir: "/work", Programs: []string{"/bin/sh", "login"}},
		{Dir: "/work", Programs: []string{"/bin/sh", ""}},
		{Programs: []string{"/bin/sh"}},
	} {
		use.Store, use.Entries, use.Command = "icloud", []string{"ns/A"}, []string{"get", "ns/A"}
		for range 2 {
			if how, err := confirm(t.Context(), use); err != nil || how != Window {
				t.Errorf("incomplete use %+v: %q, %v", use, how, err)
			}
		}
	}
}

// An answer the owner keeps allows the same use again without a window,
// until KeepFor after the answer whatever used it since, and no other use.
// An answer they do not keep allows one use.
func TestKeptAnswer(t *testing.T) {
	ctx := context.Background()
	var now time.Duration
	var mu sync.Mutex
	clock := func() (time.Duration, bool) {
		mu.Lock()
		defer mu.Unlock()
		return now, now >= 0
	}
	at := func(t time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		now = t
	}
	use := Use{Programs: []string{"/bin/zsh"}, Store: "icloud", Entries: []string{"ns/A"}, Command: []string{"run", "--", "test"}, Dir: "/work"}
	path := filepath.Join(t.TempDir(), "maskey")
	script := "#!/bin/sh\ncat >> \"$0.log\"; echo >> \"$0.log\"; sleep 0.2; cat \"$0.answer\"\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	answer := func(a string) {
		if err := os.WriteFile(path+".answer", []byte(a), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	confirm := InWindow(path, clock)
	// asked is how each of uses was allowed, asked for at once, and how
	// many windows that took.
	shown := 0
	asked := func(uses ...Use) ([]string, int) {
		t.Helper()
		how := make([]string, len(uses))
		var asking sync.WaitGroup
		for i, use := range uses {
			asking.Go(func() {
				var err error
				if how[i], err = confirm(ctx, use); err != nil {
					t.Error(err)
				}
			})
		}
		asking.Wait()
		log, _ := os.ReadFile(path + ".log")
		before := shown
		shown = bytes.Count(log, []byte("\n"))
		slices.Sort(how)
		return how, shown - before
	}
	expect := func(what string, uses []Use, wantHow []string, wantWindows int) {
		t.Helper()
		if how, windows := asked(uses...); !slices.Equal(how, wantHow) || windows != wantWindows {
			t.Errorf("%s: allowed by %q in %d windows, want %q in %d", what, how, windows, wantHow, wantWindows)
		}
	}
	elsewhere := use
	elsewhere.Dir = "/elsewhere"

	answer(Allowed)
	expect("an answer", []Use{use}, []string{Window}, 1)
	expect("the same use after an answer that was not kept", []Use{use}, []string{Window}, 1)
	answer(Kept)
	// The second waits for the first's window, whose answer covers it.
	expect("the same use twice at once", []Use{use, use}, []string{Reused, Window}, 1)
	stopped, stop := context.WithCancel(ctx)
	stop()
	if how, err := confirm(stopped, use); !store.IsKind(err, store.KindCancelled) || how != "" {
		t.Errorf("withdrawn request: %q, %v", how, err)
	}
	at(KeepFor - time.Second)
	expect("the same use while the answer is kept", []Use{use}, []string{Reused}, 0)
	answer(Allowed)
	expect("another use", []Use{elsewhere}, []string{Window}, 1)
	at(KeepFor)
	expect("the same use once the answer ended", []Use{use}, []string{Window}, 1)
	answer(Kept)
	at(-1)
	expect("a kept answer without a clock", []Use{use, use}, []string{Window, Window}, 2)
}
