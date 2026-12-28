package blobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func bonificaSHA(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writePart(t *testing.T, store *Store, id string, data []byte) {
	t.Helper()
	if err := store.CreatePart(id); err != nil {
		t.Fatal(err)
	}
	f, err := store.OpenPartForAppend(id, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// Un file definitivo corrotto (dimensione o contenuto diversi) viene
// sostituito dal parziale verificato; uno valido viene tenuto (dedupe).
func TestPublishHealsCorruptDestination(t *testing.T) {
	for _, tc := range []struct {
		name    string
		corrupt []byte
	}{
		{"troncato", []byte("%PDF-")},
		{"stessa dimensione contenuto diverso", []byte("%PDF-1.7\nXXXXXXXXXXXX")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			store, err := NewStore(root)
			if err != nil {
				t.Fatal(err)
			}
			content := []byte("%PDF-1.7\ncontenuto vero")
			if len(tc.corrupt) > len(content) {
				t.Fatalf("fixture: corrupt più lungo del contenuto")
			}
			sha := bonificaSHA(content)
			dst, err := store.FinalPath("utente_1", sha)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
				t.Fatal(err)
			}
			corrupt := tc.corrupt
			if tc.name != "troncato" {
				corrupt = make([]byte, len(content))
				copy(corrupt, []byte("%PDF-1.7\n"))
				for i := 9; i < len(corrupt); i++ {
					corrupt[i] = 'X'
				}
			}
			if err := os.WriteFile(dst, corrupt, 0o640); err != nil {
				t.Fatal(err)
			}
			id := strings.Repeat("a", 32)
			writePart(t, store, id, content)
			created, err := store.Publish(id, "utente_1", sha)
			if err != nil {
				t.Fatal(err)
			}
			if created {
				t.Fatal("created=true su sostituzione di file preesistente")
			}
			got, err := os.ReadFile(dst)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(content) {
				t.Fatalf("destinazione non guarita: %q", got)
			}
		})
	}
}

// Symlink piantati verso una directory esterna: open/append/publish/remove
// devono rifiutare senza leggere, scrivere o cancellare fuori.
func TestStoreRefusesSymlinkComponents(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "segreto")
	if err := os.WriteFile(secret, []byte("fuori"), 0o640); err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	content := []byte("%PDF-1.7\nx")
	sha := bonificaSHA(content)

	assertOutsideIntact := func() {
		t.Helper()
		got, err := os.ReadFile(secret)
		if err != nil || string(got) != "fuori" {
			t.Fatalf("file esterno toccato: %q %v", got, err)
		}
	}

	// 1. Directory utente symlink.
	if err := os.Symlink(outside, filepath.Join(root, "utente_link")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Open("utente_link", sha); !errors.Is(err, ErrSymlink) {
		t.Fatalf("Open con user symlink: %v", err)
	}
	if err := store.Remove("utente_link", sha); !errors.Is(err, ErrSymlink) {
		t.Fatalf("Remove con user symlink: %v", err)
	}
	if err := store.RemoveUser(context.Background(), "utente_link"); !errors.Is(err, ErrSymlink) {
		t.Fatalf("RemoveUser con user symlink: %v", err)
	}
	id := strings.Repeat("b", 32)
	writePart(t, store, id, content)
	if _, err := store.Publish(id, "utente_link", sha); !errors.Is(err, ErrSymlink) {
		t.Fatalf("Publish con user symlink: %v", err)
	}
	assertOutsideIntact()
	_ = store.RemovePart(id)

	// 2. Shard symlink.
	if err := os.MkdirAll(filepath.Join(root, "utente_2"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "utente_2", sha[:2])); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Open("utente_2", sha); !errors.Is(err, ErrSymlink) {
		t.Fatalf("Open con shard symlink: %v", err)
	}
	writePart(t, store, id, content)
	if _, err := store.Publish(id, "utente_2", sha); !errors.Is(err, ErrSymlink) {
		t.Fatalf("Publish con shard symlink: %v", err)
	}
	assertOutsideIntact()
	_ = store.RemovePart(id)

	// 3. File finale symlink verso il segreto.
	dst, _ := store.FinalPath("utente_3", sha)
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, dst); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Open("utente_3", sha); !errors.Is(err, ErrSymlink) {
		t.Fatalf("Open file symlink: %v", err)
	}
	if err := store.Remove("utente_3", sha); !errors.Is(err, ErrSymlink) {
		t.Fatalf("Remove file symlink: %v", err)
	}
	writePart(t, store, id, content)
	if _, err := store.Publish(id, "utente_3", sha); !errors.Is(err, ErrSymlink) {
		t.Fatalf("Publish su file symlink: %v", err)
	}
	assertOutsideIntact()
	_ = store.RemovePart(id)

	// 4. Parziale symlink: append/read/size/remove rifiutati.
	partPath, _ := store.PartPath(id)
	if err := os.Symlink(secret, partPath); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PartSize(id); !errors.Is(err, ErrSymlink) {
		t.Fatalf("PartSize symlink: %v", err)
	}
	if _, err := store.OpenPartForAppend(id, 0); !errors.Is(err, ErrSymlink) {
		t.Fatalf("Append symlink: %v", err)
	}
	if _, err := store.OpenPartForRead(id); !errors.Is(err, ErrSymlink) {
		t.Fatalf("Read symlink: %v", err)
	}
	if err := store.RemovePart(id); !errors.Is(err, ErrSymlink) {
		t.Fatalf("RemovePart symlink: %v", err)
	}
	if parts, err := store.ListParts(); err != nil || len(parts) != 0 {
		t.Fatalf("ListParts deve ignorare i symlink: %v %v", parts, err)
	}
	assertOutsideIntact()
}

// .uploads symlink: NewStore rifiuta lo store (fail-closed all'avvio).
func TestNewStoreRefusesUploadsSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, uploadsDirName)); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(root); !errors.Is(err, ErrSymlink) {
		t.Fatalf("NewStore con .uploads symlink: %v", err)
	}
}
