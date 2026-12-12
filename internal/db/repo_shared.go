package db

import "context"

// folderSubtreeCTE seleziona root e tutti i suoi discendenti. UNION (non
// UNION ALL) termina anche con cicli storici. Parametri: rootID, userID.
const folderSubtreeCTE = `WITH RECURSIVE sub(id) AS (
			SELECT ?
			UNION
			SELECT f.id FROM folders f JOIN sub s ON f.user_id = ? AND f.parent_id = s.id
		) SELECT id FROM sub`

// purgeBatchSize è quanti tombstone cancellare per transazione. Un unico
// DELETE sull'intero arretrato terrebbe l'unica connessione (e il lock di
// scrittura) per minuti, bloccando l'API; a lotti la connessione torna al
// pool tra un lotto e l'altro e i waiter vengono serviti. Ogni lotto è una
// transazione implicita autonoma: se il ctx scade il progresso resta.
const purgeBatchSize = 1000

// purgeExpiredTombstones è la parte SQL comune a NotesRepo, FoldersRepo e
// AttachmentsRepo: le tabelle hanno le stesse colonne deleted_at/synced_at,
// quindi la regola di scadenza non va duplicata. Il nome tabella è sempre una
// costante interna al package, mai input dell'utente.
// Restituisce il totale cancellato anche in caso di errore, così il chiamante
// può sapere se il giro ha comunque fatto progresso.
func purgeExpiredTombstones(ctx context.Context, d execer, table string, olderThan int64) (int64, error) {
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		res, err := d.ExecContext(ctx,
			`DELETE FROM `+table+` WHERE rowid IN (
				SELECT rowid FROM `+table+`
				WHERE deleted_at IS NOT NULL AND synced_at < ?
				LIMIT ?)`,
			olderThan, purgeBatchSize,
		)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < purgeBatchSize {
			return total, nil
		}
	}
}

// touchSynced è la parte SQL comune a NotesRepo e FoldersRepo: ri-consegna una
// riga che ha vinto il confronto LWW senza modificarne il contenuto.
func touchSynced(ctx context.Context, d execer, table, userID, id string, syncedAt int64) error {
	_, err := d.ExecContext(ctx,
		`UPDATE `+table+` SET synced_at = ? WHERE id = ? AND user_id = ?`,
		syncedAt, id, userID,
	)
	return err
}
