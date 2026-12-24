package main

import (
	"context"
	"errors"
	"log"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/updater"
	"github.com/egoist/mygo/plugins/updater/native"
	"github.com/egoist/mygo/ui"

	"github.com/Entwining/maskey/internal/activity"
	"github.com/Entwining/maskey/internal/agent"
	"github.com/Entwining/maskey/internal/keychain"
	"github.com/Entwining/maskey/internal/owner"
	"github.com/Entwining/maskey/internal/store"
	"github.com/Entwining/maskey/internal/stores"
)

const (
	titleBarHeight      = 52
	sidebarDefaultWidth = 220
	sidebarMinWidth     = 160
	sidebarMaxWidth     = 320
	listDefaultWidth    = 280
	listMinWidth        = 240
	listMaxWidth        = 480
	// detailMinWidth fits the detail's toolbar with its two button slots and
	// the search field at its minimum width, the gaps before each, and the
	// toolbar's padding: 18 before its content and 12 after.
	detailMinWidth = 18 + 3*8 + 2*toolbarButtonWidth + searchMinWidth + 12
	// windowMinWidth fits the panes at their minimum widths, with the lines
	// between them.
	windowMinWidth    = sidebarMinWidth + 1 + listMinWidth + 1 + detailMinWidth
	sidebarButtonSize = 28
	// toolbarButtonWidth fits Edit, Save, Add, Cancel, and Close, which take
	// turns in the detail's two button slots, so that opening, saving, and
	// closing a form move nothing in its toolbar.
	toolbarButtonWidth = 80
	// The search field shrinks from searchWidth to searchMinWidth as the
	// window narrows to its minimum width; searchMinWidth still holds the
	// icon, some text, and the clear button.
	searchWidth    = 220
	searchMinWidth = 124
	monospace      = "monospace"
	hiddenValue    = "••••••••••••"
	// allNamespaces is the sidebar's item for every entry of the stores shown. A
	// namespace's item has a ":" after its store, so this never stands for
	// one.
	allNamespaces = "*"
)

func runGUI() {
	record := activityLog(func(err error) { log.Print(err) })
	ctx := activity.WithCaller(context.Background(), activity.Self())
	var layoutPath string
	if dir, err := mygo.App.Path(mygo.PathUserData); err != nil {
		log.Print("the window's layout is not remembered: ", err)
	} else {
		layoutPath = filepath.Join(dir, layoutFile)
	}
	g := newGUI(ctx, store.New(store.Recorded(keychain.New(store.Service), record), record), owner.NewApproval(owner.NativeAuthenticate, owner.Clock, "changes in this window to what programs may do with entries").Approve, layoutPath)
	warn := func(err error) { log.Print(err) }
	service := agent.NewRemote(stores.Connection{ID: stores.ICloud}, record, warn, true)
	g.service = service
	g.loadStores = func() (stores.Config, error) { return storesConfig(ctx, service) }
	g.showSettings = func() { showSettingsWindow(g) }
	// The service holds a remote store's access token and the owner's
	// approval of what programs may do with its entries, so the window
	// reaches one through it.
	g.remoteStore = func(connection stores.Connection) storeAccess {
		client := agent.NewWindowRemote(connection, record, warn, true)
		return storeAccess{store.New(client, record), func(ctx context.Context, ref store.Ref, granted bool) error {
			_, _, err := client.ChangeProgramAccess(ctx, []store.Ref{ref}, granted)
			return err
		}, client.ChangeAsk}
	}
	mygo.Use(native.Plugin)
	mygo.App.WhenReady(func() {
		win := mygo.NewWindow(mygo.WindowOptions{
			Title:     "Maskey",
			Width:     980,
			Height:    600,
			MinWidth:  windowMinWidth,
			MinHeight: 420,
			StateKey:  "main",
			// The window controls sit over the sidebar, as in Finder and Notes.
			TitleBarStyle:  mygo.TitleBarHiddenInset,
			TitleBarHeight: titleBarHeight,
			Vibrancy:       mygo.VibrancySidebar,
			Content:        ui.View(g.view),
		})
		g.post = win.Update
		g.showMessage = func(a alert) (int, error) { return showSheet(win, a) }
		g.clipboard = generalPasteboard{}
		g.updateItem, g.checkForUpdates = updater.MenuItem(), updater.CheckForUpdates
		g.checkLabel = g.updateItem.Label
		updater.OnChange(func() {
			version := updater.AvailableVersion()
			g.post(func() { g.showUpdate(version) })
		})
		mygo.App.OnDidBecomeActive(func() { g.post(g.remindUpdate) })
		mygo.App.SetMenu(mygo.NewMenu([]*mygo.MenuItem{
			{Role: mygo.RoleAppMenu, Submenu: []*mygo.MenuItem{
				{Role: mygo.RoleAbout},
				g.updateItem,
				mygo.Separator(),
				{Label: "Settings…", Accelerator: "CmdOrCtrl+,", Click: g.onMenu(g.showSettings)},
				{Label: "Install Command Line Tool…", Click: g.onMenu(g.installCLI)},
				mygo.Separator(),
				{Role: mygo.RoleServices},
				mygo.Separator(),
				{Role: mygo.RoleHide},
				{Role: mygo.RoleHideOthers},
				{Role: mygo.RoleUnhide},
				mygo.Separator(),
				{Role: mygo.RoleQuit},
			}},
			{Role: mygo.RoleFileMenu, Submenu: []*mygo.MenuItem{
				g.newItem,
				mygo.Separator(),
				{Role: mygo.RoleClose},
			}},
			// MyGo's standard Edit menu, with the entry's Delete… in place of
			// Delete, which MyGo gives the list no way to take, and without
			// Speech: only NSTextView and NSTextField start speaking, and
			// MyGo's text is neither.
			{Role: mygo.RoleEditMenu, Submenu: []*mygo.MenuItem{
				{Role: mygo.RoleUndo},
				{Role: mygo.RoleRedo},
				mygo.Separator(),
				{Role: mygo.RoleCut},
				{Role: mygo.RoleCopy},
				{Role: mygo.RolePaste},
				{Role: mygo.RolePasteAndMatchStyle},
				g.entryItems.delete,
				{Role: mygo.RoleSelectAll},
				mygo.Separator(),
				g.entryItems.edit,
			}},
			{Role: mygo.RoleViewMenu, Submenu: []*mygo.MenuItem{
				g.entryItems.reveal,
				mygo.Separator(),
				{Label: "Reload", Accelerator: "CmdOrCtrl+R", Click: g.onMenu(g.refresh)},
				mygo.Separator(),
				g.sidebarItem,
				{Role: mygo.RoleToggleFullScreen},
			}},
			{Role: mygo.RoleWindowMenu},
		}))
		// Edits made with mk show up when the window comes back.
		win.OnFocus(g.refresh)
		// Closing the window or quitting waits for a write to finish, so
		// that its outcome is recorded and shown, and for an answer about
		// unsaved changes. Both events arrive on the UI thread.
		g.closeWindow, g.quitApp = win.Close, mygo.App.Quit
		win.OnClose(func(e *mygo.CloseEvent) {
			if g.beforeExit(closeExit) {
				e.PreventDefault()
			}
		})
		mygo.App.OnBeforeQuit(func(e *mygo.QuitEvent) {
			if g.beforeExit(quitExit) {
				e.PreventDefault()
			}
		})
		win.OnClosed(g.close)
		// A copy's timer ends with the app, so quitting clears the copy
		// early rather than leave it on the clipboard with nothing to clear
		// it. Closing the window while another, such as the update window,
		// keeps the app running leaves the timer running.
		mygo.App.OnWillQuit(func(*mygo.QuitEvent) { g.clearCopy() })
		g.refresh()
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}

// gui is the window's state. Store calls run on goroutines and publish
// their results through post, which runs a function on the UI thread.
type gui struct {
	// ctx is every operation's context, which names the window's caller.
	ctx context.Context
	// stores are this Mac's stores as last read, which storesRead says has
	// happened, and storesErr is why the latest reading failed, "" if it
	// did not. listed holds what the window shows of each store, by ID.
	// loadStores reads them; icloud is the built-in store and remoteStore
	// opens another.
	stores      stores.Config
	storesRead  bool
	storesErr   string
	listed      map[string]*listedStore
	loadStores  func() (stores.Config, error)
	icloud      storeAccess
	remoteStore func(connection stores.Connection) storeAccess
	// service changes this Mac's stores for the Settings window.
	service  storeService
	settings settings
	// showSettings opens the Settings window, or brings the open one
	// forward.
	showSettings func()
	post         func(func())
	// clipboard takes the values the window copies; clearLater runs a
	// function after a delay, on a goroutine of its own.
	clipboard  valueClipboard
	clearLater func(time.Duration, func())
	closed     bool
	pending    int
	// closeWindow closes the window at once; quitApp starts a quit, which
	// runs later.
	closeWindow, quitApp func()
	// showMessage shows an alert and waits for the index of the button
	// chosen.
	showMessage func(alert) (int, error)
	entryItems  entryItems
	// newItem is File ▸ New Entry, enabled once a new entry has a store to
	// go to.
	newItem       *mygo.MenuItem
	sidebarItem   *mygo.MenuItem
	sidebarHidden bool
	// updateItem is the updater's menu item, whose label is checkLabel until
	// the updater finds a newer version; checkForUpdates opens the update
	// window.
	updateItem      *mygo.MenuItem
	checkLabel      string
	checkForUpdates func()
	// update is the newer version the updater found, "" for none, shown
	// since updateSince; reminded is the last version for which the update
	// window opened on its own.
	update      string
	updateSince time.Time
	reminded    string
	// The sidebar's and the list's widths, as fitted to the window.
	sidebarWidth, listWidth float32
	// layoutPath is where the layout is saved as the window closes; ""
	// keeps none.
	layoutPath string

	filter    string // the store shown alone, "" for every store
	scope     scope  // the sidebar's choice within the stores shown
	listToken int

	// A query searches every namespace of the stores shown, not the one
	// chosen.
	query  string
	search ui.Handle
	// sidebarList is the sidebar's list of namespaces.
	sidebarList ui.Handle
	// The form fields an error can send the focus back to.
	namespaceField ui.Handle
	nameField      ui.Handle
	valueField     ui.Handle
	list           ui.ListState
	row            int
	nameText       ui.Handle
	namespaceText  ui.Handle
	// entry is the entry chosen, zero for none; while a form is open, the
	// form's entry while the listing has it, zero for a new one.
	entry entryID
	pick  entryID // the entry to choose once the list includes it
	// moves counts the user's choices of entry, namespace, form, and
	// search, so that a write landing later can tell whether the user has
	// moved on.
	moves int

	// At most one value shows, the chosen entry's; choosing another hides it.
	selToken    int
	readAction  string // "reveal" or "copy" while the chosen entry's value loads
	revealed    string
	copied      bool
	copiedUntil time.Time
	// clearCopy clears the clipboard if it still holds the latest value
	// copied.
	clearCopy func()

	write *write // nil while none runs
	// exit is the close or quit waiting for the write, the installation of
	// the command line tool, or the Settings window's change to this Mac's
	// stores to finish.
	exit exit

	form form
	// confirmLeave holds while the question about the form's unsaved
	// changes is open.
	confirmLeave bool

	cliInstalling bool
}

// newGUI makes the window's state, with the layout saved at layoutPath.
func newGUI(ctx context.Context, s *store.Store, approve store.Approve, layoutPath string) *gui {
	l := loadLayout(layoutPath)
	icloud := storeAccess{s, func(ctx context.Context, ref store.Ref, granted bool) error {
		_, _, err := s.ChangeAccess(ctx, []store.Ref{ref}, granted, approve)
		return err
	}, func(ctx context.Context, ref store.Ref, on bool) error { return s.ChangeAsk(ctx, ref, on, approve) }}
	onlyICloud := stores.Config{Default: stores.ICloud}
	// What the person at the window reads, they chose to read: no entry
	// asks them before that use.
	g := &gui{ctx: store.WithOwner(ctx), icloud: icloud, stores: onlyICloud, listed: map[string]*listedStore{stores.ICloud: {}},
		loadStores: func() (stores.Config, error) { return onlyICloud, nil },
		layoutPath: layoutPath,
		clearLater: func(delay time.Duration, fn func()) { time.AfterFunc(delay, fn) }, clearCopy: func() {},
		sidebarHidden: l.SidebarHidden, sidebarWidth: l.SidebarWidth, listWidth: l.ListWidth}
	g.entryItems = newEntryItems(g)
	g.newItem = &mygo.MenuItem{Label: "New Entry", Accelerator: "CmdOrCtrl+N", Disabled: true, Click: g.onMenu(g.openNew)}
	g.sidebarItem = &mygo.MenuItem{Label: g.sidebarLabel(), Accelerator: "Ctrl+Cmd+S", Click: g.onMenu(g.toggleSidebar)}
	return g
}

// onMenu runs fn when a menu item is chosen, through post, so that the
// window redraws after it.
func (g *gui) onMenu(fn func()) func(*mygo.MenuItem, *mygo.Window) {
	return func(*mygo.MenuItem, *mygo.Window) { g.post(fn) }
}

func (g *gui) showing(id entryID) bool { return id == g.entry && g.revealed != "" }

// The value's buttons, the row's menu, and the list's keys share these
// rules: no value is shown or copied while one is read, and none while it
// is written, when it cannot be edited either; none is shown while a form
// has its place; a shown value can always be hidden.
func (g *gui) writing(id entryID) bool { return g.write != nil && g.write.entry == id }

func (g *gui) available(id entryID) bool {
	return !g.writing(id) && g.attributes(id).Conflict == nil
}

func (g *gui) canCopy(id entryID) bool { return g.readAction == "" && g.available(id) }

func (g *gui) canWrite(id entryID) bool { return g.write == nil && g.attributes(id).Conflict == nil }

func (g *gui) canReveal(id entryID) bool { return g.showing(id) || !g.form.open && g.canCopy(id) }

// selectionChanged invalidates the work started for the old selection.
func (g *gui) selectionChanged() {
	g.selToken++
	g.readAction = ""
	g.revealed = ""
	g.copied, g.copiedUntil = false, time.Time{}
}

// choose makes id the chosen entry, for an action on its row.
func (g *gui) choose(id entryID) {
	g.moves++
	if id != g.entry {
		g.entry = id
		g.selectionChanged()
	}
}

// showScope shows a namespace's entries, or every entry, ending a search.
func (g *gui) showScope(s scope) {
	g.moves++
	g.scope, g.query = s, ""
	g.entry, g.pick = entryID{}, entryID{}
	g.selectionChanged()
}

// follow shows id, just written, in the list and chooses it once a listing
// includes it.
func (g *gui) follow(id entryID) {
	if !g.shown(id.store) {
		g.filter = id.store
	}
	if g.scope != (scope{}) {
		g.scope = scope{id.store, id.ref.Namespace}
	}
	g.query = ""
	g.pick = id
	g.refresh()
}

// close runs once the window has closed, also as the app quits.
func (g *gui) close() {
	g.closed = true
	g.selectionChanged()
	g.form.value, g.form.original = "", ""
	g.settings.token = ""
	if g.settings.close != nil {
		g.settings.close()
	}
	if g.layoutPath == "" {
		return
	}
	if err := g.layout().save(g.layoutPath); err != nil {
		log.Print("the window's layout was not saved: ", err)
	}
}

// quit closes the window first, so that no work starts after it, then quits
// the app, which another window, such as the updater's, keeps running
// otherwise. Closing the last window quits as well; a second quit is
// harmless.
func (g *gui) quit() {
	g.closeWindow()
	g.quitApp()
}

// start runs work off the UI thread and applies its result. Once the window
// has closed, it starts none and drops results.
func (g *gui) start(work func() func()) {
	if g.closed {
		return
	}
	g.pending++
	go func() {
		apply := work()
		g.post(func() {
			g.pending--
			if !g.closed {
				apply()
			}
		})
	}()
}

// message shows an alert off the UI thread, since it waits for an answer,
// and passes the index of the button chosen to answer, unless nil, on the
// UI thread. An alert that can't show, as while the app quits, answers
// with its cancel button.
func (g *gui) message(a alert, answer func(button int)) {
	g.start(func() func() {
		button, err := g.showMessage(a)
		if err != nil {
			button = a.cancelButton()
		}
		return func() {
			if answer != nil {
				answer(button)
			}
		}
	})
}

var okButton = alertButton{title: "OK", isDefault: true, isCancel: true}

func (g *gui) showAlert(title string, err error) {
	g.message(alert{message: title, detail: sentence(err), buttons: []alertButton{okButton}}, nil)
}

// sentence writes an error as a sentence for the window. A store error's
// entry is left out: the window names the entry where it shows the error.
func sentence(err error) string {
	message := err.Error()
	var e *store.Error
	if errors.As(err, &e) {
		withoutRef := *e
		withoutRef.Ref = nil
		message = withoutRef.Error()
	}
	r, n := utf8.DecodeRuneInString(message)
	message = string(unicode.ToUpper(r)) + message[n:]
	if !strings.HasSuffix(message, ".") {
		message += "."
	}
	return message
}

func (g *gui) view(c *ui.Context) {
	c.SetTheme(theme(c.Theme()))
	if g.copied {
		if g.copiedUntil.IsZero() {
			g.copiedUntil = c.Now().Add(2 * time.Second)
		}
		if c.Now().Before(g.copiedUntil) {
			c.After(g.copiedUntil.Sub(c.Now()))
		} else {
			g.copied = false
		}
	}
	if c.Shortcut(ui.Cmd, ui.KeyF) {
		g.search.Focus(c)
	}
	vibrant := c.Vibrancy()
	if vibrant {
		c.Root().Background(ui.Transparent)
	}
	g.panes(c, vibrant)
	g.updateEntryItems(g.list.Focused(c))
	enableItem(g.newItem, g.storesRead, "")
}

// Secrets with one reference can have different kinds. Use a neutral tile.
func (g *gui) kind(id entryID) store.ValueKind {
	a := g.attributes(id)
	if a.Conflict != nil {
		return store.ValueSetting
	}
	return store.ValueKindOf(id.ref.Name, a.Kind)
}

// leavePrompt is the question about a form's unsaved changes, and the
// indexes of its Save and discard buttons; saveAt is -1 when it offers no
// Save.
type leavePrompt struct {
	alert
	saveAt, discardAt int
}

// newLeavePrompt asks, as Passwords does, what becomes of the form's unsaved
// changes, of the entry that the window shows beneath it. Leaving the form
// for something else offers to save only what the form's own button would,
// and makes that the default, so that Cmd-Enter in the form and Return here
// agree. Cancel never offers Save, which it has just declined. AppKit puts
// the first button rightmost, the second beside it, and a third at the far
// left.
func (g *gui) newLeavePrompt(offerSave bool) leavePrompt {
	f := &g.form
	edit := f.from != (entryID{})
	continueEditing := alertButton{title: "Continue Editing", isCancel: true}
	discard := alertButton{title: "Discard", destructive: true}
	switch {
	case offerSave && g.canSubmit() && edit:
		return leavePrompt{alert{message: "Save changes to this entry?",
			buttons: []alertButton{{title: "Save", isDefault: true}, continueEditing, {title: "Don’t Save", destructive: true}}}, 0, 2}
	case offerSave && g.canSubmit():
		return leavePrompt{alert{message: "Add the new entry?",
			buttons: []alertButton{{title: "Add", isDefault: true}, continueEditing, discard}}, 0, 2}
	}
	p := leavePrompt{alert{message: "Discard the new entry?"}, -1, 1}
	if edit {
		p.message = "Discard changes to this entry?"
	}
	continueEditing.isDefault = true
	p.buttons = []alertButton{continueEditing, discard}
	if offerSave && f.ready() {
		if conflict := g.attributes(f.from).Conflict; conflict != nil {
			p.detail = sentence(conflict)
		} else {
			p.detail = "Another change is still in progress."
		}
	}
	return p
}
