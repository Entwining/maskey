package bitwarden

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Entwining/maskey/internal/store"
)

const (
	// snapshotFresh is how long a read uses the snapshot without asking
	// Bitwarden, which bounds how long another Mac's write stays unseen
	// while this one is online. Larger means fewer requests and later news.
	snapshotFresh = 5 * time.Minute
	// refreshPause is how long reads use an older snapshot after Bitwarden
	// could not be reached, instead of each waiting for the network again.
	refreshPause = 30 * time.Second
)

// Backend maps entries to secrets in one Bitwarden project. Only a known
// kind and flags identify a Maskey key. Guessing an unknown kind could give
// a command an SSH private key as an environment variable.
//
// Ordinary reads may use an offline snapshot. Writes and the listings used
// to decide them (store.WithCurrent) require the project.
//
// Take the turn before mu to serialize exchanges. Release mu during I/O so
// snapshot reads and Close can proceed. A read waiting for the turn can
// use the result of a refresh even while its writer still holds the turn.
type Backend struct {
	client  *Client
	project string
	path    string
	now     func() time.Time
	turn    *Turn

	mu       sync.Mutex
	loaded   bool
	snapshot *snapshot
	// failed is when Bitwarden last could not be reached for a refresh.
	failed time.Time
	// closed holds once this Mac removed the store or replaced its token.
	closed bool
	// refreshedSignal is closed, and replaced, when a refresh installs its
	// outcome or the backend closes.
	refreshedSignal chan struct{}
}

// NewBackend returns the backend of project, whose snapshot is the file at
// path. turn is the connection's: every backend made for it shares the turn,
// so that one made after another closed waits for the exchange that one is
// still in, instead of reading the project before that write lands.
func NewBackend(client *Client, project, path string, turn *Turn) *Backend {
	return &Backend{client: client, project: project, path: path, now: time.Now, turn: turn, refreshedSignal: make(chan struct{})}
}

type entry struct {
	Secret
	kind store.ValueKind
	flags
	ambiguous bool
}

// Older versions ignore a key with a flag they don't recognize.
type flags struct{ access, ask bool }

// Accept either flag order for keys edited in Bitwarden.
func decodeKey(key string) (account string, kind store.ValueKind, set flags, ok bool) {
	i := strings.LastIndexByte(key, '#')
	if i < 0 {
		return "", "", flags{}, false
	}
	suffix := strings.Split(key[i+1:], "+")
	account, kind = key[:i], store.ValueKind(suffix[0])
	if _, err := store.ParseAccount(account); err != nil || !slices.Contains(store.ValueKinds, kind) {
		return "", "", flags{}, false
	}
	for _, flag := range suffix[1:] {
		switch {
		case flag == "access" && !set.access:
			set.access = true
		case flag == "ask" && !set.ask:
			set.ask = true
		default:
			return "", "", flags{}, false
		}
	}
	return account, kind, set, true
}

func encodeKey(account string, kind store.ValueKind, set flags) string {
	key := account + "#" + string(kind)
	if set.access {
		key += "+access"
	}
	if set.ask {
		key += "+ask"
	}
	return key
}

// unlocked runs exchange without mu, which its caller holds.
func (b *Backend) unlocked(exchange func()) {
	b.mu.Unlock()
	defer b.mu.Lock()
	exchange()
}

// Close ends the backend's use: an operation that took it before, as one
// that waited for the owner's approval, fails instead of reading or changing
// a project this Mac may no longer be connected to.
// Close does not wait for an exchange with Bitwarden, since the owner removes
// a store or replaces its token when Bitwarden is slow or refuses it; an
// exchange that ends later installs nothing, and a write still reports its
// outcome.
func (b *Backend) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	b.signalRefreshed()
}

// entries returns the project's entries by account. Bitwarden does not keep
// keys unique, and nothing says which of two secrets with one name is meant:
// such an entry is listed and marked ambiguous, so that it alone fails.
func (b *Backend) entries(ctx context.Context, current bool) (map[string]entry, error) {
	view, err := b.view(ctx, current)
	if err != nil {
		return nil, err
	}
	entries := make(map[string]entry, len(view.Secrets))
	for _, secret := range view.Secrets {
		account, kind, set, ok := decodeKey(secret.Key)
		if !ok {
			continue
		}
		if first, twice := entries[account]; twice {
			// A listing must not overstate protection for a conflicted name.
			first.ambiguous = true
			first.access, first.ask = first.access || set.access, first.ask && set.ask
			entries[account] = first
			continue
		}
		entries[account] = entry{Secret: secret, kind: kind, flags: set}
	}
	return entries, nil
}

func ambiguous(account string) *store.Error {
	ref, _ := store.ParseAccount(account)
	return &store.Error{Kind: store.KindConflict, Ref: &ref, Message: "multiple Bitwarden secrets share this Maskey reference"}
}

func (b *Backend) entry(ctx context.Context, account string, current bool) (entry, error) {
	entries, err := b.entries(ctx, current)
	if err != nil {
		return entry{}, err
	}
	found, ok := entries[account]
	if !ok {
		return entry{}, &store.Error{Kind: store.KindNotFound, Message: "the entry does not exist"}
	}
	if found.ambiguous {
		return entry{}, ambiguous(account)
	}
	return found, nil
}

func (b *Backend) Items(ctx context.Context) ([]store.Item, error) {
	current := store.Current(ctx)
	if current {
		if err := b.turn.Take(ctx); err != nil {
			return nil, err
		}
		defer b.turn.Release()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	entries, err := b.entries(ctx, current)
	if err != nil {
		return nil, err
	}
	items := make([]store.Item, 0, len(entries))
	for account, e := range entries {
		// A revision Bitwarden writes otherwise leaves the time unknown.
		modified, _ := time.Parse(time.RFC3339Nano, e.Revision)
		var conflict *store.Error
		if e.ambiguous {
			conflict = ambiguous(account)
		}
		items = append(items, store.Item{Account: account, Attributes: store.Attributes{
			Modified:      modified,
			Conflict:      conflict,
			ProgramAccess: e.access,
			AskBeforeUse:  e.ask,
			ID:            e.ID,
			Details:       store.Details{Kind: e.kind, Notes: e.Note},
		}})
	}
	return items, nil
}

func (b *Backend) Read(ctx context.Context, accounts []string) (values map[string]store.Stored, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	entries, err := b.entries(ctx, false)
	if err != nil {
		return nil, err
	}
	values = map[string]store.Stored{}
	var asking store.Unconfirmed
	for _, account := range accounts {
		if e, ok := entries[account]; ok {
			if e.ambiguous {
				return nil, ambiguous(account)
			}
			if e.ask && !store.Confirmed(ctx, account, e.ID) {
				asking.Add(account, e.ID)
				continue
			}
			values[account] = store.Stored{Value: slices.Clone(e.Value), Kind: e.kind}
		}
	}
	if len(asking.IDs) > 0 {
		return nil, &asking
	}
	return values, nil
}

func (b *Backend) Get(ctx context.Context, account string) (value []byte, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e, err := b.entry(ctx, account, false)
	if err != nil {
		return nil, err
	}
	if !e.access {
		return nil, &store.Error{Kind: store.KindNotGranted, Message: "program access is not granted"}
	}
	if e.ask && !store.Confirmed(ctx, account, e.ID) {
		return nil, &store.Unconfirmed{IDs: map[string]string{account: e.ID}}
	}
	return slices.Clone(e.Value), nil
}

func (b *Backend) Add(ctx context.Context, account string, value []byte, details store.Details) (err error) {
	ref, err := store.ParseAccount(account)
	if err != nil {
		return err
	}
	if err := b.turn.Take(ctx); err != nil {
		return err
	}
	defer b.turn.Release()
	b.mu.Lock()
	defer b.mu.Unlock()
	entries, err := b.entries(ctx, true)
	if err != nil {
		return err
	}
	if _, exists := entries[account]; exists {
		return &store.Error{Kind: store.KindExists, Message: "the entry already exists"}
	}
	var header Header
	b.unlocked(func() {
		header, err = b.client.Create(ctx, b.project, encodeKey(account, store.ValueKindOf(ref.Name, details.Kind), flags{}), value, details.Notes)
	})
	return b.written(header, value, details.Notes, err)
}

func (b *Backend) Update(ctx context.Context, account string, value []byte) error {
	if err := b.turn.Take(ctx); err != nil {
		return err
	}
	defer b.turn.Release()
	b.mu.Lock()
	defer b.mu.Unlock()
	e, err := b.entry(ctx, account, true)
	if err != nil {
		return err
	}
	return b.update(ctx, account, e, value)
}

func (b *Backend) Edit(ctx context.Context, account, to string, value []byte, details *store.Details) error {
	ref, err := store.ParseAccount(to)
	if err != nil {
		return err
	}
	if err := b.turn.Take(ctx); err != nil {
		return err
	}
	defer b.turn.Release()
	b.mu.Lock()
	defer b.mu.Unlock()
	entries, err := b.entries(ctx, true)
	if err != nil {
		return err
	}
	e, ok := entries[account]
	if !ok {
		return &store.Error{Kind: store.KindNotFound, Message: "the entry does not exist"}
	}
	if e.ambiguous {
		return ambiguous(account)
	}
	if _, taken := entries[to]; taken && to != account {
		return &store.Error{Kind: store.KindExists, Message: "the entry already exists"}
	}
	if details != nil {
		e.kind, e.Note = store.ValueKindOf(ref.Name, details.Kind), details.Notes
	}
	if value == nil {
		value = e.Value
	}
	return b.update(ctx, to, e, value)
}

func (b *Backend) SetProgramAccess(ctx context.Context, account, id string, granted bool) error {
	return b.setFlags(ctx, account, id, func(set *flags) { set.access = granted })
}

func (b *Backend) SetAskBeforeUse(ctx context.Context, account, id string, on bool) error {
	return b.setFlags(ctx, account, id, func(set *flags) { set.ask = on })
}

// A replacement can take the same name while the owner is deciding.
func (b *Backend) setFlags(ctx context.Context, account, id string, change func(*flags)) error {
	if err := b.turn.Take(ctx); err != nil {
		return err
	}
	defer b.turn.Release()
	b.mu.Lock()
	defer b.mu.Unlock()
	e, err := b.entry(ctx, account, true)
	if err != nil {
		return err
	}
	if e.ID != id {
		return &store.Error{Kind: store.KindConflict, Message: "another Bitwarden secret took this name since the entry was listed; it was not changed"}
	}
	change(&e.flags)
	return b.update(ctx, account, e, e.Value)
}

func (b *Backend) update(ctx context.Context, account string, e entry, value []byte) (err error) {
	var header Header
	b.unlocked(func() {
		header, err = b.client.Update(ctx, e.ID, b.project, encodeKey(account, e.kind, e.flags), value, e.Note, !bytes.Equal(value, e.Value))
	})
	return b.written(header, value, e.Note, err)
}

func (b *Backend) Delete(ctx context.Context, account string) (err error) {
	if err := b.turn.Take(ctx); err != nil {
		return err
	}
	defer b.turn.Release()
	b.mu.Lock()
	defer b.mu.Unlock()
	e, err := b.entry(ctx, account, true)
	if err != nil {
		return err
	}
	b.unlocked(func() { err = b.client.Delete(ctx, e.ID) })
	switch {
	case b.closed:
		return err
	case err != nil:
		return b.unsettled(err)
	}
	b.snapshot.Secrets = slices.DeleteFunc(b.snapshot.Secrets, func(secret Secret) bool { return secret.ID == e.ID })
	b.persist()
	return nil
}

// written puts a secret Bitwarden stored into the snapshot, so that the
// next read sees the write without asking Bitwarden again. A backend closed
// during the write keeps nothing of it.
func (b *Backend) written(header Header, value []byte, note string, err error) error {
	switch {
	case b.closed:
		return err
	case err != nil:
		return b.unsettled(err)
	}
	secret := Secret{Header: header, Value: slices.Clone(value), Note: note}
	if i := slices.IndexFunc(b.snapshot.Secrets, func(other Secret) bool { return other.ID == header.ID }); i >= 0 {
		b.snapshot.Secrets[i] = secret
	} else {
		b.snapshot.Secrets = append(b.snapshot.Secrets, secret)
	}
	b.persist()
	return nil
}

// unsettled makes the next read ask Bitwarden after a write whose outcome
// is unknown, since the snapshot may no longer match what is stored, and
// discards the snapshot when the write found the token refused. A write
// that is merely not permitted leaves the token's reads as they were.
func (b *Backend) unsettled(err error) error {
	switch {
	case store.IsKind(err, store.KindUncertain):
		b.snapshot.Refreshed = time.Time{}
		b.persist()
	case store.IsKind(err, store.KindUnauthenticated):
		b.discard()
	}
	return err
}

var _ store.Backend = (*Backend)(nil)
