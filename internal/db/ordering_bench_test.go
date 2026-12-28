package db

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// BenchmarkOrderingGet1MiB misura il costo del controllo json.Valid eseguito
// a ogni lettura del blob di posizionamento (SCR-21.C).
func BenchmarkOrderingGet1MiB(b *testing.B) {
	ctx := context.Background()
	sqlDB, err := Open(filepath.Join(b.TempDir(), "ordering.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = sqlDB.Close() })
	user, err := NewUsersRepo(sqlDB).Create(ctx, "ordering-bench", "hash")
	if err != nil {
		b.Fatal(err)
	}
	data := json.RawMessage(`{"k":"` + strings.Repeat("x", 1<<20) + `"}`)
	if _, _, _, err := NewOrderingRepo(sqlDB).Apply(ctx, user.ID, 0, data); err != nil {
		b.Fatal(err)
	}
	repo := NewOrderingRepo(sqlDB)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		version, got, err := repo.Get(ctx, user.ID)
		if err != nil || version != 1 || len(got) != len(data) {
			b.Fatalf("version=%d len=%d err=%v", version, len(got), err)
		}
	}
}
