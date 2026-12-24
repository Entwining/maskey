package bitwarden

import (
	"context"
	"errors"
	"maps"
	"slices"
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
		if !store.IsKind(err, store.KindConflict) || len(changes) != 0 || len(s.grants.ids) != 0 {
			t.Fatalf("a grant to a secret created meanwhile: %v, changes %v, grants %v", err, changes, s.grants.ids)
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
		granted := s.grants.ids[0]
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
		if len(s.grants.ids) != 1 || s.grants.ids[0] != granted {
			t.Errorf("grants %v", s.grants.ids)
		}
	})

	// An entry that is still the secret listed changes as approved.
	s := newStack(t)
	s.add("a/B", "value", store.Details{})
	approve := func(context.Context, string) (string, error) { return "dialog", nil }
	if _, _, err := store.New(s.backend, new(storetest.Recorder)).ChangeAccess(ctx, []store.Ref{ref}, true, approve); err != nil || len(s.grants.ids) != 1 {
		t.Fatalf("an unchanged entry: %v, grants %v", err, s.grants.ids)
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

// An entry that asks before use says so in its secret's key, which every
// Mac reading the project sees. Its value leaves the backend only for a read
// the owner confirmed, writes that keep the entry keep the mark, and only
// the secret the owner was shown gets it.
func TestAskBeforeUseTravelsInTheKey(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()
	ref := store.Ref{Namespace: "a", Name: "B"}
	entries := store.New(s.backend, new(storetest.Recorder))
	approve := func(context.Context, string) (string, error) { return "dialog", nil }
	s.add("a/B", "value", store.Details{Kind: store.ValueToken, Notes: "note"})
	id := s.fake.Order[0]
	if err := storetest.SetAccess(ctx, s.backend, "a/B", true); err != nil {
		t.Fatal(err)
	}

	if err := entries.ChangeAsk(ctx, ref, true, approve); err != nil || s.keys()[id] != "a/B#token+ask" {
		t.Fatalf("asking: %v, with the keys %v", err, s.keys())
	}
	stored := s.fake.Secrets[id]
	if value, _ := s.fake.Open(stored.Value); value != "value" || stored.ValueChanged {
		t.Errorf("the change left the value %q, value changed %v", value, stored.ValueChanged)
	}
	if note, _ := s.fake.Open(stored.Note); note != "note" {
		t.Errorf("the change left the notes %q", note)
	}
	// Another backend learns it from the project.
	other := s.open(vectorTokenParsed(t))
	_, _, attributes, err := store.New(other, nil).Listing(ctx)
	if err != nil || !attributes[ref].AskBeforeUse || attributes[ref].Kind != store.ValueToken {
		t.Fatalf("another backend lists %+v, %v", attributes[ref], err)
	}
	var unconfirmed *store.Unconfirmed
	if _, err := other.Read(ctx, []string{"a/B", "a/MISSING"}); !errors.As(err, &unconfirmed) || !maps.Equal(unconfirmed.IDs, map[string]string{"a/B": id}) {
		t.Errorf("read: %v, want a/B unconfirmed", err)
	}
	if _, err := other.Get(ctx, "a/B"); !errors.As(err, &unconfirmed) {
		t.Errorf("get: %v, want it unconfirmed", err)
	}
	if _, err := other.Read(store.WithConfirmed(ctx, map[string]store.Confirmation{"a/MISSING": {How: "window"}}), []string{"a/B"}); !errors.As(err, &unconfirmed) {
		t.Errorf("read confirmed for another entry: %v, want a/B unconfirmed", err)
	}
	confirmed := store.WithConfirmed(ctx, map[string]store.Confirmation{"a/B": {ID: unconfirmed.IDs["a/B"], How: "window"}})
	if values, err := other.Read(confirmed, []string{"a/B"}); err != nil || string(values["a/B"].Value) != "value" {
		t.Errorf("confirmed read: %v, %v", values, err)
	}
	if value, err := other.Get(confirmed, "a/B"); err != nil || string(value) != "value" {
		t.Errorf("confirmed get: %q, %v", value, err)
	}
	// Without program access a get is refused before anyone is asked.
	if err := storetest.SetAccess(ctx, other, "a/B", false); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Get(ctx, "a/B"); !store.IsKind(err, store.KindNotGranted) {
		t.Errorf("get without program access: %v, want not_granted", err)
	}

	if err := s.backend.Update(ctx, "a/B", []byte("two")); err != nil {
		t.Fatal(err)
	}
	if err := s.backend.Edit(ctx, "a/B", "a/C", nil, &store.Details{Kind: store.ValuePassword}); err != nil || s.keys()[id] != "a/C#password+ask" {
		t.Fatalf("after a new value and a rename: %v, with the keys %v", err, s.keys())
	}

	renamed := store.Ref{Namespace: "a", Name: "C"}
	if err := entries.ChangeAsk(ctx, renamed, false, approve); err != nil || s.keys()[id] != "a/C#password" {
		t.Fatalf("no longer asking: %v, with the keys %v", err, s.keys())
	}
	recreate := func(context.Context, string) (string, error) {
		if err := s.backend.Delete(ctx, "a/C"); err != nil {
			t.Fatal(err)
		}
		s.add("a/C", "another", store.Details{})
		return "dialog", nil
	}
	if err := entries.ChangeAsk(ctx, renamed, true, recreate); !store.IsKind(err, store.KindConflict) {
		t.Fatalf("a change to a secret created meanwhile: %v, want conflict", err)
	}
	if keys := slices.Collect(maps.Values(s.keys())); !slices.Equal(keys, []string{"a/C#setting"}) {
		t.Errorf("the server holds the keys %v", keys)
	}
}
