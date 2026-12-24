package owner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/Entwining/maskey/internal/store"
)

// Use is a program's use of entries that ask before use. The window shows
// the owner all of it and nothing else, so an answer they keep covers a use
// equal to it in every field and no other.
type Use struct {
	// Programs are the executable paths of the program that started mk and
	// of its ancestors, nearest first, as the kernel described them.
	Programs []string `json:"programs"`
	// Store names the store that holds Entries, each a <namespace>/<NAME>.
	Store   string   `json:"store"`
	Entries []string `json:"entries"`
	// Command is mk's own arguments, and Dir its working directory.
	Command []string `json:"command"`
	Dir     string   `json:"dir"`
}

// Confirm asks the owner to allow use and returns how they did: Window, or
// Reused for a use an answer they kept covers. It fails with KindCancelled
// unless they allow it, and with KindPrerequisite when this Mac cannot ask.
type Confirm func(ctx context.Context, use Use) (string, error)

// ConfirmArg is the one argument Maskey starts with to show the Use on its
// stdin in a window, and print the owner's answer.
const ConfirmArg = "--confirm-use"

// What the window prints. It prints Allowed or Kept only once the owner
// authenticated, so that a window that ends any other way allows nothing.
// Kept allows the use and, as the owner chose there, the same use again for
// KeepFor.
const (
	Allowed = "allowed\n"
	Kept    = "allowed and kept\n"
	Denied  = "denied\n"
)

// KeepFor is how long an answer the owner chose to keep allows the same use
// again, from the authentication that gave it. A use it allows does not
// extend it, so that no program prolongs the owner's answer.
const KeepFor = 10 * time.Minute

func (u Use) CanKeep() bool {
	if !filepath.IsAbs(u.Dir) || len(u.Command) == 0 || len(u.Programs) == 0 {
		return false
	}
	for _, program := range u.Programs {
		if !filepath.IsAbs(program) {
			return false
		}
	}
	return true
}

type targetKey struct{}

// WithTarget distinguishes projects and secrets that take over the names
// in a Use. These identities never go to the window.
func WithTarget(ctx context.Context, project string, ids map[string]string) context.Context {
	entries, _ := json.Marshal(ids)
	return context.WithValue(ctx, targetKey{}, project+"\x00"+string(entries))
}

// The window prints its answer before closing. Time spent shutting down
// must not extend that answer.
type windowAnswer struct {
	text  bytes.Buffer
	clock func() (time.Duration, bool)
	until time.Duration
}

func (a *windowAnswer) Write(p []byte) (int, error) {
	if a.text.Len() == 0 {
		if now, ok := a.clock(); ok {
			a.until = now + KeepFor
		}
	}
	return a.text.Write(p)
}

// InWindow returns a Confirm that shows each use in a window of executable,
// which is Maskey: the service asks, and nothing on its own paths may make
// a window. One window shows at a time, and DialogWait bounds the wait for
// another to close and for the owner to answer this one. The answers the
// owner keeps are held in memory only, as Approval holds its own, and read
// clock as it does.
func InWindow(executable string, clock func() (time.Duration, bool)) Confirm {
	// The service clears its environment after setup. The window needs
	// HOME to recognize programs installed under it.
	home := os.Getenv("HOME")
	gate := make(chan struct{}, 1)
	var mu sync.Mutex
	type key struct {
		target string
		use    [sha256.Size]byte
	}
	kept := map[key]time.Duration{}
	holds := func(use key) bool {
		mu.Lock()
		defer mu.Unlock()
		now, ok := clock()
		maps.DeleteFunc(kept, func(_ key, until time.Duration) bool { return !ok || now >= until })
		_, held := kept[use]
		return held
	}
	return func(ctx context.Context, use Use) (string, error) {
		if ctx.Err() != nil {
			return "", &store.Error{Kind: store.KindCancelled, Message: "cancelled"}
		}
		input, _ := json.Marshal(use)
		target, _ := ctx.Value(targetKey{}).(string)
		// Don't retain the command line and directory between requests.
		k := key{target, sha256.Sum256(input)}
		if holds(k) {
			return Reused, nil
		}
		ctx, cancel := context.WithTimeout(ctx, DialogWait)
		defer cancel()
		answer := windowAnswer{clock: clock}
		select {
		case gate <- struct{}{}:
			defer func() { <-gate }()
			// The window this one waited for may have kept the answer.
			if ctx.Err() == nil && holds(k) {
				return Reused, nil
			}
			cmd := exec.CommandContext(ctx, executable, ConfirmArg)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home}
			cmd.Stdin = bytes.NewReader(input)
			// Ignore the exit status if the window printed an answer.
			cmd.Stdout = &answer
			_ = cmd.Run()
		case <-ctx.Done():
		}
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			return "", &store.Error{Kind: store.KindCancelled, Message: "the owner did not confirm this use of an entry that asks before use within two minutes"}
		case ctx.Err() != nil:
			return "", &store.Error{Kind: store.KindCancelled, Message: "cancelled"}
		}
		switch answer.text.String() {
		case Kept:
			if use.CanKeep() && answer.until > 0 {
				mu.Lock()
				kept[k] = answer.until
				mu.Unlock()
			}
			return Window, nil
		case Allowed:
			return Window, nil
		case Denied:
			return "", &store.Error{Kind: store.KindCancelled, Message: "the owner did not allow this use of an entry that asks before use"}
		}
		return "", &store.Error{Kind: store.KindPrerequisite, Message: "Maskey could not show its owner the window that confirms the use of an entry"}
	}
}
