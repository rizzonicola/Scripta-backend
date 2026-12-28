package main

// Test P0 aggiunti durante la bonifica del 2026-12-28: coprono via HTTP i
// percorsi critici che prima erano verificati solo a livello di repo/handler
// o per un singolo caso sequenziale (refresh concorrente, admin create/quota,
// full-resync con dati, settings, download markdown, indistinguibilità login).
// Il comportamento asserito è il contratto attuale/documentato.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"notes-server/internal/auth"
	"notes-server/internal/db"
)

// p0AdminPost è come testEnv.doAdmin ma restituisce anche l'header Location,
// così i test possono verificare il codice flash del redirect.
func p0AdminPost(t *testing.T, e *testEnv, cookie *http.Cookie, path string, form url.Values) (int, string, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.AddCookie(cookie)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Location"), body
}

func p0AssertFlash(t *testing.T, code int, location, wantFlash string) {
	t.Helper()
	if code != http.StatusSeeOther {
		t.Fatalf("status = %d, atteso 303 (Location %q)", code, location)
	}
	u, err := url.Parse(location)
	if err != nil {
		t.Fatalf("Location non valida %q: %v", location, err)
	}
	if got := u.Query().Get("f"); got != wantFlash {
		t.Fatalf("flash = %q, atteso %q (Location %q)", got, wantFlash, location)
	}
}

// p0Raw invia un body grezzo (per i casi oltre limite, dove e.do con
// json.Marshal di una map non basta a controllare i byte esatti).
func p0Raw(t *testing.T, e *testEnv, method, path, token, raw string) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+path, strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body, resp.Header
}

// p0SecondUser crea un secondo account con la stessa password di prova e ne
// restituisce l'access token (login reale via HTTP).
func p0SecondUser(t *testing.T, e *testEnv, username string) string {
	t.Helper()
	hash, err := auth.HashPassword("password-di-prova")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.users.Create(context.Background(), username, hash); err != nil {
		t.Fatalf("creazione %q: %v", username, err)
	}
	return e.login(username)
}

// 1. Refresh concorrente sullo stesso token: esattamente un vincitore, e il
// riuso da parte del perdente revoca l'intera famiglia (il token nuovo del
// vincitore non deve restare utilizzabile).
func TestBonificaP0ConcurrentRefreshSingleWinnerAndFamilyRevoked(t *testing.T) {
	e := newEnv(t)
	_, refresh := e.loginTokens("mario")

	type result struct {
		code int
		body []byte
		err  error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			payload, _ := json.Marshal(map[string]string{"refresh_token": refresh})
			req, err := http.NewRequest(http.MethodPost, e.srv.URL+"/api/v1/auth/refresh", bytes.NewReader(payload))
			if err != nil {
				results <- result{err: err}
				return
			}
			req.Header.Set("Content-Type", "application/json")
			<-start // barriera: entrambe le richieste partono insieme
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				results <- result{err: err}
				return
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			results <- result{code: resp.StatusCode, body: body}
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	var winnerRefresh string
	wins, losses := 0, 0
	for r := range results {
		if r.err != nil {
			t.Fatalf("richiesta refresh concorrente: %v", r.err)
		}
		switch r.code {
		case http.StatusOK:
			wins++
			var parsed struct {
				RefreshToken string `json:"refresh_token"`
			}
			if err := json.Unmarshal(r.body, &parsed); err != nil || parsed.RefreshToken == "" || parsed.RefreshToken == refresh {
				t.Fatalf("risposta del vincitore senza nuovo refresh token: %s (err %v)", r.body, err)
			}
			winnerRefresh = parsed.RefreshToken
		case http.StatusUnauthorized:
			losses++
			if !strings.Contains(string(r.body), `"code":"invalid_grant"`) {
				t.Fatalf("perdente senza invalid_grant: %d %s", r.code, r.body)
			}
		default:
			t.Fatalf("status inatteso nel refresh concorrente: %d %s", r.code, r.body)
		}
	}
	if wins != 1 || losses != 1 {
		t.Fatalf("refresh concorrente: %d vincitori, %d perdenti; attesi 1/1", wins, losses)
	}

	// Il tentativo del perdente è un riuso: la famiglia va revocata per
	// intero, quindi anche il token appena emesso al vincitore è morto.
	code, body, _ := e.do(http.MethodPost, "/api/v1/auth/refresh", "",
		map[string]string{"refresh_token": winnerRefresh}, nil)
	if code != http.StatusUnauthorized || !strings.Contains(string(body), `"code":"invalid_grant"`) {
		t.Fatalf("token del vincitore ancora utilizzabile dopo il riuso concorrente: %d %s", code, body)
	}
}

// 2a. Creazione utente da admin via HTTP: valido, duplicato, username
// invalido, password corta. In ogni caso di errore nessun account deve
// essere creato.
func TestBonificaP0AdminCreateUserHTTP(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	cookie := e.adminCookie()

	// Valido.
	code, loc, _ := p0AdminPost(t, e, cookie, "/admin/users/create",
		url.Values{"username": {"luigi"}, "password": {"password-lunga-di-luigi"}})
	p0AssertFlash(t, code, loc, "user_created")
	created, err := e.users.GetByUsername(ctx, "luigi")
	if err != nil || created == nil {
		t.Fatalf("utente creato non trovato: %+v, %v", created, err)
	}
	// E può davvero fare login con la password impostata.
	code, body, _ := e.do(http.MethodPost, "/api/v1/auth/login", "",
		map[string]string{"username": "luigi", "password": "password-lunga-di-luigi"}, nil)
	if code != http.StatusOK {
		t.Fatalf("login del nuovo utente: %d %s", code, body)
	}

	// Duplicato (sia del nuovo sia dell'utente preesistente).
	for _, dup := range []string{"luigi", "mario"} {
		code, loc, _ = p0AdminPost(t, e, cookie, "/admin/users/create",
			url.Values{"username": {dup}, "password": {"altra-password-lunga"}})
		p0AssertFlash(t, code, loc, "user_exists")
	}

	// Username invalido: caratteri non ammessi e troppo corto.
	for _, bad := range []string{"nome con spazi!", "ab", "con/slash"} {
		code, loc, _ = p0AdminPost(t, e, cookie, "/admin/users/create",
			url.Values{"username": {bad}, "password": {"password-lunga-valida"}})
		p0AssertFlash(t, code, loc, "username_invalid")
		if u, err := e.users.GetByUsername(ctx, bad); err != nil || u != nil {
			t.Fatalf("username invalido %q comunque creato: %+v, %v", bad, u, err)
		}
	}

	// Password corta: rifiutata e account non creato.
	code, loc, _ = p0AdminPost(t, e, cookie, "/admin/users/create",
		url.Values{"username": {"wario"}, "password": {"corta"}})
	p0AssertFlash(t, code, loc, "password_short")
	if u, err := e.users.GetByUsername(ctx, "wario"); err != nil || u != nil {
		t.Fatalf("utente con password corta comunque creato: %+v, %v", u, err)
	}
}

// 2b. Quota di storage da admin via HTTP: 0 = illimitata, virgola decimale,
// valori invalidi che non devono toccare la quota persistita, tetto anti
// overflow e quota positiva minuscola che non deve diventare 0 (illimitata).
func TestBonificaP0AdminStorageQuotaHTTP(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	cookie := e.adminCookie()
	mario, err := e.users.GetByUsername(ctx, "mario")
	if err != nil || mario == nil {
		t.Fatalf("mario: %+v, %v", mario, err)
	}

	persisted := func() int64 {
		t.Helper()
		u, err := e.users.GetByID(ctx, mario.ID)
		if err != nil || u == nil {
			t.Fatalf("rilettura utente: %+v, %v", u, err)
		}
		return u.StorageQuotaBytes
	}
	setQuota := func(raw string) (int, string) {
		t.Helper()
		code, loc, _ := p0AdminPost(t, e, cookie, "/admin/users/storage-quota",
			url.Values{"user_id": {mario.ID}, "quota_mb": {raw}})
		return code, loc
	}

	// Valore positivo di partenza (sentinella per i casi invalidi).
	code, loc := setQuota("2")
	p0AssertFlash(t, code, loc, "user_quota_updated")
	if got := persisted(); got != 2*1024*1024 {
		t.Fatalf("quota 2 MB persistita = %d byte, attesi %d", got, 2*1024*1024)
	}

	// Virgola decimale italiana: 0,5 MB = 512 KiB.
	code, loc = setQuota("0,5")
	p0AssertFlash(t, code, loc, "user_quota_updated")
	if got := persisted(); got != 512*1024 {
		t.Fatalf("quota 0,5 MB persistita = %d byte, attesi %d", got, 512*1024)
	}

	// Invalidi: flash di errore e quota precedente intatta.
	for _, bad := range []string{"-1", "NaN", "+Inf", "abc", ""} {
		code, loc = setQuota(bad)
		p0AssertFlash(t, code, loc, "user_quota_invalid")
		if got := persisted(); got != 512*1024 {
			t.Fatalf("quota %q invalida ha modificato il valore persistito: %d", bad, got)
		}
	}

	// Enorme (1e20 MB): cappata al massimo rappresentabile, mai overflow
	// negativo né zero.
	code, loc = setQuota("1e20")
	p0AssertFlash(t, code, loc, "user_quota_updated")
	if got := persisted(); got != math.MaxInt64 {
		t.Fatalf("quota 1e20 MB persistita = %d, atteso il tetto MaxInt64", got)
	}

	// Positiva minuscola (< 1 byte dopo la conversione): deve restare una
	// quota finita (1 byte), non diventare 0 = illimitata.
	code, loc = setQuota("0.0000001")
	p0AssertFlash(t, code, loc, "user_quota_updated")
	if got := persisted(); got != 1 {
		t.Fatalf("quota positiva minuscola persistita = %d, atteso 1 (mai 0=illimitata)", got)
	}

	// Zero esplicito: illimitata.
	code, loc = setQuota("0")
	p0AssertFlash(t, code, loc, "user_quota_updated")
	if got := persisted(); got != 0 {
		t.Fatalf("quota 0 persistita = %d, atteso 0 (illimitata)", got)
	}
}

// 3. Full-resync con dati reali nel DB: cursore negativo, futuro, più
// vecchio della retention e a cavallo del confine. In full-resync arrivano
// solo le righe attive; appena dentro la retention arrivano anche i
// tombstone. Gli allegati seguono l'opt-in in entrambi i casi.
func TestBonificaP0FullResyncWithData(t *testing.T) {
	ae := newAttachmentsEnv(t)
	e := ae.testEnv
	ctx := context.Background()
	mario, err := e.users.GetByUsername(ctx, "mario")
	if err != nil || mario == nil {
		t.Fatalf("mario: %+v, %v", mario, err)
	}
	tok := e.login("mario")

	// Seed diretto: synced_at recente (2 ore fa) così ogni pull con cursore
	// dentro la retention le include, tombstone compresi.
	seededAt := time.Now().Add(-2 * time.Hour).UnixMilli()
	stmts := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO folders(id, user_id, name, parent_id, updated_at, synced_at, deleted_at)
		  VALUES('f-active', ?, 'Attiva', NULL, ?, ?, NULL)`, []any{mario.ID, seededAt, seededAt}},
		{`INSERT INTO folders(id, user_id, name, parent_id, updated_at, synced_at, deleted_at)
		  VALUES('f-tomb', ?, 'Cancellata', NULL, ?, ?, ?)`, []any{mario.ID, seededAt, seededAt, seededAt}},
		{`INSERT INTO notes(id, user_id, title, content, folder_id, created_at, updated_at, synced_at, deleted_at)
		  VALUES('n-active', ?, 'Attiva', 'contenuto', 'f-active', ?, ?, ?, NULL)`, []any{mario.ID, seededAt, seededAt, seededAt}},
		{`INSERT INTO notes(id, user_id, title, content, folder_id, created_at, updated_at, synced_at, deleted_at)
		  VALUES('n-tomb', ?, '', '', NULL, ?, ?, ?, ?)`, []any{mario.ID, seededAt, seededAt, seededAt, seededAt}},
		{`INSERT INTO attachments(id, user_id, name, folder_id, kind, mime, size_bytes, sha256, created_at, updated_at, synced_at, deleted_at)
		  VALUES('a-active', ?, 'doc.pdf', 'f-active', 'pdf', 'application/pdf', 12, ?, ?, ?, ?, NULL)`,
			[]any{mario.ID, strings.Repeat("a", 64), seededAt, seededAt, seededAt}},
		{`INSERT INTO attachments(id, user_id, name, folder_id, kind, mime, size_bytes, sha256, created_at, updated_at, synced_at, deleted_at)
		  VALUES('a-tomb', ?, '', NULL, 'pdf', 'application/pdf', 12, ?, ?, ?, ?, ?)`,
			[]any{mario.ID, strings.Repeat("b", 64), seededAt, seededAt, seededAt, seededAt}},
	}
	for _, s := range stmts {
		if _, err := e.sqlDB.ExecContext(ctx, s.query, s.args...); err != nil {
			t.Fatalf("seed: %v\n%s", err, s.query)
		}
	}

	type entity struct {
		ID        string `json:"id"`
		DeletedAt *int64 `json:"deleted_at"`
	}
	type syncOut struct {
		FullResync  bool      `json:"full_resync"`
		Folders     []entity  `json:"folders"`
		Notes       []entity  `json:"notes"`
		Attachments *[]entity `json:"attachments"`
	}
	ids := func(list []entity) []string {
		out := make([]string, 0, len(list))
		for _, it := range list {
			out = append(out, it.ID)
		}
		sort.Strings(out)
		return out
	}
	syncWith := func(cursor int64, optIn bool) syncOut {
		t.Helper()
		payload := map[string]any{
			"last_synced_at": cursor,
			"folders":        []any{},
			"notes":          []any{},
		}
		if optIn {
			payload["attachments"] = []any{}
		}
		code, body, _ := e.do(http.MethodPost, "/api/v1/sync", tok, payload, nil)
		if code != http.StatusOK {
			t.Fatalf("sync cursore=%d optIn=%v: %d %s", cursor, optIn, code, body)
		}
		var out syncOut
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("sync cursore=%d: JSON non valido: %v (%s)", cursor, err, body)
		}
		return out
	}
	assertSets := func(name string, out syncOut, wantFolders, wantNotes, wantAttachments []string) {
		t.Helper()
		if got := ids(out.Folders); strings.Join(got, ",") != strings.Join(wantFolders, ",") {
			t.Fatalf("%s: cartelle %v, attese %v", name, got, wantFolders)
		}
		if got := ids(out.Notes); strings.Join(got, ",") != strings.Join(wantNotes, ",") {
			t.Fatalf("%s: note %v, attese %v", name, got, wantNotes)
		}
		if wantAttachments == nil {
			if out.Attachments != nil {
				t.Fatalf("%s: chiave attachments presente senza opt-in: %+v", name, *out.Attachments)
			}
			return
		}
		if out.Attachments == nil {
			t.Fatalf("%s: chiave attachments assente con opt-in", name)
		}
		if got := ids(*out.Attachments); strings.Join(got, ",") != strings.Join(wantAttachments, ",") {
			t.Fatalf("%s: allegati %v, attesi %v", name, got, wantAttachments)
		}
	}

	now := time.Now().UnixMilli()
	retention := db.TombstoneRetention.Milliseconds()
	activeFolders := []string{"f-active"}
	activeNotes := []string{"n-active"}
	activeAttachments := []string{"a-active"}

	// Cursori che impongono il full-resync: negativo, futuro, oltre retention.
	fullCursors := map[string]int64{
		"negativo":           -1,
		"futuro":             now + time.Hour.Milliseconds(),
		"oltre la retention": now - retention - time.Hour.Milliseconds(),
	}
	for name, cursor := range fullCursors {
		out := syncWith(cursor, true)
		if !out.FullResync {
			t.Fatalf("cursore %s (%d): full_resync=false, atteso true", name, cursor)
		}
		assertSets("full-resync "+name, out, activeFolders, activeNotes, activeAttachments)
		// In full-resync nessun tombstone deve viaggiare.
		for _, list := range [][]entity{out.Folders, out.Notes, *out.Attachments} {
			for _, it := range list {
				if it.DeletedAt != nil {
					t.Fatalf("full-resync %s: tombstone %s consegnato", name, it.ID)
				}
			}
		}
	}

	// Full-resync senza opt-in: niente chiave attachments, resto identico.
	out := syncWith(-5, false)
	if !out.FullResync {
		t.Fatal("full-resync senza opt-in: full_resync=false")
	}
	assertSets("full-resync senza opt-in", out, activeFolders, activeNotes, nil)

	// Appena dentro il confine della retention (il confronto esatto
	// since == now-retention non è testabile in modo stabile perché lo
	// stamp del server avanza durante la richiesta: si verifica a cavallo
	// del confine, ±1 ora): pull incrementale, tombstone inclusi.
	out = syncWith(now-retention+time.Hour.Milliseconds(), true)
	if out.FullResync {
		t.Fatal("cursore appena dentro la retention: full_resync=true, atteso false")
	}
	assertSets("incrementale al confine", out,
		[]string{"f-active", "f-tomb"}, []string{"n-active", "n-tomb"}, []string{"a-active", "a-tomb"})
	tombSeen := map[string]bool{}
	for _, list := range [][]entity{out.Folders, out.Notes, *out.Attachments} {
		for _, it := range list {
			if strings.HasSuffix(it.ID, "-tomb") {
				if it.DeletedAt == nil {
					t.Fatalf("incrementale: %s senza deleted_at", it.ID)
				}
				tombSeen[it.ID] = true
			}
		}
	}
	if len(tombSeen) != 3 {
		t.Fatalf("incrementale: tombstone visti %v, attesi f/n/a-tomb", tombSeen)
	}
}

// 4. Settings via HTTP: round-trip PUT+GET, isolamento tra utenti, PUT
// invalida che non persiste e body oltre il limite (413).
func TestBonificaP0SettingsHTTP(t *testing.T) {
	e := newEnv(t)
	marioTok := e.login("mario")
	luigiTok := p0SecondUser(t, e, "luigi")

	type settings struct {
		Theme       string  `json:"theme"`
		ColorScheme string  `json:"color_scheme"`
		Language    string  `json:"language"`
		FontFamily  string  `json:"font_family"`
		FontSize    int     `json:"font_size"`
		LineSpacing float64 `json:"line_spacing"`
		Layout      string  `json:"layout"`
		UpdatedAt   int64   `json:"updated_at"`
	}
	get := func(tok string) settings {
		t.Helper()
		code, body, _ := e.do(http.MethodGet, "/api/v1/user/settings", tok, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("GET settings: %d %s", code, body)
		}
		var s settings
		if err := json.Unmarshal(body, &s); err != nil {
			t.Fatalf("GET settings JSON: %v (%s)", err, body)
		}
		return s
	}

	marioSettings := map[string]any{
		"theme": "dark", "color_scheme": "nord", "language": "en",
		"font_family": "JetBrains Mono", "font_size": 20, "line_spacing": 1.8,
		"layout": "grid",
	}
	code, body, _ := e.do(http.MethodPut, "/api/v1/user/settings", marioTok, marioSettings, nil)
	if code != http.StatusOK {
		t.Fatalf("PUT settings mario: %d %s", code, body)
	}
	var putResp settings
	if err := json.Unmarshal(body, &putResp); err != nil {
		t.Fatal(err)
	}
	got := get(marioTok)
	if got != putResp {
		t.Fatalf("round-trip settings: GET %+v != PUT %+v", got, putResp)
	}
	if got.Theme != "dark" || got.ColorScheme != "nord" || got.Language != "en" ||
		got.FontFamily != "JetBrains Mono" || got.FontSize != 20 ||
		got.LineSpacing != 1.8 || got.Layout != "grid" || got.UpdatedAt <= 0 {
		t.Fatalf("settings persistite inattese: %+v", got)
	}

	// Isolamento: luigi vede i default, non le impostazioni di mario; e la
	// sua PUT non tocca quelle di mario.
	luigiGot := get(luigiTok)
	if luigiGot.Theme == "dark" && luigiGot.Layout == "grid" {
		t.Fatalf("luigi vede le settings di mario: %+v", luigiGot)
	}
	luigiSettings := map[string]any{
		"theme": "light", "color_scheme": "clean_light", "language": "fr",
		"font_family": "Inter", "font_size": 14, "line_spacing": 1.2,
		"layout": "single_pane",
	}
	if code, body, _ := e.do(http.MethodPut, "/api/v1/user/settings", luigiTok, luigiSettings, nil); code != http.StatusOK {
		t.Fatalf("PUT settings luigi: %d %s", code, body)
	}
	if after := get(marioTok); after != got {
		t.Fatalf("la PUT di luigi ha modificato le settings di mario: %+v -> %+v", got, after)
	}
	if lg := get(luigiTok); lg.Theme != "light" || lg.Layout != "single_pane" {
		t.Fatalf("settings di luigi non persistite: %+v", lg)
	}

	// PUT invalida (enum sconosciuto, font_size fuori range): 400 e nulla
	// viene persistito.
	for name, bad := range map[string]map[string]any{
		"theme sconosciuto": {"theme": "neon", "color_scheme": "nord", "language": "en",
			"font_family": "Inter", "font_size": 16, "line_spacing": 1.6, "layout": "split"},
		"font_size enorme": {"theme": "dark", "color_scheme": "nord", "language": "en",
			"font_family": "Inter", "font_size": 100, "line_spacing": 1.6, "layout": "split"},
	} {
		code, body, _ := e.do(http.MethodPut, "/api/v1/user/settings", marioTok, bad, nil)
		if code != http.StatusBadRequest {
			t.Fatalf("PUT invalida (%s): %d %s, atteso 400", name, code, body)
		}
		if after := get(marioTok); after != got {
			t.Fatalf("PUT invalida (%s) ha persistito qualcosa: %+v -> %+v", name, got, after)
		}
	}

	// Body oltre il limite di 16 KiB: 413 e nulla viene persistito.
	huge := `{"theme":"light","padding":"` + strings.Repeat("x", 17<<10) + `"}`
	code, body, _ = p0Raw(t, e, http.MethodPut, "/api/v1/user/settings", marioTok, huge)
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("PUT oltre limite: %d %s, atteso 413", code, body)
	}
	if after := get(marioTok); after != got {
		t.Fatalf("PUT oltre limite ha persistito qualcosa: %+v -> %+v", got, after)
	}
}

// 5. Download markdown via HTTP: nota propria, altrui, tombstone e
// inesistente. Gli ultimi tre casi devono essere indistinguibili (404 con
// lo stesso body), senza header di download.
func TestBonificaP0DownloadMarkdownHTTP(t *testing.T) {
	e := newEnv(t)
	marioTok := e.login("mario")
	luigiTok := p0SecondUser(t, e, "luigi")
	now := time.Now().UnixMilli()

	own := note("n-own", "Titolo / Prova", now, nil)
	own["content"] = "# Ciao\n\nContenuto *markdown* di mario.\n"
	tomb := note("n-tomb", "Da cancellare", now, nil)
	if code, _, body := e.sync(marioTok, 0, nil, []map[string]any{own, tomb}); code != http.StatusOK {
		t.Fatalf("seed note mario: %d %s", code, body)
	}
	// Tombstone della seconda nota (versione più recente con deleted_at).
	tombDeleted := note("n-tomb", "Da cancellare", now+1000, nil)
	tombDeleted["deleted_at"] = now + 1000
	if code, _, body := e.sync(marioTok, 0, nil, []map[string]any{tombDeleted}); code != http.StatusOK {
		t.Fatalf("tombstone nota: %d %s", code, body)
	}
	other := note("n-other", "Nota di luigi", now, nil)
	other["content"] = "segreto di luigi"
	if code, _, body := e.sync(luigiTok, 0, nil, []map[string]any{other}); code != http.StatusOK {
		t.Fatalf("seed nota luigi: %d %s", code, body)
	}

	// Propria: 200, body esatto, header markdown con filename sanitizzato.
	code, body, hdr := e.do(http.MethodGet, "/api/v1/notes/download?id=n-own", marioTok, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("download nota propria: %d %s", code, body)
	}
	if string(body) != "# Ciao\n\nContenuto *markdown* di mario.\n" {
		t.Fatalf("body download inatteso: %q", body)
	}
	if ct := hdr.Get("Content-Type"); ct != "text/markdown; charset=utf-8" {
		t.Fatalf("Content-Type download = %q", ct)
	}
	if cd := hdr.Get("Content-Disposition"); !strings.Contains(cd, `filename="Titolo - Prova.md"`) ||
		!strings.Contains(cd, "filename*=UTF-8''") {
		t.Fatalf("Content-Disposition inatteso: %q", cd)
	}

	// Altrui / tombstone / inesistente: stesso 404, stesso body, nessun
	// header di download e nessun contenuto trapelato.
	var notFoundBody []byte
	for name, id := range map[string]string{
		"altrui":      "n-other",
		"tombstone":   "n-tomb",
		"inesistente": "n-mai-esistita",
	} {
		code, body, hdr := e.do(http.MethodGet, "/api/v1/notes/download?id="+id, marioTok, nil, nil)
		if code != http.StatusNotFound {
			t.Fatalf("download %s (%s): %d %s, atteso 404", name, id, code, body)
		}
		if strings.Contains(string(body), "segreto") || strings.Contains(string(body), "markdown") {
			t.Fatalf("download %s ha trapelato contenuto: %s", name, body)
		}
		if cd := hdr.Get("Content-Disposition"); cd != "" {
			t.Fatalf("download %s con Content-Disposition: %q", name, cd)
		}
		if notFoundBody == nil {
			notFoundBody = body
		} else if !bytes.Equal(body, notFoundBody) {
			t.Fatalf("body 404 distinguibile per %s: %s vs %s", name, body, notFoundBody)
		}
	}

	// Senza id: 400.
	if code, body, _ := e.do(http.MethodGet, "/api/v1/notes/download", marioTok, nil, nil); code != http.StatusBadRequest {
		t.Fatalf("download senza id: %d %s, atteso 400", code, body)
	}
}

// 6. Indistinguibilità del login fallito: utente inesistente, password
// errata e account bloccato con password errata devono dare stesso status,
// stesso body e stesso codice (niente user enumeration / leak del blocco).
func TestBonificaP0LoginFailureIndistinguishable(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	attempt := func(username, password string) (int, []byte) {
		t.Helper()
		code, body, _ := e.do(http.MethodPost, "/api/v1/auth/login", "",
			map[string]string{"username": username, "password": password}, nil)
		return code, body
	}

	codeUnknown, bodyUnknown := attempt("fantasma", "password-sbagliata")
	codeWrong, bodyWrong := attempt("mario", "password-sbagliata")

	mario, err := e.users.GetByUsername(ctx, "mario")
	if err != nil || mario == nil {
		t.Fatalf("mario: %+v, %v", mario, err)
	}
	if err := e.users.SetBlocked(ctx, mario.ID, true); err != nil {
		t.Fatal(err)
	}
	codeBlockedWrong, bodyBlockedWrong := attempt("mario", "password-sbagliata")

	for name, pair := range map[string]struct {
		code int
		body []byte
	}{
		"inesistente":     {codeUnknown, bodyUnknown},
		"password errata": {codeWrong, bodyWrong},
		"bloccato+errata": {codeBlockedWrong, bodyBlockedWrong},
	} {
		if pair.code != http.StatusUnauthorized {
			t.Fatalf("login %s: status %d, atteso 401 (%s)", name, pair.code, pair.body)
		}
		if !strings.Contains(string(pair.body), `"code":"invalid_credentials"`) {
			t.Fatalf("login %s: codice inatteso in %s", name, pair.body)
		}
		if !bytes.Equal(pair.body, bodyUnknown) {
			t.Fatalf("login %s distinguibile: body %s vs %s", name, pair.body, bodyUnknown)
		}
	}

	// Controllo: il blocco è davvero attivo (con la password giusta il
	// server risponde 403 account_blocked, come da contratto esistente).
	code, body := attempt("mario", "password-di-prova")
	if code != http.StatusForbidden || !strings.Contains(string(body), `"code":"account_blocked"`) {
		t.Fatalf("login bloccato con password giusta: %d %s, atteso 403 account_blocked", code, body)
	}
}
