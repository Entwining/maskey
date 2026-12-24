package bitwarden

import (
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/Entwining/maskey/internal/store"
	"github.com/Entwining/maskey/internal/store/storetest"
)

// The owner approves a change to the secret the listing showed. A secret
// that takes its name while the owner answers gets no grant, and a revoke
// that would leave the secret approved its grant does not report success.
func TestChangeAccessAppliesOnlyToTheSecretListed(t *testing.T) {
	ref := store.Ref{Namespace: "a", Name: "B"}
	ctx := context.Background()

	t.Run("grant", func(t *testing.T) {
		s := newStack(t)
		s.add("a/B", "value", store.Details{})
		recorder := new(storetest.Recorder)
		recreate := func(context.Context, string) (string, error) {
			if err := s.backend.Delete(ctx, "a/B"); err != nil {
				t.Fatal(err)
			}
			s.add("a/B", "another", store.Details{})
			return "dialog", nil
		}
		changes, _, err := store.New(store.Recorded(s.backend, recorder), recorder).ChangeAccess(ctx, []store.Ref{ref}, true, recreate)
		if !store.IsKind(err, store.KindConflict) || len(changes) != 0 {
			t.Fatalf("a grant to a secret created meanwhile: %v, changes %v", err, changes)
		}
		if _, err := s.backend.Get(ctx, "a/B"); !store.IsKind(err, store.KindNotGranted) {
			t.Errorf("the secret created meanwhile: %v, want not_granted", err)
		}
		if records := recorder.Records(); len(records) != 1 || records[0].Op != "grant" || records[0].Result != string(store.KindConflict) {
			t.Errorf("recorded %+v", records)
		}
	})

	t.Run("revoke", func(t *testing.T) {
		s := newStack(t)
		s.add("a/B", "value", store.Details{})
		if err := storetest.SetAccess(ctx, s.backend, "a/B", true); err != nil {
			t.Fatal(err)
		}
		rename := func(context.Context, string) (string, error) {
			if err := s.backend.Edit(ctx, "a/B", "a/KEPT", nil, nil); err != nil {
				t.Fatal(err)
			}
			s.add("a/B", "another", store.Details{})
			return "dialog", nil
		}
		_, _, err := store.New(s.backend, new(storetest.Recorder)).ChangeAccess(ctx, []store.Ref{ref}, false, rename)
		if !store.IsKind(err, store.KindConflict) {
			t.Fatalf("a revoke that left the renamed secret its grant: %v, want conflict", err)
		}
		if key := s.keys()[s.fake.Order[0]]; key != "a/KEPT#setting+access" {
			t.Errorf("the renamed secret has the key %q", key)
		}
	})

	// An entry that is still the secret listed changes as approved.
	s := newStack(t)
	s.add("a/B", "value", store.Details{})
	approve := func(context.Context, string) (string, error) { return "dialog", nil }
	if _, _, err := store.New(s.backend, new(storetest.Recorder)).ChangeAccess(ctx, []store.Ref{ref}, true, approve); err != nil || s.keys()[s.fake.Order[0]] != "a/B#setting+access" {
		t.Fatalf("an unchanged entry: %v, with the keys %v", err, s.keys())
	}
}

func TestConfirmationStaysWithTheSecret(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()
	s.add("a/B", "first", store.Details{})
	first := s.fake.Order[0]
	if err := s.backend.SetAskBeforeUse(ctx, "a/B", first, true); err != nil {
		t.Fatal(err)
	}
	var asking *store.Unconfirmed
	if _, err := s.backend.Read(ctx, []string{"a/B"}); !errors.As(err, &asking) {
		t.Fatalf("before replacement: %v", err)
	}
	allowed := store.WithConfirmed(ctx, map[string]store.Confirmation{"a/B": {ID: asking.IDs["a/B"], How: "window"}})
	if err := s.backend.Delete(ctx, "a/B"); err != nil {
		t.Fatal(err)
	}
	s.add("a/B", "second", store.Details{})
	items, err := s.backend.Items(ctx)
	if err != nil || len(items) != 1 || items[0].ID == first {
		t.Fatalf("replacement: %v, %v", items, err)
	}
	if err := s.backend.SetProgramAccess(ctx, "a/B", items[0].ID, true); err != nil {
		t.Fatal(err)
	}
	if err := s.backend.SetAskBeforeUse(ctx, "a/B", items[0].ID, true); err != nil {
		t.Fatal(err)
	}
	if values, err := s.backend.Read(allowed, []string{"a/B"}); !errors.As(err, &asking) || values != nil {
		t.Errorf("read after replacement: %v", err)
	}
	if value, err := s.backend.Get(allowed, "a/B"); !errors.As(err, &asking) || value != nil {
		t.Errorf("get after replacement: %v", err)
	}
}

func TestChangeDecidesFromTheProjectNotTheCopy(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()
	s.add("a/B", "value", store.Details{})
	if err := storetest.SetAccess(ctx, s.elsewhere(), "a/B", true); err != nil {
		t.Fatal(err)
	}
	var asked int
	approve := func(context.Context, string) (string, error) {
		asked++
		return "dialog", nil
	}
	changes, _, err := store.New(s.backend, new(storetest.Recorder)).ChangeAccess(ctx, []store.Ref{{Namespace: "a", Name: "B"}}, false, approve)
	if err != nil || asked != 1 || len(changes) != 1 || !changes[0].Changed || s.keys()[s.fake.Order[0]] != "a/B#setting" {
		t.Errorf("revoking what another Mac granted: %v, asked %d times, changes %+v, with the keys %v", err, asked, changes, s.keys())
	}
}

func TestChangeNeedsBitwardenBeforeTheOwnerIsAsked(t *testing.T) {
	s := newStack(t)
	s.add("a/B", "value", store.Details{})
	s.fake.Close()
	approve := func(context.Context, string) (string, error) {
		t.Error("the owner was asked")
		return "dialog", nil
	}
	entries := store.New(s.backend, new(storetest.Recorder))
	for _, granted := range []bool{true, false} {
		if _, _, err := entries.ChangeAccess(context.Background(), []store.Ref{{Namespace: "a", Name: "B"}}, granted, approve); !store.IsKind(err, store.KindNetwork) {
			t.Errorf("changing program access to %v: %v, want network", granted, err)
		}
	}
}

func TestKeyFlags(t *testing.T) {
	for key, want := range map[string]string{
		"a/B#token":            "a/B#token",
		"a/B#token+access":     "a/B#token+access",
		"a/B#token+ask":        "a/B#token+ask",
		"a/B#token+access+ask": "a/B#token+access+ask",
		"a/B#token+ask+access": "a/B#token+access+ask",

		"a/B#token+":                  "",
		"a/B#token+ask+ask":           "",
		"a/B#token+access+ask+access": "",
		"a/B#token+ask+later":         "",
		"a/B#token+ASK":               "",
		"a/B#+ask":                    "",
		"a/B+ask#token":               "",
	} {
		var written string
		if account, kind, set, ok := decodeKey(key); ok {
			written = encodeKey(account, kind, set)
		}
		if written != want {
			t.Errorf("the key %q is written %q, want %q", key, written, want)
		}
	}
}

func TestFlagsTravelInTheKey(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()
	ref := store.Ref{Namespace: "a", Name: "B"}
	entries := store.New(s.backend, new(storetest.Recorder))
	approve := func(context.Context, string) (string, error) { return "dialog", nil }
	s.add("a/B", "value", store.Details{Kind: store.ValueToken, Notes: "note"})
	id := s.fake.Order[0]
	other := s.elsewhere()
	if items, err := other.Items(ctx); err != nil || len(items) != 1 {
		t.Fatalf("another Mac lists %+v, %v", items, err)
	}

	if err := entries.ChangeAsk(ctx, ref, true, approve); err != nil || s.keys()[id] != "a/B#token+ask" {
		t.Fatalf("asking: %v, with the keys %v", err, s.keys())
	}
	// The other Mac's snapshot is from before the entry asked.
	if err := storetest.SetAccess(ctx, other, "a/B", true); err != nil || s.keys()[id] != "a/B#token+access+ask" {
		t.Fatalf("granting on another Mac: %v, with the keys %v", err, s.keys())
	}
	stored := s.fake.Secrets[id]
	if value, _ := s.fake.Open(stored.Value); value != "value" || stored.ValueChanged {
		t.Errorf("the changes left the value %q, value changed %v", value, stored.ValueChanged)
	}
	if note, _ := s.fake.Open(stored.Note); note != "note" {
		t.Errorf("the changes left the notes %q", note)
	}
	s.now = s.now.Add(snapshotFresh)
	_, _, attributes, err := entries.Listing(ctx)
	if err != nil || !attributes[ref].ProgramAccess || !attributes[ref].AskBeforeUse || attributes[ref].Kind != store.ValueToken {
		t.Fatalf("listed %+v, %v", attributes[ref], err)
	}
	var unconfirmed *store.Unconfirmed
	if _, err := s.backend.Read(ctx, []string{"a/B", "a/MISSING"}); !errors.As(err, &unconfirmed) || !maps.Equal(unconfirmed.IDs, map[string]string{"a/B": id}) {
		t.Errorf("read: %v, want a/B unconfirmed", err)
	}
	if _, err := s.backend.Get(ctx, "a/B"); !errors.As(err, &unconfirmed) {
		t.Errorf("get: %v, want it unconfirmed", err)
	}
	if _, err := s.backend.Read(store.WithConfirmed(ctx, map[string]store.Confirmation{"a/MISSING": {How: "window"}}), []string{"a/B"}); !errors.As(err, &unconfirmed) {
		t.Errorf("read confirmed for another entry: %v, want a/B unconfirmed", err)
	}
	confirmed := store.WithConfirmed(ctx, map[string]store.Confirmation{"a/B": {ID: unconfirmed.IDs["a/B"], How: "window"}})
	if values, err := s.backend.Read(confirmed, []string{"a/B"}); err != nil || string(values["a/B"].Value) != "value" {
		t.Errorf("confirmed read: %v, %v", values, err)
	}
	if value, err := s.backend.Get(confirmed, "a/B"); err != nil || string(value) != "value" {
		t.Errorf("confirmed get: %q, %v", value, err)
	}

	if err := s.backend.Update(ctx, "a/B", []byte("two")); err != nil {
		t.Fatal(err)
	}
	if err := s.backend.Edit(ctx, "a/B", "a/C", nil, &store.Details{Kind: store.ValuePassword}); err != nil || s.keys()[id] != "a/C#password+access+ask" {
		t.Fatalf("after a new value and a rename: %v, with the keys %v", err, s.keys())
	}

	renamed := store.Ref{Namespace: "a", Name: "C"}
	if _, _, err := entries.ChangeAccess(ctx, []store.Ref{renamed}, false, approve); err != nil || s.keys()[id] != "a/C#password+ask" {
		t.Fatalf("revoking: %v, with the keys %v", err, s.keys())
	}
	if _, err := s.backend.Get(ctx, "a/C"); !store.IsKind(err, store.KindNotGranted) {
		t.Errorf("get without program access: %v, want not_granted", err)
	}
	if err := entries.ChangeAsk(ctx, renamed, false, approve); err != nil || s.keys()[id] != "a/C#password" {
		t.Fatalf("no longer asking: %v, with the keys %v", err, s.keys())
	}
}

func TestUpdateKeepsTheSecretAndWritesFlagsInOrder(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()
	const key = "demo/TOKEN#token+ask+access"
	header, err := s.client.Create(ctx, project, key, []byte("first"), "note")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.backend.Update(ctx, "demo/TOKEN", []byte("second")); err != nil {
		t.Fatal(err)
	}
	if keys := s.keys(); len(keys) != 1 || keys[header.ID] != "demo/TOKEN#token+access+ask" {
		t.Fatalf("keys after a value update: %v", keys)
	}
	other := s.elsewhere()
	items, err := other.Items(ctx)
	if err != nil || len(items) != 1 || items[0].Account != "demo/TOKEN" || !items[0].ProgramAccess || !items[0].AskBeforeUse || items[0].Notes != "note" {
		t.Fatalf("another Mac lists %v, %v", items, err)
	}
}
