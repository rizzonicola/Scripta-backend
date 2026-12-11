package auth

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestUsePasswordSlotLimitsConcurrency riduce il gate a 2 slot e verifica
// che non più di 2 callback siano in esecuzione insieme (SCR-17).
func TestUsePasswordSlotLimitsConcurrency(t *testing.T) {
	old := bcryptSlots
	bcryptSlots = make(chan struct{}, 2)
	defer func() { bcryptSlots = old }()

	var inFlight, peak atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := UsePasswordSlot(context.Background(), func() error {
				n := inFlight.Add(1)
				for {
					p := peak.Load()
					if n <= p || peak.CompareAndSwap(p, n) {
						break
					}
				}
				time.Sleep(5 * time.Millisecond)
				inFlight.Add(-1)
				return nil
			})
			if err != nil {
				t.Errorf("UsePasswordSlot: %v", err)
			}
		}()
	}
	wg.Wait()
	if peak.Load() > 2 {
		t.Fatalf("concorrenza bcrypt = %d, attesa <= 2", peak.Load())
	}
}

// TestUsePasswordSlotTimeout: con l'unico slot occupato, l'attesa scade e fn
// non viene eseguita.
func TestUsePasswordSlotTimeout(t *testing.T) {
	old := bcryptSlots
	bcryptSlots = make(chan struct{}, 1)
	defer func() { bcryptSlots = old }()

	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- UsePasswordSlot(context.Background(), func() error {
			<-release
			return nil
		})
	}()
	for len(bcryptSlots) == 0 {
		time.Sleep(time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err := UsePasswordSlot(ctx, func() error {
		t.Error("fn non deve essere eseguita senza slot")
		return nil
	})
	if !errors.Is(err, ErrBcryptBusy) {
		t.Fatalf("errore = %v, atteso ErrBcryptBusy", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("prima UsePasswordSlot: %v", err)
	}
}

func TestCheckPasswordHeld(t *testing.T) {
	hash, err := HashPassword("password123")
	if err != nil {
		t.Fatal(err)
	}
	if !CheckPasswordHeld(hash, "password123") {
		t.Fatal("password corretta rifiutata")
	}
	if CheckPasswordHeld(hash, "sbagliata") {
		t.Fatal("password errata accettata")
	}
}
