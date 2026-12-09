package db

import (
	"context"
	"path/filepath"
	"testing"

	"notes-server/internal/models"
)

func TestAttachmentsLWWTombstoneOwnershipAndCascade(t *testing.T) {
	conn, err := Open(filepath.Join(t.TempDir(), "attachments.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx := context.Background()
	users := NewUsersRepo(conn)
	for _, username := range []string{"alice", "bob"} {
		if _, err := users.Create(ctx, username, "hash"); err != nil {
			t.Fatal(err)
		}
	}
	var aliceID, bobID string
	if err := conn.QueryRowContext(ctx, `SELECT id FROM users WHERE username = 'alice'`).Scan(&aliceID); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRowContext(ctx, `SELECT id FROM users WHERE username = 'bob'`).Scan(&bobID); err != nil {
		t.Fatal(err)
	}

	folders := NewFoldersRepo(conn)
	if won, err := folders.UpsertLWW(ctx, &models.Folder{ID: "folder-a", UserID: aliceID, Name: "A", UpdatedAt: 10, SyncedAt: 10}); err != nil || !won {
		t.Fatalf("folder alice: %v %v", won, err)
	}
	if won, err := folders.UpsertLWW(ctx, &models.Folder{ID: "folder-b", UserID: bobID, Name: "B", UpdatedAt: 10, SyncedAt: 10}); err != nil || !won {
		t.Fatalf("folder bob: %v %v", won, err)
	}

	repo := NewAttachmentsRepo(conn)
	folder := "folder-a"
	a := &models.Attachment{ID: "att-1", UserID: aliceID, Name: "v1.pdf", FolderID: &folder, Kind: "pdf", Mime: "application/pdf", SizeBytes: 10, SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", CreatedAt: 1, UpdatedAt: 100, SyncedAt: 100}
	if won, err := repo.UpsertLWW(ctx, a); err != nil || !won {
		t.Fatalf("insert attachment: %v %v", won, err)
	}
	a.Name, a.UpdatedAt, a.SyncedAt = "v2.pdf", 200, 200
	if won, err := repo.UpsertLWW(ctx, a); err != nil || !won {
		t.Fatalf("newer LWW: %v %v", won, err)
	}
	a.Name, a.UpdatedAt, a.SyncedAt = "stale.pdf", 150, 300
	if won, err := repo.UpsertLWW(ctx, a); err != nil || won {
		t.Fatalf("older LWW: %v %v", won, err)
	}
	got, err := repo.Get(ctx, aliceID, "att-1")
	if err != nil || got == nil || got.Name != "v2.pdf" {
		t.Fatalf("Get after LWW: %+v %v", got, err)
	}
	if name, err := repo.NameBySHA(ctx, aliceID, a.SHA256); err != nil || name != "v2.pdf" {
		t.Fatalf("NameBySHA = %q, %v", name, err)
	}
	otherFolder := "folder-b"
	if _, err := repo.UpsertLWW(ctx, &models.Attachment{ID: "bad", UserID: aliceID, Name: "x", FolderID: &otherFolder, Kind: "pdf", Mime: "application/pdf", SizeBytes: 1, SHA256: a.SHA256, CreatedAt: 1, UpdatedAt: 1, SyncedAt: 1}); !IsOwnershipViolation(err) {
		t.Fatalf("trigger ownership: err=%v", err)
	}

	if err := repo.ForceSet(ctx, aliceID, "att-1", 400, 400, 400); err != nil {
		t.Fatal(err)
	}
	got, err = repo.Get(ctx, aliceID, "att-1")
	if err != nil || got == nil || got.Name != "" || got.DeletedAt == nil || *got.DeletedAt != 400 {
		t.Fatalf("ForceSet tombstone: %+v %v", got, err)
	}
	rows, err := repo.ListSyncedBetween(ctx, aliceID, 300, 500, true)
	if err != nil || len(rows) != 1 || rows[0].DeletedAt == nil {
		t.Fatalf("ListSyncedBetween tombstone: %+v %v", rows, err)
	}

	// Inserisce un secondo allegato attivo e cancella la cartella nello stesso stamp.
	b := &models.Attachment{ID: "att-2", UserID: aliceID, Name: "figura.png", FolderID: &folder, Kind: "image", Mime: "image/png", SizeBytes: 20, SHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", CreatedAt: 1, UpdatedAt: 500, SyncedAt: 500}
	if _, err := repo.UpsertLWW(ctx, b); err != nil {
		t.Fatal(err)
	}
	if err := folders.ForceSet(ctx, aliceID, "folder-a", 600, 600, 600); err != nil {
		t.Fatal(err)
	}
	n, err := repo.CascadeFromDeletedFolders(ctx, aliceID, 600)
	if err != nil || n != 1 {
		t.Fatalf("CascadeFromDeletedFolders = %d, %v", n, err)
	}
	bGot, err := repo.Get(ctx, aliceID, "att-2")
	if err != nil || bGot == nil || bGot.DeletedAt == nil || bGot.Name != "" {
		t.Fatalf("attachment cascade: %+v %v", bGot, err)
	}
	shas, err := repo.TombstonedSHAsAt(ctx, aliceID, 600)
	if err != nil || len(shas) != 1 || shas[0] != b.SHA256 {
		t.Fatalf("TombstonedSHAsAt: %v %v", shas, err)
	}
	if _, err := repo.PurgeExpiredTombstones(ctx, 601); err != nil {
		t.Fatal(err)
	}
}
