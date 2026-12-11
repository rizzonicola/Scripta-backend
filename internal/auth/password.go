package auth

import (
	"context"
	"errors"
	"runtime"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	MinPasswordLen = 8
	// MaxPasswordBytes: bcrypt considera solo i primi 72 byte. Rifiutare di
	// più evita sia il troncamento silenzioso sia hashing costoso su input
	// arbitrariamente grandi.
	MaxPasswordBytes = 72
)

var (
	ErrPasswordTooShort = errors.New("la password deve avere almeno 8 caratteri")
	ErrPasswordTooLong  = errors.New("la password non può superare i 72 byte")
)

// ErrBcryptBusy: tutti gli slot bcrypt sono occupati e l'attesa ha superato
// bcryptSlotWait. Il chiamante deve rispondere 503 retryable, senza rivelare
// se l'utente esiste (il gate è acquisito prima della query, vedi Login).
var ErrBcryptBusy = errors.New("verifica password temporaneamente sovraccarica")

const bcryptSlotWait = 2 * time.Second

// bcryptSlots limita le operazioni bcrypt simultanee nel processo: bcrypt è
// CPU-bound (~56 ms a cost 10 su una CPU moderna) e senza tetto una botnet
// distribuita su molti IP satura tutti i core, rallentando anche le sync.
// È una variabile per poterla ridurre nei test.
var bcryptSlots = make(chan struct{}, max(2, runtime.NumCPU()))

// UsePasswordSlot esegue fn tenendo uno slot bcrypt, attendendo al massimo
// bcryptSlotWait (o la scadenza del ctx). Restituisce ErrBcryptBusy senza
// eseguire fn se l'attesa scade.
func UsePasswordSlot(ctx context.Context, fn func() error) error {
	if !acquireBcryptSlot(ctx) {
		return ErrBcryptBusy
	}
	defer func() { <-bcryptSlots }()
	return fn()
}

func acquireBcryptSlot(ctx context.Context) bool {
	select {
	case bcryptSlots <- struct{}{}:
		return true
	default:
	}
	timer := time.NewTimer(bcryptSlotWait)
	defer timer.Stop()
	select {
	case bcryptSlots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	case <-timer.C:
		return false
	}
}

// ValidatePassword applica i requisiti minimi di una nuova password.
func ValidatePassword(plain string) error {
	if len(plain) < MinPasswordLen {
		return ErrPasswordTooShort
	}
	if len(plain) > MaxPasswordBytes {
		return ErrPasswordTooLong
	}
	return nil
}

// HashPassword cifra una password in chiaro con bcrypt.
// La password in chiaro non viene mai persistita né loggata.
func HashPassword(plain string) (string, error) {
	if len(plain) > MaxPasswordBytes {
		return "", ErrPasswordTooLong
	}
	var hash string
	err := UsePasswordSlot(context.Background(), func() error {
		h, err := bcrypt.GenerateFromPassword([]byte(plain), bcrypt.DefaultCost)
		if err != nil {
			return err
		}
		hash = string(h)
		return nil
	})
	return hash, err
}

// CheckPassword verifica una password in chiaro contro l'hash bcrypt salvato.
// Acquisisce il gate; per il login usare CheckPasswordHeld dentro
// UsePasswordSlot, che acquisisce il gate PRIMA della query utente.
func CheckPassword(hash, plain string) bool {
	ok := false
	_ = UsePasswordSlot(context.Background(), func() error {
		ok = CheckPasswordHeld(hash, plain)
		return nil
	})
	return ok
}

// CheckPasswordHeld è CheckPassword senza acquisizione: il chiamante deve
// già tenere uno slot (UsePasswordSlot).
func CheckPasswordHeld(hash, plain string) bool {
	if len(plain) > MaxPasswordBytes {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(plain)) == nil
}
