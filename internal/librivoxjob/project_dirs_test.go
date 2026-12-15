package librivoxjob

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// prepareProjectDir makes the parent and the staging folder, uses one already
// there again, and refuses anything else at the staging path.
func TestPrepareProjectDir(t *testing.T) {
	mount := t.TempDir()
	root, err := os.OpenRoot(mount)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	for _, stage := range []string{stagingName(1), "An Author/" + stagingName(2)} {
		for range 2 {
			if rel, err := prepareProjectDir(root, stage); err != nil || rel != stage {
				t.Fatalf("prepareProjectDir(%s) = %q, %v", stage, rel, err)
			}
		}
		if info, err := os.Lstat(filepath.Join(mount, filepath.FromSlash(stage))); err != nil || !info.IsDir() {
			t.Fatalf("%s isn't a folder: %v", stage, err)
		}
	}

	file := stagingName(3)
	if err := os.WriteFile(filepath.Join(mount, file), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rel, err := prepareProjectDir(root, file); !errors.Is(err, errStagingDir) || rel != file {
		t.Errorf("a file at the staging path: %q, %v", rel, err)
	}
	link := stagingName(4)
	if err := os.Symlink(filepath.Join(mount, "An Author"), filepath.Join(mount, link)); err != nil {
		t.Fatal(err)
	}
	if rel, err := prepareProjectDir(root, link); !errors.Is(err, errStagingDir) || rel != link {
		t.Errorf("a link at the staging path: %q, %v", rel, err)
	}
	if err := os.WriteFile(filepath.Join(mount, "Taken"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rel, err := prepareProjectDir(root, "Taken/"+stagingName(5)); err == nil || errors.Is(err, errStagingDir) || rel != "Taken" {
		t.Errorf("a file at the parent: %q, %v", rel, err)
	}
}

// stagedProjects finds staging folders named exactly for a project in the
// library's top folder and its visible author folders, and follows no link.
func TestStagedProjects(t *testing.T) {
	mount := t.TempDir()
	for _, d := range []string{
		stagingName(1),
		"An Author/" + stagingName(2),
		"An Author/Book/" + stagingName(3), // deeper than a staging folder goes
		".hidden/" + stagingName(4),
		stagePrefix + "05", stagePrefix + "0", stagePrefix + "x",
	} {
		if err := os.MkdirAll(filepath.Join(mount, filepath.FromSlash(d)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(mount, stagingName(6)), []byte("a file"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, to := range map[string]string{stagingName(7): stagingName(1), "Linked": "An Author"} {
		if err := os.Symlink(filepath.Join(mount, to), filepath.Join(mount, name)); err != nil {
			t.Fatal(err)
		}
	}
	got := stagedProjects(mount, time.Minute)
	slices.SortFunc(got, func(a, b stagedProject) int { return a.ID - b.ID })
	want := []stagedProject{{Path: stagingName(1), ID: 1}, {Path: "An Author/" + stagingName(2), ID: 2}}
	if !slices.Equal(got, want) {
		t.Errorf("stagedProjects = %v, want %v", got, want)
	}
	if got := stagedProjects(filepath.Join(mount, "none"), time.Minute); got != nil {
		t.Errorf("a missing library: %v", got)
	}
}
