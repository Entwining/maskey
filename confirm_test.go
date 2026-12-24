package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/Entwining/maskey/internal/owner"
	"github.com/Entwining/maskey/internal/store"
)

// fakeTouch is a Touch ID that ends as result says once it is sent, or
// stopped: at once, or with ending set, as it says once that is sent.
type fakeTouch struct{ result, ending chan error }

func (fakeTouch) NativeView() uintptr { return 0 }

func (f fakeTouch) Authenticate(ctx context.Context, _ string) error {
	select {
	case err := <-f.result:
		return err
	case <-ctx.Done():
		if f.ending != nil {
			return <-f.ending
		}
		return &store.Error{Kind: store.KindCancelled, Message: "cancelled"}
	}
}

// confirmHarness shows a confirmation, whose work off the UI thread posts
// its results to a channel that apply drains.
type confirmHarness struct {
	t       *testing.T
	w       *confirmation
	tt      *ui.Tester
	posted  chan func()
	answers []string
	// reasons are what the password dialog was asked to show, and refusal
	// how it ends.
	reasons []string
	refusal error
	// height is the height the window was last given.
	height int
}

func newConfirmation(t *testing.T, use owner.Use, touch *fakeTouch) *confirmHarness {
	t.Helper()
	h := &confirmHarness{t: t, posted: make(chan func(), 4)}
	h.w = &confirmation{use: use, shells: listedShells([]byte(syntheticShells)), claude: claudeExecutable(), post: func(fn func()) { h.posted <- fn }}
	h.w.answer = func(answer string) { h.answers = append(h.answers, answer) }
	h.w.resize = func(height int) { h.height = height }
	h.w.password = func(_ context.Context, reason string) error {
		h.reasons = append(h.reasons, reason)
		return h.refusal
	}
	if touch != nil {
		h.w.touch = touch
	}
	h.tt = ui.NewTester(h.w.view, confirmWidth, 480)
	h.w.startTouch()
	h.tt.Frame()
	return h
}

// apply runs the result of one authentication on the UI thread.
func (h *confirmHarness) apply() {
	h.t.Helper()
	(<-h.posted)()
	h.tt.Frame()
}

func (h *confirmHarness) click(label string) {
	h.t.Helper()
	if err := h.tt.Click(label); err != nil {
		h.t.Fatal(err)
	}
}

// syntheticShells is a Mac's list of shells, with one commented out.
const syntheticShells = "# Shells of this Mac.\n#/opt/tools/bin/fish\n\n/bin/bash\n/bin/sh\n/bin/zsh\n"

var syntheticUse = owner.Use{
	Programs: []string{"/bin/zsh", "/opt/tools/bin/agent", "/Applications/Terminal Emulator.app/Contents/MacOS/emulator"},
	Store:    "icloud",
	Entries:  []string{"app/API_TOKEN"},
	Command:  []string{"run", "app/API_TOKEN", "--", "curl", "-H", "X-Token: $API_TOKEN", "https://example.test/v1"},
	Dir:      "/Users/someone/Code/project",
}

// The window says who asks, for which entry of which store, with what
// command and where, that Maskey cannot tell what the command does, and
// what keeping the answer allows.
func TestConfirmationShowsTheUse(t *testing.T) {
	h := newConfirmation(t, syntheticUse, nil)
	for _, text := range []string{
		"“agent” wants to use",
		"app/API_TOKEN",
		"icloud",
		`mk run app/API_TOKEN -- curl -H "X-Token: $API_TOKEN" https://example.test/v1`,
		"/Users/someone/Code/project",
		"zsh, agent, Terminal Emulator",
		"Maskey cannot see what this command does with the value.",
		keepAnswer,
		"Only for these programs, this command, and this folder.",
	} {
		if !h.tt.HasText(text) {
			t.Errorf("the window does not show %q; it shows %q", text, h.tt.Texts())
		}
	}
	if h.tt.HasText("Authenticate to allow") {
		t.Error("the window offers Touch ID on a Mac that has none")
	}
	// The window takes its content's height, which ends under the buttons.
	deny, _ := h.tt.Find("Deny")
	if float32(h.height) < deny.Y+deny.H || h.height > 440 {
		t.Errorf("the window was given the height %d for content whose buttons end at %v", h.height, deny.Y+deny.H)
	}
}

// The heading names the program that ran mk, looking past the shells this
// Mac lists, whatever their path, and past the login of a terminal's tab.
func TestConfirmationNamesWhoRanTheCommand(t *testing.T) {
	const (
		agent    = "/opt/tools/bin/agent"
		terminal = "/Applications/Terminal Emulator.app/Contents/MacOS/emulator"
	)
	for _, c := range []struct {
		when     string
		programs []string
		want     string
	}{
		{"an agent's command", []string{"/opt/homebrew/Cellar/bash/5.3/bin/bash", agent, "/bin/zsh", login, terminal}, "“agent”"},
		{"a command typed in a terminal", []string{"/bin/zsh", login, terminal}, "“Terminal Emulator”"},
		{"a script run in a terminal", []string{"/bin/bash", "/bin/zsh", login, terminal}, "“Terminal Emulator”"},
		{"a credential helper", []string{"/bin/sh", "/opt/tools/libexec/git-remote-https", "/opt/tools/bin/git", "/bin/zsh", agent}, "“git-remote-https”"},
		{"a wrapper", []string{"/opt/tools/bin/timeout", "/bin/zsh", agent}, "“timeout”"},
		{"a shell this Mac does not list", []string{"/opt/tools/bin/fish", agent}, "“fish”"},
		{"a job that is a shell script", []string{"", "/bin/sh", "/bin/zsh"}, "“sh”"},
		{"programs the kernel no longer knew", []string{"", ""}, "A program"},
	} {
		use := syntheticUse
		use.Programs = c.programs
		h := newConfirmation(t, use, nil)
		if want := c.want + " wants to use"; !h.tt.HasText(want) {
			t.Errorf("for %s, the window does not show %q; it shows %q", c.when, want, h.tt.Texts())
		}
	}
}

func TestConfirmationNamesAVersionedClaudeExecutable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	link := filepath.Join(home, ".local/bin/claude")
	exe := filepath.Join(home, ".local/share/claude/versions/2.1.0")
	for _, path := range []string{link, exe} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(exe, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	use := syntheticUse
	use.Programs = []string{"/bin/bash", exe, "/opt/bin/node"}
	h := newConfirmation(t, use, nil)
	if !h.tt.HasText("“Claude Code” wants to use") || !h.tt.HasText("bash, Claude Code 2.1.0, node") || h.w.use.Programs[1] != exe {
		t.Errorf("versioned executable: %q, %v", h.tt.Texts(), h.w.use.Programs)
	}
	use.Programs = []string{"/opt/bin/2.1.0"}
	if h := newConfirmation(t, use, nil); !h.tt.HasText("“2.1.0” wants to use") {
		t.Errorf("unrelated executable: %q", h.tt.Texts())
	}
}

func TestConfirmationCannotKeepAnIncompleteUse(t *testing.T) {
	use := syntheticUse
	use.Dir = ""
	h := newConfirmation(t, use, nil)
	if h.tt.HasText(keepAnswer) || !h.tt.HasText("Unavailable") {
		t.Errorf("missing folder: %q", h.tt.Texts())
	}
	h.w.resize = func(int) { t.Error("a fixed-size screen keeps receiving resize requests") }
	h.tt.Frame()
	h.tt.Frame()
}

// Several entries are counted in the title and in macOS's dialog, and
// listed, and a caller the kernel no longer knew is not named.
func TestConfirmationOfSeveralEntries(t *testing.T) {
	use := syntheticUse
	use.Programs, use.Entries = []string{""}, []string{"app/API_TOKEN", "db/PASSWORD"}
	h := newConfirmation(t, use, nil)
	for _, text := range []string{"A program wants to use", "2 entries", "app/API_TOKEN\ndb/PASSWORD"} {
		if !h.tt.HasText(text) {
			t.Errorf("the window does not show %q; it shows %q", text, h.tt.Texts())
		}
	}
	if h.tt.HasText("Started by") {
		t.Error("the window names a caller it does not know")
	}
	h.click("Use Password…")
	h.apply()
	if !slices.Equal(h.reasons, []string{"allow the use of 2 entries"}) {
		t.Errorf("the password dialog was asked with %q", h.reasons)
	}
}

// A long command and a long list of entries scroll, so the window stays on
// the screen with its buttons, and a name cannot add lines to it.
func TestConfirmationOfLongUse(t *testing.T) {
	use := syntheticUse
	use.Programs, use.Dir = append([]string{"/tmp/z\u202esh"}, use.Programs[1:]...), "/tmp/x\n\nAllowed earlier today"
	use.Command = []string{"run", "app", "--", "sh", "-c", strings.Repeat("echo one line of a script\n", 60)}
	for i := range 40 {
		use.Entries = append(use.Entries, fmt.Sprintf("app/TOKEN_%d", i))
	}
	h := newConfirmation(t, use, nil)
	if h.height == 0 || h.height > 700 {
		t.Errorf("the window was given the height %d", h.height)
	}
	for _, text := range []string{`"/tmp/x\n\nAllowed earlier today"`, `"z\u202esh", agent, Terminal Emulator`} {
		if !h.tt.HasText(text) {
			t.Errorf("the window does not show %q; it shows %q", text, h.tt.Texts())
		}
	}
}

// Deny answers at once. The password button and Return ask macOS, and only
// an authentication allows: a cancelled dialog leaves the window open, and a
// Mac that cannot ask says so.
func TestConfirmationAnswers(t *testing.T) {
	h := newConfirmation(t, syntheticUse, nil)
	h.click("Deny")
	if !slices.Equal(h.answers, []string{owner.Denied}) {
		t.Fatalf("Deny answered %q", h.answers)
	}

	h = newConfirmation(t, syntheticUse, nil)
	h.refusal = &store.Error{Kind: store.KindCancelled, Message: "the owner did not authenticate"}
	h.click("Use Password…")
	h.apply()
	if len(h.answers) != 0 || h.w.note != "" {
		t.Fatalf("a cancelled dialog answered %q with the note %q", h.answers, h.w.note)
	}
	h.refusal = &store.Error{Kind: store.KindPrerequisite, Message: "this Mac cannot ask its owner to authenticate"}
	h.tt.Key(0, ui.KeyEnter)
	h.apply()
	if len(h.answers) != 0 || !h.tt.HasText("this Mac cannot ask its owner to authenticate") {
		t.Fatalf("a Mac that cannot ask answered %q and shows %q", h.answers, h.tt.Texts())
	}
	h.refusal = nil
	h.click("Use Password…")
	h.apply()
	if !slices.Equal(h.answers, []string{owner.Allowed}) || !slices.Equal(h.reasons, slices.Repeat([]string{"allow the use of app/API_TOKEN"}, 3)) {
		t.Fatalf("the password answered %q, asked with %q", h.answers, h.reasons)
	}
}

const keepAnswer = "Allow this again for the next 10 minutes"

// The owner keeps the answer by ticking the box before they authenticate,
// with Touch ID or the password, and only an answer that allows is kept.
func TestConfirmationKeepsTheAnswer(t *testing.T) {
	touch := &fakeTouch{result: make(chan error, 1)}
	h := newConfirmation(t, syntheticUse, touch)
	h.click(keepAnswer)
	touch.result <- nil
	h.apply()
	if !slices.Equal(h.answers, []string{owner.Kept}) {
		t.Errorf("Touch ID with the box ticked answered %q", h.answers)
	}

	h = newConfirmation(t, syntheticUse, nil)
	h.click(keepAnswer)
	h.click("Use Password…")
	h.apply()
	if !slices.Equal(h.answers, []string{owner.Kept}) {
		t.Errorf("the password with the box ticked answered %q", h.answers)
	}

	h = newConfirmation(t, syntheticUse, nil)
	h.click(keepAnswer)
	h.click(keepAnswer)
	h.click("Use Password…")
	h.apply()
	if !slices.Equal(h.answers, []string{owner.Allowed}) {
		t.Errorf("the password with the box cleared again answered %q", h.answers)
	}

	h = newConfirmation(t, syntheticUse, nil)
	h.click(keepAnswer)
	h.click("Deny")
	if !slices.Equal(h.answers, []string{owner.Denied}) {
		t.Errorf("Deny with the box ticked answered %q", h.answers)
	}
}

// Touch ID allows by itself. One that ends otherwise leaves the password,
// and choosing the password ends it, since the dialog offers it too.
func TestConfirmationTouch(t *testing.T) {
	touch := &fakeTouch{result: make(chan error, 1)}
	h := newConfirmation(t, syntheticUse, touch)
	if !h.tt.HasText("Authenticate to allow") {
		t.Fatalf("the window does not offer Touch ID; it shows %q", h.tt.Texts())
	}
	touch.result <- nil
	h.apply()
	if !slices.Equal(h.answers, []string{owner.Allowed}) {
		t.Fatalf("Touch ID answered %q", h.answers)
	}

	h = newConfirmation(t, syntheticUse, touch)
	without := h.height
	touch.result <- errors.New("no match")
	h.apply()
	if len(h.answers) != 0 || h.tt.HasText("Authenticate to allow") || !strings.Contains(h.w.note, "Use your password") {
		t.Fatalf("a failed Touch ID answered %q, with the note %q", h.answers, h.w.note)
	}
	if h.height <= without {
		t.Errorf("the window kept the height %d for content a note made higher", h.height)
	}

	h = newConfirmation(t, syntheticUse, touch)
	h.click("Use Password…")
	// The stopped Touch ID and the dialog both report.
	h.apply()
	h.apply()
	if !slices.Equal(h.answers, []string{owner.Allowed}) || h.w.note != "" {
		t.Fatalf("the password beside Touch ID answered %q, with the note %q", h.answers, h.w.note)
	}
}

// The password dialog opens once the Touch ID it replaces has ended, and not
// at all when that ended with the owner's finger.
func TestConfirmationPasswordFollowsTouch(t *testing.T) {
	touch := &fakeTouch{ending: make(chan error)}
	h := newConfirmation(t, syntheticUse, touch)
	h.click("Use Password…")
	select {
	case <-h.posted:
		t.Fatal("the password dialog opened while Touch ID was ending")
	case <-time.After(50 * time.Millisecond):
	}
	touch.ending <- &store.Error{Kind: store.KindCancelled, Message: "cancelled"}
	h.apply()
	h.apply()
	if !slices.Equal(h.answers, []string{owner.Allowed}) || len(h.reasons) != 1 {
		t.Fatalf("the password after Touch ID answered %q, asked %d times", h.answers, len(h.reasons))
	}

	h = newConfirmation(t, syntheticUse, touch)
	h.click("Use Password…")
	touch.ending <- nil
	h.apply()
	if !slices.Equal(h.answers, []string{owner.Allowed}) || len(h.reasons) != 0 {
		t.Fatalf("Touch ID that matched as the owner chose the password answered %q, with %d password dialogs", h.answers, len(h.reasons))
	}
}

// What a command line shows is what mk was given: an argument that is not
// plain is quoted, and a character that would hide or reorder text shows as
// its escape.
func TestCommandLine(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"run", "app/A", "--", "sh", "-c", "echo $A\ntrue", ""}, `mk run app/A -- sh -c "echo $A\ntrue" ""`},
		{[]string{"run", "app/A", "--", "echo", "safe\u202egnp.exe", "\x1b[2K"}, `mk run app/A -- echo "safe\u202egnp.exe" "\x1b[2K"`},
	} {
		if got := commandLine(tc.args); got != tc.want {
			t.Errorf("commandLine(%q) = %s, want %s", tc.args, got, tc.want)
		}
	}
}
