package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"notes-server/internal/blobs"
	"notes-server/internal/db"
	"notes-server/internal/models"
)

func TestRunAttachmentsMaintenanceCleansExpiredAndOrphanedData(t *testing.T) {
	ctx := context.Background()
	conn, err := db.Open(filepath.Join(t.TempDir(), "maintenance.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	user, err := db.NewUsersRepo(conn).Create(ctx, "maintenance-user", "hash")
	if err != nil {
		t.Fatal(err)
	}
	store, err := blobs.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	repo := db.NewBlobsRepo(conn)

	// Sessione scaduta: il record SQL e il file parziale devono sparire.
	expiredID := "11111111111111111111111111111111"
	if err := store.CreatePart(expiredID); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateUpload(ctx, &models.BlobUpload{
		ID: expiredID, UserID: user.ID, SHA256: "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		SizeBytes: 10, CreatedAt: now.Unix() - 100, UpdatedAt: now.Unix() - 100, ExpiresAt: now.Unix() - 1,
	}); err != nil {
		t.Fatal(err)
	}

	// Parziale senza riga sessione, con mtime oltre un'ora: viene raccolto.
	orphanPartID := "22222222222222222222222222222222"
	if err := store.CreatePart(orphanPartID); err != nil {
		t.Fatal(err)
	}
	partPath, _ := store.PartPath(orphanPartID)
	old := now.Add(-2 * time.Hour)
	if err := os.Chtimes(partPath, old, old); err != nil {
		t.Fatal(err)
	}

	// Blob completato senza allegato attivo e più vecchio della grace di 30 giorni.
	orphanSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	orphanUploadID := "33333333333333333333333333333333"
	if err := store.CreatePart(orphanUploadID); err != nil {
		t.Fatal(err)
	}
	part, err := store.OpenPartForAppend(orphanUploadID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("blob orfano")); err != nil {
		_ = part.Close()
		t.Fatal(err)
	}
	if err := part.Sync(); err != nil {
		_ = part.Close()
		t.Fatal(err)
	}
	if err := part.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Publish(orphanUploadID, user.ID, orphanSHA); err != nil {
		t.Fatal(err)
	}
	if err := repo.InsertBlob(ctx, &models.Blob{
		UserID: user.ID, SHA256: orphanSHA, SizeBytes: 11, Mime: "application/pdf", CreatedAt: now.Unix() - 31*24*60*60,
	}); err != nil {
		t.Fatal(err)
	}

	// Un blob referenziato da un allegato attivo resta disponibile.
	activeSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	activeUploadID := "44444444444444444444444444444444"
	if err := store.CreatePart(activeUploadID); err != nil {
		t.Fatal(err)
	}
	activePart, err := store.OpenPartForAppend(activeUploadID, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = activePart.Write([]byte("attivo"))
	_ = activePart.Close()
	if _, err := store.Publish(activeUploadID, user.ID, activeSHA); err != nil {
		t.Fatal(err)
	}
	if err := repo.InsertBlob(ctx, &models.Blob{
		UserID: user.ID, SHA256: activeSHA, SizeBytes: 6, Mime: "application/pdf", CreatedAt: now.Unix() - 31*24*60*60,
	}); err != nil {
		t.Fatal(err)
	}
	deletedAt := int64(1)
	if _, err := db.NewAttachmentsRepo(conn).UpsertLWW(ctx, &models.Attachment{
		ID: "active-attachment", UserID: user.ID, Name: "attivo.pdf", Kind: "pdf", Mime: "application/pdf",
		SizeBytes: 6, SHA256: activeSHA, CreatedAt: 1, UpdatedAt: 1, SyncedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}

	// Un tombstone oltre la retention server viene eliminato in base allo
	// stamp persistito, non all'orologio locale.
	latestStamp := now.UnixMilli()
	if err := db.NewSyncStateRepo(conn).SetMaxInt(ctx, db.StampLastKey, latestStamp); err != nil {
		t.Fatal(err)
	}
	cutoff := tombstonePurgeCutoff(latestStamp)
	if _, err := db.NewAttachmentsRepo(conn).UpsertLWW(ctx, &models.Attachment{
		ID: "expired-tombstone", UserID: user.ID, Name: "", Kind: "pdf", Mime: "application/pdf",
		SizeBytes: 1, SHA256: orphanSHA, CreatedAt: 1, UpdatedAt: 2, SyncedAt: cutoff - 1, DeletedAt: &deletedAt,
	}); err != nil {
		t.Fatal(err)
	}

	runAttachmentsMaintenance(ctx, conn, store, now)

	if upload, err := repo.GetUpload(ctx, user.ID, expiredID); err != nil || upload != nil {
		t.Fatalf("sessione scaduta ancora presente: %+v err=%v", upload, err)
	}
	if _, err := os.Stat(partPath); !os.IsNotExist(err) {
		t.Fatalf("parziale orfano non rimosso: err=%v", err)
	}
	if blob, err := repo.GetBlob(ctx, user.ID, orphanSHA); err != nil || blob != nil {
		t.Fatalf("blob orfano ancora indicizzato: %+v err=%v", blob, err)
	}
	if _, _, err := store.Open(user.ID, orphanSHA); !os.IsNotExist(err) {
		t.Fatalf("file blob orfano ancora presente: %v", err)
	}
	if blob, err := repo.GetBlob(ctx, user.ID, activeSHA); err != nil || blob == nil {
		t.Fatalf("blob attivo erroneamente rimosso: %+v err=%v", blob, err)
	}
	if attachment, err := db.NewAttachmentsRepo(conn).Get(ctx, user.ID, "expired-tombstone"); err != nil || attachment != nil {
		t.Fatalf("tombstone scaduto ancora presente: %+v err=%v", attachment, err)
	}
}
