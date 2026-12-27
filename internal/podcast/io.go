package podcast

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/fsutil"
	"golang.org/x/text/unicode/norm"
)

var ErrInvalidFile = errors.New("invalid feed.json")

// ErrSavedTooLarge is an ErrTooLarge of the show's own feed.json, past the
// reader's cap, told apart from a feed the host sent too large.
var ErrSavedTooLarge = fmt.Errorf("%w: the saved feed.json", ErrTooLarge)

// maxReadBytes is the reader's cap (the server reads up to the same 32 MiB);
// the Bridge writes at most MaxFileBytes.
const maxReadBytes = 32 << 20

var showIDPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)

// readHook, when a test sets it, is called once per feed.json parsed.
var readHook func(show string)

// Read parses show's feed.json, whose episodes must all live in show.
func Read(root *os.Root, show string) (*Feed, error) {
	f, err := readFile(root, show)
	if err != nil {
		return nil, err
	}
	if !episodesIn(f, show) {
		return nil, ErrInvalidFile
	}
	return f, nil
}

// readFile parses show's feed.json (a regular file in a real folder) without
// checking which folder its episode paths name.
func readFile(root *os.Root, show string) (*Feed, error) {
	if !ValidShow(show) {
		return nil, ErrInvalidFile
	}
	info, err := root.Lstat(show)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, ErrInvalidFile
	}
	name := show + "/feed.json"
	info, err = root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrInvalidFile
	}
	if info.Size() > maxReadBytes {
		return nil, ErrSavedTooLarge
	}
	rd, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer rd.Close()
	b, err := io.ReadAll(io.LimitReader(rd, maxReadBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxReadBytes {
		return nil, ErrSavedTooLarge
	}
	if readHook != nil {
		readHook(show)
	}
	var f Feed
	if json.Unmarshal(b, &f) != nil || f.Version != Version || !showIDPattern.MatchString(f.ShowID) || len(f.Episodes) > MaxEpisodes {
		return nil, ErrInvalidFile
	}
	return &f, nil
}

// episodesIn reports whether every episode path of f is a distinct audio file
// directly in show.
func episodesIn(f *Feed, show string) bool {
	used := map[string]bool{}
	for _, e := range f.Episodes {
		parts := strings.Split(e.Path, "/")
		if len(parts) != 2 || parts[0] != show || !ValidShow(parts[1]) || path.Clean(e.Path) != e.Path || !IsAudioExtension(strings.TrimPrefix(strings.ToLower(path.Ext(e.Path)), ".")) || used[e.Path] {
			return false
		}
		used[e.Path] = true
	}
	return true
}

// ReadMoved is Read for a show folder that may have been renamed by hand: its
// feed.json still names every episode under the folder's old name. It answers
// that old name, or "" when the episodes live in show (as Read) or in show
// spelt in another Unicode normal form that opens the same folder (a
// normalising filesystem's, SameName): not a rename, and nothing is
// rewritten, as the server compares the feed's paths byte for byte. The
// caller then works under the feed's spelling (FeedFolder). A feed whose
// old-name folder still holds the same show is a copy, not a rename:
// ErrInvalidFile, as is a feed whose episodes name no single folder. An old
// name that now holds another show (two folders' names swapped by hand, or
// another show moved there) or no show at all is a rename. An old-name folder
// whose own feed.json cannot be read refuses too: it may be the show's. So
// does one still there without a feed.json that holds audio or a partial of
// the Bridge's (stillHolds, ErrHeld): that is the show's own folder that lost
// its feed.json, so a copy of it (a backup) is never taken in, which would
// leave the audio and the downloads behind. A new empty folder made at the
// old name after a rename by hand holds neither.
func ReadMoved(root *os.Root, show string) (*Feed, string, error) {
	f, err := readFile(root, show)
	if err != nil {
		return nil, "", err
	}
	if episodesIn(f, show) {
		return f, "", nil
	}
	from := path.Dir(f.Episodes[0].Path)
	if from == show || !ValidShow(from) || !episodesIn(f, from) {
		return nil, "", ErrInvalidFile
	}
	if SameFolder(root, from, show) {
		// The old name spells this very folder otherwise. Only in its normal
		// form (NFC and NFD, on a normalising filesystem): the same name, kept
		// as the feed spells it. In case on a case-insensitive filesystem
		// (APFS, SMB): a rename, when show is the folder's name on disk; the
		// old spelling is never adopted back.
		if SameName(from, show) {
			return f, "", nil
		}
		if real, err := RealName(root, show); err != nil || real != show {
			return nil, "", ErrInvalidFile
		}
		return f, from, nil
	}
	held, err := readFile(root, from)
	switch {
	case err == nil:
		if held.ShowID == f.ShowID {
			return nil, "", ErrInvalidFile
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, "", ErrInvalidFile
	case stillHolds(root, from):
		return nil, from, ErrHeld
	}
	return f, from, nil
}

// SameFolder reports whether a and b, two spellings of a show folder's name in
// root, open one folder (a case-insensitive or normalising filesystem). The
// folders' file identity alone does not prove it: some FUSE and CIFS mounts
// (noserverino) give two folders one inode number. So the names must differ
// only in case or normal form (no filesystem opens a folder by another name),
// both must open one feed.json (one file, size and time), and the library's
// listing must not hold both spellings. Anything that disagrees, or cannot be
// read to tell, says two folders: a caller then treats a like-named folder as
// a copy and leaves it alone.
func SameFolder(root *os.Root, a, b string) bool {
	if a == b {
		return true
	}
	if foldName(a) != foldName(b) || !bothAre(root, a, b, identical) {
		return false
	}
	// A feed.json a job replaces between the two looks at it is two files only
	// once: asked again.
	one := false
	for try := 0; try < 2 && !one; try++ {
		one = bothAre(root, a+"/feed.json", b+"/feed.json", SameStat)
	}
	if !one {
		return false
	}
	names, err := listNames(root, ".")
	return err == nil && (!slices.Contains(names, a) || !slices.Contains(names, b))
}

// bothAre reports whether a and b in root are both there and same holds of them.
func bothAre(root *os.Root, a, b string, same func(x, y os.FileInfo) bool) bool {
	x, err := root.Lstat(a)
	if err != nil {
		return false
	}
	y, err := root.Lstat(b)
	return err == nil && same(x, y)
}

// identical is os.SameFile; tests replace it to stand in for a filesystem that
// gives two files one inode number.
var identical = os.SameFile

// SameStat reports whether a and b are one file with the same size and
// modification time: a file read once that nothing has written since.
func SameStat(a, b os.FileInfo) bool {
	return identical(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// listHook, when a test sets it, is called once per folder listNames lists.
var listHook func(dir string)

// listNames is the names in dir, as the filesystem spells them.
func listNames(root *os.Root, dir string) ([]string, error) {
	if listHook != nil {
		listHook(dir)
	}
	d, err := root.Open(dir)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.Readdirnames(-1)
}

// RealName is name (a show folder, or any path in root) as its parent folder
// spells its last component on disk. A case-insensitive filesystem (macOS
// APFS, SMB shares) opens "Show" for a folder renamed by hand to "show", so a
// job naming the old spelling would read, lock and write the folder under a
// name that is no longer its own. name itself when that is how it is spelt,
// when it is spelt so but for its Unicode normal form (SameName: the same
// name, which a normalising filesystem stores in either form; the feed's
// paths keep name's), or when no entry of its parent is the same file under a
// name differing only in case or normal form; the Lstat's error when name is
// not there. The parent is listed only where names are not told apart by case
// (caseMatters).
func RealName(root *os.Root, name string) (string, error) {
	st, err := root.Lstat(name)
	if err != nil {
		return name, err
	}
	dir, base := path.Split(name)
	if caseMatters(root, dir, base, st) {
		return name, nil
	}
	parent := strings.TrimSuffix(dir, "/")
	if parent == "" {
		parent = "."
	}
	names, err := listNames(root, parent)
	if err != nil {
		return name, err
	}
	if slices.Contains(names, base) {
		return name, nil
	}
	real := name
	for _, n := range names {
		if foldName(n) != foldName(base) {
			continue
		}
		if other, err := root.Lstat(dir + n); err != nil || !identical(st, other) {
			continue
		}
		if SameName(n, base) {
			return name, nil
		}
		real = dir + n
	}
	return real, nil
}

// caseMatters reports whether dir's filesystem is proven to tell names apart
// by case, so that base, which opens st there, is how the entry is spelt (but
// for its normal form): base with one ASCII letter in the other case opens
// nothing, or another file. false when it cannot tell (no such letter, another
// failure).
func caseMatters(root *os.Root, dir, base string, st os.FileInfo) bool {
	i := strings.IndexFunc(base, func(r rune) bool { return 'a' <= r|0x20 && r|0x20 <= 'z' })
	if i < 0 {
		return false
	}
	other, err := root.Lstat(dir + base[:i] + string(base[i]^0x20) + base[i+1:])
	return errors.Is(err, os.ErrNotExist) || err == nil && !identical(st, other)
}

// SameName reports whether a and b are one name: spelt alike, or in two
// Unicode normal forms (NFC and NFD). A normalising filesystem (APFS, SMB)
// opens either and may list either, so a folder whose spelling differs from
// its feed's only so was never renamed.
func SameName(a, b string) bool {
	return a == b || norm.NFC.String(a) == norm.NFC.String(b)
}

// FeedFolder is show, a folder f was read from (ReadMoved), as f's episodes
// spell it: their folder when it is show in another normal form (SameName)
// that opens this very folder (a normalising filesystem), else show. A job
// works under that spelling, so no episode path it writes spells the folder
// otherwise than the feed already does. On a filesystem that keeps names as
// given (Linux), the two forms are two names: a folder renamed by hand from
// one to the other, or a second folder in the other form, is never answered
// by a spelling that is not there or is another folder's.
func FeedFolder(root *os.Root, f *Feed, show string) string {
	if len(f.Episodes) > 0 {
		if from := path.Dir(f.Episodes[0].Path); from != show && SameName(from, show) && SameFolder(root, from, show) {
			return from
		}
	}
	return show
}

// ErrHeld is ReadMoved's refusal of a folder whose old name is still there
// without a feed.json, holding audio or an owned temp (stillHolds). It is an
// ErrInvalidFile. Nothing lifts it but those files (or the copy) going by
// hand, as no sweep reads a folder with no feed.json, so the job that meets
// it says so in the log: ReadMoved answers the old name with it, the one
// refusal that names a folder.
var ErrHeld = fmt.Errorf("%w: the folder its episodes name still holds audio or a partial", ErrInvalidFile)

// stillHolds reports whether from, the old name of a folder whose feed.json
// names its episodes there, is still there holding an audio file or an owned
// temp (a download's partial, an install's staged audio), or cannot be listed
// to tell (listFolder: a link or a file there refuses too). Any audio file
// counts, not only the episodes the feed.json read names: a backup made
// before an episode joined the feed does not name it, and a filesystem that
// normalises names spells an episode's otherwise. A folder that is gone holds
// nothing.
func stillHolds(root *os.Root, from string) bool {
	entries, err := listFolder(root, from)
	if err != nil {
		return true
	}
	for _, e := range entries {
		if OwnedTemp(e.Name()) || IsAudioExtension(strings.TrimPrefix(strings.ToLower(path.Ext(e.Name())), ".")) {
			return true
		}
	}
	return false
}

// Write changes updated_at only when another field changed. Removed episode
// descriptions, then the show notes' stamps, are expendable when the
// serialized file reaches its cap (encode); f is compared as it would be
// written, so a poll of an unchanged feed over the cap writes nothing.
func Write(root *os.Root, show string, f *Feed, now time.Time) (bool, error) {
	if err := prepare(show, f); err != nil {
		return false, err
	}
	old, err := Read(root, show)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	data, err := encode(show, f, now)
	if err != nil {
		return false, err
	}
	if sameFeed(old, f) {
		f.UpdatedAt = old.UpdatedAt
		return false, nil
	}
	if err := WriteAtomic(root, show, "feed.json", data); err != nil {
		return false, err
	}
	return true, nil
}

// sameFeed is whether f says what old, the feed.json on disk (nil: none),
// says, updated_at aside.
func sameFeed(old, f *Feed) bool {
	if old == nil {
		return false
	}
	copyOld, copyNew := *old, *f
	copyOld.UpdatedAt, copyNew.UpdatedAt = "", ""
	a, _ := json.Marshal(copyOld)
	b, _ := json.Marshal(copyNew)
	return bytes.Equal(a, b)
}

// writeChanged is Write for a caller that knows f differs from the show's
// feed.json on disk (it changed a feed it read under the same show lock), so
// the file is not read again to compare.
func writeChanged(root *os.Root, show string, f *Feed, now time.Time) error {
	if err := prepare(show, f); err != nil {
		return err
	}
	return save(root, show, f, now)
}

// prepare checks f can be written as show's feed.json and scrubs it.
func prepare(show string, f *Feed) error {
	if !ValidShow(show) {
		return ErrInvalidFile
	}
	if len(f.Episodes) > MaxEpisodes {
		return ErrTooLarge
	}
	f.ScrubPrivate()
	return nil
}

// save writes f, already scrubbed, as show's feed.json updated at now.
func save(root *os.Root, show string, f *Feed, now time.Time) error {
	data, err := encode(show, f, now)
	if err != nil {
		return err
	}
	return WriteAtomic(root, show, "feed.json", data)
}

// encode is f, already scrubbed, as show's feed.json updated at now. The
// cap, MaxFileBytes, is measured without the folder's name: every episode's
// path repeats it, so a show folder renamed by hand to a longer name would
// push a feed near the cap over it, and the take-in (Adopt) and every write
// after it would fail for good (sizeLimit). Over the cap, f sheds its
// removed episodes' descriptions and stamps, then every episode's stamps
// (optional: they never make a feed too large to write).
func encode(show string, f *Feed, now time.Time) ([]byte, error) {
	f.UpdatedAt = now.UTC().Format(time.RFC3339)
	limit := sizeLimit(show, len(f.Episodes))
	sheds := []func(*Episode){
		func(e *Episode) {
			if e.RemovedAt != "" {
				e.Description, e.NotesChapters = "", nil
			}
		},
		func(e *Episode) { e.NotesChapters = nil },
	}
	for step := 0; ; step++ {
		b, err := json.MarshalIndent(f, "", "  ")
		if err != nil {
			return nil, err
		}
		if len(b)+1 <= limit {
			return append(b, '\n'), nil
		}
		if step == len(sheds) {
			return nil, ErrTooLarge
		}
		for i := range f.Episodes {
			sheds[step](&f.Episodes[i])
		}
	}
}

// sizeLimit is the most a feed.json of n episodes in show may hold:
// MaxFileBytes plus the folder's name (as JSON spells it) once per episode
// path, never more than a reader takes (maxReadBytes, the server's too).
func sizeLimit(show string, n int) int {
	name, _ := json.Marshal(show)
	return min(MaxFileBytes+n*(len(name)-2), maxReadBytes)
}

// WriteAtomic is rooted at the checked mount, with exclusive hidden temporary
// files on the destination filesystem. Symlinked show folders are refused.
func WriteAtomic(root *os.Root, show, name string, data []byte) error {
	if !ValidShow(show) || !ValidShow(name) {
		return ErrInvalidFile
	}
	info, err := root.Lstat(show)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return ErrInvalidFile
	}
	if info, err := root.Lstat(show + "/" + name); err == nil && !info.Mode().IsRegular() {
		return ErrInvalidFile
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return fsutil.WriteRootAtomic(root, show, name, data, 0o644, nil)
}
