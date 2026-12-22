package pipeline

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/kodestar/audiosilo-bridge/internal/metaops"
)

// The community carryover sheet's bounds. The sheet stands in for a predecessor's
// knowledge-final.md, which the assembly keeps under ~2,500 words, so the chunks
// and the assembly see context of the same size whichever source it came from.
const (
	// maxCarryoverWords caps the whole sheet; the roster is trimmed first.
	maxCarryoverWords = 2500
	// maxCarryoverCast caps the roster before the word cap applies.
	maxCarryoverCast = 80
	// maxCarryoverDescription cuts each card's description, on a sentence when
	// one ends close enough before it.
	maxCarryoverDescription = 400
	// carryoverRosterOverhead is the most words the roster takes besides its
	// cards: the ROSTER heading (1), "None recorded." (2) and the "left out"
	// line (10).
	carryoverRosterOverhead = 13
)

// carryoverRoleRank orders the roster: the cast that most likely returns first,
// then any other role in sidecar order.
var carryoverRoleRank = map[string]int{"protagonist": 0, "antagonist": 1, "supporting": 2, "minor": 3}

// renderCommunityCarryover renders an earlier volume's community sidecars as the
// markdown sheet the fact pass stages as knowledge-inherited.md: SOURCE, ROSTER,
// STORY SO FAR and ENDING. Pure. It returns "" when the sidecars hold nothing to
// carry. position is the volume's place in the series listing ("" when none).
//
// It keeps the predecessor sheet's ROSTER and ENDING names so the prompts read
// either alike; it has no REVEALS or THREADS (the community record has neither),
// which the prompt's InheritedCommunity branch says.
func renderCommunityCarryover(sc metaops.VolumeSidecars, position string) string {
	if sc.Empty() {
		return ""
	}
	volume := fmt.Sprintf("%q", cmp.Or(strings.TrimSpace(sc.Title), sc.WorkID))
	if p := strings.TrimSpace(position); p != "" {
		volume += ", book " + p + " of the series"
	}
	head := "# The previous book, from the community metadata database\n\n" +
		"SOURCE: " + volume + ", as recorded in the AudioSilo community metadata database " +
		"(CC BY-SA 4.0): its cast and recaps only, no chapter notes.\n"

	story := carryoverStory(sc.Recaps)
	ending := strings.TrimSpace(cmp.Or(strings.TrimSpace(sc.Ending), sc.InShort))
	if ending == "" {
		ending = "None recorded."
	}
	tail := func(story string) string {
		return "\nSTORY SO FAR\n" + story + "\n\nENDING\n" + ending + "\n"
	}
	// The fixed parts first (the ROSTER heading and a "left out" line take a few
	// words of their own): whatever room is left goes to the roster. A story that
	// alone would pass the cap (no community recap is that long under the schema's
	// caps, but a sheet's size must never depend on that) is clipped.
	room := func() int {
		return maxCarryoverWords - wordCount(head) - wordCount(tail(story)) - carryoverRosterOverhead
	}
	left := room()
	if left < 0 {
		story = clipWords(story, max(wordCount(story)+left-1, 0)) // -1: clipWords' "..."
		left = room()
	}

	var roster strings.Builder
	cast := carryoverCast(sc.Characters)
	kept := 0
	for _, line := range cast {
		n := wordCount(line)
		if n > left {
			break
		}
		left -= n
		roster.WriteString(line + "\n")
		kept++
	}
	if kept == 0 {
		roster.WriteString("None recorded.\n")
	}
	if out := len(cast) - kept; out > 0 {
		fmt.Fprintf(&roster, "(%s left out to keep this sheet short.)\n", countNoun(out, "more character"))
	}
	return head + "\nROSTER\n" + roster.String() + tail(story)
}

// carryoverCast renders the roster lines in role order, at most maxCarryoverCast.
func carryoverCast(chars []metaops.CommunityCharacter) []string {
	rank := func(role string) int {
		if r, ok := carryoverRoleRank[strings.ToLower(strings.TrimSpace(role))]; ok {
			return r
		}
		return len(carryoverRoleRank)
	}
	sorted := slices.Clone(chars)
	slices.SortStableFunc(sorted, func(a, b metaops.CommunityCharacter) int { return rank(a.Role) - rank(b.Role) })
	var lines []string
	for _, ch := range sorted {
		name := strings.TrimSpace(ch.Name)
		if name == "" {
			continue
		}
		if len(lines) == maxCarryoverCast {
			break
		}
		line := "- " + name
		var aliases []string
		for _, a := range ch.Aliases {
			if a = strings.TrimSpace(a); a != "" {
				aliases = append(aliases, a)
			}
		}
		if len(aliases) > 0 {
			line += " (also " + strings.Join(aliases, ", ") + ")"
		}
		if role := strings.TrimSpace(ch.Role); role != "" {
			line += " [" + role + "]"
		}
		if d := cutDescription(ch.Description); d != "" {
			line += ": " + d
		}
		lines = append(lines, line)
	}
	return lines
}

// carryoverStory is the volume's chapter-0 series recap (what came before it),
// then its recap reaching furthest into the book.
func carryoverStory(recaps []metaops.CommunityRecap) string {
	var series, latest *metaops.CommunityRecap
	for i := range recaps {
		r := &recaps[i]
		if strings.TrimSpace(r.Text) == "" {
			continue
		}
		if r.Through == 0 && r.Scope == "series" {
			if series == nil {
				series = r
			}
			continue
		}
		if latest == nil || r.Through >= latest.Through {
			latest = r
		}
	}
	var parts []string
	if series != nil {
		parts = append(parts, "Before this book: "+strings.TrimSpace(series.Text))
	}
	if latest != nil {
		parts = append(parts, fmt.Sprintf("Through chapter %d: %s", latest.Through, strings.TrimSpace(latest.Text)))
	}
	if len(parts) == 0 {
		return "None recorded."
	}
	return strings.Join(parts, "\n\n")
}

// cutDescription trims a card's description to maxCarryoverDescription bytes,
// at the last sentence end in its second half, else at a word.
func cutDescription(d string) string {
	d = strings.Join(strings.Fields(d), " ")
	if len(d) <= maxCarryoverDescription {
		return d
	}
	cut := strings.ToValidUTF8(d[:maxCarryoverDescription], "") // never split a character
	if i := strings.LastIndexAny(cut, ".!?"); i >= len(cut)/2 {
		return cut[:i+1]
	}
	if i := strings.LastIndexByte(cut, ' '); i > 0 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, ",;: ") + "..."
}

// wordCount counts s's whitespace-separated words.
func wordCount(s string) int { return len(strings.Fields(s)) }

// clipWords keeps s's first n words.
func clipWords(s string, n int) string {
	f := strings.Fields(s)
	if len(f) <= n {
		return s
	}
	return strings.Join(f[:n], " ") + " ..."
}
