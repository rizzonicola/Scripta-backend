package auth

import (
	"context"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestBcryptMeasureAfter misura il gate con la capienza di produzione:
// 50 verifiche concorrenti non superano mai max(2, NumCPU) esecuzioni bcrypt
// simultanee. Test manuale per il report SCR-17.
func TestBcryptMeasureAfter(t *testing.T) {
	if os.Getenv("SCR17_MEASURE") == "" {
		t.Skip("misura manuale: eseguire con SCR17_MEASURE=1")
	}
	hash, err := HashPassword("password123")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	CheckPasswordHeld(hash, "password123")
	t.Logf("singolo CheckPasswordHeld cost 10: %v (NumCPU=%d, slots=%d)",
		time.Since(start), runtime.NumCPU(), cap(bcryptSlots))

	var inFlight, peak atomic.Int32
	var wg sync.WaitGroup
	start = time.Now()
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = UsePasswordSlot(context.Background(), func() error {
				n := inFlight.Add(1)
				for {
					p := peak.Load()
					if n <= p || peak.CompareAndSwap(p, n) {
						break
					}
				}
				if !CheckPasswordHeld(hash, "password123") {
					t.Error("password corretta rifiutata")
				}
				inFlight.Add(-1)
				return nil
			})
		}()
	}
	wg.Wait()
	t.Logf("50 verifiche concorrenti: %v, picco concorrenza %d", time.Since(start), peak.Load())
}
