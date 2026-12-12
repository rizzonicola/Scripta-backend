package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"notes-server/internal/blobs"
	"notes-server/internal/db"
	"notes-server/internal/middleware"
	"notes-server/internal/models"
)

type blobHandlerFixture struct {
	db     *sql.DB
	h      *BlobHandler
	ctx    context.Context
	userID string
	store  *blobs.Store
}

func newBlobHandlerFixture(t *testing.T) *blobHandlerFixture {
	t.Helper()
	conn, err := db.Open(filepath.Join(t.TempDir(), "blobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	user, err := db.NewUsersRepo(conn).Create(context.Background(), "blob-user", "hash")
	if err != nil {
		t.Fatal(err)
	}
	store, err := blobs.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := NewBlobHandler(conn, store)
	h.Enabled = true
	h.MaxFileBytes = 10 << 20
	h.ChunkBytes = 256 << 10
	ctx := context.WithValue(context.Background(), middleware.CtxUserID, user.ID)
	return &blobHandlerFixture{db: conn, h: h, ctx: ctx, userID: user.ID, store: store}
}

func blobRequest(t *testing.T, h *BlobHandler, ctx context.Context, method, target string, body io.Reader, headers map[string]string, download bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, body).WithContext(ctx)
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rr := httptest.NewRecorder()
	if download {
		h.Download(rr, req)
	} else {
		h.Upload(rr, req)
	}
	return rr
}

func createBlobSession(t *testing.T, f *blobHandlerFixture, content []byte, sha string) (string, int) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"sha256": sha, "size": len(content), "mime": "application/pdf"})
	if err != nil {
		t.Fatal(err)
	}
	rr := blobRequest(t, f.h, f.ctx, http.MethodPost, "/api/v1/blobs/upload", bytes.NewReader(body), map[string]string{"Content-Type": "application/json"}, false)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create session: status=%d body=%s", rr.Code, rr.Body.String())
	}
	var response struct {
		UploadID string `json:"upload_id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	return response.UploadID, rr.Code
}

func blobSHA(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func patchBlob(t *testing.T, f *blobHandlerFixture, id string, offset int64, chunk []byte) *httptest.ResponseRecorder {
	t.Helper()
	return blobRequest(t, f.h, f.ctx, http.MethodPatch, "/api/v1/blobs/upload?id="+id,
		bytes.NewReader(chunk), map[string]string{
			"Content-Type":  "application/offset+octet-stream",
			"Upload-Offset": fmt.Sprintf("%d", offset),
		}, false)
}

type rejectingBlobLimiter struct{}

func (rejectingBlobLimiter) Allow(string) bool { return false }

func TestBlobHandlerRecreatesMissingPartAtOffsetZero(t *testing.T) {
	f := newBlobHandlerFixture(t)
	content := []byte("%PDF-1.7\nrecupero dopo commit ambiguo")
	sha := blobSHA(content)
	id, _ := createBlobSession(t, f, content, sha)
	finalPath, err := f.store.FinalPath(f.userID, sha)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(finalPath), 0o750); err != nil {
		t.Fatal(err)
	}
	// Simula il file già pubblicato quando il commit della riga DB non è certo.
	if err := os.WriteFile(finalPath, content, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := f.store.RemovePart(id); err != nil {
		t.Fatalf("rimozione parziale per simulazione: %v", err)
	}

	completed := patchBlob(t, f, id, 0, content)
	if completed.Code != http.StatusOK {
		t.Fatalf("re-upload da offset zero: status=%d body=%s", completed.Code, completed.Body.String())
	}
	var result struct {
		Status string `json:"status"`
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(completed.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Status != "complete" || result.SHA256 != sha {
		t.Fatalf("risposta di recupero inattesa: %+v", result)
	}
	finalFile, _, err := f.store.Open(f.userID, sha)
	if err != nil {
		t.Fatalf("blob recuperato non apribile: %v", err)
	}
	_ = finalFile.Close()
}

func TestFinalizeStorageFailureClearsWedgedUpload(t *testing.T) {
	f := newBlobHandlerFixture(t)
	id, err := blobs.NewUploadID()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	u := &models.BlobUpload{
		ID:        id,
		UserID:    f.userID,
		SHA256:    blobSHA([]byte("contenuto")),
		SizeBytes: int64(len("contenuto")),
		CreatedAt: now,
		UpdatedAt: now,
		ExpiresAt: now + 3600,
	}
	if err := db.NewBlobsRepo(f.db).CreateUpload(f.ctx, u); err != nil {
		t.Fatal(err)
	}
	// Nessun file parziale: la finalizzazione fallisce e la sessione, già a
	// offset pieno, non deve restare aperta a bloccare i retry del client.
	rr := httptest.NewRecorder()
	f.h.finalizeUpload(f.ctx, rr, f.userID, u)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("finalize senza parziale: status=%d body=%s", rr.Code, rr.Body.String())
	}
	stored, err := db.NewBlobsRepo(f.db).GetUpload(f.ctx, f.userID, id)
	if err != nil {
		t.Fatal(err)
	}
	if stored != nil {
		t.Fatalf("sessione ancora aperta dopo errore di finalizzazione: %+v", stored)
	}
}

func TestBlobUploadUnsupportedMethodReturns405BeforeRateLimit(t *testing.T) {
	f := newBlobHandlerFixture(t)
	f.h.UserLimiter = rejectingBlobLimiter{}
	req := httptest.NewRequest(http.MethodPut, "/api/v1/blobs/upload", nil).WithContext(f.ctx)
	rr := httptest.NewRecorder()
	f.h.Upload(rr, req)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("metodo non ammesso: status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestBlobHandlerUploadDownloadRangeAndResume(t *testing.T) {
	f := newBlobHandlerFixture(t)
	content := []byte("%PDF-1.7\ncontenuto di prova")
	sha := blobSHA(content)
	id, _ := createBlobSession(t, f, content, sha)

	first := content[:8]
	resp := patchBlob(t, f, id, 0, first)
	if resp.Code != http.StatusNoContent || resp.Header().Get("Upload-Offset") != "8" {
		t.Fatalf("primo blocco: status=%d offset=%q body=%s", resp.Code, resp.Header().Get("Upload-Offset"), resp.Body.String())
	}

	head := blobRequest(t, f.h, f.ctx, http.MethodHead, "/api/v1/blobs/upload?id="+id, nil, nil, false)
	if head.Code != http.StatusOK || head.Header().Get("Upload-Offset") != "8" || head.Header().Get("Upload-Length") != fmt.Sprint(len(content)) {
		t.Fatalf("HEAD: status=%d headers=%v", head.Code, head.Header())
	}

	resumeBody, _ := json.Marshal(map[string]any{"sha256": sha, "size": len(content), "mime": "application/pdf"})
	resumed := blobRequest(t, f.h, f.ctx, http.MethodPost, "/api/v1/blobs/upload", bytes.NewReader(resumeBody), map[string]string{"Content-Type": "application/json"}, false)
	var resumeJSON struct {
		Status string `json:"status"`
		Offset int64  `json:"offset"`
	}
	if err := json.Unmarshal(resumed.Body.Bytes(), &resumeJSON); err != nil {
		t.Fatal(err)
	}
	if resumed.Code != http.StatusOK || resumeJSON.Status != "resumed" || resumeJSON.Offset != 8 {
		t.Fatalf("resume: status=%d response=%+v", resumed.Code, resumeJSON)
	}

	complete := patchBlob(t, f, id, 8, content[8:])
	if complete.Code != http.StatusOK {
		t.Fatalf("finalizzazione: status=%d body=%s", complete.Code, complete.Body.String())
	}
	var completeJSON struct {
		Status string `json:"status"`
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
		MIME   string `json:"mime"`
	}
	if err := json.Unmarshal(complete.Body.Bytes(), &completeJSON); err != nil {
		t.Fatal(err)
	}
	if completeJSON.Status != "complete" || completeJSON.SHA256 != sha || completeJSON.Size != int64(len(content)) || completeJSON.MIME != blobs.MimePDF {
		t.Fatalf("risposta completa inattesa: %+v", completeJSON)
	}

	full := blobRequest(t, f.h, f.ctx, http.MethodGet, "/api/v1/blobs/download?sha256="+sha, nil, nil, true)
	if full.Code != http.StatusOK || !bytes.Equal(full.Body.Bytes(), content) {
		t.Fatalf("download intero: status=%d body=%q", full.Code, full.Body.Bytes())
	}
	if full.Header().Get("Content-Security-Policy") != "default-src 'none'; sandbox" || full.Header().Get("Accept-Ranges") != "bytes" {
		t.Fatalf("header download mancanti: %v", full.Header())
	}

	rangeReq := httptest.NewRequest(http.MethodGet, "/api/v1/blobs/download?sha256="+sha, nil).WithContext(f.ctx)
	rangeReq.Header.Set("Range", "bytes=0-4")
	rangeRR := httptest.NewRecorder()
	f.h.Download(rangeRR, rangeReq)
	if rangeRR.Code != http.StatusPartialContent || !bytes.Equal(rangeRR.Body.Bytes(), content[:5]) {
		t.Fatalf("Range: status=%d body=%q", rangeRR.Code, rangeRR.Body.Bytes())
	}

	// Il secondo POST non apre una sessione: il blob esiste già per l'utente.
	exists := blobRequest(t, f.h, f.ctx, http.MethodPost, "/api/v1/blobs/upload", bytes.NewReader(resumeBody), map[string]string{"Content-Type": "application/json"}, false)
	if exists.Code != http.StatusOK || !bytes.Contains(exists.Body.Bytes(), []byte(`"status":"exists"`)) {
		t.Fatalf("dedupe utente: status=%d body=%s", exists.Code, exists.Body.String())
	}
}

func TestBlobHandlerRejectsChecksumAndUnsupportedContent(t *testing.T) {
	f := newBlobHandlerFixture(t)
	content := []byte("%PDF-1.4\nwrong checksum")
	wrongSHA := blobSHA([]byte("different"))
	id, _ := createBlobSession(t, f, content, wrongSHA)
	resp := patchBlob(t, f, id, 0, content)
	if resp.Code != http.StatusUnprocessableEntity || !bytes.Contains(resp.Body.Bytes(), []byte("checksum_mismatch")) {
		t.Fatalf("checksum: status=%d body=%s", resp.Code, resp.Body.String())
	}
	if got, err := db.NewBlobsRepo(f.db).GetUpload(f.ctx, f.userID, id); err != nil || got != nil {
		t.Fatalf("sessione checksum non eliminata: upload=%+v err=%v", got, err)
	}

	unsupported := []byte("<html>non è un PDF</html>")
	sha := blobSHA(unsupported)
	id, _ = createBlobSession(t, f, unsupported, sha)
	resp = patchBlob(t, f, id, 0, unsupported)
	if resp.Code != http.StatusUnsupportedMediaType || !bytes.Contains(resp.Body.Bytes(), []byte("unsupported_media_type")) {
		t.Fatalf("MIME: status=%d body=%s", resp.Code, resp.Body.String())
	}
}

func TestBlobHandlerOffsetQuotaIsolationAndDisabled(t *testing.T) {
	f := newBlobHandlerFixture(t)
	content := []byte("%PDF-1.4\ncontent")
	sha := blobSHA(content)
	id, _ := createBlobSession(t, f, content, sha)

	badOffset := patchBlob(t, f, id, 1, content[:4])
	if badOffset.Code != http.StatusConflict || badOffset.Header().Get("Upload-Offset") != "0" {
		t.Fatalf("offset mismatch: status=%d offset=%q", badOffset.Code, badOffset.Header().Get("Upload-Offset"))
	}

	other, err := db.NewUsersRepo(f.db).Create(context.Background(), "blob-other", "hash")
	if err != nil {
		t.Fatal(err)
	}
	otherCtx := context.WithValue(context.Background(), middleware.CtxUserID, other.ID)
	otherHead := blobRequest(t, f.h, otherCtx, http.MethodHead, "/api/v1/blobs/upload?id="+id, nil, nil, false)
	if otherHead.Code != http.StatusNotFound {
		t.Fatalf("sessione altrui visibile: %d %s", otherHead.Code, otherHead.Body.String())
	}
	// Il POST dello stesso hash per un altro utente non deve riprendere la sessione A.
	otherCreate := blobRequest(t, f.h, otherCtx, http.MethodPost, "/api/v1/blobs/upload", bytes.NewReader(mustJSON(t, map[string]any{"sha256": sha, "size": len(content), "mime": "application/pdf"})), map[string]string{"Content-Type": "application/json"}, false)
	if otherCreate.Code != http.StatusCreated || bytes.Contains(otherCreate.Body.Bytes(), []byte(`"status":"resumed"`)) {
		t.Fatalf("POST altro utente ha ripreso sessione altrui: %d %s", otherCreate.Code, otherCreate.Body.String())
	}
	otherDownload := blobRequest(t, f.h, otherCtx, http.MethodGet, "/api/v1/blobs/download?sha256="+sha, nil, nil, true)
	if otherDownload.Code != http.StatusNotFound {
		t.Fatalf("blob altrui visibile: %d %s", otherDownload.Code, otherDownload.Body.String())
	}

	quotaCtx := context.WithValue(f.ctx, middleware.CtxAccountStatus, db.AccountStatus{StorageQuotaBytes: 1})
	quotaBody, _ := json.Marshal(map[string]any{"sha256": blobSHA([]byte("quota")), "size": 500, "mime": "application/pdf"})
	quotaResp := blobRequest(t, f.h, quotaCtx, http.MethodPost, "/api/v1/blobs/upload", bytes.NewReader(quotaBody), map[string]string{"Content-Type": "application/json"}, false)
	if quotaResp.Code != http.StatusConflict || !bytes.Contains(quotaResp.Body.Bytes(), []byte("quota_exceeded")) {
		t.Fatalf("quota: status=%d body=%s", quotaResp.Code, quotaResp.Body.String())
	}

	badSHA := blobRequest(t, f.h, f.ctx, http.MethodGet, "/api/v1/blobs/download?sha256=../ABC", nil, nil, true)
	if badSHA.Code != http.StatusBadRequest {
		t.Fatalf("SHA non valido: %d", badSHA.Code)
	}

	f.h.Enabled = false
	disabled := blobRequest(t, f.h, f.ctx, http.MethodGet, "/api/v1/blobs/download?sha256="+sha, nil, nil, true)
	if disabled.Code != http.StatusNotFound || !bytes.Contains(disabled.Body.Bytes(), []byte("attachments_disabled")) {
		t.Fatalf("disattivato: status=%d body=%s", disabled.Code, disabled.Body.String())
	}
}

func TestBlobHandlerConfigAndInputLimits(t *testing.T) {
	f := newBlobHandlerFixture(t)
	configReq := httptest.NewRequest(http.MethodGet, "/api/v1/blobs/config", nil).WithContext(f.ctx)
	configRR := httptest.NewRecorder()
	f.h.Config(configRR, configReq)
	if configRR.Code != http.StatusOK || !bytes.Contains(configRR.Body.Bytes(), []byte(`"enabled":true`)) {
		t.Fatalf("config: status=%d body=%s", configRR.Code, configRR.Body.String())
	}

	largeBody, _ := json.Marshal(map[string]any{"sha256": blobSHA([]byte("large")), "size": (10 << 20) + 1, "mime": "application/pdf"})
	tooLarge := blobRequest(t, f.h, f.ctx, http.MethodPost, "/api/v1/blobs/upload", bytes.NewReader(largeBody), map[string]string{"Content-Type": "application/json"}, false)
	if tooLarge.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("file grande: %d %s", tooLarge.Code, tooLarge.Body.String())
	}
	badMIMEBody, _ := json.Marshal(map[string]any{"sha256": blobSHA([]byte("x")), "size": 1, "mime": "image/svg+xml"})
	badMIME := blobRequest(t, f.h, f.ctx, http.MethodPost, "/api/v1/blobs/upload", bytes.NewReader(badMIMEBody), map[string]string{"Content-Type": "application/json"}, false)
	if badMIME.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("MIME suggerito non valido: %d %s", badMIME.Code, badMIME.Body.String())
	}

	// Il limite di 8 sessioni è per utente, non globale.
	repo := db.NewBlobsRepo(f.db)
	now := time.Now().Unix()
	for i := 0; i < maxOpenUploads; i++ {
		id := fmt.Sprintf("%032x", i+1)
		if err := repo.CreateUpload(f.ctx, &models.BlobUpload{ID: id, UserID: f.userID, SHA256: blobSHA([]byte(fmt.Sprint(i))), SizeBytes: 1, CreatedAt: now, UpdatedAt: now, ExpiresAt: now + 3600}); err != nil {
			t.Fatal(err)
		}
	}
	full := blobRequest(t, f.h, f.ctx, http.MethodPost, "/api/v1/blobs/upload", bytes.NewReader(mustJSON(t, map[string]any{"sha256": blobSHA([]byte("ninth")), "size": 5, "mime": "application/pdf"})), map[string]string{"Content-Type": "application/json"}, false)
	if full.Code != http.StatusTooManyRequests {
		t.Fatalf("massimo sessioni: status=%d body=%s", full.Code, full.Body.String())
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// blockingDownloadWriter segnala il primo Write e resta bloccato: simula un
// download lento che in passato teneva il lock di lettura per tutta la risposta.
type blockingDownloadWriter struct {
	header  http.Header
	started chan struct{}
	unblock chan struct{}
	once    sync.Once
}

func (w *blockingDownloadWriter) Header() http.Header { return w.header }
func (w *blockingDownloadWriter) WriteHeader(int)     {}
func (w *blockingDownloadWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.unblock
	return len(p), nil
}

func TestDownloadReleasesReadLockBeforeServingBody(t *testing.T) {
	f := newBlobHandlerFixture(t)
	content := []byte("%PDF-1.7\ndownload lento")
	sha := blobSHA(content)
	id, _ := createBlobSession(t, f, content, sha)
	if resp := patchBlob(t, f, id, 0, content); resp.Code != http.StatusOK {
		t.Fatalf("finalizzazione: status=%d body=%s", resp.Code, resp.Body.String())
	}

	w := &blockingDownloadWriter{header: make(http.Header), started: make(chan struct{}), unblock: make(chan struct{})}
	done := make(chan struct{})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/blobs/download?sha256="+sha, nil).WithContext(f.ctx)
	go func() {
		defer close(done)
		f.h.Download(w, req)
	}()
	select {
	case <-w.started:
	case <-time.After(2 * time.Second):
		close(w.unblock)
		t.Fatal("il download non ha iniziato a scrivere")
	}

	// Mentre il body è in scrittura il lock esclusivo deve essere disponibile:
	// il lock di lettura è stato rilasciato subito dopo l'apertura del file.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	release, ok := f.store.LockUser(ctx, f.userID)
	if !ok {
		close(w.unblock)
		t.Fatal("LockUser bloccato durante il download: lock di lettura ancora tenuto")
	}
	release()
	close(w.unblock)
	<-done
}
