package pipeline

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/fsutil"
	"github.com/kodestar/audiosilo-bridge/internal/metaops"
	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/store"
)

// findSeriesPredecessor returns the same-series book with the highest series position
// strictly below book's whose work dir already holds facts/knowledge-final.md - the
// carryover seed the spelling and fact-pass stages inherit (the previous volume's
// verified ledger and whole-book knowledge sheet). It returns (nil, false, nil) when
// the book has no series, the store is nil, or no earlier volume qualifies.
//
// Position is parsed as a leading number via state.ParseSeriesPos, so "2.5" sorts
// between 2 and 3 and an unparseable position sorts last (and therefore never qualifies
// as a predecessor). Ties on position break toward the higher id.
//
// The signature is a cross-stage contract (the sidecar stages call it too); do not
// rename it.
func findSeriesPredecessor(ctx context.Context, db *store.DB, book store.Book) (*store.Book, bool, error) {
	if db == nil || strings.TrimSpace(book.Series) == "" {
		return nil, false, nil
	}
	books, err := db.ListBooks(ctx)
	if err != nil {
		return nil, false, err
	}
	target := state.ParseSeriesPos(book.SeriesPos)
	var best *store.Book
	var bestPos float64
	for i := range books {
		cand := books[i]
		if cand.ID == book.ID || cand.Series != book.Series {
			continue
		}
		pos := state.ParseSeriesPos(cand.SeriesPos)
		if pos >= target {
			continue
		}
		if !HoldsNotes(cand.WorkDir) {
			continue
		}
		if best == nil || pos > bestPos || (pos == bestPos && cand.ID > best.ID) {
			b := cand
			best = &b
			bestPos = pos
		}
	}
	if best == nil {
		return nil, false, nil
	}
	return best, true, nil
}

// maxCarryoverVolumes is how far back resolveCarryover walks the series listing
// for a volume with community recaps.
const maxCarryoverVolumes = 6

// communityCarryoverName is the fact pass's record of a carryover from community
// recaps, under facts/. It is .json, never .md, so mdFilter never stages it into
// the notes-only stages (the sheet in it is CC BY-SA text, not this book's notes),
// and under facts/ so the transcript retention keeps it with the notes it shaped.
const communityCarryoverName = "carryover-community.json"

// communityCarryover is the snapshot of one carryover from an earlier volume's
// community sidecars: decided once on a fresh fact pass, then read by a resumed
// chunk, the assembly and isSeriesOpener, so the stages agree whatever the
// metadata service does after.
type communityCarryover struct {
	WorkID    string    `json:"work_id"`
	Title     string    `json:"title"`
	Position  string    `json:"position"`
	FetchedAt time.Time `json:"fetched_at"`
	Sheet     string    `json:"sheet"`
}

// label names the volume for a stage note: `"Saga One" (book 1)`.
func (c communityCarryover) label() string {
	l := fmt.Sprintf("%q", cmp.Or(c.Title, c.WorkID))
	if c.Position != "" {
		l += " (book " + c.Position + ")"
	}
	return l
}

// carryover is where a later volume's inherited context comes from: an own
// predecessor's notes (pred), an earlier volume's community recaps (community),
// or neither (a series opener). note says which, and why when a fallback chose.
type carryover struct {
	pred      *store.Book
	community *communityCarryover
	note      string
}

// none reports a series opener: nothing is inherited.
func (c carryover) none() bool { return c.pred == nil && c.community == nil }

// ownCarryover is today's carryover (the own predecessor, else none), noted with
// why the community wasn't asked or used ("" for no reason).
func ownCarryover(pred *store.Book, why string) carryover {
	c := carryover{pred: pred}
	switch {
	case pred != nil:
		c.note = fmt.Sprintf("carryover: own notes of %q", pred.Title)
	default:
		c.note = "carryover: none (the series opener)"
	}
	if why != "" {
		c.note += " (" + why + ")"
	}
	return c
}

// resolveCarryover decides where book's inherited context comes from. It walks
// the book's series (the work's community membership named book.Series, never
// another series the work is also in) backwards from the book, nearest first, at
// most maxCarryoverVolumes: the first volume that is the own predecessor's work
// gives OWN carryover (own notes win on the same work), the first with community
// characters or recaps gives COMMUNITY carryover. Nearest, because book 1
// generated here, book 2 community-only and book 3 now must not inherit book 1's
// end state and skip book 2.
//
// Every way the community can't help falls back to today's behaviour (the own
// predecessor, else a series opener) with a note saying why: no series, no work
// id, metadata off, the service unreachable (after metaops.CarryoverBudget), the
// work in no community series of the book's series name, the work not in its
// listing, or no volume with sidecars within reach. An own predecessor with no
// work id, or one no walked volume carries, is placed by position instead: its
// SeriesPos against the listing's, own winning a tie or an unparseable one. It
// never parks.
func (e *Executor) resolveCarryover(ctx context.Context, book store.Book) (carryover, error) {
	pred, _, err := findSeriesPredecessor(ctx, e.db, book)
	if err != nil {
		return carryover{}, err
	}
	workID := strings.TrimSpace(book.WorkID)
	switch {
	case strings.TrimSpace(book.Series) == "":
		return carryover{}, nil // a standalone book: nothing to say
	case e.meta == nil || !e.meta.Enabled():
		return ownCarryover(pred, "the community metadata service is off"), nil
	case workID == "":
		return ownCarryover(pred, "the book has no community match"), nil
	}

	ctx, cancel := context.WithTimeout(ctx, metaops.CarryoverBudget)
	defer cancel()
	vols, inSeries, ok := e.meta.EarlierVolumes(ctx, workID, book.Series, maxCarryoverVolumes)
	switch {
	case !ok:
		return ownCarryover(pred, "the community metadata service is unreachable"), nil
	case !inSeries:
		return ownCarryover(pred, fmt.Sprintf("the community lists the work in no series named %q", book.Series)), nil
	}
	// The own predecessor's work under its live slug too (a merge may have
	// retired the id it was matched under; the listing names the survivor), asked
	// only when the listing walked doesn't name the matched id itself.
	ownIDs := map[string]bool{}
	if pred != nil {
		if id := strings.TrimSpace(pred.WorkID); id != "" {
			ownIDs[id] = true
			listed := slices.ContainsFunc(vols, func(v metaops.Volume) bool { return v.WorkID == id })
			if !listed && len(vols) > 0 {
				if cov, cerr := e.meta.CoverageForWork(ctx, id); cerr == nil && cov.WorkID != "" {
					ownIDs[cov.WorkID] = true
				}
			}
		}
	}
	// An own work id none of the walked volumes carries (its slug unresolved, a
	// match to a work outside this listing, or one past the walk) places the own
	// predecessor by position, as one with no work id: else a farther community
	// volume would beat nearer own notes.
	byID := slices.ContainsFunc(vols, func(v metaops.Volume) bool { return ownIDs[v.WorkID] })
	for _, v := range vols {
		if pred != nil && (ownIDs[v.WorkID] || !byID && ownAtOrNearer(pred.SeriesPos, v.Position)) {
			return ownCarryover(pred, ""), nil
		}
		if !v.HasSidecars {
			continue
		}
		sc, serr := e.meta.CarryoverSidecars(ctx, v.WorkID)
		if serr != nil {
			return ownCarryover(pred, fmt.Sprintf("couldn't read the community recaps of %q", cmp.Or(v.Title, v.WorkID))), nil
		}
		sheet := renderCommunityCarryover(sc, v.Position)
		if sheet == "" {
			continue
		}
		snap := &communityCarryover{WorkID: v.WorkID, Title: cmp.Or(sc.Title, v.Title), Position: v.Position,
			FetchedAt: time.Now().UTC(), Sheet: sheet}
		return carryover{community: snap, note: "carryover: community recaps of " + snap.label()}, nil
	}
	if pred != nil {
		return ownCarryover(pred, ""), nil
	}
	return ownCarryover(nil, fmt.Sprintf("no earlier volume within %d has community recaps", maxCarryoverVolumes)), nil
}

// ownAtOrNearer reports whether an own predecessor at ownPos is at least as near
// as a listed volume at volPos: own wins a tie and an unparseable position. A
// listed omnibus ("1-3") is as near as its last volume, the end of the story its
// recaps carry.
func ownAtOrNearer(ownPos, volPos string) bool {
	if _, last, isRange := strings.Cut(volPos, "-"); isRange {
		volPos = last
	}
	unknown := state.ParseSeriesPos("") // the key of an unparseable position
	o, v := state.ParseSeriesPos(ownPos), state.ParseSeriesPos(volPos)
	if o == unknown || v == unknown {
		return true
	}
	return o >= v
}

// communityCarryoverPath is book's snapshot file.
func communityCarryoverPath(workDir string) string {
	return filepath.Join(factsDirPath(workDir), communityCarryoverName)
}

// readCommunityCarryover returns book's snapshot, nil when it has none.
func readCommunityCarryover(workDir string) (*communityCarryover, error) {
	raw, err := os.ReadFile(communityCarryoverPath(workDir)) //nolint:gosec // path derives from the book's work dir
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c communityCarryover
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("read %s: %w", communityCarryoverName, err)
	}
	if strings.TrimSpace(c.Sheet) == "" {
		return nil, fmt.Errorf("read %s: no sheet", communityCarryoverName)
	}
	return &c, nil
}

// writeCommunityCarryover records snap as book's carryover, or removes a stale
// one when snap is nil (a fresh fact pass that chose own notes or none).
func writeCommunityCarryover(workDir string, snap *communityCarryover) error {
	path := communityCarryoverPath(workDir)
	if snap == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, append(raw, '\n'), 0o644)
}
