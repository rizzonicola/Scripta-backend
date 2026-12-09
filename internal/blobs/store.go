package blobs

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const uploadsDirName = ".uploads"

// publishMu rende atomica rispetto alle altre istanze Store del processo la
// verifica dell'esistenza seguita dal rename; il lock HTTP per utente resta la
// prima linea di serializzazione delle finalizzazioni.
var publishMu sync.Mutex

// processUserLocks coordina lettori (download) e scrittori (sync, upload,
// manutenzione e cancellazione account) che condividono lo stesso filesystem.
// I lock sono di processo: BLOB_DIR non va condivisa fra processi.
var processUserLocks keyedRWLockSet

// processUploadLocks serializza le modifiche a ogni singolo file .part.
var processUploadLocks keyedLockSet

type keyedRWLockSet struct {
	mu    sync.Mutex
	locks map[string]*keyedRWLockEntry
}

type keyedRWLockEntry struct {
	mu             sync.Mutex
	readers        int
	waitingWriters int
	writer         bool
	changed        chan struct{}
	refs           int
}

func (s *keyedRWLockSet) acquire(ctx context.Context, key string, write bool) (func(), bool) {
	s.mu.Lock()
	if s.locks == nil {
		s.locks = make(map[string]*keyedRWLockEntry)
	}
	e := s.locks[key]
	if e == nil {
		e = &keyedRWLockEntry{changed: make(chan struct{})}
		s.locks[key] = e
	}
	e.refs++
	if write {
		// Registra il writer prima di sbloccare la mappa, così i nuovi
		// lettori non possono inserirsi davanti a una scrittura già in attesa.
		e.mu.Lock()
		e.waitingWriters++
		e.mu.Unlock()
	}
	s.mu.Unlock()

	for {
		if ctx.Err() != nil {
			if write {
				e.mu.Lock()
				e.waitingWriters--
				signalKeyedRWChange(e)
				e.mu.Unlock()
			}
			s.dropRef(key, e)
			return nil, false
		}
		e.mu.Lock()
		available := !e.writer
		if write {
			available = available && e.readers == 0
		} else {
			available = available && e.waitingWriters == 0
		}
		if available {
			if write {
				e.writer = true
				e.waitingWriters--
			} else {
				e.readers++
			}
			e.mu.Unlock()
			return func() { s.release(key, e, write) }, true
		}
		changed := e.changed
		e.mu.Unlock()

		select {
		case <-changed:
		case <-ctx.Done():
			if write {
				e.mu.Lock()
				e.waitingWriters--
				signalKeyedRWChange(e)
				e.mu.Unlock()
			}
			s.dropRef(key, e)
			return nil, false
		}
	}
}

func (s *keyedRWLockSet) release(key string, e *keyedRWLockEntry, write bool) {
	e.mu.Lock()
	if write {
		e.writer = false
	} else {
		e.readers--
	}
	signalKeyedRWChange(e)
	e.mu.Unlock()
	s.dropRef(key, e)
}

func signalKeyedRWChange(e *keyedRWLockEntry) {
	close(e.changed)
	e.changed = make(chan struct{})
}

func (s *keyedRWLockSet) dropRef(key string, e *keyedRWLockEntry) {
	s.mu.Lock()
	e.refs--
	if e.refs == 0 {
		delete(s.locks, key)
	}
	s.mu.Unlock()
}

type keyedLockSet struct {
	mu    sync.Mutex
	locks map[string]*keyedLockEntry
}

type keyedLockEntry struct {
	ch   chan struct{}
	refs int
}

func (s *keyedLockSet) acquire(ctx context.Context, key string) (func(), bool) {
	s.mu.Lock()
	if s.locks == nil {
		s.locks = make(map[string]*keyedLockEntry)
	}
	e := s.locks[key]
	if e == nil {
		e = &keyedLockEntry{ch: make(chan struct{}, 1)}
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

func (s *keyedLockSet) release(key string, e *keyedLockEntry) {
	<-e.ch
	s.dropRef(key, e)
}

func (s *keyedLockSet) dropRef(key string, e *keyedLockEntry) {
	s.mu.Lock()
	e.refs--
	if e.refs == 0 {
		delete(s.locks, key)
	}
	s.mu.Unlock()
}

// Store gestisce i file dei blob senza usare nomi o percorsi forniti dal client.
type Store struct {
	root string
}

// LockUser serializza le modifiche a blob e metadati dello stesso utente tra
// sync, upload, manutenzione e cancellazione account.
func (s *Store) LockUser(ctx context.Context, userID string) (func(), bool) {
	if !IsSafeUserID(userID) {
		return nil, false
	}
	return processUserLocks.acquire(ctx, "user:"+userID, true)
}

// RLockUser consente download concorrenti ma li protegge da rimozioni del blob.
func (s *Store) RLockUser(ctx context.Context, userID string) (func(), bool) {
	if !IsSafeUserID(userID) {
		return nil, false
	}
	return processUserLocks.acquire(ctx, "user:"+userID, false)
}

// LockUpload serializza accessi e cleanup del file parziale di una sessione.
func (s *Store) LockUpload(ctx context.Context, uploadID string) (func(), bool) {
	if !IsUploadID(uploadID) {
		return nil, false
	}
	return processUploadLocks.acquire(ctx, "upload:"+uploadID)
}

// NewStore prepara la directory radice e verifica che sia effettivamente scrivibile.
func NewStore(root string) (*Store, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o750); err != nil {
		return nil, err
	}
	s := &Store{root: abs}
	probePath, err := s.PartPath(strings.Repeat("0", 32))
	if err != nil {
		return nil, err
	}
	probeDir := filepath.Dir(probePath)
	if err := os.MkdirAll(probeDir, 0o750); err != nil {
		return nil, err
	}
	probe, err := os.CreateTemp(abs, ".probe-*")
	if err != nil {
		return nil, err
	}
	probeName := probe.Name()
	closeErr := probe.Close()
	removeErr := os.Remove(probeName)
	if closeErr != nil {
		return nil, closeErr
	}
	if removeErr != nil && !os.IsNotExist(removeErr) {
		return nil, removeErr
	}
	return s, nil
}

// PartPath restituisce il percorso del file parziale di una sessione validata.
func (s *Store) PartPath(uploadID string) (string, error) {
	if !IsUploadID(uploadID) {
		return "", os.ErrInvalid
	}
	return filepath.Join(s.root, uploadsDirName, uploadID+".part"), nil
}

// FinalPath restituisce il percorso finale costruito solo da identificatori validati.
func (s *Store) FinalPath(userID, sha string) (string, error) {
	if !IsSafeUserID(userID) || !IsSHA256Hex(sha) {
		return "", os.ErrInvalid
	}
	return filepath.Join(s.root, userID, sha[:2], sha), nil
}

// CreatePart crea in esclusiva il file parziale, senza sovrascrivere una sessione.
func (s *Store) CreatePart(uploadID string) error {
	path, err := s.PartPath(uploadID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	return f.Close()
}

// PartSize restituisce la dimensione sul disco; una parte assente vale zero.
func (s *Store) PartSize(uploadID string) (int64, error) {
	path, err := s.PartPath(uploadID)
	if err != nil {
		return 0, err
	}
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// OpenPartForAppend apre il parziale in scrittura e si posiziona all'offset reale.
func (s *Store) OpenPartForAppend(uploadID string, offset int64) (*os.File, error) {
	path, err := s.PartPath(uploadID)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0o640)
	if err != nil {
		return nil, err
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// OpenPartForRead apre un parziale in sola lettura per hash e sniffing.
func (s *Store) OpenPartForRead(uploadID string) (*os.File, error) {
	path, err := s.PartPath(uploadID)
	if err != nil {
		return nil, err
	}
	return os.Open(path)
}

// RemovePart elimina il file parziale; l'assenza è idempotente.
func (s *Store) RemovePart(uploadID string) error {
	path, err := s.PartPath(uploadID)
	if err != nil {
		return err
	}
	err = os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// Publish sposta il parziale nella posizione definitiva. La finalizzazione HTTP
// serializza le pubblicazioni dello stesso utente con userLocks.
func (s *Store) Publish(uploadID, userID, sha string) (created bool, err error) {
	publishMu.Lock()
	defer publishMu.Unlock()
	part, err := s.PartPath(uploadID)
	if err != nil {
		return false, err
	}
	dst, err := s.FinalPath(userID, sha)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return false, err
	}
	if _, err := os.Stat(dst); err == nil {
		if err := s.RemovePart(uploadID); err != nil {
			return false, err
		}
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, err
	}
	if err := os.Rename(part, dst); err != nil {
		// Se un altro finalizzatore ha pubblicato lo stesso hash nel frattempo,
		// la destinazione è già valida e il parziale è ormai superfluo.
		if _, statErr := os.Stat(dst); statErr == nil {
			if removeErr := s.RemovePart(uploadID); removeErr != nil {
				return false, removeErr
			}
			return false, nil
		}
		return false, err
	}
	_ = os.Chmod(dst, 0o640)
	if dir, openErr := os.Open(filepath.Dir(dst)); openErr == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return true, nil
}

// Open apre un blob in sola lettura e restituisce anche i metadati del file.
func (s *Store) Open(userID, sha string) (*os.File, os.FileInfo, error) {
	path, err := s.FinalPath(userID, sha)
	if err != nil {
		return nil, nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// Remove elimina un blob definitivo; l'assenza è idempotente.
func (s *Store) Remove(userID, sha string) error {
	path, err := s.FinalPath(userID, sha)
	if err != nil {
		return err
	}
	err = os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// RemoveUser elimina esclusivamente la directory di un utente validato.
func (s *Store) RemoveUser(userID string) error {
	release, ok := s.LockUser(context.Background(), userID)
	if !ok {
		return os.ErrInvalid
	}
	defer release()
	base, err := s.FinalPath(userID, strings.Repeat("0", 64))
	if err != nil {
		return err
	}
	return os.RemoveAll(filepath.Dir(filepath.Dir(base)))
}

// ListUsers restituisce le directory utente presenti sotto la radice.
func (s *Store) ListUsers() ([]string, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return nil, err
	}
	var users []string
	for _, entry := range entries {
		if entry.IsDir() && entry.Name() != uploadsDirName && IsSafeUserID(entry.Name()) {
			users = append(users, entry.Name())
		}
	}
	return users, nil
}

// ListUserBlobs restituisce i nomi SHA validi nelle due sottodirectory dell'utente.
func (s *Store) ListUserBlobs(userID string) ([]string, error) {
	base, err := s.FinalPath(userID, strings.Repeat("0", 64))
	if err != nil {
		return nil, err
	}
	userDir := filepath.Dir(filepath.Dir(base))
	prefixDirs, err := os.ReadDir(userDir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var shas []string
	for _, prefix := range prefixDirs {
		if !prefix.IsDir() || len(prefix.Name()) != 2 {
			continue
		}
		if !IsSHA256Hex(prefix.Name() + strings.Repeat("0", 62)) {
			continue
		}
		prefixAnchor, err := s.FinalPath(userID, prefix.Name()+strings.Repeat("0", 62))
		if err != nil {
			return nil, err
		}
		files, err := os.ReadDir(filepath.Dir(prefixAnchor))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		for _, file := range files {
			if file.IsDir() || !IsSHA256Hex(file.Name()) || !strings.HasPrefix(file.Name(), prefix.Name()) {
				continue
			}
			// Anche il percorso del singolo file deriva dall'helper validatore.
			if _, err := s.FinalPath(userID, file.Name()); err != nil {
				continue
			}
			shas = append(shas, file.Name())
		}
	}
	return shas, nil
}

// ListParts restituisce timestamp di modifica dei soli parziali con ID valido.
func (s *Store) ListParts() (map[string]time.Time, error) {
	partPath, err := s.PartPath(strings.Repeat("0", 32))
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(partPath)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return map[string]time.Time{}, nil
	}
	if err != nil {
		return nil, err
	}
	parts := make(map[string]time.Time)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".part") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".part")
		if !IsUploadID(id) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		parts[id] = info.ModTime()
	}
	return parts, nil
}
