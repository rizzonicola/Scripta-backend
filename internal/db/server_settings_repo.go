package db

import (
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
	"time"
)

// ServerSettings sono le impostazioni globali modificabili dalla dashboard
// admin. La tabella ha una sola riga (id = 1) creata dalla migrazione.
type ServerSettings struct {
	UserRateLimitEnabled bool
	UpdatedAt            int64
}

// settingsCacheGeneration invalida la cache di ogni istanza dopo una
// scrittura, anche fatta da un'altra istanza del repository.
var settingsCacheGeneration atomic.Uint64

type settingsEntry struct {
	settings ServerSettings
	at       time.Time
	gen      uint64
}

type ServerSettingsRepo struct {
	db *sql.DB

	mu    sync.RWMutex
	ttl   time.Duration
	entry settingsEntry
}

func NewServerSettingsRepo(db *sql.DB) *ServerSettingsRepo {
	return &ServerSettingsRepo{db: db, ttl: DefaultAccountCacheTTL}
}

// SetCacheTTL imposta la durata della cache (0 = disattivata), come
// UsersRepo.SetAccountCacheTTL: ACCOUNT_CACHE_TTL vale per entrambe.
func (r *ServerSettingsRepo) SetCacheTTL(ttl time.Duration) {
	r.mu.Lock()
	r.ttl = ttl
	r.entry = settingsEntry{}
	r.mu.Unlock()
}

// Get legge le impostazioni globali. Se la riga mancasse (database molto
// vecchio o manomesso) restituisce il default sicuro: rate limit attivo.
func (r *ServerSettingsRepo) Get(ctx context.Context) (ServerSettings, error) {
	r.mu.RLock()
	ttl := r.ttl
	e := r.entry
	r.mu.RUnlock()
	if ttl > 0 && !e.at.IsZero() && time.Since(e.at) < ttl && e.gen == settingsCacheGeneration.Load() {
		return e.settings, nil
	}

	gen := settingsCacheGeneration.Load()
	var enabled int
	var updatedAt int64
	err := r.db.QueryRowContext(ctx,
		`SELECT user_rate_limit_enabled, updated_at FROM server_settings WHERE id = 1`,
	).Scan(&enabled, &updatedAt)
	if err == sql.ErrNoRows {
		return ServerSettings{UserRateLimitEnabled: true}, nil
	}
	if err != nil {
		return ServerSettings{}, err
	}
	settings := ServerSettings{UserRateLimitEnabled: enabled != 0, UpdatedAt: updatedAt}
	if ttl > 0 && gen == settingsCacheGeneration.Load() {
		r.mu.Lock()
		r.entry = settingsEntry{settings: settings, at: time.Now(), gen: gen}
		r.mu.Unlock()
	}
	return settings, nil
}

// SetUserRateLimitEnabled attiva/disattiva il limite per-utente della sync.
func (r *ServerSettingsRepo) SetUserRateLimitEnabled(ctx context.Context, enabled bool) error {
	defer settingsCacheGeneration.Add(1)
	value := 0
	if enabled {
		value = 1
	}
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO server_settings (id, user_rate_limit_enabled, updated_at)
		 VALUES (1, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   user_rate_limit_enabled = excluded.user_rate_limit_enabled,
		   updated_at = excluded.updated_at`,
		value, time.Now().UnixMilli(),
	)
	return err
}
