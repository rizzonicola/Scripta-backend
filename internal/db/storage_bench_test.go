package db

import (
	"context"
	"fmt"
	"path/filepath"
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
