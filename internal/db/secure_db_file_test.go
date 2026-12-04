package db

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSecureExistingDBFileDoesNotCreate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replica.db")
	if err := secureExistingDBFile(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("errore = %v, atteso os.ErrNotExist", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file creato: err=%v", err)
	}
}

func TestSecureExistingDBFileHardensExisting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replica.db")
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := secureExistingDBFile(path); err != nil {
		t.Fatalf("secureExistingDBFile: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("mode = %o, want 600", got)
	}
}

func TestSecureExistingDBFileRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.db")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "replica.db")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := secureExistingDBFile(link); err == nil {
		t.Fatal("symlink accettato")
	}
}

func TestSecureReplicaDBFilesHardensSidecars(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replica.db")
	files := []string{path, path + "-wal", path + "-shm", path + "-client_wal_index"}
	for _, file := range files {
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := secureReplicaDBFiles(path); err != nil {
		t.Fatalf("secureReplicaDBFiles: %v", err)
	}
	for _, file := range files {
		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("%s: mode = %o, want 600", filepath.Base(file), got)
		}
	}
}

func TestSecureReplicaDBFilesRequiresMainFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replica.db")
	if err := secureReplicaDBFiles(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("errore = %v, atteso os.ErrNotExist", err)
	}
}
