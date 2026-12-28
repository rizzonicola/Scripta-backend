package handlers

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math/rand"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"notes-server/internal/blobs"
	"notes-server/internal/db"
	"notes-server/internal/httpx"
	"notes-server/internal/middleware"
	"notes-server/internal/models"
)

// defaultMaxSyncBodyBytes è il tetto di default sulla dimensione del body di
// una richiesta di sync: un batch può legittimamente contenere molte note
// (il cui contenuto ora viaggia per intero nel payload, non più solo i
// metadati), quindi il limite resta ben più alto di login/settings, ma
// finito per evitare che un singolo payload possa esaurire la RAM del
// processo. Sovrascrivibile per-istanza tramite SYNC_MAX_BODY_BYTES.
const defaultMaxSyncBodyBytes = 64 << 20 // 64 MiB

// maxOrderingBytes è il tetto del blob di posizionamento (ordine cartelle,
// ordinamenti per vista, ordini manuali): pochi KB in pratica, ma un tetto
// esplicito impedisce che un client bacato usi la sync come archivio.
const maxOrderingBytes = 1 << 20 // 1 MiB

// DefaultSyncMemoryBudgetBytes limita la RAM complessiva dei body di sync in
// lettura/decodifica. Il vecchio semaforo a 2 slot veniva occupato durante
// l'invio del client (lento su rete mobile) e non distingueva una sync da
// pochi KB da una da 64 MiB: con un budget pesato in byte le sync piccole
// procedono in parallelo e i body grandi si serializzano da soli.
const DefaultSyncMemoryBudgetBytes int64 = 192 << 20 // 192 MiB

// syncMemFactor stima la RAM per byte di body: body grezzo + DTO decodificati
// (dopo SCR-05 il decoder non tiene più copie RawMessage intermedie).
const syncMemFactor int64 = 2

// syncBudgetWait è l'attesa massima del budget di memoria prima del 503
// retryable: meglio un retry esplicito che una connessione appesa.
var syncBudgetWait = 15 * time.Second

// Il body di una sync viene chiuso se il client non invia byte per
// syncBodyIdleTimeout, con un tetto assoluto per richiesta: un client lento
// ma continuo non è penalizzato, uno fermo libera subito budget e gate.
var (
	syncBodyIdleTimeout = 30 * time.Second
	syncBodyMaxDuration = 5 * time.Minute
)

// maxBeginTxRetries e beginTxBackoff regolano il retry di BeginTx quando il
// database segnala una contesa transitoria (SQLITE_BUSY / "database is
// locked"). È sicuro ritentare BeginTx perché, a differenza di un Commit,
// non ha ancora effettuato alcuna scrittura.
const maxBeginTxRetries = 3

var beginTxBackoff = [maxBeginTxRetries]time.Duration{20 * time.Millisecond, 60 * time.Millisecond, 150 * time.Millisecond}

// MaxClockSkew è la tolleranza massima accettata tra l'orologio del client e
// quello del server: un created_at/updated_at/deleted_at che supera "adesso +
// 5 minuti" non è una modifica reale ma un orologio sballato (o un tentativo
// di "bloccare" una riga per sempre: con LWW un timestamp nel futuro
// vincerebbe contro qualunque modifica legittima successiva). Il server lo
// CORREGGE riportandolo all'istante corrente del server.
const MaxClockSkew = 5 * time.Minute

// stampLease è di quanto l'high-water mark persistente supera lo stamp
// corrente (Y-04). Più è largo, più raramente si scrive su disco (al massimo
// una volta per lease, non a ogni sync); più è stretto, meno lo stamp «salta
// avanti» rispetto all'orologio dopo un riavvio. Un minuto è il valore
// proposto dal report.
const stampLease = 60 * time.Second

// Limiti di sanità sui campi ricevuti dal client.
const (
	maxIDLen     = 64
	maxNameLen   = 255
	maxTitleLen  = 1024
	maxBatchSize = 100000
)

// SyncHandler gestisce POST /api/v1/sync: l'unico endpoint necessario per
// tenere sincronizzati local-first client e server, con risoluzione dei
// conflitti Last-Write-Wins interamente ID-based. I metadati degli allegati
// viaggiano qui; i relativi byte restano fuori banda nello store blob.
type SyncHandler struct {
	SQLDB   *sql.DB
	Folders *db.FoldersRepo // bound a SQLDB (compatibilità; la pull usa una tx di lettura)
	Notes   *db.NotesRepo   // bound a SQLDB (compatibilità; la pull usa una tx di lettura)

	// MaxBodyBytes limita la dimensione del body accettato da Sync tramite
	// http.MaxBytesReader. Se zero, NewSyncHandler applica il default.
	MaxBodyBytes int64

	// Settings espone l'interruttore globale del rate limit per-utente.
	Settings *db.ServerSettingsRepo

	// UserLimiter è nil nei test/unità che non vogliono il limite; in
	// produzione buildRouter lo imposta sul limiter per-utente. Il tipo è
	// un'interfaccia per poterlo sostituire nei test senza timer reali.
	UserLimiter interface {
		Allow(userID string) bool
	}

	// userLocks serializza le richieste dello STESSO utente (sync e reset
	// dell'ordinamento) senza bloccare gli altri tenant. Il vecchio mutex
	// globale stampMu metteva in coda tutti gli utenti dietro il batch più
	// lento. L'ordinamento degli stamp tra utenti/processi resta garantito
	// dal lock di scrittura SQLite: reserveStampTx è la prima scrittura della
	// transazione.
	userLocks userLockSet

	// syncBudget limita la somma dei pesi dei body in volo (vedi
	// DefaultSyncMemoryBudgetBytes). Nil = nessun limite (solo per
	// test/istanze costruite a mano).
	syncBudget *byteBudget

	// clock è un gancio per i test (orologio finto). Nil = time.Now.
	clock func() time.Time

	// Allegati sono opt-in e restano disattivati nelle istanze costruite a mano.
	AttachmentsEnabled bool
	AttachmentMaxBytes int64
	BlobStore          *blobs.Store
	Caps               models.Caps
}

// userLockSet è una mutex keyed con refcount: la mappa contiene solo gli
// utenti con richieste in volo e viene ripulita quando l'ultima richiesta di
// un utente termina, quindi non cresce con il numero di account.
type userLockSet struct {
	mu    sync.Mutex
	locks map[string]*userLockEntry
}

type userLockEntry struct {
	ch   chan struct{} // capacità 1: funge da mutex acquisibile con ctx
	refs int
}

// acquire attende il lock dell'utente e restituisce la funzione di rilascio.
// Se ctx termina prima dell'acquisizione restituisce false: la richiesta è
// stata annullata e non deve consumare memoria né scritture.
func (s *userLockSet) acquire(ctx context.Context, key string) (func(), bool) {
	s.mu.Lock()
	if s.locks == nil {
		s.locks = make(map[string]*userLockEntry)
	}
	e := s.locks[key]
	if e == nil {
		e = &userLockEntry{ch: make(chan struct{}, 1)}
		s.locks[key] = e
	}
	e.refs++
	s.mu.Unlock()

	select {
	case e.ch <- struct{}{}:
		return func() { s.release(key, e) }, true
	case <-ctx.Done():
		s.dropRef(key, e)
		return nil, false
	}
}

func (s *userLockSet) release(key string, e *userLockEntry) {
	<-e.ch
	s.dropRef(key, e)
}

func (s *userLockSet) dropRef(key string, e *userLockEntry) {
	s.mu.Lock()
	e.refs--
	// refs == 0 implica che non ci sono né holder né waiter: l'entry può
	// essere rimossa. Una nuova acquire creerà un canale nuovo.
	if e.refs == 0 {
		delete(s.locks, key)
	}
	s.mu.Unlock()
}

// syncAdmission è il permesso di trattare un body di sync: gate per-utente
// (cap 1) più il peso nel budget globale di memoria. Release è idempotente e
// va chiamata PRIMA di scrivere la risposta, così un client lento non
// trattiene risorse.
type syncAdmission struct {
	release  func()
	budget   *byteBudget // lo stesso acquisito: il rilascio non deve rileggerlo
	memBytes int64
	once     sync.Once
}

func (a *syncAdmission) Release() {
	a.once.Do(func() {
		if a.budget != nil {
			a.budget.release(a.memBytes)
		}
		a.release()
	})
}

type admissionResult int

const (
	admissionGranted admissionResult = iota
	admissionCanceled
	admissionBusy
)

func (h *SyncHandler) admitSync(ctx context.Context, userID string, weight int64) (*syncAdmission, admissionResult) {
	release, ok := h.userLocks.acquire(ctx, userID)
	if !ok {
		return nil, admissionCanceled
	}
	a := &syncAdmission{release: release}
	budget := h.syncBudget
	if budget == nil {
		return a, admissionGranted
	}
	// Il gate per-utente è acquisito PRIMA del budget: una seconda richiesta
	// dello stesso utente aspetta senza occupare memoria.
	bctx, cancel := context.WithTimeout(ctx, syncBudgetWait)
	defer cancel()
	if !budget.acquire(bctx, weight) {
		a.Release()
		if ctx.Err() != nil {
			return nil, admissionCanceled
		}
		return nil, admissionBusy
	}
	a.budget = budget
	a.memBytes = weight
	return a, admissionGranted
}

// syncWeight stima la RAM necessaria per il body. Con ContentLength ignoto
// (chunked) usa il caso peggiore MaxBodyBytes; il peso non supera mai il
// budget, così un singolo body grande procede da solo invece di attendere
// per sempre.
func (h *SyncHandler) syncWeight(r *http.Request, maxBody int64) int64 {
	size := r.ContentLength
	if size < 0 || size > maxBody {
		size = maxBody
	}
	weight := size * syncMemFactor
	if h.syncBudget != nil && weight > h.syncBudget.capacity {
		weight = h.syncBudget.capacity
	}
	return weight
}

// caps conserva il comportamento storico dei test e dei chiamanti che
// costruiscono SyncHandler senza impostare esplicitamente le capability.
func (h *SyncHandler) caps() models.Caps {
	if h.Caps.Proto != 0 {
		return h.Caps
	}
	return models.ServerCaps
}

func NewSyncHandler(sqlDB *sql.DB) *SyncHandler {
	return &SyncHandler{
		SQLDB:        sqlDB,
		Folders:      db.NewFoldersRepo(sqlDB),
		Notes:        db.NewNotesRepo(sqlDB),
		Settings:     db.NewServerSettingsRepo(sqlDB),
		MaxBodyBytes: defaultMaxSyncBodyBytes,
		syncBudget:   newByteBudget(DefaultSyncMemoryBudgetBytes),
	}
}

// SetSyncMemoryBudget sostituisce il budget di memoria delle sync, in byte.
// Valori <= 0 lasciano il default.
func (h *SyncHandler) SetSyncMemoryBudget(bytes int64) {
	if bytes > 0 {
		h.syncBudget = newByteBudget(bytes)
	}
}

// isTransientBusyErr riconosce gli errori di contesa transitoria di SQLite/
// libSQL (SQLITE_BUSY, "database is locked", "database table is locked").
func isTransientBusyErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_busy")
}

// nowMillis è l'orologio di sistema in millisecondi (sostituibile nei test).
func (h *SyncHandler) nowMillis() int64 {
	if h.clock != nil {
		return h.clock().UnixMilli()
	}
	return time.Now().UnixMilli()
}

// reserveStampTx assegna lo stamp della sync corrente (Y-04) come PRIMA
// scrittura della transazione. DEVE essere chiamata con il lock per-utente
// acquisito e con tx già aperta.
//
// Perché dentro la transazione: l'allocazione solo in RAM non era sicura con
// più processi sullo stesso database. Due sync potevano ottenere stamp
// crescenti ma committare in ordine inverso; il cursore della sync committata
// per seconda «scavalcava» le righe della prima, che non venivano mai
// consegnate. Facendo dell'allocazione la prima scrittura del tx, il lock di
// scrittura SQLite serializza allocazione e commit: l'ordine degli stamp è
// l'ordine di commit.
//
// StampLastKey rende l'allocazione persistente: dopo un riavvio (anche con
// l'orologio di sistema indietro, step NTP o snapshot di VM/container) il
// prossimo stamp è sempre maggiore dell'ultimo emesso. Persistere
// MAX(synced_at) non basterebbe: lo stamp di una sync a vuoto non è scritto
// in nessuna riga. StampHWMKey resta un high-water mark con lease, esteso
// solo quando lo stamp lo raggiunge (al massimo una scrittura per
// stampLease), così l'invariante «stamp consegnato ≤ hwm persistito» vale
// anche per la riparazione dei cicli.
//
// Se una delle scritture fallisce la transazione viene annullata e nessuno
// stamp viene consegnato: il client riprova.
func (h *SyncHandler) reserveStampTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	state := db.NewSyncStateRepo(tx)
	stamp, hwm, hwmSet, err := state.AllocateStampAndHWM(ctx, h.nowMillis())
	if err != nil {
		return 0, err
	}
	if !hwmSet || stamp >= hwm {
		if err := state.SetMaxInt(ctx, db.StampHWMKey, stamp+stampLease.Milliseconds()); err != nil {
			return 0, err
		}
	}
	return stamp, nil
}

// clampClientTime corregge un timestamp del client: mai nel futuro oltre
// MaxClockSkew, mai <= 0. Restituisce anche se è stato modificato.
func clampClientTime(ts, serverNow int64) (int64, bool) {
	if ts <= 0 {
		return serverNow, true
	}
	if ts > serverNow+MaxClockSkew.Milliseconds() {
		return serverNow, true
	}
	return ts, false
}

// normalizeNoteTimestamps applica le regole di createdAt/updatedAt ricevuti
// dal client: timestamp non plausibili vengono riportati a serverNow e
// createdAt non può mai superare updatedAt.
func normalizeNoteTimestamps(createdAt, updatedAt, serverNow int64) (int64, int64) {
	updated, _ := clampClientTime(updatedAt, serverNow)
	created, _ := clampClientTime(createdAt, serverNow)
	if created > updated {
		created = updated
	}
	return created, updated
}

// normalizeUpdatedDeleted valida e corregge updated_at/deleted_at di un
// record in push. Regole:
//   - deleted_at presente ma <= 0: rifiuto invalid_updated_at (un tombstone
//     senza istante di cancellazione non è interpretabile);
//   - record attivo con updated_at <= 0 (assente): rifiuto
//     invalid_updated_at. Prima veniva promosso a "adesso" e vinceva il LWW
//     contro qualunque versione legittima;
//   - tombstone con updated_at <= 0 ma deleted_at valido (record legacy
//     sporco): updated_at = deleted_at, così la cancellazione resta
//     applicabile invece di bloccare l'intero batch;
//   - timestamp futuri oltre MaxClockSkew: riportati a serverNow.
func normalizeUpdatedDeleted(updatedAt int64, deletedAt *int64, serverNow int64) (int64, *int64, string) {
	if deletedAt != nil {
		if *deletedAt <= 0 {
			return 0, nil, "invalid_updated_at"
		}
		d, _ := clampClientTime(*deletedAt, serverNow)
		if updatedAt <= 0 {
			return d, &d, ""
		}
		updated, _ := clampClientTime(updatedAt, serverNow)
		return updated, &d, ""
	}
	if updatedAt <= 0 {
		return 0, nil, "invalid_updated_at"
	}
	updated, _ := clampClientTime(updatedAt, serverNow)
	return updated, nil, ""
}

// sanitizeCreatedAt ricava created_at per un tombstone legacy con
// created_at <= 0 (o assente): la cancellazione non deve essere bloccata da
// un campo che per un tombstone non serve più a nessuno. Per i record attivi
// created_at resta obbligatorio e viene rifiutato dal chiamante.
func sanitizeCreatedAt(createdAt, updatedAt int64, deletedAt *int64, serverNow int64) int64 {
	if createdAt <= 0 && deletedAt != nil {
		createdAt = updatedAt
		if *deletedAt > createdAt {
			createdAt = *deletedAt
		}
	}
	created, _ := normalizeNoteTimestamps(createdAt, updatedAt, serverNow)
	return created
}

// rejectedID è l'ID da restituire nel 422: INTERO se è un ID valido (il
// client deve poter individuare il record da riparare: troncare a 32 byte
// mutilava gli UUID da 36), troncato solo per ID invalidi, che possono
// essere arbitrariamente lunghi e non identificano nessun record reale.
func rejectedID(id string) string {
	if validID(id) {
		return id
	}
	return truncateForLog(id)
}

// lwwTouchRepo è il minimo che serve per ri-consegnare una versione
// vincente: stato LWW sul server + touch del cursore di pull.
type lwwTouchRepo interface {
	LWWState(ctx context.Context, userID, id string) (updatedAt int64, deleted, found bool, err error)
	TouchSynced(ctx context.Context, userID, id string, syncedAt int64) error
}

// touchIfLWWLoser verifica se sul server esiste già una versione con
// updated_at maggiore di quello (già corretto) del client: in quel caso il
// push ha perso il LWW, la versione vincente viene ri-consegnata nella pull
// (TouchSynced) e il record NON deve far rifiutare l'intero batch per un
// problema (blob mancante, cartella inesistente o tombstone, ...) che
// riguarda solo la copia perdente. Restituisce true se era un perdente.
func touchIfLWWLoser(ctx context.Context, repo lwwTouchRepo, userID, id string, clientUpdatedAt, now int64) (bool, error) {
	serverUpdatedAt, _, found, err := repo.LWWState(ctx, userID, id)
	if err != nil || !found || serverUpdatedAt <= clientUpdatedAt {
		return false, err
	}
	if err := repo.TouchSynced(ctx, userID, id, now); err != nil {
		return false, err
	}
	return true, nil
}

// folderStateCache memoizza, per la durata di un batch, esistenza e stato
// tombstone delle cartelle referenziate da note/allegati: le cartelle del
// batch sono già state applicate e note/allegati non le modificano, quindi
// lo stato non cambia durante il batch.
type folderStateCache struct {
	repo   *db.FoldersRepo
	userID string
	states map[string]folderState
}

type folderState struct {
	found   bool
	deleted bool
}

func newFolderStateCache(repo *db.FoldersRepo, userID string) *folderStateCache {
	return &folderStateCache{repo: repo, userID: userID, states: make(map[string]folderState)}
}

func (c *folderStateCache) lookup(ctx context.Context, folderID string) (folderState, error) {
	if state, ok := c.states[folderID]; ok {
		return state, nil
	}
	_, deleted, found, err := c.repo.LWWState(ctx, c.userID, folderID)
	if err != nil {
		return folderState{}, err
	}
	state := folderState{found: found, deleted: deleted}
	c.states[folderID] = state
	return state, nil
}

func validID(id string) bool {
	if id == "" || len(id) > maxIDLen {
		return false
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// rateLimitApplies decide se la richiesta deve consumare il budget del limiter
// per-utente. L'esenzione per-utente ha precedenza sul toggle globale, così
// un amministratore può disattivare il limite per un singolo client senza
// spegnerlo per tutti. Se la lettura del toggle fallisce si assume ATTIVO:
// il rate limit è una difesa aggiuntiva e un errore DB non deve trasformarsi
// in un bypass silenzioso.
func (h *SyncHandler) rateLimitApplies(ctx context.Context) bool {
	if status, ok := middleware.AccountStatusFromContext(ctx); ok && status.RateLimitExempt {
		return false
	}
	if h.Settings == nil {
		return true
	}
	settings, err := h.Settings.Get(ctx)
	if err != nil {
		log.Printf("lettura impostazioni rate limit: %v", err)
		return true
	}
	return settings.UserRateLimitEnabled
}

// authorizeSyncRequest valida metodo, autenticazione e budget di rate limit
// comuni a tutte le scritture della sync. Restituisce false quando ha già
// scritto la risposta di errore.
func (h *SyncHandler) authorizeSyncRequest(w http.ResponseWriter, r *http.Request) (string, bool) {
	if r.Method != http.MethodPost {
		httpx.WriteError(w, http.StatusMethodNotAllowed, "metodo non consentito")
		return "", false
	}
	userID, ok := middleware.UserIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "utente non autenticato")
		return "", false
	}
	if h.UserLimiter != nil && h.rateLimitApplies(r.Context()) && !h.UserLimiter.Allow(userID) {
		w.Header().Set("Retry-After", "1")
		httpx.WriteErrorCode(w, http.StatusTooManyRequests,
			"troppe richieste di sincronizzazione, riprova tra poco", "rate_limited")
		return "", false
	}
	return userID, true
}

// Sync gestisce POST /api/v1/sync applicando il protocollo Delta Sync
// Push/Pull con risoluzione dei conflitti Last-Write-Wins:
//
//  1. PUSH: ogni cartella/nota inviata dal client viene applicata con un
//     UPSERT SQL condizionato (vedi FoldersRepo.UpsertLWW / NotesRepo.
//     UpsertLWW): l'aggiornamento ha effetto solo se updated_at del client è
//     >= di quello già memorizzato, altrimenti la riga resta quella (più
//     recente) del server. Nessun lock applicativo è necessario: la
//     condizione è valutata atomicamente dal motore SQL stesso.
//  2. CASCATA: per ogni cartella il cui stato risultante (dopo l'upsert) è
//     "cancellata", il server propaga ricorsivamente la cancellazione a
//     tutte le sottocartelle e note ancora attive al suo interno. Questo è
//     indipendente da cosa abbia effettivamente inviato il client: anche un
//     client "storico" che cancellasse solo la cartella radice otterrebbe
//     comunque una cascata coerente lato server.
//  3. PULL: il server restituisce tutte le cartelle e note dell'utente con
//     synced_at (stamp SERVER monotono, NON l'updated_at del client) nell'
//     intervallo (last_synced_at, server_time]. Poiché questa query viene
//     eseguita DOPO aver applicato push e cascata, include sia le modifiche
//     remote di altri dispositivi sia l'esito (accettato o "server wins") di
//     ciò che il client ha appena inviato.
//  4. TIMESTAMP: created_at/updated_at/deleted_at del client oltre "adesso +
//     5 min" (MaxClockSkew) vengono riportati all'ora del server. created_at
//     non può superare updated_at; updated_at serve SOLO alla risoluzione LWW,
//     mai come cursore.
//  5. RIFIUTI: un record con parent_id/folder_id non valido causa un 422
//     esplicito con l'elenco dei record rifiutati e il ROLLBACK dell'intero
//     batch: il client non riceve server_time e non avanza il cursore.
//
// L'intero push (incluse le cascate) avviene dentro un'unica transazione
// esplicita: un solo fsync a fine batch (con synchronous=FULL + WAL) e
// atomicità sui metadati dell'intera richiesta.
func (h *SyncHandler) Sync(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.authorizeSyncRequest(w, r)
	if !ok {
		return
	}
	ctx := r.Context()

	maxBody := h.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = defaultMaxSyncBodyBytes
	}

	// Ammissione: una sola richiesta per utente (gate) e un budget globale
	// pesato in byte. Il gate impedisce a un tenant di occupare tutto il
	// budget con richieste concorrenti; il peso fa sì che una sync piccola
	// non aspetti dietro un body grande di un altro utente.
	admission, admissionState := h.admitSync(ctx, userID, h.syncWeight(r, maxBody))
	switch admissionState {
	case admissionBusy:
		w.Header().Set("Retry-After", "1")
		httpx.WriteError(w, http.StatusServiceUnavailable, "database temporaneamente occupato, riprovare")
		return
	case admissionCanceled:
		return
	}
	defer admission.Release()

	r.Body = newIdleDeadlineBody(w, r.Body, syncBodyIdleTimeout, syncBodyMaxDuration)
	req, ok := decodeSyncRequest(w, r, maxBody)
	if !ok {
		return
	}
	if len(req.Folders)+len(req.Notes)+len(req.Attachments) > maxBatchSize {
		httpx.WriteError(w, http.StatusRequestEntityTooLarge, "troppi elementi nel batch")
		return
	}

	// La sezione critica (stamp + transazione + commit + pull) è in
	// processLocked(); il lock per-utente è già acquisito da admitSync.
	res := h.processLocked(ctx, userID, req)

	// Rilascio PRIMA della scrittura: res contiene già tutta la risposta, ma
	// un client lento a leggerla non deve trattenere il gate dell'utente né
	// lo slot globale di memoria.
	admission.Release()

	switch {
	case res.aborted:
		return // client disconnesso
	case res.rejected != nil:
		// Un batch può contenere decine di migliaia di elementi invalidi:
		// una riga di log per elemento amplificherebbe il log senza
		// aggiungere nulla (l'elenco completo è già nel body 422).
		logRejected(res.rejected, clientTag(r))
		httpx.WriteJSON(w, http.StatusUnprocessableEntity, models.SyncRejectedResponse{
			Error:    "alcuni elementi sono stati rifiutati: dati non validi",
			Rejected: res.rejected,
		})
	case res.status != 0:
		if res.retryAfter {
			w.Header().Set("Retry-After", "1")
		}
		if res.code != "" {
			httpx.WriteErrorCode(w, res.status, res.message, res.code)
		} else {
			httpx.WriteError(w, res.status, res.message)
		}
	default:
		setProtoHeader(w)
		httpx.WriteJSON(w, http.StatusOK, res.resp)
	}
}

// ResetOrdering gestisce POST /api/v1/ordering/reset: azzera il blob di
// posizionamento dell'account e ne incrementa la versione. Tutti i client
// riceveranno lo stato vuoto alla prossima sync e localmente lo applicheranno.
func (h *SyncHandler) ResetOrdering(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.authorizeSyncRequest(w, r)
	if !ok {
		return
	}
	ctx := r.Context()

	// Serializza il reset con le sync dello stesso utente: due reset
	// concorrenti dello stesso account si accodano, ma un tenant non può
	// bloccare le sync degli altri (il vecchio stampMu era globale).
	release, ok := h.userLocks.acquire(ctx, userID)
	if !ok {
		return
	}
	defer release()

	tx, err := h.beginTxWithRetry(ctx)
	if err != nil {
		if isTransientBusyErr(err) {
			httpx.WriteErrorCode(w, http.StatusServiceUnavailable,
				"database temporaneamente occupato, riprovare", "service_unavailable")
			return
		}
		log.Printf("reset posizionamento: errore avvio transazione: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "errore eliminazione posizionamento")
		return
	}
	version, err := db.NewOrderingRepo(tx).Reset(ctx, userID)
	if err != nil {
		_ = tx.Rollback()
		log.Printf("reset posizionamento: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "errore eliminazione posizionamento")
		return
	}
	if err := tx.Commit(); err != nil {
		log.Printf("reset posizionamento: errore commit: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "errore eliminazione posizionamento")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]int64{"version": version})
}

var errBatchTooLarge = errors.New("troppi elementi nel batch")

// syncBatchDecoder possiede il conteggio del batch mentre gli array vengono
// decodificati in streaming. I conteggi per campo servono alla semantica
// last-wins delle chiavi duplicate: il totale sostituisce il conteggio
// precedente dello stesso campo, non lo somma.
type syncBatchDecoder struct {
	dec         *json.Decoder
	w           http.ResponseWriter
	total       int
	folders     int
	notes       int
	attachments int
}

// decodeSyncArrayField decodifica un array e aggiorna il totale. Se la
// risposta d'errore è già stata scritta restituisce ok=false: il 413 sul
// totale ha la precedenza sull'errore di forma, come nel preflight storico.
func decodeSyncArrayField[T any](d *syncBatchDecoder, dst *[]T, seen *int) (present, ok bool) {
	n, present, err := decodeSyncArray(d.dec, dst)
	d.total += n - *seen
	*seen = n
	if d.total > maxBatchSize {
		writeSyncDecodeError(d.w, errBatchTooLarge)
		return present, false
	}
	if err != nil {
		writeSyncDecodeError(d.w, err)
		return present, false
	}
	return present, true
}

// decodeSyncRequest legge il body in UNA passata streaming: gli array vengono
// decodificati direttamente nei DTO e contati mentre scorrono. Il vecchio
// decoder copiava ogni array in RawMessage, lo rileggeva con Token() (che
// materializza ogni stringa) e infine lo decodificava: tre passate e circa
// il triplo delle allocazioni. Il limite maxBatchSize resta globale su
// folders+notes+attachments e viene verificato dopo ogni elemento.
func decodeSyncRequest(w http.ResponseWriter, r *http.Request, maxBytes int64) (*models.SyncRequest, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)

	tok, err := dec.Token()
	if err != nil {
		writeSyncDecodeError(w, err)
		return nil, false
	}
	if tok == nil { // body "null": accettato come richiesta vuota, come prima
		if err := ensureSyncJSONEnd(dec); err != nil {
			writeSyncDecodeError(w, err)
			return nil, false
		}
		return &models.SyncRequest{}, true
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		writeSyncDecodeError(w, errors.New("atteso un oggetto JSON"))
		return nil, false
	}

	req := &models.SyncRequest{}
	d := &syncBatchDecoder{dec: dec, w: w}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			writeSyncDecodeError(w, err)
			return nil, false
		}
		key, ok := keyTok.(string)
		if !ok {
			writeSyncDecodeError(w, errors.New("chiave JSON non valida"))
			return nil, false
		}
		// encoding/json abbina i campi struct senza distinzione di maiuscole:
		// manteniamo la stessa tolleranza (es. "Notes" ≡ "notes").
		switch strings.ToLower(key) {
		case "last_synced_at":
			if err := dec.Decode(&req.LastSyncedAt); err != nil {
				writeSyncDecodeError(w, err)
				return nil, false
			}
		case "folders":
			if _, ok := decodeSyncArrayField(d, &req.Folders, &d.folders); !ok {
				return nil, false
			}
		case "notes":
			if _, ok := decodeSyncArrayField(d, &req.Notes, &d.notes); !ok {
				return nil, false
			}
		case "attachments":
			present, ok := decodeSyncArrayField(d, &req.Attachments, &d.attachments)
			if !ok {
				return nil, false
			}
			req.AttachmentsOptIn = present
		case "ordering":
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				writeSyncDecodeError(w, err)
				return nil, false
			}
			req.Ordering = nil
			if !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				var push models.OrderingPush
				if err := json.Unmarshal(raw, &push); err != nil {
					writeSyncDecodeError(w, err)
					return nil, false
				}
				if push.BaseVersion < 0 {
					httpx.WriteError(w, http.StatusBadRequest, "base_version non valida")
					return nil, false
				}
				if len(push.Data) > maxOrderingBytes {
					httpx.WriteError(w, http.StatusRequestEntityTooLarge, "dati di posizionamento troppo grandi")
					return nil, false
				}
				if !isJSONObject(push.Data) {
					httpx.WriteError(w, http.StatusBadRequest, "dati di posizionamento non validi")
					return nil, false
				}
				req.Ordering = &push
			}
		default:
			var discard json.RawMessage
			if err := dec.Decode(&discard); err != nil {
				writeSyncDecodeError(w, err)
				return nil, false
			}
		}
	}
	if _, err := dec.Token(); err != nil { // '}'
		writeSyncDecodeError(w, err)
		return nil, false
	}
	if err := ensureSyncJSONEnd(dec); err != nil {
		writeSyncDecodeError(w, err)
		return nil, false
	}
	return req, true
}

// decodeSyncArray decodifica un array nell slice destinazione, azzerandola
// prima (una chiave duplicata deve avere la semantica last-wins del decoder
// struct precedente). present=false per null/assente.
//
// Se un elemento ha la forma sbagliata (UnmarshalTypeError) il decode è già
// stato consumato: si continua a CONTARE gli elementi grezzi e si restituisce
// l'errore solo alla fine. Così il chiamante può dare la precedenza al 413
// quando il batch nel suo complesso supera maxBatchSize, come faceva il
// vecchio preflight che contava prima di decodificare.
func decodeSyncArray[T any](dec *json.Decoder, dst *[]T) (count int, present bool, firstErr error) {
	tok, err := dec.Token()
	if err != nil {
		return 0, false, err
	}
	if tok == nil { // null
		*dst = nil
		return 0, false, nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return 0, false, errors.New("atteso un array JSON")
	}
	*dst = (*dst)[:0]
	for dec.More() {
		var item T
		err := dec.Decode(&item)
		count++
		if err == nil {
			if firstErr == nil {
				*dst = append(*dst, item)
			}
		} else {
			var typeErr *json.UnmarshalTypeError
			if !errors.As(err, &typeErr) {
				return count, true, err
			}
			if firstErr == nil {
				firstErr = err
			}
		}
		if count > maxBatchSize {
			return count, true, errBatchTooLarge
		}
	}
	if _, err := dec.Token(); err != nil { // ']'
		return count, true, err
	}
	return count, true, firstErr
}

// ensureSyncJSONEnd rifiuta valori accodati dopo l'oggetto radice.
func ensureSyncJSONEnd(dec *json.Decoder) error {
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("contenuto extra dopo il JSON")
	}
	return nil
}

func writeSyncDecodeError(w http.ResponseWriter, err error) {
	var mbe *http.MaxBytesError
	switch {
	case errors.Is(err, errBatchTooLarge):
		httpx.WriteError(w, http.StatusRequestEntityTooLarge, "troppi elementi nel batch")
	case errors.As(err, &mbe):
		httpx.WriteError(w, http.StatusRequestEntityTooLarge, "payload troppo grande")
	default:
		httpx.WriteError(w, http.StatusBadRequest, "body JSON non valido")
	}
}

// idleDeadlineBody chiude la lettura se il client smette di inviare byte.
// Ogni Read riuscita sposta la deadline in avanti, fino al tetto assoluto
// della richiesta: un client lento ma continuo non viene penalizzato.
type idleDeadlineBody struct {
	r        io.ReadCloser
	set      func(time.Time) error
	idle     time.Duration
	deadline time.Time // tetto assoluto
}

func newIdleDeadlineBody(w http.ResponseWriter, r io.ReadCloser, idle, max time.Duration) *idleDeadlineBody {
	return newIdleDeadlineBodyWithSet(http.NewResponseController(w).SetReadDeadline, r, idle, max)
}

func newIdleDeadlineBodyWithSet(set func(time.Time) error, r io.ReadCloser, idle, max time.Duration) *idleDeadlineBody {
	b := &idleDeadlineBody{r: r, set: set, idle: idle, deadline: time.Now().Add(max)}
	_ = b.set(b.nextDeadline())
	return b
}

func (b *idleDeadlineBody) nextDeadline() time.Time {
	d := time.Now().Add(b.idle)
	if d.After(b.deadline) {
		return b.deadline
	}
	return d
}

func (b *idleDeadlineBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if n > 0 {
		_ = b.set(b.nextDeadline())
	}
	return n, err
}

func (b *idleDeadlineBody) Close() error { return b.r.Close() }

// isJSONObject accetta solo un oggetto JSON non nullo: è la forma del blob di
// posizionamento e impedisce di conservare valori arbitrari (stringhe, array).
// Il secondo unmarshal rifiuta i numeri non rappresentabili come float64
// (es. 1e400): json.Valid li accetta, ma alcuni client li decodificano come
// Infinity e non riescono più a riserializzare il blob, bloccando la sync.
func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return false
	}
	var probe any
	return json.Unmarshal(trimmed, &probe) == nil
}

// syncResult è l'esito di process: esattamente uno tra resp (successo),
// rejected (422), status/message (altro errore) o aborted.
type syncResult struct {
	resp       *models.SyncResponse
	rejected   []models.RejectedItem
	status     int
	message    string
	code       string
	retryAfter bool
	aborted    bool
}

func failure(status int, msg string) syncResult { return syncResult{status: status, message: msg} }

// logRejected riassume gli elementi rifiutati invece di loggarne uno per
// riga: un batch di 100.000 elementi invalidi produrrebbe 100.000 righe.
// Dettaglio solo per i primi 20 (con ID troncato), poi conteggi per motivo;
// l'elenco completo viaggia comunque nel body 422.
func logRejected(rejected []models.RejectedItem, client string) {
	reasons := make(map[string]int, 4)
	for _, item := range rejected {
		reasons[item.Reason]++
	}
	log.Printf("sync: 422, %d elementi rifiutati (client=%s, motivi=%v)", len(rejected), client, reasons)
	for i, item := range rejected {
		if i == 20 {
			break
		}
		// %q: un ID può contenere a-capo o escape e falsare le righe di log.
		log.Printf("sync: elemento rifiutato %s %q: %s", item.Kind, truncateForLog(item.ID), item.Reason)
	}
}

func (h *SyncHandler) process(ctx context.Context, userID string, req *models.SyncRequest) syncResult {
	release, ok := h.userLocks.acquire(ctx, userID)
	if !ok {
		return syncResult{aborted: true}
	}
	defer release()
	return h.processLocked(ctx, userID, req)
}

// blobLockTimeout limita l'attesa del lock blob da parte della sync: oltre,
// il client riceve 503 (contratto) invece di restare appeso a un download.
// Variabile per i test; in produzione resta 10 s.
var blobLockTimeout = 10 * time.Second

// attachmentsMayChange indica se il batch può aver cancellato allegati (push
// diretto o cascata da cartelle cancellate in questa sync). Solo in quel caso
// servono lock blob, cascata e rilascio: una sync di sole note non ne tocca.
func (h *SyncHandler) attachmentsMayChange(req *models.SyncRequest) bool {
	return h.AttachmentsEnabled && (len(req.Attachments) > 0 || len(req.Folders) > 0)
}

// processLocked è il corpo della sync. DEVE essere chiamata con il lock
// per-utente già acquisito (Sync lo acquisisce in admitSync, process per i
// chiamanti diretti): serializza le richieste dello stesso utente senza
// bloccare gli altri tenant.
func (h *SyncHandler) processLocked(ctx context.Context, userID string, req *models.SyncRequest) syncResult {
	// Condivide il lock del filesystem con upload, cancellazione e manutenzione:
	// evita che il rilascio post-commit rimuova uno SHA pubblicato in parallelo.
	// Serve solo se il batch può aver creato tombstone di allegati: una sync di
	// sole note non deve aspettare un download/upload lento dello stesso utente.
	needsBlobLock := h.attachmentsMayChange(req) && h.BlobStore != nil
	if needsBlobLock {
		lctx, cancel := context.WithTimeout(ctx, blobLockTimeout)
		release, ok := h.BlobStore.LockUser(lctx, userID)
		cancel()
		if !ok {
			if ctx.Err() != nil {
				return syncResult{aborted: true}
			}
			return syncResult{status: http.StatusServiceUnavailable, message: "database temporaneamente occupato, riprovare", retryAfter: true}
		}
		defer release()
	}
	// Lo stamp è assegnato dentro la transazione (prima scrittura), quindi
	// l'ordine di commit tra utenti/processi è garantito dal lock di
	// scrittura SQLite; non serve più un mutex globale.
	tx, err := h.beginTxWithRetry(ctx)
	if err != nil {
		if isTransientBusyErr(err) {
			return syncResult{status: http.StatusServiceUnavailable, message: "database temporaneamente occupato, riprovare", retryAfter: true}
		}
		log.Printf("sync: errore avvio transazione: %v", err)
		return failure(http.StatusInternalServerError, "errore avvio transazione")
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	// Prima scrittura della transazione: da qui in poi il lock di scrittura
	// SQLite è nostro, quindi l'allocazione dello stamp e il commit delle
	// righe sono serializzati rispetto agli altri processi.
	now, err := h.reserveStampTx(ctx, tx)
	if err != nil {
		if ctx.Err() != nil {
			return syncResult{aborted: true} // client disconnesso
		}
		if isTransientBusyErr(err) {
			return syncResult{status: http.StatusServiceUnavailable, message: "database temporaneamente occupato, riprovare", retryAfter: true}
		}
		log.Printf("sync: errore stato stamp: %v", err)
		return failure(http.StatusInternalServerError, "errore stato sync")
	}

	foldersTx := db.NewFoldersRepo(tx)
	notesTx := db.NewNotesRepo(tx)
	attachmentsTx := db.NewAttachmentsRepo(tx)
	blobsTx := db.NewBlobsRepo(tx)
	storageTx := db.NewStorageRepo(tx)

	var quotaBytes int64
	if status, ok := middleware.AccountStatusFromContext(ctx); ok {
		quotaBytes = status.StorageQuotaBytes
	}

	// Occupazione PRIMA del batch: serve a distinguere un push che aumenta lo
	// spazio (da rifiutare quando la quota è raggiunta) da una cancellazione o
	// modifica che lo riduce (sempre ammessa, così l'utente può liberare spazio
	// anche quando è già oltre il limite). Con quota illimitata il confronto
	// non serve: si evita una scansione completa per ogni sync.
	var usageBefore int64
	if quotaBytes > 0 {
		usageBefore, err = storageTx.Usage(ctx, userID)
		if err != nil {
			log.Printf("sync: errore calcolo spazio occupato: %v", err)
			return failure(http.StatusInternalServerError, "errore calcolo spazio occupato")
		}
	}

	// Cartelle (Y-01): vedi applyFolders. Il trigger di ownership richiede che
	// il genitore esista già quando si scrive il figlio, ma l'ordine in cui il
	// client elenca le cartelle sporche non è garantito (listDirty non ha ORDER
	// BY e l'upsert locale cambia rowid): un figlio inviato PRIMA di un
	// genitore nuovo veniva rifiutato con 422 e il client, per «ripararlo», lo
	// spostava in radice, appiattendo la gerarchia.
	rejected, stop := applyFolders(ctx, foldersTx, notesTx, userID, req.Folders, now)
	if stop != nil {
		return *stop
	}

	folderStates := newFolderStateCache(foldersTx, userID)
	for _, nc := range req.Notes {
		if ctx.Err() != nil {
			return syncResult{aborted: true}
		}
		if !validID(nc.ID) {
			rejected = append(rejected, models.RejectedItem{Kind: "note", ID: rejectedID(nc.ID), Reason: "invalid_id"})
			continue
		}
		if nc.FolderID != nil && !validID(*nc.FolderID) {
			rejected = append(rejected, models.RejectedItem{Kind: "note", ID: nc.ID, Reason: "invalid_folder_id"})
			continue
		}
		updatedAt, deletedAt, reason := normalizeUpdatedDeleted(nc.UpdatedAt, nc.DeletedAt, now)
		if reason != "" {
			rejected = append(rejected, models.RejectedItem{Kind: "note", ID: nc.ID, Reason: reason})
			continue
		}
		// created_at è obbligatorio per una nota attiva; un tombstone legacy
		// con created_at sporco viene sanificato (vedi sanitizeCreatedAt).
		if deletedAt == nil && nc.CreatedAt <= 0 {
			rejected = append(rejected, models.RejectedItem{Kind: "note", ID: nc.ID, Reason: "invalid_created_at"})
			continue
		}
		createdAt := sanitizeCreatedAt(nc.CreatedAt, updatedAt, deletedAt, now)
		// Una nota attiva in una cartella tombstone (o inesistente) sarebbe uno
		// zombie invisibile: rifiuto onesto e riparabile (il client la sposta
		// in radice), salvo che il push abbia già perso il LWW, nel qual caso
		// il client riceve la versione vincente e il batch non si blocca.
		if deletedAt == nil && nc.FolderID != nil {
			state, err := folderStates.lookup(ctx, *nc.FolderID)
			if err != nil {
				log.Printf("sync: errore lettura cartella nota %s: %v", nc.ID, err)
				return failure(http.StatusInternalServerError, "errore elaborazione nota")
			}
			if !state.found || state.deleted {
				loser, err := touchIfLWWLoser(ctx, notesTx, userID, nc.ID, updatedAt, now)
				if err != nil {
					log.Printf("sync: errore verifica LWW nota %s: %v", nc.ID, err)
					return failure(http.StatusInternalServerError, "errore elaborazione nota")
				}
				if loser {
					continue
				}
				rejected = append(rejected, models.RejectedItem{Kind: "note", ID: nc.ID, Reason: "invalid_folder_id"})
				continue
			}
		}
		title := nc.Title
		if utf8.RuneCountInString(title) > maxTitleLen {
			title = string([]rune(title)[:maxTitleLen])
		}
		content := nc.Content
		if deletedAt != nil {
			// Il testo di un tombstone non serve più a nessun client: non
			// deve occupare spazio né restare fuori dal conteggio della quota.
			title = ""
			content = ""
		}
		note := &models.Note{
			ID:         nc.ID,
			UserID:     userID,
			Title:      title,
			Content:    content,
			FolderID:   nc.FolderID,
			IsFavorite: nc.IsFavorite,
			IsPinned:   nc.IsPinned,
			OrderIndex: nc.OrderIndex,
			CreatedAt:  createdAt,
			UpdatedAt:  updatedAt,
			SyncedAt:   now,
			DeletedAt:  deletedAt,
		}
		won, err := notesTx.UpsertLWW(ctx, note)
		if err != nil {
			if db.IsOwnershipViolation(err) {
				loser, lerr := touchIfLWWLoser(ctx, notesTx, userID, nc.ID, updatedAt, now)
				if lerr != nil {
					log.Printf("sync: errore verifica LWW nota %s: %v", nc.ID, lerr)
					return failure(http.StatusInternalServerError, "errore elaborazione nota")
				}
				if loser {
					continue
				}
				rejected = append(rejected, models.RejectedItem{Kind: "note", ID: nc.ID, Reason: "invalid_folder_id"})
				continue
			}
			log.Printf("sync: errore upsert nota %s: %v", nc.ID, err)
			return failure(http.StatusInternalServerError, "errore elaborazione nota")
		}
		// Se il server aveva già una versione più recente (LWW perso dal
		// client), la si ri-consegna nella pull di questa stessa richiesta.
		if !won {
			if err := notesTx.TouchSynced(ctx, userID, nc.ID, now); err != nil {
				log.Printf("sync: errore touch nota %s: %v", nc.ID, err)
				return failure(http.StatusInternalServerError, "errore elaborazione nota")
			}
		}
	}

	if h.AttachmentsEnabled && req.AttachmentsOptIn {
		for _, dto := range req.Attachments {
			if ctx.Err() != nil {
				return syncResult{aborted: true}
			}
			if reason := validateAttachmentDTO(dto, h.AttachmentMaxBytes); reason != "" {
				// Un record che ha già perso il LWW non deve avvelenare il batch
				// per i suoi campi sporchi: il client riceve la vincente.
				if validID(dto.ID) && dto.UpdatedAt > 0 {
					switch reason {
					case "invalid_kind", "invalid_mime", "invalid_size", "invalid_sha256":
						updatedAt, _ := clampClientTime(dto.UpdatedAt, now)
						loser, err := touchIfLWWLoser(ctx, attachmentsTx, userID, dto.ID, updatedAt, now)
						if err != nil {
							log.Printf("sync: errore verifica LWW allegato %s: %v", dto.ID, err)
							return failure(http.StatusInternalServerError, "errore elaborazione allegato")
						}
						if loser {
							continue
						}
					}
				}
				rejected = append(rejected, models.RejectedItem{Kind: "attachment", ID: rejectedID(dto.ID), Reason: reason})
				continue
			}
			updatedAt, deletedAt, _ := normalizeUpdatedDeleted(dto.UpdatedAt, dto.DeletedAt, now)
			createdAt := sanitizeCreatedAt(dto.CreatedAt, updatedAt, deletedAt, now)
			name := normalizeAttachmentName(dto.Name)
			kind, mime, sizeBytes, sha256 := dto.Kind, dto.Mime, dto.SizeBytes, dto.SHA256
			if deletedAt != nil {
				name = ""
				// Tombstone legacy: kind/mime/size/sha possono essere sporchi e
				// non vengono validati. Se la riga esiste, i metadati veri sono
				// quelli sul server (lo sha serve a rilasciare il blob); se non
				// esiste, i campi invalidi vengono neutralizzati invece di
				// persistere valori che nessun client saprebbe interpretare.
				existing, err := attachmentsTx.Get(ctx, userID, dto.ID)
				if err != nil {
					log.Printf("sync: errore lettura allegato %s: %v", dto.ID, err)
					return failure(http.StatusInternalServerError, "errore elaborazione allegato")
				}
				if existing != nil {
					kind, mime, sizeBytes, sha256 = existing.Kind, existing.Mime, existing.SizeBytes, existing.SHA256
					if dto.CreatedAt <= 0 && existing.CreatedAt > 0 {
						createdAt = existing.CreatedAt
					}
				} else {
					if (kind != "pdf" && kind != "image") || blobs.KindForMIME(mime) != kind || !blobs.IsAllowedMIME(mime) {
						kind, mime = "pdf", "application/pdf"
					}
					if sizeBytes < 0 {
						sizeBytes = 0
					}
					if !blobs.IsSHA256Hex(sha256) {
						sha256 = ""
					}
				}
			} else {
				// Allegato attivo in cartella tombstone/inesistente: zombie
				// invisibile, rifiuto riparabile (come per le note), salvo
				// push già perdente nel LWW.
				if dto.FolderID != nil {
					state, err := folderStates.lookup(ctx, *dto.FolderID)
					if err != nil {
						log.Printf("sync: errore lettura cartella allegato %s: %v", dto.ID, err)
						return failure(http.StatusInternalServerError, "errore elaborazione allegato")
					}
					if !state.found || state.deleted {
						loser, err := touchIfLWWLoser(ctx, attachmentsTx, userID, dto.ID, updatedAt, now)
						if err != nil {
							log.Printf("sync: errore verifica LWW allegato %s: %v", dto.ID, err)
							return failure(http.StatusInternalServerError, "errore elaborazione allegato")
						}
						if loser {
							continue
						}
						rejected = append(rejected, models.RejectedItem{Kind: "attachment", ID: dto.ID, Reason: "invalid_folder_id"})
						continue
					}
				}
				blob, err := blobsTx.GetBlob(ctx, userID, dto.SHA256)
				if err != nil {
					log.Printf("sync: errore lettura blob allegato %s: %v", dto.ID, err)
					return failure(http.StatusInternalServerError, "errore verifica allegato")
				}
				blobReason := ""
				switch {
				case blob == nil:
					blobReason = "blob_missing"
				case blob.SizeBytes != dto.SizeBytes:
					blobReason = "invalid_size"
				case blob.Mime != dto.Mime:
					blobReason = "invalid_mime"
				}
				if blobReason != "" {
					loser, err := touchIfLWWLoser(ctx, attachmentsTx, userID, dto.ID, updatedAt, now)
					if err != nil {
						log.Printf("sync: errore verifica LWW allegato %s: %v", dto.ID, err)
						return failure(http.StatusInternalServerError, "errore elaborazione allegato")
					}
					if loser {
						continue
					}
					rejected = append(rejected, models.RejectedItem{Kind: "attachment", ID: dto.ID, Reason: blobReason})
					continue
				}
			}
			a := &models.Attachment{
				ID: dto.ID, UserID: userID, Name: name, FolderID: dto.FolderID,
				Kind: kind, Mime: mime, SizeBytes: sizeBytes, SHA256: sha256,
				IsFavorite: dto.IsFavorite, IsPinned: dto.IsPinned,
				CreatedAt: createdAt, UpdatedAt: updatedAt, SyncedAt: now, DeletedAt: deletedAt,
			}
			won, err := attachmentsTx.UpsertLWW(ctx, a)
			if err != nil {
				if db.IsOwnershipViolation(err) {
					loser, lerr := touchIfLWWLoser(ctx, attachmentsTx, userID, dto.ID, updatedAt, now)
					if lerr != nil {
						log.Printf("sync: errore verifica LWW allegato %s: %v", dto.ID, lerr)
						return failure(http.StatusInternalServerError, "errore elaborazione allegato")
					}
					if loser {
						continue
					}
					rejected = append(rejected, models.RejectedItem{Kind: "attachment", ID: dto.ID, Reason: "invalid_folder_id"})
					continue
				}
				log.Printf("sync: errore upsert allegato %s: %v", dto.ID, err)
				return failure(http.StatusInternalServerError, "errore elaborazione allegato")
			}
			if !won {
				if err := attachmentsTx.TouchSynced(ctx, userID, dto.ID, now); err != nil {
					log.Printf("sync: errore touch allegato %s: %v", dto.ID, err)
					return failure(http.StatusInternalServerError, "errore elaborazione allegato")
				}
			}
		}
	}

	// Almeno un record rifiutato: errore ESPLICITO 422, nessuna modifica
	// applicata (il defer fa il rollback dell'intero batch) e nessun
	// server_time nella risposta: il client non ha modo di avanzare il
	// cursore e riproverà dopo aver corretto i record indicati.
	if len(rejected) > 0 {
		return syncResult{rejected: rejected}
	}

	var released []string
	if h.attachmentsMayChange(req) {
		if _, err := attachmentsTx.CascadeFromDeletedFolders(ctx, userID, now); err != nil {
			log.Printf("sync: errore cascata allegati: %v", err)
			return failure(http.StatusInternalServerError, "errore cancellazione allegati della cartella")
		}
		shas, err := attachmentsTx.TombstonedSHAsAt(ctx, userID, now)
		if err != nil {
			log.Printf("sync: errore lettura hash allegati cancellati: %v", err)
			return failure(http.StatusInternalServerError, "errore rilascio allegati")
		}
		released, err = blobsTx.ReleaseUnreferenced(ctx, userID, shas)
		if err != nil {
			log.Printf("sync: errore rilascio blob non referenziati: %v", err)
			return failure(http.StatusInternalServerError, "errore rilascio allegati")
		}
	}

	// Posizionamento: il blob è opaco per il server. Il push viene applicato
	// solo se la versione di base è quella corrente; in ogni caso la risposta
	// contiene lo stato autoritativo, che il client applica localmente.
	// Va applicato PRIMA del conteggio finale: anche il blob occupa spazio e
	// deve essere contato dalla quota.
	orderingTx := db.NewOrderingRepo(tx)
	var orderingVersion int64
	var orderingData json.RawMessage
	if req.Ordering != nil {
		// Apply restituisce già lo stato autoritativo: niente seconda Get del
		// blob (fino a 1 MiB) a ogni sync con push di posizionamento.
		version, data, _, err := orderingTx.Apply(ctx, userID, req.Ordering.BaseVersion, req.Ordering.Data)
		if err != nil {
			log.Printf("sync: errore salvataggio posizionamento: %v", err)
			return failure(http.StatusInternalServerError, "errore salvataggio posizionamento")
		}
		orderingVersion, orderingData = version, data
	} else {
		version, data, err := orderingTx.Get(ctx, userID)
		if err != nil {
			log.Printf("sync: errore lettura posizionamento: %v", err)
			return failure(http.StatusInternalServerError, "errore lettura posizionamento")
		}
		orderingVersion, orderingData = version, data
	}

	usageAfter, err := storageTx.Usage(ctx, userID)
	if err != nil {
		log.Printf("sync: errore calcolo spazio occupato dopo il push: %v", err)
		return failure(http.StatusInternalServerError, "errore calcolo spazio occupato")
	}
	if quotaBytes > 0 && usageAfter > quotaBytes && usageAfter > usageBefore {
		log.Printf("sync: quota superata (usata=%d limite=%d prima=%d), push rifiutato", usageAfter, quotaBytes, usageBefore)
		return syncResult{
			status:  http.StatusConflict,
			message: "spazio di sincronizzazione esaurito: libera spazio o chiedi all'amministratore di aumentare la quota",
			code:    "quota_exceeded",
		}
	}

	if err := tx.Commit(); err != nil {
		if isTransientBusyErr(err) {
			// NB: qui NON si ritenta tx.Commit() sullo stesso *sql.Tx (una
			// volta fallito è considerato concluso). Il retry corretto è
			// l'intero batch da capo, delegato al client: la sync è
			// idempotente rispetto a un rinvio completo (LWW per
			// id/updated_at dà lo stesso esito a ogni reinvio).
			return syncResult{status: http.StatusServiceUnavailable, message: "database temporaneamente occupato, riprovare", retryAfter: true}
		}
		log.Printf("sync: errore commit: %v", err)
		return failure(http.StatusInternalServerError, "errore salvataggio sync")
	}
	committed = true
	if h.BlobStore != nil {
		for _, sha := range released {
			if err := h.BlobStore.Remove(userID, sha); err != nil {
				short := sha
				if len(short) > 8 {
					short = short[:8]
				}
				log.Printf("sync: rimozione file blob %s fallita (%T)", short, err)
			}
		}
	}

	// Cursore del client: non plausibile (negativo / nel futuro) oppure più
	// vecchio della retention dei tombstone => il client potrebbe non aver
	// mai visto tombstone già purgati. Si risponde con lo stato COMPLETO
	// (solo righe attive) e FullResync=true: il client elimina i residui
	// locali che non compaiono nella risposta.
	since := req.LastSyncedAt
	fullResync := false
	if since < 0 || since > now {
		since, fullResync = 0, true
	} else if since > 0 && since < now-db.TombstoneRetention.Milliseconds() {
		since, fullResync = 0, true
	}
	// Tombstone utili solo per una pull incrementale: a una prima sync o a
	// un full resync basta lo stato attivo.
	includeTombstones := since > 0

	folders, notes, attachmentDTOs, err := h.pullSnapshot(ctx, userID, since, now, includeTombstones, req.AttachmentsOptIn)
	if err != nil {
		if ctx.Err() != nil {
			return syncResult{aborted: true}
		}
		log.Printf("sync: errore lettura pull: %v", err)
		return failure(http.StatusInternalServerError, "errore lettura dati aggiornati")
	}

	resp := &models.SyncResponse{
		ServerTime: now,
		FullResync: fullResync,
		Folders:    make([]models.FolderDTO, 0, len(folders)),
		Notes:      make([]models.NoteDTO, 0, len(notes)),
		Caps:       h.caps(),
		Ordering:   &models.OrderingState{Version: orderingVersion, Data: orderingData},
		Storage:    models.StorageInfo{UsageBytes: usageAfter, QuotaBytes: quotaBytes},
	}
	if h.AttachmentsEnabled && req.AttachmentsOptIn {
		resp.Attachments = &attachmentDTOs
	}
	for _, f := range folders {
		resp.Folders = append(resp.Folders, models.FolderDTO{
			ID:        f.ID,
			Name:      f.Name,
			ParentID:  f.ParentID,
			UpdatedAt: f.UpdatedAt,
			DeletedAt: f.DeletedAt,
		})
	}
	for _, n := range notes {
		resp.Notes = append(resp.Notes, models.NoteDTO{
			ID:         n.ID,
			Title:      n.Title,
			Content:    n.Content,
			FolderID:   n.FolderID,
			IsFavorite: n.IsFavorite,
			IsPinned:   n.IsPinned,
			OrderIndex: n.OrderIndex,
			CreatedAt:  n.CreatedAt,
			UpdatedAt:  n.UpdatedAt,
			DeletedAt:  n.DeletedAt,
		})
	}
	return syncResult{resp: resp}
}

// pullSnapshot esegue le query di pull (cartelle, note, allegati) dentro
// un'unica transazione di lettura: lo snapshot è coerente, così una purge
// concorrente non può sottrarre un tombstone tra una query e l'altra (il
// client avanzerebbe il cursore senza averlo mai visto). L'ordering è già
// stato letto dentro la transazione di scrittura, prima del commit.
//
// Attenzione al pool da 1 connessione (modalità locale): dentro la tx si
// usano SOLO repository bound alla connessione dedicata; qualunque query sul
// *sql.DB mentre la tx è aperta si bloccherebbe in attesa della stessa
// connessione. La tx viene rilasciata prima di restituire i dati, quindi
// prima della scrittura della risposta.
func (h *SyncHandler) pullSnapshot(ctx context.Context, userID string, since, now int64, includeTombstones, attachmentsOptIn bool) ([]models.Folder, []models.Note, []models.AttachmentDTO, error) {
	// Niente BeginTx con ReadOnly: il driver libSQL lo rifiuta ("read only
	// transactions are not supported"). BEGIN DEFERRED esplicito su una
	// connessione dedicata dà lo stesso snapshot di lettura WAL (la prima
	// SELECT fissa la vista) senza prendere il lock di scrittura.
	conn, err := h.SQLDB.Conn(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	defer conn.Close()
	// Se il driver rifiuta BEGIN DEFERRED (es. embedded replica, dove le
	// transazioni sono gestite dal primario) si ricade sulle query singole
	// di prima invece di far fallire una sync già committata: si perde la
	// garanzia di snapshot, non i dati del push.
	var querier interface {
		ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
		QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
		QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	} = conn
	rollback := func() error { return nil }
	if _, err := conn.ExecContext(ctx, `BEGIN DEFERRED`); err != nil {
		log.Printf("sync: snapshot pull non disponibile (%v), query singole", err)
		// Rilascia subito la connessione dedicata: col pool da 1 le query sul
		// *sql.DB si bloccherebbero in attesa di questa stessa connessione.
		_ = conn.Close()
		querier = h.SQLDB
	} else {
		done := false
		rollback = func() error {
			if done {
				return nil
			}
			done = true
			// Contesto separato: se il client si è disconnesso la connessione
			// va comunque ripulita prima di tornare al pool.
			rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := conn.ExecContext(rctx, `ROLLBACK`)
			if err != nil {
				// Connessione potenzialmente ancora in transazione:
				// scartala invece di restituirla al pool (in locale è
				// l'unica: avvelenerebbe ogni sync successiva).
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			}
			return err
		}
	}
	defer func() { _ = rollback() }()

	folders, err := db.NewFoldersRepo(querier).ListSyncedBetween(ctx, userID, since, now, includeTombstones)
	if err != nil {
		return nil, nil, nil, err
	}
	notes, err := db.NewNotesRepo(querier).ListSyncedBetween(ctx, userID, since, now, includeTombstones)
	if err != nil {
		return nil, nil, nil, err
	}
	var attachmentDTOs []models.AttachmentDTO
	if h.AttachmentsEnabled && attachmentsOptIn {
		attachments, err := db.NewAttachmentsRepo(querier).ListSyncedBetween(ctx, userID, since, now, includeTombstones)
		if err != nil {
			return nil, nil, nil, err
		}
		attachmentDTOs = make([]models.AttachmentDTO, 0, len(attachments))
		for _, a := range attachments {
			attachmentDTOs = append(attachmentDTOs, models.AttachmentDTO{
				ID: a.ID, Name: a.Name, FolderID: a.FolderID, Kind: a.Kind, Mime: a.Mime,
				SizeBytes: a.SizeBytes, SHA256: a.SHA256, IsFavorite: a.IsFavorite, IsPinned: a.IsPinned,
				CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt, DeletedAt: a.DeletedAt,
			})
		}
	}
	if err := rollback(); err != nil {
		return nil, nil, nil, err
	}
	return folders, notes, attachmentDTOs, nil
}

// validateAttachmentDTO applica in ordine le regole del contratto senza
// accedere a DB o filesystem. Per un tombstone valgono solo id e folder_id
// (e deleted_at > 0): kind/mime/size/sha/created_at legacy sporchi non
// devono impedire la cancellazione né bloccare il batch.
func validateAttachmentDTO(dto models.AttachmentDTO, maxBytes int64) string {
	if !validID(dto.ID) {
		return "invalid_id"
	}
	if dto.FolderID != nil && !validID(*dto.FolderID) {
		return "invalid_folder_id"
	}
	if dto.DeletedAt != nil {
		if *dto.DeletedAt <= 0 {
			return "invalid_updated_at"
		}
		return ""
	}
	if dto.UpdatedAt <= 0 {
		return "invalid_updated_at"
	}
	if dto.CreatedAt <= 0 {
		return "invalid_created_at"
	}
	if (dto.Kind != "pdf" && dto.Kind != "image") || blobs.KindForMIME(dto.Mime) != dto.Kind {
		return "invalid_kind"
	}
	if !blobs.IsAllowedMIME(dto.Mime) {
		return "invalid_mime"
	}
	if dto.SizeBytes < 1 || maxBytes > 0 && dto.SizeBytes > maxBytes {
		return "invalid_size"
	}
	if !blobs.IsSHA256Hex(dto.SHA256) {
		return "invalid_sha256"
	}
	return ""
}

// normalizeAttachmentName elimina controlli e applica il limite di 255 rune.
func normalizeAttachmentName(name string) string {
	name = strings.TrimSpace(name)
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	runes := []rune(name)
	if len(runes) > maxNameLen {
		name = string(runes[:maxNameLen])
	}
	if name == "" {
		return "Senza nome"
	}
	return name
}

// folderOutcome è l'esito dell'applicazione di una singola cartella del batch.
type folderOutcome int

const (
	folderApplied       folderOutcome = iota // upsert (ed eventuale cascata) eseguiti
	folderRejected                           // rifiutata: il motivo è nel RejectedItem restituito
	folderParentMissing                      // il trigger di ownership non trova (ancora) il genitore
)

// applyFolders applica le cartelle del batch dentro la transazione `foldersTx`
// e restituisce i rifiuti. Un valore non nil come secondo risultato significa
// «interrompi e rispondi così» (errore interno o client disconnesso).
//
// Strategia (Y-01), pensata per NON cambiare l'esito di nessun batch che oggi
// riesce:
//
//  1. Prima passata nell'ordine ricevuto, identica a prima. Una cartella il cui
//     genitore non c'è ancora ma È NEL BATCH non viene rifiutata: viene
//     differita.
//  2. Le differite sono ordinate con i genitori prima dei figli
//     (orderDeferredFolders, O(n)) e applicate. Se il genitore, in realtà,
//     manca (non è nel DB e non è stato accettato), il rifiuto resta
//     invalid_parent_id: stesso 422 di oggi.
//  3. Un ciclo fra cartelle nuove (A→B→A) non si può risolvere: le cartelle
//     coinvolte sono rifiutate con invalid_parent_id e il batch intero va in
//     rollback (422), come per ogni altro rifiuto.
//
// Non si riordina l'intero batch di proposito: la cascata di cancellazione
// (cascadeSoftDeleteFolder) dipende dall'ordine, e cambiarlo per batch che già
// funzionano potrebbe cambiare il loro esito (regola 2 del PM: nessuna
// modifica alla semantica di LWW e tombstone).
func applyFolders(ctx context.Context, foldersTx *db.FoldersRepo, notesTx *db.NotesRepo, userID string, folders []models.FolderDTO, now int64) ([]models.RejectedItem, *syncResult) {
	var rejected []models.RejectedItem

	inBatch := make(map[string]struct{}, len(folders))
	for _, fc := range folders {
		inBatch[fc.ID] = struct{}{}
	}
	parentInBatch := func(fc models.FolderDTO) bool {
		if fc.ParentID == nil {
			return false
		}
		_, ok := inBatch[*fc.ParentID]
		return ok
	}

	var deferred []models.FolderDTO
	for _, fc := range folders {
		if ctx.Err() != nil {
			return nil, &syncResult{aborted: true}
		}
		outcome, item, fail := applyFolder(ctx, foldersTx, notesTx, userID, fc, now, parentInBatch(fc), false)
		if fail != nil {
			return nil, fail
		}
		switch outcome {
		case folderRejected:
			rejected = append(rejected, item)
		case folderParentMissing:
			if parentInBatch(fc) {
				deferred = append(deferred, fc)
				continue
			}
			// parent_id inesistente o di un altro utente: rifiuto ESPLICITO (non
			// più scarto silenzioso). Il batch verrà annullato per intero e il
			// client NON avanzerà il cursore.
			rejected = append(rejected, item)
		}
	}

	ordered, cyclic := orderDeferredFolders(deferred)
	for _, fc := range ordered {
		if ctx.Err() != nil {
			return nil, &syncResult{aborted: true}
		}
		outcome, item, fail := applyFolder(ctx, foldersTx, notesTx, userID, fc, now, parentInBatch(fc), true)
		if fail != nil {
			return nil, fail
		}
		switch outcome {
		case folderRejected:
			rejected = append(rejected, item)
		case folderParentMissing:
			rejected = append(rejected, item)
		}
	}
	// Le cicliche attive restano rifiutate; un tombstone in un ciclo legacy
	// deve invece poter essere cancellato: applyFolder in passata differita
	// lo accetta senza genitore (o conservando quello sul server).
	for _, fc := range cyclic {
		if ctx.Err() != nil {
			return nil, &syncResult{aborted: true}
		}
		outcome, item, fail := applyFolder(ctx, foldersTx, notesTx, userID, fc, now, parentInBatch(fc), true)
		if fail != nil {
			return nil, fail
		}
		if outcome != folderApplied {
			rejected = append(rejected, item)
		}
	}
	return rejected, nil
}

// applyFolder valida e applica UNA cartella (upsert LWW, eventuale
// ri-consegna se il push ha perso, eventuale cascata di cancellazione).
//
// Se il trigger di ownership respinge la riga restituisce folderParentMissing
// con il RejectedItem già pronto: decide il chiamante se differirla o
// rifiutarla. Eccezioni, entrambe senza indebolire il trigger per le righe
// attive:
//   - push già perdente nel LWW: la vincente viene ri-consegnata e il batch
//     non si blocca per il parent_id della copia perdente;
//   - tombstone con genitore inesistente (e non in attesa di un genitore
//     dello stesso batch, o in passata differita): la cancellazione viene
//     applicata conservando il genitore sul server se la cartella esiste,
//     altrimenti con parent_id NULL. Un tombstone legacy non deve bloccare
//     per sempre ogni sync del dispositivo.
//
// Il terzo risultato è non nil solo per errori interni.
func applyFolder(ctx context.Context, foldersTx *db.FoldersRepo, notesTx *db.NotesRepo, userID string, fc models.FolderDTO, now int64, parentInBatch, deferredPass bool) (folderOutcome, models.RejectedItem, *syncResult) {
	if !validID(fc.ID) {
		return folderRejected, models.RejectedItem{Kind: "folder", ID: rejectedID(fc.ID), Reason: "invalid_id"}, nil
	}
	updatedAt, deletedAt, reason := normalizeUpdatedDeleted(fc.UpdatedAt, fc.DeletedAt, now)
	if reason != "" {
		return folderRejected, models.RejectedItem{Kind: "folder", ID: fc.ID, Reason: reason}, nil
	}
	parentID := fc.ParentID
	if parentID != nil && (!validID(*parentID) || *parentID == fc.ID) {
		if deletedAt == nil {
			return folderRejected, models.RejectedItem{Kind: "folder", ID: fc.ID, Reason: "invalid_parent_id"}, nil
		}
		// Tombstone con parent_id sporco (legacy): conserva il genitore sul
		// server se la cartella esiste, altrimenti diventa radice.
		parentID = nil
		if current, err := foldersTx.Get(ctx, userID, fc.ID); err != nil {
			log.Printf("sync: errore lettura cartella %s: %v", fc.ID, err)
			f := failure(http.StatusInternalServerError, "errore lettura cartella")
			return folderRejected, models.RejectedItem{}, &f
		} else if current != nil {
			parentID = current.ParentID
		}
	}
	name := strings.TrimSpace(fc.Name)
	if name == "" {
		name = "Senza nome"
	}
	if utf8.RuneCountInString(name) > maxNameLen {
		name = string([]rune(name)[:maxNameLen])
	}
	// Un tombstone per una cartella mai vista (fantasma legacy, es. già
	// purgata) non deve eseguire la cascata su discendenti attivi creati
	// dopo: la cascata vale solo se la cartella esisteva sul server.
	existedBefore := true
	if deletedAt != nil {
		current, err := foldersTx.Get(ctx, userID, fc.ID)
		if err != nil {
			log.Printf("sync: errore lettura cartella %s: %v", fc.ID, err)
			f := failure(http.StatusInternalServerError, "errore lettura cartella")
			return folderRejected, models.RejectedItem{}, &f
		}
		existedBefore = current != nil
	}
	folder := &models.Folder{
		ID:        fc.ID,
		UserID:    userID,
		Name:      name,
		ParentID:  parentID,
		UpdatedAt: updatedAt,
		SyncedAt:  now,
		DeletedAt: deletedAt,
	}
	won, err := foldersTx.UpsertLWW(ctx, folder)
	if err != nil {
		if db.IsOwnershipViolation(err) || db.IsFolderCycleViolation(err) {
			current, gerr := foldersTx.Get(ctx, userID, fc.ID)
			if gerr != nil {
				log.Printf("sync: errore lettura cartella %s: %v", fc.ID, gerr)
				f := failure(http.StatusInternalServerError, "errore lettura cartella")
				return folderRejected, models.RejectedItem{}, &f
			}
			if current != nil && current.UpdatedAt > updatedAt {
				// Perdente LWW: ri-consegna la vincente (con la sua cascata
				// se è un tombstone) invece di rifiutare il batch.
				if err := foldersTx.TouchSynced(ctx, userID, fc.ID, now); err != nil {
					log.Printf("sync: errore touch cartella %s: %v", fc.ID, err)
					f := failure(http.StatusInternalServerError, "errore elaborazione cartella")
					return folderRejected, models.RejectedItem{}, &f
				}
				// Niente ri-cascata: è già avvenuta quando la cancellazione
				// vincente è stata applicata; ripeterla ucciderebbe
				// discendenti attivi creati dopo.
				return folderApplied, models.RejectedItem{}, nil
			}
			if deletedAt != nil && (deferredPass || !parentInBatch) {
				retry := *folder
				retry.ParentID = nil
				if current != nil && current.ParentID != nil {
					// Conserva il genitore sul server, se esiste ancora.
					if _, _, found, lerr := foldersTx.LWWState(ctx, userID, *current.ParentID); lerr == nil && found {
						retry.ParentID = current.ParentID
					}
				}
				won, err := foldersTx.UpsertLWW(ctx, &retry)
				if err == nil {
					return finishFolder(ctx, foldersTx, notesTx, userID, &retry, won, existedBefore, updatedAt, now)
				}
				if !db.IsOwnershipViolation(err) && !db.IsFolderCycleViolation(err) {
					log.Printf("sync: errore upsert tombstone cartella %s: %v", fc.ID, err)
					f := failure(http.StatusInternalServerError, "errore elaborazione cartella")
					return folderRejected, models.RejectedItem{}, &f
				}
			}
			return folderParentMissing, models.RejectedItem{Kind: "folder", ID: fc.ID, Reason: "invalid_parent_id"}, nil
		}
		log.Printf("sync: errore upsert cartella %s: %v", fc.ID, err)
		f := failure(http.StatusInternalServerError, "errore elaborazione cartella")
		return folderRejected, models.RejectedItem{}, &f
	}
	return finishFolder(ctx, foldersTx, notesTx, userID, folder, won, existedBefore, updatedAt, now)
}

// finishFolder chiude l'applicazione di una cartella dopo l'upsert: se il
// push ha perso ri-consegna la vincente, e se lo stato risultante è un
// tombstone propaga la cascata forzata ai discendenti.
func finishFolder(ctx context.Context, foldersTx *db.FoldersRepo, notesTx *db.NotesRepo, userID string, folder *models.Folder, won, existedBefore bool, updatedAt, now int64) (folderOutcome, models.RejectedItem, *syncResult) {
	// Se il push ha vinto, lo stato risultante è quello appena scritto. Se ha
	// perso, serve una lettura per distinguere una versione attiva da un
	// tombstone e per ri-consegnare la versione vincente.
	deleted := folder.DeletedAt != nil
	if !won {
		current, err := foldersTx.Get(ctx, userID, folder.ID)
		if err != nil {
			log.Printf("sync: errore lettura cartella %s: %v", folder.ID, err)
			f := failure(http.StatusInternalServerError, "errore lettura cartella")
			return folderRejected, models.RejectedItem{}, &f
		}
		if current != nil && current.UpdatedAt > updatedAt {
			// Il push ha perso il LWW: ri-consegna la versione vincente.
			if err := foldersTx.TouchSynced(ctx, userID, folder.ID, now); err != nil {
				log.Printf("sync: errore touch cartella %s: %v", folder.ID, err)
				f := failure(http.StatusInternalServerError, "errore elaborazione cartella")
				return folderRejected, models.RejectedItem{}, &f
			}
		}
		deleted = current != nil && current.DeletedAt != nil
	}
	if deleted && won && existedBefore {
		if err := cascadeSoftDeleteFolder(ctx, foldersTx, notesTx, userID, folder.ID, now); err != nil {
			log.Printf("sync: errore cascata cartella %s: %v", folder.ID, err)
			f := failure(http.StatusInternalServerError, "errore cascata cancellazione cartella")
			return folderRejected, models.RejectedItem{}, &f
		}
	}
	return folderApplied, models.RejectedItem{}, nil
}

// orderDeferredFolders ordina le cartelle differite con i genitori prima dei
// figli (ordinamento topologico di Kahn, O(n), stabile rispetto all'ordine di
// arrivo). Una cartella dipende da un'altra solo se il suo genitore è fra le
// differite: se il genitore è stato applicato più tardi nella prima passata,
// o è già nel DB, non c'è dipendenza e la cartella passa subito.
//
// `cyclic` raccoglie ciò che non si può ordinare: i cicli (A→B→A) e chi
// dipende da un ciclo. Non servono limiti di profondità né ricorsione: lo
// stack non cresce con la profondità dell'albero.
func orderDeferredFolders(deferred []models.FolderDTO) (ordered, cyclic []models.FolderDTO) {
	n := len(deferred)
	if n == 0 {
		return nil, nil
	}
	byID := make(map[string]int, n)
	for i, fc := range deferred {
		byID[fc.ID] = i
	}
	indeg := make([]int, n)
	children := make(map[int][]int, n)
	for i, fc := range deferred {
		if fc.ParentID == nil {
			continue
		}
		if pj, ok := byID[*fc.ParentID]; ok && pj != i {
			indeg[i]++
			children[pj] = append(children[pj], i)
		}
	}
	queue := make([]int, 0, n)
	for i := 0; i < n; i++ {
		if indeg[i] == 0 {
			queue = append(queue, i)
		}
	}
	done := make([]bool, n)
	for head := 0; head < len(queue); head++ {
		i := queue[head]
		done[i] = true
		ordered = append(ordered, deferred[i])
		for _, c := range children[i] {
			indeg[c]--
			if indeg[c] == 0 {
				queue = append(queue, c)
			}
		}
	}
	for i := 0; i < n; i++ {
		if !done[i] {
			cyclic = append(cyclic, deferred[i])
		}
	}
	return ordered, cyclic
}

// truncateForLog tronca a 32 byte senza spezzare una sequenza UTF-8: un
// taglio a metà runa produrrebbe byte invalidi nei log e nel body 422.
func truncateForLog(s string) string {
	if len(s) <= 32 {
		return s
	}
	cut := 32
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// cascadeSoftDeleteFolder propaga la cancellazione di una cartella a tutte
// le sottocartelle e note ancora attive al suo interno, usando lo stesso
// timestamp "now" per tutte le entità toccate. La propagazione è set-based
// (due statement, CTE ricorsiva): la vecchia visita in ampiezza faceva una
// SELECT e una UPDATE per ogni nota, migliaia di statement dentro la
// transazione di scrittura. La semantica è quella della cancellazione
// forzata: la cancellazione del genitore precede sempre lo stato precedente
// dei figli, a prescindere dal loro updated_at, perché è un evento
// strutturale.
func cascadeSoftDeleteFolder(ctx context.Context, foldersTx *db.FoldersRepo, notesTx *db.NotesRepo, userID, rootFolderID string, now int64) error {
	if err := notesTx.TombstoneSubtree(ctx, userID, rootFolderID, now); err != nil {
		return err
	}
	return foldersTx.TombstoneSubtree(ctx, userID, rootFolderID, now)
}

// beginTxWithRetry avvia una transazione ritentando, con backoff crescente,
// solo in caso di contesa transitoria del database. È sicuro ritentare qui
// perché nessuna scrittura è ancora avvenuta.
func (h *SyncHandler) beginTxWithRetry(ctx context.Context) (*sql.Tx, error) {
	var lastErr error
	for attempt := 0; attempt <= maxBeginTxRetries; attempt++ {
		tx, err := h.SQLDB.BeginTx(ctx, nil)
		if err == nil {
			return tx, nil
		}
		lastErr = err
		if !isTransientBusyErr(err) || attempt == maxBeginTxRetries {
			break
		}
		backoff := beginTxBackoff[attempt]
		backoff += time.Duration(rand.Int63n(int64(backoff) / 2))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
	}
	return nil, lastErr
}
