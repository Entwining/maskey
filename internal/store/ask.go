package store

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
)

// Unconfirmed sends a direct Keychain read back to the service to ask the
// owner. The account IDs distinguish replacements and stay off the socket.
type Unconfirmed struct{ IDs map[string]string }

func (*Unconfirmed) Error() string { return "the owner has not confirmed the use of the entries" }

func (u *Unconfirmed) Add(account, id string) {
	if u.IDs == nil {
		u.IDs = make(map[string]string)
	}
	u.IDs[account] = id
}

type Confirmation struct {
	ID, How string
}

// confirmed is whose use the owner confirmed for a context's reads: every
// entry's, or that of accounts, each with how the owner allowed it.
type confirmed struct {
	every    bool
	accounts map[string]Confirmation
}

// WithOwner marks the reads made with ctx as the owner's own, as in
// Maskey's window: a backend performs them also for entries that ask before
// use.
func WithOwner(ctx context.Context) context.Context {
	return context.WithValue(ctx, confirmedKey, confirmed{every: true})
}

// WithConfirmed marks the reads made with ctx as ones the owner allowed for
// accounts, the entries they were shown: a backend performs them for these
// though they ask before use, and for no other entry that asks.
func WithConfirmed(ctx context.Context, accounts map[string]Confirmation) context.Context {
	return context.WithValue(ctx, confirmedKey, confirmed{accounts: accounts})
}

// Confirmed reports whether a read with ctx gives account's value though
// the entry asks before use.
func Confirmed(ctx context.Context, account, id string) bool {
	want, ok := ConfirmedID(ctx, account)
	return ok && (want == nil || *want == id)
}

// ConfirmedID lets a helper check the identity in the lookup that returns
// the value. Only the owner's own reads accept any identity (nil, true).
func ConfirmedID(ctx context.Context, account string) (*string, bool) {
	c, _ := ctx.Value(confirmedKey).(confirmed)
	if c.every {
		return nil, true
	}
	answer, ok := c.accounts[account]
	return &answer.ID, ok
}

// Only this tag crosses the socket. A service restart invalidates the
// window's old listing without exposing a stable identifier.
func (a Attributes) WindowTag() string {
	if a.ID == "" {
		return a.Tag
	}
	mac := hmac.New(sha256.New, windowKey)
	mac.Write([]byte(a.ID))
	return hex.EncodeToString(mac.Sum(nil))
}

var windowKey = []byte(rand.Text())

func WithSelection(ctx context.Context, tag string) context.Context {
	return context.WithValue(ctx, selectionKey, tag)
}

func Selection(ctx context.Context) (string, bool) {
	tag, ok := ctx.Value(selectionKey).(string)
	return tag, ok
}

var askBeforeUse = setting{
	on:    change{"ask_on", "ask before programs use"},
	off:   change{"ask_off", "stop asking before programs use"},
	value: func(a *Attributes) *bool { return &a.AskBeforeUse },
	set:   Backend.SetAskBeforeUse,
}

// ChangeAsk makes ref ask before use, or stop asking, as ChangeAccess
// changes program access.
func (s *Store) ChangeAsk(ctx context.Context, ref Ref, on bool, approve Approve) error {
	_, _, err := s.change(ctx, askBeforeUse, []Ref{ref}, on, approve)
	return err
}
