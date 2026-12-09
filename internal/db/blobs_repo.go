package db

import (
	"context"
	"database/sql"

	"notes-server/internal/models"
)

// BlobsRepo gestisce indice dei file completati e sessioni di upload.
type BlobsRepo struct {
	db execer
}

func NewBlobsRepo(d execer) *BlobsRepo { return &BlobsRepo{db: d} }

// GetBlob è sempre limitato al namespace dell'utente.
func (r *BlobsRepo) GetBlob(ctx context.Context, userID, sha string) (*models.Blob, error) {
	var b models.Blob
	err := r.db.QueryRowContext(ctx,
		`SELECT user_id, sha256, mime, size_bytes, created_at FROM blobs WHERE user_id = ? AND sha256 = ?`, userID, sha,
	).Scan(&b.UserID, &b.SHA256, &b.Mime, &b.SizeBytes, &b.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

func (r *BlobsRepo) InsertBlob(ctx context.Context, b *models.Blob) error {
	_, err := r.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO blobs (user_id, sha256, size_bytes, mime, created_at) VALUES (?, ?, ?, ?, ?)`,
		b.UserID, b.SHA256, b.SizeBytes, b.Mime, b.CreatedAt)
	return err
}

// ReleaseUnreferenced elimina l'indice solo quando non resta alcun allegato attivo.
func (r *BlobsRepo) ReleaseUnreferenced(ctx context.Context, userID string, shas []string) ([]string, error) {
	var released []string
	for _, sha := range shas {
		res, err := r.db.ExecContext(ctx, `
			DELETE FROM blobs WHERE user_id = ? AND sha256 = ?
			AND NOT EXISTS (SELECT 1 FROM attachments WHERE user_id = ? AND sha256 = ? AND deleted_at IS NULL)`,
			userID, sha, userID, sha)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n == 1 {
			released = append(released, sha)
		}
	}
	return released, nil
}

func (r *BlobsRepo) ListOrphanBlobs(ctx context.Context, createdBefore int64, limit int) ([]models.Blob, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT b.user_id, b.sha256, b.size_bytes, b.mime, b.created_at FROM blobs b
		WHERE b.created_at < ? AND NOT EXISTS (
			SELECT 1 FROM attachments a WHERE a.user_id = b.user_id AND a.sha256 = b.sha256 AND a.deleted_at IS NULL
		) LIMIT ?`, createdBefore, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.Blob
	for rows.Next() {
		var b models.Blob
		if err := rows.Scan(&b.UserID, &b.SHA256, &b.SizeBytes, &b.Mime, &b.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (r *BlobsRepo) DeleteBlob(ctx context.Context, userID, sha string) error {
	_, err := r.db.ExecContext(ctx, `DELETE FROM blobs WHERE user_id = ? AND sha256 = ?`, userID, sha)
	return err
}

// DeleteBlobIfUnreferenced ripete il controllo dentro la stessa scrittura che elimina l'indice.
func (r *BlobsRepo) DeleteBlobIfUnreferenced(ctx context.Context, userID, sha string) (bool, error) {
	res, err := r.db.ExecContext(ctx, `
		DELETE FROM blobs WHERE user_id = ? AND sha256 = ?
		AND NOT EXISTS (SELECT 1 FROM attachments WHERE user_id = ? AND sha256 = ? AND deleted_at IS NULL)`,
		userID, sha, userID, sha)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

func (r *BlobsRepo) CreateUpload(ctx context.Context, u *models.BlobUpload) error {
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO blob_uploads (id, user_id, sha256, size_bytes, mime_hint, created_at, updated_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		u.ID, u.UserID, u.SHA256, u.SizeBytes, u.MimeHint, u.CreatedAt, u.UpdatedAt, u.ExpiresAt)
	return err
}

func (r *BlobsRepo) GetUpload(ctx context.Context, userID, id string) (*models.BlobUpload, error) {
	var u models.BlobUpload
	err := r.db.QueryRowContext(ctx,
		`SELECT id, user_id, sha256, size_bytes, mime_hint, created_at, updated_at, expires_at FROM blob_uploads WHERE user_id = ? AND id = ?`,
		userID, id).Scan(&u.ID, &u.UserID, &u.SHA256, &u.SizeBytes, &u.MimeHint, &u.CreatedAt, &u.UpdatedAt, &u.ExpiresAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (r *BlobsRepo) FindOpenUpload(ctx context.Context, userID, sha string, size, now int64) (*models.BlobUpload, error) {
	var u models.BlobUpload
	err := r.db.QueryRowContext(ctx, `
		SELECT id, user_id, sha256, size_bytes, mime_hint, created_at, updated_at, expires_at
		FROM blob_uploads WHERE user_id = ? AND sha256 = ? AND size_bytes = ? AND expires_at > ?
		ORDER BY created_at DESC LIMIT 1`, userID, sha, size, now,
	).Scan(&u.ID, &u.UserID, &u.SHA256, &u.SizeBytes, &u.MimeHint, &u.CreatedAt, &u.UpdatedAt, &u.ExpiresAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (r *BlobsRepo) TouchUpload(ctx context.Context, id string, updatedAt, expiresAt int64) error {
	_, err := r.db.ExecContext(ctx, `UPDATE blob_uploads SET updated_at = ?, expires_at = ? WHERE id = ?`, updatedAt, expiresAt, id)
	return err
}

func (r *BlobsRepo) DeleteUpload(ctx context.Context, id string) error {
	_, err := r.db.ExecContext(ctx, `DELETE FROM blob_uploads WHERE id = ?`, id)
	return err
}

func (r *BlobsRepo) CountOpenUploads(ctx context.Context, userID string, now int64) (int, error) {
	var count int
	err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM blob_uploads WHERE user_id = ? AND expires_at > ?`, userID, now).Scan(&count)
	return count, err
}

func (r *BlobsRepo) PendingUploadBytes(ctx context.Context, userID string, now int64) (int64, error) {
	var total int64
	err := r.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(size_bytes), 0) FROM blob_uploads WHERE user_id = ? AND expires_at > ?`, userID, now).Scan(&total)
	return total, err
}

func (r *BlobsRepo) ListExpiredUploads(ctx context.Context, now int64, limit int) ([]models.BlobUpload, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT id, user_id, sha256, size_bytes, mime_hint, created_at, updated_at, expires_at
		FROM blob_uploads WHERE expires_at <= ? ORDER BY expires_at ASC LIMIT ?`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.BlobUpload
	for rows.Next() {
		var u models.BlobUpload
		if err := rows.Scan(&u.ID, &u.UserID, &u.SHA256, &u.SizeBytes, &u.MimeHint, &u.CreatedAt, &u.UpdatedAt, &u.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ListExpiredUploadsForUser limita la pulizia delle sessioni scadute al tenant autenticato.
func (r *BlobsRepo) ListExpiredUploadsForUser(ctx context.Context, userID string, now int64, limit int) ([]models.BlobUpload, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT id, user_id, sha256, size_bytes, mime_hint, created_at, updated_at, expires_at
		FROM blob_uploads WHERE user_id = ? AND expires_at <= ? ORDER BY expires_at ASC LIMIT ?`, userID, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.BlobUpload
	for rows.Next() {
		var u models.BlobUpload
		if err := rows.Scan(&u.ID, &u.UserID, &u.SHA256, &u.SizeBytes, &u.MimeHint, &u.CreatedAt, &u.UpdatedAt, &u.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// UploadIDExists ricontrolla una sessione dopo l'acquisizione del lock del relativo file.
func (r *BlobsRepo) UploadIDExists(ctx context.Context, id string) (bool, error) {
	var exists int
	err := r.db.QueryRowContext(ctx, `SELECT 1 FROM blob_uploads WHERE id = ? LIMIT 1`, id).Scan(&exists)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

func (r *BlobsRepo) ListUploadIDs(ctx context.Context) (map[string]struct{}, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id FROM blob_uploads`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = struct{}{}
	}
	return ids, rows.Err()
}
