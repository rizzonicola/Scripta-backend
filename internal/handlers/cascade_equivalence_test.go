package handlers

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"notes-server/internal/db"
	"notes-server/internal/models"
)

// cascadeSoftDeleteFolderLegacy è l'implementazione precedente (visita in
// ampiezza con una SELECT e una UPDATE per nota), tenuta qui per il test di
// equivalenza richiesto da SCR-10.
func cascadeSoftDeleteFolderLegacy(ctx context.Context, sqlDB *sql.DB, userID, rootFolderID string, now int64) error {
	queue := []string{rootFolderID}
	visited := map[string]struct{}{rootFolderID: {}}

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		rows, err := sqlDB.QueryContext(ctx,
			`SELECT id FROM notes WHERE user_id = ? AND folder_id = ? AND deleted_at IS NULL`,
			userID, current)
		if err != nil {
			return err
		}
		var noteIDs []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			noteIDs = append(noteIDs, id)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, id := range noteIDs {
			if _, err := sqlDB.ExecContext(ctx,
				`UPDATE notes SET title = '', content = '', updated_at = ?, synced_at = ?, deleted_at = ? WHERE id = ? AND user_id = ?`,
				now, now, now, id, userID); err != nil {
				return err
			}
		}

		rows, err = sqlDB.QueryContext(ctx,
			`SELECT id, deleted_at IS NULL FROM folders WHERE user_id = ? AND parent_id = ?`,
			userID, current)
		if err != nil {
			return err
		}
		type child struct {
			id     string
			active bool
		}
		var children []child
		for rows.Next() {
			var c child
			var active int
			if err := rows.Scan(&c.id, &active); err != nil {
				rows.Close()
				return err
			}
			c.active = active == 1
			children = append(children, c)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, c := range children {
			if _, seen := visited[c.id]; seen {
				continue
			}
			visited[c.id] = struct{}{}
			if c.active {
				if _, err := sqlDB.ExecContext(ctx,
					`UPDATE folders SET updated_at = ?, synced_at = ?, deleted_at = ? WHERE id = ? AND user_id = ?`,
					now, now, now, c.id, userID); err != nil {
					return err
				}
			}
			queue = append(queue, c.id)
		}
	}
	return nil
}

// seedCascadeFixture crea un albero con un ramo già tombstonato che contiene
// discendenti attivi, note sparse a più livelli e righe che la cascata NON
// deve toccare (cartella tombstone, nota tombstone, nota senza cartella).
func seedCascadeFixture(t *testing.T, sqlDB *sql.DB, userID string) {
	t.Helper()
	ctx := context.Background()
	folders := db.NewFoldersRepo(sqlDB)
	notes := db.NewNotesRepo(sqlDB)
	oldDeleted := int64(100)
	goneDeleted := int64(40)

	strPtr := func(s string) *string { return &s }
	folderRows := []*models.Folder{
		{ID: "a", UserID: userID, Name: "A", UpdatedAt: 300, SyncedAt: 300},
		{ID: "b", UserID: userID, Name: "B", ParentID: strPtr("a"), UpdatedAt: 300, SyncedAt: 300},
		{ID: "old", UserID: userID, Name: "Old", ParentID: strPtr("a"), UpdatedAt: 100, SyncedAt: 100, DeletedAt: &oldDeleted},
		{ID: "c", UserID: userID, Name: "C", ParentID: strPtr("old"), UpdatedAt: 300, SyncedAt: 300},
		{ID: "d", UserID: userID, Name: "D", ParentID: strPtr("c"), UpdatedAt: 300, SyncedAt: 300},
		{ID: "gone", UserID: userID, Name: "Gone", ParentID: strPtr("a"), UpdatedAt: 40, SyncedAt: 40, DeletedAt: &goneDeleted},
		{ID: "e", UserID: userID, Name: "E", UpdatedAt: 300, SyncedAt: 300},
	}
	for _, f := range folderRows {
		if _, err := folders.UpsertLWW(ctx, f); err != nil {
			t.Fatalf("upsert cartella %s: %v", f.ID, err)
		}
	}

	tomb := int64(20)
	noteRows := []*models.Note{
		{ID: "n-a", UserID: userID, Title: "A", Content: "testo-a", FolderID: strPtr("a"), UpdatedAt: 300, SyncedAt: 300},
		{ID: "n-b", UserID: userID, Title: "B", Content: "testo-b", FolderID: strPtr("b"), UpdatedAt: 300, SyncedAt: 300},
		{ID: "n-old", UserID: userID, Title: "Old", Content: "testo-old", FolderID: strPtr("old"), UpdatedAt: 300, SyncedAt: 300},
		{ID: "n-c", UserID: userID, Title: "C", Content: "testo-c", FolderID: strPtr("c"), UpdatedAt: 300, SyncedAt: 300},
		{ID: "n-d", UserID: userID, Title: "D", Content: "testo-d", FolderID: strPtr("d"), UpdatedAt: 300, SyncedAt: 300},
		{ID: "n-gone", UserID: userID, Title: "Gone", Content: "testo-gone", FolderID: strPtr("gone"), UpdatedAt: 300, SyncedAt: 300},
		{ID: "n-e", UserID: userID, Title: "E", Content: "testo-e", FolderID: strPtr("e"), UpdatedAt: 300, SyncedAt: 300},
		{ID: "n-tomb", UserID: userID, Title: "", Content: "", FolderID: strPtr("a"), UpdatedAt: 20, SyncedAt: 20, DeletedAt: &tomb},
		{ID: "n-nofolder", UserID: userID, Title: "Senza", Content: "testo-nil", UpdatedAt: 300, SyncedAt: 300},
	}
	for _, n := range noteRows {
		if _, err := notes.UpsertLWW(ctx, n); err != nil {
			t.Fatalf("upsert nota %s: %v", n.ID, err)
		}
	}
}

func dumpCascadeState(t *testing.T, sqlDB *sql.DB) string {
	t.Helper()
	var b strings.Builder
	rows, err := sqlDB.Query(`SELECT id, title, content, COALESCE(folder_id, '<nil>'), updated_at, synced_at, COALESCE(deleted_at, -1) FROM notes ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, title, content, folderID string
		var updatedAt, syncedAt, deletedAt int64
		if err := rows.Scan(&id, &title, &content, &folderID, &updatedAt, &syncedAt, &deletedAt); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "note %s %q %q %s %d %d %d\n", id, title, content, folderID, updatedAt, syncedAt, deletedAt)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	rows, err = sqlDB.Query(`SELECT id, name, COALESCE(parent_id, '<nil>'), updated_at, synced_at, COALESCE(deleted_at, -1) FROM folders ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, parentID string
		var updatedAt, syncedAt, deletedAt int64
		if err := rows.Scan(&id, &name, &parentID, &updatedAt, &syncedAt, &deletedAt); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "folder %s %q %s %d %d %d\n", id, name, parentID, updatedAt, syncedAt, deletedAt)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestCascadeSoftDeleteSetBasedMatchesLegacy(t *testing.T) {
	ctx := context.Background()

	legacyDB, legacyUser := newStampTestDB(t)
	seedCascadeFixture(t, legacyDB, legacyUser)
	if err := cascadeSoftDeleteFolderLegacy(ctx, legacyDB, legacyUser, "a", 500); err != nil {
		t.Fatalf("cascade legacy: %v", err)
	}

	newDB, newUser := newStampTestDB(t)
	seedCascadeFixture(t, newDB, newUser)
	if err := cascadeSoftDeleteFolder(ctx, db.NewFoldersRepo(newDB), db.NewNotesRepo(newDB), newUser, "a", 500); err != nil {
		t.Fatalf("cascade nuova: %v", err)
	}

	// Gli ID utente differiscono fra i due DB: normalizzali prima del diff.
	legacyDump := strings.ReplaceAll(dumpCascadeState(t, legacyDB), legacyUser, "<uid>")
	newDump := strings.ReplaceAll(dumpCascadeState(t, newDB), newUser, "<uid>")
	if legacyDump != newDump {
		t.Fatalf("stato diverso:\n--- legacy ---\n%s\n--- nuovo ---\n%s", legacyDump, newDump)
	}
}

func seedWideCascade(b *testing.B, sqlDB *sql.DB, userID string, noteCount int) {
	b.Helper()
	ctx := context.Background()
	folders := db.NewFoldersRepo(sqlDB)
	notes := db.NewNotesRepo(sqlDB)
	if _, err := folders.UpsertLWW(ctx, &models.Folder{ID: "root", UserID: userID, Name: "Root", UpdatedAt: 1, SyncedAt: 1}); err != nil {
		b.Fatal(err)
	}
	rootID := "root"
	for i := 0; i < noteCount; i++ {
		if _, err := notes.UpsertLWW(ctx, &models.Note{
			ID: fmt.Sprintf("n-%05d", i), UserID: userID, Title: "t", Content: "contenuto",
			FolderID: &rootID, UpdatedAt: 1, SyncedAt: 1,
		}); err != nil {
			b.Fatal(err)
		}
	}
}

func newCascadeBenchDB(b *testing.B) (*sql.DB, string) {
	b.Helper()
	sqlDB, err := db.Open(filepath.Join(b.TempDir(), "cascade.db"))
	if err != nil {
		b.Fatalf("open db: %v", err)
	}
	b.Cleanup(func() { _ = sqlDB.Close() })
	u, err := db.NewUsersRepo(sqlDB).Create(context.Background(), "bench", "hash")
	if err != nil {
		b.Fatalf("create user: %v", err)
	}
	return sqlDB, u.ID
}

func BenchmarkCascadeSoftDelete5000Notes(b *testing.B) {
	b.Run("legacy", func(b *testing.B) {
		sqlDB, userID := newCascadeBenchDB(b)
		seedWideCascade(b, sqlDB, userID, 5000)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := cascadeSoftDeleteFolderLegacy(context.Background(), sqlDB, userID, "root", 500); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("set-based", func(b *testing.B) {
		sqlDB, userID := newCascadeBenchDB(b)
		seedWideCascade(b, sqlDB, userID, 5000)
		folders := db.NewFoldersRepo(sqlDB)
		notes := db.NewNotesRepo(sqlDB)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := cascadeSoftDeleteFolder(context.Background(), folders, notes, userID, "root", 500); err != nil {
				b.Fatal(err)
			}
		}
	})
}
