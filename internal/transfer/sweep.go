package transfer

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/fsutil"
	"github.com/kodestar/audiosilo-bridge/internal/mapping"
)

var stagedName = regexp.MustCompile("^" + regexp.QuoteMeta(tempPrefix) + "[0-9a-f]{16}\\.part$")

// SweepStaged removes old Place temporaries from a checked library, never one
// a Place here is still using (staging). WalkDir does not follow symlinks.
// Known placement folders restrict the walk to their entries and the ancestors
// leading to them. With no records, an account's library may have older temps anywhere.
// It runs on a live share (daily, bridge#157): each folder read and stat is
// bounded by mapping.LookTimeout, and one a hung mount holds ends the sweep
// (every look after it would cost as much).
func SweepStaged(ctx context.Context, mount string, cutoff time.Time, stillMapped func() bool, folders ...string) error {
	root, err := openRootWithin(mount, mapping.LookTimeout)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	// A true entry names a placement folder. A false entry is only on the
	// way to one. WalkDir skips every other directory before reading it.
	dirs := map[string]bool{}
	for _, dir := range folders {
		dirs[dir] = true
		for dir != "." {
			dir = path.Dir(dir)
			if _, seen := dirs[dir]; seen {
				break
			}
			dirs[dir] = false
		}
	}
	var failures []error
	err = fs.WalkDir(boundedFS{root.FS(), mount}, ".", func(rel string, e fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if errors.Is(walkErr, fsutil.ErrStatTimeout) {
			return walkErr
		}
		if walkErr != nil {
			failures = append(failures, walkErr)
			return nil
		}
		if e.IsDir() {
			_, visit := dirs[rel]
			if (rel != "." && strings.HasPrefix(e.Name(), ".")) || (len(folders) > 0 && !visit) {
				return fs.SkipDir
			}
			return nil
		}
		if (len(folders) > 0 && !dirs[path.Dir(rel)]) || !e.Type().IsRegular() || !stagedName.MatchString(e.Name()) {
			return nil
		}
		// Pin the parent for the final check and unlink, each look bounded
		// too: a sweep a hung mount holds here would hold the daily round.
		full := filepath.Join(mount, filepath.FromSlash(rel))
		parent, err := ownWithin("open staged folder", full, mapping.LookTimeout,
			func() (*os.Root, error) { return root.OpenRoot(path.Dir(rel)) }, closeRoot)
		if err == nil {
			var info fs.FileInfo
			info, err = fsutil.LookWithin("lstat staged", full, mapping.LookTimeout,
				func(string) (fs.FileInfo, error) { return parent.Lstat(e.Name()) })
			if err == nil && info.Mode().IsRegular() && !info.ModTime().After(cutoff) && !inUse(e.Name()) {
				if !stillMapped() {
					_ = parent.Close()
					return context.Canceled
				}
				_, err = ownWithin("remove staged", full, mapping.LookTimeout,
					func() (struct{}, error) { return struct{}{}, parent.Remove(e.Name()) }, nil)
			}
			_ = parent.Close()
		}
		if errors.Is(err, fsutil.ErrStatTimeout) {
			return err
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			failures = append(failures, err)
		}
		return nil
	})
	return errors.Join(append(failures, err)...)
}

// openRootWithin is os.OpenRoot(mount) bounded by d: an open a hung mount
// holds past d is ErrStatTimeout, and the root it opens late is closed. Each
// call opens a root of its own (not fsutil.LookWithin, which hands a look
// still out to a later caller: two sweeps of one mount would share one root,
// and the first to end would close it under the other).
func openRootWithin(mount string, d time.Duration) (*os.Root, error) {
	return ownWithin("open staged sweep", mount, d, func() (*os.Root, error) { return os.OpenRoot(mount) }, closeRoot)
}

// ownWithin is op bounded by d, the caller's own (never shared with another
// caller, as fsutil.LookWithin's are): an op a hung mount holds past d is
// ErrStatTimeout at p, and late (when set) disposes of what it returns once
// it does.
func ownWithin[T any](what, p string, d time.Duration, op func() (T, error), late func(T)) (T, error) {
	type answer struct {
		val T
		err error
	}
	done := make(chan answer, 1)
	go func() {
		v, err := op()
		done <- answer{v, err}
	}()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case a := <-done:
		return a.val, a.err
	case <-t.C:
		if late != nil {
			go func() {
				if a := <-done; a.err == nil {
					late(a.val)
				}
			}()
		}
		var zero T
		return zero, &fs.PathError{Op: what, Path: p, Err: fsutil.ErrStatTimeout}
	}
}

// closeRoot closes a root a bounded open returned late.
func closeRoot(r *os.Root) {
	if r != nil {
		_ = r.Close()
	}
}

// boundedFS is a library's root as WalkDir reads it, each look bounded by
// mapping.LookTimeout (fsutil.LookWithin, keyed by the mount's path): a folder
// a hung mount holds answers ErrStatTimeout rather than holding the sweep.
type boundedFS struct {
	fsys  fs.FS
	mount string
}

func (b boundedFS) Open(name string) (fs.File, error) { return b.fsys.Open(name) }

func (b boundedFS) Stat(name string) (fs.FileInfo, error) {
	return fsutil.LookWithin("stat staged", filepath.Join(b.mount, filepath.FromSlash(name)), mapping.LookTimeout,
		func(string) (fs.FileInfo, error) { return fs.Stat(b.fsys, name) })
}

func (b boundedFS) ReadDir(name string) ([]fs.DirEntry, error) {
	return fsutil.LookWithin("readdir staged", filepath.Join(b.mount, filepath.FromSlash(name)), mapping.LookTimeout,
		func(string) ([]fs.DirEntry, error) { return fs.ReadDir(b.fsys, name) })
}
