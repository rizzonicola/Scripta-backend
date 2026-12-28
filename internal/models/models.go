package models

import "encoding/json"

// User rappresenta un utente registrato dell'applicazione.
type User struct {
	ID           string
	Username     string
	PasswordHash string
	// PasswordVersion cambia a ogni reset password. È inclusa nei JWT e
	// confrontata a ogni richiesta autenticata: un login che ha letto l'hash
	// vecchio e termina dopo un reset non può produrre un token valido.
	PasswordVersion int64
	CreatedAt       int64  // unix millis
	BlockedAt       *int64 // nil = account attivo; non-nil = bloccato dall'admin
	// RateLimitExempt disattiva il rate limit per-utente della sync. Ha
	// effetto solo quando il limite globale è attivo.
	RateLimitExempt bool
	// StorageQuotaBytes è il tetto dello spazio di sincronizzazione
	// dell'account. 0 = illimitato (restano i limiti fisici del server).
	StorageQuotaBytes int64
	// StorageUsageBytes è lo spazio conteggiato dalla quota: note e cartelle,
	// blob completati e metadati allegati (tombstone inclusi). Valorizzato solo
	// da UsersRepo.List (dashboard admin).
	StorageUsageBytes int64
}

// Folder rappresenta una cartella nell'albero gerarchico dell'utente.
//
// NOTA ARCHITETTURALE: la gerarchia è interamente ID-based. Una cartella non
// ha alcun concetto di "percorso" testuale: la sua posizione nell'albero è
// determinata unicamente da ParentID (nil per una cartella radice). Spostare
// una cartella significa scrivere un nuovo ParentID: nessun rename o riscrittura
// di percorsi figli. Il contenuto delle note vive nel database (Note.Content);
// i byte degli allegati vivono invece nello store blob, in percorsi derivati
// esclusivamente da user_id e SHA-256, mai dalla gerarchia delle cartelle.
type Folder struct {
	ID        string
	UserID    string
	Name      string
	ParentID  *string // nil = cartella radice
	UpdatedAt int64   // unix millis UTC (orologio CLIENT), usato SOLO per la risoluzione LWW
	SyncedAt  int64   // unix millis (orologio SERVER, monotono), usato SOLO come cursore di pull
	DeletedAt *int64  // nil = attiva; non-nil = soft-deleted (tombstone)
}

// Note rappresenta una nota. Il contenuto Markdown è una colonna del
// database (Content), non un file su disco: per le note non esistono percorsi
// filesystem da risolvere. Gli allegati usano invece lo store blob separato.
type Note struct {
	ID         string
	UserID     string
	Title      string
	Content    string
	FolderID   *string // nil = nota nella radice ("Tutte le note" la mostra comunque)
	IsFavorite bool
	IsPinned   bool
	OrderIndex int
	CreatedAt  int64  // unix millis UTC (orologio CLIENT), data di creazione modificabile
	UpdatedAt  int64  // unix millis UTC (orologio CLIENT), usato SOLO per la risoluzione LWW
	SyncedAt   int64  // unix millis (orologio SERVER, monotono), usato SOLO come cursore di pull
	DeletedAt  *int64 // nil = attiva; non-nil = soft-deleted (tombstone)
}

// FolderDTO è la rappresentazione JSON di una cartella scambiata durante la
// sync, sia in push (client -> server) sia in pull (server -> client).
type FolderDTO struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	ParentID  *string `json:"parent_id"`
	UpdatedAt int64   `json:"updated_at"`
	DeletedAt *int64  `json:"deleted_at"`
}

// NoteDTO è la rappresentazione JSON di una nota scambiata durante la sync.
//
// IsFavorite/IsPinned/OrderIndex viaggiano nel protocollo di sync esattamente
// come title/content/folder_id: sono metadati mutabili dell'entità "nota", e
// come tali soggetti alla stessa risoluzione LWW basata su UpdatedAt. Prima
// della loro introduzione qui, lo stato "pinned" impostato sul client non
// veniva MAI inviato al server (il DTO non aveva il campo) né, di
// conseguenza, mai restituito dalla pull: il giro di sync successivo
// applicava comunque localmente la nota appena echeggiata dal server con
// updated_at >= a quello locale, sovrascrivendo silenziosamente isPinned con
// il default false. Vedi lo stesso commento in NoteChangeDto lato client.
//
// CreatedAt segue la stessa regola: è la data di creazione modificabile
// dall'utente, non un valore immutabile. È obbligatorio: il server rifiuta
// le note che non lo inviano.
type NoteDTO struct {
	ID         string  `json:"id"`
	Title      string  `json:"title"`
	Content    string  `json:"content"`
	FolderID   *string `json:"folder_id"`
	IsFavorite bool    `json:"is_favorite"`
	IsPinned   bool    `json:"is_pinned"`
	OrderIndex int     `json:"order_index"`
	CreatedAt  int64   `json:"created_at"`
	UpdatedAt  int64   `json:"updated_at"`
	DeletedAt  *int64  `json:"deleted_at"`
}

// AttachmentDTO è la rappresentazione JSON dei metadati di un allegato.
type AttachmentDTO struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	FolderID   *string `json:"folder_id"`
	Kind       string  `json:"kind"`
	Mime       string  `json:"mime"`
	SizeBytes  int64   `json:"size_bytes"`
	SHA256     string  `json:"sha256"`
	IsFavorite bool    `json:"is_favorite"`
	IsPinned   bool    `json:"is_pinned"`
	CreatedAt  int64   `json:"created_at"`
	UpdatedAt  int64   `json:"updated_at"`
	DeletedAt  *int64  `json:"deleted_at"`
}

// Attachment è una riga di metadati allegato persistita per utente.
type Attachment struct {
	ID         string
	UserID     string
	Name       string
	FolderID   *string
	Kind       string
	Mime       string
	SizeBytes  int64
	SHA256     string
	IsFavorite bool
	IsPinned   bool
	CreatedAt  int64
	UpdatedAt  int64
	SyncedAt   int64
	DeletedAt  *int64
}

// Blob indicizza il contenuto completato sul filesystem per un singolo utente.
type Blob struct {
	UserID    string
	SHA256    string
	Mime      string
	SizeBytes int64
	CreatedAt int64
}

// BlobUpload rappresenta una sessione di upload riprendibile.
type BlobUpload struct {
	ID        string
	UserID    string
	SHA256    string
	MimeHint  string
	SizeBytes int64
	CreatedAt int64
	UpdatedAt int64
	ExpiresAt int64
}

// BlobConfigResponse pubblica limiti e formati supportati dalle rotte blob.
type BlobConfigResponse struct {
	Enabled          bool     `json:"enabled"`
	MaxFileBytes     int64    `json:"max_file_bytes"`
	ChunkBytes       int64    `json:"chunk_bytes"`
	MinChunkBytes    int64    `json:"min_chunk_bytes"`
	MaxChunkBytes    int64    `json:"max_chunk_bytes"`
	AllowedMIME      []string `json:"allowed_mime"`
	UploadTTLSeconds int64    `json:"upload_ttl_seconds"`
}

// SyncRequest è il body di POST /api/v1/sync.
//
// LastSyncedAt è il "cursore" di pull del client: il server_time (unix
// millis, tempo SERVER) restituito dall'ultima sync riuscita. Il server lo
// confronta SOLO con synced_at (stamp del server). Folders e Notes sono le
// entità modificate localmente e non ancora inviate: il client le individua
// con un flag "dirty" locale, NON confrontando il proprio updated_at con il
// cursore (orologi diversi: con clock skew si perderebbero modifiche). Gli
// allegati sono inclusi solo quando il client invia esplicitamente la chiave
// attachments, anche se l'array è vuoto.
type SyncRequest struct {
	LastSyncedAt int64           `json:"last_synced_at"`
	Folders      []FolderDTO     `json:"folders"`
	Notes        []NoteDTO       `json:"notes"`
	Attachments  []AttachmentDTO `json:"attachments,omitempty"`
	// AttachmentsOptIn distingue una chiave assente da un array presente ma vuoto.
	AttachmentsOptIn bool `json:"-"`
	// Ordering è presente SOLO quando il client ha modifiche locali di
	// posizionamento da inviare. Assente = non toccare lo stato del server.
	Ordering *OrderingPush `json:"ordering,omitempty"`
}

// OrderingPush contiene l'intero blob di posizionamento (ordine cartelle,
// ordinamento per vista e ordini manuali delle note) e la versione su cui il
// client ha costruito la modifica. Se la versione non coincide con quella
// corrente, il server ignora il push e restituisce lo stato autoritativo:
// così un client rimasto offline a lungo non sovrascrive un reset o modifiche
// più recenti fatte altrove.
type OrderingPush struct {
	BaseVersion int64           `json:"base_version"`
	Data        json.RawMessage `json:"data"`
}

// OrderingState è lo stato di posizionamento restituito al client.
type OrderingState struct {
	Version int64           `json:"version"`
	Data    json.RawMessage `json:"data"`
}

// StorageInfo comunica al client l'occupazione e il tetto dell'account.
// QuotaBytes = 0 significa illimitato.
type StorageInfo struct {
	UsageBytes int64 `json:"usage_bytes"`
	QuotaBytes int64 `json:"quota_bytes"`
}

// SyncResponse è la risposta di POST /api/v1/sync.
//
// ServerTime è lo stamp monotono del server assegnato a questa sync: il
// client lo salva come proprio LastSyncedAt per la sync successiva. È
// l'unico orologio che conta per il cursore; updated_at (orologio del
// client) serve solo alla risoluzione LWW.
//
// Folders e Notes contengono le entità dell'utente con synced_at in
// (SyncRequest.LastSyncedAt, ServerTime], calcolato DOPO aver applicato il
// push. Attachments segue lo stesso intervallo, ma è presente solo quando il
// client ha richiesto l'opt-in e il server annuncia la capability. La pull
// include in un colpo solo:
//   - le modifiche remote arrivate da altri dispositivi dall'ultima sync;
//   - le voci che il client ha appena inviato e che sono state accettate
//     (utile come conferma/eco, il client può ignorarle o usarle per
//     verificare che id/updated_at coincidano);
//   - le voci in cui il client ha PERSO il conflitto LWW: la versione
//     autoritativa del server (più recente di quella inviata) viene
//     restituita qui, così il client la applica localmente.
//
// Non esistono più liste separate "accepted"/"server_wins": la pull unificata
// è già la risposta corretta in tutti e tre i casi, il che semplifica sia il
// protocollo sia il client (non deve più distinguere i tre casi).
//
// FullResync è true quando il cursore inviato dal client è più vecchio della
// finestra di retention dei tombstone (o non plausibile): i tombstone che il
// client non ha mai visto potrebbero essere già stati eliminati fisicamente,
// quindi il server risponde con lo stato COMPLETO dell'utente e il client
// deve eliminare le righe locali "pulite" che non compaiono nella risposta.
//
// Caps (Y-14) è additivo: le app 0.9.x leggono per chiave e lo ignorano.
type SyncResponse struct {
	ServerTime int64       `json:"server_time"`
	FullResync bool        `json:"full_resync"`
	Folders    []FolderDTO `json:"folders"`
	Notes      []NoteDTO   `json:"notes"`
	// Puntatore necessario: nil omette la chiave, mentre &[] serializza attachments: [].
	Attachments *[]AttachmentDTO `json:"attachments,omitempty"`
	Caps        Caps             `json:"caps"`
	// Ordering è sempre presente nei server che supportano la funzione:
	// assente = server precedente, quindi il client non deve applicare nulla.
	Ordering *OrderingState `json:"ordering,omitempty"`
	Storage  StorageInfo    `json:"storage"`
}

// ProtoHeader è l'header di risposta con la versione del contratto
// (stesso valore di Caps.Proto). Compare su /healthz e sulle risposte 200 di
// POST /api/v1/sync.
const ProtoHeader = "X-Scripta-Proto"

// Caps annuncia al client quali funzioni opzionali del protocollo il server
// supporta (Y-14). Regole (II-E del report): una chiave assente vale false, una
// chiave sconosciuta si ignora, e un client che non vede una capability si
// comporta come con il server 2.1.0.
//
// Attachments viene emessa solo quando il filesystem blob è disponibile e la
// funzione è attiva. Le altre chiavi previste (req_gzip, page, echo_opt, renew)
// si aggiungeranno SOLO insieme alla funzione che annunciano.
type Caps struct {
	// Proto è la versione del contratto: 1 = server senza caps (2.1.0 e
	// precedenti, mai emesso), 2 = server che annuncia le caps.
	Proto       int  `json:"proto"`
	Attachments bool `json:"attachments,omitempty"`
}

// ServerCaps sono le capability di questo binario.
var ServerCaps = Caps{Proto: 2}

// RejectedItem descrive un singolo record del batch di push rifiutato dal
// server (es. folder_id/parent_id inesistente o di un altro utente).
type RejectedItem struct {
	Kind   string `json:"kind"` // "folder" | "note" | "attachment"
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// SyncRejectedResponse è il body dell'errore 422 restituito da POST
// /api/v1/sync quando almeno un record è stato rifiutato. In quel caso il
// server ha eseguito il ROLLBACK dell'intero batch (nessuna modifica
// applicata) e il client NON deve avanzare il proprio cursore.
type SyncRejectedResponse struct {
	Error    string         `json:"error"`
	Rejected []RejectedItem `json:"rejected"`
}

// UserSettings rappresenta le preferenze dell'utente (tema, font, lingua, layout).
// Viene salvata come singola colonna JSON nel DB (tabella user_settings) per
// restare flessibile senza dover fare migrazioni ad ogni nuova preferenza.
type UserSettings struct {
	Theme       string  `json:"theme"`        // es. "light" | "dark" | "system"
	ColorScheme string  `json:"color_scheme"` // "dark_teal" | "oled" | "nord" | "midnight_purple" | "forest" | "coffee" | "clean_light" | "solarized_light"
	Language    string  `json:"language"`     // "it" | "en" | "fr" | "system"
	FontFamily  string  `json:"font_family"`  // es. "Inter", "JetBrains Mono"
	FontSize    int     `json:"font_size"`    // in px/pt
	LineSpacing float64 `json:"line_spacing"` // es. 1.0, 1.5
	Layout      string  `json:"layout"`       // es. "single_pane", "split", "grid"
	UpdatedAt   int64   `json:"updated_at"`   // unix millis
}

// DefaultUserSettings restituisce le preferenze di default per un utente
// che non ha ancora mai salvato impostazioni personalizzate.
func DefaultUserSettings() UserSettings {
	return UserSettings{
		Theme:       "system",
		ColorScheme: "dark_teal",
		Language:    "it",
		FontFamily:  "Inter",
		FontSize:    16,
		LineSpacing: 1.6,
		Layout:      "split",
	}
}

// LoginRequest è il body di POST /api/v1/auth/login.
type LoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// LoginResponse è la risposta di POST /api/v1/auth/login e
// POST /api/v1/auth/refresh. I campi token/expires_at restano invariati per
// i client esistenti; refresh_token/refresh_expires_at sono additivi.
type LoginResponse struct {
	Token            string `json:"token"`
	ExpiresAt        int64  `json:"expires_at"`
	RefreshToken     string `json:"refresh_token,omitempty"`
	RefreshExpiresAt int64  `json:"refresh_expires_at,omitempty"`
	UserID           string `json:"user_id"`
	Username         string `json:"username"`
}

// RefreshRequest è il body di POST /api/v1/auth/refresh.
type RefreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

// LogoutRequest è il body opzionale di POST /api/v1/auth/logout. Se il client
// invia il refresh token, il logout revoca l'intera famiglia del dispositivo
// anche quando l'access token è già scaduto.
type LogoutRequest struct {
	RefreshToken string `json:"refresh_token"`
}
