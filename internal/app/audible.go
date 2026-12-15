package app

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/api"
	"github.com/kodestar/audiosilo-bridge/internal/audible"
	"github.com/kodestar/audiosilo-bridge/internal/audibleacct"
	"github.com/kodestar/audiosilo-bridge/internal/audiblejob"
	"github.com/kodestar/audiosilo-bridge/internal/audiblesync"
	"github.com/kodestar/audiosilo-bridge/internal/link"
	"github.com/kodestar/audiosilo-bridge/internal/mapping"
	"github.com/kodestar/audiosilo-bridge/internal/secrets"
	"github.com/kodestar/audiosilo-bridge/internal/setup"
	"github.com/kodestar/audiosilo-bridge/internal/store"
	"github.com/kodestar/audiosilo-bridge/internal/transfer"
)

// The Accounts tab's Audible section (Phase 4a): the accounts (audibleacct),
// the audible.poll job and (Phase 4b) the audible.import job (audiblejob). The server's Audible routes are not
// behind the console's module toggle (the podcasts precedent): signing in and
// mapping work whether or not the module is on, and the server queues polls
// only while it is.

// newAudible builds the Audible accounts over the vault, the poll handler and
// the import handler (Phase 4b). It sweeps the import's temp folder first
// (decision 6: a partial download a job may resume stays, for 7 days), as
// sweepAudibleLoop does again each day.
func (b *Bridge) newAudible(vault secrets.Store, db *store.DB, log *slog.Logger, server func() *link.Client,
	serverID func() string) (*audibleacct.Manager, *audiblejob.Handler, *audiblejob.Importer) {
	m := audibleacct.New(audibleacct.Options{Vault: vault, DB: db, Log: log, OnChange: b.Kick})
	h := audiblejob.New(audiblejob.Options{Accounts: m, ServerID: serverID, Log: log, Libraries: b.libs, Mount: b.mount,
		Server: func() audiblejob.Server {
			if cl := server(); cl != nil {
				return cl
			}
			return nil
		}})
	tmp := filepath.Join(b.dataDir, "audible", "tmp")
	imp := audiblejob.NewImport(audiblejob.ImportOptions{Accounts: m, ServerID: serverID, Pairing: b.conn.jobsPairing, Libraries: b.libs, Mount: b.mount,
		TmpDir: tmp, FFmpeg: b.ffmpeg, Log: log, Server: func() audiblejob.ImportServer {
			if cl := server(); cl != nil {
				return cl
			}
			return nil
		},
		// The runner is built after the handlers, before anything runs.
		Wake: func() { b.runner.Wake() }})
	b.sweepAudibleTmp(imp, serverID(), log)
	return m, h, imp
}

// audibleSweepInterval is how often the Audible sweeps run again while the
// Bridge runs (bridge#157).
const audibleSweepInterval = 24 * time.Hour

// sweepAudibleTmp sweeps the import's temp folder (imp.Sweep: the running
// imports' files stay) and adds the placement folders it found to those the
// library sweep looks in.
func (b *Bridge) sweepAudibleTmp(imp *audiblejob.Importer, serverID string, log *slog.Logger) {
	folders, err := imp.Sweep(time.Now(), serverID)
	if err != nil {
		log.Warn("audible: sweeping the import's temp folder failed", "err", err)
	}
	b.audibleMu.Lock()
	defer b.audibleMu.Unlock()
	for _, f := range folders {
		if !slices.Contains(b.audibleFolders, f) {
			b.audibleFolders = append(b.audibleFolders, f)
		}
	}
}

// sweepAudibleLoop runs the Audible sweeps again every audibleSweepEvery
// (the first round is the start-up's: newAudible's temp sweep, and the
// library sweep after the first mapping check): the temp folder, then each
// account's library once more (its round's audibleSwept cleared).
func (b *Bridge) sweepAudibleLoop(ctx context.Context) {
	every := cmp.Or(b.audibleSweepEvery, audibleSweepInterval)
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		b.sweepAudibleTmp(b.audibleImport, b.conn.Pairing().ServerID, b.log)
		b.audibleSwept.Clear()
		if cl := b.conn.Client(); cl != nil {
			b.sweepAudible(ctx, cl)
		}
	}
}

// Sweep an account's library or a recorded placement after its writable check.
func (b *Bridge) sweepAudible(ctx context.Context, cl *link.Client) {
	accounts, err := b.audible.Accounts(ctx)
	if err != nil {
		b.log.Warn("audible: listing accounts for the library sweep failed", "err", err)
	}
	libraries := map[int64][]string{}
	for _, a := range accounts {
		if a.LibraryID > 0 && !a.OnOtherServer(cl.ServerID()) {
			libraries[a.LibraryID] = nil
		}
	}
	b.audibleMu.Lock()
	for _, f := range b.audibleFolders {
		if f.Server == cl.ServerID() {
			libraries[f.LibraryID] = append(libraries[f.LibraryID], f.Dir)
		}
	}
	b.audibleMu.Unlock()
	if len(libraries) == 0 {
		return
	}
	for _, entry := range b.libs.Entries(b.mount) {
		st := entry.Status
		folders, wanted := libraries[entry.Library.ID]
		if !wanted || ctx.Err() != nil || entry.Library.LibraryKind() != "books" || st == nil ||
			!mapping.WritableAt(*st, !entry.Unknown, entry.MountPath) {
			continue
		}
		// Two libraries mapped to one mount can have different recorded folders.
		key := struct {
			server, mount string
			library       int64
		}{cl.ServerID(), entry.MountPath, entry.Library.ID}
		if _, swept := b.audibleSwept.LoadOrStore(key, true); swept {
			continue
		}
		stillMapped := func() bool {
			cur, known := b.libs.Status(entry.Library.ID)
			mount, _ := b.mount(entry.Library.ID, entry.Library.Root)
			return b.conn.Client() == cl && mount == entry.MountPath && mapping.WritableAt(cur, known, mount)
		}
		if err := transfer.SweepStaged(ctx, entry.MountPath, time.Now().Add(-audiblejob.PartialMaxAge), stillMapped, folders...); err != nil {
			if errors.Is(err, context.Canceled) {
				b.audibleSwept.Delete(key)
				continue
			}
			b.log.Warn("audible: sweeping staged library copies failed", "library", entry.Library.ID, "err", err)
		}
	}
}

// newAudibleSync builds the position sync (Phase 4c): the audible.sync job
// and the push loop, over the accounts (b.audible, built first) and the
// store. The push loop waits for the link like the runner (b.server: paired
// and a heartbeat through).
func (b *Bridge) newAudibleSync(db *store.DB, log *slog.Logger, serverID func() string) (*audiblesync.Handler, *audiblesync.Pusher) {
	o := audiblesync.Options{Accounts: b.audible, DB: db, ServerID: serverID, Log: log, OnChange: b.Kick,
		Server: func() audiblesync.Server {
			if b.server() == nil {
				return nil
			}
			if cl := b.conn.Client(); cl != nil {
				return cl
			}
			return nil
		}}
	return audiblesync.New(o), audiblesync.NewPusher(o)
}

// ffmpeg is the ffmpeg the engine resolved at its start (toolfetch), else the
// configured one, else "" (ffmpeg on PATH).
func (b *Bridge) ffmpeg() string {
	if e := b.engine.get(); e != nil && e.ffmpeg != "" {
		return e.ffmpeg
	}
	return b.config().Tools.FFmpegPath
}

// audibleServer is the link for the accounts (nil while unpaired or refused).
func (b *Bridge) audibleServer() audibleacct.Server {
	if cl := b.conn.Client(); cl != nil {
		return cl
	}
	return nil
}

// Audible is the Audible section's state: the accounts, and the choices the
// forms offer (the server's books libraries and the people an account may be
// mapped to, read live).
func (b *Bridge) Audible(ctx context.Context) api.AudibleAccounts {
	out := api.AudibleAccounts{Accounts: []api.AudibleAccount{}, Marketplaces: audible.MarketplaceCodes(),
		Policies: audibleacct.Policies, Libraries: []api.AudibleLibrary{}, Users: []api.AudibleUser{}}
	names := map[int64]string{}
	for _, e := range b.libs.Entries(b.mount) {
		names[e.Library.ID] = e.Library.Name
		if e.Library.LibraryKind() == "books" {
			out.Libraries = append(out.Libraries, api.AudibleLibrary{ID: e.Library.ID, Name: e.Library.Name})
		}
	}
	serverID := b.conn.Pairing().ServerID
	accts, err := b.audible.Accounts(ctx)
	if err != nil {
		b.log.Warn("audible: listing the accounts failed", "err", err)
	}
	for _, a := range accts {
		other := a.OnOtherServer(serverID)
		library := ""
		if !other { // another server's library id names nothing here
			library = names[a.LibraryID]
		}
		out.Accounts = append(out.Accounts, api.AudibleAccount{ID: a.ID, Label: a.Label, Marketplace: a.Marketplace,
			UserID: a.UserID, UserName: a.UserName, LibraryID: a.LibraryID, LibraryName: library,
			Policy: a.Policy, CreatedAt: a.CreatedAt, LastOKAt: a.LastOKAt, LastPollAt: a.LastPollAt,
			LastTitles: a.LastTitles, LastMatched: a.LastMatched, Refused: a.RefusedAt != "", RefusedAt: a.RefusedAt,
			LastError: a.LastError, OtherServer: other, OldProfile: audibleacct.OldProfile(a)})
	}
	cl := b.conn.Client()
	out.Paired = cl != nil
	if cl == nil {
		out.UsersError = "pair the Bridge with a server first"
		return out
	}
	// The Accounts tab's GET answers inside the page's write timeout (it takes
	// no slowAnswer): a long 429 is said, not waited out. The module flag is
	// read beside the people, so a server that doesn't answer costs one
	// request's timeout, not two in a row.
	module := make(chan *bool, 1)
	go func() {
		info, err := cl.Prompt().ServerInfo(ctx)
		if err != nil {
			b.log.Debug("audible: reading the server's module flag failed", "err", err)
			module <- nil
			return
		}
		module <- info.Capabilities.Audible
	}()
	users, err := cl.Prompt().Users(ctx)
	out.AudibleModule = <-module
	if err != nil {
		out.UsersError = usersError(err)
		return out
	}
	for _, u := range users {
		out.Users = append(out.Users, api.AudibleUser{ID: u.ID, Name: u.DisplayName, Admin: u.Admin})
	}
	return out
}

// usersError is the Accounts tab's line when the server's people couldn't be
// read: a 429 says when to reload (bridge#156), anything else the error.
func usersError(err error) string {
	if limited, ok := link.RateLimited(err); ok {
		return "The server is limiting the Bridge's requests, so its people couldn't be read. Reload this page " +
			retryWhen(limited) + "."
	}
	return "the server's people couldn't be read: " + err.Error()
}

// StartAudibleSignIn begins a sign-in.
func (b *Bridge) StartAudibleSignIn(_ context.Context, marketplace string) (api.AudibleSignIn, error) {
	s, err := b.audible.Start(marketplace)
	if err != nil {
		return api.AudibleSignIn{}, audibleError(err)
	}
	return api.AudibleSignIn{Login: s.Login, URL: s.URL, Marketplace: s.Marketplace, ExpiresAt: s.ExpiresAt}, nil
}

// FinishAudibleSignIn ends a sign-in with the pasted page and the mapping.
func (b *Bridge) FinishAudibleSignIn(ctx context.Context, f api.AudibleFinish) error {
	mp, err := b.audibleMapping(ctx, f.AudibleMapping)
	if err != nil {
		return err
	}
	_, err = b.audible.Finish(ctx, b.audibleServer(), audibleacct.Finish{Login: f.Login, RedirectURL: f.RedirectURL, Mapping: mp})
	return finishError(err)
}

// finishError is audibleError for a sign-in's finish. A finish spends its
// sign-in whatever it answers (audibleacct.Finish undoes one the server
// refused), so the server's 429 says to open the Amazon sign-in again once
// its wait is over, not to finish this one again (bridge#156).
func finishError(err error) error {
	if limited, ok := link.RateLimited(err); ok {
		return api.Errorf(api.ErrRefused, "The server is limiting the Bridge's requests, so the sign-in didn't finish. "+
			"Open the Amazon sign-in again %s.", retryWhen(limited))
	}
	return audibleError(err)
}

// MapAudibleAccount maps an account again.
func (b *Bridge) MapAudibleAccount(ctx context.Context, id string, m api.AudibleMapping) error {
	mp, err := b.audibleMapping(ctx, m)
	if err != nil {
		return err
	}
	_, err = b.audible.Map(ctx, b.audibleServer(), id, mp)
	return audibleError(err)
}

// RemoveAudibleAccount forgets an account, then removes it on the server and
// deregisters its device. A refused token's link is the pairing's still: its
// DELETE is refused too, so the removal stays owed until the token works
// again (or an unpair drops it), rather than left to no one.
func (b *Bridge) RemoveAudibleAccount(ctx context.Context, id string) (string, error) {
	var srv audibleacct.Server
	if cl := b.conn.pairedClient(); cl != nil {
		srv = cl
	}
	warning, err := b.audible.Remove(ctx, srv, id)
	return warning, audibleError(err)
}

// audibleMapping is the page's mapping with the user's name, checked against
// what the Bridge knows: a books library the server listed (the server checks
// again, and checks the user).
func (b *Bridge) audibleMapping(ctx context.Context, m api.AudibleMapping) (audibleacct.Mapping, error) {
	out := audibleacct.Mapping{Label: m.Label, UserID: m.UserID, LibraryID: m.LibraryID, Policy: m.Policy}
	if m.LibraryID > 0 {
		lib, ok := b.libs.Library(m.LibraryID)
		if !ok {
			return out, api.Errorf(api.ErrInvalid, "the server lists no library %d", m.LibraryID)
		}
		if lib.LibraryKind() != "books" {
			return out, api.Errorf(api.ErrInvalid, "%s isn't a books library", lib.Name)
		}
	}
	if cl := b.conn.Client(); cl != nil && m.UserID > 0 {
		if users, err := cl.Users(ctx); err == nil {
			for _, u := range users {
				if u.ID == m.UserID {
					out.UserName = u.DisplayName
				}
			}
			if out.UserName == "" {
				return out, api.Errorf(api.ErrInvalid, "the server has no person %d an account may be mapped to", m.UserID)
			}
		}
	}
	return out, nil
}

// audibleError maps an account error to the page's kinds; its message is the
// sentence the page shows (never a credential: audibleacct's errors carry
// Amazon's or the server's answer only). A refusal is a 422 with that answer;
// Amazon or the server failing or not answering is a 502 with a fixed sentence
// (pairError's split), never the transport's own text.
func audibleError(err error) error {
	var apiErr *link.APIError
	var urlErr *url.Error
	switch {
	case err == nil:
		return nil
	case errors.Is(err, audibleacct.ErrInvalid):
		return api.Errorf(api.ErrInvalid, "%v", err)
	case errors.Is(err, audibleacct.ErrLoginExpired), errors.Is(err, audibleacct.ErrNotFound):
		return api.Errorf(api.ErrNotFound, "%v", err)
	case errors.Is(err, audibleacct.ErrNotPaired):
		return api.Errorf(api.ErrConflict, "%v", err)
	case errors.Is(err, audibleacct.ErrRegister) && (audible.HTTPStatus(err) >= http.StatusInternalServerError || errors.As(err, &urlErr)):
		return api.Errorf(api.ErrUnreachable, "Amazon couldn't take the sign-in just now: open the Amazon sign-in again and retry")
	case errors.Is(err, audibleacct.ErrRegister), errors.Is(err, link.ErrUnauthorized):
		return api.Errorf(api.ErrRefused, "%v", err)
	case errors.As(err, &apiErr) && apiErr.Status == http.StatusTooManyRequests:
		return api.Errorf(api.ErrRefused, "The server is limiting the Bridge's requests. Try again %s.", retryWhen(apiErr))
	case errors.As(err, &apiErr) && apiErr.Status < http.StatusInternalServerError:
		return api.Errorf(api.ErrRefused, "the server refused the account: %s", apiErr.Message)
	case errors.As(err, &apiErr):
		return api.Errorf(api.ErrUnreachable, "the server answered with an error (HTTP %d): try again, and check the server's log if it keeps happening",
			apiErr.Status)
	case errors.As(err, &urlErr), errors.Is(err, context.DeadlineExceeded):
		return api.Errorf(api.ErrUnreachable, "the server couldn't be reached: try again")
	}
	return err
}

// audibleSetup is the checklist's Audible input.
func (b *Bridge) audibleSetup(ctx context.Context) setup.Audible {
	accts, err := b.audible.Accounts(ctx)
	if err != nil {
		return setup.Audible{}
	}
	// An account mapped on another server isn't this server's (bridge#40):
	// it neither polls nor syncs here until it is mapped again.
	serverID := b.conn.Pairing().ServerID
	out := setup.Audible{}
	for _, a := range accts {
		if a.OnOtherServer(serverID) {
			out.OtherServer++
			continue
		}
		out.Accounts++
		switch {
		case a.RefusedAt != "":
			out.Refused++
			continue // it neither syncs nor pushes: the refusal says why
		case audibleacct.OldProfile(a):
			out.OldProfile++
		}
		if why := a.SyncProblem(); why != "" {
			if out.SyncFailing++; out.SyncError == "" {
				out.SyncError = why
			}
		}
	}
	return out
}
