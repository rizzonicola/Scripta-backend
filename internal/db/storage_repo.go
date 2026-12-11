package db

import (
	"context"
	"database/sql"
	"fmt"
	"sync/atomic"
)

// usageUsesOctetLength indica se il motore SQLite del driver supporta
// octet_length (>= 3.43). È impostato una volta all'apertura: con il fallback
// la formula della quota resta corretta anche su binding più vecchi.
var usageUsesOctetLength atomic.Bool

// detectUsageFunctions verifica il supporto di octet_length sul motore reale.
func detectUsageFunctions(conn *sql.DB) {
	var n int64
	if err := conn.QueryRow(`SELECT octet_length('è')`).Scan(&n); err == nil && n == 2 {
		usageUsesOctetLength.Store(true)
	}
}

// storageRowOverheadBytes è una stima fissa del costo di una riga (record
// SQLite, indici, id e timestamp). Serve a impedire che la quota venga aggirata
// creando un numero illimitato di note/cartelle vuote o di tombstone: senza
// questa voce solo il testo sarebbe contato.
const storageRowOverheadBytes int64 = 256

// StorageRepo calcola lo spazio di sincronizzazione occupato da un account.
// Conta note, cartelle, blob completati e metadati degli allegati, tombstone inclusi.
// I contenuti delle note e i nomi degli allegati cancellati vengono azzerati; i blob
// vengono conteggiati per i byte effettivi più l'overhead fisso della riga.
type StorageRepo struct {
	db execer
}

func NewStorageRepo(d execer) *StorageRepo {
	return &StorageRepo{db: d}
}

// storageUsageSQL restituisce l'espressione SQL che calcola lo spazio occupato
// dall'account identificato da userIDExpr. Un solo posto in cui vive la
// formula: la usano sia Usage (singolo utente) sia UsersRepo.List (dashboard).
//
// Le colonne sono NOT NULL: octet_length sulla colonna nuda conta i byte UTF-8
// leggendoli dall'header del record, senza materializzare il contenuto. Cast e
// COALESCE attorno alla colonna annullano questo vantaggio (misurato ~6–7×).
// Il fallback per binding privi di octet_length è la vecchia formula.
func storageUsageSQL(userIDExpr string) string {
	if usageUsesOctetLength.Load() {
		return fmt.Sprintf(`
		COALESCE((SELECT SUM(
			%d + octet_length(title) + octet_length(content)
		) FROM notes WHERE notes.user_id = %s), 0) +
		COALESCE((SELECT SUM(
			%d + octet_length(name)
		) FROM folders WHERE folders.user_id = %s), 0) +
		COALESCE((SELECT octet_length(ordering_json)
			FROM user_ordering WHERE user_ordering.user_id = %s), 0) +
		COALESCE((SELECT SUM(%d + size_bytes) FROM blobs WHERE blobs.user_id = %s), 0) +
		COALESCE((SELECT SUM(
			%d + octet_length(name)
		) FROM attachments WHERE attachments.user_id = %s), 0)`,
			storageRowOverheadBytes, userIDExpr,
			storageRowOverheadBytes, userIDExpr,
			userIDExpr,
			storageRowOverheadBytes, userIDExpr,
			storageRowOverheadBytes, userIDExpr)
	}
	return storageUsageSQLLegacy(userIDExpr)
}

// storageUsageSQLLegacy è la formula precedente, tenuta per il fallback e per
// il test di equivalenza al byte.
func storageUsageSQLLegacy(userIDExpr string) string {
	return fmt.Sprintf(`
		COALESCE((SELECT SUM(
			%d +
			LENGTH(CAST(COALESCE(title, '') AS BLOB)) +
			LENGTH(CAST(COALESCE(content, '') AS BLOB))
		) FROM notes WHERE notes.user_id = %s), 0) +
		COALESCE((SELECT SUM(
			%d + LENGTH(CAST(COALESCE(name, '') AS BLOB))
		) FROM folders WHERE folders.user_id = %s), 0) +
		COALESCE((SELECT LENGTH(CAST(ordering_json AS BLOB))
			FROM user_ordering WHERE user_ordering.user_id = %s), 0) +
		COALESCE((SELECT SUM(%d + size_bytes) FROM blobs WHERE blobs.user_id = %s), 0) +
		COALESCE((SELECT SUM(
			%d + LENGTH(CAST(COALESCE(name, '') AS BLOB))
		) FROM attachments WHERE attachments.user_id = %s), 0)`,
		storageRowOverheadBytes, userIDExpr,
		storageRowOverheadBytes, userIDExpr,
		userIDExpr,
		storageRowOverheadBytes, userIDExpr,
		storageRowOverheadBytes, userIDExpr)
}

// Usage restituisce i byte di note, cartelle, ordering, blob completati e nomi
// degli allegati, più un overhead fisso per ogni riga conteggiata.
func (r *StorageRepo) Usage(ctx context.Context, userID string) (int64, error) {
	var usage int64
	err := r.db.QueryRowContext(ctx, `SELECT `+storageUsageSQL("?"), userID, userID, userID, userID, userID).Scan(&usage)
	return usage, err
}
