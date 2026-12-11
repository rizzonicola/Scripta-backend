package db

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func queryPlan(t *testing.T, conn *sql.DB, query string) string {
	t.Helper()
	rows, err := conn.Query(`EXPLAIN QUERY PLAN ` + query)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()
	var parts []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("scan piano: %v", err)
		}
		parts = append(parts, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("piano: %v", err)
	}
	return strings.Join(parts, " | ")
}

func TestSyncIndexesCoverOrderBy(t *testing.T) {
	conn, err := Open(filepath.Join(t.TempDir(), "pull.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	queries := map[string]string{
		"notes": `SELECT id, user_id, title, content, folder_id, is_favorite, is_pinned,
			order_index, created_at, updated_at, synced_at, deleted_at
			FROM notes WHERE user_id = 'u' AND synced_at > 0 AND synced_at <= 1
			AND deleted_at IS NULL ORDER BY synced_at ASC, id ASC`,
		"folders": `SELECT id, user_id, name, parent_id, updated_at, synced_at, deleted_at
			FROM folders WHERE user_id = 'u' AND synced_at > 0 AND synced_at <= 1
			AND deleted_at IS NULL ORDER BY synced_at ASC, id ASC`,
		"attachments": `SELECT id, user_id, name, folder_id, kind, mime, size_bytes, sha256,
			is_favorite, is_pinned, created_at, updated_at, synced_at, deleted_at
			FROM attachments WHERE user_id = 'u' AND synced_at > 0 AND synced_at <= 1
			AND deleted_at IS NULL ORDER BY synced_at ASC, id ASC`,
	}
	for name, query := range queries {
		if plan := queryPlan(t, conn, query); strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("pull %s: l'indice non copre ORDER BY synced_at, id: %s", name, plan)
		}
	}
}

func TestEnsureIndexColumnsRecreatesOldIndex(t *testing.T) {
	conn, err := sql.Open("libsql", "file:"+filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	conn.SetMaxOpenConns(1)

	if _, err := conn.Exec(`CREATE TABLE notes (user_id TEXT, synced_at INTEGER, id TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`CREATE INDEX idx_notes_synced ON notes(user_id, synced_at)`); err != nil {
		t.Fatal(err)
	}

	want := []string{"user_id", "synced_at", "id"}
	for i := 0; i < 2; i++ { // la seconda chiamata verifica l'idempotenza
		if err := ensureIndexColumns(conn, "idx_notes_synced", want, createNotesSyncedIndex); err != nil {
			t.Fatalf("giro %d: %v", i, err)
		}
		have, err := indexColumns(conn, "idx_notes_synced")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(have, want) {
			t.Fatalf("giro %d: colonne %v, attese %v", i, have, want)
		}
	}
}
