package middleware

import (
	"net/http"
	"sync"
	"time"

	"notes-server/internal/httpx"
)

// RateLimit è pensata come SECONDA linea di difesa su login/admin: la difesa
// primaria contro credential stuffing e brute force resta la Cloudflare WAF
// Rate Limiting Rule configurata davanti al tunnel (valutata al edge, prima
// ancora che la richiesta raggiunga questo processo, e senza consumare CPU
// locale). Questo middleware protegge comunque l'istanza in caso di
// misconfigurazione/bypass del WAF, o quando l'app viene eseguita senza
// Cloudflare davanti (es. sviluppo locale).
//
// Implementazione volutamente senza dipendenze esterne (niente
// golang.org/x/time/rate): un semplice token bucket per chiave.
func RateLimit(ratePerSec, burst float64, ips *ClientIPResolver) func(http.Handler) http.Handler {
	limiter := newKeyedRateLimiter(ratePerSec, burst)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// ips == nil => nessun proxy fidato: si usa solo r.RemoteAddr
			// (vedi ClientIPResolver: gli header di inoltro non sono mai
			// creduti se la richiesta non arriva da un proxy configurato).
			if !limiter.allow(ips.RateLimitKey(r)) {
				w.Header().Set("Retry-After", "5")
				httpx.WriteErrorCode(w, http.StatusTooManyRequests,
					"troppi tentativi, riprova più tardi", "rate_limited")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// UserRateLimiter limita la sync per utente autenticato. È separato dal
// limiter per chiave del login: saturare un client non deve bloccare gli altri
// utenti dietro lo stesso NAT, e un utente non deve poter consumare il budget
// degli altri.
type UserRateLimiter struct {
	limiter *keyedRateLimiter
}

func NewUserRateLimiter(ratePerSec, burst float64) *UserRateLimiter {
	return &UserRateLimiter{limiter: newKeyedRateLimiter(ratePerSec, burst)}
}

func (l *UserRateLimiter) Allow(userID string) bool {
	return l.limiter.allow(userID)
}

// rateLimitEntry è lo stato del token bucket di una singola chiave.
type rateLimitEntry struct {
	mu       sync.Mutex
	tokens   float64
	lastSeen time.Time
	refs     int // protetto da keyedRateLimiter.mu
}

const (
	rateLimitPruneInterval = 1 * time.Minute
	// Un client non autenticato può scegliere liberamente molti indirizzi
	// sorgente solo se il proxy non è configurato correttamente. Il tetto
	// limita comunque la memoria trattenuta da chiavi distinte.
	maxRateLimitEntries = 10000
)

// limiterStaleAfter è il tempo dopo il quale un bucket è di nuovo pieno
// (burst/ratePerSec per riempirsi): da quel momento è indistinguibile da una
// chiave assente, quindi eliminarlo non cambia nessuna decisione. Prima era
// fissato a 30 minuti: con la tabella piena (10.000 chiavi) ogni client nuovo
// restava rifiutato finché il prune non svuotava la mappa.
func limiterStaleAfter(ratePerSec, burst float64) time.Duration {
	stale := time.Minute
	if ratePerSec > 0 {
		if d := time.Duration(2 * burst / ratePerSec * float64(time.Second)); d > stale {
			stale = d
		}
	}
	return stale
}

// keyedRateLimiter implementa un token bucket per chiave con refill continuo.
// La pulizia è on-demand: non crea goroutine/ticker per ogni router/limiter.
// La mappa/refcount sono protetti da mu; ogni bucket ha il proprio mutex per
// non serializzare richieste che arrivano da chiavi diverse.
type keyedRateLimiter struct {
	mu         sync.Mutex
	entries    map[string]*rateLimitEntry
	ratePerSec float64
	burst      float64
	staleAfter time.Duration
	nextPrune  time.Time
}

// newKeyedRateLimiter deriva da sé il tempo di stale: un chiamante non può
// più passarne uno incoerente con rate/burst.
func newKeyedRateLimiter(ratePerSec, burst float64) *keyedRateLimiter {
	now := time.Now()
	return &keyedRateLimiter{
		entries:    make(map[string]*rateLimitEntry),
		ratePerSec: ratePerSec,
		burst:      burst,
		staleAfter: limiterStaleAfter(ratePerSec, burst),
		nextPrune:  now.Add(rateLimitPruneInterval),
	}
}

// pruneLocked rimuove bucket non usati nel periodo staleAfter. Deve essere
// chiamata con l.mu acquisito.
func (l *keyedRateLimiter) pruneLocked(now time.Time) {
	cutoff := now.Add(-l.staleAfter)
	for key, entry := range l.entries {
		// refs == 0 significa che nessun chiamante può aggiornare il
		// bucket: solo allora lastSeen è stabile e l'entry eliminabile.
		if entry.refs == 0 && entry.lastSeen.Before(cutoff) {
			delete(l.entries, key)
		}
	}
	l.nextPrune = now.Add(rateLimitPruneInterval)
}

func (l *keyedRateLimiter) allow(key string) bool {
	now := time.Now()
	l.mu.Lock()
	if !now.Before(l.nextPrune) {
		l.pruneLocked(now)
	}
	e, ok := l.entries[key]
	if !ok {
		if len(l.entries) >= maxRateLimitEntries {
			// Il prune periodico (sopra) è l'unico punto di scansione:
			// ripeterlo qui a ogni chiave nuova sarebbe O(n) sotto lock.
			// Se il cap è pieno prima del prossimo prune, si rifiuta.
			l.mu.Unlock()
			return false
		}
		e = &rateLimitEntry{tokens: l.burst, lastSeen: now}
		l.entries[key] = e
	}
	e.refs++
	l.mu.Unlock()

	e.mu.Lock()
	e.tokens += now.Sub(e.lastSeen).Seconds() * l.ratePerSec
	if e.tokens > l.burst {
		e.tokens = l.burst
	}
	e.lastSeen = now
	allowed := e.tokens >= 1
	if allowed {
		e.tokens--
	}
	e.mu.Unlock()

	l.mu.Lock()
	e.refs--
	l.mu.Unlock()
	return allowed
}
