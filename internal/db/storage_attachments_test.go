package db

import (
	"context"
	"path/filepath"
	"testing"

	"notes-server/internal/models"
)

func TestStorageUsageIncludesBlobsAndAttachmentMetadata(t *testing.T) {
	conn, err := Open(filepath.Join(t.TempDir(), "storage-attachments.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx := context.Background()
	user, err := NewUsersRepo(conn).Create(ctx, "allegati", "hash")
	if err != nil {
		t.Fatal(err)
	}
	storage := NewStorageRepo(conn)
	base, err := storage.Usage(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}

	sha := "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
	if err := NewBlobsRepo(conn).InsertBlob(ctx, &models.Blob{
		UserID: user.ID, SHA256: sha, SizeBytes: 1000, Mime: "application/pdf", CreatedAt: 10,
	}); err != nil {
		t.Fatal(err)
	}
	afterBlob, err := storage.Usage(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := afterBlob-base, int64(1000+storageRowOverheadBytes); got != want {
		t.Fatalf("incremento blob = %d, atteso %d", got, want)
	}

	attachment := &models.Attachment{
		ID: "a1", UserID: user.ID, Name: "Contratto.pdf", Kind: "pdf", Mime: "application/pdf",
		SizeBytes: 1000, SHA256: sha, CreatedAt: 1, UpdatedAt: 2, SyncedAt: 2,
	}
	if _, err := NewAttachmentsRepo(conn).UpsertLWW(ctx, attachment); err != nil {
		t.Fatal(err)
	}
	afterAttachment, err := storage.Usage(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	nameBytes := int64(len([]byte(attachment.Name)))
	if got, want := afterAttachment-afterBlob, storageRowOverheadBytes+nameBytes; got != want {
		t.Fatalf("incremento metadati allegato = %d, atteso %d", got, want)
	}

	if err := NewAttachmentsRepo(conn).ForceSet(ctx, user.ID, "a1", 3, 3, 3); err != nil {
		t.Fatal(err)
	}
	afterTombstone, err := storage.Usage(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := afterTombstone-afterBlob, storageRowOverheadBytes; got != want {
		t.Fatalf("tombstone con nome azzerato = %d, atteso solo overhead %d", got, want)
	}

	listed, err := NewUsersRepo(conn).List(ctx, "allegati")
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].StorageUsageBytes != afterTombstone {
		t.Fatalf("dashboard usage=%+v, Usage()=%d", listed, afterTombstone)
	}
}
