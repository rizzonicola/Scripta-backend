package handlers

import (
	"fmt"
	"net/http"
	"strings"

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
	filename := sanitizeFilename(title) + ".md"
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

// sanitizeFilename produce un nome file sicuro a partire dal titolo di una
// nota: rimuove i separatori di percorso e i caratteri tipicamente non validi
// nei nomi file su Windows/macOS/Linux, e ricade su "nota" se il titolo,
// dopo la pulizia, risultasse vuoto.
func sanitizeFilename(title string) string {
	title = strings.TrimSpace(title)
	// I caratteri di controllo (CR/LF inclusi) non possono finire in un
	// header HTTP: senza questa rimozione un titolo come "x\r\nSet-Cookie:"
	// verrebbe interpolato in Content-Disposition e potrebbe iniettare
	// header aggiuntivi (response splitting) se il server non li rifiuta.
	title = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, title)
	title = filenameReplacer.Replace(title)
	if title == "" {
		title = "nota"
	}
	return title
}
