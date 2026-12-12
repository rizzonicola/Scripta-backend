package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"notes-server/internal/models"
)

// DefaultAccountCacheTTL è la finestra della cache in-process dello stato
// account: le scritture dello stesso processo invalidano subito, il TTL copre
// solo modifiche fatte da un'altra istanza sullo stesso database.
const DefaultAccountCacheTTL = 5 * time.Second

// accountCacheGeneration è globale: una scrittura su users (anche da un'altra
// istanza di UsersRepo) invalida le entry di tutte le cache del processo.
var accountCacheGeneration atomic.Uint64

type accountEntry struct {
	status AccountStatus
	at     time.Time
	gen    uint64
}

// accountStatusCache evita una query su users per ogni richiesta autenticata
// (pool a una connessione, vedi SCR-01). Non memorizza "non trovato".
type accountStatusCache struct {
	mu  sync.RWMutex
	ttl time.Duration
	m   map[string]accountEntry
}

// ErrUsernameTaken: esiste già un utente con lo stesso username (confronto
// case-sensitive: "Mario" e "mario" sono account distinti).
var ErrUsernameTaken = errors.New("username già in uso")

type UsersRepo struct {
	db   *sql.DB
	acct *accountStatusCache
}

func NewUsersRepo(db *sql.DB) *UsersRepo {
	return &UsersRepo{
		db:   db,
		acct: &accountStatusCache{ttl: DefaultAccountCacheTTL, m: make(map[string]accountEntry)},
	}
}

// SetAccountCacheTTL imposta la durata della cache (0 = disattivata).
func (r *UsersRepo) SetAccountCacheTTL(ttl time.Duration) {
	r.acct.mu.Lock()
	r.acct.ttl = ttl
	r.acct.m = make(map[string]accountEntry)
	r.acct.mu.Unlock()
}

// InvalidateAll svuota la cache dopo scritture che non passano dal repository
// (es. SQL grezzo nei test o in manutenzione).
func (r *UsersRepo) InvalidateAll() {
	accountCacheGeneration.Add(1)
}

// Create inserisce un nuovo utente con la password già cifrata (bcrypt hash).
// L'username va già normalizzato dal chiamante (auth.NormalizeUsername); qui
// si verifica comunque l'assenza di duplicati con confronto esatto.
func (r *UsersRepo) Create(ctx context.Context, username, passwordHash string) (*models.User, error) {
	existing, err := r.GetByUsername(ctx, username)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return nil, ErrUsernameTaken
	}
	u := &models.User{
		ID:              uuid.NewString(),
		Username:        username,
		PasswordHash:    passwordHash,
		PasswordVersion: 1,
		CreatedAt:       time.Now().UnixMilli(),
	}
	_, err = r.db.ExecContext(ctx,
		`INSERT INTO users (id, username, password_hash, created_at) VALUES (?, ?, ?, ?)`,
		u.ID, u.Username, u.PasswordHash, u.CreatedAt,
	)
	if err != nil {
		// Il pre-check sopra non è atomico: due richieste concorrenti possono
		// superarlo entrambe e una sola INSERT vince l'indice univoco. Solo
		// quella violazione è un duplicato: un errore diverso (disco pieno,
		// DB chiuso) deve restare l'errore vero, non mascherarsi da "username
		// già in uso".
		if isUniqueUsernameViolation(err) {
			return nil, ErrUsernameTaken
		}
		return nil, err
	}
	return u, nil
}

// isUniqueUsernameViolation riconosce la sola violazione dell'indice univoco
// su users.username. La stringa è quella stabile di SQLite/libSQL; gli altri
// errori di INSERT non vanno classificati come duplicati.
func isUniqueUsernameViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: users.username")
}

// List restituisce gli utenti per la dashboard admin, eventualmente filtrati
// per username o ID. Non legge password_hash: l'hash serve solo al login
// (GetByUsername), non alla UI, quindi evitare di caricarlo in memoria riduce
// l'esposizione accidentale.
func (r *UsersRepo) List(ctx context.Context, search string) ([]models.User, error) {
	// La formula dello spazio è la stessa di StorageRepo.Usage.
	query := `SELECT users.id, CAST(users.username AS BLOB), users.created_at, users.blocked_at, users.rate_limit_exempt, users.storage_quota_bytes,` +
		storageUsageSQL("users.id") + `
		FROM users`
	var args []any
	search = strings.TrimSpace(search)
	if search != "" {
		pattern := "%" + escapeLike(search) + "%"
		query += ` WHERE users.username LIKE ? ESCAPE '\' OR users.id LIKE ? ESCAPE '\'`
		args = append(args, pattern, pattern)
	}
	query += ` ORDER BY users.created_at DESC`

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var users []models.User
	for rows.Next() {
		var u models.User
		var blockedAt sql.NullInt64
		var exempt int
		if err := rows.Scan(&u.ID, &u.Username, &u.CreatedAt, &blockedAt, &exempt,
			&u.StorageQuotaBytes, &u.StorageUsageBytes); err != nil {
			return nil, err
		}
		if blockedAt.Valid {
			u.BlockedAt = &blockedAt.Int64
		}
		u.RateLimitExempt = exempt != 0
		users = append(users, u)
	}
	return users, rows.Err()
}

// escapeLike neutralizza i metacaratteri di LIKE, così la ricerca admin cerca
// il testo letterale anche quando contiene % o _.
func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

// userLookupColumns è la lista condivisa da GetByUsername e GetByID: il CAST
// a BLOB deve restare identico nelle due letture.
const userLookupColumns = `id, CAST(username AS BLOB), password_hash, password_version, created_at, blocked_at, rate_limit_exempt, storage_quota_bytes`

// GetByUsername recupera un utente per username con confronto esatto
// (usato dal login e dal controllo duplicati). "Mario" e "mario" sono due
// account distinti: il case è parte dell'identità.
func (r *UsersRepo) GetByUsername(ctx context.Context, username string) (*models.User, error) {
	row := r.db.QueryRowContext(ctx,
		`SELECT `+userLookupColumns+`
		 FROM users WHERE username = ? COLLATE BINARY`, username,
	)
	u, err := scanUserRow(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return u, err
}

// GetByID recupera un utente per ID.
func (r *UsersRepo) GetByID(ctx context.Context, id string) (*models.User, error) {
	row := r.db.QueryRowContext(ctx,
		`SELECT `+userLookupColumns+`
		 FROM users WHERE id = ?`, id,
	)
	u, err := scanUserRow(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return u, err
}

// AccountStatus è il sottoinsieme di users necessario a ogni richiesta
// autenticata. È separato da GetByID perché il middleware non deve leggere
// l'hash della password per ogni sync.
type AccountStatus struct {
	Blocked         bool
	RateLimitExempt bool
	// StorageQuotaBytes è il tetto dello spazio di sync (0 = illimitato).
	StorageQuotaBytes int64
	// PasswordVersion è la versione corrente dell'hash password. Il middleware
	// la confronta con quella nel JWT: un token emesso prima di un reset
	// password (o da un login concorrente che aveva letto l'hash vecchio) non
	// è più accettato, anche se il suo iat è successivo alla revoca.
	PasswordVersion int64
}

// GetAccountStatus legge lo stato di sicurezza dell'utente. found=false
// significa che l'account è stato eliminato.
func (r *UsersRepo) GetAccountStatus(ctx context.Context, id string) (status AccountStatus, found bool, err error) {
	r.acct.mu.RLock()
	ttl := r.acct.ttl
	if ttl > 0 {
		if e, ok := r.acct.m[id]; ok && time.Since(e.at) < ttl && e.gen == accountCacheGeneration.Load() {
			r.acct.mu.RUnlock()
			return e.status, true, nil
		}
	}
	r.acct.mu.RUnlock()

	// La generazione è letta PRIMA della query: se una scrittura avviene nel
	// frattempo, il risultato non viene memorizzato (niente valori vecchi).
	gen := accountCacheGeneration.Load()
	var blockedAt sql.NullInt64
	var exempt int
	var passwordVersion int64
	var quota int64
	err = r.db.QueryRowContext(ctx,
		`SELECT blocked_at, rate_limit_exempt, password_version, storage_quota_bytes FROM users WHERE id = ?`, id,
	).Scan(&blockedAt, &exempt, &passwordVersion, &quota)
	if err == sql.ErrNoRows {
		return AccountStatus{}, false, nil
	}
	if err != nil {
		return AccountStatus{}, false, err
	}
	status = AccountStatus{
		Blocked:           blockedAt.Valid,
		RateLimitExempt:   exempt != 0,
		StorageQuotaBytes: quota,
		PasswordVersion:   passwordVersion,
	}
	if ttl > 0 && gen == accountCacheGeneration.Load() {
		r.acct.mu.Lock()
		if len(r.acct.m) >= 10000 {
			r.acct.m = make(map[string]accountEntry)
		}
		r.acct.m[id] = accountEntry{status: status, at: time.Now(), gen: gen}
		r.acct.mu.Unlock()
	}
	return status, true, nil
}

// SetBlocked blocca o sblocca un account. Il timestamp di blocco viene
// conservato solo come informazione operativa: il middleware controlla la
// sola presenza (blocked_at IS NOT NULL).
func (r *UsersRepo) SetBlocked(ctx context.Context, userID string, blocked bool) error {
	defer r.InvalidateAll()
	var res sql.Result
	var err error
	if blocked {
		res, err = r.db.ExecContext(ctx,
			`UPDATE users SET blocked_at = ? WHERE id = ?`, time.Now().UnixMilli(), userID)
	} else {
		res, err = r.db.ExecContext(ctx,
			`UPDATE users SET blocked_at = NULL WHERE id = ?`, userID)
	}
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// SetRateLimitExempt attiva/disattiva l'esenzione dal rate limit per-utente.
func (r *UsersRepo) SetRateLimitExempt(ctx context.Context, userID string, exempt bool) error {
	defer r.InvalidateAll()
	value := 0
	if exempt {
		value = 1
	}
	res, err := r.db.ExecContext(ctx,
		`UPDATE users SET rate_limit_exempt = ? WHERE id = ?`, value, userID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// SetStorageQuota imposta il tetto di spazio dell'account in byte.
// 0 = illimitato (restano i limiti fisici del server).
func (r *UsersRepo) SetStorageQuota(ctx context.Context, userID string, bytes int64) error {
	defer r.InvalidateAll()
	res, err := r.db.ExecContext(ctx,
		`UPDATE users SET storage_quota_bytes = ? WHERE id = ?`, bytes, userID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// scanUserRow legge le colonne comuni a GetByUsername/GetByID.
func scanUserRow(row interface {
	Scan(dest ...any) error
}) (*models.User, error) {
	var u models.User
	var blockedAt sql.NullInt64
	var exempt int
	if err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.PasswordVersion, &u.CreatedAt, &blockedAt, &exempt, &u.StorageQuotaBytes); err != nil {
		return nil, err
	}
	if blockedAt.Valid {
		u.BlockedAt = &blockedAt.Int64
	}
	u.RateLimitExempt = exempt != 0
	return &u, nil
}

// Delete rimuove definitivamente un utente dal database. I vincoli
// "ON DELETE CASCADE" eliminano in modo atomico cartelle, note, allegati,
// indice blob, sessioni upload e impostazioni (PRAGMA foreign_keys è attivo
// su ogni connessione). I file blob sono esterni al DB: il livello HTTP
// esegue separatamente Store.RemoveUser dopo il successo di questa DELETE.
func (r *UsersRepo) Delete(ctx context.Context, userID string) error {
	defer r.InvalidateAll()
	res, err := r.db.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, userID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// UpdatePassword sovrascrive l'hash della password di un utente esistente (reset password).
// La vecchia password non è mai leggibile: viene semplicemente sostituito l'hash.
// password_version viene incrementata nella stessa UPDATE: è l'epoch che
// invalida i token emessi da un login che aveva letto l'hash precedente.
func (r *UsersRepo) UpdatePassword(ctx context.Context, userID, newPasswordHash string) error {
	defer r.InvalidateAll()
	res, err := r.db.ExecContext(ctx,
		`UPDATE users SET password_hash = ?, password_version = password_version + 1 WHERE id = ?`,
		newPasswordHash, userID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}
