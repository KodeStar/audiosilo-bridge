package metaops

import (
	"context"
	"strings"

	"github.com/kodestar/audiosilo-bridge/internal/source"
)

// CarryoverBudget bounds one carryover decision's reads (the listing walk and the
// chosen volume's sidecars), the glossary's budget: the carryover is context, not
// a precondition, so a hung upstream is not worth holding a fact pass for. The
// caller applies it around both calls.
const CarryoverBudget = glossaryFetchBudget

// Volume is one earlier member of a work's series, as EarlierVolumes
// walks it: the listing's (live) work id, the work's title, the listing's
// position, and whether the community holds characters or recaps for it.
type Volume struct {
	WorkID      string
	Title       string
	Position    string
	HasSidecars bool
}

// EarlierVolumes walks workID's membership in series, the series the book is
// stored under (seriesNamed's choice: a work listed in Discworld and City Watch,
// stored as City Watch #2, walks City Watch), backwards from the work, nearest
// first, at most limit volumes, and stops after the first that carries community
// sidecars: a series carryover builds on the nearest volume it can, and a caller
// comparing its own notes' volume needs only the ones up to that point. Volumes
// with no sidecars are kept in the list (HasSidecars false), so a caller can
// place its own predecessor among them.
//
// The listing order alone is no spoiler bound: metaserve sorts by a position's
// numeric START, so an omnibus "1-6" comes right after book 1, a same-position
// copy of the work can come before it, and a member with no numeric position
// sorts first. Only a member whose whole span ENDS before the work's own
// position starts is an earlier volume; every other one is passed over unread,
// and a work whose own position has no numeric reading has nothing earlier.
//
// inSeries reports whether metaserve lists the work in a series of that name:
// false is a work it doesn't know or one in no series so named, and nothing is
// walked (the caller says why). ok=false is a read that failed (a transport
// failure, a 5xx, a refusal, the budget spent) on the work, its series or any
// walked volume: never cached, and the caller falls back to what it does
// without community data. A disabled client, a work the listing doesn't name
// (it can't be placed) or a first volume are all a settled "nothing earlier":
// nil, with inSeries and ok true. A listed volume that 404s counts as one with no sidecars.
func (c *Client) EarlierVolumes(ctx context.Context, workID, series string, limit int) (vols []Volume, inSeries, ok bool) {
	workID = strings.TrimSpace(workID)
	if !c.Enabled() || workID == "" || limit <= 0 {
		return nil, true, true
	}
	place, ok := c.placeIn(ctx, workID, func(w workVal) *SeriesRef {
		ref := seriesNamed(w.memberships, series)
		inSeries = ref != nil
		return ref
	})
	if !ok || place.at < 0 {
		return nil, inSeries, ok
	}
	selfStart, _, placed := positionSpan(place.members[place.at].position)
	if !placed {
		return nil, true, true
	}
	for i := place.at - 1; i >= 0 && len(vols) < limit; i-- {
		m := place.members[i]
		if place.isSelf(m.id) {
			continue // listed twice (a range position): never the work itself
		}
		if _, end, ok := positionSpan(m.position); !ok || end >= selfStart {
			continue // a copy at the work's place, a range reaching it, or no number
		}
		v, found, ok := c.workDetail(ctx, m.id)
		if !ok {
			return nil, true, false
		}
		vol := Volume{WorkID: m.id, Position: m.position}
		if found {
			vol.Title = v.title
			vol.HasSidecars = v.hasChars || v.hasRecap
		}
		vols = append(vols, vol)
		if vol.HasSidecars {
			break
		}
	}
	return vols, true, true
}

// positionSpan reads a listing position as the volumes it covers: a single
// volume ("3", "2.5") starts and ends at its number, an omnibus range ("1-3.5")
// runs from its first to its last. ok=false is a position with no such reading
// ("", "x", "3a", a range that runs backwards).
func positionSpan(pos string) (start, end float64, ok bool) {
	first, last, isRange := strings.Cut(strings.TrimSpace(pos), "-")
	if start, ok = source.ParsePosition(first); !ok {
		return 0, 0, false
	}
	if !isRange {
		return start, start, true
	}
	if end, ok = source.ParsePosition(last); !ok || end < start {
		return 0, 0, false
	}
	return start, end, true
}

// VolumeSidecars are one work's community sidecars as a series carryover reads
// them: its cast, its recaps and its whole-book summary, CC BY-SA text.
type VolumeSidecars struct {
	WorkID     string
	Title      string
	Characters []CommunityCharacter
	Recaps     []CommunityRecap
	InShort    string
	Ending     string
}

// CommunityCharacter is one character card of a community characters sidecar.
type CommunityCharacter struct {
	Name        string
	Aliases     []string
	Role        string
	Description string
}

// CommunityRecap is one recap of a community recaps sidecar: Through is the last
// chapter it covers (0 with Scope "series": the "previously" recap of the series).
type CommunityRecap struct {
	Through int
	Scope   string
	Text    string
}

// Empty reports whether the sidecars hold nothing a carryover can use.
func (s VolumeSidecars) Empty() bool {
	return len(s.Characters) == 0 && len(s.Recaps) == 0 &&
		strings.TrimSpace(s.InShort) == "" && strings.TrimSpace(s.Ending) == ""
}

// CarryoverSidecars reads one work's full community sidecars, uncached: it is
// asked once per fact pass for the one volume chosen, and caching the text would
// grow every work entry for a read that happens once. Its error is readJSON's
// (ErrNotFound, ErrRefused, ErrUnavailable), ErrDisabled with no base URL.
func (c *Client) CarryoverSidecars(ctx context.Context, workID string) (VolumeSidecars, error) {
	workID = strings.TrimSpace(workID)
	if !c.Enabled() {
		return VolumeSidecars{}, ErrDisabled
	}
	res, err := c.fetchWork(ctx, workID)
	if err != nil {
		return VolumeSidecars{}, err
	}
	out := VolumeSidecars{WorkID: liveWorkID(workID, res.ID), Title: res.Title}
	for _, ch := range res.Characters {
		out.Characters = append(out.Characters, CommunityCharacter{
			Name: ch.Name, Aliases: append([]string(nil), ch.Aliases...), Role: ch.Role, Description: ch.Description,
		})
	}
	for _, r := range res.Recaps {
		out.Recaps = append(out.Recaps, CommunityRecap{Through: r.Through.Chapter, Scope: r.Scope, Text: r.Text})
	}
	if res.RecapSummary != nil {
		out.InShort, out.Ending = res.RecapSummary.InShort, res.RecapSummary.Ending
	}
	return out, nil
}
