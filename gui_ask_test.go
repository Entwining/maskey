package main

import (
	"context"
	"errors"
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/Entwining/maskey/internal/store"
	"github.com/Entwining/maskey/internal/store/storetest"
)

// The switch makes an entry ask before use as soon as it turns, once the
// owner approves, as the Program access switch does, and changes nothing
// else of the entry. What the person at the window reads asks them nothing.
func TestAskBeforeUseSwitch(t *testing.T) {
	h := newHarness(t)
	h.click("URL")
	h.refusal = &store.Error{Kind: store.KindCancelled, Message: "cancelled"}
	h.click("Ask before use")
	if h.attributes("app/URL").AskBeforeUse || !h.tt.HasText("Never") || len(h.openAlerts()) != 0 {
		t.Fatalf("declined: texts %q, alerts %d", h.tt.Texts(), len(h.openAlerts()))
	}
	h.refusal = nil
	started, release := h.pause("ask_on")
	h.clickWithoutSettling("Ask before use")
	h.waitFor(started)
	h.tt.Frame()
	if _, ok := h.tt.Find("Changing Ask before use"); !ok || !h.tt.HasText("Always") || h.tt.HasText("Never") || !h.tt.Focused("Ask before use") {
		t.Fatalf("while changing: switch focused %v, texts %q", h.tt.Focused("Ask before use"), h.tt.Texts())
	}
	release()
	h.settle()
	if a := h.attributes("app/URL"); !a.AskBeforeUse || a.ProgramAccess || h.tt.HasText("Never") || !h.tt.HasText("Not allowed") {
		t.Fatalf("asking: %+v, texts %q", a, h.tt.Texts())
	}
	if _, err := h.backend.Read(context.Background(), []string{"app/URL"}); !errors.As(err, new(*store.Unconfirmed)) {
		t.Fatalf("a program's read: %v, want it unconfirmed", err)
	}
	h.click("Show Value")
	h.click("Copy Value")
	if h.g.revealed != urlValue || h.clipboard.text != urlValue {
		t.Fatalf("the window shows the value %v and copied it %v", h.g.revealed == urlValue, h.clipboard.text == urlValue)
	}
	h.click("Ask before use")
	if h.attributes("app/URL").AskBeforeUse || h.dialogs != 2 {
		t.Fatalf("still asking after %d dialogs, want the second one reused", h.dialogs)
	}
}

func TestSwitchAfterReplacement(t *testing.T) {
	for _, label := range []string{"Program access", "Ask before use"} {
		t.Run(label, func(t *testing.T) {
			backend := storetest.New()
			backend.PutWithID("app/URL", []byte(urlValue), "first")
			h := newHarnessWith(t, backend)
			h.click("URL")
			backend.PutWithID("app/URL", []byte("replacement"), "second")
			h.click(label)
			if a := h.attributes("app/URL"); a.ProgramAccess || a.AskBeforeUse || h.dialogs != 0 {
				t.Fatalf("changed the replacement after %d dialogs: %+v", h.dialogs, a)
			}
			h.answer("OK")
			if a := h.g.attributes(urlRef); a.ID != "second" {
				t.Fatalf("after the alert the window showed %q", a.ID)
			}
			h.click(label)
			if a := h.attributes("app/URL"); !a.ProgramAccess && !a.AskBeforeUse {
				t.Fatal("the switch still failed on the refreshed entry")
			}
		})
	}
}

func TestRefreshDuringSwitchPress(t *testing.T) {
	h := newHarness(t)
	h.click("URL")
	sw, ok := h.tt.AccessByRole(ui.RoleSwitch, "Program access")
	if !ok {
		t.Fatal("Program access has no switch")
	}
	x, y := sw.Bounds.X+sw.Bounds.W/2, sw.Bounds.Y+sw.Bounds.H/2
	h.tt.Press(x, y)
	h.backend.PutWithID("app/URL", []byte("replacement"), "second")
	h.reload()
	h.tt.Release(x, y)
	h.settle()
	if h.dialogs != 0 || h.attributes("app/URL").ProgramAccess {
		t.Fatal("the replacement received the old entry's click")
	}
}
