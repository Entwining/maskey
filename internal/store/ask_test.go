package store_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/Entwining/maskey/internal/store"
	"github.com/Entwining/maskey/internal/store/storetest"
)

// An entry asks before use once the owner approves that, as a change to
// program access is approved. Its value then leaves the backend only for a
// read the owner confirmed, whose record says how they allowed it. The
// refusal of another read is no activity of its own: whoever asks the owner
// records how the read ends.
func TestChangeAsk(t *testing.T) {
	recorder := new(storetest.Recorder)
	s := store.New(store.Recorded(storetest.New(), recorder), recorder)
	a := ref("ns", "A")
	s.Set(ctx, a, []byte("v"))
	if _, _, err := s.ChangeAccess(ctx, []store.Ref{a}, true, approveAll); err != nil {
		t.Fatal(err)
	}
	var reasons []string
	approve := func(_ context.Context, reason string) (string, error) {
		reasons = append(reasons, reason)
		if len(reasons) == 1 {
			return "", &store.Error{Kind: store.KindCancelled, Message: "cancelled"}
		}
		return "dialog", nil
	}
	asks := func() bool {
		_, _, attributes, err := s.Listing(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return attributes[a].AskBeforeUse
	}
	if err := s.ChangeAsk(ctx, a, false, approve); err != nil || len(reasons) != 0 {
		t.Fatalf("an entry that does not ask: %v after %d approvals, want none", err, len(reasons))
	}
	if err := s.ChangeAsk(ctx, a, true, approve); store.KindOf(err) != store.KindCancelled || asks() {
		t.Fatalf("refused: %v, asks %v", err, asks())
	}
	if err := s.ChangeAsk(ctx, a, true, approve); err != nil || !asks() {
		t.Fatalf("approved: %v, asks %v", err, asks())
	}
	var unconfirmed *store.Unconfirmed
	if _, err := s.Entries(ctx, []store.Ref{a}); !errors.As(err, &unconfirmed) || !maps.Equal(unconfirmed.IDs, map[string]string{"ns/A": ""}) {
		t.Fatalf("read: %v, want ns/A unconfirmed", err)
	}
	if _, err := s.GrantedValue(ctx, a); !errors.As(err, &unconfirmed) {
		t.Fatalf("get: %v, want it unconfirmed", err)
	}
	if _, err := s.Entries(store.WithConfirmed(ctx, map[string]store.Confirmation{"ns/B": {How: "window"}}), []store.Ref{a}); !errors.As(err, &unconfirmed) {
		t.Fatalf("read confirmed for another entry: %v, want ns/A unconfirmed", err)
	}
	if entries, err := s.Entries(store.WithOwner(ctx), []store.Ref{a}); err != nil || string(entries[0].Value) != "v" {
		t.Fatalf("the owner's read: %v, %v", entries, err)
	}
	confirmed := store.WithConfirmed(ctx, map[string]store.Confirmation{"ns/A": {How: "reused"}})
	if entries, err := s.Entries(confirmed, []store.Ref{a}); err != nil || string(entries[0].Value) != "v" {
		t.Fatalf("confirmed read: %v, %v", entries, err)
	}
	if value, err := s.GrantedValue(confirmed, a); err != nil || string(value) != "v" {
		t.Fatalf("confirmed get: %q, %v", value, err)
	}
	if err := s.ChangeAsk(ctx, a, false, approve); err != nil || asks() {
		t.Fatalf("stopped: %v, asks %v", err, asks())
	}
	if want := []string{"ask before programs use ns/A", "ask before programs use ns/A", "stop asking before programs use ns/A"}; !slices.Equal(reasons, want) {
		t.Errorf("the owner was asked to %q, want %q", reasons, want)
	}
	want := []string{
		"add ns/A  ok", "grant ns/A  ok", "ask_on ns/A  cancelled", "ask_on ns/A  ok",
		"read ns/A  ok", "read ns/A  ok", "get ns/A  ok", "ask_off ns/A  ok",
	}
	if got := recordsOf(recorder); !slices.Equal(got, want) {
		t.Errorf("recorded\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var allowed []string
	for _, r := range recorder.Records() {
		if r.Auth != "" {
			allowed = append(allowed, r.Op+" "+r.Auth)
		}
	}
	if want := []string{"read reused", "get reused"}; !slices.Equal(allowed, want) {
		t.Errorf("the records say the owner allowed %q, want %q", allowed, want)
	}
}
