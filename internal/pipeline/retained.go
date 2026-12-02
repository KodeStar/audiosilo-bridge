package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/fsutil"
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
// only by a run under the same ones. A blank field is unknown.
type ASRSettings struct {
	Model    string
	Language string
}

// ASRSettings reports the model and language the asr stage transcribes with.
func (e *Executor) ASRSettings() ASRSettings {
	e.mu.Lock()
	defer e.mu.Unlock()
	return ASRSettings{Model: e.asr.Model, Language: e.asr.Language}
}

// KeptTranscription checks every raw chapter against the manifest and its
// recorded ASR fingerprint and settings (want, the new run's). Older runs can
// predate the fingerprint or the settings: only a recorded setting that differs
// from a known one rules the transcript out, or a record of segments decoded
// under two configured settings (asrProvenance.SettingsChanged).
func KeptTranscription(ctx context.Context, dir string, m audio.Manifest, want ASRSettings) (bool, error) {
	if len(m.Chapters) == 0 {
		return false, nil
	}
	var provenance asrProvenance
	raw, err := os.ReadFile(filepath.Join(dir, asrInfoName)) //nolint:gosec // the retained run's provenance
	switch {
	case err == nil:
		if json.Unmarshal(raw, &provenance) != nil {
			return false, nil
		}
	case !errors.Is(err, os.ErrNotExist):
		return false, err
	}
	if provenance.SettingsChanged || settingDiffers(provenance.Model, want.Model) || settingDiffers(provenance.Language, want.Language) {
		return false, nil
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

// settingDiffers reports a recorded ASR setting known to differ from the new
// run's (a blank one on either side is unknown).
func settingDiffers(recorded, want string) bool {
	return recorded != "" && want != "" && recorded != want
}

// RestorePartialTranscripts lets Generate recover a read-along's marked chapters
// before QA, dropping their repaired and corrected text (the QA rounds find any
// loop again). The sweep handles missing and unreadable transcripts itself.
func RestorePartialTranscripts(ctx context.Context, workDir string, m audio.Manifest) error {
	prov := readASRProvenance(workDir)
	for _, c := range m.Chapters {
		if err := ctx.Err(); err != nil {
			return err
		}
		tr, err := transcript.ReadNormalized(filepath.Join(workDir, transcript.JSONDir), c.Chapter)
		if err != nil || !tr.FromIncompleteRaw {
			continue
		}
		full, _, err := sanitizedChapter(workDir, prov, c.Chapter)
		if err != nil || full.FromIncompleteRaw {
			continue // keep the surviving text and its warning
		}
		// A clip repair or spelling pass made from the partial text is stale, and
		// the text readers would prefer it. As an adopt does, drop it before the
		// layers, the JSON last, so a stop between them restores again.
		removeChapterDerived(workDir, c.Chapter)
		if err := writeChapterLayers(workDir, full); err != nil {
			return err
		}
	}
	return nil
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
