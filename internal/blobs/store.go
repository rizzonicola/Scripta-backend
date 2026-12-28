package blobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ErrSymlink segnala un componente symlink (o non regolare) dentro lo store:
// le operazioni rifiutano di seguirlo, così un link piantato in
// root/<user>/<shard>/<file> o in .uploads/<id>.part non può far leggere,
// scrivere o cancellare file fuori da BLOB_DIR. La root stessa è scelta
// dall'operatore e può legittimamente essere un symlink (es. /data).
var ErrSymlink = errors.New("componente symlink nello store blob")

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
	// .uploads symlink verso fuori: store non utilizzabile, fail-closed.
	if err := s.ensureDirComponents(uploadsDirName); err != nil {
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

// checkDirComponents verifica con Lstat ogni directory sotto la root:
// symlink o non-directory => ErrSymlink; componente assente => ErrNotExist.
func (s *Store) checkDirComponents(parts ...string) error {
	cur := s.root
	for _, part := range parts {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return ErrSymlink
		}
	}
	return nil
}

// ensureDirComponents crea le directory mancanti una alla volta (mai
// MkdirAll cieco) e rifiuta quelle che sono symlink.
func (s *Store) ensureDirComponents(parts ...string) error {
	cur := s.root
	for _, part := range parts {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			if err := os.Mkdir(cur, 0o750); err != nil && !os.IsExist(err) {
				return err
			}
			info, err = os.Lstat(cur)
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return ErrSymlink
		}
	}
	return nil
}

// lstatRegular verifica directory padre e file finale: symlink o file non
// regolare => ErrSymlink. Restituisce le info Lstat del file.
func (s *Store) lstatRegular(dirParts []string, name string) (os.FileInfo, error) {
	if err := s.checkDirComponents(dirParts...); err != nil {
		return nil, err
	}
	path := filepath.Join(append([]string{s.root}, append(dirParts, name)...)...)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, ErrSymlink
	}
	return info, nil
}

func (s *Store) partDirParts() []string { return []string{uploadsDirName} }

func finalDirParts(userID, sha string) []string { return []string{userID, sha[:2]} }

// StatFinal restituisce le info del blob definitivo senza seguire symlink;
// ErrNotExist se directory o file mancano (riga DB senza file: guaribile).
func (s *Store) StatFinal(userID, sha string) (os.FileInfo, error) {
	if !IsSafeUserID(userID) || !IsSHA256Hex(sha) {
		return nil, os.ErrInvalid
	}
	return s.lstatRegular(finalDirParts(userID, sha), sha)
}

// CreatePart crea in esclusiva il file parziale, senza sovrascrivere una sessione.
func (s *Store) CreatePart(uploadID string) error {
	path, err := s.PartPath(uploadID)
	if err != nil {
		return err
	}
	if err := s.ensureDirComponents(s.partDirParts()...); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|openNoFollowFlag, 0o640)
	if err != nil {
		return err
	}
	return f.Close()
}

// PartSize restituisce la dimensione sul disco; una parte assente vale zero.
// Un parziale symlink è un errore, non una dimensione da credere.
func (s *Store) PartSize(uploadID string) (int64, error) {
	if !IsUploadID(uploadID) {
		return 0, os.ErrInvalid
	}
	info, err := s.lstatRegular(s.partDirParts(), uploadID+".part")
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
	if _, err := s.lstatRegular(s.partDirParts(), uploadID+".part"); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|openNoFollowFlag, 0o640)
	if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		return nil, ErrSymlink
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
	if _, err := s.lstatRegular(s.partDirParts(), uploadID+".part"); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_RDONLY|openNoFollowFlag, 0)
}

// RemovePart elimina il file parziale; l'assenza è idempotente. Se .uploads
// o il parziale sono symlink rifiuta: non cancella nulla fuori dallo store.
func (s *Store) RemovePart(uploadID string) error {
	path, err := s.PartPath(uploadID)
	if err != nil {
		return err
	}
	if _, err := s.lstatRegular(s.partDirParts(), uploadID+".part"); err != nil {
		if os.IsNotExist(err) {
			// Distingui "parziale assente" da ".uploads symlink": nel secondo
			// caso checkDirComponents ha già dato ErrSymlink, non NotExist
			// sul file... se .uploads manca del tutto è comunque idempotente.
			if derr := s.checkDirComponents(s.partDirParts()...); derr != nil && !os.IsNotExist(derr) {
				return derr
			}
			return nil
		}
		return err
	}
	err = os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// hashFileSHA256 calcola l'hash di un file già verificato non-symlink.
func hashFileSHA256(f *os.File) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Publish sposta il parziale nella posizione definitiva. La finalizzazione HTTP
// serializza le pubblicazioni dello stesso utente con userLocks.
//
// Se la destinazione esiste già non viene creduta alla cieca: dimensione e
// SHA-256 devono coincidere con quelli attesi (il parziale è già stato
// verificato dal chiamante). Un file preesistente corrotto/troncato viene
// sostituito dal parziale verificato (guarigione), non il contrario.
// created=true solo se prima non c'era alcun file: se un file corrotto è
// stato sostituito, un successivo errore DB non deve far cancellare il
// contenuto appena guarito.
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
	partInfo, err := s.lstatRegular(s.partDirParts(), uploadID+".part")
	if err != nil {
		return false, err
	}
	if err := s.ensureDirComponents(finalDirParts(userID, sha)...); err != nil {
		return false, err
	}
	dstInfo, dstErr := s.lstatRegular(finalDirParts(userID, sha), sha)
	switch {
	case dstErr == nil:
		// Destinazione presente: valida solo se size e hash coincidono.
		if dstInfo.Size() == partInfo.Size() {
			f, openErr := os.OpenFile(dst, os.O_RDONLY|openNoFollowFlag, 0)
			if openErr != nil {
				return false, openErr
			}
			actual, hashErr := hashFileSHA256(f)
			closeErr := f.Close()
			if hashErr != nil {
				return false, hashErr
			}
			if closeErr != nil {
				return false, closeErr
			}
			if actual == sha {
				if err := s.RemovePart(uploadID); err != nil {
					return false, err
				}
				return false, nil
			}
		}
		// Corrotto o di dimensione diversa: il parziale verificato vince.
		if err := os.Rename(part, dst); err != nil {
			return false, err
		}
		_ = os.Chmod(dst, 0o640)
		syncDir(filepath.Dir(dst))
		return false, nil
	case os.IsNotExist(dstErr):
		if err := os.Rename(part, dst); err != nil {
			// Un altro finalizzatore può aver pubblicato lo stesso hash nel
			// frattempo: ricontrolla con la stessa verifica, non alla cieca.
			if _, statErr := s.lstatRegular(finalDirParts(userID, sha), sha); statErr == nil {
				return s.publishOverExisting(uploadID, userID, sha, part, dst, partInfo)
			}
			return false, err
		}
		_ = os.Chmod(dst, 0o640)
		syncDir(filepath.Dir(dst))
		return true, nil
	default:
		// Symlink o errore di accesso sulla destinazione: parziale conservato.
		return false, dstErr
	}
}

// publishOverExisting gestisce la destinazione comparsa durante il rename.
func (s *Store) publishOverExisting(uploadID, userID, sha, part, dst string, partInfo os.FileInfo) (bool, error) {
	dstInfo, err := s.lstatRegular(finalDirParts(userID, sha), sha)
	if err != nil {
		return false, err
	}
	if dstInfo.Size() == partInfo.Size() {
		f, err := os.OpenFile(dst, os.O_RDONLY|openNoFollowFlag, 0)
		if err != nil {
			return false, err
		}
		actual, hashErr := hashFileSHA256(f)
		closeErr := f.Close()
		if hashErr != nil {
			return false, hashErr
		}
		if closeErr != nil {
			return false, closeErr
		}
		if actual == sha {
			if err := s.RemovePart(uploadID); err != nil {
				return false, err
			}
			return false, nil
		}
	}
	if err := os.Rename(part, dst); err != nil {
		return false, err
	}
	_ = os.Chmod(dst, 0o640)
	syncDir(filepath.Dir(dst))
	return false, nil
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// Open apre un blob in sola lettura e restituisce anche i metadati del file.
func (s *Store) Open(userID, sha string) (*os.File, os.FileInfo, error) {
	path, err := s.FinalPath(userID, sha)
	if err != nil {
		return nil, nil, err
	}
	if _, err := s.lstatRegular(finalDirParts(userID, sha), sha); err != nil {
		return nil, nil, err
	}
	f, err := os.OpenFile(path, os.O_RDONLY|openNoFollowFlag, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, ErrSymlink
	}
	return f, info, nil
}

// VerifyFinal ricalcola lo SHA-256 del blob definitivo e lo confronta con
// il nome atteso: rileva anche corruzione a parità di dimensione.
func (s *Store) VerifyFinal(userID, sha string) (bool, error) {
	f, _, err := s.Open(userID, sha)
	if err != nil {
		return false, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == sha, nil
}

// Remove elimina un blob definitivo; l'assenza è idempotente. Componenti
// symlink fanno rifiutare la rimozione invece di seguirli.
func (s *Store) Remove(userID, sha string) error {
	path, err := s.FinalPath(userID, sha)
	if err != nil {
		return err
	}
	if _, err := s.lstatRegular(finalDirParts(userID, sha), sha); err != nil {
		if os.IsNotExist(err) {
			if derr := s.checkDirComponents(finalDirParts(userID, sha)...); derr != nil && !os.IsNotExist(derr) {
				return derr
			}
			return nil
		}
		return err
	}
	err = os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// RemoveUser elimina esclusivamente la directory di un utente validato.
// Se la directory utente o una shard è un symlink rifiuta (fail-closed):
// RemoveAll non deve mai essere puntato fuori dallo store.
func (s *Store) RemoveUser(ctx context.Context, userID string) error {
	release, ok := s.LockUser(ctx, userID)
	if !ok {
		return os.ErrInvalid
	}
	defer release()
	if err := s.checkDirComponents(userID); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	userDir := filepath.Join(s.root, userID)
	entries, err := os.ReadDir(userDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		info, err := os.Lstat(filepath.Join(userDir, entry.Name()))
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return ErrSymlink
		}
	}
	return os.RemoveAll(userDir)
}

// ListParts restituisce timestamp di modifica dei soli parziali con ID valido.
// Parziali symlink o non regolari sono ignorati (mai seguiti dalla manutenzione).
func (s *Store) ListParts() (map[string]time.Time, error) {
	if err := s.checkDirComponents(s.partDirParts()...); err != nil {
		if os.IsNotExist(err) {
			return map[string]time.Time{}, nil
		}
		return nil, err
	}
	dir := filepath.Join(s.root, uploadsDirName)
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
		info, err := os.Lstat(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		parts[id] = info.ModTime()
	}
	return parts, nil
}
