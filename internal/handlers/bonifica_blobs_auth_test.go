package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"notes-server/internal/auth"
	"notes-server/internal/db"
	"notes-server/internal/middleware"
	"notes-server/internal/models"
)

func uploadBlobFully(t *testing.T, f *blobHandlerFixture, content []byte) string {
	t.Helper()
	sha := blobSHA(content)
	id, _ := createBlobSession(t, f, content, sha)
	rr := patchBlob(t, f, id, 0, content)
	if rr.Code != http.StatusOK {
		t.Fatalf("upload completo: %d %s", rr.Code, rr.Body.String())
	}
	return sha
}

func createUploadRaw(t *testing.T, f *blobHandlerFixture, sha string, size int64, mime string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"sha256": sha, "size": size, "mime": mime})
	return blobRequest(t, f.h, f.ctx, http.MethodPost, "/api/v1/blobs/upload", bytes.NewReader(body),
		map[string]string{"Content-Type": "application/json"}, false)
}

func errorCode(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	return body.Code
}

// exists incoerente: size dichiarata diversa dalla registrata => 422 con
// code stabile, non un "exists" che mente al client.
func TestCreateUploadExistsMismatch(t *testing.T) {
	f := newBlobHandlerFixture(t)
	content := []byte("%PDF-1.7\ncontenuto")
	sha := uploadBlobFully(t, f, content)

	rr := createUploadRaw(t, f, sha, int64(len(content))+1, "application/pdf")
	if rr.Code != http.StatusUnprocessableEntity || errorCode(t, rr) != "invalid_size" {
		t.Fatalf("size diversa: %d %s", rr.Code, rr.Body.String())
	}
	// mime è solo un hint: sbagliato non blocca, exists riporta il vero MIME.
	rr = createUploadRaw(t, f, sha, int64(len(content)), "image/png")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"application/pdf"`) {
		t.Fatalf("mime hint diverso: %d %s", rr.Code, rr.Body.String())
	}
	rr = createUploadRaw(t, f, sha, int64(len(content)), "application/pdf")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"exists"`) {
		t.Fatalf("exists coerente: %d %s", rr.Code, rr.Body.String())
	}
}

// Riga blob senza file: niente "exists", re-upload consentito e guarito.
func TestCreateUploadHealsMissingFile(t *testing.T) {
	f := newBlobHandlerFixture(t)
	content := []byte("%PDF-1.7\nda guarire")
	sha := uploadBlobFully(t, f, content)
	finalPath, _ := f.store.FinalPath(f.userID, sha)
	if err := os.Remove(finalPath); err != nil {
		t.Fatal(err)
	}
	rr := createUploadRaw(t, f, sha, int64(len(content)), "application/pdf")
	if rr.Code != http.StatusCreated {
		t.Fatalf("re-upload dopo perdita file: %d %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		UploadID string `json:"upload_id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil || resp.UploadID == "" {
		t.Fatalf("sessione di guarigione assente: %s", rr.Body.String())
	}
	rr = patchBlob(t, f, resp.UploadID, 0, content)
	if rr.Code != http.StatusOK {
		t.Fatalf("finalize guarigione: %d %s", rr.Code, rr.Body.String())
	}
	rr = blobRequest(t, f.h, f.ctx, http.MethodGet, "/api/v1/blobs/download?sha256="+sha, nil, nil, true)
	if rr.Code != http.StatusOK || rr.Body.String() != string(content) {
		t.Fatalf("download dopo guarigione: %d %q", rr.Code, rr.Body.String())
	}
}

// Download di un file con dimensione diversa dalla registrata: 500
// generico, mai byte corrotti con ETag SHA.
func TestDownloadRefusesSizeMismatch(t *testing.T) {
	f := newBlobHandlerFixture(t)
	content := []byte("%PDF-1.7\ncontenuto intero")
	sha := uploadBlobFully(t, f, content)
	finalPath, _ := f.store.FinalPath(f.userID, sha)
	if err := os.WriteFile(finalPath, []byte("%PDF-"), 0o640); err != nil {
		t.Fatal(err)
	}
	rr := blobRequest(t, f.h, f.ctx, http.MethodGet, "/api/v1/blobs/download?sha256="+sha, nil, nil, true)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("download corrotto: %d %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "%PDF-") {
		t.Fatalf("byte corrotti serviti: %q", rr.Body.String())
	}
}

// PATCH: Content-Type con parametri/case accettato; body vuoto 400;
// chunked 411; lettura parziale 409 con Upload-Offset aggiornato.
func TestPatchContentTypeEmptyChunkedAndPartial(t *testing.T) {
	f := newBlobHandlerFixture(t)
	content := append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte("x"), 191)...)
	sha := blobSHA(content)
	id, _ := createBlobSession(t, f, content, sha)

	patch := func(body []byte, contentType string, contentLength int64) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/blobs/upload?id="+id, bytes.NewReader(body)).WithContext(f.ctx)
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Upload-Offset", "0")
		req.ContentLength = contentLength
		rr := httptest.NewRecorder()
		f.h.Upload(rr, req)
		return rr
	}
	if rr := patch(nil, "application/offset+octet-stream", 0); rr.Code != http.StatusBadRequest {
		t.Fatalf("body vuoto: %d %s", rr.Code, rr.Body.String())
	}
	if rr := patch(content[:10], "application/offset+octet-stream", -1); rr.Code != http.StatusLengthRequired {
		t.Fatalf("chunked: %d %s", rr.Code, rr.Body.String())
	}
	// Lettura parziale: dichiara 100 byte, ne arrivano 10.
	rr := patch(content[:10], "Application/Offset+Octet-Stream; charset=binary", 100)
	if rr.Code != http.StatusConflict || errorCode(t, rr) != "offset_mismatch" {
		t.Fatalf("parziale: %d %s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Upload-Offset"); got != "10" {
		t.Fatalf("Upload-Offset parziale = %q, atteso 10", got)
	}
	// Ripresa dall'offset riallineato fino a completamento.
	rr = patchBlob(t, f, id, 10, content[10:])
	if rr.Code != http.StatusOK {
		t.Fatalf("completamento dopo parziale: %d %s", rr.Code, rr.Body.String())
	}
}

// Logout con credenziali miste: refresh di un altro utente o sconosciuto
// => access revocato ma 401 invalid_grant; coerenti => 200.
func TestLogoutMixedCredentials(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "logout.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx := context.Background()
	users := db.NewUsersRepo(conn)
	userA, err := users.Create(ctx, "utente-a", "hash")
	if err != nil {
		t.Fatal(err)
	}
	userB, err := users.Create(ctx, "utente-b", "hash")
	if err != nil {
		t.Fatal(err)
	}
	tokens := auth.NewTokenManager("segreto-test-lungo", time.Hour)
	refreshRepo := db.NewRefreshTokensRepo(conn)
	h := NewAuthHandler(users, tokens, refreshRepo, time.Hour)

	makeRefresh := func(userID string) string {
		raw, hash, err := auth.NewRefreshToken()
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		err = refreshRepo.Create(ctx, db.RefreshToken{
			ID: fmt.Sprintf("rt-%s-%d", userID[:4], now.UnixNano()), UserID: userID,
			FamilyID: auth.NewRefreshFamilyID(), TokenHash: hash, PasswordVersion: 1,
			IssuedAt: now.UnixMilli(), ExpiresAt: now.Add(time.Hour).UnixMilli(),
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	logout := func(access, refresh string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"refresh_token": refresh})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", bytes.NewReader(body))
		if access != "" {
			req.Header.Set("Authorization", "Bearer "+access)
		}
		rr := httptest.NewRecorder()
		h.Logout(rr, req)
		return rr
	}

	accessA, _, err := tokens.GenerateToken(userA.ID, userA.Username, 1)
	if err != nil {
		t.Fatal(err)
	}
	refreshB := makeRefresh(userB.ID)
	rr := logout(accessA, refreshB)
	if rr.Code != http.StatusUnauthorized || errorCode(t, rr) != "invalid_grant" {
		t.Fatalf("logout misto altro utente: %d %s", rr.Code, rr.Body.String())
	}
	// La famiglia di B non deve essere stata revocata.
	stored, err := refreshRepo.GetByHash(ctx, auth.HashRefreshToken(refreshB))
	if err != nil || stored == nil || stored.RevokedAt != nil {
		t.Fatalf("famiglia altrui revocata: %+v %v", stored, err)
	}
	// L'access token di A invece è revocato nonostante il 401.
	claimsA, err := tokens.ParseToken(accessA)
	if err != nil {
		t.Fatal(err)
	}
	if !tokens.IsRevoked(claimsA) {
		t.Fatal("access token non revocato nel logout misto")
	}

	accessA2, _, _ := tokens.GenerateToken(userA.ID, userA.Username, 1)
	rr = logout(accessA2, "refresh-sconosciuto")
	if rr.Code != http.StatusUnauthorized || errorCode(t, rr) != "invalid_grant" {
		t.Fatalf("logout refresh sconosciuto: %d %s", rr.Code, rr.Body.String())
	}

	accessA3, _, _ := tokens.GenerateToken(userA.ID, userA.Username, 1)
	refreshA := makeRefresh(userA.ID)
	rr = logout(accessA3, refreshA)
	if rr.Code != http.StatusOK {
		t.Fatalf("logout coerente: %d %s", rr.Code, rr.Body.String())
	}
}

// Settings PUT incompleto/zero => 400; GET normalizza righe legacy.
func TestSettingsPutIncompleteAndGetNormalizes(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx := context.Background()
	user, err := db.NewUsersRepo(conn).Create(ctx, "utente-settings", "hash")
	if err != nil {
		t.Fatal(err)
	}
	h := NewSettingsHandler(db.NewSettingsRepo(conn))
	reqCtx := context.WithValue(ctx, middleware.CtxUserID, user.ID)
	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/user/settings", strings.NewReader(body)).WithContext(reqCtx)
		rr := httptest.NewRecorder()
		h.UpdateSettings(rr, req)
		return rr
	}
	if rr := put(`{"theme":"dark"}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("PUT incompleto: %d %s", rr.Code, rr.Body.String())
	}
	full := `{"theme":"dark","color_scheme":"oled","language":"en","font_family":"Inter","font_size":0,"line_spacing":1.6,"layout":"split"}`
	if rr := put(full); rr.Code != http.StatusBadRequest {
		t.Fatalf("PUT font_size zero: %d %s", rr.Code, rr.Body.String())
	}
	full = strings.Replace(full, `"font_size":0`, `"font_size":16`, 1)
	full = strings.Replace(full, `"line_spacing":1.6`, `"line_spacing":0`, 1)
	if rr := put(full); rr.Code != http.StatusBadRequest {
		t.Fatalf("PUT line_spacing zero: %d %s", rr.Code, rr.Body.String())
	}
	full = strings.Replace(full, `"line_spacing":0`, `"line_spacing":1.6`, 1)
	if rr := put(full); rr.Code != http.StatusOK {
		t.Fatalf("PUT completo: %d %s", rr.Code, rr.Body.String())
	}

	// Riga legacy corrotta scritta direttamente nel DB.
	if _, err := conn.ExecContext(ctx,
		`UPDATE user_settings SET settings_json = ? WHERE user_id = ?`,
		`{"theme":"","color_scheme":"neon","language":"","font_family":"","font_size":0,"line_spacing":0,"layout":"reader"}`,
		user.ID); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/user/settings", nil).WithContext(reqCtx)
	rr := httptest.NewRecorder()
	h.GetSettings(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET legacy: %d %s", rr.Code, rr.Body.String())
	}
	var got models.UserSettings
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := models.DefaultUserSettings()
	if got.Theme != want.Theme || got.ColorScheme != want.ColorScheme || got.Language != want.Language ||
		got.FontFamily != want.FontFamily || got.FontSize != want.FontSize ||
		got.LineSpacing != want.LineSpacing || got.Layout != want.Layout {
		t.Fatalf("GET non normalizzata: %+v atteso %+v", got, want)
	}
}

// Filename: bidi/zero-width rimossi, riservati Windows prefissati, niente
// punto/spazio finale, tetto 200 byte UTF-8-safe con estensione, fallback.
func TestDownloadFilenameHardening(t *testing.T) {
	if got := sanitizeFilename("foto\u202egnp.exe"); strings.ContainsRune(got, '\u202e') {
		t.Fatalf("bidi sopravvissuto: %q", got)
	}
	if got := sanitizeFilename("a\u200bb\ufeffc\u2066d"); got != "abcd" {
		t.Fatalf("zero-width sopravvissuti: %q", got)
	}
	for in, want := range map[string]string{
		"CON": "_CON", "nul.txt": "_nul.txt", "Com1": "_Com1", "LPT9.md": "_LPT9.md",
		"console": "console", "COM10": "COM10",
		"nome...": "nome", "nome. . ": "nome",
	} {
		if got := sanitizeFilename(in); got != want {
			t.Fatalf("sanitizeFilename(%q) = %q, atteso %q", in, got, want)
		}
	}
	long := strings.Repeat("à", 300) + ".pdf"
	got := sanitizeFilename(long)
	if len(got) > 200 || !utf8.ValidString(got) || !strings.HasSuffix(got, ".pdf") {
		t.Fatalf("tetto allegato: %d byte valid=%v %q", len(got), utf8.ValidString(got), got)
	}
	md := markdownContentDisposition(strings.Repeat("é", 300))
	if !strings.Contains(md, ".md\"") {
		t.Fatalf("estensione .md persa: %q", md)
	}
	// filename legacy tra virgolette entro il tetto.
	legacy := md[strings.Index(md, `filename="`)+len(`filename="`):]
	legacy = legacy[:strings.Index(legacy, `"`)]
	if len(legacy) > 200 || !utf8.ValidString(legacy) {
		t.Fatalf("filename nota oltre tetto: %d byte", len(legacy))
	}
	if got := attachmentContentDisposition(""); !strings.Contains(got, `filename="blob"`) {
		t.Fatalf("fallback allegato: %q", got)
	}
	if got := attachmentContentDisposition("\u202e\u200b"); !strings.Contains(got, `filename="blob"`) {
		t.Fatalf("fallback allegato dopo pulizia: %q", got)
	}
	if got := markdownContentDisposition("CON"); !strings.Contains(got, `filename="_CON.md"`) {
		t.Fatalf("nota riservata: %q", got)
	}
}
