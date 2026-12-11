package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"notes-server/internal/auth"
	"notes-server/internal/blobs"
	"notes-server/internal/db"
	"notes-server/internal/handlers"
)

// attachmentsEnv espone store e AdminHandler per i test che devono tenere
// il lock utente o attendere le pulizie file.
type attachmentsEnv struct {
	*testEnv
	store *blobs.Store
	admin *handlers.AdminHandler
}

func newAttachmentsEnv(t *testing.T) *attachmentsEnv {
	t.Helper()
	path := filepath.Join(t.TempDir(), "attachments.db")
	sqlDB, err := db.Open(path)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	cfg := config{
		DBPath: path, JWTSecret: testSecret, AdminUser: "root", AdminPass: "a-very-long-admin-pass",
		JWTTTL: time.Hour, AdminSessionTTL: time.Hour, AttachmentsEnabled: true,
		BlobDir: t.TempDir(), AttachmentMaxBytes: 1 << 20, AttachmentChunkBytes: 256 << 10,
	}
	tm := auth.NewTokenManager(cfg.JWTSecret, cfg.JWTTTL)
	repo := db.NewRevocationRepo(sqlDB)
	if err := tm.AttachStore(context.Background(), repo); err != nil {
		t.Fatalf("attach token store: %v", err)
	}
	adminSessions := auth.NewAdminSessionManager(cfg.JWTSecret, cfg.AdminPass, cfg.AdminSessionTTL)
	if err := adminSessions.AttachStore(context.Background(), repo); err != nil {
		t.Fatalf("attach admin store: %v", err)
	}
	store, err := blobs.NewStore(cfg.BlobDir)
	if err != nil {
		t.Fatalf("blob store: %v", err)
	}
	h, adminHandler, err := buildRouterWithAdminHandler(cfg, sqlDB, tm, adminSessions, store)
	if err != nil {
		t.Fatalf("router: %v", err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	users := db.NewUsersRepo(sqlDB)
	hash, err := auth.HashPassword("password-di-prova")
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	if _, err := users.Create(context.Background(), "mario", hash); err != nil {
		t.Fatalf("create user: %v", err)
	}
	return &attachmentsEnv{
		testEnv: &testEnv{
			t: t, srv: srv, users: users, tm: tm, repo: repo,
			refresh: db.NewRefreshTokensRepo(sqlDB), path: path, sqlDB: sqlDB,
			settings: db.NewServerSettingsRepo(sqlDB),
		},
		store: store,
		admin: adminHandler,
	}
}

func TestAttachmentsRoutesEndToEndWithJWTAndRange(t *testing.T) {
	e := newAttachmentsEnv(t)
	token := e.login("mario")

	code, health, _ := e.do(http.MethodGet, "/healthz", "", nil, nil)
	if code != http.StatusOK || !strings.Contains(string(health), `"attachments":true`) {
		t.Fatalf("health caps: status=%d body=%s", code, health)
	}
	code, configBody, _ := e.do(http.MethodGet, "/api/v1/blobs/config", token, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(configBody), `"enabled":true`) {
		t.Fatalf("blob config: status=%d body=%s", code, configBody)
	}

	content := []byte("%PDF-1.4\nrouter integration test")
	sum := sha256.Sum256(content)
	sha := hex.EncodeToString(sum[:])
	code, body, _ := e.do(http.MethodPost, "/api/v1/blobs/upload", token,
		map[string]any{"sha256": sha, "size": len(content), "mime": "application/pdf"}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create upload: status=%d body=%s", code, body)
	}
	var created struct {
		UploadID string `json:"upload_id"`
	}
	if err := json.Unmarshal(body, &created); err != nil || created.UploadID == "" {
		t.Fatalf("upload_id non valido: body=%s err=%v", body, err)
	}

	patchReq, err := http.NewRequest(http.MethodPatch,
		e.srv.URL+"/api/v1/blobs/upload?id="+created.UploadID, bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	patchReq.Header.Set("Authorization", "Bearer "+token)
	patchReq.Header.Set("Content-Type", "application/offset+octet-stream")
	patchReq.Header.Set("Upload-Offset", "0")
	patchResp, err := http.DefaultClient.Do(patchReq)
	if err != nil {
		t.Fatalf("PATCH upload: %v", err)
	}
	patchBody, _ := io.ReadAll(patchResp.Body)
	_ = patchResp.Body.Close()
	if patchResp.StatusCode != http.StatusOK || !bytes.Contains(patchBody, []byte(`"status":"complete"`)) {
		t.Fatalf("complete: status=%d body=%s", patchResp.StatusCode, patchBody)
	}

	// Se la risposta finale si perde, il client riparte con POST: il PATCH
	// ripetuto trova la sessione chiusa e il POST successivo scopre il blob.
	retryPatch, err := http.NewRequest(http.MethodPatch,
		e.srv.URL+"/api/v1/blobs/upload?id="+created.UploadID, bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	retryPatch.Header.Set("Authorization", "Bearer "+token)
	retryPatch.Header.Set("Content-Type", "application/offset+octet-stream")
	retryPatch.Header.Set("Upload-Offset", "0")
	retryResp, err := http.DefaultClient.Do(retryPatch)
	if err != nil {
		t.Fatalf("PATCH ripetuto: %v", err)
	}
	_ = retryResp.Body.Close()
	if retryResp.StatusCode != http.StatusNotFound {
		t.Fatalf("PATCH dopo completamento: status=%d, atteso 404", retryResp.StatusCode)
	}
	code, existsBody, _ := e.do(http.MethodPost, "/api/v1/blobs/upload", token,
		map[string]any{"sha256": sha, "size": len(content), "mime": "application/pdf"}, nil)
	if code != http.StatusOK || !bytes.Contains(existsBody, []byte(`"status":"exists"`)) {
		t.Fatalf("recupero dopo risposta persa: status=%d body=%s", code, existsBody)
	}

	code, downloaded, headers := e.do(http.MethodGet, "/api/v1/blobs/download?sha256="+sha, token, nil,
		map[string]string{"Accept-Encoding": "gzip"})
	if code != http.StatusOK || !bytes.Equal(downloaded, content) {
		t.Fatalf("download: status=%d body=%q", code, downloaded)
	}
	if headers.Get("Content-Encoding") != "" {
		t.Fatalf("download blob compresso inaspettatamente: %q", headers.Get("Content-Encoding"))
	}

	code, ranged, rangeHeaders := e.do(http.MethodGet, "/api/v1/blobs/download?sha256="+sha, token, nil,
		map[string]string{"Range": "bytes=0-4", "Accept-Encoding": "gzip"})
	if code != http.StatusPartialContent || !bytes.Equal(ranged, content[:5]) || rangeHeaders.Get("Content-Encoding") != "" {
		t.Fatalf("Range: status=%d body=%q headers=%v", code, ranged, rangeHeaders)
	}
}

// TestAdminDeleteDoesNotWaitForBlobCleanup: la pulizia dei file non deve
// allungare la richiesta admin (SCR-20). Il test tiene il lock utente, così
// RemoveUser resta in attesa: con la vecchia chiamata sincrona la POST
// sarebbe rimasta bloccata fino al timeout del client.
func TestAdminDeleteDoesNotWaitForBlobCleanup(t *testing.T) {
	e := newAttachmentsEnv(t)
	ctx := context.Background()
	user, err := e.users.GetByUsername(ctx, "mario")
	if err != nil || user == nil {
		t.Fatalf("utente: %v %v", user, err)
	}

	releaseLock, ok := e.store.LockUser(ctx, user.ID)
	if !ok {
		t.Fatal("lock utente non acquisito")
	}
	released := false
	defer func() {
		if !released {
			releaseLock()
		}
	}()

	cookie := e.adminCookie()
	form := url.Values{"user_id": {user.ID}}
	req, _ := http.NewRequest("POST", e.srv.URL+"/admin/users/delete", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.AddCookie(cookie)
	client := &http.Client{
		Timeout: 3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("DeleteUser bloccata dalla pulizia file: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("eliminazione: %d", resp.StatusCode)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("DeleteUser ha atteso la pulizia file: %v", elapsed)
	}

	waited := make(chan struct{})
	go func() {
		e.admin.WaitUserCleanups()
		close(waited)
	}()
	select {
	case <-waited:
		t.Fatal("WaitUserCleanups non ha atteso la pulizia in corso")
	case <-time.After(100 * time.Millisecond):
	}
	releaseLock()
	released = true
	select {
	case <-waited:
	case <-time.After(3 * time.Second):
		t.Fatal("WaitUserCleanups non è terminata dopo il rilascio del lock")
	}
}
