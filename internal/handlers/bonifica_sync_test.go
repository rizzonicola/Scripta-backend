package handlers

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"notes-server/internal/db"
	"notes-server/internal/models"
)

func bonificaProcess(t *testing.T, f *attachmentSyncFixture, req *models.SyncRequest) syncResult {
	t.Helper()
	if req.Attachments != nil {
		req.AttachmentsOptIn = true
	}
	return f.h.process(f.ctx, f.userID, req)
}

func bonificaOK(t *testing.T, f *attachmentSyncFixture, req *models.SyncRequest) *models.SyncResponse {
	t.Helper()
	res := bonificaProcess(t, f, req)
	if res.resp == nil {
		t.Fatalf("sync fallita: status=%d message=%q rejected=%v", res.status, res.message, res.rejected)
	}
	return res.resp
}

func bonificaRejected(t *testing.T, f *attachmentSyncFixture, req *models.SyncRequest, kind, id, reason string) {
	t.Helper()
	res := bonificaProcess(t, f, req)
	if len(res.rejected) != 1 {
		t.Fatalf("atteso 1 rifiuto, got status=%d rejected=%v resp=%v", res.status, res.rejected, res.resp)
	}
	got := res.rejected[0]
	if got.Kind != kind || got.ID != id || got.Reason != reason {
		t.Fatalf("rifiuto = %+v, atteso kind=%s id=%s reason=%s", got, kind, id, reason)
	}
}

func int64Ptr(v int64) *int64 { return &v }
func strPtr(v string) *string { return &v }

// Punto 1: gli ID validi nei rejected tornano interi (UUID da 36 caratteri),
// il troncamento vale solo per ID invalidi ed è UTF-8-safe.
func TestBonificaRejectedIDsAreWholeAndTruncationIsUTF8Safe(t *testing.T) {
	f := newAttachmentSyncFixture(t)
	uuid := "123e4567-e89b-12d3-a456-426614174000"
	if len(uuid) != 36 {
		t.Fatal("precondizione UUID")
	}
	// Allegato con blob mancante: prima l'ID tornava mutilato a 32 byte.
	bonificaRejected(t, f, &models.SyncRequest{
		Attachments: []models.AttachmentDTO{attachmentDTO(uuid, "x.pdf", fixtureSHA(), 100)},
	}, "attachment", uuid, "blob_missing")
	// Nota in cartella inesistente e cartella con genitore inesistente.
	bonificaRejected(t, f, &models.SyncRequest{
		Notes: []models.NoteDTO{{ID: uuid, Title: "n", FolderID: strPtr("missing"), CreatedAt: 100, UpdatedAt: 100}},
	}, "note", uuid, "invalid_folder_id")
	bonificaRejected(t, f, &models.SyncRequest{
		Folders: []models.FolderDTO{{ID: uuid, Name: "f", ParentID: strPtr("missing"), UpdatedAt: 100}},
	}, "folder", uuid, "invalid_parent_id")

	if got := truncateForLog(strings.Repeat("é", 20)); len(got) != 32 || !utf8.ValidString(got) {
		t.Fatalf("truncate UTF-8: %q (%d byte)", got, len(got))
	}
	if got := truncateForLog(strings.Repeat("a", 31) + "éé"); got != strings.Repeat("a", 31) {
		t.Fatalf("truncate a metà runa: %q", got)
	}
	if got := rejectedID(uuid); got != uuid {
		t.Fatalf("rejectedID ha mutilato un UUID valido: %q", got)
	}
}

// Punto 2: i tombstone con campi legacy sporchi restano cancellabili.
func TestBonificaLegacyTombstonesAreCancellable(t *testing.T) {
	f := newAttachmentSyncFixture(t)

	// Nota tombstone con created_at/updated_at a zero.
	bonificaOK(t, f, &models.SyncRequest{Notes: []models.NoteDTO{{
		ID: "note-legacy", Title: "vecchia", Content: "testo",
		CreatedAt: 0, UpdatedAt: 0, DeletedAt: int64Ptr(5000),
	}}})
	note, err := db.NewNotesRepo(f.db).Get(f.ctx, f.userID, "note-legacy")
	if err != nil || note == nil || note.DeletedAt == nil || *note.DeletedAt != 5000 {
		t.Fatalf("tombstone nota legacy: %+v err=%v", note, err)
	}
	if note.CreatedAt != 5000 || note.UpdatedAt != 5000 || note.Title != "" || note.Content != "" {
		t.Fatalf("tombstone nota non sanificato: %+v", note)
	}

	// Allegato: prima valido con blob, poi tombstone con kind/mime/size/sha
	// sporchi. Lo sha vero sul server va conservato (rilascio blob).
	sha := fixtureSHA()
	if err := db.NewBlobsRepo(f.db).InsertBlob(f.ctx, &models.Blob{
		UserID: f.userID, SHA256: sha, SizeBytes: 12, Mime: "application/pdf", CreatedAt: 10,
	}); err != nil {
		t.Fatal(err)
	}
	bonificaOK(t, f, &models.SyncRequest{
		Attachments: []models.AttachmentDTO{attachmentDTO("att-legacy", "doc.pdf", sha, 1000)},
	})
	dirty := models.AttachmentDTO{
		ID: "att-legacy", Name: "doc.pdf", Kind: "garbage", Mime: "x/y",
		SizeBytes: -5, SHA256: "non-uno-sha", CreatedAt: 0, UpdatedAt: 0,
		DeletedAt: int64Ptr(6000),
	}
	bonificaOK(t, f, &models.SyncRequest{Attachments: []models.AttachmentDTO{dirty}})
	att, err := db.NewAttachmentsRepo(f.db).Get(f.ctx, f.userID, "att-legacy")
	if err != nil || att == nil || att.DeletedAt == nil {
		t.Fatalf("tombstone allegato legacy: %+v err=%v", att, err)
	}
	if att.SHA256 != sha || att.Kind != "pdf" || att.Mime != "application/pdf" || att.SizeBytes != 12 || att.Name != "" {
		t.Fatalf("metadati tombstone allegato non conservati: %+v", att)
	}
	if blob, err := db.NewBlobsRepo(f.db).GetBlob(f.ctx, f.userID, sha); err != nil || blob != nil {
		t.Fatalf("blob non rilasciato dopo tombstone legacy: %+v err=%v", blob, err)
	}

	// Cartella tombstone mai vista con genitore inesistente: accettata in radice.
	bonificaOK(t, f, &models.SyncRequest{Folders: []models.FolderDTO{{
		ID: "folder-ghost", Name: "fantasma", ParentID: strPtr("missing-parent"),
		UpdatedAt: 100, DeletedAt: int64Ptr(200),
	}}})
	ghost, err := db.NewFoldersRepo(f.db).Get(f.ctx, f.userID, "folder-ghost")
	if err != nil || ghost == nil || ghost.DeletedAt == nil || ghost.ParentID != nil {
		t.Fatalf("tombstone cartella senza genitore: %+v err=%v", ghost, err)
	}

	// Cartella esistente cancellata con genitore inesistente nel push: si
	// aggiorna conservando il genitore sul server.
	bonificaOK(t, f, &models.SyncRequest{Folders: []models.FolderDTO{
		{ID: "parent", Name: "genitore", UpdatedAt: 100},
		{ID: "child", Name: "figlio", ParentID: strPtr("parent"), UpdatedAt: 100},
	}})
	bonificaOK(t, f, &models.SyncRequest{Folders: []models.FolderDTO{{
		ID: "child", Name: "figlio", ParentID: strPtr("missing-parent"),
		UpdatedAt: 300, DeletedAt: int64Ptr(300),
	}}})
	child, err := db.NewFoldersRepo(f.db).Get(f.ctx, f.userID, "child")
	if err != nil || child == nil || child.DeletedAt == nil || child.ParentID == nil || *child.ParentID != "parent" {
		t.Fatalf("tombstone cartella esistente: %+v err=%v", child, err)
	}
}

// Punto 3: updated_at assente su record attivo = rifiuto, non promozione a
// "adesso" che vince il LWW. Idem deleted_at presente ma <= 0.
func TestBonificaZeroUpdatedAtRejected(t *testing.T) {
	f := newAttachmentSyncFixture(t)
	bonificaRejected(t, f, &models.SyncRequest{
		Notes: []models.NoteDTO{{ID: "n-zero", Title: "n", CreatedAt: 100, UpdatedAt: 0}},
	}, "note", "n-zero", "invalid_updated_at")
	bonificaRejected(t, f, &models.SyncRequest{
		Folders: []models.FolderDTO{{ID: "f-zero", Name: "f", UpdatedAt: 0}},
	}, "folder", "f-zero", "invalid_updated_at")
	dto := attachmentDTO("a-zero", "x.pdf", fixtureSHA(), 0)
	bonificaRejected(t, f, &models.SyncRequest{
		Attachments: []models.AttachmentDTO{dto},
	}, "attachment", "a-zero", "invalid_updated_at")
	bonificaRejected(t, f, &models.SyncRequest{
		Notes: []models.NoteDTO{{ID: "n-delzero", CreatedAt: 100, UpdatedAt: 100, DeletedAt: int64Ptr(0)}},
	}, "note", "n-delzero", "invalid_updated_at")
	// La nota rifiutata non deve esistere sul server.
	if note, err := db.NewNotesRepo(f.db).Get(f.ctx, f.userID, "n-zero"); err != nil || note != nil {
		t.Fatalf("nota con updated_at zero persistita: %+v err=%v", note, err)
	}
}

// Punto 4: un record perdente nel LWW non avvelena il batch.
func TestBonificaLWWLoserDoesNotPoisonBatch(t *testing.T) {
	f := newAttachmentSyncFixture(t)
	sha := fixtureSHA()
	if err := db.NewBlobsRepo(f.db).InsertBlob(f.ctx, &models.Blob{
		UserID: f.userID, SHA256: sha, SizeBytes: 12, Mime: "application/pdf", CreatedAt: 10,
	}); err != nil {
		t.Fatal(err)
	}
	bonificaOK(t, f, &models.SyncRequest{
		Folders:     []models.FolderDTO{{ID: "folder-win", Name: "vincente", UpdatedAt: 1000}},
		Notes:       []models.NoteDTO{{ID: "note-win", Title: "vincente", CreatedAt: 100, UpdatedAt: 1000}},
		Attachments: []models.AttachmentDTO{attachmentDTO("att-win", "vincente.pdf", sha, 1000)},
	})

	// Allegato perdente con blob mancante (sha diverso, mai caricato).
	missingSHA := strings.Repeat("a", 64)
	resp := bonificaOK(t, f, &models.SyncRequest{
		LastSyncedAt: 1,
		Attachments:  []models.AttachmentDTO{attachmentDTO("att-win", "perdente.pdf", missingSHA, 900)},
	})
	if resp.Attachments == nil || len(*resp.Attachments) != 1 || (*resp.Attachments)[0].Name != "vincente.pdf" {
		t.Fatalf("vincente allegato non ri-consegnata: %+v", resp.Attachments)
	}
	// Allegato perdente con size incoerente col blob.
	badSize := attachmentDTO("att-win", "perdente.pdf", sha, 900)
	badSize.SizeBytes = 999
	bonificaOK(t, f, &models.SyncRequest{Attachments: []models.AttachmentDTO{badSize}})

	// Nota perdente agganciata a una cartella inesistente.
	resp = bonificaOK(t, f, &models.SyncRequest{
		LastSyncedAt: 1,
		Notes: []models.NoteDTO{{
			ID: "note-win", Title: "perdente", FolderID: strPtr("missing"),
			CreatedAt: 100, UpdatedAt: 900,
		}},
	})
	if len(resp.Notes) != 1 || resp.Notes[0].Title != "vincente" {
		t.Fatalf("vincente nota non ri-consegnata: %+v", resp.Notes)
	}

	// Cartella perdente con genitore inesistente.
	resp = bonificaOK(t, f, &models.SyncRequest{
		LastSyncedAt: 1,
		Folders: []models.FolderDTO{{
			ID: "folder-win", Name: "perdente", ParentID: strPtr("missing"), UpdatedAt: 900,
		}},
	})
	if len(resp.Folders) != 1 || resp.Folders[0].Name != "vincente" {
		t.Fatalf("vincente cartella non ri-consegnata: %+v", resp.Folders)
	}
}

// Punto 5: nota/allegato attivo in cartella tombstone = rifiuto riparabile,
// salvo push già perdente contro il tombstone sul server.
func TestBonificaActiveRecordInTombstoneFolderRejected(t *testing.T) {
	f := newAttachmentSyncFixture(t)
	sha := fixtureSHA()
	if err := db.NewBlobsRepo(f.db).InsertBlob(f.ctx, &models.Blob{
		UserID: f.userID, SHA256: sha, SizeBytes: 12, Mime: "application/pdf", CreatedAt: 10,
	}); err != nil {
		t.Fatal(err)
	}
	bonificaOK(t, f, &models.SyncRequest{
		Folders: []models.FolderDTO{{ID: "folder-del", Name: "da cancellare", UpdatedAt: 100}},
		Notes: []models.NoteDTO{{
			ID: "note-inside", Title: "dentro", FolderID: strPtr("folder-del"),
			CreatedAt: 100, UpdatedAt: 100,
		}},
	})
	// Cancellazione cartella: cascata forzata sulla nota.
	bonificaOK(t, f, &models.SyncRequest{Folders: []models.FolderDTO{{
		ID: "folder-del", Name: "da cancellare", UpdatedAt: 200, DeletedAt: int64Ptr(200),
	}}})

	uuid := "123e4567-e89b-12d3-a456-426614174000"
	bonificaRejected(t, f, &models.SyncRequest{Notes: []models.NoteDTO{{
		ID: uuid, Title: "zombie", FolderID: strPtr("folder-del"),
		CreatedAt: 300, UpdatedAt: 300,
	}}}, "note", uuid, "invalid_folder_id")

	dto := attachmentDTO(uuid, "zombie.pdf", sha, 300)
	dto.FolderID = strPtr("folder-del")
	bonificaRejected(t, f, &models.SyncRequest{
		Attachments: []models.AttachmentDTO{dto},
	}, "attachment", uuid, "invalid_folder_id")

	// La vecchia copia attiva della nota cancellata in cascata ha perso il
	// LWW contro il tombstone: niente rifiuto, il tombstone viene
	// ri-consegnato.
	resp := bonificaOK(t, f, &models.SyncRequest{
		LastSyncedAt: time.Now().Add(-time.Hour).UnixMilli(),
		Notes: []models.NoteDTO{{
			ID: "note-inside", Title: "dentro", FolderID: strPtr("folder-del"),
			CreatedAt: 100, UpdatedAt: 100,
		}},
	})
	found := false
	for _, n := range resp.Notes {
		if n.ID == "note-inside" && n.DeletedAt != nil {
			found = true
		}
	}
	if !found {
		t.Fatalf("tombstone nota non ri-consegnato al perdente: %+v", resp.Notes)
	}
}

// Punto 7: la pull in snapshot rilascia la connessione (pool da 1) prima di
// restituire i dati: una scrittura successiva non deve bloccarsi.
func TestBonificaPullSnapshotReleasesConnection(t *testing.T) {
	f := newAttachmentSyncFixture(t)
	bonificaOK(t, f, &models.SyncRequest{
		Notes: []models.NoteDTO{{ID: "n1", Title: "n", CreatedAt: 100, UpdatedAt: 100}},
	})
	folders, notes, _, err := f.h.pullSnapshot(f.ctx, f.userID, 0, 1<<62, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(folders) != 0 || len(notes) != 1 {
		t.Fatalf("snapshot: folders=%d notes=%d", len(folders), len(notes))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := f.db.ExecContext(ctx, `UPDATE notes SET title = 'x' WHERE id = 'n1'`); err != nil {
		t.Fatalf("connessione non rilasciata dopo lo snapshot: %v", err)
	}
}
