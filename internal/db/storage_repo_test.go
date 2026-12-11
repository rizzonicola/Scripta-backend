package db

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// TestStorageUsageOctetLengthEquivalence dimostra che la formula con
// octet_length restituisce esattamente gli stessi byte della precedente,
// inclusi multibyte ed emoji, su tutte le voci conteggiate.
func TestStorageUsageOctetLengthEquivalence(t *testing.T) {
	conn, err := Open(filepath.Join(t.TempDir(), "storage-equivalence.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if !usageUsesOctetLength.Load() {
		t.Fatal("octet_length non rilevato dal driver: il test di equivalenza non esercita la formula nuova")
	}
	ctx := context.Background()
	user, err := NewUsersRepo(conn).Create(ctx, "equivalenza", "hash")
	if err != nil {
		t.Fatal(err)
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	notes := []struct{ id, title, content string }{
		{"n1", "", ""},
		{"n2", "plain", "ascii content"},
		{"n3", "àèìòù€", "emoji 😀🚀 e accenti"},
		{"n4", "lungo", strings.Repeat("x", 100*1024)},
	}
	for i, n := range notes {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO notes (id, user_id, title, content, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
			n.id, user.ID, n.title, n.content, i+1, i+1); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO folders (id, user_id, name, updated_at) VALUES (?, ?, ?, ?)`, "f1", user.ID, "Cartella è", 1); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO user_ordering (user_id, ordering_json) VALUES (?, ?)`, user.ID, `{"viste":["è","😀"]}`); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO blobs (user_id, sha256, size_bytes, mime, created_at) VALUES (?, ?, ?, ?, ?)`,
		user.ID, "sha-1", 12345, "application/pdf", 1); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO attachments (id, user_id, name, kind, mime, size_bytes, sha256, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"a1", user.ID, "contratto-è.pdf", "pdf", "application/pdf", 999, "sha-2", 1, 1); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	args := []any{user.ID, user.ID, user.ID, user.ID, user.ID}
	var got, want int64
	if err := conn.QueryRowContext(ctx, `SELECT `+storageUsageSQL("?"), args...).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRowContext(ctx, `SELECT `+storageUsageSQLLegacy("?"), args...).Scan(&want); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("usage octet_length=%d, formula precedente=%d", got, want)
	}

	// La stessa formula deve valere per la dashboard admin (UsersRepo.List).
	users, err := NewUsersRepo(conn).List(ctx, "equivalenza")
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 1 || users[0].StorageUsageBytes != want {
		t.Fatalf("dashboard usage=%+v, atteso %d", users, want)
	}
}
