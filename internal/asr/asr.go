// Package asr runs local speech-to-text over a book's chapter FLACs. It abstracts
// two backends behind one interface so the pipeline is hardware-agnostic:
//
//   - mlx-whisper (darwin/arm64): the validated path, managing its own pinned
//     Python venv under <data>/tools/mlx-venv and letting mlx-whisper fetch the
//     Hugging Face model on first run.
//   - whisper-cpp (every platform): a whisper-cli binary - resolved locally, or
//     auto-downloaded (a prebuilt from the pinned release, when tools.auto_download
//     is on) - plus a ggml model this package downloads into <data>/tools/models.
//
// A backend produces the RAW per-chapter output byte-for-byte; normalization into
// the audiosilo-transcript/v1 contract (and NaN sanitizing) is internal/transcript's
// job, kept separate so a backend stays a thin exec wrapper. The one hard rule the
// whole product enforces (EXTRACTION-AUDIO.md) is one ASR job at a time - Metal
// contention makes concurrent jobs slower - which the scheduler guarantees via its
// capacity-1 ASR lane; this package does not itself serialize.
package asr

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/toolfetch"
)

// Backend IDs (also the config values and the transcript provenance strings).
const (
	IDMLXWhisper = "mlx-whisper"
	IDWhisperCpp = "whisper-cpp"
)

// Device is the informational accelerator a backend runs on, diagnostic in M3a
// (asr.device is not yet a real control knob). The vocabulary is owned by
// toolfetch - its whisper-cli release asset table is keyed on it - so these are
// aliases keeping asr call sites short.
const (
	DeviceMetal  = toolfetch.DeviceMetal
	DeviceCUDA   = toolfetch.DeviceCUDA
	DeviceVulkan = toolfetch.DeviceVulkan
	DeviceCPU    = toolfetch.DeviceCPU
)

// Default models for each backend when config leaves asr.model empty.
const (
	DefaultMLXModel        = "mlx-community/whisper-large-v3-turbo"
	DefaultWhisperCppModel = "ggml-large-v3-turbo.bin"
)

// DefaultLanguage is the transcription language when config leaves asr.language
// empty.
const DefaultLanguage = "en"

// DefaultModelFor returns the default model identifier a backend uses when config
// leaves asr.model empty, so a caller can record accurate provenance without
// asking the backend. An unknown backend id returns "".
func DefaultModelFor(backendID string) string {
	switch backendID {
	case IDMLXWhisper:
		return DefaultMLXModel
	case IDWhisperCpp:
		return DefaultWhisperCppModel
	default:
		return ""
	}
}

// Capability describes a backend's readiness, surfaced on /system so the operator
// can see whether ASR will run and on what device. Detail carries a human message
// when Available is false (e.g. "python3 not found").
type Capability struct {
	Backend   string `json:"backend"`
	Available bool   `json:"available"`
	Device    string `json:"device"`
	Version   string `json:"version"`
	Detail    string `json:"detail"`
}

// IDWorker identifies the routed backend while it would dispatch to a worker.
const IDWorker = "worker"

// Decode describes the successful attempt for one segment. A worker supplies
// its own model, device and decode time.
type Decode struct {
	Backend string  `json:"backend"`
	Device  string  `json:"device"`
	Model   string  `json:"model"`
	Remote  bool    `json:"remote"`
	Seconds float64 `json:"decode_seconds,omitempty"`
}

// Job is one chapter transcription: the input FLAC, the directory the raw output
// is written into (the backend names the file from the FLAC stem), the chapter
// number, an optional initial prompt (VERIFIED spellings only - never seeded
// guesses, which make a wrong spelling recur), and the language.
type Job struct {
	Result        *Decode // optional destination for the actual route and decode time
	Audio         string
	OutDir        string
	Chapter       int
	InitialPrompt string
	Language      string
	// NoContext disables context-conditioning across decode windows (the prior
	// window's text is not fed as context for the next). It is used by the
	// repair-path re-transcription so a deterministic Whisper repetition collapse
	// does not replay identically on every retry; first-pass ASR leaves it false.
	NoContext bool
	// Start and Duration place the audio in the book, in seconds (0 when not
	// known, as for a repair clip). A local backend reads only Duration
	// (DecodeLimit); a remote worker's task carries both (the transcript's times
	// stay relative to the audio either way).
	Start    float64
	Duration float64
}

// minDecodeLimit is the shortest DecodeLimit, and the limit for audio of an
// unknown length. A var so tests can shorten it.
var minDecodeLimit = 2 * time.Hour

// DecodeLimit is the longest a local backend's tool may run on one segment: the
// backstop that ends a hung one. It follows the audio's length and the device
// (a CPU is the slow one), so it stays past the bound the pipeline sets on a
// chapter's decode (asrChapterDecodeBound): that one has to end a slow decode,
// as it retries it and then parks, where a tool killed here fails the book.
func DecodeLimit(audioSeconds float64, device string) time.Duration {
	multiple := 4.0
	if device == DeviceCPU {
		multiple = 12
	}
	return max(minDecodeLimit, time.Duration(multiple*audioSeconds*float64(time.Second)))
}

// Backend is one ASR implementation. Detect is cheap and side-effect-free (probe
// availability + device). EnsureReady is idempotent and may be expensive (build a
// venv, download a binary/model); it is called once before a book's chapters and
// works against the backend's own configured data dir (from SelectConfig - it
// takes no dataDir parameter, so EnsureReady and Transcribe can never validate
// one directory and resolve another). Transcribe runs ONE chapter to a raw output
// file; per-chapter resume is the caller's concern (the pipeline skips chapters
// whose raw output already parses complete).
type Backend interface {
	ID() string
	Detect(ctx context.Context) (Capability, error)
	EnsureReady(ctx context.Context) error
	Transcribe(ctx context.Context, job Job) error
}

// SelectConfig chooses and configures a backend. Backend is "auto" (or ""),
// "mlx-whisper", or "whisper-cpp". Model/Language fall back to the backend
// defaults. WhisperCLIPath is an explicit whisper-cli location ("" resolves it).
// AutoDownload mirrors tools.auto_download: when set, the whisper-cpp backend may
// fetch a prebuilt whisper-cli binary from the pinned release if none resolves
// locally (Detect then reports available on a supported platform, and EnsureReady
// performs the fetch). DataDir is the daemon data dir; backends derive
// <DataDir>/tools/... from it.
type SelectConfig struct {
	Backend        string
	Model          string
	Language       string
	WhisperCLIPath string
	// Threads is whisper-cli's -t (0 leaves whisper.cpp's own default, 4).
	// mlx-whisper ignores it.
	Threads      int
	AutoDownload bool
	DataDir      string
	Log          *slog.Logger
}

// Select resolves the configured (or auto-detected) backend and reports its
// capability. It never fails for an unavailable backend: it returns a non-nil
// Backend whose Transcribe surfaces a clear error, plus a Capability with
// Available=false and a Detail message, so /system can explain the state and the
// pipeline fails the book cleanly. It errors only on an unknown backend name.
//
// auto = mlx-whisper on darwin/arm64 when python3 is present, else whisper-cpp
// when a whisper-cli binary is found, else unavailable.
func Select(ctx context.Context, cfg SelectConfig) (Backend, Capability, error) {
	cfg.Log = orDiscard(cfg.Log)
	switch normalizeBackend(cfg.Backend) {
	case "mlx-whisper":
		b := newMLXWhisper(cfg)
		cap, _ := b.Detect(ctx)
		return b, cap, nil
	case "whisper-cpp":
		b := newWhisperCpp(cfg)
		cap, _ := b.Detect(ctx)
		return b, cap, nil
	case "auto":
		return selectAuto(ctx, cfg)
	default:
		return nil, Capability{}, fmt.Errorf("unknown asr.backend %q (want auto, %s, or %s)", cfg.Backend, IDMLXWhisper, IDWhisperCpp)
	}
}

// selectAuto prefers mlx-whisper on Apple Silicon (with python3), then a resolved
// whisper-cli, else returns the mlx backend carrying an unavailable capability so
// /system still names a sensible default and explains why it cannot run.
func selectAuto(ctx context.Context, cfg SelectConfig) (Backend, Capability, error) {
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		mlx := newMLXWhisper(cfg)
		if cap, _ := mlx.Detect(ctx); cap.Available {
			return mlx, cap, nil
		}
	}
	wc := newWhisperCpp(cfg)
	if cap, _ := wc.Detect(ctx); cap.Available {
		return wc, cap, nil
	}
	// Nothing available: report the platform-appropriate default's capability so the
	// Detail explains the fix (install python3+mlx, or install whisper.cpp).
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		mlx := newMLXWhisper(cfg)
		cap, _ := mlx.Detect(ctx)
		return mlx, cap, nil
	}
	cap, _ := wc.Detect(ctx)
	return wc, cap, nil
}

// normalizeBackend maps "" to "auto" and passes through the known values.
func normalizeBackend(b string) string {
	if b == "" {
		return "auto"
	}
	return b
}

// toolsDir is the shared <data>/tools directory a backend caches its venv/model
// under, derived from the daemon data dir.
func toolsDir(dataDir string) string { return filepath.Join(dataDir, "tools") }

// outputStem is the raw-output basename (no extension) a backend writes for an
// input audio file: the input's own stem (mlx_whisper --output-dir and whisper-cli
// -of both name from the input stem). It is the single authority for that naming.
func outputStem(audioPath string) string {
	return strings.TrimSuffix(filepath.Base(audioPath), filepath.Ext(audioPath))
}

// RawOutputName is the raw JSON filename a backend writes for an input audio
// file: <audio-stem>.json in Job.OutDir (mlx_whisper --output-dir and
// whisper-cli -of both name from the input stem). Callers reading the raw
// after Transcribe must derive the name from the audio path via this helper,
// never assume a chNNN stem - the tail-clip repair transcribes t%03d.flac.
func RawOutputName(audioPath string) string { return outputStem(audioPath) + ".json" }

// orDiscard returns log, or a discard logger when log is nil, so a directly
// constructed backend (and Select) never nil-panics on a log call.
func orDiscard(log *slog.Logger) *slog.Logger {
	if log != nil {
		return log
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
