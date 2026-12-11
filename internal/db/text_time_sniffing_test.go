package db

import (
	"context"
	"path/filepath"
	"testing"

	"notes-server/internal/models"
)

// TestPullPreservesDateLikeText: go-libsql interpreta ogni colonna TEXT con
// dieci formati di data e restituisce time.Time se il valore combacia (poi
// database/sql lo riformatta in RFC3339). Le query di pull fanno CAST a BLOB
// per ricevere i byte originali: titoli, contenuti e nomi che sembrano date
// devono tornare identici, non trasformati.
func TestPullPreservesDateLikeText(t *testing.T) {
	ctx := context.Background()
	sqlDB, err := Open(filepath.Join(t.TempDir(), "date-text.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	user, err := NewUsersRepo(sqlDB).Create(ctx, "date-text", "hash")
	if err != nil {
		t.Fatal(err)
	}
	text := "2026-12-11"
	textTime := "2026-12-11 10:30"

	if _, err := NewFoldersRepo(sqlDB).UpsertLWW(ctx, &models.Folder{
		ID: "f1", UserID: user.ID, Name: text, UpdatedAt: 1, SyncedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewNotesRepo(sqlDB).UpsertLWW(ctx, &models.Note{
		ID: "n1", UserID: user.ID, Title: text, Content: textTime, UpdatedAt: 1, SyncedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewAttachmentsRepo(sqlDB).UpsertLWW(ctx, &models.Attachment{
		ID: "a1", UserID: user.ID, Name: textTime, Kind: "pdf", Mime: "application/pdf",
		CreatedAt: 1, UpdatedAt: 1, SyncedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}

	folders, err := NewFoldersRepo(sqlDB).ListSyncedBetween(ctx, user.ID, 0, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(folders) != 1 || folders[0].Name != text {
		t.Fatalf("nome cartella trasformato: %+v", folders)
	}

	notes, err := NewNotesRepo(sqlDB).ListSyncedBetween(ctx, user.ID, 0, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || notes[0].Title != text || notes[0].Content != textTime {
		t.Fatalf("titolo/contenuto trasformati: %+v", notes)
	}

	attachments, err := NewAttachmentsRepo(sqlDB).ListSyncedBetween(ctx, user.ID, 0, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(attachments) != 1 || attachments[0].Name != textTime {
		t.Fatalf("nome allegato trasformato: %+v", attachments)
	}
}
