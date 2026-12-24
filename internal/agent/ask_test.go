//go:build darwin && arm64

package agent

import (
	"bytes"
	"cmp"
	"context"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Entwining/maskey/internal/activity"
	"github.com/Entwining/maskey/internal/owner"
	"github.com/Entwining/maskey/internal/store"
	"github.com/Entwining/maskey/internal/store/storetest"
)

var (
	starter = activity.Caller{Exe: "/bin/starter", Chain: []string{}}
	window  = activity.Caller{Exe: "/Applications/Maskey.app/Contents/MacOS/maskey", Chain: []string{}}
)

// asking is a backend with test/PLAIN and test/ASKS, which asks before use
// and has program access, each holding its own name.
func asking() *storetest.Backend {
	ctx := context.Background()
	backend := storetest.New()
	backend.Put("test/PLAIN", []byte("test/PLAIN"))
	backend.Put("test/ASKS", []byte("test/ASKS"))
	_ = backend.SetProgramAccess(ctx, "test/ASKS", "", true)
	_ = backend.SetAskBeforeUse(ctx, "test/ASKS", "", true)
	return backend
}

// answer is the service's answer to req, of a program that starter started
// and that waits for it until waiting ends, the service running until
// stopping does. It returns once the service has finished with the request.
func answer(t *testing.T, stopping, waiting context.Context, backend store.Backend, recorder activity.Recorder, approve store.Approve, confirm owner.Confirm, req request) (response, error) {
	t.Helper()
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer server.Close()
		serveRequest(activity.WithCaller(stopping, starter), server, func() activity.Caller { return window }, only{backend}, recorder, nil, approve, confirm)
	}()
	r, err := exchange(waiting, client, req)
	client.Close()
	<-done
	return r, err
}

// A read of entries that ask before use waits for the owner, who is shown
// those entries with the program and the command that want them. Allowed,
// the read is answered and recorded once; otherwise no value leaves the
// service and the read is recorded as it ended. The window's reads are the
// owner's own and ask nothing.
func TestServiceAsksBeforeUse(t *testing.T) {
	ctx := context.Background()
	both := []string{"test/ASKS", "test/PLAIN"}
	for _, test := range []struct {
		name    string
		req     request
		allow   bool
		asked   bool
		records []string
	}{
		{"read allowed", request{Op: "read", Accounts: both, Via: "run"}, true, true, []string{"read test/ASKS ok", "read test/PLAIN ok"}},
		{"read denied", request{Op: "read", Accounts: both, Via: "run"}, false, true, []string{"read test/ASKS cancelled", "read test/PLAIN cancelled"}},
		{"get allowed", request{Op: "get", Account: "test/ASKS"}, true, true, []string{"get test/ASKS ok"}},
		{"get denied", request{Op: "get", Account: "test/ASKS"}, false, true, []string{"get test/ASKS cancelled"}},
		{"another store's", request{Op: "read", Store: "work", Accounts: []string{"test/ASKS"}, Via: "env"}, true, true, []string{"read test/ASKS ok"}},
		{"entries that do not ask", request{Op: "read", Accounts: []string{"test/PLAIN"}}, false, false, []string{"read test/PLAIN ok"}},
		{"the window's", request{Op: "read", Store: "work", Accounts: both, Via: "reveal", Window: true}, false, false, []string{"read test/ASKS ok", "read test/PLAIN ok"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			recorder := new(storetest.Recorder)
			var uses []owner.Use
			confirm := func(_ context.Context, use owner.Use) (string, error) {
				uses = append(uses, use)
				if test.allow {
					return owner.Window, nil
				}
				return "", &store.Error{Kind: store.KindCancelled, Message: "the owner did not allow it"}
			}
			test.req.Command, test.req.Dir = []string{"run", "--", "deploy"}, "/work"
			r, err := answer(t, ctx, ctx, asking(), recorder, nil, confirm, test.req)
			if test.asked && !test.allow {
				if !store.IsKind(err, store.KindCancelled) || r.Values != nil || r.Value != nil {
					t.Errorf("denied: %v, with values %v and value %q", err, r.Values, r.Value)
				}
			} else if err != nil || len(r.Value)+len(r.Values) == 0 {
				t.Errorf("answered %v, with values %v and value %q", err, r.Values, r.Value)
			}
			var want []owner.Use
			if test.asked {
				want = []owner.Use{{Programs: []string{starter.Exe}, Store: cmp.Or(test.req.Store, "icloud"), Entries: []string{"test/ASKS"}, Command: test.req.Command, Dir: "/work"}}
			}
			if !reflect.DeepEqual(uses, want) {
				t.Errorf("the owner was asked %+v, want %+v", uses, want)
			}
			if got := outcomes(recorder); !slices.Equal(got, test.records) {
				t.Errorf("recorded %v, want %v", got, test.records)
			}
		})
	}
}

type askingSecret struct {
	store.Backend
	id string
}

func (b askingSecret) Get(ctx context.Context, account string) ([]byte, error) {
	if !store.Confirmed(ctx, account, b.id) {
		return nil, &store.Unconfirmed{IDs: map[string]string{account: b.id}}
	}
	return []byte("synthetic"), nil
}

func TestKeptAnswerStaysWithTheProjectAndSecret(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "maskey")
	if err := os.WriteFile(path, []byte("#!/bin/sh\ncat >> \"$0.log\"; echo >> \"$0.log\"; echo 'allowed and kept'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	confirm := owner.InWindow(path, owner.Clock)
	req := request{Op: "get", Store: "work", Account: "test/ASKS", Dir: "/work", Command: []string{"get", "test/ASKS"}}
	for _, tc := range []struct{ project, id, auth string }{
		{"project-one", "id-one", owner.Window},
		{"project-one", "id-one", owner.Reused},
		{"project-two", "id-one", owner.Window},
		{"project-two", "id-two", owner.Window},
	} {
		recorder := new(storetest.Recorder)
		req.Target = tc.project
		r, err := answer(t, ctx, ctx, askingSecret{id: tc.id}, recorder, nil, confirm, req)
		records := recorder.Records()
		if err != nil || string(r.Value) != "synthetic" || len(records) != 1 || records[0].Auth != tc.auth {
			t.Fatalf("%v: %v, %+v", tc, err, records)
		}
	}
	shown, err := os.ReadFile(path + ".log")
	if err != nil || bytes.Count(shown, []byte("\n")) != 3 || bytes.Contains(shown, []byte("id-")) || bytes.Contains(shown, []byte("project-")) {
		t.Errorf("window input: %s, %v", shown, err)
	}
}

// The owner's answer covers the entries they were shown. One that began to
// ask while the window was open gives no value until they allow it too.
func TestAnswerCoversTheEntriesShown(t *testing.T) {
	ctx := context.Background()
	for _, allowNext := range []bool{false, true} {
		backend := asking()
		var shown [][]string
		confirm := func(_ context.Context, use owner.Use) (string, error) {
			shown = append(shown, use.Entries)
			switch {
			case len(shown) == 1:
				return owner.Window, backend.SetAskBeforeUse(ctx, "test/PLAIN", "", true)
			case len(shown) == 2 && allowNext:
				return owner.Reused, nil
			}
			return "", &store.Error{Kind: store.KindCancelled, Message: "the owner did not allow it"}
		}
		recorder := new(storetest.Recorder)
		r, err := answer(t, ctx, ctx, backend, recorder, nil, confirm, request{Op: "read", Accounts: []string{"test/ASKS", "test/PLAIN"}})
		var second string
		if allowNext {
			second = owner.Reused
		}
		if records := recorder.Records(); len(records) != 2 || records[0].Auth != owner.Window || records[1].Auth != second {
			t.Errorf("second entry allowed %v, recorded %+v", allowNext, records)
		}
		if !slices.EqualFunc(shown, [][]string{{"test/ASKS"}, {"test/PLAIN"}}, slices.Equal[[]string]) {
			t.Errorf("the owner was shown %v", shown)
		}
		if allowNext && (err != nil || len(r.Values) != 2) || !allowNext && (!store.IsKind(err, store.KindCancelled) || r.Values != nil) {
			t.Errorf("with the second entry allowed %v: %v, with values %v", allowNext, err, r.Values)
		}
	}
}

// The record of a read or get says how the owner allowed each entry that
// asks: in the window, or by an answer they kept. An entry that does not
// ask has nothing to say.
func TestRecordSaysHowTheOwnerAllowed(t *testing.T) {
	ctx := context.Background()
	for _, how := range []string{owner.Window, owner.Reused} {
		recorder := new(storetest.Recorder)
		confirm := func(context.Context, owner.Use) (string, error) { return how, nil }
		_, _ = answer(t, ctx, ctx, asking(), recorder, nil, confirm, request{Op: "read", Accounts: []string{"test/ASKS", "test/PLAIN"}})
		_, _ = answer(t, ctx, ctx, asking(), recorder, nil, confirm, request{Op: "get", Account: "test/ASKS"})
		var got []string
		for _, r := range recorder.Records() {
			got = append(got, r.Op+" "+r.Entry+" "+r.Result+" "+r.Auth)
		}
		if want := []string{"read test/ASKS ok " + how, "read test/PLAIN ok ", "get test/ASKS ok " + how}; !slices.Equal(got, want) {
			t.Errorf("recorded %q, want %q", got, want)
		}
	}
}

// The owner is shown the entries in one order, whichever the request named
// them in, so that the same use is the same to an answer they kept.
func TestSameUseIsShownTheSame(t *testing.T) {
	ctx := context.Background()
	backend := asking()
	_ = backend.SetAskBeforeUse(ctx, "test/PLAIN", "", true)
	var uses []owner.Use
	confirm := func(_ context.Context, use owner.Use) (string, error) {
		uses = append(uses, use)
		return owner.Window, nil
	}
	for _, accounts := range [][]string{{"test/ASKS", "test/PLAIN"}, {"test/PLAIN", "test/ASKS"}} {
		if _, err := answer(t, ctx, ctx, backend, new(storetest.Recorder), nil, confirm, request{Op: "read", Accounts: accounts}); err != nil {
			t.Fatal(err)
		}
	}
	if len(uses) != 2 || !reflect.DeepEqual(uses[0], uses[1]) {
		t.Errorf("the owner was shown %+v", uses)
	}
}

// A use the owner did not allow is recorded for the store it named.
func TestDeniedUseIsRecordedForItsStore(t *testing.T) {
	ctx := context.Background()
	log := activity.New(t.TempDir(), func(err error) { t.Error(err) })
	t.Cleanup(func() { log.Remove() })
	deny := func(context.Context, owner.Use) (string, error) {
		return "", &store.Error{Kind: store.KindCancelled, Message: "the owner did not allow it"}
	}
	_, _ = answer(t, ctx, ctx, asking(), log, nil, deny, request{Op: "read", Store: "work", Accounts: []string{"test/ASKS"}, Via: "run"})
	lines, _, err := log.Read(time.Time{}, func(activity.Record) bool { return true })
	if err != nil || len(lines) != 1 || lines[0].Store != "work" || lines[0].Result != "cancelled" {
		t.Errorf("recorded %+v, %v", lines, err)
	}
}

// stopped is a backend whose reads begin as the service stops.
type stopped struct {
	store.Backend
	stop func()
}

func (b stopped) Read(ctx context.Context, accounts []string) (map[string]store.Stored, error) {
	b.stop()
	select {
	case <-ctx.Done():
		return nil, &store.Error{Kind: store.KindCancelled, Message: "cancelled"}
	case <-time.After(100 * time.Millisecond):
		return b.Backend.Read(ctx, accounts)
	}
}

// The service's stop ends no read it accepted, also once the owner allowed
// it: only the question ends with the request, below.
func TestStopEndsNoRead(t *testing.T) {
	for _, account := range []string{"test/PLAIN", "test/ASKS"} {
		stopping, stop := context.WithCancel(context.Background())
		defer stop()
		allow := func(context.Context, owner.Use) (string, error) { return owner.Window, nil }
		r, err := answer(t, stopping, context.Background(), stopped{asking(), stop}, new(storetest.Recorder), nil, allow, request{Op: "read", Accounts: []string{account}})
		if err != nil || len(r.Values) != 1 {
			t.Errorf("a read of %s as the service stopped: %v, with values %v", account, err, r.Values)
		}
	}
}

// The owner is asked only while the request waits for the answer: a client
// that gives up, as on Ctrl-C, and the service's stop end the question, and
// the read is recorded as cancelled.
func TestConfirmationEndsWithTheRequest(t *testing.T) {
	for _, ends := range []string{"client", "service"} {
		t.Run(ends, func(t *testing.T) {
			stopping, stop := context.WithCancel(context.Background())
			defer stop()
			waiting, giveUp := context.WithCancel(context.Background())
			defer giveUp()
			confirm := func(ctx context.Context, _ owner.Use) (string, error) {
				if ends == "client" {
					giveUp()
				} else {
					stop()
				}
				select {
				case <-ctx.Done():
				case <-time.After(3 * time.Second):
					t.Error("the question outlived the request")
				}
				return "", &store.Error{Kind: store.KindCancelled, Message: "cancelled"}
			}
			recorder := new(storetest.Recorder)
			r, err := answer(t, stopping, waiting, asking(), recorder, nil, confirm, request{Op: "read", Accounts: []string{"test/ASKS"}})
			if !store.IsKind(err, store.KindCancelled) || r.Values != nil {
				t.Errorf("answered %v with values %v", err, r.Values)
			}
			if got, want := outcomes(recorder), []string{"read test/ASKS cancelled"}; !slices.Equal(got, want) {
				t.Errorf("recorded %v, want %v", got, want)
			}
		})
	}
}

// Only Maskey's window changes whether an entry asks before use, once the
// owner approves. The service refuses the change to any other client
// without asking the owner, so that no program can ask to end the asking.
func TestOnlyTheWindowChangesAsking(t *testing.T) {
	ctx := context.Background()
	backend := asking()
	recorder := new(storetest.Recorder)
	var reasons []string
	approve := func(_ context.Context, reason string) (string, error) {
		reasons = append(reasons, reason)
		return owner.Dialog, nil
	}
	asks := func() bool {
		items, _ := backend.Items(ctx)
		return items[slices.IndexFunc(items, func(i store.Item) bool { return i.Account == "test/ASKS" })].AskBeforeUse
	}
	change := func(req request) error {
		_, err := answer(t, ctx, ctx, backend, recorder, approve, nil, req)
		return err
	}
	if err := change(request{Op: "ask_off", Account: "test/ASKS"}); !store.IsKind(err, store.KindInvalid) || !asks() || len(reasons) != 0 {
		t.Fatalf("from mk: %v, asks %v, after the owner was asked to %q", err, asks(), reasons)
	}
	if err := change(request{Op: "ask_off", Store: "work", Account: "test/ASKS", Window: true}); err != nil || asks() {
		t.Fatalf("from the window: %v, asks %v", err, asks())
	}
	if err := change(request{Op: "ask_on", Account: "test/ASKS", Window: true}); err != nil || !asks() {
		t.Fatalf("from the window: %v, asks %v", err, asks())
	}
	if want := []string{"stop asking before programs use test/ASKS in the store work", "ask before programs use test/ASKS"}; !slices.Equal(reasons, want) {
		t.Errorf("the owner was asked to %q, want %q", reasons, want)
	}
	if got, want := outcomes(recorder), []string{"ask_off test/ASKS ok", "ask_on test/ASKS ok"}; !slices.Equal(got, want) {
		t.Errorf("recorded %v, want %v", got, want)
	}
}

// A process that reads the Keychain itself leaves a read of entries that ask
// before use to the service, with the command it runs and where, and keeps
// reading the others itself. Without the service, the read fails with the
// service's error, which names what to fix.
func TestClientLeavesEntriesThatAskToTheService(t *testing.T) {
	ctx := context.Background()
	var uses []owner.Use
	confirm := func(_ context.Context, use owner.Use) (string, error) {
		uses = append(uses, use)
		return owner.Window, nil
	}
	inService := new(storetest.Recorder)
	path, _, _ := startTestRegistry(t, only{asking()}, inService, nil, nil, confirm, notReplaced)
	direct := asking()
	inClient := new(storetest.Recorder)
	client := New(direct, inClient, nil, true)
	client.path = path
	if values, err := client.Read(ctx, []string{"test/ASKS", "test/PLAIN"}); err != nil || len(values) != 2 {
		t.Fatalf("read: %v, %v", values, err)
	}
	if value, err := client.Get(ctx, "test/ASKS"); err != nil || string(value) != "test/ASKS" {
		t.Fatalf("get: %q, %v", value, err)
	}
	if values, err := client.Read(ctx, []string{"test/PLAIN"}); err != nil || len(values) != 1 {
		t.Fatalf("read of an entry that does not ask: %v, %v", values, err)
	}
	dir, _ := os.Getwd()
	if len(uses) != 2 || !slices.Equal(uses[0].Entries, []string{"test/ASKS"}) || !slices.Equal(uses[0].Command, os.Args[1:]) || uses[0].Dir != dir || uses[0].Store != "icloud" {
		t.Errorf("the owner was asked %+v", uses)
	}
	if got, want := outcomes(inService), []string{"read test/ASKS ok", "read test/PLAIN ok", "get test/ASKS ok"}; !slices.Equal(got, want) {
		t.Errorf("the service recorded %v, want %v", got, want)
	}
	if got, want := outcomes(inClient), []string{"read test/PLAIN ok"}; !slices.Equal(got, want) {
		t.Errorf("the client recorded %v, want %v", got, want)
	}

	// Also for a client that cannot write the record, which asks the
	// service first and records nothing.
	for _, test := range []struct {
		recordable bool
		records    []string
	}{{true, []string{"read test/ASKS unavailable"}}, {false, nil}} {
		inClient = new(storetest.Recorder)
		client = New(direct, inClient, nil, test.recordable)
		client.path = filepath.Join(t.TempDir(), "missing.sock")
		if _, err := client.Read(ctx, []string{"test/ASKS"}); err == nil || err.Error() != unavailable().Error() {
			t.Fatalf("without the service: %v", err)
		}
		if got := outcomes(inClient); !slices.Equal(got, test.records) {
			t.Errorf("without the service the client recorded %v, want %v", got, test.records)
		}
	}
}

// deadlines is a connection that keeps the deadlines it was given.
type deadlines struct {
	net.Conn
	set []time.Time
}

func (d *deadlines) SetDeadline(t time.Time) error {
	d.set = append(d.set, t)
	return d.Conn.SetDeadline(t)
}

// A read has the time of any request, at both ends, until the service says
// that it asks the owner, and from then more than the owner has: a service
// that does not answer holds no read of an entry that does not ask for as
// long as a person may take.
func TestReadWaitsLongerOnlyForTheOwner(t *testing.T) {
	ctx := context.Background()
	allow := func(context.Context, owner.Use) (string, error) { return owner.Window, nil }
	for _, test := range []struct {
		account string
		asks    bool
	}{{"test/PLAIN", false}, {"test/ASKS", true}} {
		client, server := net.Pipe()
		ends := []*deadlines{{Conn: client}, {Conn: server}}
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer server.Close()
			serveRequest(ctx, ends[1], nil, only{asking()}, new(storetest.Recorder), nil, nil, allow)
		}()
		started := time.Now()
		_, err := exchange(ctx, ends[0], request{Op: "read", Accounts: []string{test.account}})
		client.Close()
		<-done
		if err != nil {
			t.Fatal(err)
		}
		for i, end := range ends {
			last := end.set[len(end.set)-1].Sub(started)
			if test.asks != (last > owner.DialogWait) || last > askingTimeout+time.Second || last < requestTimeout {
				t.Errorf("a read of %s: end %d waits %v at the last", test.account, i, last)
			}
		}
	}
}

// The window's client asks the service for the change, and no client
// changes it past the owner.
func TestClientChangesAskingOnlyThroughService(t *testing.T) {
	ctx := context.Background()
	backend := asking()
	approve := func(context.Context, string) (string, error) { return owner.Dialog, nil }
	path, _, _ := startTestService(t, backend, new(storetest.Recorder), nil, approve, notReplaced)
	ref := store.Ref{Namespace: "test", Name: "PLAIN"}
	for _, test := range []struct {
		client *Client
		asks   bool
	}{
		{NewRemote(workStore, new(storetest.Recorder), nil, true), false},
		{NewWindowRemote(workStore, new(storetest.Recorder), nil, true), true},
	} {
		test.client.path = path
		err := test.client.ChangeAsk(ctx, ref, true)
		items, _ := backend.Items(ctx)
		asks := items[slices.IndexFunc(items, func(i store.Item) bool { return i.Account == "test/PLAIN" })].AskBeforeUse
		if (err == nil) != test.asks || asks != test.asks {
			t.Errorf("window=%v: %v, asks %v", test.client.window, err, asks)
		}
		if err := test.client.SetAskBeforeUse(ctx, "test/PLAIN", "", false); !store.IsKind(err, store.KindInvalid) {
			t.Errorf("window=%v: a change past the owner: %v", test.client.window, err)
		}
	}
}
