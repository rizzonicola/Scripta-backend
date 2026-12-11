package db

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func benchPurgeDB(b *testing.B, n int) *sql.DB {
	b.Helper()
	conn, err := Open(filepath.Join(b.TempDir(), "purge.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.Exec(`INSERT INTO users (id, username, password_hash, created_at) VALUES ('u','u','x',0)`); err != nil {
		b.Fatal(err)
	}
	tx, err := conn.Begin()
	if err != nil {
		b.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO notes (id,user_id,updated_at,synced_at,deleted_at) VALUES (?, 'u', 0, 0, 1)`)
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if _, err := stmt.Exec(fmt.Sprintf("n%06d", i)); err != nil {
			b.Fatal(err)
		}
	}
	if err := stmt.Close(); err != nil {
		b.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	return conn
}

func BenchmarkPurgeLegacySingleDelete50k(b *testing.B) {
	conn := benchPurgeDB(b, 50_000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := conn.Exec(`DELETE FROM notes WHERE deleted_at IS NOT NULL AND synced_at < ?`, 100); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPurgeBatched50k(b *testing.B) {
	conn := benchPurgeDB(b, 50_000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := purgeExpiredTombstones(context.Background(), conn, "notes", 100); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPurgeOneBatchOn50k(b *testing.B) {
	conn := benchPurgeDB(b, 50_000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := conn.Exec(`DELETE FROM notes WHERE rowid IN (
			SELECT rowid FROM notes WHERE deleted_at IS NOT NULL AND synced_at < ? LIMIT ?)`,
			100, purgeBatchSize); err != nil {
			b.Fatal(err)
		}
	}
}
