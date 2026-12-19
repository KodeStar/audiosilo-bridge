package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"

	"github.com/kodestar/audiosilo-bridge/internal/asr"
	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/fsutil"
	"github.com/kodestar/audiosilo-bridge/internal/qa"
	"github.com/kodestar/audiosilo-bridge/internal/repair"
	"github.com/kodestar/audiosilo-bridge/internal/transcript"
)

// manifestAtBook resolves source reads against the engine book. It never writes
// the manifest: the stored one stays as ASR fingerprinted it across a move, until
// chapter detection writes its detected manifest (made at the book's place now).
func manifestAtBook(m audio.Manifest, source string) (audio.Manifest, error) {
	if source == "" || source == m.Source || (m.Style != audio.StyleFiles && source == filepath.Dir(m.Source)) {
		return m, nil
	}
	src, err := audio.ResolveSourceWithin(source, SourceStatWait)
	if err != nil {
		return m, err
	}
	if m.Style != audio.StyleFiles && src.Style == audio.StyleMarkers {
		m.Source = src.BookFile
		return m, nil
	}
	if m.Style != audio.StyleFiles || src.Style != audio.StyleFiles {
		return m, errors.New("the moved book has a different audio layout")
	}
	files := make(map[string]string, len(src.Files))
	for _, f := range src.Files {
		files[filepath.Base(f)] = f
	}
	m.Chapters = slices.Clone(m.Chapters)
	for i, c := range m.Chapters {
		f, ok := files[filepath.Base(c.FilePath)]
		if !ok {
			return m, fmt.Errorf("the moved book has no audio file %q", filepath.Base(c.FilePath))
		}
		m.Chapters[i].FilePath = f
	}
	m.Source = source
	return m, nil
}

// ASRSettings are the settings that shape a transcript: a kept one is reused
// only by a run under the same ones. Model and Language are the configured
// ones (blank: not loaded yet, and nothing is reused); WorkerModels are the
// models of the paired ASR workers (connected or not: a restart, or the only
// worker offline a while, never rules out what they decoded), which decode a
// new run's segments with their own.
type ASRSettings struct {
	Model        string
	Language     string
	WorkerModels []string
}

// decodes reports whether a segment decoded by model would be decoded by the
// same model now: the Bridge's own, or a paired worker's.
func (s ASRSettings) decodes(model string) bool {
	return model == s.Model || slices.Contains(s.WorkerModels, model)
}

// ASRSettings reports the model and language the asr stage transcribes with.
func (e *Executor) ASRSettings() ASRSettings {
	e.mu.Lock()
	defer e.mu.Unlock()
	return ASRSettings{Model: e.asr.Model, Language: e.asr.Language}
}

// KeptTranscription checks every raw chapter against the manifest and its
// recorded ASR fingerprint and settings (want, the new run's: SettingsMatch).
func KeptTranscription(ctx context.Context, dir string, m audio.Manifest, want ASRSettings) (bool, error) {
	if len(m.Chapters) == 0 {
		return false, nil
	}
	provenance, ok, err := readKeptProvenance(dir)
	if err != nil || !ok || !provenance.matches(want) {
		return false, err
	}
	if sum := provenance.ManifestSHA; sum != "" {
		fp, err := manifestFingerprint(dir)
		if err != nil || fp != sum {
			return false, err
		}
	}
	for _, c := range m.Chapters {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if !rawComplete(filepath.Join(dir, transcript.RawDir, transcript.RawName(c.Chapter))) {
			return false, nil
		}
	}
	return true, nil
}

// SettingsMatch reports whether the transcripts kept in dir were made under the
// settings a new run would use (want), for a reuse that takes them as they are
// (a read-along's, a chapters run continued): KeptTranscription's settings rule
// without its completeness checks.
func SettingsMatch(dir string, want ASRSettings) (bool, error) {
	provenance, ok, err := readKeptProvenance(dir)
	return ok && provenance.matches(want), err
}

// readKeptProvenance reads dir's asr.json: ok false for one that can't be
// parsed, a zero record (every setting unknown) for none.
func readKeptProvenance(dir string) (asrProvenance, bool, error) {
	var provenance asrProvenance
	raw, err := os.ReadFile(filepath.Join(dir, asrInfoName)) //nolint:gosec // the retained run's provenance
	switch {
	case err == nil:
		if json.Unmarshal(raw, &provenance) != nil {
			return provenance, false, nil
		}
	case !errors.Is(err, os.ErrNotExist):
		return provenance, false, err
	}
	return provenance, true, nil
}

// matches reports whether a transcript recorded as p is one a run under want
// would make. Settings not loaded yet (want blank) never match. Older runs can
// predate the record: only a recorded setting that differs rules the transcript
// out, or a record of segments decoded under two configured settings
// (SettingsChanged), or a segment decoded by a model that wouldn't decode it now
// (a worker's model changed, or that worker was revoked).
func (p asrProvenance) matches(want ASRSettings) bool {
	if want.Model == "" || want.Language == "" {
		return false
	}
	if p.SettingsChanged || settingDiffers(p.Model, want.Model) || settingDiffers(p.Language, want.Language) {
		return false
	}
	for _, segs := range []map[int]asr.Decode{p.Segments, p.Windows} {
		for _, seg := range segs {
			if seg.Model != "" && !want.decodes(seg.Model) {
				return false
			}
		}
	}
	return true
}

// settingDiffers reports a recorded ASR setting known to differ from the new
// run's (a blank one on either side is unknown).
func settingDiffers(recorded, want string) bool {
	return recorded != "" && want != "" && recorded != want
}

// RestorePartialTranscripts lets Generate recover a read-along's marked chapters
// before QA, dropping their repaired and corrected text (the QA rounds find any
// loop again). The sweep handles missing and malformed transcripts itself; a read that
// fails any other way is an error, the chapter maybe one to restore.
func RestorePartialTranscripts(ctx context.Context, workDir string, m audio.Manifest) error {
	prov := readASRProvenance(workDir)
	for _, c := range m.Chapters {
		if err := ctx.Err(); err != nil {
			return err
		}
		tr, err := transcript.ReadNormalized(filepath.Join(workDir, transcript.JSONDir), c.Chapter)
		if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, transcript.ErrMalformed) {
			return fmt.Errorf("read chapter %d transcript: %w", c.Chapter, err)
		}
		if err != nil || !tr.FromIncompleteRaw {
			continue
		}
		if _, err := restorePartialChapter(workDir, prov, c.Chapter, tr); err != nil {
			return err
		}
	}
	return nil
}

// restorePartialChapter rebuilds the layers of a marked chapter if its full raw
// is back. Until the JSON is committed, a retry still sees the mark. A failed read is
// errReadChapter, to be tried again; a raw that was read and can't be used leaves
// the chapter as it is.
func restorePartialChapter(workDir string, prov asrProvenance, chapter int, tr transcript.Transcript) (transcript.Transcript, error) {
	full, found, err := sanitizedChapter(workDir, prov, chapter)
	if errors.Is(err, errReadChapter) {
		return tr, err
	}
	if err != nil || !found || full.FromIncompleteRaw {
		return tr, nil
	}
	// Keep the preferred text until the new base text is on disk.
	if err := transcript.WriteText(filepath.Join(workDir, transcript.TextDir), chapter, transcript.PlainText(full)); err != nil {
		return tr, err
	}
	removeChapterDerived(workDir, chapter)
	// A stale layer that could not be removed is still the text readers take, so
	// the chapter stays marked partial and the job's warning names it.
	if hasChapterDerived(workDir, chapter) {
		return tr, nil
	}
	// The shared writer commits the JSON last (the text it writes again is the same).
	if err := writeChapterLayers(workDir, full); err != nil {
		return tr, err
	}
	return full, nil
}

// An older adoption copied the fresh raw into the chapter and normalized it.
// The repair outcome survives scratch cleanup. If the outcome is missing or
// superseded, identical retained raw copies can still identify the adoption.
func (e *Executor) markLegacyPartial(workDir string, chapter int, outcome repairOutcome) bool {
	name := transcript.RawName(chapter)
	freshPath := filepath.Join(workDir, repair.RetranscribeDir, name)
	adopted := outcome.Action == string(qa.ActionRetranscribe) && outcome.Outcome == outcomeAdopted
	// A raw damaged after the transcript was written cannot establish its
	// origin. Without the fresh copy, require the recorded adoption and the
	// original write order as well as an exact normalized match.
	// The fresh copy is read only for a raw that isn't complete: every chapter a
	// current adoption replaced has a complete raw, and each QA sweep comes here.
	fi, ferr := os.Stat(freshPath)
	if ferr != nil && (!adopted || !errors.Is(ferr, os.ErrNotExist)) {
		return false
	}
	rawPath := filepath.Join(workDir, transcript.RawDir, name)
	// A retained copy of another size (a kept or cut-short re-run) can't match, so
	// the raw is not read for it.
	ri, err := os.Stat(rawPath)
	if err != nil || (ferr == nil && ri.Size() != fi.Size()) {
		return false
	}
	raw, err := os.ReadFile(rawPath) //nolint:gosec // the chapter's immutable raw
	if err != nil || transcript.Complete(raw) {
		return false
	}
	if ferr == nil {
		fresh, err := os.ReadFile(freshPath) //nolint:gosec // the chapter's repair scratch
		if err != nil || !bytes.Equal(raw, fresh) {
			return false
		}
	}
	jsonDir := filepath.Join(workDir, transcript.JSONDir)
	tr, err := transcript.ReadNormalized(jsonDir, chapter)
	if err != nil || tr.FromIncompleteRaw || tr.Chapter != chapter {
		return false
	}
	if ferr != nil {
		ji, jerr := os.Stat(filepath.Join(jsonDir, transcript.JSONName(chapter)))
		if jerr != nil || ri.ModTime().After(ji.ModTime()) {
			return false
		}
	}
	derived, err := transcript.Normalize(raw, transcript.Meta{Chapter: chapter, Backend: tr.Backend, Model: tr.Model, Language: tr.Language})
	if err != nil || !reflect.DeepEqual(derived, tr) {
		return false
	}
	tr.FromIncompleteRaw = true
	if err := transcript.WriteNormalized(jsonDir, tr); err != nil {
		e.log.Warn("could not save the partial transcript mark", "chapter", chapter, "err", err)
	}
	return true // the current run can still report the loss if the mark could not be saved
}

// SeedTranscription installs just the immutable inputs a fresh run needs
// after ASR. Agent outputs, filing history and stage sentinels start fresh.
func SeedTranscription(ctx context.Context, src, dst string, m audio.Manifest) error {
	if err := os.MkdirAll(filepath.Join(dst, transcript.RawDir), 0o750); err != nil {
		return err
	}
	names := []string{audio.ManifestName, audio.ProbeName}
	if fsutil.IsFile(filepath.Join(src, asrInfoName)) {
		names = append(names, asrInfoName)
	}
	if m.Detected {
		names = append(names, detectedChaptersName, detectedPositionsName)
	}
	for _, c := range m.Chapters {
		names = append(names, filepath.Join(transcript.RawDir, transcript.RawName(c.Chapter)))
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		from, to := filepath.Join(src, name), filepath.Join(dst, name)
		if err := os.Link(from, to); err == nil {
			continue
		} else if !fsutil.LinkUnsupported(err) {
			return err
		}
		info, err := os.Stat(from)
		if err != nil {
			return err
		}
		if err := fsutil.CopyFile(from, to, info.Mode().Perm()); err != nil {
			return err
		}
		// In particular, probe's original time bounds the audio freshness check.
		if err := os.Chtimes(to, info.ModTime(), info.ModTime()); err != nil {
			return err
		}
	}
	return nil
}
