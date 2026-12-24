package agent

import (
	"time"

	"github.com/Entwining/maskey/internal/keychain"
	"github.com/Entwining/maskey/internal/owner"
	"github.com/Entwining/maskey/internal/store"
	"github.com/Entwining/maskey/internal/stores"
)

type request struct {
	Op string `json:"op"`
	// Store names the store the operation is for, or is "" for iCloud
	// Keychain.
	Store string `json:"store,omitempty"`
	// Target is what the client resolved a remote store's name to; see
	// stores.Connection.Target. It can only make the service refuse.
	Target   string         `json:"target,omitempty"`
	Account  string         `json:"account,omitempty"`
	To       string         `json:"to,omitempty"`
	Accounts []string       `json:"accounts,omitempty"`
	Value    []byte         `json:"value,omitempty"`
	Details  *store.Details `json:"details,omitempty"`
	// Via is what a read is for: run or env, or from the window reveal,
	// copy, or edit.
	Via string `json:"via,omitempty"`
	// Window says the client is Maskey's window, acting for the person using
	// it. Peers are the same executable, so the service takes its word.
	Window bool   `json:"window,omitempty"`
	Tag    string `json:"tag,omitempty"`
	// Replacing says an update follows an add that finds the entry, so
	// that the add is not recorded as a failure.
	Replacing bool `json:"replacing,omitempty"`
	// Saved says a listing is answered from the store's saved copy; see
	// store.WithSaved.
	Saved bool `json:"saved,omitempty"`
	// Connection is the store that store_add adds.
	Connection *stores.Addition `json:"connection,omitempty"`
	// Command and Dir are the arguments and the working directory of the
	// mk that reads values, which the owner sees when an entry asks before
	// use.
	Command []string `json:"command,omitempty"`
	Dir     string   `json:"dir,omitempty"`
}

// writes reports whether a lost answer to r leaves something to check.
func (r request) writes() bool { return r.Op != "stores" && keychain.Writes(r.Op) }

// remote reports whether r is for a store other than iCloud Keychain.
func (r request) remote() bool { return r.Store != "" && r.Store != stores.ICloud }

// readPurpose reports whether the service performs a read for r.Via: mk
// run's, or mk env's and mk set --from's. Only the window reveals, copies, or edits a
// value, and it reads iCloud Keychain itself.
func (r request) readPurpose() bool {
	switch r.Via {
	case "", "run", "env":
		return true
	case "reveal", "copy", "edit":
		return r.Window && r.remote()
	}
	return false
}

// needsApproval reports whether r changes what programs may do with
// entries, which the owner approves first.
func (r request) needsApproval() bool {
	switch r.Op {
	case "grant", "revoke", "ask_on", "ask_off":
		return true
	}
	return false
}

// readsValues reports whether r returns values, which waits for the owner
// when an entry asks before use.
func (r request) readsValues() bool { return r.Op == "read" || r.Op == "get" }

// changesStores reports whether r changes this Mac's stores, not an entry.
func (r request) changesStores() bool {
	switch r.Op {
	case "store_add", "store_token", OpRemoveStore, OpDefaultStore, OpSyncStore:
		return true
	}
	return false
}

// timeout bounds r from its sending to its response, and askingTimeout
// from the service's word that it asks the owner to allow a use: only then
// does a read wait for a person.
func (r request) timeout() time.Duration {
	if r.needsApproval() {
		return askingTimeout
	}
	return requestTimeout
}

const askingTimeout = owner.DialogWait + requestTimeout

type response struct {
	OK      bool                    `json:"ok"`
	Items   []store.Item            `json:"items,omitempty"`
	Value   []byte                  `json:"value,omitempty"`
	Values  map[string]store.Stored `json:"values,omitempty"`
	Changes []store.AccessChange    `json:"changes,omitempty"`
	Auth    string                  `json:"auth,omitempty"`
	// Connection is the store that store_add added, and Config this Mac's
	// stores.
	Connection *stores.Connection `json:"connection,omitempty"`
	Config     *stores.Config     `json:"config,omitempty"`
	Error      *store.Error       `json:"error,omitempty"`
	// MissingStore distinguishes sync of a missing local store from sync
	// of a Bitwarden project the machine account cannot see.
	MissingStore bool `json:"missing_store,omitempty"`
	// Warning is the service's failure to record the request, which names
	// files, never a value.
	Warning string `json:"warning,omitempty"`
	// Asking is the whole of a message the service sends before it asks
	// the owner to allow a use; the response follows their answer.
	Asking bool `json:"asking,omitempty"`
	// reached holds once the service received the request, whose outcome
	// it records, also when its answer is lost.
	reached bool
	// unconfirmed is, in the service, the entries a read named that ask
	// before use; the owner is asked before the read is answered.
	unconfirmed *store.Unconfirmed
}

// withdrawal is the frame a client sends after a change the owner approves
// to withdraw it; the service answers whether the owner had approved it.
type withdrawal struct {
	Cancel bool `json:"cancel"`
}

// hello is the service's first message, sent only after it authenticates the
// client: a connection that ends before it has not received the request.
type hello struct{}
