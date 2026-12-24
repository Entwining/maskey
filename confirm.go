package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/egoist/mygo"
	// Hosts the Touch ID icon, a view of AppKit's, in the window.
	_ "github.com/egoist/mygo/native"
	"github.com/egoist/mygo/ui"

	"github.com/Entwining/maskey/internal/owner"
	"github.com/Entwining/maskey/internal/store"
)

// confirmation is the window that asks the owner to allow a program's use of
// entries that ask before use.
type confirmation struct {
	use owner.Use
	// shells are the file names of the shells this Mac lists, which the
	// heading looks past.
	shells []string
	claude string
	// touch authenticates in the window with Touch ID or an Apple Watch. It
	// is nil where this Mac offers neither, and once it ended or the owner
	// chose the password.
	touch interface {
		ui.PlatformView
		Authenticate(ctx context.Context, reason string) error
	}
	// stopTouch ends touch's authentication for the password dialog, which
	// offers Touch ID itself and opens once touch has ended: the sensor
	// serves one of them.
	stopTouch context.CancelFunc
	// password authenticates with macOS's own dialog, and asking holds
	// while that shows.
	password owner.Authenticate
	asking   bool
	// again is the owner's choice to allow the same use again for
	// owner.KeepFor, which only an answer that allows carries.
	again bool
	// note says why the last authentication did not allow the use, and
	// measured is the note of the frame the window's height was taken from.
	note, measured string
	// post runs fn on the UI thread and redraws the window.
	post func(fn func())
	// content is what the window shows, kept to measure the height that
	// resize gives the window.
	content   ui.Handle
	resize    func(height int)
	requested int
	// answer ends the window with what it prints: owner.Allowed, owner.Kept,
	// or owner.Denied.
	answer func(string)
}

// confirmUse shows the owner the use on stdin in a window, and prints their
// answer: owner.InWindow starts Maskey so for the service.
func confirmUse() {
	list, _ := os.ReadFile("/etc/shells")
	w := &confirmation{password: owner.NativeAuthenticate, shells: listedShells(list), claude: claudeExecutable()}
	if json.NewDecoder(os.Stdin).Decode(&w.use) != nil || len(w.use.Entries) == 0 {
		os.Exit(2)
	}
	// The window is the whole app: no Dock icon, and no menu bar to take
	// from the app in front.
	mygo.App.SetActivationPolicy(mygo.ActivationPolicyAccessory)
	mygo.App.WhenReady(func() {
		if touch := owner.NewTouch(); touch != nil {
			w.touch = touch
		}
		win := mygo.NewWindow(mygo.WindowOptions{
			Title: "Maskey",
			// A panel shows over the app that asked, in full screen too,
			// and takes the keyboard without bringing Maskey's windows
			// forward.
			Panel:          true,
			Width:          confirmWidth,
			Height:         400,
			UseContentSize: true,
			DisableResize:  true,
			Content:        ui.View(w.view),
		})
		w.post = win.Update
		// Off the UI thread, which is building the frame that asks.
		w.resize = func(height int) { go win.SetContentSize(confirmWidth, height) }
		// The answer is printed before the window closes, which ends the
		// app; a window closed any other way denies.
		answered := false
		write := func(answer string) {
			if !answered {
				answered = true
				os.Stdout.WriteString(answer)
			}
		}
		w.answer = func(answer string) {
			write(answer)
			win.Close()
		}
		win.OnClosed(func() { write(owner.Denied) })
		w.startTouch()
	})
	if err := mygo.App.Run(); err != nil {
		os.Exit(1)
	}
}

const (
	confirmWidth = 480
	touchSize    = 32
)

func (w *confirmation) view(c *ui.Context) {
	c.SetTheme(theme(c.Theme()))
	t := c.Theme()
	v, h := inputPadding(t)
	line := func(s, font string) {
		ui.Text(c, s).Font(font).TextColor(t.Text).Selectable().Padding(v+1, h+1)
	}
	programs := w.programs()
	// MyGo sizes no window of native UI to its content, so the window takes
	// the height the frame before measured. Only the note changes it, and
	// the frame that first shows one asks for the frame that measures it.
	if height := float32(math.Ceil(float64(w.content.Bounds(c).H))); height == 0 || w.note != w.measured {
		w.measured = w.note
		c.Invalidate()
	} else if int(height) != w.requested {
		// The screen can clamp a request. Wait for a change in the
		// content before requesting another size.
		w.requested = int(height)
		if _, shown := c.Size(); height != shown {
			w.resize(w.requested)
		}
	}
	ui.Column(c).Bind(&w.content).Shrink(0).Padding(t.Space(5)).Gap(t.Space(4)).Children(func() {
		// Who asks, and for what.
		ui.Row(c).Gap(t.Space(3.5)).AlignItems(ui.Center).Children(func() {
			entryTile(c, "", store.ValueToken, 44)
			ui.Column(c).Gap(2).MinWidth(0).Children(func() {
				who := "A program"
				if asker := w.asker(); asker != "" {
					who = "“" + asker + "”"
				}
				ui.Text(c, who+" wants to use").TextColor(t.TextMuted)
				if len(w.use.Entries) == 1 {
					ui.Text(c, w.use.Entries[0]).Font(monospace).FontSize(t.FontSize + 4).Bold()
				} else {
					ui.Text(c, fmt.Sprintf("%d entries", len(w.use.Entries))).FontSize(t.FontSize + 4).Bold()
				}
			})
		})
		// The command is what the owner decides on, so it has the width to
		// itself. A long one scrolls, which keeps the buttons in the window,
		// under a scroll bar that shows there is more of it.
		ui.Scroll(c).MaxHeight(180).KeepScrollbars(true).Radius(10).Background(t.Surface).Children(func() {
			ui.Text(c, commandLine(w.use.Command)).Font(monospace).TextColor(t.Text).Selectable().Padding(t.Space(3), t.Space(3.5))
		})
		var fields []func()
		if len(w.use.Entries) > 1 {
			fields = append(fields, func() {
				cardField(c, "Entries", func() {
					ui.Scroll(c).MaxHeight(120).KeepScrollbars(true).Children(func() {
						line(strings.Join(w.use.Entries, "\n"), monospace)
					})
				})
			})
		}
		fields = append(fields,
			func() { cardField(c, "Store", func() { line(w.use.Store, "") }) },
			func() { cardField(c, "Folder", func() { line(cmp.Or(legible(w.use.Dir), "Unavailable"), "") }) },
		)
		if len(programs) > 0 {
			fields = append(fields, func() {
				cardField(c, "Started by", func() { line(strings.Join(programs, ", "), "") })
			})
		}
		card(c, fields...)
		ui.Text(c, "Maskey cannot see what this command does with the value.").TextColor(t.TextMuted)
		// What the owner allows beyond this run, in the words of what the
		// window shows: an answer they keep covers the same owner.Use only.
		if w.use.CanKeep() {
			ui.Column(c).Gap(2).Children(func() {
				ui.Checkbox(c.Key("again"), &w.again, fmt.Sprintf("Allow this again for the next %d minutes", owner.KeepFor/time.Minute)).Disabled(w.asking)
				// Under the label, past the box and its gap.
				ui.Text(c, "Only for these programs, this command, and this folder.").TextColor(t.TextMuted).PaddingStart(t.Space(6))
			})
		} else {
			ui.Text(c, "Some details are unavailable. You can allow this use only once.").TextColor(t.TextMuted)
		}
		if w.note != "" {
			ui.Text(c, w.note).TextColor(t.Danger)
		}
		// As high with the Touch ID icon as without it.
		ui.Row(c).Gap(8).MinHeight(touchSize).AlignItems(ui.Center).Children(func() {
			if w.touch != nil {
				ui.NativeView(c, w.touch).Size(touchSize, touchSize).Shrink(0)
				ui.Text(c, "Authenticate to allow").TextColor(t.TextMuted)
			}
			ui.Box(c).Grow(1)
			if ui.Button(c.Key("deny"), "Deny").MinWidth(toolbarButtonWidth).Disabled(w.asking).Clicked() {
				w.answer(owner.Denied)
			}
			// Return opens macOS's dialog, which allows nothing by itself.
			password := ui.Button
			if w.touch == nil {
				password = ui.PrimaryButton
			}
			if password(c.Key("password"), "Use Password…").Disabled(w.asking).Clicked() || !w.asking && c.Shortcut(0, ui.KeyEnter) {
				w.usePassword()
			}
		})
	})
}

// reason completes macOS's sentence "Maskey is trying to <reason>." It
// counts several entries as the heading does: the window lists them.
func (w *confirmation) reason() string {
	if len(w.use.Entries) > 1 {
		return fmt.Sprintf("allow the use of %d entries", len(w.use.Entries))
	}
	return "allow the use of " + w.use.Entries[0]
}

// startTouch waits for the owner's finger or watch while the window shows.
func (w *confirmation) startTouch() {
	if w.touch == nil {
		return
	}
	ctx, stop := context.WithCancel(context.Background())
	w.stopTouch = stop
	touch := w.touch
	go func() {
		err := touch.Authenticate(ctx, w.reason())
		w.post(func() {
			switch {
			case err == nil:
				w.answer(w.allowed())
			case ctx.Err() != nil:
				w.askPassword()
			default:
				w.touch, w.note = nil, "Touch ID or Apple Watch did not confirm. Use your password."
			}
		})
	}()
}

// allowed is the answer of an owner who authenticated.
func (w *confirmation) allowed() string {
	if w.again {
		return owner.Kept
	}
	return owner.Allowed
}

func (w *confirmation) usePassword() {
	w.asking, w.note = true, ""
	if w.touch != nil {
		// startTouch opens the dialog once touch has ended.
		w.touch = nil
		w.stopTouch()
		return
	}
	w.askPassword()
}

// askPassword shows macOS's dialog.
func (w *confirmation) askPassword() {
	go func() {
		err := w.password(context.Background(), w.reason())
		w.post(func() {
			w.asking = false
			switch {
			case err == nil:
				w.answer(w.allowed())
			case !store.IsKind(err, store.KindCancelled):
				w.note = err.Error()
			}
		})
	}()
}

// login starts the shell of a terminal's tab.
const login = "/usr/bin/login"

// listedShells are the file names of the shells in list, the system's
// /etc/shells, which holds a path a line.
func listedShells(list []byte) []string {
	var names []string
	for line := range strings.Lines(string(list)) {
		if strings.HasPrefix(line, "/") {
			names = append(names, filepath.Base(strings.TrimSpace(line)))
		}
	}
	return names
}

// Claude Code names the executable after its version. Use the installer's
// link for display only, since an unrelated program can have the same name.
func claudeExecutable() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	target, err := os.Readlink(filepath.Join(home, ".local/bin/claude"))
	if err != nil || filepath.Dir(target) != filepath.Join(home, ".local/share/claude/versions") {
		return ""
	}
	return target
}

// asker names the program the heading says wants the entries: the one that
// ran mk, or, where that only runs what another program chose, the nearest
// before it that does not. A shell only runs what another chose, and is
// known by the name of one this Mac lists, since the one Homebrew installs
// has another path; so does login. Where every program is one of these, as
// when a scheduled job is a shell script, the one that ran mk is named. It
// is empty where the kernel knew none.
func (w *confirmation) asker() string {
	var nearest string
	for _, path := range w.use.Programs {
		if path == "" {
			continue
		}
		if path == w.claude {
			return "Claude Code"
		}
		if path != login && !slices.Contains(w.shells, filepath.Base(path)) {
			return program(path)
		}
		if nearest == "" {
			nearest = program(path)
		}
	}
	return nearest
}

func (w *confirmation) programs() []string {
	var names []string
	for _, path := range w.use.Programs {
		switch path {
		case "":
			continue
		case w.claude:
			names = append(names, "Claude Code "+program(path))
		default:
			names = append(names, program(path))
		}
	}
	return names
}

// program names the program at path: an app by its bundle's name, another
// program by its file's.
func program(path string) string {
	name := filepath.Base(path)
	if bundle, _, ok := strings.Cut(path, ".app/"); ok {
		name = filepath.Base(bundle)
	}
	return legible(name)
}

// legible is a name as the owner reads it. One with a character that would
// hide, reorder, or break text is quoted as Go quotes a string, which shows
// that character as its escape, so that no name changes what the window
// appears to say.
func legible(name string) string {
	if strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return strconv.Quote(name)
	}
	return name
}

// commandLine is mk's command line as the owner reads it. An argument with
// anything but the characters of plain words is quoted as legible quotes a
// name.
func commandLine(args []string) string {
	if len(args) == 0 {
		return "Command unavailable"
	}
	words := []string{"mk"}
	for _, arg := range args {
		if arg == "" || strings.Trim(arg, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789%+,-./:=@_") != "" {
			arg = strconv.Quote(arg)
		}
		words = append(words, arg)
	}
	return strings.Join(words, " ")
}
