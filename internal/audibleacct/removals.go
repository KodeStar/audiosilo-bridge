package audibleacct

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/link"
	"github.com/kodestar/audiosilo-bridge/internal/store"
)

// RetryRemoval is the heartbeat's turn at the server DELETEs a Remove, or a
// failed sign-in's rollback, still owes (bridge#40), on srv, the link a
// heartbeat just went through on. It drops the removals of an ended pairing
// (theirs to send, never another server's) and sends one that is due, unless
// a call of its account is already on its way (a Remove's DELETE, a
// rollback's, an earlier retry's, or a mapping's PUT: sending), read again
// once marked, so a mapping that ended it meanwhile goes unharmed, ended
// unsent when the account is mapped here on the paired server, and left owed,
// unsent, when srv doesn't know its server's id but the account's server is
// known (bridge#192). A removed
// account's id, or a failed sign-in's, is never used again (a sign-in again of
// the same Amazon account gets a fresh one), so a late DELETE can't reach an
// account added since, and this never waits for finishMu.
func (m *Manager) RetryRemoval(ctx context.Context, srv Server) {
	pairing := srv.PairingID()
	if pairing == "" {
		return
	}
	if n, err := m.o.DB.DropAudibleRemovals(ctx, pairing); err != nil {
		if ctx.Err() == nil {
			m.o.Log.Warn("audible: dropping an ended pairing's pending removals failed", "err", err)
		}
	} else if n > 0 {
		m.o.Log.Warn("audible: dropped pending server removals of an ended pairing; the console can remove those accounts", "removals", n)
	}
	r, err := m.o.DB.NextAudibleRemoval(ctx, pairing, m.o.Now())
	if errors.Is(err, store.ErrNotFound) || ctx.Err() != nil {
		return
	}
	if err != nil {
		m.o.Log.Warn("audible: reading pending removals failed", "err", err)
		return
	}
	if !m.setSending(r.Account, true) {
		return
	}
	defer m.setSending(r.Account, false)
	// Read again under the mark: a mapping's PUT and store write (putMapping)
	// may have ended the removal between the read above and the mark, and its
	// DELETE would then take the account just mapped. Another removal now due
	// first waits for the next heartbeat.
	again, err := m.o.DB.NextAudibleRemoval(ctx, pairing, m.o.Now())
	if err != nil || again.Account != r.Account {
		return
	}
	r = again
	// An account mapped here on the paired server is not removed there: only
	// a rollback owes a removal of an account still kept, the copy it put on
	// the paired server while the account is mapped on another one. None is
	// owed with the account mapped here (a mapping's or a sign-in's store
	// write ends it), but one left there whatever the cause would take the
	// account's mapping with its DELETE (bridge#158), so it ends unsent. As
	// Remove, an account of no known server id is the paired server's.
	a, err := m.o.DB.GetAudibleAccount(ctx, r.Account)
	switch {
	case err == nil && a.ServerID != "" && srv.ServerID() == "":
		// A link that doesn't know its server's id yet (a retry started
		// before learnServerID kept it, or one whose ask failed) can't tell
		// whether the account is mapped here, so the removal stays owed,
		// unsent, for a heartbeat's link that knows the id (each beat asks
		// until one does; bridge#192). Only a link that knew the id owes such
		// a removal (a rollback's removeUnkept), and a pairing keeps its
		// server's id once known, so it isn't held for good.
		return
	case err == nil && (a.ServerID == "" || a.ServerID == srv.ServerID()):
		m.o.Log.Info("audible: dropped a pending server removal of an account mapped on the paired server", "account", r.Account)
		m.clearRemoval(ctx, r.Account)
		return
	case err != nil && !errors.Is(err, store.ErrNotFound):
		if ctx.Err() == nil {
			m.o.Log.Warn("audible: reading a pending removal's account failed", "account", r.Account, "err", err)
		}
		return
	}
	if pending, err := m.removeOnServer(ctx, srv, r); pending && err != nil && ctx.Err() == nil {
		m.o.Log.Warn("audible: retrying the pending removal failed", "account", r.Account, "err", err)
	}
}

// removeUnkept removes from srv a failed sign-in's account, one srv never
// kept (a new one, whose id is never used again, or one mapped on another
// server, whose mapping again ends this: putMapping's store write): owed like
// a Remove's, so a DELETE the server doesn't answer goes again on the
// heartbeat. Should the owed record fail, the DELETE still goes once.
func (m *Manager) removeUnkept(ctx context.Context, srv Server, id string) {
	r := store.AudibleRemoval{Account: id, Pairing: srv.PairingID()}
	// Before the record: from it on the removal is due, and this DELETE is
	// the only one on its way. A heartbeat's retry of an earlier one already
	// on its way is waited for: marked unchecked, this DELETE's end would
	// clear the mark under it, and a mapping's PUT (putMapping) could then go
	// before that retry lands.
	if err := m.awaitSending(ctx, id); err != nil {
		return
	}
	defer m.setSending(id, false)
	if err := m.o.DB.OweAudibleRemoval(ctx, r.Account, r.Pairing); err != nil {
		m.o.Log.Warn("audible: recording a failed sign-in's server removal failed", "account", id, "err", err)
	}
	if pending, err := m.removeOnServer(ctx, srv, r); pending && err != nil {
		m.o.Log.Warn("audible: removing a failed sign-in's account from the server failed; the Bridge will try again", "account", id, "err", err)
	}
}

// awaitSending marks account's server call as on its way (setSending), once
// no other is (a DELETE is a single attempt, so the wait is short; a mapping's
// PUT runs under finishMu, as do Remove and a rollback's removal, so none of
// them waits for one); ctx's error when it ends first.
func (m *Manager) awaitSending(ctx context.Context, account string) error {
	for !m.setSending(account, true) {
		if err := link.Wait(ctx, sendingPoll); err != nil {
			return err
		}
	}
	return nil
}

// sendingPoll is how often awaitSending looks again.
const sendingPoll = 20 * time.Millisecond

// setSending marks account's server call (a DELETE, or a mapping's PUT and
// store write) as on its way (on) or no longer; false when on finds one
// already on its way.
func (m *Manager) setSending(account string, on bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !on {
		delete(m.sending, account)
		return true
	}
	if m.sending[account] {
		return false
	}
	m.sending[account] = true
	return true
}

// maxRemovalAttempts bounds an owed removal: it goes only after a heartbeat
// the server answered, so these are failures of a server that is up (about a
// week of hourly ones), after which the removal is given up with a warning
// rather than retried for the life of the pairing.
const maxRemovalAttempts = 168

// removeOnServer sends r's DELETE once. An answer clears r: a success (any
// 2xx, or the server's 404 unknown_account: it never knew it; link answers
// both nil), or a refusal (a 4xx), which is returned and logged. Anything
// else (a bare 404, which a proxy in front of a restarting server sends too
// (bridge#158), the network, a 5xx, a 408, a 429, a refused token:
// the pairing, and its removals, outlive a refusal until an unpair ends it)
// leaves r pending (true) and due again after a backoff: a minute,
// doubling to an hour, or the answer's longer Retry-After (at most a day). One
// cut short by ctx's end (the Bridge stopping) is left as it was: due again at
// once, at the next start's first heartbeat. The maxRemovalAttempts-th
// failure clears r (not pending) with a warning.
func (m *Manager) removeOnServer(ctx context.Context, srv Server, r store.AudibleRemoval) (pending bool, err error) {
	err = srv.DeleteAudibleAccount(link.SingleAttempt(ctx), r.Account)
	// An answer is recorded even when ctx ends just after it.
	dbCtx := context.WithoutCancel(ctx)
	var apiErr *link.APIError
	hasStatus := errors.As(err, &apiErr)
	switch {
	case err == nil:
		m.clearRemoval(dbCtx, r.Account)
		return false, nil
	case hasStatus && !apiErr.Transient() && apiErr.Status != http.StatusNotFound:
		m.o.Log.Warn("audible: server refused account removal, dropping pending removal", "account", r.Account, "err", err)
		m.clearRemoval(dbCtx, r.Account)
		return false, err
	case ctx.Err() != nil:
		return true, err
	}
	if r.Attempts+1 >= maxRemovalAttempts {
		m.o.Log.Warn("audible: giving up on a pending removal the server never answered; the console can remove the account", "account", r.Account, "attempts", r.Attempts+1, "err", err)
		m.clearRemoval(dbCtx, r.Account)
		return false, err
	}
	delay := min(time.Minute<<min(r.Attempts, 6), time.Hour)
	if hasStatus {
		delay = max(delay, min(apiErr.RetryAfter, 24*time.Hour))
	}
	if derr := m.o.DB.DeferAudibleRemoval(dbCtx, r.Account, m.o.Now().Add(delay)); derr != nil {
		m.o.Log.Warn("audible: recording when to retry a pending removal failed", "account", r.Account, "err", derr)
	}
	return true, err
}

// clearRemoval forgets account's answered removal. A failure is logged: the
// row stays, so the DELETE goes again and the server answers it the same.
func (m *Manager) clearRemoval(ctx context.Context, account string) {
	if err := m.o.DB.ClearAudibleRemoval(ctx, account); err != nil {
		m.o.Log.Warn("audible: clearing an answered pending removal failed", "account", account, "err", err)
	}
}
