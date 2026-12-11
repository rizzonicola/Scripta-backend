package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestAccountStatusCacheInvalidatedByWrites(t *testing.T) {
	conn, err := Open(filepath.Join(t.TempDir(), "account-cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx := context.Background()
	repo := NewUsersRepo(conn)
	if repo.acct.ttl <= 0 {
		t.Fatal("la cache deve essere attiva di default")
	}
	user, err := repo.Create(ctx, "cache-user", "hash")
	if err != nil {
		t.Fatal(err)
	}
	other, err := repo.Create(ctx, "cache-other", "hash")
	if err != nil {
		t.Fatal(err)
	}

	// Prima lettura: popola la cache.
	if st, found, err := repo.GetAccountStatus(ctx, user.ID); err != nil || !found || st.Blocked {
		t.Fatalf("lettura iniziale: %+v %v %v", st, found, err)
	}
	// Scrittura grezza (bypassa il repository) + invalidazione esplicita.
	if _, err := conn.ExecContext(ctx, `UPDATE users SET storage_quota_bytes = 999 WHERE id = ?`, user.ID); err != nil {
		t.Fatal(err)
	}
	if st, _, err := repo.GetAccountStatus(ctx, user.ID); err != nil || st.StorageQuotaBytes != 0 {
		t.Fatalf("la cache avrebbe dovuto servire il valore vecchio: %+v %v", st, err)
	}
	repo.InvalidateAll()
	if st, _, err := repo.GetAccountStatus(ctx, user.ID); err != nil || st.StorageQuotaBytes != 999 {
		t.Fatalf("dopo invalidazione: %+v %v", st, err)
	}

	// Ogni scrittura del repository deve avere effetto immediato.
	if err := repo.SetBlocked(ctx, user.ID, true); err != nil {
		t.Fatal(err)
	}
	if st, _, err := repo.GetAccountStatus(ctx, user.ID); err != nil || !st.Blocked {
		t.Fatalf("blocco non immediato: %+v %v", st, err)
	}
	if err := repo.SetStorageQuota(ctx, user.ID, 1234); err != nil {
		t.Fatal(err)
	}
	if st, _, err := repo.GetAccountStatus(ctx, user.ID); err != nil || st.StorageQuotaBytes != 1234 {
		t.Fatalf("quota non immediata: %+v %v", st, err)
	}
	if err := repo.SetRateLimitExempt(ctx, user.ID, true); err != nil {
		t.Fatal(err)
	}
	if st, _, err := repo.GetAccountStatus(ctx, user.ID); err != nil || !st.RateLimitExempt {
		t.Fatalf("esenzione non immediata: %+v %v", st, err)
	}
	if err := repo.UpdatePassword(ctx, user.ID, "nuovo-hash"); err != nil {
		t.Fatal(err)
	}
	if st, _, err := repo.GetAccountStatus(ctx, user.ID); err != nil || st.PasswordVersion != 2 {
		t.Fatalf("versione password non immediata: %+v %v", st, err)
	}
	if err := repo.Delete(ctx, user.ID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := repo.GetAccountStatus(ctx, user.ID); err != nil || found {
		t.Fatalf("utente eliminato ancora trovato: found=%v err=%v", found, err)
	}
	// Un'altra istanza dello stesso repository vede l'invalidazione globale.
	if st, _, err := repo.GetAccountStatus(ctx, other.ID); err != nil || st.Blocked {
		t.Fatalf("altro utente: %+v %v", st, err)
	}
}

func TestAccountStatusCacheTTLZeroDisables(t *testing.T) {
	conn, err := Open(filepath.Join(t.TempDir(), "account-cache-off.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx := context.Background()
	repo := NewUsersRepo(conn)
	repo.SetAccountCacheTTL(0)
	user, err := repo.Create(ctx, "cache-off", "hash")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.GetAccountStatus(ctx, user.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE users SET storage_quota_bytes = 42 WHERE id = ?`, user.ID); err != nil {
		t.Fatal(err)
	}
	if st, _, err := repo.GetAccountStatus(ctx, user.ID); err != nil || st.StorageQuotaBytes != 42 {
		t.Fatalf("TTL 0 deve leggere sempre dal DB: %+v %v", st, err)
	}
}

func TestServerSettingsCacheInvalidatedAcrossInstances(t *testing.T) {
	conn, err := Open(filepath.Join(t.TempDir(), "settings-cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx := context.Background()
	reader := NewServerSettingsRepo(conn)
	writer := NewServerSettingsRepo(conn)
	if s, err := reader.Get(ctx); err != nil || !s.UserRateLimitEnabled {
		t.Fatalf("default: %+v %v", s, err)
	}
	if err := writer.SetUserRateLimitEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	if s, err := reader.Get(ctx); err != nil || s.UserRateLimitEnabled {
		t.Fatalf("toggle non visibile: %+v %v", s, err)
	}
	// Il TTL resta una finestra breve e limitata.
	if d := reader.ttl; d <= 0 || d > 5*time.Second {
		t.Fatalf("ttl impostazioni inatteso: %s", d)
	}
}

func benchmarkAccountStatus(b *testing.B, ttl time.Duration) {
	conn, err := Open(filepath.Join(b.TempDir(), "account-cache-bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = conn.Close() })
	ctx := context.Background()
	repo := NewUsersRepo(conn)
	repo.SetAccountCacheTTL(ttl)
	user, err := repo.Create(ctx, "cache-bench", "hash")
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := repo.GetAccountStatus(ctx, user.ID); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAccountStatusCached(b *testing.B)   { benchmarkAccountStatus(b, 5*time.Second) }
func BenchmarkAccountStatusUncached(b *testing.B) { benchmarkAccountStatus(b, 0) }
