package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func openPurgeTestDB(t *testing.T) *sql.DB {
	t.Helper()
	conn, err := Open(filepath.Join(t.TempDir(), "purge.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.Exec(
		`INSERT INTO users (id, username, password_hash, created_at) VALUES ('u', 'u', 'x', 0)`); err != nil {
		t.Fatalf("seed utente: %v", err)
	}
	return conn
}

// seedTombstones inserisce n tombstone scaduti (synced_at=0) del solo utente
// "u", in un'unica transazione per non pagare un commit per riga.
func seedTombstones(t *testing.T, conn *sql.DB, n int) {
	t.Helper()
	tx, err := conn.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO notes (id, user_id, updated_at, synced_at, deleted_at) VALUES (?, 'u', 0, 0, 1)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if _, err := stmt.Exec(fmt.Sprintf("n%06d", i)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func countNotes(t *testing.T, conn *sql.DB) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM notes`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// cancelAfterExec inoltra le chiamate al DB e annulla il ctx quando è stata
// eseguita la chiamata numero n: simula un timeout a metà ciclo.
type cancelAfterExec struct {
	execer
	n      int32
	cancel context.CancelFunc
}

func (c *cancelAfterExec) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	res, err := c.execer.ExecContext(ctx, query, args...)
	if atomic.AddInt32(&c.n, -1) == 0 {
		c.cancel()
	}
	return res, err
}

func TestPurgeExpiredTombstonesKeepsProgressOnTimeout(t *testing.T) {
	conn := openPurgeTestDB(t)
	const seed = 2 * purgeBatchSize
	seedTombstones(t, conn, seed)
	repo := NewNotesRepo(conn)

	ctx, cancel := context.WithCancel(context.Background())
	wrapped := &cancelAfterExec{execer: conn, n: 1, cancel: cancel}
	deleted, err := purgeExpiredTombstones(ctx, wrapped, "notes", 100)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("atteso context.Canceled, ottenuto %v", err)
	}
	if deleted != purgeBatchSize {
		t.Fatalf("cancellati %d tombstone prima del timeout, attesi %d", deleted, purgeBatchSize)
	}
	if got := countNotes(t, conn); got != seed-int(deleted) {
		t.Fatalf("righe residue %d, attese %d", got, seed-int(deleted))
	}

	// Ogni lotto è una transazione autonoma: il giro successivo riparte da
	// dove si era fermato e completa.
	rest, err := repo.PurgeExpiredTombstones(context.Background(), 100)
	if err != nil {
		t.Fatalf("secondo giro: %v", err)
	}
	if deleted+rest != seed {
		t.Fatalf("cancellati %d+%d, attesi %d", deleted, rest, seed)
	}
	if got := countNotes(t, conn); got != 0 {
		t.Fatalf("righe residue dopo il completamento: %d", got)
	}
}

// purgeGate tiene fermo il ciclo tra il primo e il secondo lotto, quando la
// connessione è già tornata al pool.
type purgeGate struct {
	execer
	execs   int32
	first   chan struct{}
	release chan struct{}
}

func (g *purgeGate) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	res, err := g.execer.ExecContext(ctx, query, args...)
	if atomic.AddInt32(&g.execs, 1) == 1 {
		close(g.first)
		<-g.release
	}
	return res, err
}

func TestPurgeExpiredTombstonesReleasesConnectionBetweenBatches(t *testing.T) {
	conn := openPurgeTestDB(t)
	seedTombstones(t, conn, 50_000)

	gate := &purgeGate{
		execer:  conn,
		first:   make(chan struct{}),
		release: make(chan struct{}),
	}
	done := make(chan error, 1)
	go func() {
		_, err := purgeExpiredTombstones(context.Background(), gate, "notes", 100)
		done <- err
	}()

	select {
	case <-gate.first:
	case <-time.After(10 * time.Second):
		t.Fatal("la purge non ha completato il primo lotto")
	}

	// Pool a 1 connessione: se il DELETE non fosse a lotti la SELECT
	// resterebbe in coda per tutta la durata della cancellazione.
	queryCtx, queryCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer queryCancel()
	var one int
	if err := conn.QueryRowContext(queryCtx, `SELECT 1`).Scan(&one); err != nil || one != 1 {
		t.Fatalf("SELECT concorrente: one=%d err=%v", one, err)
	}

	close(gate.release)
	if err := <-done; err != nil {
		t.Fatalf("purge: %v", err)
	}
	if got := countNotes(t, conn); got != 0 {
		t.Fatalf("righe residue: %d", got)
	}
}
