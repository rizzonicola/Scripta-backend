package db

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func BenchmarkStorageUsage10000Notes(b *testing.B) {
	sqlDB, err := Open(filepath.Join(b.TempDir(), "storage-usage.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = sqlDB.Close() })
	ctx := context.Background()
	user, err := NewUsersRepo(sqlDB).Create(ctx, "storage-bench", "hash")
	if err != nil {
		b.Fatal(err)
	}
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 10000; i++ {
		if _, err := tx.ExecContext(ctx, `INSERT INTO notes (id, user_id, title, content, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
			fmt.Sprintf("n-%d", i), user.ID, "titolo", "contenuto sintetico", i+1, i+1); err != nil {
			_ = tx.Rollback()
			b.Fatalf("seed note %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	repo := NewStorageRepo(sqlDB)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := repo.Usage(ctx, user.ID); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkStorageUsageRealistic3000Notes usa una distribuzione di contenuti
// da 0,5 a 60 KB: il benchmark storico da 20 byte non può mostrare il costo
// di materializzare i contenuti (SCR-03).
func BenchmarkStorageUsageRealistic3000Notes(b *testing.B) {
	sqlDB, err := Open(filepath.Join(b.TempDir(), "storage-usage-realistic.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = sqlDB.Close() })
	ctx := context.Background()
	user, err := NewUsersRepo(sqlDB).Create(ctx, "storage-bench-real", "hash")
	if err != nil {
		b.Fatal(err)
	}
	sizes := []int{512, 2048, 8192, 16384, 32768, 60 * 1024}
	block := strings.Repeat("è", 256) // ~512 byte UTF-8
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 3000; i++ {
		size := sizes[i%len(sizes)]
		content := strings.Repeat(block, size/len(block)+1)[:size]
		if _, err := tx.ExecContext(ctx, `INSERT INTO notes (id, user_id, title, content, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
			fmt.Sprintf("n-%d", i), user.ID, fmt.Sprintf("titolo %d", i), content, i+1, i+1); err != nil {
			_ = tx.Rollback()
			b.Fatalf("seed note %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	repo := NewStorageRepo(sqlDB)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := repo.Usage(ctx, user.ID); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAdminUserList1000Accounts(b *testing.B) {
	sqlDB, err := Open(filepath.Join(b.TempDir(), "admin-list.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = sqlDB.Close() })
	ctx := context.Background()
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		id := fmt.Sprintf("u-%d", i)
		if _, err := tx.ExecContext(ctx, `INSERT INTO users (id, username, password_hash, created_at) VALUES (?, ?, ?, ?)`, id, fmt.Sprintf("user-%d", i), "hash", i+1); err != nil {
			_ = tx.Rollback()
			b.Fatalf("seed user %d: %v", i, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO notes (id, user_id, title, content, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`, "note", id, "titolo", "contenuto sintetico", i+1, i+1); err != nil {
			_ = tx.Rollback()
			b.Fatalf("seed note %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	repo := NewUsersRepo(sqlDB)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		users, err := repo.List(ctx, "")
		if err != nil {
			b.Fatal(err)
		}
		if len(users) != 1000 {
			b.Fatalf("List ha restituito %d account", len(users))
		}
	}
}
