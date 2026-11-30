package repair

import (
	"strings"

	"github.com/kodestar/audiosilo-bridge/internal/qa"
	"github.com/kodestar/audiosilo-bridge/internal/transcript"
)

// Full-chapter adoption plausibility (EXTRACTION-AUDIO.md step 3.5). Unlike the
// tail-clip machinery above, this has NO verbatim Python source: it encodes the
// judgment the human made by eye when deciding whether a FRESH full-chapter
// re-transcription (of a wph-outlier or mid-chapter-loop chapter) should replace the
// original. The load-bearing invariant it enforces is "NEVER blindly adopt the fresh
// run" - one validated chapter kept its original after two re-runs collapsed at the
// same point. So the numbers here are an adapted heuristic, not a contract, and are
// documented as such.

// Narration physics used to judge plausibility (~140-150 words/minute of real
// audiobook narration, EXTRACTION-AUDIO.md).
const (
	normWPMLow  = 140.0
	normWPMHigh = 150.0
	// A transcript is implausible-LOW below half the slow end (a collapsed/truncated
	// run that dropped most of the chapter) and implausible-HIGH above twice the fast
	// end (a degenerate loop cramming words into the runtime).
	plausibleMinWPM = normWPMLow * 0.5
	plausibleMaxWPM = normWPMHigh * 2
)

// AdoptStats is the per-transcript signal the adoption rules weigh: the chapter's
// word count and its audio duration, plus the QA findings ReadalongStats adds.
type AdoptStats struct {
	Words       int
	DurationSec float64
	// LoopWords counts the words any QA finding covers (6-gram loops, duplicate
	// segment copies, a timed fast tail), each word once.
	LoopWords int
	// Words in duplicate copies or the timed burst can inflate a sparse chapter's rate.
	duplicatesAndTail int
	// Loop words that their segment is too short to have been read in.
	crammedLoop int
	// The only finding is a single short repeated line (qa.ReadalongCounts.OneRepeat),
	// in a chapter of known duration.
	oneRepeat bool
	// A re-run that reads the original's unflagged text again (qa.ReadalongCounts.Rereads).
	rereads bool
}

// Stats measures a chapter's original and its re-run for AdoptFresh: their words, and
// the chapter's length (adoptLength). A missing original is the zero Transcript.
func Stats(original, fresh transcript.Transcript, durationSec float64) (orig, rerun AdoptStats) {
	durationSec = adoptLength(original, fresh, durationSec)
	stats := func(t transcript.Transcript) AdoptStats {
		return AdoptStats{Words: len(strings.Fields(transcript.PlainText(t))), DurationSec: durationSec}
	}
	return stats(original), stats(fresh)
}

// adoptLength is the length both rules measure a chapter's rates by: its duration, or
// where that is unknown the last end time in either transcript.
func adoptLength(original, fresh transcript.Transcript, durationSec float64) float64 {
	if durationSec > 0 {
		return durationSec
	}
	return max(LastEnd(original), LastEnd(fresh))
}

// ReadalongStats is Stats for AdoptFreshReadalong, with the QA signals
// (qa.CountReadalongRepair). The rate checks may keep an original by an unknown
// duration's stand-in (adoptLength) but never adopt a re-run by it (oneRepeat).
func ReadalongStats(original, fresh transcript.Transcript, durationSec float64) (orig, rerun AdoptStats) {
	o, f := qa.CountReadalongRepair(original, fresh)
	known := durationSec > 0
	durationSec = adoptLength(original, fresh, durationSec)
	stats := func(c qa.ReadalongCounts) AdoptStats {
		return AdoptStats{
			Words: c.Words, DurationSec: durationSec, LoopWords: c.Noise,
			duplicatesAndTail: c.DuplicatesAndTail, crammedLoop: c.CrammedLoop,
			oneRepeat: c.OneRepeat && known, rereads: c.Rereads,
		}
	}
	return stats(o), stats(f)
}

// LastEnd is the last end time any of t's segments has.
func LastEnd(t transcript.Transcript) float64 {
	end := 0.0
	for _, s := range t.Segments {
		end = max(end, s.End)
	}
	return end
}

// narration is the words outside the findings.
func (s AdoptStats) narration() int { return s.Words - s.LoopWords }

// AdoptDecision is AdoptFresh's verdict.
type AdoptDecision struct {
	Adopt  bool
	Reason string
}

// wordRate returns words per minute, or 0 for a non-positive duration.
func wordRate(words int, durationSec float64) float64 {
	if durationSec <= 0 {
		return 0
	}
	return float64(words) / (durationSec / 60)
}

// plausible reports whether the transcript's word rate is within the sane narration
// band. A rate far above the band is a crammed loop; far below is a collapse.
func (s AdoptStats) plausible() bool {
	w := wordRate(s.Words, s.DurationSec)
	return w >= plausibleMinWPM && w <= plausibleMaxWPM
}

// reasonFreshImplausible is the keep reason both rules give a fresh run outside
// the narration band.
const reasonFreshImplausible = "fresh run implausible by word rate (collapsed or re-degenerated); keep original"

// AdoptFresh decides whether to adopt a freshly re-transcribed full chapter over the
// original, comparing word count and duration plausibility. It NEVER blindly adopts:
//
//   - fresh implausible (collapsed or re-degenerated)  -> keep original.
//   - fresh plausible, original implausible            -> adopt (the re-run fixed it).
//   - both plausible, fresh recovered MORE words       -> adopt (dropped narration
//     recovered, e.g. RLF03 ch056 +417w).
//   - both plausible, fresh not longer                 -> keep original (no gain;
//     prefer the stable original).
//
// It is a pure function (no I/O) and table-tested.
func AdoptFresh(original, fresh AdoptStats) AdoptDecision {
	if !fresh.plausible() {
		return AdoptDecision{Adopt: false, Reason: reasonFreshImplausible}
	}
	if !original.plausible() {
		return AdoptDecision{Adopt: true, Reason: "fresh run plausible where the original was not; adopt"}
	}
	if fresh.Words > original.Words {
		return AdoptDecision{Adopt: true, Reason: "both plausible, fresh recovered more words; adopt"}
	}
	return AdoptDecision{Adopt: false, Reason: "both plausible, fresh not longer; keep original"}
}

// AdoptFreshReadalong accepts a re-run that retains the original's unflagged
// word count and has no more filler. A fast tail is filler like a loop: a
// re-run's squeezed final words count against it, so it is adopted over a
// loopier original only when it also kept every word the original had outside
// its findings. The one filler a re-run may add is a single short repeated line, to
// a collapsed original (recoversCollapse).
//
// For the low-rate check, discount what could have raised a sparse chapter above
// the narration band without being narration: duplicate copies, the timed burst
// and a loop crammed into a segment too short to read it in (the original's only
// when the re-run reads the rest of its text again: one that is all loop keeps it,
// for the heal). Any other 6-gram can recur throughout a narrated chapter, or stand
// where narration was read. With an unknown duration both rate checks measure
// against the transcripts' own last end time.
func AdoptFreshReadalong(original, fresh AdoptStats) AdoptDecision {
	freshLow := fresh.Words - fresh.duplicatesAndTail - fresh.crammedLoop
	originalLow := original.Words - original.duplicatesAndTail
	if fresh.rereads {
		originalLow -= original.crammedLoop
	}
	collapsed := wordRate(freshLow, fresh.DurationSec) < plausibleMinWPM &&
		wordRate(originalLow, original.DurationSec) >= plausibleMinWPM
	switch {
	case collapsed || wordRate(fresh.Words, fresh.DurationSec) > plausibleMaxWPM:
		return AdoptDecision{Adopt: false, Reason: reasonFreshImplausible}
	case fresh.LoopWords > original.LoopWords && !recoversCollapse(original, fresh):
		return AdoptDecision{Adopt: false, Reason: "fresh run loops over more words; keep original"}
	case fresh.narration() < original.narration():
		return AdoptDecision{Adopt: false, Reason: "fresh run dropped narration the original had outside its loops; keep original"}
	}
	return AdoptDecision{Adopt: true, Reason: "fresh run no loopier (or with one short repeated line over a collapse) and keeps the narration; adopt"}
}

// recoversCollapse reports a re-run at narration rate, its filler aside, over an
// original below it, its filler included (AdoptFresh's "plausible where the
// original was not"), that reads the original's text again and whose only finding is
// a single short repeated line: "No. No. No." in dialogue, not a decode that
// degenerated. Other words at narration rate are a hallucination as likely as the
// chapter, so an original with nothing to compare is kept. With an unknown duration
// it never does.
func recoversCollapse(original, fresh AdoptStats) bool {
	return fresh.oneRepeat && fresh.rereads &&
		wordRate(fresh.narration(), fresh.DurationSec) >= plausibleMinWPM &&
		wordRate(original.Words, original.DurationSec) < plausibleMinWPM
}
