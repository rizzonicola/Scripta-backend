package db

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// BenchmarkPull10000Notes5KB confronta l'indice vecchio (user_id, synced_at)
// con quello nuovo (+id) sulla sola query di pull, senza il resto
// dell'handler: isola il costo del TEMP B-TREE.
func BenchmarkPull10000Notes5KB(b *testing.B) {
	for _, old := range []bool{true, false} {
		name := "new"
		if old {
			name = "old"
		}
		b.Run(name, func(b *testing.B) {
			conn, err := Open(filepath.Join(b.TempDir(), "pull.db"))
			if err != nil {
				b.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.Exec(`INSERT INTO users (id, username, password_hash, created_at) VALUES ('u','u','x',0)`); err != nil {
				b.Fatal(err)
			}
			if old {
				if _, err := conn.Exec(`DROP INDEX idx_notes_synced`); err != nil {
					b.Fatal(err)
				}
				if _, err := conn.Exec(`CREATE INDEX idx_notes_synced ON notes(user_id, synced_at)`); err != nil {
					b.Fatal(err)
				}
			}
			tx, _ := conn.Begin()
			stmt, _ := tx.Prepare(`INSERT INTO notes (id,user_id,title,content,updated_at,synced_at) VALUES (?, 'u', 't', ?, 1, 1)`)
			content := strings.Repeat("contenuto della nota ", 250)
			for i := 0; i < 10000; i++ {
				if _, err := stmt.Exec(fmt.Sprintf("full-%d", i), content); err != nil {
					b.Fatal(err)
				}
			}
			stmt.Close()
			if err := tx.Commit(); err != nil {
				b.Fatal(err)
			}
			repo := NewNotesRepo(conn)
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				notes, err := repo.ListSyncedBetween(ctx, "u", 0, 2, false)
				if err != nil || len(notes) != 10000 {
					b.Fatalf("notes=%d err=%v", len(notes), err)
				}
			}
		})
	}
}
