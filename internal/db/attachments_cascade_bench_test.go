package db

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

const legacyCascadeFromDeletedFoldersSQL = `
	SELECT a.id FROM attachments a
	JOIN folders f ON f.user_id = a.user_id AND f.id = a.folder_id
	WHERE a.user_id = ? AND a.deleted_at IS NULL AND f.deleted_at IS NOT NULL AND f.synced_at = ?`

func seedCascadeBench(b *testing.B) (*UsersRepo, *AttachmentsRepo, string) {
	b.Helper()
	conn, err := Open(filepath.Join(b.TempDir(), "cascade-bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = conn.Close() })
	ctx := context.Background()
	user, err := NewUsersRepo(conn).Create(ctx, "cascade-bench", "hash")
	if err != nil {
		b.Fatal(err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		b.Fatal(err)
	}
	for f := 0; f < 200; f++ {
		if _, err := tx.ExecContext(ctx, `INSERT INTO folders (id, user_id, name, updated_at, synced_at, deleted_at) VALUES (?, ?, ?, ?, ?, ?)`,
			fmt.Sprintf("f-%d", f), user.ID, "cartella", 10, 10, 10); err != nil {
			_ = tx.Rollback()
			b.Fatal(err)
		}
		for i := 0; i < 100; i++ {
			if _, err := tx.ExecContext(ctx, `INSERT INTO attachments (id, user_id, name, folder_id, kind, mime, size_bytes, sha256, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				fmt.Sprintf("a-%d-%d", f, i), user.ID, "file.pdf", fmt.Sprintf("f-%d", f), "pdf", "application/pdf", 1, fmt.Sprintf("sha-%d-%d", f, i), 1, 1); err != nil {
				_ = tx.Rollback()
				b.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	return NewUsersRepo(conn), NewAttachmentsRepo(conn), user.ID
}

func BenchmarkCascadeFromDeletedFolders20kNew(b *testing.B) {
	_, repo, userID := seedCascadeBench(b)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// now=999: nessuna cartella cancellata in questa sync, il caso della
		// stragrande maggioranza delle sync.
		if _, err := repo.CascadeFromDeletedFolders(ctx, userID, 999); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCascadeFromDeletedFolders20kLegacy(b *testing.B) {
	users, _, userID := seedCascadeBench(b)
	conn := users.db
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := conn.QueryContext(ctx, legacyCascadeFromDeletedFoldersSQL, userID, 999)
		if err != nil {
			b.Fatal(err)
		}
		for rows.Next() {
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			b.Fatal(err)
		}
		_ = rows.Close()
	}
}
