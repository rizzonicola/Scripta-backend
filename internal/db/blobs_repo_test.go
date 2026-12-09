package db

import (
	"context"
	"path/filepath"
	"testing"

	"notes-server/internal/models"
)

func TestBlobsRepoReferencesOrphansAndUploads(t *testing.T) {
	conn, err := Open(filepath.Join(t.TempDir(), "blobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx := context.Background()
	user, err := NewUsersRepo(conn).Create(ctx, "alice", "hash")
	if err != nil {
		t.Fatal(err)
	}
	blobs := NewBlobsRepo(conn)
	atts := NewAttachmentsRepo(conn)
	shaActive := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaOrphan := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, sha := range []string{shaActive, shaOrphan} {
		if err := blobs.InsertBlob(ctx, &models.Blob{UserID: user.ID, SHA256: sha, SizeBytes: 12, Mime: "application/pdf", CreatedAt: 100}); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := blobs.GetBlob(ctx, user.ID, shaActive); err != nil || got == nil || got.SizeBytes != 12 {
		t.Fatalf("GetBlob: %+v %v", got, err)
	}
	if _, err := atts.UpsertLWW(ctx, &models.Attachment{ID: "active", UserID: user.ID, Name: "a.pdf", Kind: "pdf", Mime: "application/pdf", SizeBytes: 12, SHA256: shaActive, CreatedAt: 1, UpdatedAt: 1, SyncedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if released, err := blobs.ReleaseUnreferenced(ctx, user.ID, []string{shaActive, shaOrphan}); err != nil || len(released) != 1 || released[0] != shaOrphan {
		t.Fatalf("ReleaseUnreferenced: %v %v", released, err)
	}
	orphans, err := blobs.ListOrphanBlobs(ctx, 101, 10)
	if err != nil || len(orphans) != 0 { // orphan index was released immediately
		t.Fatalf("ListOrphanBlobs dopo release: %+v %v", orphans, err)
	}
	shaOld := "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	if err := blobs.InsertBlob(ctx, &models.Blob{UserID: user.ID, SHA256: shaOld, SizeBytes: 5, Mime: "image/png", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	orphans, err = blobs.ListOrphanBlobs(ctx, 2, 10)
	if err != nil || len(orphans) != 1 || orphans[0].SHA256 != shaOld {
		t.Fatalf("ListOrphanBlobs: %+v %v", orphans, err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if deleted, err := NewBlobsRepo(tx).DeleteBlobIfUnreferenced(ctx, user.ID, shaActive); err != nil || deleted {
		_ = tx.Rollback()
		t.Fatalf("DeleteBlobIfUnreferenced ha eliminato un blob attivo: deleted=%v err=%v", deleted, err)
	}
	if deleted, err := NewBlobsRepo(tx).DeleteBlobIfUnreferenced(ctx, user.ID, shaOld); err != nil || !deleted {
		_ = tx.Rollback()
		t.Fatalf("DeleteBlobIfUnreferenced non ha eliminato l'orfano: deleted=%v err=%v", deleted, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	u := &models.BlobUpload{ID: "11111111111111111111111111111111", UserID: user.ID, SHA256: shaActive, SizeBytes: 12, MimeHint: "application/pdf", CreatedAt: 10, UpdatedAt: 10, ExpiresAt: 200}
	if err := blobs.CreateUpload(ctx, u); err != nil {
		t.Fatal(err)
	}
	found, err := blobs.FindOpenUpload(ctx, user.ID, shaActive, 12, 100)
	if err != nil || found == nil || found.ID != u.ID {
		t.Fatalf("FindOpenUpload: %+v %v", found, err)
	}
	if n, err := blobs.CountOpenUploads(ctx, user.ID, 100); err != nil || n != 1 {
		t.Fatalf("CountOpenUploads: %d %v", n, err)
	}
	if n, err := blobs.PendingUploadBytes(ctx, user.ID, 100); err != nil || n != 12 {
		t.Fatalf("PendingUploadBytes: %d %v", n, err)
	}
	if err := blobs.TouchUpload(ctx, u.ID, 20, 300); err != nil {
		t.Fatal(err)
	}
	if exp, err := blobs.ListExpiredUploads(ctx, 301, 10); err != nil || len(exp) != 1 {
		t.Fatalf("ListExpiredUploads: %+v %v", exp, err)
	}
	ids, err := blobs.ListUploadIDs(ctx)
	if err != nil || len(ids) != 1 {
		t.Fatalf("ListUploadIDs: %+v %v", ids, err)
	}
	if err := blobs.DeleteUpload(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if found, err := blobs.GetUpload(ctx, user.ID, u.ID); err != nil || found != nil {
		t.Fatalf("GetUpload dopo delete: %+v %v", found, err)
	}
}
