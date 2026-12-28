package handlers

import (
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"notes-server/internal/db"
	"notes-server/internal/httpx"
	"notes-server/internal/middleware"
)

// NotesHandler.DownloadMarkdown è instradata su un unico pattern piatto
// ("/api/v1/notes/download", registrato in main.go) perché lo stdlib
// http.ServeMux di questo progetto non usa i pattern con wildcard "{id}"
// introdotti in Go 1.22: l'ID della nota arriva quindi come query string
// (?id=...), non come segmento di path.

// NotesHandler espone operazioni di sola lettura/utilità sulle note che non
// fanno parte del protocollo di sync vero e proprio (quello è interamente
// gestito da SyncHandler). Oggi l'unica di queste è l'export di una singola
// nota come file Markdown grezzo, utile per il download diretto dal browser
// o da un client che non vuole implementare la logica di sync solo per
// leggere una nota.
//
// A differenza della generazione precedente, qui non c'è alcun filesystem da
// interrogare: il contenuto vive nella colonna "content" della tabella
// "notes", quindi non esiste più alcuna possibilità di path traversal né
// necessità di validare/risolvere percorsi.
type NotesHandler struct {
	Notes *db.NotesRepo
}

func NewNotesHandler(notes *db.NotesRepo) *NotesHandler {
	return &NotesHandler{Notes: notes}
}

// DownloadMarkdown gestisce GET /api/v1/notes/download?id=<uuid>, restituendo
// il contenuto della nota come allegato text/markdown scaricabile. Risponde
// 404 sia se la nota non esiste sia se è di un altro utente (Get è già
// filtrato per user_id) sia se è un tombstone (deleted_at valorizzato): in
// tutti e tre i casi non c'è nulla di legittimo da scaricare.
func (h *NotesHandler) DownloadMarkdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpx.WriteError(w, http.StatusMethodNotAllowed, "metodo non consentito")
		return
	}

	ctx := r.Context()
	userID, ok := middleware.UserIDFromContext(ctx)
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "utente non autenticato")
		return
	}

	noteID := r.URL.Query().Get("id")
	if noteID == "" {
		httpx.WriteError(w, http.StatusBadRequest, "parametro 'id' mancante")
		return
	}

	note, err := h.Notes.Get(ctx, userID, noteID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "errore lettura nota")
		return
	}
	if note == nil || note.DeletedAt != nil {
		httpx.WriteError(w, http.StatusNotFound, "nota non trovata")
		return
	}

	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", markdownContentDisposition(note.Title))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(note.Content))
}

// markdownContentDisposition conserva il parametro filename esistente per i
// client meno recenti e aggiunge filename* UTF-8 secondo RFC 5987/6266 per i
// client che supportano i nomi file internazionali. Sanitizza qui il titolo,
// così nessun chiamante può interpolare input grezzo nell'header.
func markdownContentDisposition(title string) string {
	// Tetto complessivo ~200 byte, estensione .md inclusa e preservata.
	filename := sanitizeFilenameWithFallback(title, "nota", maxFilenameBytes-len(".md")) + ".md"
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, filename, encodeRFC5987(filename))
}

func encodeRFC5987(value string) string {
	const hex = "0123456789ABCDEF"
	var encoded strings.Builder
	encoded.Grow(len(value))
	for i := 0; i < len(value); i++ {
		b := value[i]
		if isRFC5987AttrChar(b) {
			encoded.WriteByte(b)
			continue
		}
		encoded.WriteByte('%')
		encoded.WriteByte(hex[b>>4])
		encoded.WriteByte(hex[b&0x0f])
	}
	return encoded.String()
}

func isRFC5987AttrChar(b byte) bool {
	return b >= 'a' && b <= 'z' ||
		b >= 'A' && b <= 'Z' ||
		b >= '0' && b <= '9' ||
		strings.ContainsRune("!#$&+-.^_`|~", rune(b))
}

// filenameReplacer è package-level e non ricreato ad ogni chiamata: un
// *strings.Replacer costruito con NewReplacer alloca internamente una
// tabella di lookup, farlo per ogni singola richiesta di download è uno
// spreco (l'oggetto è immutabile e completamente riutilizzabile, e
// *strings.Replacer è safe per l'uso concorrente).
var filenameReplacer = strings.NewReplacer(
	"/", "-", "\\", "-", ":", "-", "*", "-", "?", "-",
	"\"", "-", "<", "-", ">", "-", "|", "-", "\x00", "",
)

// maxFilenameBytes è il tetto per i nomi file di download: sotto i limiti
// dei filesystem comuni (255 byte) con margine per l'estensione.
const maxFilenameBytes = 200

// sanitizeFilename produce un nome file sicuro a partire dal titolo di una
// nota: rimuove i separatori di percorso e i caratteri tipicamente non validi
// nei nomi file su Windows/macOS/Linux, e ricade su "nota" se il titolo,
// dopo la pulizia, risultasse vuoto.
func sanitizeFilename(title string) string {
	return sanitizeFilenameWithFallback(title, "nota", maxFilenameBytes)
}

// sanitizeFilenameWithFallback è la sanitizzazione comune per note e
// allegati; cambia solo il fallback per i nomi che si svuotano ("nota" per
// le note, "blob" per gli allegati senza nome).
func sanitizeFilenameWithFallback(name, fallback string, maxBytes int) string {
	name = strings.TrimSpace(name)
	// I caratteri di controllo (CR/LF inclusi) non possono finire in un
	// header HTTP: senza questa rimozione un titolo come "x\r\nSet-Cookie:"
	// verrebbe interpolato in Content-Disposition e potrebbe iniettare
	// header aggiuntivi (response splitting) se il server non li rifiuta.
	// Via anche controlli bidi e zero-width: un nome come "foto\u202egnp.exe"
	// si legge al contrario a schermo e maschera la vera estensione.
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f ||
			(r >= 0x202a && r <= 0x202e) || // bidi embedding/override
			(r >= 0x2066 && r <= 0x2069) || // bidi isolates
			(r >= 0x200b && r <= 0x200f) || // zero-width + LRM/RLM
			r == 0xfeff {
			return -1
		}
		return r
	}, name)
	name = filenameReplacer.Replace(name)
	// Niente punto o spazio finale: Windows li rimuove in silenzio e il nome
	// salvato non coinciderebbe con quello mostrato.
	name = strings.TrimRight(name, ". ")
	if name == "" {
		return fallback
	}
	name = capFilenameBytes(name, maxBytes)
	name = strings.TrimRight(name, ". ")
	if name == "" {
		return fallback
	}
	if isWindowsReservedName(name) {
		name = capFilenameBytes("_"+name, maxBytes)
	}
	return name
}

// capFilenameBytes tronca a maxBytes senza spezzare una sequenza UTF-8 e
// preservando l'estensione finale (se ragionevole), così "lungo….pdf"
// resta un .pdf anche dopo il taglio.
func capFilenameBytes(name string, maxBytes int) string {
	if maxBytes <= 0 || len(name) <= maxBytes {
		return name
	}
	ext := ""
	if dot := strings.LastIndexByte(name, '.'); dot > 0 && len(name)-dot <= 16 {
		ext = name[dot:]
	}
	stem := name[:len(name)-len(ext)]
	budget := maxBytes - len(ext)
	if budget < 0 {
		budget = 0
		ext = ""
	}
	if len(stem) > budget {
		stem = stem[:budget]
		// Indietro fino a un confine di runa valido.
		for len(stem) > 0 && !utf8.ValidString(stem) {
			stem = stem[:len(stem)-1]
		}
	}
	return stem + ext
}

// isWindowsReservedName riconosce i nomi device riservati di Windows
// (CON, PRN, AUX, NUL, COM1-9, LPT1-9), anche con estensione ("nul.txt").
func isWindowsReservedName(name string) bool {
	base := name
	if dot := strings.IndexByte(base, '.'); dot >= 0 {
		base = base[:dot]
	}
	base = strings.ToUpper(strings.TrimRight(base, ". "))
	switch base {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) {
		return base[3] >= '1' && base[3] <= '9'
	}
	return false
}
