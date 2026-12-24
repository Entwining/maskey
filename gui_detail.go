package main

import (
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
)

// detail shows the chosen entry, or the form, as Passwords shows an item:
// a heading over a card of its fields.
func (g *gui) detail(c *ui.Context) {
	t := c.Theme()
	f := &g.form
	submitting := g.submitting()
	// Two slots of one width hold the buttons in every state, Edit's slot
	// taking Save or Add, the empty one before it Cancel or Close, so that
	// nothing moves as the form opens and closes, and the search field keeps
	// its place and width.
	slot := func() { ui.Box(c).MinWidth(toolbarButtonWidth) }
	toolbar(c, 0, func() {
		ui.Box(c).Grow(1)
		switch {
		case f.open:
			action := "Save"
			if f.from == (entryID{}) {
				action = "Add"
			}
			cancel, submit := formButtons(c, action, g.canSubmit(), submitting)
			if cancel {
				g.cancelForm()
			}
			if submit {
				g.submit(nil)
			}
		case g.entry != (entryID{}):
			slot()
			if ui.Button(c, "Edit").MinWidth(toolbarButtonWidth).Height(28).Disabled(!g.canEdit(g.entry)).Clicked() {
				g.openEdit(g.entry)
			}
		default:
			slot()
			slot()
		}
		search := ui.SearchField(c.Key("search"), &g.query).Bind(&g.search).Label("Search entries").Width(searchWidth).MinWidth(searchMinWidth).Height(28).
			Padding(0, t.Space(2)).Radius(7).Background(neutral.Alpha(0.12)).Border(1, ui.Transparent).Disabled(g.count() == 0)
		if search.Changed() {
			// A search ends a pending choice, which would otherwise wait
			// for as long as the search hides its entry.
			g.moves++
			g.pick = entryID{}
		}
	})
	// Escape in the search field is the field's, which clears the query.
	if f.open && !g.search.FocusWithin(c) && c.Shortcut(0, ui.KeyEscape) {
		g.cancelForm()
	}
	if !f.open && g.entry == (entryID{}) {
		if g.count() > 0 {
			ui.Column(c).Grow(1).Center().Children(func() {
				ui.Text(c, "No Entry Selected").FontSize(t.FontSize + 2).TextColor(t.TextMuted)
			})
		}
		return
	}
	ui.Scroll(c).Grow(1).Children(func() {
		ui.Column(c).WidthPercent(100).MaxWidth(620).AlignSelf(ui.Center).Padding(t.Space(6), t.Space(8)).Gap(t.Space(5)).Children(func() {
			if f.open {
				g.formCard(c, submitting)
			} else {
				g.entryCard(c, g.entry)
			}
		})
	})
}

func (g *gui) entryCard(c *ui.Context, id entryID) {
	t := c.Theme()
	ref := id.ref
	kind := g.kind(id)
	heading(c, ref.Name, monospace, ref.Namespace, kind)
	v, h := inputPadding(t)
	// A field other than Value stays on one line, as in Passwords, so that
	// a name never breaks into what reads as two.
	line := func(s, font string) ui.Element {
		return ui.Text(c, s).Font(font).TextColor(t.Text).SingleLine().Selectable().Padding(v+1, h+1)
	}
	// Names and namespaces have no length limit. Where the committed frame
	// cut one, a tooltip shows it whole, as AppKit's expansion tooltips do.
	cuttable := func(s, font string, handle *ui.Handle) func() {
		return func() {
			e := line(s, font).Bind(handle)
			if width, _ := c.MeasureText(0, ui.Span{Text: s, Font: font}); width > handle.Bounds(c).W-2*(h+1) {
				e.Tooltip(s)
			}
		}
	}
	attributes := g.attributes(id)
	var fields []func()
	if g.severalStores() {
		fields = append(fields, func() { cardField(c, "Store", func() { line(id.store, "") }) })
	}
	fields = append(fields,
		func() { cardField(c, "Namespace", cuttable(ref.Namespace, "", &g.namespaceText)) },
		func() { cardField(c, "Name", cuttable(ref.Name, monospace, &g.nameText)) },
	)
	if attributes.Conflict != nil {
		card(c, fields...)
		showConflict(c, attributes.Conflict)
		return
	}
	fields = append(fields,
		func() { cardField(c, "Kind", func() { line(kindLabel(kind), "") }) },
		func() {
			cardField(c, "Value", func() {
				ui.Row(c).Gap(4).AlignItems(ui.Start).PaddingY(v + 1).PaddingStart(h + 1).Children(func() {
					if g.showing(id) {
						// The value's own lines stay whole, and scroll where they
						// are wider than the card.
						ui.ScrollHorizontal(c).Grow(1).MinWidth(0).Children(func() {
							ui.Text(c, g.revealed).Font(monospace).TextColor(t.Text).NoWrap().Selectable()
						})
					} else {
						ui.Text(c, hiddenValue).TextColor(t.Text).Grow(1).MinWidth(0).SingleLine()
					}
					lineRow(c).Gap(4).MarginEnd(-iconInset(22)).Children(func() {
						show, showIcon := "Show Value", eyeIcon
						if g.showing(id) {
							show, showIcon = "Hide Value", eyeOffIcon
						}
						if iconButton(c.Key("reveal"), showIcon, show, 22, g.readAction == "reveal", !g.canReveal(id)).Clicked() {
							g.toggleReveal()
						}
						copyLabel, copySVG := "Copy Value", copyIcon
						if g.copied {
							copyLabel, copySVG = "Copied", checkIcon
						}
						if iconButton(c.Key("copy"), copySVG, copyLabel, 22, g.readAction == "copy", !g.canCopy(id)).Clicked() {
							g.copy(id)
						}
					})
				})
			})
		},
		func() {
			cardField(c, "Program access", func() { g.settingSwitch(c, id, accessWrite, attributes.ProgramAccess) })
		},
		func() {
			cardField(c, "Ask before use", func() { g.settingSwitch(c, id, askWrite, attributes.AskBeforeUse) })
		},
	)
	if attributes.Notes != "" {
		fields = append(fields, func() {
			cardField(c, "Notes", func() { ui.Text(c, attributes.Notes).TextColor(t.Text).Selectable().Padding(v+1, h+1) })
		})
	}
	if !attributes.Modified.IsZero() {
		modified := attributes.Modified.Local().Format(time.DateTime)
		fields = append(fields, func() { cardField(c, "Modified", func() { line(modified, "") }) })
	}
	key := struct {
		entryID
		local, remote string
	}{id, attributes.ID, attributes.Tag}
	card(c.Key(key), fields...)
}

func showConflict(c *ui.Context, conflict error) {
	ui.Text(c, sentence(conflict)+" Give each a different name before the # in Bitwarden, then choose Sync Now in Settings.").TextColor(c.Theme().Danger)
}

// settingSwitch shows and changes one of the two things the owner decides
// about programs' use of an entry: its program access, or with askWrite
// whether it asks before use.
func (g *gui) settingSwitch(c *ui.Context, id entryID, action writeAction, stored bool) {
	t := c.Theme()
	v, h := inputPadding(t)
	key, caption, working := "access", accessCaption, "Changing program access"
	if action == askWrite {
		key, caption, working = "ask", askCaption, "Changing Ask before use"
	}
	changing := g.writing(id) && g.write.action == action
	on := stored
	if changing {
		on = g.write.to
	}
	ui.Row(c).Gap(8).AlignItems(ui.Center).PaddingY(v + 1).PaddingStart(h + 1).Children(func() {
		// The icon sits close by the state, as a note on it rather than a
		// control of its own.
		ui.Row(c).Gap(5).AlignItems(ui.Center).Grow(1).Children(func() {
			ui.Text(c, settingState(action, on)).TextColor(t.Text)
			ui.Icon(c, infoIcon).Size(22*iconScale, 22*iconScale).Tooltip(caption)
		})
		if changing {
			ui.Spinner(c).Size(14, 14).Label(working)
		}
		// The key keeps the switch's focus and animation while the spinner
		// before it comes and goes.
		lineRow(c).Key(key).Children(func() {
			if ui.Switch(c.Key(key), &on).Disabled(g.write != nil).Description(caption).Changed() {
				g.changeSetting(id, action, on)
			}
		})
	})
}

const (
	accessCaption = "When allowed, any program running as you can obtain this value."
	askCaption    = "When on, a program's use of this value waits for you to allow it in a Maskey window."
)

func settingState(action writeAction, on bool) string {
	switch {
	case action == askWrite && on:
		return "Always"
	case action == askWrite:
		return "Never"
	case on:
		return "Allowed"
	}
	return "Not allowed"
}

func (g *gui) formCard(c *ui.Context, submitting bool) {
	t := c.Theme()
	f := &g.form
	if f.from == (entryID{}) {
		heading(c, "New Entry", "", f.namespace, kindOf(f.kind))
	} else {
		heading(c, f.from.ref.Name, monospace, f.from.ref.Namespace, kindOf(f.kind))
	}
	input := func(e ui.Element) ui.Element {
		return e.Padding(inputPadding(t)).Background(t.Background).TextColor(t.Text)
	}
	// An error under a field is about what the inputs held when it was
	// raised.
	edited := func(e ui.Element) {
		if e.Changed() && f.err.field != "" {
			f.err = formError{}
		}
	}
	// The fields follow the entry's reference, <namespace>/<NAME>. A new
	// entry starts in the first of them still empty: the namespace chosen
	// in the sidebar fills its field.
	var fields []func()
	if g.severalStores() {
		// A new entry goes to the store chosen here; an entry stays in its
		// store, since no write moves one to another.
		fields = append(fields, func() {
			cardField(c, "Store", func() {
				if f.from != (entryID{}) {
					v, h := inputPadding(t)
					ui.Text(c, f.store).TextColor(t.Text).Padding(v+1, h+1)
					return
				}
				ids := make([]string, 0, len(g.stores.Stores)+1)
				for _, connection := range g.stores.All() {
					ids = append(ids, connection.ID)
				}
				edited(input(ui.Select(c.Key("store"), &f.store, ids)))
			})
		})
	}
	fields = append(fields,
		func() {
			cardField(c, "Namespace", func() {
				namespace := input(ui.TextInput(c.Key("namespace"), &f.namespace)).Bind(&g.namespaceField).Placeholder("github")
				if f.from == (entryID{}) && f.namespace == "" {
					namespace.AutoFocus()
				}
				edited(namespace)
			}).Error(f.err.on("namespace"))
		},
		func() {
			cardField(c, "Name", func() {
				name := input(ui.TextInput(c.Key("name"), &f.name)).Bind(&g.nameField).Font(monospace).Placeholder("GITHUB_TOKEN")
				if f.from == (entryID{}) && f.namespace != "" {
					name.AutoFocus()
				}
				edited(name)
				// The input takes this pass's typing as it returns, so the
				// kind follows the name here, before the Kind field shows it.
				f.followName()
			}).Error(f.err.on("name")).Description(g.caseNote())
		},
		func() {
			cardField(c, "Kind", func() {
				labels := make([]string, len(kinds))
				for i, k := range kinds {
					labels[i] = k.label
				}
				input(ui.Select(c.Key("kind"), &f.kind, labels))
			})
		},
		func() {
			cardField(c, "Value", func() {
				switch {
				case f.loading:
					ui.Spinner(c).Size(16, 16).Margin(4, 0).Label("Loading value")
				case f.keepValue:
					ui.Text(c, "This value contains carriage returns, which this editor would change, so it stays as it is. "+g.linesHint()).TextColor(t.TextMuted)
				case f.from == (entryID{}) || f.original != "":
					edited(g.valueEditor(c, input(ui.TextArea(c.Key("value"), &f.value)), f.from != (entryID{})))
				}
			}).Error(f.err.on("value"))
		},
	)
	attributes := g.attributes(f.from)
	if attributes.Conflict != nil {
		showConflict(c, attributes.Conflict)
	} else if f.from != (entryID{}) {
		// Keep the two switches' states read-only here: saving must not
		// overwrite a concurrent change. The rows preserve the detail layout.
		readOnly := func(label string, action writeAction, on bool) func() {
			return func() {
				cardField(c, label, func() {
					v, h := inputPadding(t)
					ui.Text(c, settingState(action, on)).TextColor(t.Text).Padding(v+1, h+1)
				})
			}
		}
		fields = append(fields,
			readOnly("Program access", accessWrite, attributes.ProgramAccess),
			readOnly("Ask before use", askWrite, attributes.AskBeforeUse))
	}
	fields = append(fields, func() {
		cardField(c, "Notes", func() {
			input(ui.TextArea(c.Key("notes"), &f.notes)).Lines(2, 6).Placeholder("Optional")
		})
	})
	// Each form builds its controls anew, so a form opened over another
	// takes the focus its fields ask for.
	card(c.Key(f.id), fields...).Disabled(submitting)
	if f.err.field == "" && f.err.message != "" {
		ui.Text(c, f.err.message).TextColor(t.Danger)
	}
	if f.from != (entryID{}) {
		if ui.Button(c, "Delete").AlignSelf(ui.End).TextColor(t.Danger).Disabled(!g.canWrite(f.from)).Clicked() {
			g.askDelete(f.from)
		}
	}
}

// valueEditor sets up the text area editing the form's value, which keeps
// LF line endings; it turns CRLF into LF, so it refuses to paste CRLF rather
// than change a value without saying so.
func (g *gui) valueEditor(c *ui.Context, area ui.Element, autofocus bool) ui.Element {
	f := &g.form
	area.Bind(&g.valueField).Font(monospace).Lines(3, 8).OnPaste(func(text string) bool {
		if strings.Contains(text, "\r\n") {
			f.err = formError{"value", "The pasted text has CRLF line endings, which this editor would change to LF. " + g.linesHint()}
			return true
		}
		return false
	})
	if autofocus {
		area.AutoFocus()
	}
	return area
}

// formButtons are the form's Cancel and its primary action, whose spinner
// takes the place of its title while the write runs. Cancel becomes Close
// then: closing the form does not stop the write, whose outcome still shows.
func formButtons(c *ui.Context, action string, enabled, submitting bool) (cancel, submit bool) {
	t := c.Theme()
	label := "Cancel"
	if submitting {
		label = "Close"
	}
	cancel = ui.Button(c.Key("cancel"), label).MinWidth(toolbarButtonWidth).Height(28).Clicked()
	submit = ui.PrimaryButton(c.Key("submit"), "").Label(action).MinWidth(toolbarButtonWidth).Height(28).Disabled(!enabled).Children(func() {
		if submitting {
			ui.Spinner(c).Size(14, 14).TextColor(t.AccentText).Label(action + " in progress")
		} else {
			ui.Text(c, action).SingleLine()
		}
	}).Clicked() || enabled && c.Shortcut(ui.Cmd, ui.KeyEnter)
	return cancel, submit
}
