package handlers

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"notes-server/internal/blobs"
	"notes-server/internal/db"
	"notes-server/internal/httpx"
	"notes-server/internal/middleware"
	"notes-server/internal/models"
)

const (
	minChunkBytes         int64 = 256 << 10
	maxChunkBytes         int64 = 16 << 20
	maxOpenUploads              = 8
	orphanGrace                 = 24 * time.Hour
	defaultBlobMaxBytes   int64 = 100 << 20
	defaultBlobChunkBytes int64 = 4 << 20
)

// BlobHandler espone upload riprendibili e download di contenuti per utente.
type BlobHandler struct {
	SQLDB        *sql.DB
	Store        *blobs.Store
	Settings     *db.ServerSettingsRepo
	UserLimiter  interface{ Allow(userID string) bool }
	Enabled      bool
	MaxFileBytes int64
	ChunkBytes   int64
	UploadTTL    time.Duration
	clock        func() time.Time
	userLocks    userLockSet // chiave: user id (create/finalize)
	uploadLocks  userLockSet // chiave: upload id (PATCH)
}

func NewBlobHandler(sqlDB *sql.DB, store *blobs.Store) *BlobHandler {
	return &BlobHandler{SQLDB: sqlDB, Store: store, Settings: db.NewServerSettingsRepo(sqlDB)}
}

func (h *BlobHandler) now() time.Time {
	if h.clock != nil {
		return h.clock()
	}
	return time.Now()
}

func (h *BlobHandler) maxFileBytes() int64 {
	if h.MaxFileBytes <= 0 {
		return defaultBlobMaxBytes
	}
	return h.MaxFileBytes
}

func (h *BlobHandler) chunkBytes() int64 {
	if h.ChunkBytes <= 0 {
		return defaultBlobChunkBytes
	}
	if h.ChunkBytes < minChunkBytes {
		return minChunkBytes
	}
	if h.ChunkBytes > maxChunkBytes {
		return maxChunkBytes
	}
	return h.ChunkBytes
}

func (h *BlobHandler) uploadTTL() time.Duration {
	if h.UploadTTL <= 0 {
		return 24 * time.Hour
	}
	return h.UploadTTL
}

func blobDisabled(w http.ResponseWriter) {
	httpx.WriteErrorCode(w, http.StatusNotFound, "la funzione allegati non è attiva", "attachments_disabled")
}

func blobMethodNotAllowed(w http.ResponseWriter) {
	httpx.WriteError(w, http.StatusMethodNotAllowed, "metodo non consentito")
}

func (h *BlobHandler) rateLimitApplies(ctx context.Context) bool {
	if status, ok := middleware.AccountStatusFromContext(ctx); ok && status.RateLimitExempt {
		return false
	}
	if h.Settings == nil {
		return true
	}
	settings, err := h.Settings.Get(ctx)
	if err != nil {
		log.Printf("lettura impostazioni rate limit allegati: %v", err)
		return true
	}
	return settings.UserRateLimitEnabled
}

func (h *BlobHandler) authorize(w http.ResponseWriter, r *http.Request) (string, bool) {
	userID, ok := middleware.UserIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "utente non autenticato")
		return "", false
	}
	if h.UserLimiter != nil && h.rateLimitApplies(r.Context()) && !h.UserLimiter.Allow(userID) {
		w.Header().Set("Retry-After", "1")
		httpx.WriteErrorCode(w, http.StatusTooManyRequests, "troppe richieste, riprova tra poco", "rate_limited")
		return "", false
	}
	return userID, true
}

func (h *BlobHandler) active(w http.ResponseWriter) bool {
	if !h.Enabled || h.Store == nil || h.SQLDB == nil {
		blobDisabled(w)
		return false
	}
	return true
}

// Config pubblica i limiti effettivi del servizio blob.
func (h *BlobHandler) Config(w http.ResponseWriter, r *http.Request) {
	if !h.active(w) {
		return
	}
	if r.Method != http.MethodGet {
		blobMethodNotAllowed(w)
		return
	}
	if _, ok := h.authorize(w, r); !ok {
		return
	}
	ttlSeconds := int64(h.uploadTTL().Seconds())
	httpx.WriteJSON(w, http.StatusOK, models.BlobConfigResponse{
		Enabled: true, MaxFileBytes: h.maxFileBytes(), ChunkBytes: h.chunkBytes(),
		MinChunkBytes: minChunkBytes, MaxChunkBytes: maxChunkBytes,
		AllowedMIME: append([]string(nil), blobs.AllowedMIMEs...), UploadTTLSeconds: ttlSeconds,
	})
}

// Upload smista i quattro metodi del protocollo di upload riprendibile.
func (h *BlobHandler) Upload(w http.ResponseWriter, r *http.Request) {
	if !h.active(w) {
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodHead && r.Method != http.MethodPatch && r.Method != http.MethodDelete {
		blobMethodNotAllowed(w)
		return
	}
	if _, ok := h.authorize(w, r); !ok {
		return
	}
	switch r.Method {
	case http.MethodPost:
		h.createUpload(w, r)
	case http.MethodHead:
		h.headUpload(w, r)
	case http.MethodPatch:
		h.patchUpload(w, r)
	case http.MethodDelete:
		h.deleteUpload(w, r)
	default:
		blobMethodNotAllowed(w)
	}
}

// createUpload crea una sessione, riusa quella aperta o risponde che il blob esiste già.
func (h *BlobHandler) createUpload(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
		MIME   string `json:"mime"`
	}
	if !httpx.DecodeJSONBody(w, r, &body, 4096) {
		return
	}
	if !blobs.IsSHA256Hex(body.SHA256) || body.Size <= 0 {
		httpx.WriteErrorCode(w, http.StatusBadRequest, "richiesta upload non valida", "invalid_request")
		return
	}
	if body.Size > h.maxFileBytes() {
		httpx.WriteErrorCode(w, http.StatusRequestEntityTooLarge, "file troppo grande", "file_too_large")
		return
	}
	if body.MIME != "" && !blobs.IsAllowedMIME(body.MIME) {
		httpx.WriteErrorCode(w, http.StatusUnsupportedMediaType, "tipo di file non supportato", "unsupported_media_type")
		return
	}
	userID, _ := middleware.UserIDFromContext(r.Context())
	release, ok := h.userLocks.acquire(r.Context(), userID)
	if !ok {
		return
	}
	defer release()
	storeRelease, ok := h.Store.LockUser(r.Context(), userID)
	if !ok {
		return
	}
	defer storeRelease()

	ctx := r.Context()
	repo := db.NewBlobsRepo(h.SQLDB)
	// healing: riga blob presente ma file assente/corrotto su disco. Non si
	// risponde "exists" (il client salterebbe l'upload e resterebbe senza
	// contenuto): si apre una sessione normale e al finalize il file viene
	// ricreato/sostituito. La quota non va contata due volte: la riga è già
	// dentro l'usage.
	healing := false
	if existing, err := repo.GetBlob(ctx, userID, body.SHA256); err != nil {
		log.Printf("blob: errore verifica esistenza hash %s: %v", body.SHA256[:8], err)
		httpx.WriteError(w, http.StatusInternalServerError, "errore verifica file")
		return
	} else if existing != nil {
		// Dichiarazioni incoerenti con la riga registrata: errore esplicito
		// invece di un "exists" che farebbe credere al client di avere un
		// file diverso da quello indicizzato (stessi code del piano di
		// controllo, docs/ATTACHMENTS.md §3.4).
		if body.Size != existing.SizeBytes {
			httpx.WriteErrorCode(w, http.StatusUnprocessableEntity, "dimensione incoerente con il file registrato", "invalid_size")
			return
		}
		// body.MIME è solo un suggerimento (contratto §4.1): un hint
		// sbagliato non blocca il client, la risposta exists riporta il
		// MIME registrato rilevato sui byte.
		info, statErr := h.Store.StatFinal(userID, body.SHA256)
		verified := false
		if statErr == nil && info.Size() == existing.SizeBytes {
			// Anche corruzione a parità di dimensione (bit-rot, restore
			// parziale): exists solo se l'hash del file coincide.
			okHash, herr := h.Store.VerifyFinal(userID, body.SHA256)
			if herr != nil {
				log.Printf("blob: verifica hash %s fallita (%T)", body.SHA256[:8], herr)
				httpx.WriteError(w, http.StatusInternalServerError, "errore verifica file")
				return
			}
			verified = okHash
		}
		switch {
		case verified:
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"status": "exists", "sha256": existing.SHA256, "size": existing.SizeBytes, "mime": existing.Mime,
			})
			return
		case statErr == nil || errors.Is(statErr, os.ErrNotExist):
			log.Printf("blob: riga senza file valido %s/%s, consentito re-upload", userID, body.SHA256[:8])
			healing = true
		default:
			log.Printf("blob: verifica file %s fallita (%T)", body.SHA256[:8], statErr)
			httpx.WriteError(w, http.StatusInternalServerError, "errore verifica file")
			return
		}
	}

	now := h.now().Unix()
	expired, err := repo.ListExpiredUploadsForUser(ctx, userID, now, 200)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "errore pulizia sessioni upload")
		return
	}
	for _, u := range expired {
		// Prima si elimina la sessione: se il DB fallisce, il parziale resta
		// disponibile e il client non si ritrova una sessione valida senza file.
		if err := repo.DeleteUpload(ctx, u.ID); err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "errore pulizia sessioni upload")
			return
		}
		if err := h.Store.RemovePart(u.ID); err != nil {
			log.Printf("blob: rimozione parziale scaduto %s fallita (%T)", shortUploadID(u.ID), err)
		}
	}

	if open, err := repo.FindOpenUpload(ctx, userID, body.SHA256, body.Size, now); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "errore ricerca sessione upload")
		return
	} else if open != nil {
		offset, err := h.Store.PartSize(open.ID)
		if err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "errore lettura sessione upload")
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"status": "resumed", "upload_id": open.ID, "offset": offset,
			"chunk_bytes": h.chunkBytes(), "expires_at": open.ExpiresAt,
		})
		return
	}

	openCount, err := repo.CountOpenUploads(ctx, userID, now)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "errore conteggio sessioni upload")
		return
	}
	if openCount >= maxOpenUploads {
		w.Header().Set("Retry-After", "1")
		httpx.WriteErrorCode(w, http.StatusTooManyRequests, "troppe sessioni upload aperte", "too_many_uploads")
		return
	}
	if status, ok := middleware.AccountStatusFromContext(ctx); ok && status.StorageQuotaBytes > 0 {
		usage, err := db.NewStorageRepo(h.SQLDB).Usage(ctx, userID)
		if err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "errore calcolo spazio occupato")
			return
		}
		pending, err := repo.PendingUploadBytes(ctx, userID, now)
		if err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "errore calcolo spazio prenotato")
			return
		}
		quota := status.StorageQuotaBytes
		reserve := body.Size
		if healing {
			reserve = 0 // già conteggiato nell'usage tramite la riga blob
		}
		if usage > quota || pending > quota-usage || reserve > quota-usage-pending {
			httpx.WriteErrorCode(w, http.StatusConflict, "quota di archiviazione esaurita", "quota_exceeded")
			return
		}
	}

	uploadID, err := blobs.NewUploadID()
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "errore creazione sessione upload")
		return
	}
	releasePart, ok := h.Store.LockUpload(ctx, uploadID)
	if !ok {
		return
	}
	defer releasePart()
	if err := h.Store.CreatePart(uploadID); err != nil {
		writeBlobStorageError(w, err)
		return
	}
	expiresAt := now + int64(h.uploadTTL().Seconds())
	upload := &models.BlobUpload{
		ID: uploadID, UserID: userID, SHA256: body.SHA256, MimeHint: body.MIME,
		SizeBytes: body.Size, CreatedAt: now, UpdatedAt: now, ExpiresAt: expiresAt,
	}
	if err := repo.CreateUpload(ctx, upload); err != nil {
		_ = h.Store.RemovePart(uploadID)
		httpx.WriteError(w, http.StatusInternalServerError, "errore salvataggio sessione upload")
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{
		"status": "created", "upload_id": uploadID, "offset": int64(0),
		"chunk_bytes": h.chunkBytes(), "expires_at": expiresAt,
	})
}

// headUpload comunica l'offset persistito su disco, senza rivelare sessioni altrui.
func (h *BlobHandler) headUpload(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if !blobs.IsUploadID(id) {
		writeUploadNotFound(w)
		return
	}
	userID, _ := middleware.UserIDFromContext(r.Context())
	releaseUser, ok := h.userLocks.acquire(r.Context(), userID)
	if !ok {
		return
	}
	defer releaseUser()
	storeUserRelease, ok := h.Store.LockUser(r.Context(), userID)
	if !ok {
		return
	}
	defer storeUserRelease()
	releaseUpload, ok := h.uploadLocks.acquire(r.Context(), id)
	if !ok {
		return
	}
	defer releaseUpload()
	storeUploadRelease, ok := h.Store.LockUpload(r.Context(), id)
	if !ok {
		return
	}
	defer storeUploadRelease()

	u, err := db.NewBlobsRepo(h.SQLDB).GetUpload(r.Context(), userID, id)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "errore lettura sessione upload")
		return
	}
	if u == nil || u.ExpiresAt <= h.now().Unix() {
		writeUploadNotFound(w)
		return
	}
	offset, err := h.Store.PartSize(id)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "errore lettura offset upload")
		return
	}
	w.Header().Set("Upload-Offset", strconv.FormatInt(offset, 10))
	w.Header().Set("Upload-Length", strconv.FormatInt(u.SizeBytes, 10))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

// patchUpload appende un singolo blocco; la dimensione sul disco resta la fonte dell'offset.
func (h *BlobHandler) patchUpload(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	deadline := time.Now().Add(120 * time.Second)
	_ = rc.SetReadDeadline(deadline)
	_ = rc.SetWriteDeadline(deadline)

	id := r.URL.Query().Get("id")
	offsetHeader := r.Header.Get("Upload-Offset")
	offset, err := strconv.ParseInt(offsetHeader, 10, 64)
	// Content-Type con parametri o case diverso è lo stesso media type.
	mediaType, _, mediaErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if !blobs.IsUploadID(id) || err != nil || offset < 0 || mediaErr != nil || !strings.EqualFold(mediaType, "application/offset+octet-stream") {
		httpx.WriteErrorCode(w, http.StatusBadRequest, "header upload non validi", "invalid_request")
		return
	}
	if r.ContentLength < 0 {
		// Chunked / lunghezza ignota: il contratto richiede Content-Length.
		httpx.WriteErrorCode(w, http.StatusLengthRequired, "Content-Length obbligatorio", "length_required")
		return
	}
	if r.ContentLength == 0 {
		// Body vuoto esplicito: il contratto prevede blocchi da 1 byte in su.
		httpx.WriteErrorCode(w, http.StatusBadRequest, "blocco upload vuoto", "invalid_request")
		return
	}
	if r.ContentLength > maxChunkBytes {
		httpx.WriteErrorCode(w, http.StatusRequestEntityTooLarge, "blocco troppo grande", "chunk_too_large")
		return
	}

	userID, _ := middleware.UserIDFromContext(r.Context())

	// Legge il body PRIMA dei lock: la rete lenta non deve bloccare sync,
	// download o altri upload dello stesso utente. Il budget limita la somma
	// dei buffer; un client disconnesso libera subito il peso.
	if !chunkBudget.acquire(r.Context(), r.ContentLength) {
		return
	}
	defer chunkBudget.release(r.ContentLength)
	buf := make([]byte, r.ContentLength)
	n, readErr := io.ReadFull(http.MaxBytesReader(w, r.Body, r.ContentLength), buf)
	if readErr != nil {
		if r.Context().Err() != nil {
			// Disconnessione: niente lock, il client si riallinea con HEAD.
			return
		}
		if n == 0 {
			writeChunkReadError(w)
			return
		}
		// Lettura parziale con context vivo: conserva il progresso come
		// prima. Il readErr residuo produce 400; un ENOSPC della scrittura
		// del blocco su disco produce 507.
	}

	releaseUser, ok := h.userLocks.acquire(r.Context(), userID)
	if !ok {
		return
	}
	defer releaseUser()
	storeUserRelease, ok := h.Store.LockUser(r.Context(), userID)
	if !ok {
		return
	}
	defer storeUserRelease()
	releaseUpload, ok := h.uploadLocks.acquire(r.Context(), id)
	if !ok {
		return
	}
	defer releaseUpload()
	storeUploadRelease, ok := h.Store.LockUpload(r.Context(), id)
	if !ok {
		return
	}
	defer storeUploadRelease()
	repo := db.NewBlobsRepo(h.SQLDB)
	u, err := repo.GetUpload(r.Context(), userID, id)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "errore lettura sessione upload")
		return
	}
	if u == nil || u.ExpiresAt <= h.now().Unix() {
		writeUploadNotFound(w)
		return
	}
	current, err := h.Store.PartSize(id)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "errore lettura offset upload")
		return
	}
	if current != offset {
		w.Header().Set("Upload-Offset", strconv.FormatInt(current, 10))
		httpx.WriteErrorCode(w, http.StatusConflict, "offset upload non allineato", "offset_mismatch")
		return
	}
	if current+r.ContentLength > u.SizeBytes {
		httpx.WriteErrorCode(w, http.StatusRequestEntityTooLarge, "blocco oltre la dimensione dichiarata", "chunk_overflow")
		return
	}

	f, err := h.Store.OpenPartForAppend(id, current)
	if errors.Is(err, os.ErrNotExist) && current == 0 {
		// Dopo un commit DB ambiguo il file finale può essere già stato
		// pubblicato mentre la sessione è ancora aperta. Il client riparte da
		// offset zero: ricreiamo il parziale per consentire il re-upload completo.
		if createErr := h.Store.CreatePart(id); createErr != nil && !errors.Is(createErr, os.ErrExist) {
			writeBlobStorageError(w, createErr)
			return
		}
		f, err = h.Store.OpenPartForAppend(id, current)
	}
	if err != nil {
		writeBlobStorageError(w, err)
		return
	}
	if _, writeErr := f.Write(buf[:n]); writeErr != nil {
		_ = f.Sync()
		_ = f.Close()
		if isNoSpaceError(writeErr) {
			httpx.WriteErrorCode(w, http.StatusInsufficientStorage, "spazio disco insufficiente", "insufficient_storage")
		} else {
			httpx.WriteErrorCode(w, http.StatusBadRequest, "blocco upload incompleto", "invalid_request")
		}
		return
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		writeBlobStorageError(w, err)
		return
	}
	if err := f.Close(); err != nil {
		writeBlobStorageError(w, err)
		return
	}
	if readErr != nil {
		// Progresso parziale salvato su disco: il client deve riallinearsi
		// al nuovo offset, come per un offset_mismatch (§4.3/§7.3 del
		// contratto), non ripartire dall'offset che credeva corrente.
		newOffset := current + int64(n)
		now := h.now().Unix()
		if err := repo.TouchUpload(r.Context(), id, now, now+int64(h.uploadTTL().Seconds())); err != nil {
			log.Printf("blob: touch sessione dopo blocco parziale %s: %v", shortUploadID(id), err)
		}
		w.Header().Set("Upload-Offset", strconv.FormatInt(newOffset, 10))
		httpx.WriteErrorCode(w, http.StatusConflict, "blocco upload incompleto, offset aggiornato", "offset_mismatch")
		return
	}
	newOffset := current + int64(n)
	now := h.now().Unix()
	if err := repo.TouchUpload(r.Context(), id, now, now+int64(h.uploadTTL().Seconds())); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "errore aggiornamento sessione upload")
		return
	}
	if newOffset < u.SizeBytes {
		w.Header().Set("Upload-Offset", strconv.FormatInt(newOffset, 10))
		w.WriteHeader(http.StatusNoContent)
		return
	}
	h.finalizeUpload(r.Context(), w, userID, u)
}

// finalizeUpload verifica integrità e firma, quindi pubblica il file già scritto senza ricomporlo.
func (h *BlobHandler) finalizeUpload(ctx context.Context, w http.ResponseWriter, userID string, u *models.BlobUpload) {
	// PATCH mantiene già i lock per utente e sessione: qui non vanno riacquisiti,
	// altrimenti il lock keyed (non re-entrant) causerebbe un deadlock.
	// Un errore a offset pieno rende la sessione inutilizzabile: se restasse
	// aperta, il client la riprenderebbe sempre a size e non potrebbe più
	// completare né ripartire. Si chiude, così il retry ricomincia da zero.
	failStorage := func(err error) {
		h.cleanupFailedUpload(u.ID)
		writeBlobStorageError(w, err)
	}
	part, err := h.Store.OpenPartForRead(u.ID)
	if err != nil {
		failStorage(err)
		return
	}
	hash := sha256.New()
	_, hashErr := io.Copy(hash, part)
	closeErr := part.Close()
	if hashErr != nil || closeErr != nil {
		if hashErr != nil {
			failStorage(hashErr)
		} else {
			failStorage(closeErr)
		}
		return
	}
	actualSHA := hex.EncodeToString(hash.Sum(nil))
	if actualSHA != u.SHA256 {
		h.cleanupFailedUpload(u.ID)
		httpx.WriteErrorCode(w, http.StatusUnprocessableEntity, "verifica SHA-256 non riuscita", "checksum_mismatch")
		return
	}

	part, err = h.Store.OpenPartForRead(u.ID)
	if err != nil {
		failStorage(err)
		return
	}
	head := make([]byte, 1024)
	n, readErr := io.ReadFull(part, head)
	_ = part.Close()
	if readErr != nil && !errors.Is(readErr, io.ErrUnexpectedEOF) && !errors.Is(readErr, io.EOF) {
		failStorage(readErr)
		return
	}
	mime := blobs.DetectMIME(head[:n])
	if mime == "" {
		h.cleanupFailedUpload(u.ID)
		httpx.WriteErrorCode(w, http.StatusUnsupportedMediaType, "tipo di file non supportato", "unsupported_media_type")
		return
	}

	if status, ok := middleware.AccountStatusFromContext(ctx); ok && status.StorageQuotaBytes > 0 {
		usage, err := db.NewStorageRepo(h.SQLDB).Usage(ctx, userID)
		if err != nil {
			h.cleanupFailedUpload(u.ID)
			httpx.WriteError(w, http.StatusInternalServerError, "errore calcolo spazio occupato")
			return
		}
		// Guarigione di un blob già indicizzato: la sua dimensione è già
		// nell'usage, non va addebitata una seconda volta.
		additional := u.SizeBytes
		if existing, err := db.NewBlobsRepo(h.SQLDB).GetBlob(ctx, userID, u.SHA256); err == nil && existing != nil && existing.SizeBytes == u.SizeBytes {
			additional = 0
		}
		if usage > status.StorageQuotaBytes || additional > status.StorageQuotaBytes-usage {
			h.cleanupFailedUpload(u.ID)
			httpx.WriteErrorCode(w, http.StatusConflict, "quota di archiviazione esaurita", "quota_exceeded")
			return
		}
	}

	created, err := h.Store.Publish(u.ID, userID, u.SHA256)
	if err != nil {
		failStorage(err)
		return
	}
	cleanupPublished := func() {
		if created {
			if removeErr := h.Store.Remove(userID, u.SHA256); removeErr != nil {
				log.Printf("blob: rimozione file dopo errore DB %s fallita (%T)", u.SHA256[:8], removeErr)
			}
		}
		h.cleanupFailedUpload(u.ID)
	}
	// Se Publish ha trovato un file preesistente, non lo rimuoviamo in caso
	// di errore DB: potrebbe essere stato lasciato da un tentativo precedente.
	tx, err := h.SQLDB.BeginTx(ctx, nil)
	if err != nil {
		cleanupPublished()
		httpx.WriteError(w, http.StatusInternalServerError, "errore salvataggio file")
		return
	}
	defer tx.Rollback()
	blobsTx := db.NewBlobsRepo(tx)
	if err := blobsTx.InsertBlob(ctx, &models.Blob{UserID: userID, SHA256: u.SHA256, SizeBytes: u.SizeBytes, Mime: mime, CreatedAt: h.now().Unix()}); err != nil {
		_ = tx.Rollback()
		cleanupPublished()
		httpx.WriteError(w, http.StatusInternalServerError, "errore indicizzazione file")
		return
	}
	if err := blobsTx.DeleteUpload(ctx, u.ID); err != nil {
		_ = tx.Rollback()
		cleanupPublished()
		httpx.WriteError(w, http.StatusInternalServerError, "errore chiusura sessione upload")
		return
	}
	if err := tx.Commit(); err != nil {
		// L'esito del commit può essere ambiguo per il driver: prima di eliminare
		// il file controlliamo su una nuova operazione se l'indice è comparso.
		checkCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		existing, readErr := db.NewBlobsRepo(h.SQLDB).GetBlob(checkCtx, userID, u.SHA256)
		upload, uploadErr := db.NewBlobsRepo(h.SQLDB).GetUpload(checkCtx, userID, u.ID)
		cancel()
		if readErr == nil && uploadErr == nil && existing != nil && upload == nil && existing.SizeBytes == u.SizeBytes && existing.Mime == mime {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"status": "complete", "sha256": u.SHA256, "size": u.SizeBytes, "mime": mime,
			})
			return
		}
		if readErr == nil && uploadErr == nil && existing == nil && upload != nil {
			// Solo uno stato riletto integralmente e sicuramente non committato
			// autorizza la rimozione del file appena pubblicato. Un errore in una
			// delle due letture lascia l'esito ambiguo: conserviamo il contenuto.
			cleanupPublished()
		} else {
			log.Printf("blob: esito commit incerto per %s; file conservato per recupero", u.SHA256[:8])
		}
		httpx.WriteError(w, http.StatusInternalServerError, "errore commit file")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"status": "complete", "sha256": u.SHA256, "size": u.SizeBytes, "mime": mime,
	})
}

// deleteUpload annulla una sessione dell'utente ed è idempotente.
func (h *BlobHandler) deleteUpload(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if !blobs.IsUploadID(id) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	userID, _ := middleware.UserIDFromContext(r.Context())
	releaseUser, ok := h.userLocks.acquire(r.Context(), userID)
	if !ok {
		return
	}
	defer releaseUser()
	storeUserRelease, ok := h.Store.LockUser(r.Context(), userID)
	if !ok {
		return
	}
	defer storeUserRelease()
	releaseUpload, ok := h.uploadLocks.acquire(r.Context(), id)
	if !ok {
		return
	}
	defer releaseUpload()
	storeUploadRelease, ok := h.Store.LockUpload(r.Context(), id)
	if !ok {
		return
	}
	defer storeUploadRelease()

	repo := db.NewBlobsRepo(h.SQLDB)
	u, err := repo.GetUpload(r.Context(), userID, id)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "errore lettura sessione upload")
		return
	}
	if u != nil {
		if err := repo.DeleteUpload(r.Context(), id); err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "errore annullamento upload")
			return
		}
		if err := h.Store.RemovePart(id); err != nil {
			log.Printf("blob: rimozione parziale annullato %s fallita (%T)", shortUploadID(id), err)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// Download serve il file originale con supporto Range/If-Range dello stdlib.
func (h *BlobHandler) Download(w http.ResponseWriter, r *http.Request) {
	if !h.active(w) {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		blobMethodNotAllowed(w)
		return
	}
	userID, ok := h.authorize(w, r)
	if !ok {
		return
	}
	// Il lock condiviso serve solo finché il file è aperto: su Linux l'inode
	// resta leggibile anche se un writer lo rimuove dopo l'apertura. Tenerlo
	// durante ServeContent (fino a 15 minuti) bloccherebbe sync e manutenzione.
	releaseRead, ok := h.Store.RLockUser(r.Context(), userID)
	if !ok {
		return
	}
	var releaseOnce sync.Once
	releaseReadOnce := func() { releaseOnce.Do(releaseRead) }
	defer releaseReadOnce()
	rc := http.NewResponseController(w)
	deadline := time.Now().Add(15 * time.Minute)
	_ = rc.SetReadDeadline(deadline)
	_ = rc.SetWriteDeadline(deadline)

	sha := r.URL.Query().Get("sha256")
	if !blobs.IsSHA256Hex(sha) {
		httpx.WriteErrorCode(w, http.StatusBadRequest, "hash SHA-256 non valido", "invalid_request")
		return
	}
	blob, err := db.NewBlobsRepo(h.SQLDB).GetBlob(r.Context(), userID, sha)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "errore lettura file")
		return
	}
	if blob == nil {
		httpx.WriteErrorCode(w, http.StatusNotFound, "file non trovato", "blob_not_found")
		return
	}
	f, info, err := h.Store.Open(userID, sha)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			log.Printf("blob senza file: %s/%s", userID, sha[:8])
			httpx.WriteErrorCode(w, http.StatusNotFound, "file non trovato", "blob_not_found")
			return
		}
		httpx.WriteError(w, http.StatusInternalServerError, "errore apertura file")
		return
	}
	defer f.Close()
	if info.Size() != blob.SizeBytes {
		// File corrotto/troncato: non servire byte diversi da quelli
		// indicizzati con un ETag che dichiara lo SHA originale.
		log.Printf("blob: dimensione su disco incoerente %s/%s: %d != %d", userID, sha[:8], info.Size(), blob.SizeBytes)
		httpx.WriteError(w, http.StatusInternalServerError, "errore lettura file")
		return
	}
	name, err := db.NewAttachmentsRepo(h.SQLDB).NameBySHA(r.Context(), userID, sha)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "errore lettura nome allegato")
		return
	}
	if name == "" {
		name = "blob"
	}
	w.Header().Set("Content-Type", blob.Mime)
	w.Header().Set("ETag", `"`+sha+`"`)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Disposition", attachmentContentDisposition(name))
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	// File aperto e header pronti: da qui il lock non protegge più nulla.
	releaseReadOnce()
	http.ServeContent(w, r, "", info.ModTime(), f)
}

func attachmentContentDisposition(name string) string {
	filename := sanitizeFilenameWithFallback(name, "blob", maxFilenameBytes)
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, filename, encodeRFC5987(filename))
}

// writeChunkReadError mantiene la risposta storica per un blocco incompleto.
// Il body HTTP non può fallire con ENOSPC: il 507 è riservato alla scrittura
// su disco, mappata dove avviene.
func writeChunkReadError(w http.ResponseWriter) {
	httpx.WriteErrorCode(w, http.StatusBadRequest, "blocco upload incompleto", "invalid_request")
}

func writeUploadNotFound(w http.ResponseWriter) {
	httpx.WriteErrorCode(w, http.StatusNotFound, "sessione upload non trovata", "upload_not_found")
}

func isNoSpaceError(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || err != nil && (strings.Contains(strings.ToLower(err.Error()), "no space left") || strings.Contains(strings.ToLower(err.Error()), "disk is full"))
}

func writeBlobStorageError(w http.ResponseWriter, err error) {
	if isNoSpaceError(err) {
		httpx.WriteErrorCode(w, http.StatusInsufficientStorage, "spazio disco insufficiente", "insufficient_storage")
		return
	}
	log.Printf("blob: errore filesystem (%T)", err)
	httpx.WriteError(w, http.StatusInternalServerError, "errore accesso file")
}

func (h *BlobHandler) cleanupFailedUpload(id string) {
	// Il cleanup non deve ereditare la cancellazione del client, ma nemmeno
	// restare bloccato indefinitamente se il database non risponde.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	err := db.NewBlobsRepo(h.SQLDB).DeleteUpload(ctx, id)
	cancel()
	if err != nil {
		log.Printf("blob: eliminazione sessione fallita %s: %v", shortUploadID(id), err)
		return
	}
	if err := h.Store.RemovePart(id); err != nil {
		log.Printf("blob: eliminazione parziale fallita %s (%T)", shortUploadID(id), err)
	}
}

func shortUploadID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
