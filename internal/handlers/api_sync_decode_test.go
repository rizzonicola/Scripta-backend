package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"notes-server/internal/httpx"
	"notes-server/internal/models"
)

// legacyDecodeSyncRequest è la vecchia decodifica in tre passate, tenuta solo
// per il fuzz di equivalenza e per misurare il "prima" del benchmark SCR-05.
func legacyDecodeSyncRequest(w http.ResponseWriter, r *http.Request, maxBytes int64) (*models.SyncRequest, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)

	var env struct {
		LastSyncedAt int64           `json:"last_synced_at"`
		Folders      json.RawMessage `json:"folders"`
		Notes        json.RawMessage `json:"notes"`
		Attachments  json.RawMessage `json:"attachments"`
		Ordering     json.RawMessage `json:"ordering"`
	}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&env); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			httpx.WriteError(w, http.StatusRequestEntityTooLarge, "payload troppo grande")
		} else {
			httpx.WriteError(w, http.StatusBadRequest, "body JSON non valido")
		}
		return nil, false
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		httpx.WriteError(w, http.StatusBadRequest, "body JSON non valido")
		return nil, false
	}

	nFolders, err := legacyCountJSONArray(env.Folders)
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "body JSON non valido")
		return nil, false
	}
	nNotes, err := legacyCountJSONArray(env.Notes)
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "body JSON non valido")
		return nil, false
	}
	nAttachments, err := legacyCountJSONArray(env.Attachments)
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "body JSON non valido")
		return nil, false
	}
	if nFolders+nNotes+nAttachments > maxBatchSize {
		httpx.WriteError(w, http.StatusRequestEntityTooLarge, "troppi elementi nel batch")
		return nil, false
	}

	req := &models.SyncRequest{LastSyncedAt: env.LastSyncedAt}
	if len(env.Folders) > 0 {
		if err := json.Unmarshal(env.Folders, &req.Folders); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "body JSON non valido")
			return nil, false
		}
	}
	if len(env.Notes) > 0 {
		if err := json.Unmarshal(env.Notes, &req.Notes); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "body JSON non valido")
			return nil, false
		}
	}
	if len(env.Attachments) > 0 && !bytes.Equal(bytes.TrimSpace(env.Attachments), []byte("null")) {
		req.AttachmentsOptIn = true
		if err := json.Unmarshal(env.Attachments, &req.Attachments); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "body JSON non valido")
			return nil, false
		}
	}
	if len(env.Ordering) > 0 && !bytes.Equal(bytes.TrimSpace(env.Ordering), []byte("null")) {
		var push models.OrderingPush
		if err := json.Unmarshal(env.Ordering, &push); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "body JSON non valido")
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
	return req, true
}

func legacyCountJSONArray(raw json.RawMessage) (int, error) {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return 0, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return 0, err
	}
	d, ok := tok.(json.Delim)
	if !ok || d != '[' {
		return 0, errors.New("atteso un array JSON")
	}
	count := 0
	for dec.More() {
		count++
		if count > maxBatchSize {
			return count, nil
		}
		if err := legacySkipJSONValue(dec); err != nil {
			return 0, err
		}
	}
	tok, err = dec.Token()
	if err != nil {
		return 0, err
	}
	if d, ok := tok.(json.Delim); !ok || d != ']' {
		return 0, errors.New("array JSON non chiuso")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return 0, errors.New("contenuto extra dopo l'array")
	}
	return count, nil
}

func legacySkipJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch d {
	case '{':
		for dec.More() {
			if _, err := dec.Token(); err != nil {
				return err
			}
			if err := legacySkipJSONValue(dec); err != nil {
				return err
			}
		}
		_, err := dec.Token()
		return err
	case '[':
		for dec.More() {
			if err := legacySkipJSONValue(dec); err != nil {
				return err
			}
		}
		_, err := dec.Token()
		return err
	default:
		return errors.New("delimitatore JSON inatteso")
	}
}

// sameSyncRequest confronta i campi del contratto; nil e slice vuota sono
// equivalenti (il vecchio decoder da "[]" produceva una slice vuota non nil).
func sameSyncRequest(a, b *models.SyncRequest) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.LastSyncedAt != b.LastSyncedAt || a.AttachmentsOptIn != b.AttachmentsOptIn {
		return false
	}
	if !sameSlice(a.Folders, b.Folders) || !sameSlice(a.Notes, b.Notes) || !sameSlice(a.Attachments, b.Attachments) {
		return false
	}
	if (a.Ordering == nil) != (b.Ordering == nil) {
		return false
	}
	return a.Ordering == nil || reflect.DeepEqual(*a.Ordering, *b.Ordering)
}

func sameSlice[T any](a, b []T) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !reflect.DeepEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

// hasDuplicateTopLevelKeys rileva chiavi ripetute (case-insensitive, come
// encoding/json) nell'oggetto radice. Su JSON non valido restituisce false:
// in quel caso il confronto degli errori resta utile.
func hasDuplicateTopLevelKeys(body []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return false
	}
	seen := make(map[string]struct{})
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return false
		}
		key, ok := keyTok.(string)
		if !ok {
			return false
		}
		key = strings.ToLower(key)
		if _, dup := seen[key]; dup {
			return true
		}
		seen[key] = struct{}{}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return false
		}
	}
	return false
}

func decodeBoth(body []byte) (newReq, oldReq *models.SyncRequest, newCode, oldCode int, newOK, oldOK bool) {
	newRec := httptest.NewRecorder()
	newReq, newOK = decodeSyncRequest(newRec, httptest.NewRequest(http.MethodPost, "/api/v1/sync", bytes.NewReader(body)), int64(len(body))+1)
	oldRec := httptest.NewRecorder()
	oldReq, oldOK = legacyDecodeSyncRequest(oldRec, httptest.NewRequest(http.MethodPost, "/api/v1/sync", bytes.NewReader(body)), int64(len(body))+1)
	return newReq, oldReq, newRec.Code, oldRec.Code, newOK, oldOK
}

func FuzzDecodeSyncRequest(f *testing.F) {
	seeds := []string{
		`{}`,
		`null`,
		`{"last_synced_at":1,"folders":[],"notes":[],"attachments":[]}`,
		`{"notes":[{"id":"n1","title":"t","content":"c","created_at":1,"updated_at":2}]}`,
		`{"attachments":null}`,
		`{"attachments":[]}`,
		`{"ordering":{"base_version":0,"data":{"a":1}}}`,
		`{"ordering":null}`,
		`{"notes":[],"notes":[{"id":"n1"}]}`,
		`{"unknown":{"nested":[1,2,3]}}`,
		`{"oRdering":{}}`, // encoding/json abbina i campi senza distinguere le maiuscole
		`{"notes":[`,
		`[]`,
		`{"notes":{}}`,
		`{} {}`,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Add([]byte(`{"notes":[` + strings.Repeat(`{"id":"n"},`, maxBatchSize) + `{"id":"n"}]}`))

	f.Fuzz(func(t *testing.T, body []byte) {
		// Chiavi duplicate (anche con maiuscole diverse): il vecchio decoder
		// struct teneva l'ultima occorrenza, uno streaming non può saperlo
		// senza bufferizzare. Non fanno parte del contratto del client: si
		// verifica solo che il nuovo decoder non vada in panico.
		if hasDuplicateTopLevelKeys(body) {
			decodeBoth(body)
			return
		}
		newReq, oldReq, newCode, oldCode, newOK, oldOK := decodeBoth(body)
		// Quando il batch supera il limite, il vecchio decoder contava prima
		// di validare gli elementi mentre il nuovo li decodifica subito: su un
		// array enorme con un elemento invalido uno risponde 413 e l'altro 400.
		// È l'unica divergenza ammessa; il resto deve coincidere.
		overLimit := (newCode == http.StatusRequestEntityTooLarge || oldCode == http.StatusRequestEntityTooLarge) &&
			(newCode == http.StatusBadRequest || oldCode == http.StatusBadRequest)
		if newOK != oldOK {
			if !newOK && overLimit {
				return
			}
			t.Fatalf("esito diverso: new=%v old=%v body=%q", newOK, oldOK, body)
		}
		if newOK {
			if !sameSyncRequest(newReq, oldReq) {
				t.Fatalf("richiesta diversa:\nnew=%+v\nold=%+v", newReq, oldReq)
			}
			return
		}
		if newCode != oldCode && !overLimit {
			t.Fatalf("status diverso: new=%d old=%d body=%q", newCode, oldCode, body)
		}
	})
}

func syncBenchBody(notes, contentBytes int) []byte {
	content := strings.Repeat("x", contentBytes)
	list := make([]models.NoteDTO, notes)
	for i := range list {
		list[i] = models.NoteDTO{
			ID: fmt.Sprintf("note-%06d", i), Title: "Titolo nota", Content: content,
			CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
		}
	}
	body, err := json.Marshal(models.SyncRequest{LastSyncedAt: 1600000000000, Notes: list})
	if err != nil {
		panic(err)
	}
	return body
}

func benchmarkDecodeSync(b *testing.B, decode func(http.ResponseWriter, *http.Request, int64) (*models.SyncRequest, bool), notes int) {
	body := syncBenchBody(notes, 5<<10)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/sync", bytes.NewReader(body))
		if _, ok := decode(rec, req, int64(len(body))+1); !ok {
			b.Fatalf("decodifica fallita: %d %s", rec.Code, rec.Body.String())
		}
	}
}

func BenchmarkDecodeSyncRequest1kNotes(b *testing.B) {
	benchmarkDecodeSync(b, decodeSyncRequest, 1000)
}

func BenchmarkDecodeSyncRequest20kNotes(b *testing.B) {
	benchmarkDecodeSync(b, decodeSyncRequest, 20000)
}

func BenchmarkDecodeSyncRequestLegacy1kNotes(b *testing.B) {
	benchmarkDecodeSync(b, legacyDecodeSyncRequest, 1000)
}

func BenchmarkDecodeSyncRequestLegacy20kNotes(b *testing.B) {
	benchmarkDecodeSync(b, legacyDecodeSyncRequest, 20000)
}
