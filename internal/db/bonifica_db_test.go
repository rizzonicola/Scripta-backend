package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func bonificaOpen(t *testing.T, path string) *sql.DB {
	t.Helper()
	conn, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// Punto 10: righe con synced_at = 0 (crash tra ALTER e UPDATE, colonna già
// esistente) vengono sanate alla riapertura, in tutte e tre le tabelle.
func TestBonificaSyncedAtBackfillOnReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backfill.db")
	conn := bonificaOpen(t, path)
	ctx := context.Background()
	user, err := NewUsersRepo(conn).Create(ctx, "backfill", "hash")
	if err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		// Cartella attiva invisibile: synced_at = MAX(updated_at, deleted_at).
		`INSERT INTO folders(id, user_id, name, updated_at, synced_at, deleted_at) VALUES('f-active', ?, 'f', 200, 0, NULL)`,
		// Tombstone: deleted_at più recente di updated_at.
		`INSERT INTO folders(id, user_id, name, updated_at, synced_at, deleted_at) VALUES('f-tomb', ?, 'f', 100, 0, 300)`,
		`INSERT INTO notes(id, user_id, title, created_at, updated_at, synced_at, deleted_at) VALUES('n-active', ?, 'n', 0, 400, 0, NULL)`,
		`INSERT INTO attachments(id, user_id, name, kind, mime, size_bytes, sha256, created_at, updated_at, synced_at, deleted_at)
		 VALUES('a-active', ?, 'a', 'pdf', 'application/pdf', 1, 'x', 100, 500, 0, NULL)`,
	}
	for _, stmt := range stmts {
		if _, err := conn.ExecContext(ctx, stmt, user.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}

	conn = bonificaOpen(t, path)
	defer conn.Close()
	// synced_at sanato deve stare sopra l'high-water mark/orologio, così
	// ogni client riceve la riga alla prossima sync (non timestamp storico
	// dietro il cursore). created_at invece resta = updated_at.
	for _, q := range []string{
		`SELECT synced_at FROM folders WHERE id = 'f-active'`,
		`SELECT synced_at FROM folders WHERE id = 'f-tomb'`,
		`SELECT synced_at FROM notes WHERE id = 'n-active'`,
		`SELECT synced_at FROM attachments WHERE id = 'a-active'`,
	} {
		var got int64
		if err := conn.QueryRowContext(ctx, q).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got < 1_000_000_000_000 {
			t.Errorf("%s = %d, atteso timestamp recente sopra hwm", q, got)
		}
	}
	var createdAt int64
	if err := conn.QueryRowContext(ctx, `SELECT created_at FROM notes WHERE id = 'n-active'`).Scan(&createdAt); err != nil {
		t.Fatal(err)
	}
	if createdAt != 400 {
		t.Errorf("created_at = %d, atteso 400", createdAt)
	}
}

func explainPlan(t *testing.T, conn *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := conn.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&plan, "%v\n", vals[len(vals)-1])
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return plan.String()
}

// Punto 8: gli indici parziali di purge sono su synced_at (la colonna del
// range) e il piano della sottoquery di purge li usa; i vecchi indici su
// deleted_at sono rimossi.
func TestBonificaPurgeIndexesUsedByPlan(t *testing.T) {
	conn := bonificaOpen(t, filepath.Join(t.TempDir(), "purge-idx.db"))
	defer conn.Close()
	ctx := context.Background()
	user, err := NewUsersRepo(conn).Create(ctx, "purgeidx", "hash")
	if err != nil {
		t.Fatal(err)
	}
	// Abbastanza righe attive da rendere l'indice parziale la scelta ovvia.
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2000; i++ {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO notes(id, user_id, title, created_at, updated_at, synced_at) VALUES(?, ?, 'n', 1, 1, 1)`,
			fmt.Sprintf("n-%d", i), user.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO folders(id, user_id, name, updated_at, synced_at) VALUES(?, ?, 'f', 1, 1)`,
			fmt.Sprintf("f-%d", i), user.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO notes(id, user_id, title, created_at, updated_at, synced_at, deleted_at) VALUES('n-tomb', ?, 'n', 1, 1, 1, 1)`,
		user.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		table string
		index string
		query string
	}{
		{"notes", "idx_notes_tombstone_purge",
			`SELECT rowid FROM notes WHERE deleted_at IS NOT NULL AND synced_at < ? LIMIT 1000`},
		{"folders", "idx_folders_tombstone_purge",
			`SELECT rowid FROM folders WHERE deleted_at IS NOT NULL AND synced_at < ? LIMIT 1000`},
		{"attachments", "idx_attachments_tombstone_purge",
			`SELECT rowid FROM attachments WHERE deleted_at IS NOT NULL AND synced_at < ? LIMIT 1000`},
		{"refresh_tokens", "idx_refresh_tokens_revoked_purge",
			`SELECT rowid FROM refresh_tokens WHERE revoked_at IS NOT NULL AND revoked_at < ? LIMIT 1000`},
	}
	for _, c := range cases {
		plan := explainPlan(t, conn, c.query, int64(100))
		t.Logf("%s plan:\n%s", c.table, plan)
		if !strings.Contains(plan, c.index) {
			t.Errorf("%s: piano senza %s:\n%s", c.table, c.index, plan)
		}
	}
	for _, old := range []string{"idx_notes_deleted_at", "idx_folders_deleted_at", "idx_attachments_deleted_at"} {
		var count int
		if err := conn.QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, old).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Errorf("vecchio indice %s ancora presente", old)
		}
	}
}

// Punti 9: purge refresh/revoche a lotti (>1000 righe) e retention riuso a
// 30 giorni allineata alle revoche.
func TestBonificaPurgeRefreshAndRevocationsBatched(t *testing.T) {
	if RefreshTokenRevokedRetention != 30*24*time.Hour {
		t.Fatalf("retention riuso refresh = %v, attesa 30 giorni", RefreshTokenRevokedRetention)
	}
	conn := bonificaOpen(t, filepath.Join(t.TempDir(), "purge-batch.db"))
	defer conn.Close()
	ctx := context.Background()
	user, err := NewUsersRepo(conn).Create(ctx, "purgebatch", "hash")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-40 * 24 * time.Hour).UnixMilli()
	recent := now.Add(-time.Hour).UnixMilli()
	future := now.Add(90 * 24 * time.Hour).UnixMilli()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	const rows = 2500 // più di due lotti da 1000
	for i := 0; i < rows; i++ {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO refresh_tokens(id, user_id, family_id, token_hash, password_version, issued_at, expires_at, revoked_at)
			 VALUES(?, ?, 'fam', ?, 1, ?, ?, ?)`,
			fmt.Sprintf("rt-%d", i), user.ID, fmt.Sprintf("hash-%d", i), old, future, old); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO revoked_tokens(jti, user_id, expires_at) VALUES(?, ?, ?)`,
			fmt.Sprintf("jti-%d", i), user.ID, old); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO user_token_revocations(user_id, revoked_at) VALUES(?, ?)`,
			fmt.Sprintf("u-%d", i), old); err != nil {
			t.Fatal(err)
		}
	}
	// Righe da conservare: revoca recente (rilevamento riuso) e token scaduto
	// da potare con PurgeExpired.
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO refresh_tokens(id, user_id, family_id, token_hash, password_version, issued_at, expires_at, revoked_at)
		 VALUES('rt-recent', ?, 'fam', 'hash-recent', 1, ?, ?, ?)`, user.ID, recent, future, recent); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO refresh_tokens(id, user_id, family_id, token_hash, password_version, issued_at, expires_at)
		 VALUES('rt-expired', ?, 'fam', 'hash-expired', 1, ?, ?)`, user.ID, old, old); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	refresh := NewRefreshTokensRepo(conn)
	if err := refresh.PurgeRevoked(ctx, now, RefreshTokenRevokedRetention); err != nil {
		t.Fatal(err)
	}
	if err := refresh.PurgeExpired(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := NewRevocationRepo(conn).PurgeExpired(ctx, now, 30*24*time.Hour); err != nil {
		t.Fatal(err)
	}

	count := func(query string) int {
		var n int
		if err := conn.QueryRowContext(ctx, query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(`SELECT count(*) FROM refresh_tokens`); n != 1 {
		t.Errorf("refresh_tokens rimasti = %d, atteso 1 (solo il recente)", n)
	}
	if n := count(`SELECT count(*) FROM revoked_tokens`); n != 0 {
		t.Errorf("revoked_tokens rimasti = %d, atteso 0", n)
	}
	if n := count(`SELECT count(*) FROM user_token_revocations`); n != 0 {
		t.Errorf("user_token_revocations rimaste = %d, atteso 0", n)
	}
}

// Punto 6: Apply restituisce versione e dati autoritativi, senza bisogno di
// una seconda Get; un push su base superata riceve lo stato corrente.
func TestBonificaOrderingApplyReturnsAuthoritativeState(t *testing.T) {
	conn := bonificaOpen(t, filepath.Join(t.TempDir(), "ordering-apply.db"))
	defer conn.Close()
	ctx := context.Background()
	user, err := NewUsersRepo(conn).Create(ctx, "orderingapply", "hash")
	if err != nil {
		t.Fatal(err)
	}
	repo := NewOrderingRepo(conn)

	version, data, applied, err := repo.Apply(ctx, user.ID, 0, json.RawMessage(`{"a":1}`))
	if err != nil || !applied || version != 1 || string(data) != `{"a":1}` {
		t.Fatalf("apply base 0: version=%d data=%s applied=%v err=%v", version, data, applied, err)
	}
	// Push costruito su una versione superata: ignorato, stato autoritativo.
	version, data, applied, err = repo.Apply(ctx, user.ID, 0, json.RawMessage(`{"b":2}`))
	if err != nil || applied || version != 1 || string(data) != `{"a":1}` {
		t.Fatalf("apply stale: version=%d data=%s applied=%v err=%v", version, data, applied, err)
	}
	version, data, applied, err = repo.Apply(ctx, user.ID, 1, json.RawMessage(`{"b":2}`))
	if err != nil || !applied || version != 2 || string(data) != `{"b":2}` {
		t.Fatalf("apply base 1: version=%d data=%s applied=%v err=%v", version, data, applied, err)
	}
	// Base inesistente su account nuovo: stato vuoto autoritativo.
	other, err := NewUsersRepo(conn).Create(ctx, "orderingother", "hash")
	if err != nil {
		t.Fatal(err)
	}
	version, data, applied, err = repo.Apply(ctx, other.ID, 5, json.RawMessage(`{"c":3}`))
	if err != nil || applied || version != 0 || string(data) != `{}` {
		t.Fatalf("apply base inesistente: version=%d data=%s applied=%v err=%v", version, data, applied, err)
	}
}

// Un DB pre-synced_at (colonna assente) deve riaprirsi: gli indici che
// referenziano synced_at vanno creati solo dopo la migrazione della colonna.
func TestBonificaReopenWithoutSyncedAtColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-synced.db")
	conn := bonificaOpen(t, path)
	ctx := context.Background()
	user, err := NewUsersRepo(conn).Create(ctx, "legacysynced", "hash")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx,
		`INSERT INTO folders(id, user_id, name, updated_at, synced_at) VALUES('f1', ?, 'f', 123, 123)`, user.ID); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`DROP INDEX idx_folders_synced`,
		`DROP INDEX idx_folders_tombstone_purge`,
		`DROP INDEX idx_notes_synced`,
		`DROP INDEX idx_notes_tombstone_purge`,
		`DROP INDEX idx_attachments_synced`,
		`DROP INDEX idx_attachments_tombstone_purge`,
		`ALTER TABLE folders DROP COLUMN synced_at`,
		`ALTER TABLE notes DROP COLUMN synced_at`,
		`ALTER TABLE attachments DROP COLUMN synced_at`,
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}

	conn = bonificaOpen(t, path)
	defer conn.Close()
	var syncedAt int64
	if err := conn.QueryRowContext(ctx, `SELECT synced_at FROM folders WHERE id = 'f1'`).Scan(&syncedAt); err != nil {
		t.Fatal(err)
	}
	if syncedAt < 1_000_000_000_000 {
		t.Fatalf("synced_at dopo migrazione legacy = %d, atteso timestamp recente sopra hwm", syncedAt)
	}
	for _, idx := range []string{"idx_folders_tombstone_purge", "idx_notes_tombstone_purge", "idx_attachments_tombstone_purge"} {
		var count int
		if err := conn.QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, idx).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Errorf("indice %s mancante dopo migrazione legacy", idx)
		}
	}
}
