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
		// Pin the parent for the final check and unlink.
		parent, err := root.OpenRoot(path.Dir(rel))
		if err == nil {
			var info fs.FileInfo
			info, err = fsutil.LookWithin("lstat staged", filepath.Join(mount, filepath.FromSlash(rel)), mapping.LookTimeout,
				func(string) (fs.FileInfo, error) { return parent.Lstat(e.Name()) })
			if errors.Is(err, fsutil.ErrStatTimeout) {
				_ = parent.Close()
				return err
			}
			if err == nil && info.Mode().IsRegular() && !info.ModTime().After(cutoff) && !inUse(e.Name()) {
				if !stillMapped() {
					_ = parent.Close()
					return context.Canceled
				}
				err = parent.Remove(e.Name())
			}
			_ = parent.Close()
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
	type opened struct {
		root *os.Root
		err  error
	}
	done := make(chan opened, 1)
	go func() {
		root, err := os.OpenRoot(mount)
		done <- opened{root, err}
	}()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case o := <-done:
		return o.root, o.err
	case <-t.C:
		go func() {
			if o := <-done; o.root != nil {
				_ = o.root.Close()
			}
		}()
		return nil, &fs.PathError{Op: "open staged sweep", Path: mount, Err: fsutil.ErrStatTimeout}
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
