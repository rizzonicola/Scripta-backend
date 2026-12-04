package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func createLegacyCompositePKDB(t *testing.T, path string, includeOrphans bool) *sql.DB {
	t.Helper()
	raw, err := sql.Open("libsql", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	raw.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = raw.Close() })

	statements := []string{
		`PRAGMA foreign_keys = OFF`,
		`CREATE TABLE users (
			id                TEXT PRIMARY KEY,
			username          TEXT NOT NULL UNIQUE,
			password_hash     TEXT NOT NULL,
			created_at        INTEGER NOT NULL,
			blocked_at        INTEGER,
			rate_limit_exempt INTEGER NOT NULL DEFAULT 0,
			password_version INTEGER NOT NULL DEFAULT 1
		)`,
		`CREATE TABLE folders (
			id         TEXT PRIMARY KEY,
			user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			name       TEXT NOT NULL,
			parent_id  TEXT,
			updated_at INTEGER NOT NULL,
			synced_at  INTEGER NOT NULL DEFAULT 0,
			deleted_at INTEGER
		)`,
		`CREATE TABLE notes (
			id          TEXT PRIMARY KEY,
			user_id     TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			title       TEXT NOT NULL DEFAULT '',
			content     TEXT NOT NULL DEFAULT '',
			folder_id   TEXT,
			is_favorite INTEGER NOT NULL DEFAULT 0,
			is_pinned   INTEGER NOT NULL DEFAULT 0,
			order_index INTEGER NOT NULL DEFAULT 0,
			created_at  INTEGER NOT NULL DEFAULT 0,
			updated_at  INTEGER NOT NULL,
			synced_at   INTEGER NOT NULL DEFAULT 0,
			deleted_at  INTEGER
		)`,
		`INSERT INTO users(id, username, password_hash, created_at) VALUES ('u1', 'mario', 'hash', 1)`,
		`INSERT INTO folders(id, user_id, name, updated_at, synced_at) VALUES ('f1', 'u1', 'Folder valida', 10, 11)`,
		`INSERT INTO notes(id, user_id, title, content, folder_id, created_at, updated_at, synced_at)
		 VALUES ('n1', 'u1', 'Nota valida', 'contenuto valido', 'f1', 5, 10, 12)`,
	}
	if includeOrphans {
		statements = append(statements,
			`INSERT INTO folders(id, user_id, name, updated_at, synced_at, deleted_at)
			 VALUES ('f-orphan', 'deleted-user', 'Folder legacy', 20, 21, NULL)`,
			`INSERT INTO notes(id, user_id, title, content, folder_id, is_favorite, is_pinned, order_index, created_at, updated_at, synced_at, deleted_at)
			 VALUES ('n-orphan', 'deleted-user', 'Nota legacy', 'contenuto da preservare', 'f-orphan', 1, 1, 7, 6, 20, 22, NULL)`,
		)
	}
	for _, statement := range statements {
		if _, err := raw.ExecContext(context.Background(), statement); err != nil {
			t.Fatalf("preparazione schema storico: %v\nSQL: %s", err, statement)
		}
	}
	return raw
}

func TestMigrateCompositePrimaryKeysArchivesOrphanRowsWithoutForeignKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-orphans.db")
	raw := createLegacyCompositePKDB(t, path, true)
	// Una tabella con il nome predefinito non deve essere sovrascritta.
	if _, err := raw.Exec(`CREATE TABLE NOTES_ORPHANS_BACKUP (marker TEXT NOT NULL)`); err != nil {
		t.Fatalf("creazione tabella sentinella: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO notes_orphans_backup(marker) VALUES ('keep-me')`); err != nil {
		t.Fatalf("inserimento sentinella: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("chiusura DB storico: %v", err)
	}

	conn, err := Open(path)
	if err != nil {
		t.Fatalf("apertura dopo rebuild con righe orfane: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	var folders, notes int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM folders`).Scan(&folders); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(`SELECT COUNT(*) FROM notes`).Scan(&notes); err != nil {
		t.Fatal(err)
	}
	if folders != 1 || notes != 1 {
		t.Fatalf("righe attive dopo rebuild: folders=%d notes=%d, attese 1 e 1", folders, notes)
	}

	var folderName, noteTitle, noteContent, noteFolder string
	if err := conn.QueryRow(`SELECT name FROM folders WHERE user_id='u1' AND id='f1'`).Scan(&folderName); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(`SELECT title, content, folder_id FROM notes WHERE user_id='u1' AND id='n1'`).Scan(&noteTitle, &noteContent, &noteFolder); err != nil {
		t.Fatal(err)
	}
	if folderName != "Folder valida" || noteTitle != "Nota valida" || noteContent != "contenuto valido" || noteFolder != "f1" {
		t.Fatalf("dati validi alterati: folder=%q note=(%q,%q,%q)", folderName, noteTitle, noteContent, noteFolder)
	}

	var marker string
	if err := conn.QueryRow(`SELECT marker FROM notes_orphans_backup`).Scan(&marker); err != nil {
		t.Fatalf("tabella preesistente sovrascritta: %v", err)
	}
	if marker != "keep-me" {
		t.Fatalf("sentinella preesistente alterata: %q", marker)
	}

	var archivedFolder, archivedParent sql.NullString
	var archivedFolderUpdatedAt, archivedFolderSyncedAt sql.NullInt64
	var archivedFolderDeletedAt sql.NullInt64
	if err := conn.QueryRow(`SELECT name, parent_id, updated_at, synced_at, deleted_at
		FROM folders_orphans_backup WHERE user_id='deleted-user' AND id='f-orphan'`).Scan(
		&archivedFolder, &archivedParent, &archivedFolderUpdatedAt, &archivedFolderSyncedAt, &archivedFolderDeletedAt); err != nil {
		t.Fatalf("cartella orfana non archiviata: %v", err)
	}
	var archivedTitle, archivedContent, archivedFolderID string
	var archivedFavorite, archivedPinned, archivedOrder, archivedCreatedAt int
	var archivedUpdatedAt, archivedSyncedAt int64
	var archivedDeletedAt sql.NullInt64
	if err := conn.QueryRow(`SELECT title, content, folder_id, is_favorite, is_pinned, order_index,
		created_at, updated_at, synced_at, deleted_at
		FROM notes_orphans_backup_2 WHERE user_id='deleted-user' AND id='n-orphan'`).Scan(
		&archivedTitle, &archivedContent, &archivedFolderID, &archivedFavorite, &archivedPinned,
		&archivedOrder, &archivedCreatedAt, &archivedUpdatedAt, &archivedSyncedAt, &archivedDeletedAt); err != nil {
		t.Fatalf("nota orfana non archiviata: %v", err)
	}
	if archivedFolder.String != "Folder legacy" || archivedParent.Valid || archivedFolderUpdatedAt.Int64 != 20 || archivedFolderSyncedAt.Int64 != 21 || archivedFolderDeletedAt.Valid {
		t.Fatalf("dati cartella orfana alterati: name=%q parent=%v updated=%d synced=%d deleted=%v", archivedFolder.String, archivedParent, archivedFolderUpdatedAt.Int64, archivedFolderSyncedAt.Int64, archivedFolderDeletedAt)
	}
	if archivedTitle != "Nota legacy" || archivedContent != "contenuto da preservare" || archivedFolderID != "f-orphan" ||
		archivedFavorite != 1 || archivedPinned != 1 || archivedOrder != 7 || archivedCreatedAt != 6 ||
		archivedUpdatedAt != 20 || archivedSyncedAt != 22 || archivedDeletedAt.Valid {
		t.Fatalf("dati nota orfana alterati: title=%q content=%q folder=%q favorite=%d pinned=%d order=%d created=%d updated=%d synced=%d deleted=%v",
			archivedTitle, archivedContent, archivedFolderID, archivedFavorite, archivedPinned, archivedOrder, archivedCreatedAt, archivedUpdatedAt, archivedSyncedAt, archivedDeletedAt)
	}

	for _, table := range []string{"folders_orphans_backup", "notes_orphans_backup_2"} {
		rows, err := conn.Query(`PRAGMA foreign_key_list(` + table + `)`)
		if err != nil {
			t.Fatalf("foreign_key_list(%s): %v", table, err)
		}
		if rows.Next() {
			_ = rows.Close()
			t.Fatalf("l'archivio %s non deve avere foreign key", table)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			t.Fatalf("foreign_key_list(%s): %v", table, err)
		}
		if err := rows.Close(); err != nil {
			t.Fatalf("close foreign_key_list(%s): %v", table, err)
		}
	}

	// Il secondo avvio non deve duplicare né spostare nuovamente gli archivi.
	if err := migrate(conn); err != nil {
		t.Fatalf("seconda migrazione: %v", err)
	}
	for _, check := range []struct {
		table string
		want  int
	}{
		{table: "folders_orphans_backup", want: 1},
		{table: "notes_orphans_backup_2", want: 1},
	} {
		var got int
		if err := conn.QueryRow(`SELECT COUNT(*) FROM ` + check.table).Scan(&got); err != nil {
			t.Fatalf("conteggio %s: %v", check.table, err)
		}
		if got != check.want {
			t.Fatalf("righe in %s=%d, attese %d", check.table, got, check.want)
		}
	}
}

func TestRebuildWithCompositePKRollsBackArchiveOnFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-rollback.db")
	raw := createLegacyCompositePKDB(t, path, true)
	if err := raw.Close(); err != nil {
		t.Fatalf("chiusura DB storico: %v", err)
	}

	conn, err := sql.Open("libsql", "file:"+path)
	if err != nil {
		t.Fatalf("open raw DB: %v", err)
	}
	conn.SetMaxOpenConns(1)
	defer conn.Close()

	spec := compositePKSpec{
		table:              "folders",
		columns:            "id, user_id, name, parent_id, updated_at, synced_at, deleted_at",
		create:             `CREATE TABLE folders__composite_pk (id TEXT, user_id TEXT NOT NULL REFERENCES users(id), name TEXT, parent_id TEXT, updated_at INTEGER, synced_at INTEGER, deleted_at INTEGER, PRIMARY KEY(user_id,id)) BROKEN`,
		orphanBackupCreate: `CREATE TABLE %s (id TEXT NOT NULL, user_id TEXT NOT NULL, name TEXT NOT NULL, parent_id TEXT, updated_at INTEGER NOT NULL, synced_at INTEGER NOT NULL DEFAULT 0, deleted_at INTEGER, PRIMARY KEY(user_id,id))`,
	}
	if err := rebuildWithCompositePK(conn, spec); err == nil {
		t.Fatal("rebuild con DDL non valida atteso fallire")
	}

	var orphanCount, tempCount, backupCount int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM folders WHERE id='f-orphan' AND user_id='deleted-user'`).Scan(&orphanCount); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='folders__composite_pk'`).Scan(&tempCount); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='folders_orphans_backup'`).Scan(&backupCount); err != nil {
		t.Fatal(err)
	}
	if orphanCount != 1 || tempCount != 0 || backupCount != 0 {
		t.Fatalf("rollback incompleto: orphan=%d temp=%d backup=%d", orphanCount, tempCount, backupCount)
	}
}
