package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// adminSessionSubject è il valore fisso di "sub" atteso in un cookie di
// sessione admin valido. Verificarlo esplicitamente (oltre alla firma)
// impedisce che un JWT di ALTRO tipo, anche se emesso con lo stesso
// meccanismo HS256, possa mai essere confuso per una sessione admin.
const adminSessionSubject = "admin-session-v1"

// AdminSessionManager firma e valida il cookie di sessione della dashboard
// /admin, sostituendo l'HTTP Basic Auth con un login form-based i cui campi
// sono riconoscibili dai password manager (vedi web/templates/admin_login.html).
//
// La chiave usata NON è mai jwtSecret "grezzo": è derivata con un dominio
// separato ("admin-session|" + jwtSecret) in modo che un token utente
// (auth.TokenManager, stesso algoritmo HS256) non possa mai essere accettato
// come sessione admin né viceversa, anche qualora in futuro le due
// implementazioni finissero per condividere più codice.
type AdminSessionManager struct {
	secret []byte
	ttl    time.Duration
	// credential è l'impronta della password admin corrente. Cambiare
	// ADMIN_PASS invalida immediatamente i cookie emessi con la precedente,
	// senza attendere la scadenza naturale.
	credential string

	// revoked è la cache dei jti di sessione admin revocati (logout
	// server-side), con la scadenza naturale. store, se presente, la rende
	// persistente e la ricarica all'avvio.
	mu      sync.RWMutex
	revoked map[string]time.Time
	store   AdminSessionRevocationStore
}

// AdminSessionRevocationStore è la persistenza delle revoche delle sessioni
// admin. Riutilizza la tabella revoked_tokens (jti + scadenza): il jti è
// casuale e non può collidere con quello di un JWT utente.
type AdminSessionRevocationStore interface {
	SaveTokenRevocation(ctx context.Context, jti, userID string, expiresAt time.Time) error
	LoadActive(ctx context.Context, now time.Time) (users map[string]time.Time, tokens map[string]time.Time, err error)
}

// adminSessionRevocationLookup è l'estensione opzionale usata per verificare
// la revoca a ogni richiesta, senza attendere il reload periodico della cache:
// un logout su un'altra istanza invalida subito il cookie anche qui. I fake
// dei test che implementano solo AdminSessionRevocationStore continuano a
// funzionare con la cache.
type adminSessionRevocationLookup interface {
	IsTokenRevoked(ctx context.Context, jti string, now time.Time) (bool, error)
}

const adminRevocationUserID = "admin-session"

func NewAdminSessionManager(jwtSecret, adminPass string, ttl time.Duration) *AdminSessionManager {
	derived := sha256.Sum256([]byte("admin-session|" + jwtSecret))
	// cv è un MAC con chiave derivata da JWT_SECRET, non un hash nudo della
	// password: chi intercetta il cookie non può più usarlo come verifier
	// offline di ADMIN_PASS. La chiave del MAC è separata da quella di firma
	// del JWT. Serve solo al server per invalidare i cookie quando la password
	// cambia, quindi il confronto resta a tempo costante.
	cvKey := sha256.Sum256([]byte("admin-credential-key|" + jwtSecret))
	mac := hmac.New(sha256.New, cvKey[:])
	mac.Write([]byte("admin-credential|" + adminPass))
	credential := mac.Sum(nil)
	return &AdminSessionManager{
		secret:     derived[:],
		ttl:        ttl,
		credential: fmt.Sprintf("%x", credential),
		revoked:    make(map[string]time.Time),
	}
}

// AttachStore collega la persistenza delle revoche e carica le sessioni admin
// già revocate. Va chiamata prima di servire richieste.
func (m *AdminSessionManager) AttachStore(ctx context.Context, store AdminSessionRevocationStore) error {
	_, tokens, err := store.LoadActive(ctx, time.Now())
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.store = store
	for jti, exp := range tokens {
		m.revoked[jti] = exp
	}
	return nil
}

// ReloadRevocations rilegge le revoche admin dal DB. Con più istanze sullo
// stesso primary, un logout avvenuto su un'altra istanza deve invalidare il
// cookie anche qui senza attendere un riavvio. Le revoche solo in RAM (salvataggio
// su DB fallito) restano valide: la mappa viene fusa, non sostituita.
func (m *AdminSessionManager) ReloadRevocations(ctx context.Context) error {
	m.mu.RLock()
	store := m.store
	m.mu.RUnlock()
	if store == nil {
		return nil
	}
	_, tokens, err := store.LoadActive(ctx, time.Now())
	if err != nil {
		return err
	}
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	merged := make(map[string]time.Time, len(m.revoked)+len(tokens))
	for jti, exp := range m.revoked {
		if exp.After(now) {
			merged[jti] = exp
		}
	}
	for jti, exp := range tokens {
		merged[jti] = exp
	}
	m.revoked = merged
	return nil
}

type adminSessionClaims struct {
	jwt.RegisteredClaims
	// Credential lega il cookie alla password admin con cui è stato emesso.
	Credential string `json:"cv"`
}

// GenerateSession crea un cookie di sessione firmato, valido per ttl.
func (m *AdminSessionManager) GenerateSession() (token string, expiresAt time.Time, err error) {
	expiresAt = time.Now().Add(m.ttl)
	claims := adminSessionClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        uuid.NewString(),
			Subject:   adminSessionSubject,
			ExpiresAt: jwt.NewNumericDate(expiresAt),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
		},
		Credential: m.credential,
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(m.secret)
	if err != nil {
		return "", time.Time{}, err
	}
	return signed, expiresAt, nil
}

// Validate verifica firma, scadenza, subject e revoca del cookie di sessione.
// Oltre alla cache in RAM consulta il DB per singolo jti quando lo store lo
// supporta: un logout gestito da un'altra istanza invalida il cookie subito,
// non al prossimo reload periodico.
func (m *AdminSessionManager) Validate(ctx context.Context, token string) error {
	claims := &adminSessionClaims{}
	parsed, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (interface{}, error) {
		// Solo HS256, lo stesso usato da GenerateSession: accettare qualunque
		// HMAC (HS384/HS512) amplierebbe inutilmente la superficie d'attacco.
		if t.Method != jwt.SigningMethodHS256 {
			return nil, errors.New("metodo di firma inatteso")
		}
		return m.secret, nil
	})
	if err != nil {
		return err
	}
	if !parsed.Valid || claims.Subject != adminSessionSubject {
		return errors.New("sessione admin non valida")
	}
	// Fail-closed: exp e jti sono obbligatori. Senza exp il cookie non
	// scadrebbe mai; senza jti non sarebbe revocabile al logout.
	if claims.ExpiresAt == nil || claims.ID == "" {
		return errors.New("sessione admin non valida")
	}
	if claims.Credential == "" || !hmac.Equal([]byte(claims.Credential), []byte(m.credential)) {
		return errors.New("sessione admin non più valida")
	}
	if claims.ID != "" {
		now := time.Now()
		m.mu.RLock()
		exp, revoked := m.revoked[claims.ID]
		store := m.store
		m.mu.RUnlock()
		if revoked && exp.After(now) {
			return errors.New("sessione admin revocata")
		}
		if lookup, ok := store.(adminSessionRevocationLookup); ok {
			revoked, err := lookup.IsTokenRevoked(ctx, claims.ID, now)
			if err != nil {
				// Fail closed: se non possiamo verificare la revoca, non
				// accettiamo una sessione admin.
				return fmt.Errorf("verifica revoca sessione admin: %w", err)
			}
			if revoked {
				return errors.New("sessione admin revocata")
			}
		}
	}
	return nil
}

// Revoke invalida la sessione admin identificata dal token (logout
// server-side). Un token non valido o già scaduto non è un errore: non c'è
// nulla da revocare.
func (m *AdminSessionManager) Revoke(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	claims := &adminSessionClaims{}
	parsed, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (interface{}, error) {
		if t.Method != jwt.SigningMethodHS256 {
			return nil, errors.New("metodo di firma inatteso")
		}
		return m.secret, nil
	})
	if err != nil || !parsed.Valid || claims.Subject != adminSessionSubject || claims.ID == "" {
		return nil
	}
	exp := time.Now().Add(m.ttl)
	if claims.ExpiresAt != nil {
		exp = claims.ExpiresAt.Time
	}
	m.mu.Lock()
	m.revoked[claims.ID] = exp
	store := m.store
	m.mu.Unlock()
	if store == nil {
		return nil
	}
	return store.SaveTokenRevocation(ctx, claims.ID, adminRevocationUserID, exp)
}
