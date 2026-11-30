package repair

import (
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
}

// ReadalongStats measures the QA signals on a chapter's original and its re-run
// (qa.CountReadalongRepair). A missing original is the zero Transcript.
func ReadalongStats(original, fresh transcript.Transcript, durationSec float64) (orig, rerun AdoptStats) {
	o, f := qa.CountReadalongRepair(original, fresh)
	return readalongStats(o, durationSec), readalongStats(f, durationSec)
}

func readalongStats(c qa.ReadalongCounts, durationSec float64) AdoptStats {
	return AdoptStats{
		Words: c.Words, DurationSec: durationSec, LoopWords: c.Noise,
		duplicatesAndTail: c.DuplicatesAndTail,
	}
}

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
// its findings. For the low-rate check, discount duplicate copies and the timed
// burst that could have raised a sparse original above the narration band. A
// 6-gram alone can recur throughout a narrated chapter.
func AdoptFreshReadalong(original, fresh AdoptStats) AdoptDecision {
	freshRate := wordRate(fresh.Words, fresh.DurationSec)
	originalRate := wordRate(original.Words-original.duplicatesAndTail, original.DurationSec)
	switch {
	case freshRate > plausibleMaxWPM ||
		(fresh.DurationSec > 0 && freshRate < plausibleMinWPM && originalRate >= plausibleMinWPM):
		return AdoptDecision{Adopt: false, Reason: reasonFreshImplausible}
	case fresh.LoopWords > original.LoopWords:
		return AdoptDecision{Adopt: false, Reason: "fresh run loops over more words; keep original"}
	case fresh.Words-fresh.LoopWords < original.Words-original.LoopWords:
		return AdoptDecision{Adopt: false, Reason: "fresh run dropped narration the original had outside its loops; keep original"}
	}
	return AdoptDecision{Adopt: true, Reason: "fresh run no loopier and keeps the narration; adopt"}
}
