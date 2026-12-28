package db

import (
	"context"
	"database/sql"

	"notes-server/internal/models"
)

// AttachmentsRepo gestisce i metadati degli allegati, separati dai byte archiviati in blobs.
type AttachmentsRepo struct {
	db execer
}

func NewAttachmentsRepo(d execer) *AttachmentsRepo {
	return &AttachmentsRepo{db: d}
}

// attachmentColumns è la lista condivisa da Get e ListSyncedBetween: il CAST
// a BLOB deve restare identico nelle due letture.
const attachmentColumns = `id, user_id, CAST(name AS BLOB), folder_id, kind, mime, size_bytes, sha256, is_favorite, is_pinned, created_at, updated_at, synced_at, deleted_at`

// Get recupera una riga per utente, inclusi i tombstone.
func (r *AttachmentsRepo) Get(ctx context.Context, userID, id string) (*models.Attachment, error) {
	var a models.Attachment
	err := r.db.QueryRowContext(ctx,
		`SELECT `+attachmentColumns+`
		 FROM attachments WHERE user_id = ? AND id = ?`, userID, id,
	).Scan(&a.ID, &a.UserID, &a.Name, &a.FolderID, &a.Kind, &a.Mime, &a.SizeBytes, &a.SHA256,
		&a.IsFavorite, &a.IsPinned, &a.CreatedAt, &a.UpdatedAt, &a.SyncedAt, &a.DeletedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// UpsertLWW aggiorna la riga solo se il timestamp client non è più vecchio.
func (r *AttachmentsRepo) UpsertLWW(ctx context.Context, a *models.Attachment) (bool, error) {
	res, err := r.db.ExecContext(ctx, `
		INSERT INTO attachments (id, user_id, name, folder_id, kind, mime, size_bytes, sha256, is_favorite, is_pinned, created_at, updated_at, synced_at, deleted_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id, id) DO UPDATE SET
			name        = excluded.name,
			folder_id   = excluded.folder_id,
			kind        = excluded.kind,
			mime        = excluded.mime,
			size_bytes  = excluded.size_bytes,
			sha256      = excluded.sha256,
			is_favorite = excluded.is_favorite,
			is_pinned   = excluded.is_pinned,
			created_at  = excluded.created_at,
			updated_at  = excluded.updated_at,
			synced_at   = excluded.synced_at,
			deleted_at  = excluded.deleted_at
		WHERE excluded.updated_at >= attachments.updated_at
	`, a.ID, a.UserID, a.Name, a.FolderID, a.Kind, a.Mime, a.SizeBytes, a.SHA256,
		a.IsFavorite, a.IsPinned, a.CreatedAt, a.UpdatedAt, a.SyncedAt, a.DeletedAt)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// ForceSet applica un tombstone indipendentemente dal confronto LWW.
func (r *AttachmentsRepo) ForceSet(ctx context.Context, userID, id string, updatedAt, syncedAt, deletedAt int64) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE attachments SET name = '', updated_at = ?, synced_at = ?, deleted_at = ? WHERE id = ? AND user_id = ?`,
		updatedAt, syncedAt, deletedAt, id, userID)
	return err
}

// TouchSynced ri-consegna in pull una riga che ha perso il confronto LWW.
func (r *AttachmentsRepo) TouchSynced(ctx context.Context, userID, id string, syncedAt int64) error {
	return touchSynced(ctx, r.db, "attachments", userID, id, syncedAt)
}

// ListSyncedBetween restituisce le righe aggiornate nell'intervallo server (since, upTo].
func (r *AttachmentsRepo) ListSyncedBetween(ctx context.Context, userID string, since, upTo int64, includeTombstones bool) ([]models.Attachment, error) {
	// CAST a BLOB per name (testo scelto dall'utente): vedi
	// NotesRepo.ListSyncedBetween sul time-sniffing di go-libsql.
	query := `SELECT ` + attachmentColumns + `
		FROM attachments WHERE user_id = ? AND synced_at > ? AND synced_at <= ?`
	if !includeTombstones {
		query += ` AND deleted_at IS NULL`
	}
	query += ` ORDER BY synced_at ASC, id ASC`
	rows, err := r.db.QueryContext(ctx, query, userID, since, upTo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.Attachment
	for rows.Next() {
		var a models.Attachment
		if err := rows.Scan(&a.ID, &a.UserID, &a.Name, &a.FolderID, &a.Kind, &a.Mime, &a.SizeBytes, &a.SHA256,
			&a.IsFavorite, &a.IsPinned, &a.CreatedAt, &a.UpdatedAt, &a.SyncedAt, &a.DeletedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// cascadeFromDeletedFoldersSQL: CROSS JOIN fissa l'ordine. Si parte dalle
// cartelle cancellate in questa sync (insieme quasi sempre vuoto, indice
// idx_folders_synced) e si cerca l'allegato per cartella. Il JOIN libero,
// senza statistiche, partiva da attachments e scandiva tutti gli allegati
// dell'utente (misurato 6,4 ms su 20.000; con CROSS JOIN 0,001 ms).
const cascadeFromDeletedFoldersSQL = `
	SELECT a.rowid FROM folders f CROSS JOIN attachments a
	ON a.user_id = f.user_id AND a.folder_id = f.id
	WHERE f.user_id = ? AND f.synced_at = ? AND f.deleted_at IS NOT NULL
	AND a.deleted_at IS NULL`

// CascadeFromDeletedFolders tombstonizza gli allegati nelle cartelle cancellate in questa sync.
// Un solo UPDATE set-based (prima: una SELECT degli id più un ForceSet per
// allegato, N+1 statement dentro la transazione di scrittura). La sottoquery
// è la stessa di cascadeFromDeletedFoldersSQL, con lo stesso piano CROSS
// JOIN; semantica identica: name azzerato, updated_at = synced_at =
// deleted_at = now, solo righe ancora attive dell'utente.
func (r *AttachmentsRepo) CascadeFromDeletedFolders(ctx context.Context, userID string, now int64) (int, error) {
	res, err := r.db.ExecContext(ctx, `
		UPDATE attachments SET name = '', updated_at = ?, synced_at = ?, deleted_at = ?
		WHERE rowid IN (`+cascadeFromDeletedFoldersSQL+`)`,
		now, now, now, userID, now)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// TombstonedSHAsAt raccoglie gli hash cancellati nello stamp assegnato alla sync.
func (r *AttachmentsRepo) TombstonedSHAsAt(ctx context.Context, userID string, syncedAt int64) ([]string, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT DISTINCT sha256 FROM attachments WHERE user_id = ? AND deleted_at IS NOT NULL AND synced_at = ?`, userID, syncedAt)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var shas []string
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			return nil, err
		}
		shas = append(shas, sha)
	}
	return shas, rows.Err()
}

// NameBySHA restituisce il nome dell'allegato attivo più recentemente aggiornato.
func (r *AttachmentsRepo) NameBySHA(ctx context.Context, userID, sha string) (string, error) {
	var name string
	err := r.db.QueryRowContext(ctx,
		`SELECT CAST(name AS BLOB) FROM attachments WHERE user_id = ? AND sha256 = ? AND deleted_at IS NULL ORDER BY updated_at DESC LIMIT 1`,
		userID, sha).Scan(&name)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return name, err
}

// PurgeExpiredTombstones elimina i tombstone oltre la finestra di retention.
func (r *AttachmentsRepo) PurgeExpiredTombstones(ctx context.Context, olderThan int64) (int64, error) {
	return purgeExpiredTombstones(ctx, r.db, "attachments", olderThan)
}

// LWWState restituisce updated_at e stato tombstone della riga sul server,
// senza leggerne il contenuto. found=false se la riga non esiste per questo
// utente.
func (r *AttachmentsRepo) LWWState(ctx context.Context, userID, id string) (updatedAt int64, deleted, found bool, err error) {
	return lwwState(ctx, r.db, "attachments", userID, id)
}
