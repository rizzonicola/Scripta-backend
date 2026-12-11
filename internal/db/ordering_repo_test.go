package db

import (
	"context"
	"path/filepath"
	"testing"
)

// TestOrderingGetValidatesPerVersion: json.Valid può essere saltato solo per
// una versione già validata. Un blob corrotto non deve essere memorizzato
// come valido, e un cambio di versione deve forzare una nuova validazione
// (SCR-21.C).
func TestOrderingGetValidatesPerVersion(t *testing.T) {
	ctx := context.Background()
	sqlDB, err := Open(filepath.Join(t.TempDir(), "ordering.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	user, err := NewUsersRepo(sqlDB).Create(ctx, "ordering", "hash")
	if err != nil {
		t.Fatal(err)
	}
	repo := NewOrderingRepo(sqlDB)

	if _, err := sqlDB.Exec(
		`INSERT INTO user_ordering (user_id, ordering_json, version) VALUES (?, 'not-json', 1)`,
		user.ID); err != nil {
		t.Fatal(err)
	}
	version, data, err := repo.Get(ctx, user.ID)
	if err != nil || version != 1 || string(data) != "{}" {
		t.Fatalf("corruzione non sanata: version=%d data=%s err=%v", version, data, err)
	}

	// Stessa versione, ora valida: la validazione deve rieseguirsi (la
	// versione corrotta non è finita in cache).
	if _, err := sqlDB.Exec(
		`UPDATE user_ordering SET ordering_json = '{"a":1}' WHERE user_id = ?`, user.ID); err != nil {
		t.Fatal(err)
	}
	if _, data, err = repo.Get(ctx, user.ID); err != nil || string(data) != `{"a":1}` {
		t.Fatalf("dato valido non restituito: data=%s err=%v", data, err)
	}

	// Cache calda per la versione 1; una nuova versione corrotta deve essere
	// validata di nuovo e sanata.
	if _, err := sqlDB.Exec(
		`UPDATE user_ordering SET ordering_json = 'not-json', version = 2 WHERE user_id = ?`, user.ID); err != nil {
		t.Fatal(err)
	}
	if version, data, err = repo.Get(ctx, user.ID); err != nil || version != 2 || string(data) != "{}" {
		t.Fatalf("corruzione a versione nuova non sanata: version=%d data=%s err=%v", version, data, err)
	}
}
