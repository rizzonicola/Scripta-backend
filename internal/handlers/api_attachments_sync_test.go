package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"notes-server/internal/blobs"
	"notes-server/internal/db"
	"notes-server/internal/middleware"
	"notes-server/internal/models"
)

type attachmentSyncFixture struct {
	db      *sql.DB
	h       *SyncHandler
	ctx     context.Context
	userID  string
	otherID string
}

func newAttachmentSyncFixture(t *testing.T) *attachmentSyncFixture {
	t.Helper()
	conn, err := db.Open(filepath.Join(t.TempDir(), "attachments-sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	users := db.NewUsersRepo(conn)
	user, err := users.Create(context.Background(), "attachment-sync", "hash")
	if err != nil {
		t.Fatal(err)
	}
	other, err := users.Create(context.Background(), "attachment-other", "hash")
	if err != nil {
		t.Fatal(err)
	}
	h := NewSyncHandler(conn)
	h.AttachmentsEnabled = true
	h.AttachmentMaxBytes = 10 << 20
	h.Caps = models.Caps{Proto: 2, Attachments: true}
	ctx := context.WithValue(context.Background(), middleware.CtxUserID, user.ID)
	ctx = context.WithValue(ctx, middleware.CtxAccountStatus, db.AccountStatus{})
	return &attachmentSyncFixture{db: conn, h: h, ctx: ctx, userID: user.ID, otherID: other.ID}
}

func attachmentDTO(id, name, sha string, updatedAt int64) models.AttachmentDTO {
	return models.AttachmentDTO{
		ID: id, Name: name, Kind: "pdf", Mime: "application/pdf", SizeBytes: 12, SHA256: sha,
		CreatedAt: 100, UpdatedAt: updatedAt,
	}
}

func postAttachmentSync(t *testing.T, f *attachmentSyncFixture, payload map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/sync", bytes.NewReader(body)).WithContext(f.ctx)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.h.Sync(w, r)
	return w
}

func baseAttachmentSyncPayload() map[string]any {
	return map[string]any{"last_synced_at": int64(0), "folders": []any{}, "notes": []any{}}
}

func fixtureSHA() string {
	sum := sha256.Sum256([]byte("pdf bytes"))
	return hex.EncodeToString(sum[:])
}

func TestAttachmentSyncOptInAndMissingBlobRollback(t *testing.T) {
	f := newAttachmentSyncFixture(t)

	withoutOptIn := postAttachmentSync(t, f, baseAttachmentSyncPayload())
	if withoutOptIn.Code != http.StatusOK {
		t.Fatalf("sync senza opt-in: %d %s", withoutOptIn.Code, withoutOptIn.Body.String())
	}
	var response map[string]json.RawMessage
	if err := json.Unmarshal(withoutOptIn.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if _, present := response["attachments"]; present {
		t.Fatalf("la risposta senza opt-in contiene attachments: %s", withoutOptIn.Body.String())
	}

	emptyOptIn := baseAttachmentSyncPayload()
	emptyOptIn["attachments"] = []models.AttachmentDTO{}
	empty := postAttachmentSync(t, f, emptyOptIn)
	if empty.Code != http.StatusOK {
		t.Fatalf("sync attachments vuoto: %d %s", empty.Code, empty.Body.String())
	}
	if err := json.Unmarshal(empty.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if raw, present := response["attachments"]; !present || string(raw) != "[]" {
		t.Fatalf("attachments deve essere []: presente=%v valore=%s", present, raw)
	}

	sha := fixtureSHA()
	missing := baseAttachmentSyncPayload()
	missing["notes"] = []any{map[string]any{
		"id": "note-atomic", "title": "rollback", "content": "", "folder_id": nil,
		"is_favorite": false, "is_pinned": false, "order_index": 0,
		"created_at": 100, "updated_at": 100, "deleted_at": nil,
	}}
	missing["attachments"] = []models.AttachmentDTO{attachmentDTO("a-missing", "mancante.pdf", sha, 100)}
	stampBefore, err := db.NewSyncStateRepo(f.db).GetInt(f.ctx, db.StampLastKey)
	if err != nil {
		t.Fatal(err)
	}
	bad := postAttachmentSync(t, f, missing)
	if bad.Code != http.StatusUnprocessableEntity || !bytes.Contains(bad.Body.Bytes(), []byte("blob_missing")) {
		t.Fatalf("blob missing: status=%d body=%s", bad.Code, bad.Body.String())
	}
	if note, err := db.NewNotesRepo(f.db).Get(f.ctx, f.userID, "note-atomic"); err != nil || note != nil {
		t.Fatalf("rollback parziale: nota=%+v err=%v", note, err)
	}
	if stamp, err := db.NewSyncStateRepo(f.db).GetInt(f.ctx, db.StampLastKey); err != nil || stamp != stampBefore {
		t.Fatalf("lo stamp del batch rifiutato non è stato rollbackato: prima=%d dopo=%d err=%v", stampBefore, stamp, err)
	}
}

func TestAttachmentSyncPushLWWPullTombstoneAndQuotaRelease(t *testing.T) {
	f := newAttachmentSyncFixture(t)
	sha := fixtureSHA()
	if err := db.NewBlobsRepo(f.db).InsertBlob(f.ctx, &models.Blob{
		UserID: f.userID, SHA256: sha, SizeBytes: 12, Mime: "application/pdf", CreatedAt: 10,
	}); err != nil {
		t.Fatal(err)
	}

	push := baseAttachmentSyncPayload()
	push["attachments"] = []models.AttachmentDTO{attachmentDTO("a-1", "Documento.pdf", sha, 1000)}
	first := postAttachmentSync(t, f, push)
	if first.Code != http.StatusOK {
		t.Fatalf("push allegato: %d %s", first.Code, first.Body.String())
	}
	var firstResponse struct {
		ServerTime  int64                  `json:"server_time"`
		Attachments []models.AttachmentDTO `json:"attachments"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &firstResponse); err != nil {
		t.Fatal(err)
	}
	if len(firstResponse.Attachments) != 1 || firstResponse.Attachments[0].Name != "Documento.pdf" {
		t.Fatalf("pull dopo push: %+v", firstResponse.Attachments)
	}

	// Il client manda una versione più vecchia: il server la ri-consegna ma
	// non sovrascrive i metadati che hanno già vinto il confronto LWW.
	older := baseAttachmentSyncPayload()
	older["attachments"] = []models.AttachmentDTO{attachmentDTO("a-1", "vecchio.pdf", sha, 900)}
	second := postAttachmentSync(t, f, older)
	if second.Code != http.StatusOK {
		t.Fatalf("push LWW perdente: %d %s", second.Code, second.Body.String())
	}
	var secondResponse struct {
		Attachments []models.AttachmentDTO `json:"attachments"`
	}
	if err := json.Unmarshal(second.Body.Bytes(), &secondResponse); err != nil {
		t.Fatal(err)
	}
	if len(secondResponse.Attachments) != 1 || secondResponse.Attachments[0].Name != "Documento.pdf" {
		t.Fatalf("LWW non conservato: %+v", secondResponse.Attachments)
	}

	deletedAt := int64(2000)
	tombstone := attachmentDTO("a-1", "Documento.pdf", sha, 2000)
	tombstone.DeletedAt = &deletedAt
	remove := baseAttachmentSyncPayload()
	remove["attachments"] = []models.AttachmentDTO{tombstone}
	third := postAttachmentSync(t, f, remove)
	if third.Code != http.StatusOK {
		t.Fatalf("tombstone: %d %s", third.Code, third.Body.String())
	}
	stored, err := db.NewAttachmentsRepo(f.db).Get(f.ctx, f.userID, "a-1")
	if err != nil {
		t.Fatal(err)
	}
	if stored == nil || stored.DeletedAt == nil || stored.Name != "" {
		t.Fatalf("tombstone non normalizzato: %+v", stored)
	}
	blob, err := db.NewBlobsRepo(f.db).GetBlob(f.ctx, f.userID, sha)
	if err != nil || blob != nil {
		t.Fatalf("blob non referenziato non rilasciato: blob=%+v err=%v", blob, err)
	}
}

func TestAttachmentSyncCascadeAndOwnership(t *testing.T) {
	f := newAttachmentSyncFixture(t)
	sha := fixtureSHA()
	if err := db.NewBlobsRepo(f.db).InsertBlob(f.ctx, &models.Blob{
		UserID: f.userID, SHA256: sha, SizeBytes: 12, Mime: "application/pdf", CreatedAt: 10,
	}); err != nil {
		t.Fatal(err)
	}
	folder := map[string]any{"id": "folder-a", "name": "Cartella", "parent_id": nil, "updated_at": 100, "deleted_at": nil}
	createFolder := baseAttachmentSyncPayload()
	createFolder["folders"] = []any{folder}
	if rr := postAttachmentSync(t, f, createFolder); rr.Code != http.StatusOK {
		t.Fatalf("creazione cartella: %d %s", rr.Code, rr.Body.String())
	}
	folderID := "folder-a"
	dto := attachmentDTO("a-folder", "Nella cartella.pdf", sha, 100)
	dto.FolderID = &folderID
	push := baseAttachmentSyncPayload()
	push["attachments"] = []models.AttachmentDTO{dto}
	if rr := postAttachmentSync(t, f, push); rr.Code != http.StatusOK {
		t.Fatalf("creazione allegato in cartella: %d %s", rr.Code, rr.Body.String())
	}
	deletedAt := int64(300)
	deleteFolder := baseAttachmentSyncPayload()
	deleteFolder["folders"] = []any{map[string]any{
		"id": "folder-a", "name": "Cartella", "parent_id": nil, "updated_at": 300, "deleted_at": deletedAt,
	}}
	if rr := postAttachmentSync(t, f, deleteFolder); rr.Code != http.StatusOK {
		t.Fatalf("cancellazione cartella: %d %s", rr.Code, rr.Body.String())
	}
	stored, err := db.NewAttachmentsRepo(f.db).Get(f.ctx, f.userID, "a-folder")
	if err != nil {
		t.Fatal(err)
	}
	if stored == nil || stored.DeletedAt == nil || stored.Name != "" {
		t.Fatalf("cascata allegati non eseguita: %+v", stored)
	}

	foreignFolder := "foreign-folder"
	if _, err := f.db.ExecContext(f.ctx, `INSERT INTO folders(id, user_id, name, parent_id, updated_at, synced_at, deleted_at) VALUES(?, ?, 'altra', NULL, 1, 1, NULL)`, foreignFolder, f.otherID); err != nil {
		t.Fatal(err)
	}
	sha2Bytes := sha256.Sum256([]byte("second blob"))
	sha2 := hex.EncodeToString(sha2Bytes[:])
	if err := db.NewBlobsRepo(f.db).InsertBlob(f.ctx, &models.Blob{
		UserID: f.userID, SHA256: sha2, SizeBytes: 12, Mime: "application/pdf", CreatedAt: 10,
	}); err != nil {
		t.Fatal(err)
	}
	intruder := attachmentDTO("a-foreign", "altro.pdf", sha2, 400)
	intruder.FolderID = &foreignFolder
	ownership := baseAttachmentSyncPayload()
	ownership["attachments"] = []models.AttachmentDTO{intruder}
	bad := postAttachmentSync(t, f, ownership)
	if bad.Code != http.StatusUnprocessableEntity || !bytes.Contains(bad.Body.Bytes(), []byte("invalid_folder_id")) {
		t.Fatalf("ownership: status=%d body=%s", bad.Code, bad.Body.String())
	}
}

func TestValidateAttachmentDTOReasons(t *testing.T) {
	sha := fixtureSHA()
	valid := attachmentDTO("a1", "nome", sha, 10)
	cases := []struct {
		name   string
		dto    models.AttachmentDTO
		max    int64
		reason string
	}{
		{name: "valido", dto: valid, max: 100, reason: ""},
		// Il contratto vieta i caratteri di controllo negli ID (come le note):
		// "../x" è invece un ID sintatticamente valido, la cui ownership è
		// verificata dal trigger DB e non dal validatore puro.
		{name: "id", dto: models.AttachmentDTO{ID: "bad\x01id"}, reason: "invalid_id"},
		{name: "folder", dto: func() models.AttachmentDTO { x := valid; v := "bad\x01folder"; x.FolderID = &v; return x }(), reason: "invalid_folder_id"},
		{name: "created", dto: func() models.AttachmentDTO { x := valid; x.CreatedAt = 0; return x }(), reason: "invalid_created_at"},
		{name: "kind", dto: func() models.AttachmentDTO { x := valid; x.Kind = "image"; return x }(), reason: "invalid_kind"},
		{name: "mime", dto: func() models.AttachmentDTO { x := valid; x.Kind = "other"; x.Mime = "image/svg+xml"; return x }(), reason: "invalid_kind"},
		{name: "size", dto: func() models.AttachmentDTO { x := valid; x.SizeBytes = 101; return x }(), max: 100, reason: "invalid_size"},
		{name: "sha", dto: func() models.AttachmentDTO { x := valid; x.SHA256 = "ABC"; return x }(), reason: "invalid_sha256"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := validateAttachmentDTO(tc.dto, tc.max); got != tc.reason {
				t.Fatalf("reason=%q, atteso %q", got, tc.reason)
			}
		})
	}
	if got := normalizeAttachmentName("  a\x00b\x7f  "); got != "ab" {
		t.Fatalf("normalizzazione nome: %q", got)
	}
}

func TestAttachmentSyncAfterActualBlobUploadAndSecondDevicePull(t *testing.T) {
	f := newAttachmentSyncFixture(t)
	store, err := blobs.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.h.BlobStore = store
	blobHandler := NewBlobHandler(f.db, store)
	blobHandler.Enabled = true
	blobHandler.MaxFileBytes = 1 << 20
	content := []byte("%PDF-1.7\ncontenuto caricato prima della sync")
	sha := fixtureSHAForBytes(content)
	createBody, err := json.Marshal(map[string]any{"sha256": sha, "size": len(content), "mime": "application/pdf"})
	if err != nil {
		t.Fatal(err)
	}
	createRequest := httptest.NewRequest(http.MethodPost, "/api/v1/blobs/upload", bytes.NewReader(createBody)).WithContext(f.ctx)
	createRequest.Header.Set("Content-Type", "application/json")
	createResponse := httptest.NewRecorder()
	blobHandler.Upload(createResponse, createRequest)
	if createResponse.Code != http.StatusCreated {
		t.Fatalf("creazione upload: %d %s", createResponse.Code, createResponse.Body.String())
	}
	var created struct {
		UploadID string `json:"upload_id"`
	}
	if err := json.Unmarshal(createResponse.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	patchRequest := httptest.NewRequest(http.MethodPatch, "/api/v1/blobs/upload?id="+created.UploadID, bytes.NewReader(content)).WithContext(f.ctx)
	patchRequest.Header.Set("Content-Type", "application/offset+octet-stream")
	patchRequest.Header.Set("Upload-Offset", "0")
	patchResponse := httptest.NewRecorder()
	blobHandler.Upload(patchResponse, patchRequest)
	if patchResponse.Code != http.StatusOK {
		t.Fatalf("finalizzazione upload: %d %s", patchResponse.Code, patchResponse.Body.String())
	}

	dto := attachmentDTO("a-uploaded", "Caricato.pdf", sha, 100)
	dto.SizeBytes = int64(len(content))
	push := baseAttachmentSyncPayload()
	push["attachments"] = []models.AttachmentDTO{dto}
	firstDevice := postAttachmentSync(t, f, push)
	if firstDevice.Code != http.StatusOK {
		t.Fatalf("push dopo upload: %d %s", firstDevice.Code, firstDevice.Body.String())
	}

	// Un secondo dispositivo parte dal cursore zero e chiede lo stato completo.
	secondDevice := baseAttachmentSyncPayload()
	secondDevice["attachments"] = []models.AttachmentDTO{}
	pulled := postAttachmentSync(t, f, secondDevice)
	if pulled.Code != http.StatusOK {
		t.Fatalf("pull secondo dispositivo: %d %s", pulled.Code, pulled.Body.String())
	}
	var response struct {
		Attachments []models.AttachmentDTO `json:"attachments"`
	}
	if err := json.Unmarshal(pulled.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Attachments) != 1 || response.Attachments[0].ID != "a-uploaded" || response.Attachments[0].SHA256 != sha {
		t.Fatalf("allegato non consegnato al secondo dispositivo: %+v", response.Attachments)
	}
}

func fixtureSHAForBytes(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func TestAttachmentSyncRejectsBlobSizeAndMIMEMismatch(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*models.AttachmentDTO)
		reason string
	}{
		{
			name: "dimensione_blob",
			mutate: func(dto *models.AttachmentDTO) {
				dto.SizeBytes++
			},
			reason: "invalid_size",
		},
		{
			name: "mime_blob",
			mutate: func(dto *models.AttachmentDTO) {
				dto.Kind = "image"
				dto.Mime = "image/png"
			},
			reason: "invalid_mime",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newAttachmentSyncFixture(t)
			sha := fixtureSHA()
			if err := db.NewBlobsRepo(f.db).InsertBlob(f.ctx, &models.Blob{
				UserID: f.userID, SHA256: sha, SizeBytes: 12, Mime: "application/pdf", CreatedAt: 10,
			}); err != nil {
				t.Fatal(err)
			}

			dto := attachmentDTO("a-mismatch", "documento.pdf", sha, 100)
			tc.mutate(&dto)
			payload := baseAttachmentSyncPayload()
			payload["attachments"] = []models.AttachmentDTO{dto}
			response := postAttachmentSync(t, f, payload)
			if response.Code != http.StatusUnprocessableEntity || !bytes.Contains(response.Body.Bytes(), []byte(tc.reason)) {
				t.Fatalf("rifiuto %s: status=%d body=%s", tc.reason, response.Code, response.Body.String())
			}
			stored, err := db.NewAttachmentsRepo(f.db).Get(f.ctx, f.userID, dto.ID)
			if err != nil {
				t.Fatal(err)
			}
			if stored != nil {
				t.Fatalf("riga allegato persistita nonostante %s: %+v", tc.reason, stored)
			}
		})
	}
}
