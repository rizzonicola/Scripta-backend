package handlers

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"notes-server/internal/auth"
	"notes-server/internal/db"
	"notes-server/internal/httpx"
	"notes-server/internal/middleware"
	"notes-server/internal/models"
)

// minLoginResponseTime appiattisce la differenza di tempo osservabile tra
// "username inesistente" (una sola query DB, quasi gratis) e "username
// esistente ma password sbagliata" (query + bcrypt, qualche decina di ms),
// che altrimenti permetterebbe la user enumeration via timing.
//
// Deliberatamente un floor con time.Sleep e NON un bcrypt.CompareHashAndPassword
// contro un hash "decoy" quando l'utente non esiste: quell'approccio,
// proposto in un primo momento, trasformerebbe ogni tentativo di login con
// username inventato (oggi quasi gratuito) in uno che consuma sempre un
// hash bcrypt completo, dando a un attaccante un moltiplicatore di costo
// enorme per un DoS volumetrico — un rischio più concreto del timing leak
// che dovrebbe mitigare. time.Sleep blocca la sola goroutine su un timer
// (nessun uso di CPU in busy-loop), quindi non è amplificabile allo stesso
// modo. Resta comunque una misura di secondo piano: la difesa primaria
// contro il volume di tentativi è la Cloudflare WAF Rate Limiting Rule a
// monte (vedi main.go).
const minLoginResponseTime = 100 * time.Millisecond

// sanitizeLogField rende un valore da input sicuro per una riga di log:
// niente newline/controlli (log injection) e lunghezza limitata. Usato con
// %q nei log di audit; mai per password o token, che non vengono loggati.
func sanitizeLogField(v string) string {
	v = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, v)
	if utf8.RuneCountInString(v) > 128 {
		v = string([]rune(v)[:128])
	}
	return v
}

// auditClientIP è l'IP del peer TCP (dietro un proxy è il proxy: gli header
// di inoltro non vengono creduti qui, vedi middleware.ClientIPResolver).
func auditClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return sanitizeLogField(host)
}

// auditAuthLog registra eventi di autenticazione/amministrazione in formato
// strutturato chiave=valore, senza credenziali.
func auditAuthLog(event, result, username string, r *http.Request, extra string) {
	if extra != "" {
		extra = " " + extra
	}
	log.Printf("audit event=%s result=%s username=%q ip=%q%s", event, result, sanitizeLogField(username), auditClientIP(r), extra)
}

type AuthHandler struct {
	Users         *db.UsersRepo
	Tokens        *auth.TokenManager
	RefreshTokens *db.RefreshTokensRepo
	RefreshTTL    time.Duration
}

func NewAuthHandler(users *db.UsersRepo, tokens *auth.TokenManager, refreshTokens *db.RefreshTokensRepo, refreshTTL time.Duration) *AuthHandler {
	if refreshTTL <= 0 {
		refreshTTL = 90 * 24 * time.Hour
	}
	return &AuthHandler{
		Users:         users,
		Tokens:        tokens,
		RefreshTokens: refreshTokens,
		RefreshTTL:    refreshTTL,
	}
}

// maxLoginBodyBytes limita il body di login: username+password non superano
// mai qualche decina di byte in un uso legittimo; 4 KiB è già ampiamente
// generoso e chiude ogni possibilità di allocazione incontrollata su questo
// endpoint pubblico (raggiungibile senza autenticazione).
const maxLoginBodyBytes = 4 << 10 // 4 KiB

var errLoginLookupTimeout = errors.New("lookup login oltre il timeout")

// Login gestisce POST /api/v1/auth/login
func (h *AuthHandler) Login(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpx.WriteError(w, http.StatusMethodNotAllowed, "metodo non consentito")
		return
	}

	var req models.LoginRequest
	if !httpx.DecodeJSONBody(w, r, &req, maxLoginBodyBytes) {
		return
	}

	// Il floor parte DOPO la lettura del body: un client lento non deve poter
	// consumare il tempo minimo e rendere osservabile la differenza tra un
	// utente esistente (bcrypt) e uno inesistente (solo query).
	start := time.Now()

	// Username: solo trim, il case è significativo. Un username vuoto o più
	// lungo del massimo non può esistere: stessa risposta e stessa latenza di
	// "credenziali errate", senza toccare il DB.
	username := auth.LoginUsername(req.Username)
	if username == "" || req.Password == "" {
		httpx.WriteError(w, http.StatusBadRequest, "username e password sono obbligatori")
		return
	}
	// Il driver libSQL converte le stringhe in C string: un NUL verrebbe
	// troncato e "mario\x00x" autenticherebbe "mario". Il regex di creazione
	// lo impedisce, ma il login non passa da NormalizeUsername.
	if strings.IndexByte(username, 0) >= 0 {
		sleepUntilMinResponseTime(start)
		httpx.WriteErrorCode(w, http.StatusUnauthorized, "credenziali non valide", "invalid_credentials")
		return
	}
	if utf8.RuneCountInString(username) > auth.MaxUsernameLen || len(req.Password) > auth.MaxPasswordBytes {
		sleepUntilMinResponseTime(start)
		httpx.WriteErrorCode(w, http.StatusUnauthorized, "credenziali non valide", "invalid_credentials")
		return
	}

	// Il gate bcrypt è acquisito PRIMA della lettura dell'utente: sotto
	// sovraccarico anche un username inesistente riceve lo stesso 503, senza
	// diventare un oracolo di esistenza (SCR-17).
	var user *models.User
	passwordOK := false
	err := auth.UsePasswordSlot(r.Context(), func() error {
		// Timeout breve sulla lookup dentro lo slot: un DB lento non deve
		// tenere occupati gli slot bcrypt indefinitamente. Lo slot viene
		// liberato dal defer di UsePasswordSlot in ogni caso.
		lookupCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		var lookupErr error
		user, lookupErr = h.Users.GetByUsername(lookupCtx, username)
		cancel()
		if lookupErr != nil {
			if errors.Is(lookupErr, context.DeadlineExceeded) && r.Context().Err() == nil {
				return errLoginLookupTimeout
			}
			return lookupErr
		}
		passwordOK = user != nil && auth.CheckPasswordHeld(user.PasswordHash, req.Password)
		return nil
	})
	if errors.Is(err, auth.ErrBcryptBusy) || errors.Is(err, errLoginLookupTimeout) {
		// Stesso 503 generico per sovraccarico e lookup lenta: nessun
		// oracolo su esistenza utente o stato del DB.
		w.Header().Set("Retry-After", "1")
		httpx.WriteErrorCode(w, http.StatusServiceUnavailable,
			"autenticazione temporaneamente occupata, riprovare", "service_unavailable")
		return
	}
	if err != nil {
		log.Printf("login: errore lettura utente: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "errore interno")
		return
	}
	if !passwordOK {
		auditAuthLog("user_login", "failure", username, r, "reason=invalid_credentials")
		sleepUntilMinResponseTime(start)
		httpx.WriteErrorCode(w, http.StatusUnauthorized, "credenziali non valide", "invalid_credentials")
		return
	}

	// Il blocco viene rivelato SOLO dopo password corretta: un tentativo con
	// password sbagliata resta indistinguibile da un account inesistente e
	// non permette di scoprire quali username sono bloccati.
	if user.BlockedAt != nil {
		auditAuthLog("user_login", "failure", username, r, "reason=account_blocked")
		httpx.WriteErrorCode(w, http.StatusForbidden,
			"account bloccato dall'amministratore", "account_blocked")
		return
	}

	token, expiresAt, err := h.Tokens.GenerateToken(user.ID, user.Username, user.PasswordVersion)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "errore nella generazione del token")
		return
	}

	now := time.Now()
	refreshToken, _, refreshExpiresAt, err := h.createRefreshToken(
		r, user.ID, user.PasswordVersion, auth.NewRefreshFamilyID(), now)
	if err != nil {
		log.Printf("login: creazione refresh token fallita: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "errore nella generazione della sessione")
		return
	}

	auditAuthLog("user_login", "success", user.Username, r, "")
	httpx.WriteJSON(w, http.StatusOK, models.LoginResponse{
		Token:            token,
		ExpiresAt:        expiresAt,
		RefreshToken:     refreshToken,
		RefreshExpiresAt: refreshExpiresAt.Unix(),
		UserID:           user.ID,
		Username:         user.Username,
	})
}

// createRefreshToken genera e persiste un nuovo refresh token nella famiglia
// indicata. Restituisce anche il valore in chiaro (da consegnare al client) e
// la scadenza.
func (h *AuthHandler) createRefreshToken(r *http.Request, userID string, passwordVersion int64, familyID string, now time.Time) (string, string, time.Time, error) {
	raw, hash, err := auth.NewRefreshToken()
	if err != nil {
		return "", "", time.Time{}, err
	}
	expiresAt := now.Add(h.RefreshTTL)
	id := uuid.NewString()
	err = h.RefreshTokens.Create(r.Context(), db.RefreshToken{
		ID:              id,
		UserID:          userID,
		FamilyID:        familyID,
		TokenHash:       hash,
		PasswordVersion: passwordVersion,
		IssuedAt:        now.UnixMilli(),
		ExpiresAt:       expiresAt.UnixMilli(),
	})
	if err != nil {
		return "", "", time.Time{}, err
	}
	return raw, id, expiresAt, nil
}

// revokeRefreshFamilyOrError garantisce che un fallimento di persistenza
// della revoca non venga mascherato da una risposta di autenticazione.
// Nei log si registra solo il contesto operativo e l'errore DB, mai token o
// credenziali ricevuti dal client.
func (h *AuthHandler) revokeRefreshFamilyOrError(w http.ResponseWriter, r *http.Request, familyID string, at time.Time, operation string) bool {
	if err := h.RefreshTokens.RevokeFamily(r.Context(), familyID, at); err != nil {
		log.Printf("%s: revoca famiglia refresh fallita: %v", operation, err)
		httpx.WriteError(w, http.StatusInternalServerError, "errore interno")
		return false
	}
	return true
}

// Refresh gestisce POST /api/v1/auth/refresh. Ruota il refresh token: ogni
// valore è monouso. Il riuso di un token già ruotato revoca l'intera
// famiglia, perché significa che una copia è finita nelle mani sbagliate.
func (h *AuthHandler) Refresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpx.WriteError(w, http.StatusMethodNotAllowed, "metodo non consentito")
		return
	}

	var req models.RefreshRequest
	if !httpx.DecodeJSONBody(w, r, &req, maxLoginBodyBytes) {
		return
	}
	raw := strings.TrimSpace(req.RefreshToken)
	if raw == "" {
		httpx.WriteErrorCode(w, http.StatusUnauthorized, "refresh token non valido", "invalid_grant")
		return
	}

	current, err := h.RefreshTokens.GetByHash(r.Context(), auth.HashRefreshToken(raw))
	if err != nil {
		log.Printf("refresh: lettura token fallita: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "errore interno")
		return
	}
	if current == nil {
		httpx.WriteErrorCode(w, http.StatusUnauthorized, "refresh token non valido", "invalid_grant")
		return
	}

	now := time.Now()
	if current.RevokedAt != nil || current.ReplacedBy != nil || current.ExpiresAt <= now.UnixMilli() {
		// Riuso (o token scaduto): la famiglia non è più affidabile.
		if !h.revokeRefreshFamilyOrError(w, r, current.FamilyID, now, "refresh dopo riuso") {
			return
		}
		httpx.WriteErrorCode(w, http.StatusUnauthorized, "refresh token non valido", "invalid_grant")
		return
	}

	user, err := h.Users.GetByID(r.Context(), current.UserID)
	if err != nil {
		log.Printf("refresh: lettura utente fallita: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "errore interno")
		return
	}
	if user == nil {
		if !h.revokeRefreshFamilyOrError(w, r, current.FamilyID, now, "refresh utente inesistente") {
			return
		}
		httpx.WriteErrorCode(w, http.StatusUnauthorized, "refresh token non valido", "invalid_grant")
		return
	}
	if user.BlockedAt != nil {
		if !h.revokeRefreshFamilyOrError(w, r, current.FamilyID, now, "refresh account bloccato") {
			return
		}
		httpx.WriteErrorCode(w, http.StatusForbidden,
			"account bloccato dall'amministratore", "account_blocked")
		return
	}
	if h.Tokens.IsUserRevoked(current.UserID, time.UnixMilli(current.IssuedAt)) {
		if !h.revokeRefreshFamilyOrError(w, r, current.FamilyID, now, "refresh utente revocato") {
			return
		}
		httpx.WriteErrorCode(w, http.StatusUnauthorized, "refresh token non valido", "invalid_grant")
		return
	}
	// Epoch della password: chiude la race in cui un login ha verificato
	// l'hash vecchio, l'admin ha resettato la password e il login ha poi
	// creato il refresh token DOPO la revoca (issued_at successivo al cutoff).
	// Il token porta la versione letta al login; se non coincide con quella
	// corrente, l'intera famiglia non è più affidabile.
	if current.PasswordVersion == 0 || current.PasswordVersion != user.PasswordVersion {
		if !h.revokeRefreshFamilyOrError(w, r, current.FamilyID, now, "refresh versione password obsoleta") {
			return
		}
		httpx.WriteErrorCode(w, http.StatusUnauthorized, "refresh token non valido", "invalid_grant")
		return
	}

	token, expiresAt, err := h.Tokens.GenerateToken(user.ID, user.Username, user.PasswordVersion)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "errore nella generazione del token")
		return
	}

	nextRaw, nextHash, err := auth.NewRefreshToken()
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "errore nella generazione della sessione")
		return
	}
	next := db.RefreshToken{
		ID:              uuid.NewString(),
		UserID:          user.ID,
		FamilyID:        current.FamilyID,
		TokenHash:       nextHash,
		PasswordVersion: user.PasswordVersion,
		IssuedAt:        now.UnixMilli(),
		ExpiresAt:       now.Add(h.RefreshTTL).UnixMilli(),
	}
	if err := h.RefreshTokens.Rotate(r.Context(), current.ID, next, now); err != nil {
		if errors.Is(err, db.ErrRefreshTokenInactive) {
			if !h.revokeRefreshFamilyOrError(w, r, current.FamilyID, now, "refresh rotazione concorrente") {
				return
			}
			httpx.WriteErrorCode(w, http.StatusUnauthorized, "refresh token non valido", "invalid_grant")
			return
		}
		log.Printf("refresh: rotazione fallita: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "errore interno")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, models.LoginResponse{
		Token:            token,
		ExpiresAt:        expiresAt,
		RefreshToken:     nextRaw,
		RefreshExpiresAt: next.ExpiresAt / 1000,
		UserID:           user.ID,
		Username:         user.Username,
	})
}

// sleepUntilMinResponseTime attende, se necessario, fino a raggiungere
// minLoginResponseTime dall'istante di partenza start. Se il tentativo era
// già più lento del floor (caso tipico: utente esistente, bcrypt già speso)
// non attende affatto.
func sleepUntilMinResponseTime(start time.Time) {
	if elapsed := time.Since(start); elapsed < minLoginResponseTime {
		time.Sleep(minLoginResponseTime - elapsed)
	}
}

// Logout gestisce POST /api/v1/auth/logout (rotta pubblica): revoca il token
// usato per la richiesta. Accetta un access token valido oppure il refresh
// token della famiglia. La revoca è persistita su DB (vedi
// auth.TokenManager.AttachStore), quindi resta valida anche dopo un riavvio
// del server. Prima non esisteva alcun logout lato server: il token restava
// valido fino alla scadenza anche dopo il "logout" dell'app.
func (h *AuthHandler) Logout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpx.WriteError(w, http.StatusMethodNotAllowed, "metodo non consentito")
		return
	}
	// Il logout non passa da RequireJWT: deve funzionare anche quando
	// l'access token è scaduto, purché il client presenti il refresh token
	// della famiglia. La presenza di uno dei due è la credenziale.
	var claims *auth.Claims
	if token, ok := middleware.BearerToken(r); ok {
		claims, _ = h.Tokens.ParseToken(token)
	}

	var req models.LogoutRequest
	if !httpx.DecodeOptionalJSONBody(w, r, &req, maxLoginBodyBytes) {
		return
	}

	var current *db.RefreshToken
	refreshPresented := strings.TrimSpace(req.RefreshToken) != ""
	if raw := strings.TrimSpace(req.RefreshToken); raw != "" {
		rt, err := h.RefreshTokens.GetByHash(r.Context(), auth.HashRefreshToken(raw))
		if err != nil {
			log.Printf("logout: lettura refresh token fallita: %v", err)
			httpx.WriteError(w, http.StatusInternalServerError, "impossibile revocare la sessione")
			return
		}
		current = rt
	}

	if claims == nil && current == nil && !refreshPresented {
		httpx.WriteErrorCode(w, http.StatusUnauthorized, "utente non autenticato", "invalid_token")
		return
	}

	// Refresh presentato ma sconosciuto o di un altro utente: la famiglia
	// refresh NON viene chiusa da questa richiesta. L'access token valido
	// viene comunque revocato, ma la risposta è 401 invalid_grant invece
	// di un 200 silenzioso, così il client sa che la sessione refresh
	// resta aperta e deve gestirla. Stessa risposta per "sconosciuto" e
	// "di un altro utente": nessun oracolo.
	invalidRefresh := refreshPresented && (current == nil || (claims != nil && current.UserID != claims.UserID))

	// Un access token valido non deve poter revocare la famiglia di un altro
	// utente presentando un refresh token che non gli appartiene. Senza
	// access token (scaduto) il possesso del refresh token è sufficiente.
	if current != nil && (claims == nil || current.UserID == claims.UserID) {
		if err := h.RefreshTokens.RevokeFamily(r.Context(), current.FamilyID, time.Now()); err != nil {
			log.Printf("logout: revoca famiglia fallita: %v", err)
			httpx.WriteError(w, http.StatusInternalServerError, "impossibile revocare la sessione")
			return
		}
	}
	if claims != nil {
		if err := h.Tokens.RevokeToken(r.Context(), claims); err != nil {
			log.Printf("logout: revoca token fallita: %v", err)
			httpx.WriteError(w, http.StatusInternalServerError, "impossibile revocare il token")
			return
		}
	}
	if invalidRefresh {
		httpx.WriteErrorCode(w, http.StatusUnauthorized, "refresh token non valido", "invalid_grant")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// LogoutAll gestisce POST /api/v1/auth/logout-all: chiude tutte le sessioni
// dell'utente, su ogni dispositivo, incluso quello corrente.
func (h *AuthHandler) LogoutAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpx.WriteError(w, http.StatusMethodNotAllowed, "metodo non consentito")
		return
	}
	claims, ok := middleware.ClaimsFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "utente non autenticato")
		return
	}
	now := time.Now()
	if err := h.RefreshTokens.RevokeAllForUser(r.Context(), claims.UserID, now); err != nil {
		log.Printf("logout-all: revoca refresh token fallita: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "impossibile revocare le sessioni")
		return
	}
	if err := h.Tokens.RevokeUser(r.Context(), claims.UserID); err != nil {
		log.Printf("logout-all: revoca JWT fallita: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "impossibile revocare le sessioni")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
