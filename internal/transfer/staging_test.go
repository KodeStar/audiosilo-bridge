package transfer

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Sweep finds nothing in a missing folder, shows inspect every regular file
// before the first removal, and joins the removals' errors.
func TestPrivateDirSweep(t *testing.T) {
	missing := PrivateDir(filepath.Join(t.TempDir(), "none"))
	if err := missing.Sweep(nil, func(string, fs.DirEntry) error {
		t.Error("swept an entry of a missing folder")
		return nil
	}); err != nil {
		t.Fatalf("a missing folder: %v", err)
	}

	dir := PrivateDir(filepath.Join(t.TempDir(), "private"))
	if err := dir.Create(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir.Base("1", "2")+".json", "{}")
	writeFile(t, dir.Base("acct", "B0X")+".aaxc.part", "x")
	if err := os.Mkdir(filepath.Join(string(dir), "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	var inspected, swept []string
	boom := errors.New("boom")
	err := dir.Sweep(func(file string, e fs.DirEntry) {
		if len(swept) != 0 {
			t.Errorf("inspected %s after a removal", e.Name())
		}
		inspected = append(inspected, e.Name())
	}, func(file string, e fs.DirEntry) error {
		if file != filepath.Join(string(dir), e.Name()) {
			t.Errorf("swept %s as %s", e.Name(), file)
		}
		swept = append(swept, e.Name())
		return boom
	})
	if !errors.Is(err, boom) {
		t.Errorf("Sweep = %v, want the removals' errors", err)
	}
	if want := []string{"1-2.json", "acct-B0X.aaxc.part"}; !slices.Equal(inspected, want) {
		t.Errorf("inspected %v, want the regular files %v", inspected, want)
	}
	if want := []string{"1-2.json", "acct-B0X.aaxc.part", "sub"}; !slices.Equal(swept, want) {
		t.Errorf("swept %v, want every entry %v", swept, want)
	}
}
