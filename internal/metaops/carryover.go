package metaops

import (
	"context"
	"strings"
	"time"
)

// CarryoverBudget bounds one carryover decision's reads (the listing walk and the
// chosen volume's sidecars), as glossaryFetchBudget bounds the glossary: the
// carryover is context, not a precondition, so a hung upstream is not worth
// holding a fact pass for. The caller applies it around both calls.
const CarryoverBudget = 60 * time.Second

// Volume is one earlier member of a work's reading series, as EarlierVolumes
// walks it: the listing's (live) work id, the work's title, the listing's
// position, and whether the community holds characters or recaps for it.
type Volume struct {
	WorkID      string
	Title       string
	Position    string
	HasSidecars bool
}

// EarlierVolumes walks workID's reading series (readingSeries' choice, as the
// glossary) backwards from the work, nearest first, at most limit volumes, and
// stops after the first that carries community sidecars: a series carryover
// builds on the nearest volume it can, and a caller comparing its own notes'
// volume needs only the ones up to that point. Volumes with no sidecars are kept
// in the list (HasSidecars false), so a caller can place its own predecessor
// among them.
//
// ok=false is a read that failed (a transport failure, a 5xx, a refusal, the
// budget spent) on the work, its series or any walked volume: never cached, and
// the caller falls back to what it does without community data. A disabled
// client, a work with no series, a work the listing doesn't name (it can't be
// placed) or a first volume are all a settled "nothing earlier": nil, true. A
// listed volume that 404s counts as one with no sidecars.
func (c *Client) EarlierVolumes(ctx context.Context, workID string, limit int) ([]Volume, bool) {
	workID = strings.TrimSpace(workID)
	if !c.Enabled() || workID == "" || limit <= 0 {
		return nil, true
	}
	work, found, ok := c.workDetail(ctx, workID)
	if !ok {
		return nil, false
	}
	if !found || work.series == nil || work.series.ID == "" {
		return nil, true
	}
	members, ok := c.seriesWorks(ctx, work.series.ID)
	if !ok {
		return nil, false
	}
	// The listing names the work by its live slug (a merge's survivor), so a
	// retired workID is placed under the id works/{id} answered with.
	self := liveWorkID(workID, work.id)
	at := -1
	for i, m := range members {
		if m.id == self || m.id == workID {
			at = i
			break
		}
	}
	if at < 0 {
		return nil, true
	}
	var vols []Volume
	for i := at - 1; i >= 0 && len(vols) < limit; i-- {
		m := members[i]
		if m.id == self || m.id == workID {
			continue // listed twice (a range position): never the work itself
		}
		v, found, ok := c.workDetail(ctx, m.id)
		if !ok {
			return nil, false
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
	return vols, true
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
