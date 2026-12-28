package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	libsql "github.com/tursodatabase/go-libsql"
)

// Config descrive come aprire il database. Path è sempre richiesto (è il file
// .db locale, o la replica locale in modalità embedded replica). PrimaryURL è
// opzionale: se impostato, il file locale diventa una "embedded replica" che
// si sincronizza con un server libSQL/Turso remoto (es. libsql://xxx.turso.io).
type Config struct {
	// Path del file .db locale su disco. In modalità pura locale è l'unico
	// storage; in modalità embedded replica è la replica locale usata per
	// le letture (le scritture vengono comunque instradate al primario).
	Path string

	// PrimaryURL, se non vuoto, abilita la modalità embedded replica verso
	// un server libSQL/Turso remoto (schema libsql://, https:// o http://).
	PrimaryURL string

	// AuthToken usato per autenticarsi contro PrimaryURL.
	AuthToken string

	// SyncInterval, se > 0, abilita la sincronizzazione periodica automatica
	// in background con il primario. Se 0, la replica si sincronizza solo
	// all'apertura (nessun auto-sync in background).
	SyncInterval time.Duration

	// MaxOpenConns imposta il numero massimo di connessioni concorrenti nel
	// pool. 0 => default (vedi Open). libSQL, a differenza dei classici
	// binding SQLite "single-writer serializzato", gestisce internamente la
	// concorrenza lettori/scrittore in WAL, quindi è sicuro aprire più
	// connessioni: ogni lettura può avvenire su una connessione propria
	// mentre uno scrittore è in corso, senza serializzare tutto lato Go.
	MaxOpenConns int
}

// pragmaStatements sono i PRAGMA che vogliamo garantiti su OGNI connessione
// fisica del pool (in SQLite/libSQL molti PRAGMA sono per-connessione e non
// persistono nel file, journal_mode escluso). Per questo li applichiamo con
// un driver.Connector "decorato" (vedi pragmaConnector) invece che una volta
// sola all'apertura: con MaxOpenConns > 1, ogni nuova connessione aperta dal
// pool passerebbe altrimenti con foreign_keys/synchronous/busy_timeout ai
// valori di default di libSQL.
const foreignKeysPragma = "PRAGMA foreign_keys=ON;" // integrità referenziale (cascade su cancellazione utente)

var pragmaStatements = []string{
	"PRAGMA busy_timeout=5000;", // attende fino a 5s prima di "database is locked"
	"PRAGMA journal_mode=WAL;",  // lettori non bloccano lo scrittore (e viceversa)
	"PRAGMA synchronous=FULL;",  // fsync del WAL a ogni commit: un commit confermato sopravvive anche a un crash del sistema operativo, non solo del processo (con NORMAL in WAL l'ultimo commit può perdersi a crash OS, pur senza corruzione)
	// Dopo un checkpoint il WAL viene troncato a ≤ 64 MiB invece di restare
	// alla dimensione di picco fino al checkpoint orario. Nessun costo in
	// memoria: cache_size 32 MiB è stato misurato senza guadagno (SCR-19).
	"PRAGMA journal_size_limit=67108864;",
	foreignKeysPragma,
}

// replicaPragmaStatements è il sottoinsieme accettato dal connector embedded
// replica: journal_mode, synchronous e busy_timeout sono gestiti da libSQL e
// il connector rifiuta di modificarli ("unsupported statement").
var replicaPragmaStatements = []string{foreignKeysPragma}

// Open apre (creando se necessario) il DB SQLite locale tramite il driver
// libSQL, con i PRAGMA ottimizzati per un server a bassa/media concorrenza.
// È la firma "semplice", equivalente a OpenWithConfig(Config{Path: path}):
// nessuna sincronizzazione remota, solo file locale. La usa la suite di test.
func Open(path string) (*sql.DB, error) {
	return OpenWithConfig(Config{Path: path})
}

// OpenWithConfig apre il DB in modalità locale pura (PrimaryURL vuoto) oppure
// in modalità embedded replica (PrimaryURL valorizzato, tipicamente verso
// Turso). In entrambi i casi lo schema esposto a database/sql è identico:
// i repository in internal/db/*_repo.go non necessitano di alcuna modifica.
func OpenWithConfig(cfg Config) (*sql.DB, error) {
	if cfg.Path == "" {
		return nil, fmt.Errorf("db: Path non può essere vuoto")
	}
	var conn *sql.DB
	closeOnError := func(err error) (*sql.DB, error) {
		_ = conn.Close()
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(cfg.Path), 0o700); err != nil {
		return nil, fmt.Errorf("mkdir data dir: %w", err)
	}
	// In modalità embedded replica il file deve crearlo libSQL: un file vuoto
	// preesistente non ha il wal_index e la replica non si avvia. In modalità
	// locale creiamo e proteggiamo subito il file.
	if cfg.PrimaryURL == "" {
		if err := secureDBFile(cfg.Path); err != nil {
			return nil, err
		}
	} else if err := secureExistingDBFile(cfg.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		// In replica il file può non esistere ancora: lo crea libSQL.
		return nil, err
	}

	rawConnector, mode, err := newLibsqlConnector(cfg)
	if err != nil {
		return nil, err
	}

	maxOpen := cfg.MaxOpenConns

	if rawConnector != nil {
		// Modalità embedded replica: pieno controllo sul Connector, i PRAGMA
		// vengono garantiti su ogni connessione fisica del pool.
		conn = sql.OpenDB(wrapWithPragmas(rawConnector, replicaPragmaStatements))
		if maxOpen <= 0 {
			// Le scritture vengono comunque instradate al primario remoto:
			// più lettori possono servire la replica locale in parallelo.
			maxOpen = 4
		}
	} else {
		// Modalità locale pura: connessione singola serializzata, MA con i
		// PRAGMA applicati a OGNI nuova connessione fisica (vedi
		// newLocalConnector). Prima venivano applicati una sola volta
		// dopo l'apertura: con SetConnMaxIdleTime la connessione veniva
		// chiusa dopo l'inattività e quella riaperta dal pool partiva con
		// foreign_keys=OFF (default di SQLite), disattivando in silenzio
		// le ON DELETE CASCADE (cancellazione utente) e i vincoli FK.
		//
		// NB: il driver libSQL NON supporta parametri DSN tipo
		// "_fk=1&_busy_timeout=5000" (sono specifici di mattn/go-sqlite3 e
		// modernc): verrebbero ignorati. L'equivalente corretto per questo
		// driver è un init-hook per-connessione, che è ciò che fa il
		// pragmaConnector già usato per la modalità embedded replica.
		localConnector, cerr := newLocalConnector("file:" + cfg.Path)
		if cerr != nil {
			return nil, fmt.Errorf("open libsql locale: %w", cerr)
		}
		conn = sql.OpenDB(wrapWithPragmas(localConnector, pragmaStatements))
		maxOpen = 1
	}

	conn.SetMaxOpenConns(maxOpen)
	conn.SetMaxIdleConns(maxOpen)
	conn.SetConnMaxIdleTime(5 * time.Minute)
	conn.SetConnMaxLifetime(0) // nessun limite: file locale/replica, non connessione di rete

	if err := conn.Ping(); err != nil {
		return closeOnError(fmt.Errorf("ping libsql: %w", err))
	}
	if cfg.PrimaryURL != "" {
		// libSQL ha creato la replica: applica 0600 al file e ai sidecar
		// (WAL/shm/indice WAL), che libSQL crea 0644. In locale SQLite li
		// crea già con i permessi del DB.
		if err := secureReplicaDBFiles(cfg.Path); err != nil {
			return closeOnError(err)
		}
	}

	// Verifica esplicita: se foreign_keys non risulta attivo, meglio non
	// avviare il server che perdere in silenzio l'integrità referenziale.
	if err := verifyForeignKeys(conn); err != nil {
		return closeOnError(err)
	}

	// Rileva sul motore reale se octet_length è disponibile: la formula della
	// quota ne dipende e un binding più vecchio deve continuare a funzionare.
	detectUsageFunctions(conn)

	if err := migrate(conn); err != nil {
		return closeOnError(fmt.Errorf("migrate: %w", err))
	}

	if rawConnector == nil {
		// Solo in modalità locale pura: abilita auto_vacuum=INCREMENTAL (con
		// un VACUUM di conversione una-tantum se necessario) così che la
		// manutenzione periodica in background (vedi RunMaintenance in
		// maintenance.go, avviata da main.go) possa recuperare lo spazio
		// liberato dagli hard-delete tramite PRAGMA incremental_vacuum,
		// un'operazione economica ripetibile spesso senza bloccare il
		// server. In modalità embedded replica questo passo viene saltato
		// di proposito: vedi il commento su RunMaintenance per il motivo.
		if err := bootstrapIncrementalVacuum(conn); err != nil {
			log.Printf("attenzione: impossibile abilitare auto_vacuum incrementale (%v); il recupero automatico dello spazio su disco resterà disattivato finché il problema persiste, ma la cancellazione dei dati (hard-delete dei tombstone) non è comunque affetta", err)
		}
	}

	synchronous := "FULL"
	if rawConnector != nil {
		synchronous = "gestito da libSQL (replica)"
	}
	log.Printf("database aperto via libSQL in modalità %s (WAL, synchronous=%s, max_open_conns=%d): %s", mode, synchronous, maxOpen, cfg.Path)
	return conn, nil
}

// secureDBFile crea (se manca) il file del database con permessi 0600 e
// rifiuta i symlink: in una directory condivisa un link creato da un altro
// utente potrebbe altrimenti far aprire/scrivere un file arbitrario. La
// directory viene creata con 0700 se nuova; non cambiamo i permessi di una
// directory già esistente perché potrebbe essere condivisa (es. /tmp).
//
// O_NOFOLLOW elimina il TOCTOU del vecchio Lstat+OpenFile: il controllo e
// l'apertura sono la stessa operazione atomica nel kernel. fchmod agisce
// sullo stesso file descriptor appena aperto, non sul path (che potrebbe
// essere stato sostituito nel frattempo). O_NONBLOCK evita che un FIFO
// piantato al posto del DB blocchi l'avvio prima ancora del controllo
// fstat sul tipo di file.
func secureDBFile(path string) error {
	return secureDBFileAt(path, true)
}

// secureExistingDBFile protegge il file se esiste, senza crearlo: in modalità
// embedded replica la creazione spetta a libSQL, che rifiuta un file vuoto
// preesistente privo di wal_index. Se il file manca restituisce os.ErrNotExist,
// così il chiamante pre-apertura può ignorarlo e quello post-Ping lo tratta
// come errore (il file deve esistere dopo l'apertura della replica).
func secureExistingDBFile(path string) error {
	return secureDBFileAt(path, false)
}

// secureReplicaDBFiles protegge la replica e i file collaterali creati da
// libSQL. I sidecar possono contenere pagine di dati non ancora checkpointate:
// senza questo passo resterebbero 0644 anche se il DB principale è 0600.
func secureReplicaDBFiles(path string) error {
	if err := secureExistingDBFile(path); err != nil {
		return err
	}
	for _, sidecar := range []string{"-wal", "-shm", "-journal", "-client_wal_index"} {
		if err := secureExistingDBFile(path + sidecar); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func secureDBFileAt(path string, create bool) error {
	flags := os.O_RDWR | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return fmt.Errorf("db: apri %s (symlink rifiutato): %w", path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("db: stat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return fmt.Errorf("db: %s non è un file regolare", path)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return fmt.Errorf("db: permessi %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("db: chiudi %s: %w", path, err)
	}
	return nil
}

// validatePrimaryURL accetta solo trasporti che non espongono il token e i
// dati in chiaro. http/ws sono ammessi solo verso loopback (sqld locale di
// sviluppo); per un primario remoto il token viaggerebbe in chiaro.
func validatePrimaryURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		// url.Parse include spesso la stringa originale nell'errore. Non
		// propagarla: TURSO_SYNC_URL potrebbe contenere credenziali inserite
		// accidentalmente e gli errori di apertura vengono riportati nei log.
		return fmt.Errorf("URL primario non valido")
	}
	if u.Host == "" {
		return fmt.Errorf("URL primario non valido: host mancante")
	}
	// Credenziali, query e fragment non servono al driver e finirebbero nei
	// log o nella configurazione: il token viaggia separato in TURSO_AUTH_TOKEN.
	if u.User != nil {
		return fmt.Errorf("URL primario non valido: credenziali nell'URL non ammesse")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("URL primario non valido: query e fragment non ammessi")
	}
	switch strings.ToLower(u.Scheme) {
	case "libsql", "https", "wss":
		return nil
	case "http", "ws":
		host := strings.ToLower(u.Hostname())
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return nil
		}
		return fmt.Errorf("URL primario non sicuro: usare libsql:// o https:// (http è ammesso solo su loopback)")
	default:
		return fmt.Errorf("URL primario: schema %q non supportato", u.Scheme)
	}
}

// newLibsqlConnector costruisce il driver.Connector giusto in base alla
// configurazione: locale puro oppure embedded replica sincronizzata con un
// primario remoto (libsql.NewEmbeddedReplicaConnector).
//
// Nota implementativa: il driver go-libsql espone un *libsql.Connector
// "pubblico" solo per la modalità embedded replica. Per il file locale il
// driver è registrato in database/sql sotto il nome "libsql": newLocalConnector
// ne ricava un driver.Connector, così ENTRAMBE le modalità passano da
// wrapWithPragmas e i PRAGMA (foreign_keys incluso) sono applicati a ogni
// connessione fisica, anche dopo che il pool chiude quelle inattive.
func newLibsqlConnector(cfg Config) (driver.Connector, string, error) {
	if cfg.PrimaryURL == "" {
		return nil, "locale", nil // nil = connector locale costruito da newLocalConnector in OpenWithConfig
	}
	if err := validatePrimaryURL(cfg.PrimaryURL); err != nil {
		return nil, "", err
	}

	opts := []libsql.Option{libsql.WithAuthToken(cfg.AuthToken)}
	if cfg.SyncInterval > 0 {
		opts = append(opts, libsql.WithSyncInterval(cfg.SyncInterval))
	}

	connector, err := libsql.NewEmbeddedReplicaConnector(cfg.Path, cfg.PrimaryURL, opts...)
	if err != nil {
		return nil, "", fmt.Errorf("apertura libsql embedded replica (%s): %w", cfg.PrimaryURL, err)
	}
	mode := fmt.Sprintf("embedded-replica[primary=%s]", cfg.PrimaryURL)
	return connector, mode, nil
}

// pragmaConnector decora un driver.Connector applicando una lista di PRAGMA
// subito dopo l'apertura di ogni singola connessione fisica. È il modo
// corretto di garantire PRAGMA per-connessione (busy_timeout, synchronous,
// foreign_keys) quando il pool di database/sql può aprirne più di una.
type pragmaConnector struct {
	driver.Connector
	pragmas []string
}

func wrapWithPragmas(c driver.Connector, pragmas []string) driver.Connector {
	return &pragmaConnector{Connector: c, pragmas: pragmas}
}

func (p *pragmaConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := p.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	for _, stmt := range p.pragmas {
		if err := execOnConn(ctx, conn, stmt); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("applicazione %q: %w", stmt, err)
		}
	}
	return conn, nil
}

// Close inoltra la chiusura al connector libSQL sottostante, che libera le
// risorse native (handle CGO) aperte da NewConnector/NewEmbeddedReplicaConnector.
// database/sql chiama automaticamente questo metodo da (*sql.DB).Close() se il
// connector implementa io.Closer, quindi non serve alcuna modifica in main.go.
func (p *pragmaConnector) Close() error {
	if closer, ok := p.Connector.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

func execOnConn(ctx context.Context, conn driver.Conn, query string) error {
	// Come in queryDiscard: i PRAGMA di libSQL possono restituire righe
	// (es. il valore impostato), quindi usiamo l'interfaccia Query e non Exec.
	queryer, ok := conn.(driver.QueryerContext)
	if !ok {
		return fmt.Errorf("il driver libsql non espone driver.QueryerContext")
	}
	rows, err := queryer.QueryContext(ctx, query, nil)
	if err != nil {
		return err
	}
	defer rows.Close()
	return drainRows(rows)
}

func drainRows(rows driver.Rows) error {
	dest := make([]driver.Value, len(rows.Columns()))
	for {
		if err := rows.Next(dest); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

// verifyForeignKeys controlla che PRAGMA foreign_keys sia effettivamente
// attivo sulla connessione del pool.
func verifyForeignKeys(conn *sql.DB) error {
	var on int
	if err := conn.QueryRow("PRAGMA foreign_keys").Scan(&on); err != nil {
		return fmt.Errorf("lettura PRAGMA foreign_keys: %w", err)
	}
	if on != 1 {
		return fmt.Errorf("PRAGMA foreign_keys non attivo: le ON DELETE CASCADE non sarebbero applicate")
	}
	return nil
}

// dsnConnector adatta un driver.Driver "classico" (solo Open(dsn)) a
// driver.Connector, così da poterlo decorare con pragmaConnector.
type dsnConnector struct {
	drv driver.Driver
	dsn string
}

func (c *dsnConnector) Connect(context.Context) (driver.Conn, error) { return c.drv.Open(c.dsn) }
func (c *dsnConnector) Driver() driver.Driver                        { return c.drv }

// newLocalConnector costruisce un driver.Connector per il file locale a
// partire dal driver "libsql" registrato in database/sql, senza dipendere da
// API non pubbliche del binding.
func newLocalConnector(dsn string) (driver.Connector, error) {
	probe, err := sql.Open("libsql", dsn)
	if err != nil {
		return nil, err
	}
	drv := probe.Driver()
	_ = probe.Close() // sql.Open non apre connessioni: chiude solo il pool "sonda"
	if dc, ok := drv.(driver.DriverContext); ok {
		return dc.OpenConnector(dsn)
	}
	return &dsnConnector{drv: drv, dsn: dsn}, nil
}

// migrationStatements sono le singole DDL dello schema attuale, ID-based:
// i metadati degli allegati e l'indice dei blob stanno in SQLite, mentre i
// byte effettivi restano nello store filesystem separato. Nessuna tabella
// contiene percorsi o nomi file usati per risolvere la posizione dei contenuti:
//
//   - folders: id (UUID) / parent_id (UUID nullable, NON un path) / name /
//     updated_at / deleted_at. Spostare una cartella è un singolo
//     UPDATE ... SET parent_id = ? WHERE id = ?: nessun rename, nessuna
//     riscrittura di sottoalberi.
//   - notes: id (UUID) / folder_id (UUID nullable) / title / content
//     (il Markdown vive QUI, come colonna di testo: non più su disco) /
//     updated_at / deleted_at.
//
// deleted_at NULL = riga attiva; deleted_at valorizzato = tombstone (soft
// delete), propagato tra i dispositivi tramite la sync e infine rimosso
// fisicamente (hard delete) da purgeExpiredTombstones oltre la finestra di
// retention (vedi PurgeExpiredTombstones in notes_repo.go/folders_repo.go).
//
// A differenza dei driver SQLite "classici" (mattn/go-sqlite3, modernc.org/
// sqlite), il driver libSQL esegue una sola statement per chiamata
// Exec/Query: una singola stringa con più CREATE TABLE separati da ";"
// esegue silenziosamente solo la prima e ignora le altre, senza errore. Per
// questo lo schema è diviso in statement singoli, eseguiti in sequenza.
// Colonne condivise fra la creazione iniziale delle tabelle e la loro
// ricostruzione durante la migrazione alla chiave primaria composita: un solo
// punto da aggiornare quando lo schema cambia. La clausola FK verso users è un
// letterale unico, così l'archivio orfani può rimuoverla senza duplicare lo
// schema.
const userIDForeignKey = " REFERENCES users(id) ON DELETE CASCADE"

const (
	foldersTableColumns = `(
		id         TEXT NOT NULL,
		user_id    TEXT NOT NULL` + userIDForeignKey + `,
		name       TEXT NOT NULL,
		parent_id  TEXT,
		updated_at INTEGER NOT NULL,
		synced_at  INTEGER NOT NULL DEFAULT 0,
		deleted_at INTEGER,
		PRIMARY KEY (user_id, id)
	)`

	notesTableColumns = `(
		id          TEXT NOT NULL,
		user_id     TEXT NOT NULL` + userIDForeignKey + `,
		title       TEXT NOT NULL DEFAULT '',
		content     TEXT NOT NULL DEFAULT '',
		folder_id   TEXT,
		is_favorite INTEGER NOT NULL DEFAULT 0,
		is_pinned   INTEGER NOT NULL DEFAULT 0,
		order_index INTEGER NOT NULL DEFAULT 0,
		created_at  INTEGER NOT NULL DEFAULT 0,
		updated_at  INTEGER NOT NULL,
		synced_at   INTEGER NOT NULL DEFAULT 0,
		deleted_at  INTEGER,
		PRIMARY KEY (user_id, id)
	)`

	createFoldersParentIndex     = `CREATE INDEX IF NOT EXISTS idx_folders_parent ON folders(user_id, parent_id)`
	createFoldersPurgeIndex      = `CREATE INDEX IF NOT EXISTS idx_folders_tombstone_purge ON folders(synced_at) WHERE deleted_at IS NOT NULL`
	createFoldersSyncedIndex     = `CREATE INDEX IF NOT EXISTS idx_folders_synced ON folders(user_id, synced_at, id)`
	createNotesFolderIndex       = `CREATE INDEX IF NOT EXISTS idx_notes_folder ON notes(user_id, folder_id)`
	createNotesPurgeIndex        = `CREATE INDEX IF NOT EXISTS idx_notes_tombstone_purge ON notes(synced_at) WHERE deleted_at IS NOT NULL`
	createNotesSyncedIndex       = `CREATE INDEX IF NOT EXISTS idx_notes_synced ON notes(user_id, synced_at, id)`
	createAttachmentsSyncedIndex = `CREATE INDEX IF NOT EXISTS idx_attachments_synced ON attachments(user_id, synced_at, id)`
	createAttachmentsPurgeIndex  = `CREATE INDEX IF NOT EXISTS idx_attachments_tombstone_purge ON attachments(synced_at) WHERE deleted_at IS NOT NULL`
)

var migrationStatements = []string{
	`CREATE TABLE IF NOT EXISTS users (
		id                  TEXT PRIMARY KEY,
		username            TEXT NOT NULL UNIQUE,
		password_hash       TEXT NOT NULL,
		created_at          INTEGER NOT NULL,
		blocked_at          INTEGER,
		rate_limit_exempt   INTEGER NOT NULL DEFAULT 0,
		password_version    INTEGER NOT NULL DEFAULT 1,
		storage_quota_bytes INTEGER NOT NULL DEFAULT 0
	)`,
	// Chiave primaria COMPOSITA (user_id, id): l'ID è unico solo all'interno
	// dell'account, non globalmente. Un client non può quindi «occupare» l'ID
	// di una cartella altrui né usare il conflitto di chiave come oracolo per
	// scoprire se un certo ID esiste su un altro account.
	`CREATE TABLE IF NOT EXISTS folders ` + foldersTableColumns,
	createFoldersParentIndex,
	// L'indice parziale di purge su synced_at è creato da addSyncedAtColumns:
	// qui la colonna potrebbe non esistere ancora su un DB pre-synced_at.
	// Come folders: chiave primaria composita (user_id, id), vedi sopra.
	`CREATE TABLE IF NOT EXISTS notes ` + notesTableColumns,
	createNotesFolderIndex,
	`CREATE TABLE IF NOT EXISTS user_settings (
		user_id       TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
		settings_json TEXT NOT NULL,
		updated_at    INTEGER NOT NULL
	)`,
	// Blob unico di posizionamento per account (ordine cartelle, ordinamento
	// per vista, ordini manuali delle note). Il server non interpreta il JSON:
	// lo conserva e lo restituisce. Version serve al controllo ottimistico:
	// un client che ha costruito la modifica su una versione superata non deve
	// sovrascrivere un reset o una modifica più recente.
	`CREATE TABLE IF NOT EXISTS user_ordering (
		user_id       TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
		ordering_json TEXT NOT NULL DEFAULT '{}',
		version       INTEGER NOT NULL DEFAULT 0
	)`,
	// Revoca persistente dei token (sopravvive al riavvio del server).
	// Volutamente SENZA foreign key verso users: la revoca di un utente
	// cancellato deve restare valida anche dopo la DELETE della sua riga.
	//
	//  - user_token_revocations: "tutti i token emessi prima di revoked_at
	//    per questo utente sono invalidi" (reset password, cancellazione).
	//  - revoked_tokens: revoca del singolo token (logout esplicito),
	//    identificato dal claim jti, conservata fino alla scadenza naturale.
	`CREATE TABLE IF NOT EXISTS user_token_revocations (
		user_id    TEXT PRIMARY KEY,
		revoked_at INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS revoked_tokens (
		jti        TEXT PRIMARY KEY,
		user_id    TEXT NOT NULL,
		expires_at INTEGER NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_revoked_tokens_exp ON revoked_tokens(expires_at)`,
	// Refresh token opachi, uno per dispositivo. Il client conserva il valore
	// in chiaro; qui vive solo l'hash SHA-256. La famiglia (family_id) è la
	// catena nata da un singolo login: la rotazione sostituisce il token, il
	// riuso di uno già ruotato revoca tutta la famiglia. ON DELETE CASCADE
	// ripulisce i token quando l'utente viene eliminato; le revoche JWT
	// restano invece senza FK per sopravvivere alla DELETE.
	`CREATE TABLE IF NOT EXISTS refresh_tokens (
		id               TEXT PRIMARY KEY,
		user_id          TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		family_id        TEXT NOT NULL,
		token_hash       TEXT NOT NULL UNIQUE,
		password_version INTEGER NOT NULL DEFAULT 0,
		issued_at        INTEGER NOT NULL,
		expires_at       INTEGER NOT NULL,
		revoked_at       INTEGER,
		replaced_by      TEXT
	)`,
	`CREATE INDEX IF NOT EXISTS idx_refresh_tokens_user ON refresh_tokens(user_id)`,
	`CREATE INDEX IF NOT EXISTS idx_refresh_tokens_family ON refresh_tokens(family_id)`,
	`CREATE INDEX IF NOT EXISTS idx_refresh_tokens_exp ON refresh_tokens(expires_at)`,
	// PurgeRevoked filtra revoked_at IS NOT NULL AND revoked_at < ?: indice
	// parziale sui soli token revocati/ruotati.
	`CREATE INDEX IF NOT EXISTS idx_refresh_tokens_revoked_purge ON refresh_tokens(revoked_at) WHERE revoked_at IS NOT NULL`,
	// Impostazioni globali del server gestite dalla dashboard admin. Riga
	// unica (id = 1): oggi contiene solo l'interruttore del rate limit
	// per-utente della sync, che parte ATTIVO anche sulle installazioni
	// esistenti (INSERT OR IGNORE sotto).
	`CREATE TABLE IF NOT EXISTS server_settings (
		id                     INTEGER PRIMARY KEY CHECK (id = 1),
		user_rate_limit_enabled INTEGER NOT NULL DEFAULT 1,
		updated_at             INTEGER NOT NULL
	)`,
	// Stato del protocollo di sync che deve sopravvivere al riavvio (oggi solo
	// l'high-water mark degli stamp, vedi SyncStateRepo). Tabella NUOVA e
	// additiva: un binario precedente la ignora.
	`CREATE TABLE IF NOT EXISTS sync_state (
		key   TEXT PRIMARY KEY,
		value INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS attachments (
		id          TEXT NOT NULL,
		user_id     TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name        TEXT NOT NULL DEFAULT '',
		folder_id   TEXT,
		kind        TEXT NOT NULL,
		mime        TEXT NOT NULL,
		size_bytes  INTEGER NOT NULL,
		sha256      TEXT NOT NULL,
		is_favorite INTEGER NOT NULL DEFAULT 0,
		is_pinned   INTEGER NOT NULL DEFAULT 0,
		created_at  INTEGER NOT NULL,
		updated_at  INTEGER NOT NULL,
		synced_at   INTEGER NOT NULL DEFAULT 0,
		deleted_at  INTEGER,
		PRIMARY KEY (user_id, id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_attachments_folder ON attachments(user_id, folder_id)`,
	`CREATE INDEX IF NOT EXISTS idx_attachments_sha ON attachments(user_id, sha256)`,
	`CREATE TABLE IF NOT EXISTS blobs (
		user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		sha256     TEXT NOT NULL,
		size_bytes INTEGER NOT NULL,
		mime       TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		PRIMARY KEY (user_id, sha256)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_blobs_created ON blobs(created_at)`,
	`CREATE TABLE IF NOT EXISTS blob_uploads (
		id         TEXT PRIMARY KEY,
		user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		sha256     TEXT NOT NULL,
		size_bytes INTEGER NOT NULL,
		mime_hint  TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		expires_at INTEGER NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_blob_uploads_user ON blob_uploads(user_id)`,
	`CREATE INDEX IF NOT EXISTS idx_blob_uploads_exp ON blob_uploads(expires_at)`,
}

func migrate(conn *sql.DB) error {
	// Un'installazione preesistente (prima di questa migrazione) ha una
	// tabella "notes" con lo schema legacy path-based (relative_path,
	// checksum, is_folder, senza folder_id/content/title). CREATE TABLE IF
	// NOT EXISTS non altera in alcun modo quella tabella già esistente: se la
	// rinominassimo dopo aver già creato la nuova "notes" fallirebbe, quindi
	// il controllo/rename va fatto PRIMA di eseguire migrationStatements.
	if err := quarantineLegacyNotesTable(conn); err != nil {
		return fmt.Errorf("quarantena schema legacy: %w", err)
	}

	for _, stmt := range migrationStatements {
		if _, err := conn.Exec(stmt); err != nil {
			return fmt.Errorf("statement %q: %w", stmt, err)
		}
	}

	// La riga singleton delle impostazioni server deve esistere anche sui
	// database creati prima dell'introduzione della tabella. INSERT OR IGNORE
	// non è una DDL: resta fuori da migrationStatements, che il test di
	// compatibilità vincola alle sole CREATE ... IF NOT EXISTS.
	if _, err := conn.Exec(`INSERT OR IGNORE INTO server_settings (id, user_rate_limit_enabled, updated_at) VALUES (1, 1, 0)`); err != nil {
		return fmt.Errorf("default server_settings: %w", err)
	}

	// Colonne di sicurezza per-utente aggiunte dopo la prima release:
	// blocked_at (blocco account) e rate_limit_exempt (esenzione dal limite
	// per-utente della sync). Sono additive e idempotenti.
	if err := addUserSecurityColumns(conn); err != nil {
		return fmt.Errorf("migrazione colonne sicurezza utente: %w", err)
	}

	// password_version sui refresh token: lega ogni sessione all'epoch della
	// password con cui è nata. Senza questa colonna un login che ha letto
	// l'hash prima di un reset poteva inserire un refresh token dopo la
	// revoca e restare rinnovabile (il controllo IsUserRevoked usa issued_at).
	if err := addRefreshTokenPasswordVersion(conn); err != nil {
		return fmt.Errorf("migrazione password_version refresh token: %w", err)
	}

	// Le versioni precedenti imponevano l'unicità case-insensitive degli
	// username con un indice dedicato. Ora "Mario" e "mario" sono account
	// distinti: l'indice va rimosso. L'UNIQUE dichiarato sulla colonna
	// username resta e impone già l'unicità esatta (collation BINARY).
	if _, err := conn.Exec(`DROP INDEX IF EXISTS idx_users_username_nocase`); err != nil {
		return fmt.Errorf("rimozione indice username case-insensitive: %w", err)
	}

	// CREATE TABLE IF NOT EXISTS sopra non altera una tabella "notes" già
	// esistente nel nuovo schema ID-based ma creata PRIMA dell'introduzione
	// di is_favorite/is_pinned/order_index: su un'installazione del genere
	// queste colonne mancherebbero silenziosamente, e ogni UPSERT/SELECT che
	// le referenzia fallirebbe. addNotesPinningColumns le aggiunge in modo
	// additivo (ALTER TABLE ADD COLUMN, idempotente) quando risultano assenti.
	if err := addNotesPinningColumns(conn); err != nil {
		return fmt.Errorf("migrazione colonne pin/favorite: %w", err)
	}

	// created_at: data di creazione modificabile, sincronizzata come gli altri
	// metadati della nota. Sulle installazioni esistenti viene riempita con
	// updated_at: è la migliore stima disponibile e mantiene l'invariante
	// created_at <= updated_at.
	if err := addNotesCreatedAtColumn(conn); err != nil {
		return fmt.Errorf("migrazione colonna created_at: %w", err)
	}

	// synced_at: timestamp SERVER monotono, unico cursore di pull (vedi
	// addSyncedAtColumns).
	if err := addSyncedAtColumns(conn); err != nil {
		return fmt.Errorf("migrazione colonne synced_at: %w", err)
	}

	// Chiavi primarie composite (user_id, id) per notes/folders. Va dopo
	// tutte le migrazioni additive (la copia dei dati deve vedere tutte le
	// colonne) e prima dei trigger, che vengono ricreati subito dopo perché
	// il rebuild delle tabelle li elimina insieme alle tabelle stesse.
	if err := migrateCompositePrimaryKeys(conn); err != nil {
		return fmt.Errorf("migrazione chiavi composite: %w", err)
	}

	// Vincola a livello di schema che folders.parent_id e notes.folder_id
	// possano riferire SOLO una cartella dello stesso user_id (mai di un
	// altro utente): vedi addOwnershipTriggers per i dettagli e per il
	// motivo per cui NON usiamo una vera FOREIGN KEY per questo.
	if err := addOwnershipTriggers(conn); err != nil {
		return fmt.Errorf("migrazione trigger di ownership: %w", err)
	}

	// Impedisce i cicli creati da spostamenti di cartelle già esistenti
	// (quelli interni a un singolo batch sono già rifiutati da
	// orderDeferredFolders in api_sync.go).
	if err := addFolderCycleTriggers(conn); err != nil {
		return fmt.Errorf("migrazione trigger anti-ciclo: %w", err)
	}
	if err := addAttachmentTriggers(conn); err != nil {
		return fmt.Errorf("migrazione trigger ownership allegati: %w", err)
	}
	// Ripara eventuali cicli storici: senza questo, le cartelle coinvolte
	// resterebbero invisibili nell'albero del client (nessuna radice le
	// raggiunge).
	if err := repairFolderCycles(conn); err != nil {
		return fmt.Errorf("riparazione cicli cartelle: %w", err)
	}
	if err := dropRedundantIndexes(conn); err != nil {
		return fmt.Errorf("rimozione indici ridondanti: %w", err)
	}
	// Gli indici di pull includono id come terza colonna: senza, SQLite deve
	// ordinare con un TEMP B-TREE la riga intera per ogni gruppo con lo
	// stesso synced_at (un intero batch di push). CREATE INDEX IF NOT EXISTS
	// non aggiorna un indice già presente, quindi va ricreato una volta.
	if err := ensureSyncIndexes(conn); err != nil {
		return fmt.Errorf("migrazione indici di pull: %w", err)
	}
	return nil
}

// OwnershipViolationMarker è il prefisso del messaggio che i trigger sotto
// sollevano con RAISE(ABORT, ...) quando parent_id/folder_id non appartiene
// allo user_id della riga. Esportata perché internal/handlers/api_sync.go
// la riconosce per scartare il singolo elemento del batch invece di far
// fallire l'intera sync (vedi isOwnershipViolation).
const OwnershipViolationMarker = "OWNERSHIP_VIOLATION"

// FolderCycleViolationMarker è il prefisso del messaggio sollevato dal
// trigger che impedisce di spostare una cartella sotto un proprio
// discendente. Un ciclo rende l'albero non più costruibile e fa sparire le
// cartelle coinvolte dalla UI (nessuna radice le raggiunge).
const FolderCycleViolationMarker = "FOLDER_CYCLE"

// IsOwnershipViolation riconosce il rifiuto dei trigger di ownership.
func IsOwnershipViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), OwnershipViolationMarker)
}

// IsFolderCycleViolation riconosce il rifiuto del trigger sui cicli.
func IsFolderCycleViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), FolderCycleViolationMarker)
}

// addOwnershipTriggers impone, con quattro trigger SQLite, che
// folders.parent_id e notes.folder_id possano riferire SOLO una cartella
// dello STESSO user_id della riga che li imposta: è la difesa DB-level
// contro un client che tenti di "agganciare" una propria nota/cartella a
// quella di un altro utente (IDOR), richiesta esplicitamente al posto di una
// SELECT applicativa preventiva in UpsertLWW — stesso identico costo (un
// solo round-trip: il controllo avviene DENTRO lo statement INSERT/UPDATE
// già in corso, valutato dal motore SQLite stesso).
//
// Deliberatamente TRIGGER e non una vera FOREIGN KEY composita (approccio
// tentato in un primo momento, poi scartato): una FK avrebbe richiesto di
// ricreare interamente le tabelle folders/notes (SQLite non supporta ALTER
// TABLE ADD CONSTRAINT), con due conseguenze inaccettabili su
// un'installazione già in produzione con dati reali:
//
//  1. PRAGMA foreign_key_check, eseguito sui dati esistenti prima del
//     commit, avrebbe bloccato l'AVVIO DELL'INTERO SERVER se anche una sola
//     riga storica avesse un folder_id/parent_id ormai "orfano" — scenario
//     tutt'altro che raro: PurgeExpiredTombstones cancella fisicamente le
//     cartelle tombstoned da più tempo della retention SENZA propagare la
//     cancellazione a eventuali riferimenti rimasti (dispositivi offline che
//     risincronizzano tardi una nota creata prima della cancellazione della
//     sua cartella, per esempio). Con una FK, un singolo caso del genere
//     avrebbe reso l'intero backend inutilizzabile fino a un intervento
//     manuale sul database.
//  2. "ON DELETE CASCADE"/"ON DELETE SET NULL" su una FK composita che
//     include user_id nella chiave figlia (folder_id, user_id) si applica a
//     TUTTE le colonne della chiave: CASCADE avrebbe fatto sì che il purge
//     automatico di una vecchia cartella tombstoned cancellasse a sua volta,
//     in modo silenzioso, ogni nota ancora "agganciata" a quell'id — anche
//     note ATTIVE, mai cancellate dall'utente. SET NULL avrebbe invece
//     tentato di azzerare anche user_id (parte della stessa chiave
//     composita), violando il suo vincolo NOT NULL. Entrambe le opzioni
//     rischiavano perdita di dati reali dell'utente.
//
// I trigger evitano interamente questi due problemi: si attivano SOLO sulle
// scritture che avvengono da questo momento in poi (mai sui dati storici già
// presenti, quindi nessun rischio per l'avvio), e non definiscono alcun
// comportamento ON DELETE: la cancellazione/il purge di una cartella
// continuano a funzionare esattamente come prima, senza alcuna propagazione
// automatica.
func addOwnershipTriggers(conn *sql.DB) error {
	statements := []string{
		`CREATE TRIGGER IF NOT EXISTS trg_folders_parent_ownership_ins
		 BEFORE INSERT ON folders
		 WHEN NEW.parent_id IS NOT NULL
		 BEGIN
		   SELECT CASE WHEN NOT EXISTS (
		     SELECT 1 FROM folders WHERE id = NEW.parent_id AND user_id = NEW.user_id
		   ) THEN RAISE(ABORT, '` + OwnershipViolationMarker + `: parent_id non valido o non appartenente allo stesso utente') END;
		 END`,
		`CREATE TRIGGER IF NOT EXISTS trg_folders_parent_ownership_upd
		 BEFORE UPDATE OF parent_id ON folders
		 WHEN NEW.parent_id IS NOT NULL
		 BEGIN
		   SELECT CASE WHEN NOT EXISTS (
		     SELECT 1 FROM folders WHERE id = NEW.parent_id AND user_id = NEW.user_id
		   ) THEN RAISE(ABORT, '` + OwnershipViolationMarker + `: parent_id non valido o non appartenente allo stesso utente') END;
		 END`,
		`CREATE TRIGGER IF NOT EXISTS trg_notes_folder_ownership_ins
		 BEFORE INSERT ON notes
		 WHEN NEW.folder_id IS NOT NULL
		 BEGIN
		   SELECT CASE WHEN NOT EXISTS (
		     SELECT 1 FROM folders WHERE id = NEW.folder_id AND user_id = NEW.user_id
		   ) THEN RAISE(ABORT, '` + OwnershipViolationMarker + `: folder_id non valido o non appartenente allo stesso utente') END;
		 END`,
		`CREATE TRIGGER IF NOT EXISTS trg_notes_folder_ownership_upd
		 BEFORE UPDATE OF folder_id ON notes
		 WHEN NEW.folder_id IS NOT NULL
		 BEGIN
		   SELECT CASE WHEN NOT EXISTS (
		     SELECT 1 FROM folders WHERE id = NEW.folder_id AND user_id = NEW.user_id
		   ) THEN RAISE(ABORT, '` + OwnershipViolationMarker + `: folder_id non valido o non appartenente allo stesso utente') END;
		 END`,
	}
	for _, name := range []string{
		"trg_folders_parent_ownership_ins",
		"trg_folders_parent_ownership_upd",
		"trg_notes_folder_ownership_ins",
		"trg_notes_folder_ownership_upd",
	} {
		if _, err := conn.Exec(`DROP TRIGGER IF EXISTS ` + name); err != nil {
			return fmt.Errorf("drop trigger %s: %w", name, err)
		}
	}
	for _, stmt := range statements {
		if _, err := conn.Exec(stmt); err != nil {
			return fmt.Errorf("statement %q: %w", stmt, err)
		}
	}
	return nil
}

// addAttachmentTriggers vincola folder_id degli allegati a una cartella
// appartenente allo stesso utente, usando lo stesso marker letto dalla sync.
func addAttachmentTriggers(conn *sql.DB) error {
	statements := []string{
		`CREATE TRIGGER IF NOT EXISTS trg_attachments_folder_ownership_ins
		 BEFORE INSERT ON attachments
		 WHEN NEW.folder_id IS NOT NULL
		 BEGIN
		   SELECT CASE WHEN NOT EXISTS (
		     SELECT 1 FROM folders WHERE id = NEW.folder_id AND user_id = NEW.user_id
		   ) THEN RAISE(ABORT, '` + OwnershipViolationMarker + `: folder_id non valido o non appartenente allo stesso utente') END;
		 END`,
		`CREATE TRIGGER IF NOT EXISTS trg_attachments_folder_ownership_upd
		 BEFORE UPDATE OF folder_id ON attachments
		 WHEN NEW.folder_id IS NOT NULL
		 BEGIN
		   SELECT CASE WHEN NOT EXISTS (
		     SELECT 1 FROM folders WHERE id = NEW.folder_id AND user_id = NEW.user_id
		   ) THEN RAISE(ABORT, '` + OwnershipViolationMarker + `: folder_id non valido o non appartenente allo stesso utente') END;
		 END`,
	}
	for _, stmt := range statements {
		if _, err := conn.Exec(stmt); err != nil {
			return fmt.Errorf("statement %q: %w", stmt, err)
		}
	}
	return nil
}

// addFolderCycleTriggers impedisce che una cartella esistente venga spostata
// sotto un proprio discendente. Il controllo vive DENTRO la scrittura (come
// i trigger di ownership): un solo round-trip, nessuna SELECT applicativa
// separata e, soprattutto, nessuna finestra tra controllo e UPDATE in cui
// due sync concorrenti possano introdurre il ciclo.
//
// Il ramo INSERT si attiva solo quando l'id esiste già: un inserimento
// normale non può creare un ciclo (la riga non esiste ancora e un suo
// discendente non può referenziarla), quindi non paga il costo della CTE.
// Il ramo UPDATE scatta solo se parent_id cambia davvero.
func addFolderCycleTriggers(conn *sql.DB) error {
	// Corpo comune ai due trigger: risale gli antenati del nuovo parent e
	// rifiuta l'operazione se la cartella stessa compare nella catena.
	const checkBody = `BEGIN
		   SELECT CASE WHEN EXISTS (
		     WITH RECURSIVE ancestors(id, parent_id) AS (
		       SELECT id, parent_id FROM folders
		        WHERE id = NEW.parent_id AND user_id = NEW.user_id
		       UNION
		       SELECT f.id, f.parent_id FROM folders f
		        JOIN ancestors a ON f.id = a.parent_id
		        WHERE f.user_id = NEW.user_id
		     )
		     SELECT 1 FROM ancestors WHERE id = NEW.id
		   ) THEN RAISE(ABORT, '` + FolderCycleViolationMarker + `: parent_id è un discendente della cartella') END;
		 END`

	statements := []string{
		`CREATE TRIGGER IF NOT EXISTS trg_folders_cycle_ins
		 BEFORE INSERT ON folders
		 WHEN NEW.parent_id IS NOT NULL
		  AND EXISTS (
		    SELECT 1 FROM folders
		     WHERE user_id = NEW.user_id AND id = NEW.id
		       AND parent_id IS NOT NEW.parent_id
		  )
		 ` + checkBody,
		`CREATE TRIGGER IF NOT EXISTS trg_folders_cycle_upd
		 BEFORE UPDATE OF parent_id ON folders
		 WHEN NEW.parent_id IS NOT NULL
		  AND OLD.parent_id IS NOT NEW.parent_id
		 ` + checkBody,
	}
	for _, name := range []string{"trg_folders_cycle_ins", "trg_folders_cycle_upd"} {
		if _, err := conn.Exec(`DROP TRIGGER IF EXISTS ` + name); err != nil {
			return fmt.Errorf("drop trigger %s: %w", name, err)
		}
	}
	for _, stmt := range statements {
		if _, err := conn.Exec(stmt); err != nil {
			return fmt.Errorf("statement %q: %w", stmt, err)
		}
	}
	return nil
}

// repairFolderCycles rileva i cicli già presenti (creati prima dei trigger)
// e li spezza azzerando un solo parent_id per ciclo. Non cancella né note né
// cartelle: le righe restano tutte visibili, una per ciclo torna radice.
//
// L'edge spezzato riceve un synced_at nuovo, così i client lo riscaricano;
// l'high-water mark viene alzato di conseguenza, altrimenti un client con un
// cursore già avanzato potrebbe non vedere la riparazione. updated_at resta
// invariato: non è una modifica dell'utente e non deve vincere un LWW contro
// una modifica legittima concorrente.
func repairFolderCycles(conn *sql.DB) error {
	rows, err := conn.Query(`SELECT user_id, id, parent_id FROM folders WHERE parent_id IS NOT NULL`)
	if err != nil {
		return fmt.Errorf("lettura cartelle per controllo cicli: %w", err)
	}
	type folderRef struct {
		userID, id string
	}
	// La chiave primaria è composita (user_id, id): lo stesso id può esistere
	// in due account. Il grafo va quindi partizionato per tenant, altrimenti
	// un arco di A e uno di B con lo stesso id formano un ciclo che non esiste
	// in nessuno dei due account e la riparazione può staccare la cartella
	// sbagliata.
	parentsByUser := make(map[string]map[string]string)
	for rows.Next() {
		var userID, id, parentID string
		if err := rows.Scan(&userID, &id, &parentID); err != nil {
			rows.Close()
			return fmt.Errorf("scan cartella: %w", err)
		}
		parents := parentsByUser[userID]
		if parents == nil {
			parents = make(map[string]string)
			parentsByUser[userID] = parents
		}
		parents[id] = parentID
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterazione cartelle: %w", err)
	}
	rows.Close()
	if len(parentsByUser) == 0 {
		return nil
	}

	var detach []folderRef
	for userID, parents := range parentsByUser {
		done := make(map[string]bool, len(parents))
		for start := range parents {
			if done[start] {
				continue
			}
			path := make([]string, 0, 8)
			index := make(map[string]int, 8)
			cur := start
			for {
				if done[cur] {
					break
				}
				if _, seen := index[cur]; seen {
					detach = append(detach, folderRef{userID: userID, id: cur})
					delete(parents, cur)
					break
				}
				parent, ok := parents[cur]
				if !ok {
					break
				}
				index[cur] = len(path)
				path = append(path, cur)
				cur = parent
			}
			for _, id := range path {
				done[id] = true
			}
		}
	}
	if len(detach) == 0 {
		return nil
	}

	var maxSynced int64
	if err := conn.QueryRow(`SELECT COALESCE(MAX(synced_at), 0) FROM folders`).Scan(&maxSynced); err != nil {
		return fmt.Errorf("lettura massimo synced_at: %w", err)
	}
	stamp := time.Now().UnixMilli()
	if maxSynced >= stamp {
		stamp = maxSynced + 1
	}

	tx, err := conn.Begin()
	if err != nil {
		return fmt.Errorf("begin riparazione cicli: %w", err)
	}
	for _, ref := range detach {
		if _, err := tx.Exec(
			`UPDATE folders SET parent_id = NULL, synced_at = ? WHERE id = ? AND user_id = ?`,
			stamp, ref.id, ref.userID,
		); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("distacco cartella %s: %w", ref.id, err)
		}
	}
	// Lo stamp della riparazione deve essere rispettato anche dall'allocatore
	// delle sync: si aggiornano sia l'high-water mark sia l'ultimo stamp
	// allocato, così un riavvio con l'orologio indietro non riusa un valore
	// già consegnato ai client.
	state := NewSyncStateRepo(tx)
	for _, key := range []string{StampHWMKey, StampLastKey} {
		if err := state.SetMaxInt(context.Background(), key, stamp); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("aggiornamento %s: %w", key, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit riparazione cicli: %w", err)
	}
	log.Printf("riparazione: spezzati %d cicli di cartelle (synced_at=%d)", len(detach), stamp)
	return nil
}

// dropRedundantIndexes rimuove gli indici sostituiti da un indice composito
// con lo stesso prefisso (idx_*_user) o non usati da nessuna query corrente
// (idx_*_updated). Idempotente: DROP INDEX IF EXISTS è sicuro ad ogni avvio,
// anche su un database che non li ha mai avuti.
func dropRedundantIndexes(conn *sql.DB) error {
	for _, index := range []string{
		"idx_folders_user",
		"idx_folders_updated",
		"idx_notes_user",
		"idx_notes_updated",
		// Sostituiti dagli indici parziali di purge su synced_at: la purge
		// confronta synced_at, non deleted_at.
		"idx_folders_deleted_at",
		"idx_notes_deleted_at",
		"idx_attachments_deleted_at",
	} {
		if _, err := conn.Exec(`DROP INDEX IF EXISTS ` + index); err != nil {
			return fmt.Errorf("drop index %s: %w", index, err)
		}
	}
	return nil
}

// syncIndexes elenca gli indici di pull che devono coprire anche id, per
// evitare il sort delle righe (contenuto compreso) a parità di synced_at.
var syncIndexes = []struct {
	name    string
	columns []string
	ddl     string
}{
	{"idx_folders_synced", []string{"user_id", "synced_at", "id"}, createFoldersSyncedIndex},
	{"idx_notes_synced", []string{"user_id", "synced_at", "id"}, createNotesSyncedIndex},
	{"idx_attachments_synced", []string{"user_id", "synced_at", "id"}, createAttachmentsSyncedIndex},
}

// ensureSyncIndexes porta gli indici di pull alla forma corrente. È
// idempotente: sui DB nuovi non fa nulla.
func ensureSyncIndexes(conn *sql.DB) error {
	for _, idx := range syncIndexes {
		if err := ensureIndexColumns(conn, idx.name, idx.columns, idx.ddl); err != nil {
			return err
		}
	}
	return nil
}

// ensureIndexColumns verifica le colonne di un indice con PRAGMA index_info e,
// se non corrispondono, lo ricrea con createDDL in un'unica transazione: o
// resta il vecchio indice o c'è il nuovo, mai nessuno dei due. Il costo (build
// dell'indice) si paga una sola volta, all'avvio dopo l'aggiornamento.
func ensureIndexColumns(conn *sql.DB, name string, want []string, createDDL string) error {
	have, err := indexColumns(conn, name)
	if err != nil {
		return err
	}
	if slices.Equal(have, want) {
		return nil
	}
	tx, err := conn.Begin()
	if err != nil {
		return fmt.Errorf("ricrea indice %s: %w", name, err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DROP INDEX IF EXISTS ` + name); err != nil {
		return fmt.Errorf("drop index %s: %w", name, err)
	}
	if _, err := tx.Exec(createDDL); err != nil {
		return fmt.Errorf("create index %s: %w", name, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit indice %s: %w", name, err)
	}
	log.Printf("migrazione: indice %s ricreato su %v", name, want)
	return nil
}

// indexColumns restituisce le colonne di un indice nell'ordine dell'indice;
// vuoto se l'indice non esiste.
func indexColumns(conn *sql.DB, name string) ([]string, error) {
	rows, err := conn.Query(`PRAGMA index_info(` + name + `)`)
	if err != nil {
		return nil, fmt.Errorf("pragma index_info(%s): %w", name, err)
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var seqno, cid int
		var col sql.NullString
		if err := rows.Scan(&seqno, &cid, &col); err != nil {
			return nil, fmt.Errorf("scan index_info(%s): %w", name, err)
		}
		cols = append(cols, col.String)
	}
	return cols, rows.Err()
}

// addUserSecurityColumns aggiunge blocked_at e rate_limit_exempt alla tabella
// users se non sono già presenti. Idempotente come le altre migrazioni
// additive: PRAGMA table_info prima di ogni ALTER TABLE.
func addUserSecurityColumns(conn *sql.DB) error {
	cols, err := tableColumns(conn, "users")
	if err != nil {
		return err
	}
	wanted := []struct {
		column string
		ddl    string
	}{
		{"blocked_at", `ALTER TABLE users ADD COLUMN blocked_at INTEGER`},
		{"rate_limit_exempt", `ALTER TABLE users ADD COLUMN rate_limit_exempt INTEGER NOT NULL DEFAULT 0`},
		{"password_version", `ALTER TABLE users ADD COLUMN password_version INTEGER NOT NULL DEFAULT 1`},
		{"storage_quota_bytes", `ALTER TABLE users ADD COLUMN storage_quota_bytes INTEGER NOT NULL DEFAULT 0`},
	}
	for _, w := range wanted {
		if cols[w.column] {
			continue
		}
		if _, err := conn.Exec(w.ddl); err != nil {
			return fmt.Errorf("alter table users.%s: %w", w.column, err)
		}
		log.Printf("migrazione: aggiunta colonna users.%s mancante", w.column)
	}
	return nil
}

// addRefreshTokenPasswordVersion aggiunge l'epoch della password alla tabella
// refresh_tokens. Le righe preesistenti NON vengono legate alla versione
// corrente: non è possibile distinguere una sessione legittima da un token
// nato dalla race reset/login, e il backfill lo renderebbe accettabile per
// sempre (la rotazione copierebbe l'epoch corrente nel successore). Le righe
// legacy (epoch 0) vengono quindi ELIMINATE: l'utente rifà il login, l'unico
// modo per attestare la password corrente. La DELETE è idempotente e copre
// anche un vecchio binario che, durante un rolling deploy, inserisca nuove
// righe con epoch 0. AuthHandler.Refresh rifiuta comunque ogni epoch 0.
func addRefreshTokenPasswordVersion(conn *sql.DB) error {
	cols, err := tableColumns(conn, "refresh_tokens")
	if err != nil {
		return err
	}
	if !cols["password_version"] {
		if _, err := conn.Exec(`ALTER TABLE refresh_tokens ADD COLUMN password_version INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("alter table refresh_tokens.password_version: %w", err)
		}
		log.Printf("migrazione: aggiunta colonna refresh_tokens.password_version mancante")
	}
	res, err := conn.Exec(`DELETE FROM refresh_tokens WHERE password_version = 0`)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n > 0 {
		log.Printf("migrazione: revocati %d refresh token legacy privi di epoch password", n)
	}
	return nil
}

// addNotesPinningColumns aggiunge is_favorite, is_pinned e order_index alla
// tabella "notes" se non sono già presenti. È sicuro chiamarla ad ogni avvio
// (idempotente): interroga PRAGMA table_info prima di ogni ALTER TABLE e
// salta le colonne già esistenti, esattamente come quarantineLegacyNotesTable
// fa per il rilevamento dello schema legacy.
func addNotesPinningColumns(conn *sql.DB) error {
	rows, err := conn.Query(`PRAGMA table_info(notes)`)
	if err != nil {
		return fmt.Errorf("pragma table_info(notes): %w", err)
	}

	existing := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("scan table_info(notes): %w", err)
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterazione table_info(notes): %w", err)
	}
	rows.Close()

	wanted := []struct {
		column string
		ddl    string
	}{
		{"is_favorite", `ALTER TABLE notes ADD COLUMN is_favorite INTEGER NOT NULL DEFAULT 0`},
		{"is_pinned", `ALTER TABLE notes ADD COLUMN is_pinned INTEGER NOT NULL DEFAULT 0`},
		{"order_index", `ALTER TABLE notes ADD COLUMN order_index INTEGER NOT NULL DEFAULT 0`},
	}
	for _, w := range wanted {
		if existing[w.column] {
			continue
		}
		if _, err := conn.Exec(w.ddl); err != nil {
			return fmt.Errorf("alter table %q: %w", w.column, err)
		}
		log.Printf("migrazione: aggiunta colonna notes.%s mancante (default 0)", w.column)
	}
	return nil
}

// addNotesCreatedAtColumn aggiunge notes.created_at se manca e riempie le
// righe storiche con updated_at. È idempotente: PRAGMA table_info prima
// dell'ALTER e UPDATE limitato alle righe ancora a 0.
func addNotesCreatedAtColumn(conn *sql.DB) error {
	cols, err := tableColumns(conn, "notes")
	if err != nil {
		return err
	}
	if !cols["created_at"] {
		if _, err := conn.Exec(`ALTER TABLE notes ADD COLUMN created_at INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("alter table notes.created_at: %w", err)
		}
		log.Printf("migrazione: aggiunta colonna notes.created_at mancante")
	}
	// Backfill idempotente anche se la colonna esisteva già (crash tra ALTER
	// e UPDATE), ma solo se ci sono righe da sanare: un UPDATE a vuoto ad
	// ogni avvio prenderebbe comunque il lock di scrittura.
	var pending int
	if err := conn.QueryRow(`SELECT 1 FROM notes WHERE created_at = 0 AND updated_at > 0 LIMIT 1`).Scan(&pending); err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("controllo backfill notes.created_at: %w", err)
	} else if err == nil {
		if _, err := conn.Exec(`UPDATE notes SET created_at = updated_at WHERE created_at = 0 AND updated_at > 0`); err != nil {
			return fmt.Errorf("backfill notes.created_at: %w", err)
		}
	}
	return nil
}

// addSyncedAtColumns aggiunge folders.synced_at / notes.synced_at e sana le
// righe con synced_at = 0/NULL in folders, notes e attachments.
//
// PERCHÉ: il cursore di pull era confrontato con updated_at, cioè con
// l'orologio del CLIENT che ha scritto la riga. Con clock skew (o con un
// dispositivo rimasto offline) una modifica pushata DOPO l'ultima pull di un
// altro dispositivo poteva avere updated_at < cursore di quest'ultimo e non
// venirgli mai consegnata. synced_at è invece assegnato dal SERVER (monotono,
// vedi handlers.SyncHandler) al momento dell'accettazione: il pull filtra
// solo su di esso, mentre updated_at resta usato esclusivamente per la
// risoluzione LWW.
//
// Il backfill gira anche quando la colonna esiste già: un crash tra ALTER e
// UPDATE lasciava righe attive con synced_at = 0, invisibili per sempre a
// ogni pull (il cursore è sempre > 0 dopo la prima sync). Le righe sanate
// ricevono synced_at sopra l'high-water mark già consegnato (e sopra
// l'orologio corrente): così ogni client le riceve alla prossima sync,
// anche con cursore recente; un timestamp storico potrebbe restare dietro
// il cursore e non essere mai consegnato. Il controllo LIMIT 1 evita una transazione
// di scrittura a ogni avvio quando non c'è nulla da sanare.
func addSyncedAtColumns(conn *sql.DB) error {
	for _, table := range []string{"folders", "notes", "attachments"} {
		cols, err := tableColumns(conn, table)
		if err != nil {
			return err
		}
		if !cols["synced_at"] {
			if _, err := conn.Exec(`ALTER TABLE ` + table + ` ADD COLUMN synced_at INTEGER NOT NULL DEFAULT 0`); err != nil {
				return fmt.Errorf("alter table %s: %w", table, err)
			}
			log.Printf("migrazione: aggiunta colonna %s.synced_at", table)
		}
		var pending int
		err = conn.QueryRow(`SELECT 1 FROM ` + table + ` WHERE synced_at IS NULL OR synced_at = 0 LIMIT 1`).Scan(&pending)
		if err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("controllo backfill %s.synced_at: %w", table, err)
		}
		if err == nil {
			res, err := conn.Exec(`UPDATE ` + table + `
				SET synced_at = MAX(COALESCE(updated_at, 0), COALESCE(deleted_at, 0), 1,
					COALESCE((SELECT value FROM sync_state WHERE key = 'stamp_hwm'), 0) + 1,
					CAST(strftime('%s', 'now') AS INTEGER) * 1000)
				WHERE synced_at IS NULL OR synced_at = 0`)
			if err != nil {
				return fmt.Errorf("backfill %s.synced_at: %w", table, err)
			}
			if n, err := res.RowsAffected(); err == nil && n > 0 {
				log.Printf("migrazione: backfill %s.synced_at su %d righe", table, n)
			}
		}
		// Indici di pull e di purge: creati qui, dove synced_at esiste di
		// sicuro anche su DB legacy. L'indice di purge è parziale su
		// synced_at, la colonna del range "synced_at < ?" della DELETE
		// (il vecchio indice su deleted_at non serviva il confronto).
		var indexes []string
		switch table {
		case "folders":
			indexes = []string{createFoldersSyncedIndex, createFoldersPurgeIndex}
		case "notes":
			indexes = []string{createNotesSyncedIndex, createNotesPurgeIndex}
		case "attachments":
			indexes = []string{createAttachmentsSyncedIndex, createAttachmentsPurgeIndex}
		}
		for _, index := range indexes {
			if _, err := conn.Exec(index); err != nil {
				return fmt.Errorf("index %s.synced_at: %w", table, err)
			}
		}
	}
	return nil
}

// userIDInPrimaryKey indica se user_id fa parte della chiave primaria della
// tabella. Serve a distinguere lo schema nuovo (PK composita) da quello
// storico (PK sul solo id), che va ricostruito una sola volta.
func userIDInPrimaryKey(conn *sql.DB, table string) (bool, error) {
	rows, err := conn.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, fmt.Errorf("pragma table_info(%s): %w", table, err)
	}
	defer rows.Close()

	found := false
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return false, fmt.Errorf("scan table_info(%s): %w", table, err)
		}
		if name == "user_id" {
			found = pk > 0
		}
	}
	return found, rows.Err()
}

// migrateCompositePrimaryKeys porta notes/folders dalla PK globale su id alla
// PK composita (user_id, id). SQLite non supporta ALTER TABLE per cambiare una
// chiave primaria: serve ricostruire la tabella. L'operazione è transazionale:
// gli eventuali orfani vengono prima copiati in archivi additivi senza FK e
// poi esclusi dalle tabelle attive, che mantengono il vincolo verso users(id).
// Un errore/riavvio prima del commit lascia intatta la tabella originale e non
// un archivio parziale. Gli indici vengono ricreati subito e i trigger vengono
// ricreati da addOwnershipTriggers/addFolderCycleTriggers al passo successivo
// (DROP TABLE li elimina insieme alla tabella).
type compositePKSpec struct {
	table      string
	columns    string
	columnsDDL string
	indexes    []string
}

func migrateCompositePrimaryKeys(conn *sql.DB) error {
	specs := []compositePKSpec{
		{
			table:      "folders",
			columns:    "id, user_id, name, parent_id, updated_at, synced_at, deleted_at",
			columnsDDL: foldersTableColumns,
			indexes: []string{
				createFoldersParentIndex,
				createFoldersPurgeIndex,
				createFoldersSyncedIndex,
			},
		},
		{
			table:      "notes",
			columns:    "id, user_id, title, content, folder_id, is_favorite, is_pinned, order_index, created_at, updated_at, synced_at, deleted_at",
			columnsDDL: notesTableColumns,
			indexes: []string{
				createNotesFolderIndex,
				createNotesPurgeIndex,
				createNotesSyncedIndex,
			},
		},
	}

	for _, s := range specs {
		composite, err := userIDInPrimaryKey(conn, s.table)
		if err != nil {
			return err
		}
		if composite {
			continue
		}
		if err := rebuildWithCompositePK(conn, s); err != nil {
			return fmt.Errorf("rebuild %s: %w", s.table, err)
		}
		log.Printf("migrazione: %s ricreata con chiave primaria (user_id, id)", s.table)
	}
	return nil
}

func rebuildWithCompositePK(conn *sql.DB, s compositePKSpec) (retErr error) {
	tmp := s.table + "__composite_pk"
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			rollbackErr = fmt.Errorf("rollback rebuild %s: %w", s.table, rollbackErr)
			if retErr == nil {
				retErr = rollbackErr
			} else {
				retErr = errors.Join(retErr, rollbackErr)
			}
		}
	}()

	// Le versioni storiche potevano lasciare righe orfane quando
	// foreign_keys era disattivato sulla connessione. La tabella nuova
	// mantiene correttamente il vincolo users(id): prima del rebuild
	// archiviamo quindi, nella stessa transazione, tutte le righe prive di
	// proprietario. L'archivio non ha FK verso users e conserva i valori
	// originali; non viene letto dal protocollo applicativo.
	archived, backupTable, err := archiveOrphanRows(tx, s)
	if err != nil {
		return err
	}
	if archived > 0 {
		log.Printf("migrazione: %s: archiviate %d righe senza utente in %s; escluse dalla tabella attiva", s.table, archived, backupTable)
	}

	if _, err := tx.Exec(`DROP TABLE IF EXISTS ` + tmp); err != nil {
		return err
	}
	if _, err := tx.Exec(`CREATE TABLE ` + tmp + ` ` + s.columnsDDL); err != nil {
		return err
	}
	// Solo le righe con un proprietario esistente possono entrare nella
	// nuova tabella, che conserva la FK users(id) e la PK composita.
	if _, err := tx.Exec(`INSERT INTO ` + tmp + ` (` + s.columns + `) SELECT ` + s.columns + ` FROM ` + s.table + ` AS source WHERE ` + ownedByUserPredicate); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP TABLE ` + s.table); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE ` + tmp + ` RENAME TO ` + s.table); err != nil {
		return err
	}
	for _, index := range s.indexes {
		if _, err := tx.Exec(index); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// sqlQueryRower è l'interfaccia minima condivisa da *sql.DB e *sql.Tx per
// cercare un nome tabella libero senza eseguire DDL dinamica da input esterno.
type sqlQueryRower interface {
	QueryRow(query string, args ...any) *sql.Row
}

// nextAvailableTableName restituisce base o il primo suffisso numerico libero.
// Il confronto non distingue maiuscole/minuscole, come gli identificatori SQLite,
// per non collidere con backup legacy/orfani già presenti nel database.
func nextAvailableTableName(queryer sqlQueryRower, base string) (string, error) {
	for suffix := 1; ; suffix++ {
		name := base
		if suffix > 1 {
			name = fmt.Sprintf("%s_%d", base, suffix)
		}
		var exists int
		if err := queryer.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name = ? COLLATE NOCASE)`, name).Scan(&exists); err != nil {
			return "", fmt.Errorf("verifica nome tabella %s: %w", name, err)
		}
		if exists == 0 {
			return name, nil
		}
	}
}

// ownedByUserPredicate è l'unica definizione della regola di proprietà usata
// dal rebuild: conteggio, copia in archivio e reinserimento devono concordare.
const ownedByUserPredicate = `EXISTS (SELECT 1 FROM users WHERE users.id = source.user_id)`

// archiveOrphanRows copia le righe senza proprietario in una tabella
// additiva priva di FK. La copia e il rebuild vengono committati insieme:
// qualunque errore lascia intatta la tabella sorgente e non un archivio
// parziale. Il nome libero evita collisioni con backup preesistenti.
func archiveOrphanRows(tx *sql.Tx, s compositePKSpec) (int64, string, error) {
	var count int64
	countQuery := `SELECT COUNT(*) FROM ` + s.table + ` AS source WHERE NOT (` + ownedByUserPredicate + `)`
	if err := tx.QueryRow(countQuery).Scan(&count); err != nil {
		return 0, "", fmt.Errorf("conteggio righe senza proprietario in %s: %w", s.table, err)
	}
	if count == 0 {
		return 0, "", nil
	}

	backupTable, err := nextAvailableTableName(tx, s.table+"_orphans_backup")
	if err != nil {
		return 0, "", err
	}
	archiveColumns := strings.ReplaceAll(s.columnsDDL, userIDForeignKey, "")
	if _, err := tx.Exec(`CREATE TABLE ` + backupTable + ` ` + archiveColumns); err != nil {
		return 0, "", fmt.Errorf("creazione archivio %s: %w", backupTable, err)
	}
	copyQuery := `INSERT INTO ` + backupTable + ` (` + s.columns + `) SELECT ` + s.columns + ` FROM ` + s.table + ` AS source WHERE NOT (` + ownedByUserPredicate + `)`
	result, err := tx.Exec(copyQuery)
	if err != nil {
		return 0, "", fmt.Errorf("archiviazione righe senza proprietario da %s: %w", s.table, err)
	}
	copied, err := result.RowsAffected()
	if err != nil {
		return 0, "", fmt.Errorf("conteggio righe archiviate da %s: %w", s.table, err)
	}
	if copied != count {
		return 0, "", fmt.Errorf("archivio %s incompleto: copiate %d righe su %d", backupTable, copied, count)
	}
	return copied, backupTable, nil
}

// tableColumns restituisce l'insieme dei nomi colonna di una tabella.
func tableColumns(conn *sql.DB, table string) (map[string]bool, error) {
	rows, err := conn.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return nil, fmt.Errorf("pragma table_info(%s): %w", table, err)
	}
	defer rows.Close()
	cols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return nil, fmt.Errorf("scan table_info(%s): %w", table, err)
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

// quarantineLegacyNotesTable rileva lo schema "notes" della generazione
// precedente (path-based: colonna relative_path, senza folder_id) e lo mette
// da parte rinominandolo in "notes_legacy_backup" invece di cancellarlo: i
// dati storici restano ispezionabili/esportabili manualmente da un
// amministratore, ma non interferiscono con il nuovo schema ID-based (che
// userebbe altrimenti lo stesso nome "notes" con colonne incompatibili).
// Su un'installazione nuova (colonna relative_path assente o tabella
// inesistente) questa funzione è un no-op.
func quarantineLegacyNotesTable(conn *sql.DB) error {
	cols, err := tableColumns(conn, "notes")
	if err != nil {
		return err
	}
	// Tabella assente (installazione nuova), oppure già nel nuovo schema
	// (folder_id presente): nulla da fare. Con lo schema legacy la tabella
	// esiste e ha relative_path.
	if len(cols) == 0 || !cols["relative_path"] || cols["folder_id"] {
		return nil
	}

	backupTable, err := nextAvailableTableName(conn, "notes_legacy_backup")
	if err != nil {
		return err
	}
	if _, err := conn.Exec(`ALTER TABLE notes RENAME TO ` + backupTable); err != nil {
		return fmt.Errorf("rename notes -> %s: %w", backupTable, err)
	}
	log.Printf("migrazione: rilevato schema 'notes' legacy path-based, rinominato in '%s' (dati preservati, non più in uso). Il nuovo schema ID-based (folders/notes) viene creato da zero.", backupTable)
	return nil
}
