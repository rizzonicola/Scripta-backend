package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"sync"
)

// OrderingRepo conserva il blob di posizionamento dell'account. Il server non
// interpreta il JSON: lo tratta come uno stato opaco e lo restituisce al
// client. Version implementa il controllo ottimistico: un push costruito su
// una versione superata viene ignorato (il client riceve lo stato corrente).
type OrderingRepo struct {
	db execer
}

// orderingValidated ricorda l'ULTIMA versione del blob per cui json.Valid è
// già passato: il controllo costa una scansione fino a 1 MiB a ogni sync, ma
// lo stesso (userID, version) non può cambiare contenuto nel percorso
// supportato (Apply/Reset incrementano sempre version). Un blob corrotto non
// viene mai memorizzato: continua a essere validato e sostituito con "{}".
//
// shortcut: le entry non vengono rimosse quando un utente viene cancellato
// (userID + int64, pochi byte); se il numero di account crescesse molto,
// aggiungere un limite di dimensione.
var orderingValidated sync.Map // userID -> int64

func NewOrderingRepo(d execer) *OrderingRepo {
	return &OrderingRepo{db: d}
}

// Get restituisce versione e blob correnti. Un account che non ha mai
// modificato il posizionamento parte da versione 0 e blob vuoto.
func (r *OrderingRepo) Get(ctx context.Context, userID string) (int64, json.RawMessage, error) {
	var version int64
	var raw string
	err := r.db.QueryRowContext(ctx,
		// CAST a BLOB: il blob può arrivare a 1 MiB e go-libsql, per ogni
		// colonna TEXT, tenta dieci parsing di data clonando il valore a ogni
		// fallimento (SCR-15).
		`SELECT version, CAST(ordering_json AS BLOB) FROM user_ordering WHERE user_id = ?`, userID,
	).Scan(&version, &raw)
	if err == sql.ErrNoRows {
		return 0, json.RawMessage("{}"), nil
	}
	if err != nil {
		return 0, nil, err
	}
	if v, ok := orderingValidated.Load(userID); !ok || v.(int64) != version {
		if !json.Valid([]byte(raw)) {
			raw = "{}"
		} else {
			orderingValidated.Store(userID, version)
		}
	}
	return version, json.RawMessage(raw), nil
}

// Apply scrive data solo se baseVersion è ancora quella corrente e
// restituisce SEMPRE versione e dati autoritativi risultanti (quelli appena
// scritti, o quelli correnti se il push è stato ignorato): il chiamante non
// deve rileggere il blob con una seconda Get (fino a 1 MiB per sync).
// applied dice se il push è stato accettato.
//
// La lettura preliminare è della sola versione: il blob corrente viene letto
// solo quando il push perde e va restituito com'è.
func (r *OrderingRepo) Apply(ctx context.Context, userID string, baseVersion int64, data json.RawMessage) (version int64, authoritative json.RawMessage, applied bool, err error) {
	var current int64
	err = r.db.QueryRowContext(ctx,
		`SELECT version FROM user_ordering WHERE user_id = ?`, userID).Scan(&current)
	if err == sql.ErrNoRows {
		current = 0
	} else if err != nil {
		return 0, nil, false, err
	}
	if baseVersion != current {
		version, authoritative, err := r.Get(ctx, userID)
		return version, authoritative, false, err
	}
	// Stessa sanificazione di Get: un blob non valido non viene conservato né
	// restituito (i client non saprebbero riserializzarlo).
	raw := string(data)
	if !json.Valid(data) {
		raw = "{}"
	}
	next := current + 1
	if _, err := r.db.ExecContext(ctx, `
		INSERT INTO user_ordering (user_id, ordering_json, version) VALUES (?, ?, ?)
		ON CONFLICT(user_id) DO UPDATE SET
			ordering_json = excluded.ordering_json,
			version = excluded.version`,
		userID, raw, next,
	); err != nil {
		return 0, nil, false, err
	}
	orderingValidated.Store(userID, next)
	return next, json.RawMessage(raw), true, nil
}

// Reset azzera il posizionamento dell'account e incrementa la versione, così
// ogni client applicherà lo stato vuoto alla prossima sync invece di
// ripristinare una copia locale rimasta indietro.
func (r *OrderingRepo) Reset(ctx context.Context, userID string) (int64, error) {
	// Solo la versione: leggere anche il blob (fino a 1 MiB) sarebbe sprecato.
	var version int64
	err := r.db.QueryRowContext(ctx,
		`SELECT version FROM user_ordering WHERE user_id = ?`, userID).Scan(&version)
	if err == sql.ErrNoRows {
		version = 0
	} else if err != nil {
		return 0, err
	}
	next := version + 1
	_, err = r.db.ExecContext(ctx, `
		INSERT INTO user_ordering (user_id, ordering_json, version) VALUES (?, '{}', ?)
		ON CONFLICT(user_id) DO UPDATE SET
			ordering_json = '{}',
			version = excluded.version`,
		userID, next,
	)
	if err != nil {
		return 0, err
	}
	return next, nil
}
