package main

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"notes-server/internal/auth"
	"notes-server/internal/blobs"
	"notes-server/internal/db"
	"notes-server/internal/handlers"
	"notes-server/internal/httpx"
	"notes-server/internal/middleware"
	"notes-server/internal/models"
)

//go:embed web/templates/*.html
var templatesFS embed.FS

// serverVersion è riportata da /healthz (e verificata dai test).
const serverVersion = "2.2.0"

// methodNotAllowed risponde 405 in JSON (con header Allow) per le rotte il
// cui controllo del metodo vive in main.go: i pattern con metodo del mux
// (Go 1.22+) risponderebbero da soli con un 405 text/plain.
func methodNotAllowed(allow string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", allow)
		httpx.WriteError(w, http.StatusMethodNotAllowed, "metodo non consentito")
	}
}

// notFoundJSON è il catch-all: una rotta sconosciuta risponde 404 JSON con
// codice stabile, non il text/plain di default del mux.
func notFoundJSON(w http.ResponseWriter, r *http.Request) {
	httpx.WriteErrorCode(w, http.StatusNotFound, "not found", "not_found")
}

// chain compone più middleware in ordine di applicazione (il primo elencato
// è il più esterno, eseguito per primo).
func chain(mws ...func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(h http.Handler) http.Handler {
		for i := len(mws) - 1; i >= 0; i-- {
			h = mws[i](h)
		}
		return h
	}
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// ---------------------------------------------------------------------------
// Configurazione
// ---------------------------------------------------------------------------

type config struct {
	DBPath          string
	JWTSecret       string
	AdminUser       string
	AdminPass       string
	Host            string
	Port            string
	JWTTTL          time.Duration
	RefreshTTL      time.Duration
	AdminSessionTTL time.Duration
	TrustedProxies  []string
	// TrustedClientIPHeader è l'unico header di inoltro creduto quando la
	// connessione arriva da un proxy in TrustedProxies. Vuoto = nessuno.
	TrustedClientIPHeader string
	SyncMaxBody           int64
	SyncMemoryBudget      int64
	AccountCacheTTL       time.Duration

	TursoURL      string
	TursoToken    string
	TursoInterval time.Duration

	// AttachmentsEnabled resta false nelle config costruite a mano nei test: zero-value = allegati spenti.
	AttachmentsEnabled   bool
	BlobDir              string
	AttachmentMaxBytes   int64
	AttachmentChunkBytes int64
}

// Segreti di esempio/placeholder che NON devono mai essere accettati.
// Include gli esempi comparsi in passato nel README/quick-start: un valore
// pubblicato nella documentazione è un valore noto a chiunque.
var insecureValues = []string{
	"admin", "password", "changeme", "change-me", "cambiami", "secret",
	"change-me-in-production-please",
	"a-long-unique-admin-password", "a-long-unique-password",
	"long-unique-admin-password", "unique-admin-password",
	"a-long-admin-password", "long-admin-password",
	"a-unique-admin-password", "your-admin-password",
	"your-long-unique-admin-password",
}

func looksInsecure(v string) bool {
	l := strings.ToLower(strings.TrimSpace(v))
	// Anche con suffisso numerico (password1234, changeme1234,
	// admin12345678, password-1234): aggiungere cifre a un placeholder non
	// lo rende un segreto.
	stripped := strings.TrimRight(strings.TrimRight(l, "0123456789"), "-_")
	for _, candidate := range []string{l, stripped} {
		for _, bad := range insecureValues {
			if candidate == bad || strings.HasPrefix(candidate, bad+"-") || strings.HasPrefix(candidate, bad+"_") {
				return true
			}
		}
	}
	return false
}

// distinctRunes conta i caratteri distinti: un segreto lungo ma composto da
// un solo carattere ripetuto (o pochissimi) ha entropia quasi nulla.
func distinctRunes(v string) int {
	seen := make(map[rune]struct{})
	for _, r := range strings.TrimSpace(v) {
		seen[r] = struct{}{}
	}
	return len(seen)
}

// validHost accetta un IP (v4 o v6 senza parentesi) o un hostname, senza
// porta: HOST=127.0.0.1:8080 è un errore di configurazione, non un bind.
func validHost(host string) bool {
	if host == "" || len(host) > 253 || strings.ContainsAny(host, " \t/\\") {
		return false
	}
	if net.ParseIP(host) != nil {
		return true
	}
	if strings.Contains(host, ":") {
		return false // porta (o IPv6 con parentesi): non ammessa in HOST
	}
	for _, label := range strings.Split(strings.TrimSuffix(host, "."), ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
				return false
			}
		}
	}
	return true
}

// trustedProxiesWildcard segnala un TRUSTED_PROXIES che fiderebbe qualunque
// peer (0.0.0.0/0 o ::/0): l'header IP creduto diventerebbe falsificabile da
// chiunque raggiunga il server.
func trustedProxiesWildcard(proxies []string) bool {
	for _, raw := range proxies {
		if p, err := netip.ParsePrefix(strings.TrimSpace(raw)); err == nil && p.Bits() == 0 {
			return true
		}
	}
	return false
}

const (
	minJWTSecretLen                   = 32
	minAdminPassLen                   = 12
	minJWTSecretDistinct              = 8
	minAdminPassDistinct              = 6
	maxRefreshTTL                     = 8760 * time.Hour // 1 anno
	maxAdminSessionTTL                = 168 * time.Hour  // 7 giorni
	defaultHost                       = "127.0.0.1"
	defaultAttachmentMaxBytes   int64 = 100 << 20
	maxAttachmentMaxBytes       int64 = 2 << 30
	defaultAttachmentChunkBytes int64 = 4 << 20
	minAttachmentChunkBytes     int64 = 256 << 10
	maxAttachmentChunkBytes     int64 = 16 << 20
)

// loadConfig legge e VALIDA la configurazione. Non esiste più alcun valore
// di default per i segreti: JWT_SECRET e ADMIN_PASS sono obbligatori e un
// valore mancante, di esempio o troppo corto blocca l'avvio con un errore
// esplicito (prima il server partiva con JWT_SECRET pubblico e ADMIN_PASS=
// admin, permettendo a chiunque di forgiare token o entrare nella dashboard).
func loadConfig() (config, error) {
	c := config{
		DBPath:               getEnv("DB_PATH", "data/app.db"),
		JWTSecret:            os.Getenv("JWT_SECRET"),
		AdminUser:            os.Getenv("ADMIN_USER"),
		AdminPass:            os.Getenv("ADMIN_PASS"),
		Host:                 getEnv("HOST", defaultHost),
		Port:                 getEnv("PORT", "8080"),
		JWTTTL:               1 * time.Hour,
		RefreshTTL:           90 * 24 * time.Hour,
		AdminSessionTTL:      8 * time.Hour,
		TrustedProxies:       middleware.ParseTrustedProxies(os.Getenv("TRUSTED_PROXIES")),
		TursoURL:             os.Getenv("TURSO_SYNC_URL"),
		TursoToken:           os.Getenv("TURSO_AUTH_TOKEN"),
		AttachmentsEnabled:   true,
		BlobDir:              filepath.Join(filepath.Dir(getEnv("DB_PATH", "data/app.db")), "blobs"),
		AttachmentMaxBytes:   defaultAttachmentMaxBytes,
		AttachmentChunkBytes: defaultAttachmentChunkBytes,
		SyncMemoryBudget:     handlers.DefaultSyncMemoryBudgetBytes,
		AccountCacheTTL:      db.DefaultAccountCacheTTL,
	}

	// Header di inoltro: scelta esplicita, con default sicuro. Con
	// TRUSTED_PROXIES impostato ma nessun header scelto non si crede a
	// Cf-Connecting-IP: un proxy generico (nginx/Caddy stock) lo inoltra dal
	// client e il rate limiter sarebbe aggirabile ruotando l'header.
	// Cloudflare Tunnel, che lo sovrascrive, va abilitato esplicitamente con
	// TRUSTED_CLIENT_IP_HEADER=cf-connecting-ip.
	rawIPHeader := strings.ToLower(strings.TrimSpace(os.Getenv("TRUSTED_CLIENT_IP_HEADER")))
	if rawIPHeader == "" {
		rawIPHeader = "none"
	}
	switch rawIPHeader {
	case "", "none", "cf-connecting-ip", "x-forwarded-for":
		c.TrustedClientIPHeader = rawIPHeader
	default:
		return c, fmt.Errorf("configurazione non valida: TRUSTED_CLIENT_IP_HEADER=%q (usare cf-connecting-ip, x-forwarded-for o none)", rawIPHeader)
	}

	// Fail-closed su TUTTA la configurazione: un valore env presente ma
	// invalido blocca l'avvio con un errore esplicito. Mai fallback
	// silenzioso al default: chi ha impostato un TTL/limite crede che valga,
	// e un refuso non deve trasformarsi in una configurazione diversa.
	var problems []string
	if strings.TrimSpace(c.JWTSecret) == "" {
		problems = append(problems, "JWT_SECRET non impostato")
	} else if looksInsecure(c.JWTSecret) || len(strings.TrimSpace(c.JWTSecret)) < minJWTSecretLen || distinctRunes(c.JWTSecret) < minJWTSecretDistinct {
		problems = append(problems, fmt.Sprintf("JWT_SECRET troppo corto (<%d caratteri), di esempio o con troppi pochi caratteri distinti (<%d)", minJWTSecretLen, minJWTSecretDistinct))
	}
	if c.AdminUser == "" {
		problems = append(problems, "ADMIN_USER non impostato")
	}
	if strings.TrimSpace(c.AdminPass) == "" {
		problems = append(problems, "ADMIN_PASS non impostato")
	} else if looksInsecure(c.AdminPass) || len(strings.TrimSpace(c.AdminPass)) < minAdminPassLen || distinctRunes(c.AdminPass) < minAdminPassDistinct {
		problems = append(problems, fmt.Sprintf("ADMIN_PASS troppo corta (<%d caratteri), di esempio o con troppi pochi caratteri distinti (<%d)", minAdminPassLen, minAdminPassDistinct))
	}
	if strings.TrimSpace(c.JWTSecret) != "" && strings.TrimSpace(c.JWTSecret) == strings.TrimSpace(c.AdminPass) {
		problems = append(problems, "JWT_SECRET e ADMIN_PASS devono essere diversi")
	}
	c.Host = strings.TrimSpace(c.Host)
	if !validHost(c.Host) {
		problems = append(problems, fmt.Sprintf("HOST non valido (%q): usare un IP o un hostname, senza porta", c.Host))
	}

	parseDur := func(key string, dst *time.Duration, allowZero bool) {
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			return
		}
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 || (d == 0 && !allowZero) {
			kind := "positiva"
			if allowZero {
				kind = "non negativa"
			}
			problems = append(problems, fmt.Sprintf("%s non valido (%q): usare una durata Go %s, es. 1h", key, raw, kind))
			return
		}
		*dst = d
	}
	parseDur("JWT_TTL", &c.JWTTTL, false)
	parseDur("REFRESH_TOKEN_TTL", &c.RefreshTTL, false)
	parseDur("ADMIN_SESSION_TTL", &c.AdminSessionTTL, false)
	parseDur("TURSO_SYNC_INTERVAL", &c.TursoInterval, true)
	parseDur("ACCOUNT_CACHE_TTL", &c.AccountCacheTTL, true)

	// Un token non deve poter sopravvivere alla finestra di retention delle
	// revoche per utente: dopo quel periodo la revoca viene potata e un JWT
	// ancora valido tornerebbe accettato (es. dopo un reset password).
	if c.JWTTTL > auth.UserRevocationRetention {
		problems = append(problems, fmt.Sprintf("JWT_TTL (%s) supera la retention delle revoche (%s)", c.JWTTTL, auth.UserRevocationRetention))
	}
	if c.RefreshTTL > maxRefreshTTL {
		problems = append(problems, fmt.Sprintf("REFRESH_TOKEN_TTL (%s) supera il massimo consentito (%s)", c.RefreshTTL, maxRefreshTTL))
	}
	if c.AdminSessionTTL > maxAdminSessionTTL {
		problems = append(problems, fmt.Sprintf("ADMIN_SESSION_TTL (%s) supera il massimo consentito (%s)", c.AdminSessionTTL, maxAdminSessionTTL))
	}

	parsePositiveInt := func(key string, dst *int64) {
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			return
		}
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 {
			problems = append(problems, fmt.Sprintf("%s non valido (%q): usare un intero positivo", key, raw))
			return
		}
		*dst = n
	}
	parsePositiveInt("SYNC_MAX_BODY_BYTES", &c.SyncMaxBody)
	parsePositiveInt("SYNC_MEMORY_BUDGET_BYTES", &c.SyncMemoryBudget)

	switch raw := strings.ToLower(strings.TrimSpace(os.Getenv("ATTACHMENTS_ENABLED"))); raw {
	case "":
	case "1", "true", "yes", "on":
		c.AttachmentsEnabled = true
	case "0", "false", "no", "off":
		c.AttachmentsEnabled = false
	default:
		problems = append(problems, fmt.Sprintf("ATTACHMENTS_ENABLED non valido (%q): usare true o false", raw))
	}
	c.BlobDir = getEnv("BLOB_DIR", filepath.Join(filepath.Dir(c.DBPath), "blobs"))
	if raw := strings.TrimSpace(os.Getenv("ATTACHMENT_MAX_BYTES")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 || n > maxAttachmentMaxBytes {
			problems = append(problems, fmt.Sprintf("ATTACHMENT_MAX_BYTES non valido (%q): usare un intero tra 1 e %d", raw, maxAttachmentMaxBytes))
		} else {
			c.AttachmentMaxBytes = n
		}
	}
	if raw := strings.TrimSpace(os.Getenv("ATTACHMENT_CHUNK_BYTES")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 {
			problems = append(problems, fmt.Sprintf("ATTACHMENT_CHUNK_BYTES non valido (%q): usare un intero positivo", raw))
		} else {
			// Il clamp resta: un chunk fuori intervallo viene ricondotto
			// ai limiti supportati dal protocollo, senza bloccare l'avvio.
			if n < minAttachmentChunkBytes {
				n = minAttachmentChunkBytes
			}
			if n > maxAttachmentChunkBytes {
				n = maxAttachmentChunkBytes
			}
			c.AttachmentChunkBytes = n
		}
	}
	if len(problems) > 0 {
		return c, errors.New("configurazione non valida: " + strings.Join(problems, "; ") +
			". Generare un segreto con: openssl rand -base64 48")
	}
	return c, nil
}

// newHealthHandler risponde a /health e /healthz con le capability effettive del processo.
func newHealthHandler(caps models.Caps) http.HandlerFunc {
	capsJSON, _ := json.Marshal(caps)
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set(models.ProtoHeader, strconv.Itoa(caps.Proto))
		w.WriteHeader(http.StatusOK)
		body := `{"status":"ok","name":"Scripta Notes Server","version":"` + serverVersion + `","architecture":"local-first delta-sync (id-based, last-write-wins, server-stamped cursor)","license":"GPL-3.0","credits":{"database":"github.com/tursodatabase/go-libsql","jwt":"github.com/golang-jwt/jwt/v5","security":"golang.org/x/crypto/bcrypt","uuid":"github.com/google/uuid"},"caps":` + string(capsJSON) + `}` + "\n"
		_, _ = w.Write([]byte(body))
	}
}

// readyHandler verifica una dipendenza critica con timeout limitato. Non
// restituisce dettagli DB/replica al chiamante: liveness resta indipendente.
//
// Il pool ha una sola connessione: se una transazione lunga la occupa, il
// ping scade pur essendo il processo sano. Un timeout con almeno una
// connessione in uso significa "occupato", non "guasto": rispondere 503
// farebbe marcare unhealthy il container e un orchestratore lo riavvierebbe
// a catena (SCR-18). Un errore diverso (DB chiuso, file illeggibile) resta 503.
func readyHandler(sqlDB *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := sqlDB.PingContext(ctx); err != nil {
			if errors.Is(err, context.DeadlineExceeded) && sqlDB.Stats().InUse > 0 {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("{\"status\":\"ready\",\"busy\":true}\n"))
				return
			}
			httpx.WriteError(w, http.StatusServiceUnavailable, "servizio non pronto")
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{\"status\":\"ready\"}\n"))
	}
}

// buildRouter assembla l'intero handler HTTP (rotte + middleware). È separato
// da main() per poter essere esercitato dai test di integrazione (main_test.go)
// con un database temporaneo, esattamente come in produzione.
func newBlobStore(cfg config) *blobs.Store {
	if !cfg.AttachmentsEnabled {
		return nil
	}
	if cfg.TursoURL != "" {
		log.Printf("allegati disattivati: la modalità replica Turso non replica i file su disco")
		return nil
	}
	if cfg.BlobDir == "" {
		log.Printf("allegati disattivati: BLOB_DIR vuota")
		return nil
	}
	store, err := blobs.NewStore(cfg.BlobDir)
	if err != nil {
		log.Printf("allegati disattivati: %v", err)
		return nil
	}
	return store
}

func buildRouter(cfg config, sqlDB *sql.DB, tm *auth.TokenManager, adminSessions *auth.AdminSessionManager) (http.Handler, error) {
	handler, _, err := buildRouterWithAdminHandler(cfg, sqlDB, tm, adminSessions, newBlobStore(cfg))
	return handler, err
}

// buildRouterWithAdminHandler è buildRouter più il riferimento
// all'AdminHandler: main deve poter attendere le pulizie file avviate da
// DeleteUser prima di uscire.
func buildRouterWithAdminHandler(cfg config, sqlDB *sql.DB, tm *auth.TokenManager, adminSessions *auth.AdminSessionManager, store *blobs.Store) (http.Handler, *handlers.AdminHandler, error) {
	usersRepo := db.NewUsersRepo(sqlDB)
	usersRepo.SetAccountCacheTTL(cfg.AccountCacheTTL)
	notesRepo := db.NewNotesRepo(sqlDB)
	settingsRepo := db.NewSettingsRepo(sqlDB)
	serverSettingsRepo := db.NewServerSettingsRepo(sqlDB)
	serverSettingsRepo.SetCacheTTL(cfg.AccountCacheTTL)
	refreshTokensRepo := db.NewRefreshTokensRepo(sqlDB)

	adminHandler, err := handlers.NewAdminHandler(usersRepo, tm, refreshTokensRepo, adminSessions, serverSettingsRepo, cfg.AdminUser, cfg.AdminPass, templatesFS)
	if err != nil {
		return nil, nil, fmt.Errorf("caricamento template admin: %w", err)
	}
	adminHandler.OnUserDeleted = func(userID string) {
		if store != nil {
			ctx, cancel := context.WithTimeout(context.Background(), userFileCleanupTimeout)
			defer cancel()
			if err := store.RemoveUser(ctx, userID); err != nil {
				log.Printf("admin: rimozione allegati utente %s fallita (%T)", shortMaintenanceID(userID), err)
			}
		}
	}
	authHandler := handlers.NewAuthHandler(usersRepo, tm, refreshTokensRepo, cfg.RefreshTTL)
	syncHandler := handlers.NewSyncHandler(sqlDB)
	syncHandler.Settings = serverSettingsRepo // condivide la cache delle impostazioni
	if cfg.SyncMaxBody > 0 {
		syncHandler.MaxBodyBytes = cfg.SyncMaxBody
	}
	syncHandler.SetSyncMemoryBudget(cfg.SyncMemoryBudget)
	// Burst relativamente alto (60) per non penalizzare un primo sync o un
	// resume con molte richieste ravvicinate; il refill continuo (2 req/s)
	// riporta rapidamente il client sotto il limite. Il toggle globale e le
	// esenzioni per-utente sono valutati nel handler.
	syncHandler.UserLimiter = middleware.NewUserRateLimiter(2, 60)
	attachmentsActive := cfg.AttachmentsEnabled && cfg.BlobDir != "" && cfg.TursoURL == "" && store != nil
	caps := models.ServerCaps
	if attachmentsActive {
		caps.Attachments = true
	}
	syncHandler.Caps = caps
	syncHandler.AttachmentsEnabled = attachmentsActive
	syncHandler.AttachmentMaxBytes = cfg.AttachmentMaxBytes
	if syncHandler.AttachmentMaxBytes <= 0 {
		syncHandler.AttachmentMaxBytes = defaultAttachmentMaxBytes
	}
	syncHandler.BlobStore = store
	blobHandler := handlers.NewBlobHandler(sqlDB, store)
	blobHandler.Enabled = attachmentsActive
	blobHandler.UserLimiter = middleware.NewUserRateLimiter(20, 200)
	blobHandler.Settings = serverSettingsRepo
	blobHandler.MaxFileBytes = cfg.AttachmentMaxBytes
	if blobHandler.MaxFileBytes <= 0 {
		blobHandler.MaxFileBytes = defaultAttachmentMaxBytes
	}
	blobHandler.ChunkBytes = cfg.AttachmentChunkBytes
	if blobHandler.ChunkBytes <= 0 {
		blobHandler.ChunkBytes = defaultAttachmentChunkBytes
	}
	notesHandler := handlers.NewNotesHandler(notesRepo)
	settingsHandler := handlers.NewSettingsHandler(settingsRepo)

	// Rate limiting: la chiave è l'IP del peer TCP; Cf-Connecting-IP /
	// X-Forwarded-For sono creduti SOLO se il peer è in TRUSTED_PROXIES
	// (vedi middleware.ClientIPResolver). Il WAF Cloudflare resta la prima
	// linea di difesa; questa è la seconda.
	ips, err := middleware.NewClientIPResolver(cfg.TrustedProxies, cfg.TrustedClientIPHeader)
	if err != nil {
		return nil, nil, err
	}
	// Bucket separati: saturare il login pubblico non deve bloccare la
	// dashboard admin (e viceversa), soprattutto dietro NAT condivisi.
	apiLoginRateLimit := middleware.RateLimit(0.5, 5, ips)
	adminLoginRateLimit := middleware.RateLimit(0.5, 5, ips)
	// Il refresh è pubblico e ogni chiamata valida crea una nuova riga. Un
	// limite più permissivo del login evita di penalizzare più dispositivi,
	// ma impedisce che un singolo IP generi rotazioni a raffica.
	refreshRateLimit := middleware.RateLimit(2, 20, ips)
	// Logout resta compatibile con access token scaduto e refresh token, ma
	// non può essere usato per generare traffico DB illimitato da un singolo IP.
	logoutRateLimit := middleware.RateLimit(2, 20, ips)
	sameOrigin := middleware.RequireSameOrigin

	mux := http.NewServeMux()

	// --- Dashboard Admin (login form-based + cookie di sessione) ---
	adminAuth := middleware.SessionAuthAdmin(adminSessions)
	mux.Handle("GET /admin/login", http.HandlerFunc(adminHandler.LoginPage))
	mux.Handle("POST /admin/login", chain(adminLoginRateLimit, sameOrigin)(http.HandlerFunc(adminHandler.Login)))
	mux.HandleFunc("/admin/login", methodNotAllowed("GET, HEAD, POST"))
	mux.Handle("/admin/logout", adminAuth(sameOrigin(http.HandlerFunc(adminHandler.Logout))))
	mux.Handle("/admin", adminAuth(http.HandlerFunc(adminHandler.UsersPage)))
	mux.Handle("/admin/users/create", adminAuth(sameOrigin(http.HandlerFunc(adminHandler.CreateUser))))
	mux.Handle("/admin/users/reset-password", adminAuth(sameOrigin(http.HandlerFunc(adminHandler.ResetPassword))))
	mux.Handle("/admin/users/delete", adminAuth(sameOrigin(http.HandlerFunc(adminHandler.DeleteUser))))
	mux.Handle("/admin/settings/rate-limit", adminAuth(sameOrigin(http.HandlerFunc(adminHandler.UpdateRateLimitSetting))))
	mux.Handle("/admin/users/rate-limit", adminAuth(sameOrigin(http.HandlerFunc(adminHandler.UpdateUserRateLimit))))
	mux.Handle("/admin/users/block", adminAuth(sameOrigin(http.HandlerFunc(adminHandler.SetUserBlocked))))
	mux.Handle("/admin/users/storage-quota", adminAuth(sameOrigin(http.HandlerFunc(adminHandler.UpdateUserStorageQuota))))

	// --- API pubbliche ---
	mux.Handle("/api/v1/auth/login", apiLoginRateLimit(http.HandlerFunc(authHandler.Login)))
	// Il refresh è pubblico perché deve funzionare anche con l'access token
	// scaduto; il possesso del refresh token opaco è la credenziale. Ha un
	// limite per IP più ampio di quello del login ma comunque finito, perché
	// ogni rotazione valida aggiunge una riga alla tabella.
	mux.Handle("/api/v1/auth/refresh", refreshRateLimit(http.HandlerFunc(authHandler.Refresh)))
	// Il logout accetta un access token valido oppure il refresh token: deve
	// chiudere la famiglia anche se l'access token è già scaduto.
	mux.Handle("/api/v1/auth/logout", logoutRateLimit(http.HandlerFunc(authHandler.Logout)))

	// --- API protette da JWT ---
	requireJWT := middleware.RequireJWT(tm, usersRepo)
	mux.Handle("/api/v1/auth/logout-all", requireJWT(http.HandlerFunc(authHandler.LogoutAll)))
	mux.Handle("/api/v1/sync", requireJWT(http.HandlerFunc(syncHandler.Sync)))
	mux.Handle("/api/v1/blobs/config", requireJWT(http.HandlerFunc(blobHandler.Config)))
	mux.Handle("/api/v1/blobs/upload", requireJWT(http.HandlerFunc(blobHandler.Upload)))
	mux.Handle("/api/v1/blobs/download", requireJWT(http.HandlerFunc(blobHandler.Download)))
	mux.Handle("/api/v1/ordering/reset", requireJWT(http.HandlerFunc(syncHandler.ResetOrdering)))
	mux.Handle("/api/v1/notes/download", requireJWT(http.HandlerFunc(notesHandler.DownloadMarkdown)))
	mux.Handle("GET /api/v1/user/settings", requireJWT(http.HandlerFunc(settingsHandler.GetSettings)))
	mux.Handle("PUT /api/v1/user/settings", requireJWT(http.HandlerFunc(settingsHandler.UpdateSettings)))
	mux.Handle("/api/v1/user/settings", requireJWT(methodNotAllowed("GET, HEAD, PUT")))

	// Health/readiness: solo GET (il pattern GET copre anche HEAD); gli
	// altri metodi cadono sul pattern senza metodo e rispondono 405 JSON
	// con Allow, invece del 405 text/plain automatico del mux.
	health := newHealthHandler(caps)
	mux.HandleFunc("GET /healthz", health)
	mux.HandleFunc("/healthz", methodNotAllowed("GET, HEAD"))
	mux.HandleFunc("GET /health", health)
	mux.HandleFunc("/health", methodNotAllowed("GET, HEAD"))
	mux.HandleFunc("GET /readyz", readyHandler(sqlDB))
	mux.HandleFunc("/readyz", methodNotAllowed("GET, HEAD"))

	// Catch-all: qualunque altra rotta è un 404 JSON, non text/plain.
	mux.HandleFunc("/", notFoundJSON)

	// Timing è il più esterno: misura l'intera richiesta (comprese Gzip e
	// SecurityHeaders) e vede il primo WriteHeader così come lo vede il client.
	return middleware.RequestID(middleware.Timing(middleware.SecurityHeaders(middleware.Gzip(mux)))), adminHandler, nil
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("avvio bloccato: %v", err)
	}

	sqlDB, err := db.OpenWithConfig(db.Config{
		Path:         cfg.DBPath,
		PrimaryURL:   cfg.TursoURL,
		AuthToken:    cfg.TursoToken,
		SyncInterval: cfg.TursoInterval,
	})
	if err != nil {
		log.Fatalf("errore apertura database: %v", err)
	}
	defer sqlDB.Close()

	rootCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Revoca token persistente: le revoche ancora rilevanti vengono
	// ricaricate dal DB, quindi logout/reset password/cancellazione utente
	// restano validi anche dopo un riavvio.
	tokenManager := auth.NewTokenManager(cfg.JWTSecret, cfg.JWTTTL)
	if err := tokenManager.AttachStore(rootCtx, db.NewRevocationRepo(sqlDB)); err != nil {
		log.Fatalf("caricamento revoche token: %v", err)
	}
	// Le sessioni admin hanno una cache di revoca separata: va istanziata qui
	// (non dentro buildRouter) perché lo stesso oggetto deve essere ricaricato
	// periodicamente insieme alle revoche dei token utente.
	adminSessions := auth.NewAdminSessionManager(cfg.JWTSecret, cfg.AdminPass, cfg.AdminSessionTTL)
	if err := adminSessions.AttachStore(rootCtx, db.NewRevocationRepo(sqlDB)); err != nil {
		log.Fatalf("caricamento revoche sessioni admin: %v", err)
	}
	// Con più istanze sullo stesso primary, una revoca scritta da un'altra
	// istanza deve diventare visibile anche qui senza riavvio.
	stopRevocationReload := startRevocationReloadLoop(rootCtx, tokenManager, adminSessions)
	defer stopRevocationReload()

	blobStore := newBlobStore(cfg)
	handler, adminHandler, err := buildRouterWithAdminHandler(cfg, sqlDB, tokenManager, adminSessions, blobStore)
	if err != nil {
		log.Fatalf("errore inizializzazione server: %v", err)
	}
	// Le pulizie file partono fuori dalla richiesta admin ma vanno attese
	// prima di uscire; i defer LIFO fanno sì che questo avvenga dopo lo
	// shutdown HTTP e prima della chiusura del DB.
	defer adminHandler.WaitUserCleanups()

	isLocalDB := cfg.TursoURL == ""
	stopMaintenance := startTombstonePurgeLoop(rootCtx, tokenManager, db.NewNotesRepo(sqlDB), db.NewFoldersRepo(sqlDB), db.NewRefreshTokensRepo(sqlDB), sqlDB, isLocalDB)
	// Ferma e attende la manutenzione PRIMA del defer sqlDB.Close() (i defer
	// sono LIFO): senza questa attesa il checkpoint/purge potrebbe usare il
	// pool mentre viene chiuso.
	defer stopMaintenance()
	if blobStore != nil {
		stopAttachmentsMaintenance := startAttachmentsMaintenanceLoop(rootCtx, sqlDB, blobStore)
		defer stopAttachmentsMaintenance()
	}

	if len(cfg.TrustedProxies) > 0 && cfg.TrustedClientIPHeader == "none" {
		log.Printf("TRUSTED_PROXIES impostato senza header di inoltro creduto: il rate limit usa l'IP del peer; impostare cf-connecting-ip solo se l'ingress sovrascrive Cf-Connecting-IP")
	}
	if trustedProxiesWildcard(cfg.TrustedProxies) {
		log.Printf("ATTENZIONE: TRUSTED_PROXIES include 0.0.0.0/0 o ::/0: QUALUNQUE peer è considerato proxy fidato e può falsificare l'header IP creduto (rate limit aggirabile); restringere TRUSTED_PROXIES ai soli IP/CIDR dell'ingress")
	}

	// Timeout espliciti: senza di essi un client lento (slowloris) può
	// tenere aperte connessioni all'infinito. ReadTimeout/WriteTimeout sono
	// generosi perché un batch di sync può pesare decine di MiB.
	srv := &http.Server{
		Addr:              net.JoinHostPort(cfg.Host, cfg.Port),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       2 * time.Minute,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 16,
	}

	serveErr := make(chan error, 1)
	go func() {
		log.Printf("server in ascolto su %s (admin: /admin)", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
		close(serveErr)
	}()

	// Graceful shutdown: su SIGINT/SIGTERM smette di accettare connessioni,
	// attende (max 30s) il completamento delle richieste in corso (in
	// particolare le transazioni di sync), poi chiude il DB (defer sopra).
	select {
	case err := <-serveErr:
		if err != nil {
			log.Fatalf("errore server: %v", err)
		}
	case <-rootCtx.Done():
		log.Println("segnale di arresto ricevuto, chiusura ordinata in corso...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown non completato entro il timeout: %v", err)
			_ = srv.Close()
		}
		log.Println("server arrestato")
	}
}

// walCheckpointInterval è la cadenza del solo checkpoint/truncate del WAL
// (fase economica, senza incremental_vacuum): tenerla più frequente del ciclo
// di purge giornaliero evita che app.db-wal cresca troppo durante la
// giornata sotto normale traffico di scrittura (note salvate, sync), a
// prescindere da quanti tombstone ci siano da cancellare.
const walCheckpointInterval = 1 * time.Hour

// tombstonePurgeInterval è la cadenza del ciclo "pesante": hard-delete dei
// tombstone scaduti + recupero effettivo dello spazio su disco liberato
// (incremental_vacuum) + checkpoint del WAL.
const tombstonePurgeInterval = 24 * time.Hour

// tombstonePurgeTimeout è il tempo massimo di un giro di hard-delete. Con i
// lotti il progresso resta anche se scade; in quel caso si riprova prima
// (tombstonePurgeRetryInterval) invece di lasciare l'arretrato fermo 24 h.
const (
	tombstonePurgeTimeout       = 5 * time.Minute
	tombstonePurgeRetryInterval = 10 * time.Minute
	// Il primo giro parte dopo il warm-up: all'avvio il server sta già
	// migrando/leggendo il DB e non conviene mettersi in coda su ogni lotto.
	tombstonePurgeStartupDelay = 60 * time.Second
)

// revocationReloadInterval è ogni quanto un processo rilegge dal DB le
// revoche scritte da altre istanze. Con una sola istanza il costo è una query
// ogni 30 s; con più istanze limita la finestra di revoca non immediata.
const revocationReloadInterval = 30 * time.Second

// startRevocationReloadLoop rilegge periodicamente le revoche JWT dal DB.
// Restituisce una funzione di stop che attende la fine del ciclo: va chiamata
// prima di chiudere il pool SQL.
func startRevocationReloadLoop(ctx context.Context, tm *auth.TokenManager, adminSessions *auth.AdminSessionManager) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(revocationReloadInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				reloadCtx, reloadCancel := context.WithTimeout(ctx, 10*time.Second)
				if err := tm.ReloadRevocations(reloadCtx); err != nil {
					log.Printf("reload revoche token fallito, riprovo al prossimo giro: %v", err)
				}
				if err := adminSessions.ReloadRevocations(reloadCtx); err != nil {
					log.Printf("reload revoche sessioni admin fallito, riprovo al prossimo giro: %v", err)
				}
				reloadCancel()
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// tombstonePurgeCutoff calcola il limite di synced_at sotto il quale un
// tombstone può essere eliminato fisicamente. Il riferimento è l'ultimo stamp
// emesso dal server, NON l'orologio: la retention è espressa nella stessa
// linea temporale dei cursori dei client. Se l'orologio salta avanti, usare
// time.Now() farebbe scadere all'istante tombstone ancora dentro la finestra
// dei cursori e un dispositivo non riceverebbe mai la cancellazione. Include
// un margine oltre la retention per non cancellare tombstone che una sync già
// in volo deve ancora consegnare.
func tombstonePurgeCutoff(latestStamp int64) int64 {
	return latestStamp - (db.TombstoneRetention + db.TombstonePurgeSafetyMargin).Milliseconds()
}

// startTombstonePurgeLoop avvia una goroutine in background con due cicli
// indipendenti:
//
//   - ogni tombstonePurgeInterval: rimuove a lotti dal database le cartelle e
//     le note il cui tombstone è stato accettato dal server (synced_at) da più
//     di db.TombstoneRetention, pota le revoche JWT scadute, poi – solo in
//     modalità locale pura (isLocalDB) e solo se il giro è completato e
//     qualcosa è stato effettivamente cancellato – recupera lo spazio
//     liberato con un incremental_vacuum, e in ogni caso tenta un
//     wal_checkpoint (TRUNCATE) per tenere sotto controllo app.db-wal. Se il
//     giro esaurisce il tempo a disposizione con tombstone residui, riprova
//     dopo tombstonePurgeRetryInterval invece di aspettare 24 h.
//   - ogni walCheckpointInterval: solo wal_checkpoint(TRUNCATE), per non
//     lasciare che il WAL cresca troppo tra un ciclo di purge e l'altro.
//
// Si ferma quando ctx viene annullato (graceful shutdown). Restituisce una
// funzione che annulla il ciclo e ne attende la fine: va chiamata prima di
// chiudere il pool SQL, altrimenti un checkpoint in corso può usare una
// connessione già chiusa. Non blocca mai l'avvio del server: eventuali errori
// vengono solo loggati, il giro successivo riprova.
func startTombstonePurgeLoop(ctx context.Context, tm *auth.TokenManager, notesRepo *db.NotesRepo, foldersRepo *db.FoldersRepo, refreshTokensRepo *db.RefreshTokensRepo, sqlDB *sql.DB, isLocalDB bool) func() {
	ctx, cancel := context.WithCancel(ctx)
	// Restituisce true se il giro è stato interrotto dal timeout con lavoro
	// potenzialmente rimasto.
	purgeAndReclaim := func() bool {
		purgeCtx, purgeCancel := context.WithTimeout(ctx, tombstonePurgeTimeout)
		defer purgeCancel()

		var nDeleted, fDeleted int64

		// Riferimento della retention: l'ultimo stamp effettivamente emesso.
		// Se non è leggibile (o non c'è ancora stato alcun sync) si salta la
		// purge: meglio rimandare che cancellare tombstone ancora necessari.
		latestStamp, err := db.NewSyncStateRepo(sqlDB).GetInt(purgeCtx, db.StampLastKey)
		if err != nil {
			log.Printf("purge tombstone saltata: lettura ultimo stamp fallita: %v", err)
		} else if latestStamp > 0 {
			cutoff := tombstonePurgeCutoff(latestStamp)

			nDeleted, err = notesRepo.PurgeExpiredTombstones(purgeCtx, cutoff)
			if err != nil {
				log.Printf("purge tombstone note interrotta dopo %d rimosse: %v", nDeleted, err)
			} else if nDeleted > 0 {
				log.Printf("purge tombstone: rimosse %d note cancellate da oltre %s (+ margine)", nDeleted, db.TombstoneRetention)
			}

			fDeleted, err = foldersRepo.PurgeExpiredTombstones(purgeCtx, cutoff)
			if err != nil {
				log.Printf("purge tombstone cartelle interrotta dopo %d rimosse: %v", fDeleted, err)
			} else if fDeleted > 0 {
				log.Printf("purge tombstone: rimosse %d cartelle cancellate da oltre %s (+ margine)", fDeleted, db.TombstoneRetention)
			}
		}
		interrupted := purgeCtx.Err() != nil && ctx.Err() == nil
		if interrupted {
			log.Printf("purge tombstone non completata entro %s: riprovo tra %s", tombstonePurgeTimeout, tombstonePurgeRetryInterval)
		}

		maintCtx, maintCancel := context.WithTimeout(ctx, 2*time.Minute)
		defer maintCancel()
		// Con la purge interrotta il vacuum resta al giro che completerà:
		// intanto recuperare le pagine liberate parzialmente è solo lavoro.
		if err := db.RunMaintenance(maintCtx, sqlDB, isLocalDB, !interrupted && nDeleted+fDeleted > 0); err != nil {
			log.Printf("manutenzione DB (incremental_vacuum/wal_checkpoint) fallita, verrà ritentata al prossimo giro: %v", err)
		}
		return interrupted
	}

	checkpointOnly := func() {
		checkpointCtx, checkpointCancel := context.WithTimeout(ctx, 30*time.Second)
		defer checkpointCancel()
		if err := db.RunMaintenance(checkpointCtx, sqlDB, isLocalDB, false); err != nil {
			log.Printf("wal_checkpoint periodico fallito, verrà ritentato al prossimo giro: %v", err)
		}
	}

	purgeExpiredTokens := func() {
		tm.PurgeExpired(ctx)
		if err := refreshTokensRepo.PurgeExpired(ctx, time.Now()); err != nil {
			log.Printf("purge refresh token scaduti fallito: %v", err)
		}
		if err := refreshTokensRepo.PurgeRevoked(ctx, time.Now(), db.RefreshTokenRevokedRetention); err != nil {
			log.Printf("purge refresh token revocati fallito: %v", err)
		}
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		// Le revoche scadute non hanno bisogno di attendere il warm-up.
		purgeExpiredTokens()

		purgeTimer := time.NewTimer(tombstonePurgeStartupDelay)
		defer purgeTimer.Stop()
		checkpointTicker := time.NewTicker(walCheckpointInterval)
		defer checkpointTicker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-purgeTimer.C:
				next := tombstonePurgeInterval
				if purgeAndReclaim() {
					next = tombstonePurgeRetryInterval
				}
				purgeExpiredTokens()
				purgeTimer.Reset(next)
			case <-checkpointTicker.C:
				checkpointOnly()
			}
		}
	}()

	return func() {
		cancel()
		<-done
	}
}

// attachmentsMaintenanceInterval mantiene sessioni e file orfani senza bloccare l'avvio.
const (
	attachmentsMaintenanceInterval = time.Hour
	// Un blob senza allegato attivo viene rimosso solo dopo 30 giorni,
	// allineato alla retention dei tombstone (db.TombstoneRetention): un
	// client offline a lungo deve poter ancora completare/referenziare
	// l'upload prima che i byte spariscano.
	attachmentsOrphanGrace = 30 * 24 * time.Hour
	// userFileCleanupTimeout limita l'attesa del lock utente e la rimozione
	// dei file dopo la cancellazione account: la riga utente è già sparita,
	// se i file restano vengono recuperati dalla manutenzione allegati.
	userFileCleanupTimeout = 10 * time.Minute
)

// runAttachmentsMaintenance esegue un passaggio testabile con un orologio fornito dal chiamante.
// La scansione di file senza riga DB è omessa: senza un indice affidabile dei file validi
// il rischio di cancellare un blob appena pubblicato è superiore al beneficio del cleanup.
func runAttachmentsMaintenance(ctx context.Context, sqlDB *sql.DB, store *blobs.Store, now time.Time) {
	if sqlDB == nil || store == nil {
		return
	}
	repo := db.NewBlobsRepo(sqlDB)
	nowUnix := now.Unix()

	expired, err := repo.ListExpiredUploads(ctx, nowUnix, 200)
	if err != nil {
		log.Printf("manutenzione allegati: lettura sessioni scadute fallita: %v", err)
	} else {
		for _, upload := range expired {
			releaseUser, ok := store.LockUser(ctx, upload.UserID)
			if !ok {
				continue
			}
			releaseUpload, ok := store.LockUpload(ctx, upload.ID)
			if !ok {
				releaseUser()
				continue
			}
			current, readErr := repo.GetUpload(ctx, upload.UserID, upload.ID)
			if readErr != nil {
				log.Printf("manutenzione allegati: ricontrollo sessione %s fallito: %v", shortMaintenanceID(upload.ID), readErr)
			} else if current != nil && current.ExpiresAt <= nowUnix {
				if err := repo.DeleteUpload(ctx, upload.ID); err != nil {
					log.Printf("manutenzione allegati: eliminazione sessione %s fallita: %v", shortMaintenanceID(upload.ID), err)
				} else if err := store.RemovePart(upload.ID); err != nil {
					log.Printf("manutenzione allegati: rimozione sessione parziale %s fallita (%T)", shortMaintenanceID(upload.ID), err)
				}
			}
			releaseUpload()
			releaseUser()
		}
	}

	parts, err := store.ListParts()
	if err != nil {
		log.Printf("manutenzione allegati: lettura parziali fallita (%T)", err)
	} else {
		uploadIDs, idsErr := repo.ListUploadIDs(ctx)
		if idsErr != nil {
			log.Printf("manutenzione allegati: lettura ID sessioni fallita: %v", idsErr)
		} else {
			cutoff := now.Add(-time.Hour)
			for id, modified := range parts {
				if _, exists := uploadIDs[id]; exists || !modified.Before(cutoff) {
					continue
				}
				releaseUpload, ok := store.LockUpload(ctx, id)
				if !ok {
					continue
				}
				exists, checkErr := repo.UploadIDExists(ctx, id)
				if checkErr != nil {
					log.Printf("manutenzione allegati: ricontrollo parziale %s fallito: %v", shortMaintenanceID(id), checkErr)
				} else if !exists {
					if err := store.RemovePart(id); err != nil {
						log.Printf("manutenzione allegati: rimozione parziale orfano %s fallita (%T)", shortMaintenanceID(id), err)
					}
				}
				releaseUpload()
			}
		}
	}

	orphans, err := repo.ListOrphanBlobs(ctx, now.Add(-attachmentsOrphanGrace).Unix(), 200)
	if err != nil {
		log.Printf("manutenzione allegati: lettura blob orfani fallita: %v", err)
	} else {
		for _, blob := range orphans {
			// Lo stesso lock serializza questo cleanup con POST/finalizzazione,
			// sync e cancellazione account per evitare di rimuovere un nuovo upload.
			releaseUser, ok := store.LockUser(ctx, blob.UserID)
			if !ok {
				continue
			}
			tx, txErr := sqlDB.BeginTx(ctx, nil)
			if txErr != nil {
				releaseUser()
				log.Printf("manutenzione allegati: avvio transazione blob %s fallito: %v", shortMaintenanceID(blob.SHA256), txErr)
				continue
			}
			deleted, deleteErr := db.NewBlobsRepo(tx).DeleteBlobIfUnreferenced(ctx, blob.UserID, blob.SHA256)
			if deleteErr != nil || !deleted {
				_ = tx.Rollback()
				releaseUser()
				if deleteErr != nil {
					log.Printf("manutenzione allegati: ricontrollo blob %s fallito: %v", shortMaintenanceID(blob.SHA256), deleteErr)
				}
				continue
			}
			if commitErr := tx.Commit(); commitErr != nil {
				releaseUser()
				log.Printf("manutenzione allegati: commit rimozione blob %s fallito: %v", shortMaintenanceID(blob.SHA256), commitErr)
				continue
			}
			// L'utente resta bloccato fino alla rimozione del file: nessun
			// finalizzatore può pubblicare lo stesso SHA in questa finestra.
			if removeErr := store.Remove(blob.UserID, blob.SHA256); removeErr != nil {
				log.Printf("manutenzione allegati: rimozione blob orfano %s fallita (%T)", shortMaintenanceID(blob.SHA256), removeErr)
			}
			releaseUser()
		}
	}

	latestStamp, err := db.NewSyncStateRepo(sqlDB).GetInt(ctx, db.StampLastKey)
	if err != nil {
		log.Printf("manutenzione allegati: lettura ultimo stamp fallita, purge tombstone saltata: %v", err)
	} else if latestStamp > 0 {
		if _, err := db.NewAttachmentsRepo(sqlDB).PurgeExpiredTombstones(ctx, tombstonePurgeCutoff(latestStamp)); err != nil {
			log.Printf("manutenzione allegati: purge tombstone fallita: %v", err)
		}
	}
}

// startAttachmentsMaintenanceLoop esegue subito e poi ogni ora la manutenzione allegati.
func startAttachmentsMaintenanceLoop(ctx context.Context, sqlDB *sql.DB, store *blobs.Store) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		run := func() {
			maintenanceCtx, maintenanceCancel := context.WithTimeout(ctx, 2*time.Minute)
			defer maintenanceCancel()
			runAttachmentsMaintenance(maintenanceCtx, sqlDB, store, time.Now())
		}
		run()
		ticker := time.NewTicker(attachmentsMaintenanceInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				run()
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func shortMaintenanceID(value string) string {
	if len(value) > 8 {
		return value[:8]
	}
	return value
}
