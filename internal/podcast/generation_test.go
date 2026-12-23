package podcast

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// Prove tells a file proven to hold other content (no error) from one it
// could not read to tell (the error): only the first is a changed file.
func TestProveTellsAChangedFileFromAnUnreadOne(t *testing.T) {
	root, j := journalFixture(t)
	temp := "Fixture Show/" + j.AudioTemp
	if p, err := Prove(root, temp, j.Fetch.Bytes, j.Fetch.SHA256); p == nil || err != nil {
		t.Fatal(p, err)
	}
	if p, err := Prove(root, temp, j.Fetch.Bytes, strings.Repeat("0", 64)); p != nil || err != nil {
		t.Fatal("another hash:", p, err)
	}
	if p, err := Prove(root, temp, j.Fetch.Bytes+1, j.Fetch.SHA256); p != nil || err != nil {
		t.Fatal("another size:", p, err)
	}
	if p, err := Prove(root, "Gone Show/"+j.AudioTemp, j.Fetch.Bytes, j.Fetch.SHA256); p != nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatal("not there:", p, err)
	}
	if err := os.Symlink(j.AudioTemp, root.Name()+"/Fixture Show/linked"); err == nil {
		if p, err := Prove(root, "Fixture Show/linked", j.Fetch.Bytes, j.Fetch.SHA256); p != nil || err == nil {
			t.Fatal("a link:", p, err)
		}
	}
	if Holds(root, "Gone Show/"+j.AudioTemp, j.Fetch.Bytes, j.Fetch.SHA256) || !Holds(root, temp, j.Fetch.Bytes, j.Fetch.SHA256) {
		t.Fatal("Holds does not follow Prove")
	}
}

// An install whose caller read its staged audio back already (Prove) is not
// hashed again while the file stands as it was read. One written since, even
// to the same size, or no proof at all, is hashed at the publication, and
// other content is refused: nothing is installed.
func TestPublishProvenHashesOnlyWhatChanged(t *testing.T) {
	now := time.Date(2026, 10, 21, 8, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name      string
		proven    bool
		edit      func(b []byte)
		hashes    int
		published bool
	}{
		{name: "proven", proven: true, published: true},
		{name: "no proof", hashes: 1, published: true},
		{name: "written since, same bytes", proven: true, edit: func([]byte) {}, hashes: 1, published: true},
		{name: "written since, other bytes", proven: true, edit: func(b []byte) { b[100] ^= 0xff }, hashes: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, j := journalFixture(t)
			temp := "Fixture Show/" + j.AudioTemp
			var proof *Proof
			if c.proven {
				var err error
				if proof, err = Prove(root, temp, j.Fetch.Bytes, j.Fetch.SHA256); err != nil || proof == nil {
					t.Fatal(proof, err)
				}
			}
			if c.edit != nil {
				b, err := root.ReadFile(temp)
				if err != nil {
					t.Fatal(err)
				}
				c.edit(b)
				if err := root.WriteFile(temp, b, 0o600); err != nil {
					t.Fatal(err)
				}
				later := time.Now().Add(3 * time.Second) // past any filesystem's clock tick
				if err := root.Chtimes(temp, later, later); err != nil {
					t.Fatal(err)
				}
			}
			hashes := 0
			err := PublishProven(root, nil, j, proof, now, func(at string) error {
				if at == "hash" {
					hashes++
				}
				return nil
			})
			if hashes != c.hashes || (err == nil) != c.published {
				t.Fatalf("%d hashes, want %d; published %v: %v", hashes, c.hashes, c.published, err)
			}
			if _, err := root.Lstat(j.Path); (err == nil) != c.published {
				t.Fatal("the episode's file", err)
			}
		})
	}
}
