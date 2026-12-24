// Package keychain stores credentials as synchronizable generic-password
// items in the data protection Keychain, which iCloud Keychain syncs.
//
// The Security calls run in a helper hosted by Apple's /usr/bin/python3; see
// helper.py for why. Each operation starts one helper process and exchanges
// one request and one result with it over private pipes.
package keychain

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"strings"
	"time"

	"github.com/Entwining/maskey/internal/store"
)

//go:embed helper.py
var helperSource string

// Interpreter is Apple's interpreter. Its absolute path keeps a python3
// earlier on PATH, which lacks Apple's application identifier, from hosting
// the helper.
const Interpreter = "/usr/bin/python3"

// OSStatus codes of the Security framework.
const (
	errSecUserCanceled          = -128
	errSecDuplicateItem         = -25299
	errSecItemNotFound          = -25300
	errSecNotAvailable          = -25291
	errSecInteractionNotAllowed = -25308
	errSecMissingEntitlement    = -34018
)

// Timeout bounds each run of the helper from its start, so that a helper
// that hangs ends the operation instead of holding it.
const Timeout = 30 * time.Second

type Keychain struct {
	service     string
	interpreter string
	timeout     time.Duration
}

func New(service string) *Keychain {
	return &Keychain{service: service, interpreter: Interpreter, timeout: Timeout}
}

type request struct {
	Op        string             `json:"op"`
	Service   string             `json:"service"`
	Account   string             `json:"account,omitempty"`
	ID        string             `json:"id,omitempty"`
	To        string             `json:"to,omitempty"`
	Accounts  []string           `json:"accounts,omitempty"`
	Value     []byte             `json:"value,omitempty"`
	Details   *store.Details     `json:"details,omitempty"`
	Confirmed map[string]*string `json:"confirmed,omitempty"`
}

type item struct {
	Account string `json:"account"`
	ID      string `json:"id"`
	// Modified is in seconds since the Unix epoch.
	Modified      float64 `json:"modified"`
	ProgramAccess bool    `json:"program_access"`
	AskBeforeUse  bool    `json:"ask_before_use"`
	store.Details
}

func (i item) attributes() store.Attributes {
	attributes := store.Attributes{ID: i.ID, ProgramAccess: i.ProgramAccess, AskBeforeUse: i.AskBeforeUse, Details: i.Details}
	if i.Modified != 0 {
		seconds, fraction := math.Modf(i.Modified)
		attributes.Modified = time.Unix(int64(seconds), int64(fraction*1e9))
	}
	return attributes
}

type response struct {
	Ready  bool                    `json:"ready"`
	Items  []item                  `json:"items"`
	Value  []byte                  `json:"value"`
	Values map[string]store.Stored `json:"values"`
	// Unconfirmed lists the entries a read left in the Keychain because
	// they ask before use.
	Unconfirmed map[string]string `json:"unconfirmed"`
	Error       *struct {
		Stage    string `json:"stage"`
		Message  string `json:"message"`
		OSStatus int32  `json:"os_status"`
	} `json:"error"`
}

func (k *Keychain) Items(ctx context.Context) ([]store.Item, error) {
	result, err := k.exchange(ctx, request{Op: "items"})
	if err != nil {
		return nil, err
	}
	items := make([]store.Item, len(result.Items))
	for i, item := range result.Items {
		items[i] = store.Item{Account: item.Account, Attributes: item.attributes()}
	}
	return items, nil
}

// Read leaves to the helper which entries ask before use, so that their
// values never leave it unconfirmed.
func (k *Keychain) Read(ctx context.Context, accounts []string) (map[string]store.Stored, error) {
	result, err := k.exchange(ctx, request{Op: "read", Accounts: accounts, Confirmed: confirmed(ctx, accounts)})
	if err != nil {
		return nil, err
	}
	return result.Values, nil
}

func confirmed(ctx context.Context, accounts []string) map[string]*string {
	ids := make(map[string]*string)
	for _, account := range accounts {
		if id, ok := store.ConfirmedID(ctx, account); ok {
			ids[account] = id
		}
	}
	return ids
}

// Get leaves the decision to the helper, so that the value of an entry
// without program access never leaves it.
func (k *Keychain) Get(ctx context.Context, account string) ([]byte, error) {
	result, err := k.exchange(ctx, request{Op: "get", Account: account, Confirmed: confirmed(ctx, []string{account})})
	if err != nil {
		return nil, err
	}
	return result.Value, nil
}

func (k *Keychain) Add(ctx context.Context, account string, value []byte, details store.Details) error {
	_, err := k.exchange(ctx, request{Op: "add", Account: account, Value: value, Details: &details})
	return err
}

func (k *Keychain) Update(ctx context.Context, account string, value []byte) error {
	_, err := k.exchange(ctx, request{Op: "update", Account: account, Value: value})
	return err
}

func (k *Keychain) Edit(ctx context.Context, account, to string, value []byte, details *store.Details) error {
	_, err := k.exchange(ctx, request{Op: "edit", Account: account, To: to, Value: value, Details: details})
	return err
}

func (k *Keychain) SetProgramAccess(ctx context.Context, account, id string, granted bool) error {
	op := "revoke"
	if granted {
		op = "grant"
	}
	_, err := k.exchange(ctx, request{Op: op, Account: account, ID: id})
	return err
}

func (k *Keychain) SetAskBeforeUse(ctx context.Context, account, id string, on bool) error {
	op := "ask_off"
	if on {
		op = "ask_on"
	}
	_, err := k.exchange(ctx, request{Op: op, Account: account, ID: id})
	return err
}

func (k *Keychain) Delete(ctx context.Context, account string) error {
	_, err := k.exchange(ctx, request{Op: "delete", Account: account})
	return err
}

// localService is the service attribute of the items that stay on this Mac:
// a remote store's access token and the program access of its entries. They
// do not sync, so no listing of entries finds them.
func (k *Keychain) localService() string { return k.service + ".local" }

// LocalGet reads the item account that stays on this Mac, and fails with
// KindNotFound when there is none.
func (k *Keychain) LocalGet(ctx context.Context, account string) ([]byte, error) {
	result, err := k.exchange(ctx, request{Op: "local_get", Service: k.localService(), Account: account})
	if err != nil {
		return nil, err
	}
	return result.Value, nil
}

// LocalSet creates or replaces the item account that stays on this Mac.
func (k *Keychain) LocalSet(ctx context.Context, account string, value []byte) error {
	_, err := k.exchange(ctx, request{Op: "local_set", Service: k.localService(), Account: account, Value: value})
	return err
}

func (k *Keychain) LocalDelete(ctx context.Context, account string) error {
	_, err := k.exchange(ctx, request{Op: "local_delete", Service: k.localService(), Account: account})
	return err
}

// Check starts the helper and confirms that it runs under Apple's
// interpreter, without a Keychain call.
func (k *Keychain) Check(ctx context.Context) error {
	_, err := k.exchange(ctx, request{Op: "check"})
	return err
}

func (k *Keychain) exchange(ctx context.Context, req request) (*response, error) {
	if req.Service == "" {
		req.Service = k.service
	}
	input, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	// The request travels on stdin so no value appears in arguments.
	run, cancel := context.WithTimeout(ctx, k.timeout)
	defer cancel()
	cmd := k.command(run, helperSource)
	cmd.Stdin = bytes.NewReader(input)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	// stderr stays unread: Python can quote the request in what it prints.
	runErr := cmd.Run()
	if ctx.Err() == nil && run.Err() != nil {
		runErr = fmt.Errorf("stopped after %v", k.timeout)
	}

	write := Writes(req.Op)
	ready, result := parse(stdout.Bytes())
	// A result line means the helper finished the request, so its outcome
	// stands even if the context ended while the helper exited.
	switch {
	case ctx.Err() != nil && result == nil && ready && write:
		return nil, &store.Error{Kind: store.KindUncertain, Message: "the write was cancelled after it started; check the entry before repeating it"}
	case ctx.Err() != nil && result == nil:
		return nil, &store.Error{Kind: store.KindCancelled, Message: "cancelled"}
	case !ready && result != nil && result.Error != nil && result.Error.Stage == "host":
		return nil, &store.Error{Kind: store.KindPrerequisite, Message: fmt.Sprintf("%s cannot host the Keychain helper: %s", k.interpreter, result.Error.Message)}
	case !ready:
		return nil, k.diagnose(ctx, runErr)
	case result == nil && write:
		return nil, &store.Error{Kind: store.KindUncertain, Message: fmt.Sprintf("the Keychain helper ended without a result (%v); check the entry before repeating the write", runErr)}
	case result == nil:
		return nil, &store.Error{Kind: store.KindKeychain, Message: fmt.Sprintf("the Keychain helper ended without a result (%v)", runErr)}
	case result.Error != nil && result.Error.Stage == "keychain":
		return nil, statusError(result.Error.OSStatus)
	case result.Error != nil && result.Error.Stage == "not_granted":
		return nil, &store.Error{Kind: store.KindNotGranted, Message: "program access is not granted"}
	case result.Error != nil && result.Error.Stage == "conflict":
		return nil, &store.Error{Kind: store.KindConflict, Message: "the Keychain entry changed or could not be identified"}
	case result.Error != nil:
		return nil, &store.Error{Kind: store.KindKeychain, Message: "the Keychain helper rejected the request: " + result.Error.Message}
	case len(result.Unconfirmed) > 0:
		return nil, &store.Unconfirmed{IDs: result.Unconfirmed}
	}
	return result, nil
}

// command runs source under the interpreter. The minimal environment keeps
// variables such as DEVELOPER_DIR from redirecting /usr/bin/python3 to
// another interpreter.
func (k *Keychain) command(ctx context.Context, source string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, k.interpreter, "-I", "-S", "-c", source)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	return cmd
}

// probeSource imports the modules helper.py imports.
const probeSource = "import base64, ctypes, fcntl, json, os, sys"

// diagnose explains a run that printed no ready line, so the helper never
// read the request. /usr/bin/python3 is Apple's shim for the python3 of the
// selected developer tools and fails before Python runs for reasons only it
// states, such as missing tools or an unaccepted Xcode license. The failed
// run's stderr stays unread; the interpreter starts again with no request,
// importing what the helper imports, and the error quotes what it prints.
func (k *Keychain) diagnose(ctx context.Context, runErr error) error {
	probe, cancel := context.WithTimeout(ctx, min(k.timeout, 10*time.Second))
	defer cancel()
	// Output keeps a bounded part of a failed start's stderr.
	_, err := k.command(probe, probeSource).Output()
	if ctx.Err() != nil {
		return &store.Error{Kind: store.KindCancelled, Message: "cancelled"}
	}
	if err == nil {
		// The interpreter starts, so the helper ended early on its own.
		return &store.Error{Kind: store.KindKeychain, Message: fmt.Sprintf("the Keychain helper ended before its host check (%v), though %s starts", runErr, k.interpreter)}
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		// %q escapes control characters, so none reach a terminal.
		if reason := strings.Join(strings.Fields(string(exit.Stderr)), " "); reason != "" {
			return &store.Error{Kind: store.KindPrerequisite, Message: fmt.Sprintf("%s did not start (%v): %q", k.interpreter, runErr, reason)}
		}
	}
	return &store.Error{Kind: store.KindPrerequisite, Message: fmt.Sprintf("%s did not start (%v) and gave no reason; check the developer tools that `xcode-select -p` names", k.interpreter, runErr)}
}

// Writes reports whether op may change an entry. An operation not listed as
// a read counts as a write, the safe guess.
func Writes(op string) bool {
	return op != "items" && op != "read" && op != "get" && op != "check" && op != "local_get"
}

// Records reports whether the activity record keeps op: metadata listing
// and the host check are not activity events.
func Records(op string) bool {
	return op != "items" && op != "check"
}

// parse reads the helper's output: a ready line, then a result line. A
// failed host check prints only its error.
func parse(output []byte) (ready bool, result *response) {
	lines := bytes.Split(output, []byte("\n"))
	var first response
	if json.Unmarshal(lines[0], &first) != nil {
		return false, nil
	}
	if !first.Ready {
		return false, &first
	}
	if len(lines) < 2 {
		return true, nil
	}
	var second response
	if json.Unmarshal(lines[1], &second) != nil || second.Ready {
		return true, nil
	}
	return true, &second
}

func statusError(status int32) error {
	e := &store.Error{OSStatus: status}
	switch status {
	case errSecItemNotFound:
		e.Kind, e.Message = store.KindNotFound, "the entry does not exist"
	case errSecDuplicateItem:
		e.Kind, e.Message = store.KindExists, "the entry already exists"
	case errSecInteractionNotAllowed:
		e.Kind, e.Message = store.KindLocked, "the Keychain is unavailable until this Mac is unlocked"
	case errSecNotAvailable:
		e.Kind, e.Message = store.KindUnavailable, "this process cannot reach the Keychain, as inside a sandbox that blocks it"
	case errSecMissingEntitlement:
		e.Kind, e.Message = store.KindPrerequisite, "the interpreter lacks the Keychain entitlement"
	case errSecUserCanceled:
		e.Kind, e.Message = store.KindCancelled, "the Keychain request was cancelled"
	default:
		e.Kind, e.Message = store.KindKeychain, "the Keychain returned an error"
	}
	return e
}

var _ store.Backend = (*Keychain)(nil)
