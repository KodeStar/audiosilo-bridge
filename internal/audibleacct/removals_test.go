package audibleacct

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/link"
	"github.com/kodestar/audiosilo-bridge/internal/secrets"
	"github.com/kodestar/audiosilo-bridge/internal/store"
)

func (e *env) reopen(t *testing.T) {
	t.Helper()
	if err := e.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), filepath.Join(e.data, store.FileName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	opts := e.m.o
	opts.DB = db
	e.db, e.m = db, New(opts)
}

// retry is the heartbeat's turn at the pending removals.
func (e *env) retry() { e.m.RetryRemoval(context.Background(), e.srv) }

// pairElsewhere pairs e with another server since: the accounts signed in so
// far stay mapped on the first, so a removal owed on this pairing (a failed
// sign-in again's copy) is one its heartbeat sends.
func (e *env) pairElsewhere() { e.srv.serverID, e.srv.pairing = "srv-2", "pairing-2" }

// failingSignIn fails every sign-in's store write.
type failingSignIn struct{ Store }

func (failingSignIn) SignInAudibleAccount(context.Context, store.AudibleAccount, time.Time) error {
	return errors.New("could not record the sign-in")
}

// noPendingRemoval fails t when any removal is still owed on e's pairing.
func (e *env) noPendingRemoval(t *testing.T) {
	t.Helper()
	if r, err := e.db.NextAudibleRemoval(context.Background(), e.srv.PairingID(), time.Now().AddDate(10, 0, 0)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("removal still pending: %+v, %v", r, err)
	}
}

// A temporary failure removes the account and the device once. Both the
// retry time and the retry count survive a restart, including Retry-After.
func TestRemovalBackoffAcrossRestart(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	now := time.Now()
	e.m.o.Now = func() time.Time { return now }
	a := e.signIn(t)
	e.srv.delErr = errors.New("connection refused")
	warning, err := e.m.Remove(ctx, e.srv, a.ID)
	if err != nil || !strings.Contains(warning, "try again") {
		t.Fatalf("remove = %q, %v", warning, err)
	}
	if _, err := e.m.Account(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("local account after removal: %v", err)
	}
	e.reopen(t)
	retry := func(want int) {
		t.Helper()
		e.retry()
		if len(e.srv.deleted) != want {
			t.Fatalf("at %s: DELETE calls = %v, want %d", now, e.srv.deleted, want)
		}
	}
	retry(1)
	now = now.Add(time.Minute)
	e.srv.delErr = &link.APIError{Status: http.StatusServiceUnavailable}
	retry(2)
	now = now.Add(time.Minute)
	retry(2)
	now = now.Add(time.Minute)
	e.srv.delErr = &link.APIError{Status: http.StatusTooManyRequests, RetryAfter: 3 * time.Hour, RetryAfterSet: true}
	retry(3)
	now = now.Add(3*time.Hour - time.Second)
	retry(3)
	now = now.Add(time.Second)
	e.srv.delErr = nil
	retry(4)
	e.noPendingRemoval(t)
	if len(e.svc.deregistered) != 1 {
		t.Fatalf("Amazon deregistrations = %v", e.svc.deregistered)
	}
}

// The server's answers end a removal: its 404 unknown_account (link answers
// it nil, as a success) and a refusal; a bare 404 (a proxy's, bridge#158) is
// no answer of the server's, so the removal stays owed.
func TestRemovalTerminalAnswers(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		refused bool
	}{
		{"missing", nil, false},
		{"forbidden", &link.APIError{Status: http.StatusForbidden}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			ctx := t.Context()
			a := e.signIn(t)
			e.srv.delErr = &link.APIError{Status: http.StatusBadGateway}
			if _, err := e.m.Remove(ctx, e.srv, a.ID); err != nil {
				t.Fatal(err)
			}
			e.srv.delErr = tc.err
			e.m.o.Now = func() time.Time { return time.Now().Add(24 * time.Hour) }
			e.retry()
			e.retry()
			if len(e.srv.deleted) != 2 || strings.Contains(e.logs.String(), "server refused account removal") != tc.refused {
				t.Fatalf("DELETE calls: %v, logs: %s", e.srv.deleted, e.logs)
			}
			e.noPendingRemoval(t)
		})
	}
}

// A bare 404 (a proxy in front of a restarting server, no unknown_account
// code: link returns it as an APIError) leaves the removal owed, and the next
// due heartbeat sends it again (bridge#158).
func TestRemovalBare404StaysOwed(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	now := time.Now()
	e.m.o.Now = func() time.Time { return now }
	a := e.signIn(t)
	e.srv.delErr = &link.APIError{Status: http.StatusNotFound, Message: "Not Found"}
	warning, err := e.m.Remove(ctx, e.srv, a.ID)
	if err != nil || !strings.Contains(warning, "will try again") {
		t.Fatalf("remove = %q, %v", warning, err)
	}
	if r, err := e.db.NextAudibleRemoval(ctx, e.srv.PairingID(), now.Add(time.Hour)); err != nil || r.Account != a.ID {
		t.Fatalf("owed removal = %+v, %v", r, err)
	}
	e.srv.delErr = nil
	now = now.Add(time.Hour)
	e.retry()
	if len(e.srv.deleted) != 2 {
		t.Fatalf("DELETEs %v, want the retry's too", e.srv.deleted)
	}
	e.noPendingRemoval(t)
}

// A removal the server never confirmed never holds up a sign-in again of the
// same Amazon account, and its late DELETE can't reach it: the re-add gets a
// fresh id, and the old one's DELETE goes on until the server answers it.
func TestReaddWhileRemovalPendingGetsAFreshID(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	now := time.Now()
	e.m.o.Now = func() time.Time { return now }
	a := e.signIn(t)
	e.srv.delErr = &link.APIError{Status: http.StatusBadGateway}
	if _, err := e.m.Remove(ctx, e.srv, a.ID); err != nil {
		t.Fatal(err)
	}
	// The server takes the mapping but still fails the DELETE.
	again := e.signIn(t)
	if again.ID == a.ID || again.CustomerHash != a.CustomerHash {
		t.Fatalf("re-add = %+v, removed %s", again, a.ID)
	}
	now = now.Add(time.Hour)
	e.retry()
	e.srv.delErr = nil
	now = now.Add(time.Hour)
	e.retry()
	if got := e.srv.deleted; len(got) != 3 || got[0] != a.ID || got[1] != a.ID || got[2] != a.ID {
		t.Fatalf("DELETEs %v, want three of %s", got, a.ID)
	}
	if _, ok := e.srv.put[again.ID]; !ok || len(e.srv.put) != 1 {
		t.Fatalf("server accounts %v, want only %s", e.srv.put, again.ID)
	}
	e.noPendingRemoval(t)
}

// The heartbeat's retry takes no lock: a sign-in waiting on a slow server
// never holds it up.
func TestRetryRemovalDoesNotWaitForASignIn(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	a := e.signIn(t)
	e.srv.delErr = errors.New("lost response")
	if _, err := e.m.Remove(ctx, e.srv, a.ID); err != nil {
		t.Fatal(err)
	}
	e.srv.delErr = nil
	e.m.o.Now = func() time.Time { return time.Now().Add(time.Hour) }
	reached, release := e.holdPut(t)
	result := make(chan error, 1)
	go func() {
		_, err := e.trySignIn()
		result <- err
	}()
	reached("re-add")
	retried := make(chan struct{})
	go func() {
		e.retry()
		close(retried)
	}()
	select {
	case <-retried:
	case <-time.After(10 * time.Second):
		release()
		t.Fatal("the heartbeat waited for the in-flight sign-in")
	}
	release()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	e.noPendingRemoval(t)
}

// Only the pairing that recorded a removal sends it: a heartbeat on another
// pairing (an unpair and a pairing since) drops it unsent.
func TestRetryRemovalDropsAnEndedPairingsRemovals(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	a := e.signIn(t)
	e.srv.delErr = errors.New("unreachable")
	if _, err := e.m.Remove(ctx, e.srv, a.ID); err != nil {
		t.Fatal(err)
	}
	e.srv.delErr = nil
	e.srv.pairing = "pairing-2"
	e.m.o.Now = func() time.Time { return time.Now().Add(time.Hour) }
	e.retry()
	if len(e.srv.deleted) != 1 || !strings.Contains(e.logs.String(), "ended pairing") {
		t.Fatalf("DELETEs %v, logs %s", e.srv.deleted, e.logs)
	}
	e.srv.pairing = ""
	e.noPendingRemoval(t)
}

func TestRemovalOnAnotherServerIsLocalOnly(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	a := e.signIn(t)
	e.srv.serverID = "another-server"
	warning, err := e.m.Remove(ctx, e.srv, a.ID)
	if err != nil || !strings.Contains(warning, "isn't paired") || len(e.srv.deleted) != 0 {
		t.Fatalf("remove on other server = %q, %v, DELETEs %v", warning, err, e.srv.deleted)
	}
	if _, err := e.m.Account(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("local account: %v", err)
	}
	e.noPendingRemoval(t)
}

type failingLocalRemoval struct{ Store }

func (failingLocalRemoval) DeleteAudibleAccount(context.Context, string, string) error {
	return errors.New("could not write local removal")
}

func TestLocalRemovalFailureKeepsSignIn(t *testing.T) {
	e := newEnv(t)
	a := e.signIn(t)
	name := secrets.AudibleName(a.ID)
	raw, err := e.vault.Get(name)
	if err != nil || raw == "" {
		t.Fatal("missing fixture sign-in")
	}
	e.m.o.DB = failingLocalRemoval{e.db}
	if _, err := e.m.Remove(t.Context(), e.srv, a.ID); err == nil {
		t.Fatal("local removal unexpectedly succeeded")
	}
	if kept, err := e.vault.Get(name); err != nil || kept != raw {
		t.Fatal("did not restore the sign-in after a local write failure")
	}
	if len(e.srv.deleted) != 0 || len(e.svc.deregistered) != 0 {
		t.Fatal("removed on the server or Amazon after a local failure")
	}
}

// An account recorded while the pairing's server id wasn't known yet (its
// server_id empty) is still removed on the paired server, as before.
func TestRemovalWithoutAServerIDGoesToThePairedServer(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	a := e.signIn(t)
	a.ServerID = ""
	if err := e.db.MapAudibleAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	if warning, err := e.m.Remove(ctx, e.srv, a.ID); err != nil || warning != "" || len(e.srv.deleted) != 1 {
		t.Fatalf("remove = %q, %v, DELETEs %v", warning, err, e.srv.deleted)
	}
	e.noPendingRemoval(t)
}

// Remove's own DELETE, still on its way, is never sent a second time by the
// heartbeat its removal kicks (the removal is owed and due from the delete
// transaction on).
func TestRetryRemovalSkipsADeleteOnItsWay(t *testing.T) {
	e := newEnv(t)
	a := e.signIn(t)
	reached, release := make(chan struct{}), make(chan struct{})
	e.srv.onDelete = func() {
		close(reached)
		<-release
	}
	removed := make(chan error, 1)
	go func() {
		_, err := e.m.Remove(context.Background(), e.srv, a.ID)
		removed <- err
	}()
	<-reached
	e.srv.mu.Lock()
	e.srv.onDelete = nil
	e.srv.mu.Unlock()
	e.retry()
	close(release)
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	if len(e.srv.deleted) != 1 {
		t.Fatalf("DELETEs %v, want Remove's alone", e.srv.deleted)
	}
	e.noPendingRemoval(t)
}

// A link that doesn't know its server's id yet can't tell another server's
// account from its own: the removal goes to the paired server, as before.
func TestRemovalWhileTheServerIDIsUnknownGoesToThePairedServer(t *testing.T) {
	e := newEnv(t)
	a := e.signIn(t)
	e.srv.noServerID = true
	if warning, err := e.m.Remove(t.Context(), e.srv, a.ID); err != nil || warning != "" || len(e.srv.deleted) != 1 {
		t.Fatalf("remove = %q, %v, DELETEs %v", warning, err, e.srv.deleted)
	}
	e.noPendingRemoval(t)
}

// A refusal ends the removal, and the page hears the server may still list
// the account (it isn't tried again).
func TestRefusedRemovalSaysTheServerMayStillListIt(t *testing.T) {
	e := newEnv(t)
	a := e.signIn(t)
	e.srv.delErr = &link.APIError{Status: http.StatusForbidden}
	warning, err := e.m.Remove(t.Context(), e.srv, a.ID)
	if err != nil || !strings.Contains(warning, "may still list the account") || strings.Contains(warning, "try again") {
		t.Fatalf("remove = %q, %v", warning, err)
	}
	e.noPendingRemoval(t)
}

// A retry cut short by the Bridge stopping leaves the removal as it was: due
// at the next start, its failed attempts not counted up.
func TestRetryCutShortByAStopStaysDue(t *testing.T) {
	e := newEnv(t)
	a := e.signIn(t)
	e.srv.delErr = errors.New("unreachable")
	if _, err := e.m.Remove(t.Context(), e.srv, a.ID); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	e.m.o.Now = func() time.Time { return later }
	ctx, cancel := context.WithCancel(context.Background())
	e.srv.onDelete = cancel
	e.m.RetryRemoval(ctx, e.srv)
	r, err := e.db.NextAudibleRemoval(context.Background(), e.srv.PairingID(), later)
	if err != nil || r.Attempts != 1 {
		t.Fatalf("after a stopped retry = %+v, %v", r, err)
	}
}

// A refused token doesn't end the pairing (the Bridge tries it again until an
// unpair), so the removal stays owed and goes once the token works again.
func TestRemovalOutlivesARefusedToken(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	a := e.signIn(t)
	e.srv.delErr = link.ErrUnauthorized
	if warning, err := e.m.Remove(ctx, e.srv, a.ID); err != nil || !strings.Contains(warning, "try again") {
		t.Fatalf("remove = %q, %v", warning, err)
	}
	e.srv.delErr = nil
	e.m.o.Now = func() time.Time { return time.Now().Add(time.Hour) }
	e.retry()
	if len(e.srv.deleted) != 2 || e.srv.deleted[1] != a.ID {
		t.Fatalf("DELETEs %v", e.srv.deleted)
	}
	e.noPendingRemoval(t)
}

// A failed sign-in's new account, recorded on the server before the failure,
// is owed a DELETE like a removed one: one the server doesn't answer goes
// again on the heartbeat until it does.
func TestFailedSignInsServerRemovalIsRetried(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	now := time.Now()
	e.m.o.Now = func() time.Time { return now }
	e.srv.putErr = errors.New("lost response")
	e.srv.delErr = errors.New("connection refused")
	if _, err := e.trySignIn(); err == nil {
		t.Fatal("a sign-in the server never answered succeeded")
	}
	if list, _ := e.m.Accounts(ctx); len(list) != 0 || len(e.srv.deleted) != 1 {
		t.Fatalf("accounts %+v, DELETEs %v", list, e.srv.deleted)
	}
	id := e.srv.deleted[0]
	r, err := e.db.NextAudibleRemoval(ctx, e.srv.PairingID(), now.Add(time.Minute))
	if err != nil || r.Account != id || r.Attempts != 1 {
		t.Fatalf("owed removal = %+v, %v", r, err)
	}
	e.srv.putErr, e.srv.delErr = nil, nil
	now = now.Add(time.Minute)
	e.retry()
	if got := e.srv.deleted; len(got) != 2 || got[1] != id {
		t.Fatalf("DELETEs %v, want two of %s", got, id)
	}
	e.noPendingRemoval(t)
}

// An owed removal the server keeps failing is given up, with a warning, at
// its maxRemovalAttempts-th failure rather than retried for good.
func TestRemovalGivenUpAfterMaxAttempts(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	now := time.Now()
	e.m.o.Now = func() time.Time { return now }
	a := e.signIn(t)
	e.srv.delErr = &link.APIError{Status: http.StatusBadGateway}
	if _, err := e.m.Remove(ctx, e.srv, a.ID); err != nil {
		t.Fatal(err)
	}
	for range maxRemovalAttempts - 3 {
		if err := e.db.DeferAudibleRemoval(ctx, a.ID, now); err != nil {
			t.Fatal(err)
		}
	}
	e.retry()
	if r, err := e.db.NextAudibleRemoval(ctx, e.srv.PairingID(), now.AddDate(1, 0, 0)); err != nil || r.Attempts != maxRemovalAttempts-1 {
		t.Fatalf("owed removal before the last attempt = %+v, %v", r, err)
	}
	now = now.Add(24 * time.Hour)
	e.retry()
	if len(e.srv.deleted) != 3 || !strings.Contains(e.logs.String(), "giving up on a pending removal") {
		t.Fatalf("DELETE calls: %v, logs: %s", e.srv.deleted, e.logs)
	}
	e.noPendingRemoval(t)
}

// bridge#158: a sign-in again that fails while the account is mapped on
// another server removes the copy it put on the paired server (the earlier
// mapping is the other server's: nothing to put back here), and the removal
// stays owed while that server doesn't answer. Mapping the account onto the
// paired server then ends the owed removal: its late DELETE would remove the
// account just mapped.
func TestFailedSignInAgainOnAnotherServerRemovesItsCopy(t *testing.T) {
	e := newEnv(t)
	a := e.signIn(t)
	e.pairElsewhere()
	e.m.o.DB = failingSignIn{e.db}
	e.srv.delErr = &link.APIError{Status: http.StatusBadGateway}
	st, _ := e.m.Start("us")
	if _, err := e.m.Finish(t.Context(), e.srv, Finish{Login: st.Login,
		RedirectURL: "https://www.amazon.com/ap/maplanding?openid.oa2.authorization_code=" + stubCode, Mapping: mapping()}); err == nil {
		t.Fatal("the sign-in was kept")
	}
	if len(e.srv.deleted) != 1 || e.srv.deleted[0] != a.ID {
		t.Fatalf("DELETEs %v, want the paired server's copy of %s removed", e.srv.deleted, a.ID)
	}
	if kept, err := e.m.Account(t.Context(), a.ID); err != nil || kept.ServerID != "srv-1" {
		t.Fatalf("the account = %+v, %v; want it still the first server's", kept, err)
	}
	if r, err := e.db.NextAudibleRemoval(t.Context(), "pairing-2", time.Now().AddDate(1, 0, 0)); err != nil || r.Account != a.ID {
		t.Fatalf("owed removal = %+v, %v", r, err)
	}

	// Mapped onto the paired server now: the owed DELETE is over.
	e.m.o.DB, e.srv.delErr = e.db, nil
	if _, err := e.m.Map(t.Context(), e.srv, a.ID, mapping()); err != nil {
		t.Fatal(err)
	}
	// Ended by the mapping itself, not by the retry's check below.
	e.noPendingRemoval(t)
	e.m.o.Now = func() time.Time { return time.Now().AddDate(1, 0, 0) }
	e.retry()
	if len(e.srv.deleted) != 1 {
		t.Fatalf("DELETEs %v after mapping the account here, want none more", e.srv.deleted)
	}
	if _, ok := e.srv.put[a.ID]; !ok {
		t.Fatal("the account's mapping is gone from the paired server")
	}
	e.noPendingRemoval(t)
}

// An account recorded before its server's id was known is the paired
// server's, as Remove takes it: a failed sign-in again puts its earlier
// mapping back there rather than removing the account (and its titles).
func TestFailedSignInAgainKeepsAnAccountOfNoKnownServer(t *testing.T) {
	e := newEnv(t)
	e.srv.noServerID = true
	a := e.signIn(t)
	if a.ServerID != "" {
		t.Fatalf("the account's server = %q, want none known", a.ServerID)
	}
	e.srv.noServerID = false
	e.m.o.DB = failingSignIn{e.db}
	st, _ := e.m.Start("us")
	if _, err := e.m.Finish(t.Context(), e.srv, Finish{Login: st.Login,
		RedirectURL: "https://www.amazon.com/ap/maplanding?openid.oa2.authorization_code=" + stubCode,
		Mapping:     Mapping{UserID: 4, UserName: "Sam", LibraryID: 2, Policy: "all"}}); err == nil {
		t.Fatal("the sign-in was kept")
	}
	if len(e.srv.deleted) != 0 {
		t.Fatalf("DELETEs %v, want the earlier mapping put back", e.srv.deleted)
	}
	if in := e.srv.put[a.ID]; in.UserID != 3 || in.LibraryID != 1 {
		t.Fatalf("the server keeps %+v, want the earlier mapping", in)
	}
	e.noPendingRemoval(t)
}

// A mapping's PUT waits for a DELETE of the account already on its way (a
// heartbeat's retry), so the DELETE never lands after it.
func TestMappingWaitsForADeleteOnItsWay(t *testing.T) {
	e := newEnv(t)
	a := e.signIn(t)
	e.pairElsewhere()
	if err := e.db.OweAudibleRemoval(t.Context(), a.ID, e.srv.PairingID()); err != nil {
		t.Fatal(err)
	}
	reached, release := make(chan struct{}), make(chan struct{})
	e.srv.onDelete = func() {
		close(reached)
		<-release
	}
	go e.retry()
	<-reached
	e.srv.mu.Lock()
	e.srv.onDelete = nil
	e.srv.mu.Unlock()
	mapped := make(chan error, 1)
	go func() {
		_, err := e.m.Map(context.Background(), e.srv, a.ID, mapping())
		mapped <- err
	}()
	select {
	case err := <-mapped:
		t.Fatalf("the mapping went while the DELETE was on its way: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-mapped; err != nil {
		t.Fatal(err)
	}
	if _, ok := e.srv.put[a.ID]; !ok {
		t.Fatal("the mapping isn't on the server after the DELETE")
	}
}

// A failed sign-in's removal (removeUnkept) waits for a heartbeat's DELETE of
// the account already on its way: marked unchecked, its own end would clear
// the mark under that DELETE, and a mapping's PUT could then go before it
// lands.
func TestRemoveUnkeptWaitsForADeleteOnItsWay(t *testing.T) {
	e := newEnv(t)
	a := e.signIn(t)
	e.pairElsewhere()
	if err := e.db.OweAudibleRemoval(t.Context(), a.ID, e.srv.PairingID()); err != nil {
		t.Fatal(err)
	}
	reached, release := make(chan struct{}), make(chan struct{})
	e.srv.onDelete = func() {
		close(reached)
		<-release
	}
	retried := make(chan struct{})
	go func() { defer close(retried); e.retry() }()
	<-reached
	e.srv.mu.Lock()
	e.srv.onDelete = nil
	e.srv.mu.Unlock()
	removed := make(chan struct{})
	go func() { defer close(removed); e.m.removeUnkept(context.Background(), e.srv, a.ID) }()
	select {
	case <-removed:
		t.Fatal("the rollback's DELETE went while another was on its way")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-retried
	<-removed
	if len(e.srv.deleted) != 2 {
		t.Fatalf("DELETEs %v, want the retry's then the rollback's", e.srv.deleted)
	}
	e.noPendingRemoval(t)
}

// Remove's DELETE waits for a heartbeat's DELETE of the account already on
// its way (an earlier owed removal's): marked unchecked, that retry's end
// would clear the mark under Remove's DELETE, and its answer the removal
// Remove owes.
func TestRemoveWaitsForADeleteOnItsWay(t *testing.T) {
	e := newEnv(t)
	a := e.signIn(t)
	e.pairElsewhere()
	if err := e.db.OweAudibleRemoval(t.Context(), a.ID, e.srv.PairingID()); err != nil {
		t.Fatal(err)
	}
	reached, release := make(chan struct{}), make(chan struct{})
	e.srv.onDelete = func() {
		close(reached)
		<-release
	}
	retried := make(chan struct{})
	go func() { defer close(retried); e.retry() }()
	<-reached
	e.srv.mu.Lock()
	e.srv.onDelete = nil
	e.srv.mu.Unlock()
	// The account on the paired server now, so Remove DELETEs it there too
	// (written directly: a mapping waits for the retry's mark).
	a.ServerID = e.srv.ServerID()
	if err := e.db.MapAudibleAccount(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	removed := make(chan error, 1)
	go func() {
		_, err := e.m.Remove(context.Background(), e.srv, a.ID)
		removed <- err
	}()
	select {
	case err := <-removed:
		t.Fatalf("Remove went while a DELETE was on its way: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-retried
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	if len(e.srv.deleted) != 2 {
		t.Fatalf("DELETEs %v, want the retry's then Remove's", e.srv.deleted)
	}
	e.noPendingRemoval(t)
}

// failingClear fails every ClearAudibleRemoval, and runs inMap (a heartbeat
// landing between a mapping's PUT and its store write) before each
// MapAudibleAccount.
type failingClear struct {
	Store
	inMap func()
}

func (failingClear) ClearAudibleRemoval(context.Context, string) error {
	return errors.New("could not clear the removal")
}

func (s failingClear) MapAudibleAccount(ctx context.Context, a store.AudibleAccount) error {
	s.inMap()
	return s.Store.MapAudibleAccount(ctx, a)
}

// A removal owed when the account is mapped onto the paired server never goes
// after the mapping's PUT: not from a heartbeat between the PUT and the store
// write, nor from one after it, even when the store can't clear a removal on
// its own (the write that records the mapping ends it).
func TestMappingEndsAnOwedRemovalWithItsStoreWrite(t *testing.T) {
	e := newEnv(t)
	a := e.signIn(t)
	e.pairElsewhere()
	if err := e.db.OweAudibleRemoval(t.Context(), a.ID, e.srv.PairingID()); err != nil {
		t.Fatal(err)
	}
	e.m.o.DB = failingClear{Store: e.db, inMap: e.retry}
	if _, err := e.m.Map(t.Context(), e.srv, a.ID, mapping()); err != nil {
		t.Fatal(err)
	}
	e.retry()
	if len(e.srv.deleted) != 0 {
		t.Fatalf("DELETEs %v after mapping the account here, want none", e.srv.deleted)
	}
	if _, ok := e.srv.put[a.ID]; !ok {
		t.Fatal("the account's mapping is gone from the paired server")
	}
	e.noPendingRemoval(t)
}

// mapInRetry runs inNext (a mapping landing between a heartbeat's read of the
// removal due and its mark) after the first NextAudibleRemoval.
type mapInRetry struct {
	Store
	inNext func()
}

func (s *mapInRetry) NextAudibleRemoval(ctx context.Context, pairing string, now time.Time) (store.AudibleRemoval, error) {
	r, err := s.Store.NextAudibleRemoval(ctx, pairing, now)
	if f := s.inNext; f != nil {
		s.inNext = nil
		f()
	}
	return r, err
}

// A heartbeat that read an owed removal just before the account was mapped
// onto the paired server sends no DELETE: it reads the removal and its account
// again once its mark is on, and the mapping's store write ended the removal
// (the account now mapped here would end it unsent too).
func TestRetryReadsTheRemovalAgainUnderItsMark(t *testing.T) {
	e := newEnv(t)
	a := e.signIn(t)
	e.pairElsewhere()
	if err := e.db.OweAudibleRemoval(t.Context(), a.ID, e.srv.PairingID()); err != nil {
		t.Fatal(err)
	}
	s := &mapInRetry{Store: e.db}
	s.inNext = func() {
		if _, err := e.m.Map(t.Context(), e.srv, a.ID, mapping()); err != nil {
			t.Error(err)
		}
	}
	e.m.o.DB = s
	e.retry()
	if len(e.srv.deleted) != 0 {
		t.Fatalf("DELETEs %v after mapping the account here, want none", e.srv.deleted)
	}
	if _, ok := e.srv.put[a.ID]; !ok {
		t.Fatal("the account's mapping is gone from the paired server")
	}
	e.noPendingRemoval(t)
}

// The read again under the mark on its own: a removal answered between a
// heartbeat's read and its mark (another heartbeat's DELETE) is not sent again,
// though its account is still another server's (so the account check above
// would let it go).
func TestRetryReadsAnAnsweredRemovalAgainUnderItsMark(t *testing.T) {
	e := newEnv(t)
	a := e.signIn(t)
	e.pairElsewhere()
	if err := e.db.OweAudibleRemoval(t.Context(), a.ID, e.srv.PairingID()); err != nil {
		t.Fatal(err)
	}
	s := &mapInRetry{Store: e.db}
	s.inNext = func() {
		if err := e.db.ClearAudibleRemoval(t.Context(), a.ID); err != nil {
			t.Error(err)
		}
	}
	e.m.o.DB = s
	e.retry()
	if len(e.srv.deleted) != 0 {
		t.Fatalf("DELETEs %v of a removal already answered, want none", e.srv.deleted)
	}
}

// A mapping whose page goes away once its PUT is through is still recorded
// here, ending the removal owed: a store write cut short would leave the next
// heartbeat to DELETE the account just mapped on the server.
func TestMappingCancelledAfterItsPutIsKept(t *testing.T) {
	e := newEnv(t)
	a := e.signIn(t)
	e.pairElsewhere()
	if err := e.db.OweAudibleRemoval(t.Context(), a.ID, e.srv.PairingID()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e.srv.onPut = cancel
	if _, err := e.m.Map(ctx, e.srv, a.ID, mapping()); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	e.srv.onPut = nil
	e.retry()
	if len(e.srv.deleted) != 0 {
		t.Fatalf("DELETEs %v after mapping the account here, want none", e.srv.deleted)
	}
	e.noPendingRemoval(t)
}

// bridge#158: a removal left owed for an account mapped on the paired server
// (none should be: the mapping's store write ends it) ends unsent on the
// heartbeat: its DELETE would take the account's mapping. One of no known
// server is the paired server's on a link of no known id too.
func TestRetryEndsALeftoverRemovalOfAnAccountMappedHere(t *testing.T) {
	for _, tc := range []struct {
		name       string
		noServerID bool // recorded before the server's id was known
		retryNoID  bool // retried on a link that doesn't know it yet either
	}{{"mapped here", false, false}, {"no known server", true, false}, {"no known server, link of no id", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.srv.noServerID = tc.noServerID
			a := e.signIn(t)
			e.srv.noServerID = tc.retryNoID
			if err := e.db.OweAudibleRemoval(t.Context(), a.ID, e.srv.PairingID()); err != nil {
				t.Fatal(err)
			}
			e.retry()
			if len(e.srv.deleted) != 0 {
				t.Fatalf("DELETEs %v of an account mapped on the paired server, want none", e.srv.deleted)
			}
			if _, ok := e.srv.put[a.ID]; !ok {
				t.Fatal("the account's mapping is gone from the paired server")
			}
			e.noPendingRemoval(t)
		})
	}
}

// bridge#192: a heartbeat's retry on a link that doesn't know its server's id
// yet (started before learnServerID kept it) can't tell whether an account
// mapped on a known server is the paired one's. A failed sign-in again's
// removal of the copy on the paired server, due again after a 502, stays
// owed rather than ending as an account mapped here, and the next retry, on
// the link that knows the id, sends it.
func TestRetryOnALinkOfNoIDKeepsARemovalOwedOnAKnownServer(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	now := time.Now()
	e.m.o.Now = func() time.Time { return now }
	a := e.signIn(t)
	e.pairElsewhere()
	e.m.o.DB = failingSignIn{e.db}
	e.srv.delErr = &link.APIError{Status: http.StatusBadGateway}
	if _, err := e.trySignIn(); err == nil {
		t.Fatal("the sign-in was kept")
	}
	e.m.o.DB, e.srv.delErr = e.db, nil
	owed := func(want int) {
		t.Helper()
		r, err := e.db.NextAudibleRemoval(ctx, e.srv.PairingID(), now.AddDate(1, 0, 0))
		if err != nil || r.Account != a.ID || r.Attempts != 1 || len(e.srv.deleted) != want {
			t.Fatalf("owed removal = %+v, %v; DELETEs %v, want %d", r, err, e.srv.deleted, want)
		}
	}
	owed(1)

	now = now.Add(time.Minute) // the backoff's end: due again
	e.srv.noServerID = true
	e.retry()
	owed(1)

	e.srv.noServerID = false
	e.retry()
	if got := e.srv.deleted; len(got) != 2 || got[1] != a.ID {
		t.Fatalf("DELETEs %v, want the copy of %s removed", got, a.ID)
	}
	if kept, err := e.m.Account(ctx, a.ID); err != nil || kept.ServerID != "srv-1" {
		t.Fatalf("the account = %+v, %v; want it still the first server's", kept, err)
	}
	e.noPendingRemoval(t)
}

// bridge#158 and #192 together: a leftover removal of an account mapped on the
// paired server, read on a link that doesn't know the server's id yet, is
// neither sent nor ended there; the next retry, on the link that knows the id,
// ends it unsent.
func TestRetryOnALinkOfNoIDLeavesALeftoverOfAnAccountMappedHere(t *testing.T) {
	e := newEnv(t)
	a := e.signIn(t)
	if err := e.db.OweAudibleRemoval(t.Context(), a.ID, e.srv.PairingID()); err != nil {
		t.Fatal(err)
	}
	e.srv.noServerID = true
	e.retry()
	if r, err := e.db.NextAudibleRemoval(t.Context(), e.srv.PairingID(), time.Now()); err != nil || r.Account != a.ID || r.Attempts != 0 || len(e.srv.deleted) != 0 {
		t.Fatalf("owed removal = %+v, %v; DELETEs %v, want it owed and unsent", r, err, e.srv.deleted)
	}
	e.srv.noServerID = false
	e.retry()
	if len(e.srv.deleted) != 0 {
		t.Fatalf("DELETEs %v of an account mapped on the paired server, want none", e.srv.deleted)
	}
	if _, ok := e.srv.put[a.ID]; !ok {
		t.Fatal("the account's mapping is gone from the paired server")
	}
	e.noPendingRemoval(t)
}

// A removed account's DELETE owed on the paired server goes on a link that
// doesn't know the server's id yet: nothing is kept here to tell apart.
func TestRetryOnALinkOfNoIDSendsARemovedAccountsDelete(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	now := time.Now()
	e.m.o.Now = func() time.Time { return now }
	a := e.signIn(t)
	e.srv.delErr = &link.APIError{Status: http.StatusBadGateway}
	if _, err := e.m.Remove(ctx, e.srv, a.ID); err != nil {
		t.Fatal(err)
	}
	e.srv.delErr, e.srv.noServerID = nil, true
	now = now.Add(time.Minute)
	e.retry()
	if got := e.srv.deleted; len(got) != 2 || got[1] != a.ID {
		t.Fatalf("DELETEs %v, want two of %s", got, a.ID)
	}
	e.noPendingRemoval(t)
}

// A sign-in whose page goes away once the server recorded it is still kept:
// rolled back, its new device would be deregistered and its mapping undone on
// a server that already holds it.
func TestSignInCancelledAfterItsPutIsKept(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e.srv.onPut = cancel
	st, _ := e.m.Start("us")
	if _, err := e.m.Finish(ctx, e.srv, Finish{Login: st.Login,
		RedirectURL: "https://www.amazon.com/ap/maplanding?openid.oa2.authorization_code=" + stubCode,
		Mapping:     mapping()}); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	e.srv.onPut = nil
	list, err := e.m.Accounts(t.Context())
	if err != nil || len(list) != 1 {
		t.Fatalf("accounts %+v, %v; want the sign-in kept", list, err)
	}
	if _, err := e.m.credentials(list[0].ID); err != nil {
		t.Fatalf("the sign-in isn't in the vault: %v", err)
	}
	if len(e.srv.deleted) != 0 || len(e.svc.deregistered) != 0 {
		t.Fatalf("DELETEs %v, deregistered %v; want no rollback", e.srv.deleted, e.svc.deregistered)
	}
	if _, ok := e.srv.put[list[0].ID]; !ok {
		t.Fatal("the account's mapping is gone from the server")
	}
	e.noPendingRemoval(t)
}
