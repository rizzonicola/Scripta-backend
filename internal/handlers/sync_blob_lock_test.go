package handlers

import (
	"context"
	"net/http"
	"testing"
	"time"

	"notes-server/internal/blobs"
	"notes-server/internal/models"
)

// TestSyncNotesOnlyIgnoresBlobLock: una sync senza allegati/cartelle non deve
// aspettare il lock blob (prima attendeva download e upload lenti).
func TestSyncNotesOnlyIgnoresBlobLock(t *testing.T) {
	f := newAttachmentSyncFixture(t)
	store, err := blobs.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.h.BlobStore = store
	release, ok := store.LockUser(context.Background(), f.userID)
	if !ok {
		t.Fatal("lock di prova non acquisito")
	}
	defer release()

	ctx, cancel := context.WithTimeout(f.ctx, 500*time.Millisecond)
	defer cancel()
	done := make(chan syncResult, 1)
	go func() {
		done <- f.h.process(ctx, f.userID, &models.SyncRequest{})
	}()
	select {
	case res := <-done:
		if res.status != 0 && res.status != http.StatusOK {
			t.Fatalf("sync sole note: status=%d message=%q", res.status, res.message)
		}
	case <-ctx.Done():
		t.Fatal("sync di sole note bloccata dal lock blob")
	}
}

// TestSyncAttachmentsWaitBlobLockThen503: se il batch può toccare allegati e
// il lock resta occupato oltre il timeout, la sync risponde 503 retryable.
func TestSyncAttachmentsWaitBlobLockThen503(t *testing.T) {
	old := blobLockTimeout
	blobLockTimeout = 100 * time.Millisecond
	t.Cleanup(func() { blobLockTimeout = old })

	f := newAttachmentSyncFixture(t)
	store, err := blobs.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.h.BlobStore = store
	release, ok := store.LockUser(context.Background(), f.userID)
	if !ok {
		t.Fatal("lock di prova non acquisito")
	}
	defer release()

	req := &models.SyncRequest{Attachments: []models.AttachmentDTO{{ID: "a1", Name: "x.pdf", Kind: "pdf", Mime: "application/pdf", SizeBytes: 1, SHA256: fixtureSHA()}}}
	res := f.h.process(f.ctx, f.userID, req)
	if res.status != http.StatusServiceUnavailable || !res.retryAfter {
		t.Fatalf("atteso 503 retryable, ottenuto status=%d retryAfter=%v message=%q", res.status, res.retryAfter, res.message)
	}
}
