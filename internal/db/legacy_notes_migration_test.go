package db

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestLegacyNotesMigrationQuarantinesWithoutLosingRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	connector, err := newLocalConnector("file:" + path)
	if err != nil {
		t.Fatalf("newLocalConnector: %v", err)
	}
	raw := sql.OpenDB(wrapWithPragmas(connector, pragmaStatements))
	fixture, err := os.ReadFile("testdata/legacy_notes.sql")
	if err != nil {
		_ = raw.Close()
		t.Fatalf("lettura fixture legacy: %v", err)
	}
	if _, err := raw.ExecContext(context.Background(), string(fixture)); err != nil {
		_ = raw.Close()
		t.Fatalf("applicazione fixture legacy: %v", err)
	}
	if _, err := raw.ExecContext(context.Background(), `INSERT INTO notes (id, relative_path, checksum, is_folder, content) VALUES (?, ?, ?, ?, ?)`,
		"legacy-001", "cartella/nota.md", "sha256-fixture", 0, "contenuto storico"); err != nil {
		_ = raw.Close()
		t.Fatalf("inserimento record fixture: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("chiusura fixture: %v", err)
	}

	opened, err := Open(path)
	if err != nil {
		t.Fatalf("upgrade schema legacy: %v", err)
	}
	assertPreserved := func(label string) {
		t.Helper()
		var count int
		var pathValue, content string
		err := opened.QueryRow(`SELECT COUNT(*), MAX(relative_path), MAX(content) FROM notes_legacy_backup WHERE id = ?`, "legacy-001").Scan(&count, &pathValue, &content)
		if err != nil {
			t.Fatalf("lettura legacy backup (%s): %v", label, err)
		}
		if count != 1 || pathValue != "cartella/nota.md" || content != "contenuto storico" {
			t.Fatalf("record legacy alterato (%s): count=%d path=%q content=%q", label, count, pathValue, content)
		}
	}
	assertPreserved("prima apertura")
	if err := opened.Close(); err != nil {
		t.Fatalf("chiusura DB migrato: %v", err)
	}

	opened, err = Open(path)
	if err != nil {
		t.Fatalf("seconda apertura (idempotenza): %v", err)
	}
	defer opened.Close()
	assertPreserved("seconda apertura")
}
