package middleware

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestKeyedRateLimiterConsumesBurstAndSeparatesKeys(t *testing.T) {
	limiter := newKeyedRateLimiter(0, 1, time.Hour)
	if !limiter.allow("a") {
		t.Fatal("il primo token del burst deve essere disponibile")
	}
	if limiter.allow("a") {
		t.Fatal("il secondo token deve essere rifiutato con burst 1 e refill 0")
	}
	if !limiter.allow("b") {
		t.Fatal("le chiavi devono avere bucket indipendenti")
	}
}

func TestKeyedRateLimiterPrunesStaleEntriesOnDemand(t *testing.T) {
	limiter := newKeyedRateLimiter(1, 1, time.Minute)
	limiter.mu.Lock()
	limiter.entries["stale"] = &rateLimitEntry{tokens: 1, lastSeen: time.Now().Add(-2 * time.Minute)}
	limiter.nextPrune = time.Now().Add(-time.Second)
	limiter.mu.Unlock()

	if !limiter.allow("fresh") {
		t.Fatal("una chiave nuova deve ottenere il burst")
	}
	limiter.mu.Lock()
	_, staleStillPresent := limiter.entries["stale"]
	limiter.mu.Unlock()
	if staleStillPresent {
		t.Fatal("l'entry inattiva non è stata rimossa dal prune on-demand")
	}
}

func TestKeyedRateLimiterBoundsKeyCardinality(t *testing.T) {
	limiter := newKeyedRateLimiter(1, 1, time.Hour)
	now := time.Now()
	limiter.mu.Lock()
	for i := 0; i < maxRateLimitEntries; i++ {
		limiter.entries[string(rune(i+1))] = &rateLimitEntry{tokens: 1, lastSeen: now}
	}
	limiter.nextPrune = now.Add(time.Hour)
	limiter.mu.Unlock()

	if limiter.allow("overflow-key") {
		t.Fatal("una chiave oltre il tetto di cardinalità non deve essere ammessa")
	}
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	if len(limiter.entries) != maxRateLimitEntries {
		t.Fatalf("la mappa è cresciuta oltre il tetto: %d", len(limiter.entries))
	}
}

func TestKeyedRateLimiterDoesNotPruneAtCapBeforeInterval(t *testing.T) {
	limiter := newKeyedRateLimiter(1, 1, time.Minute)
	now := time.Now()
	limiter.mu.Lock()
	for i := 0; i < maxRateLimitEntries-1; i++ {
		limiter.entries[fmt.Sprintf("fresh-%d", i)] = &rateLimitEntry{tokens: 1, lastSeen: now}
	}
	limiter.entries["stale"] = &rateLimitEntry{tokens: 1, lastSeen: now.Add(-2 * time.Minute)}
	limiter.nextPrune = now.Add(time.Hour)
	limiter.mu.Unlock()

	if limiter.allow("overflow-key") {
		t.Fatal("una chiave oltre il tetto non deve essere ammessa prima del prune periodico")
	}
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	if _, ok := limiter.entries["stale"]; !ok {
		t.Fatal("il ramo cap non deve scansionare la mappa prima del prune periodico")
	}
}

func TestKeyedRateLimiterConcurrentAccessStaysBounded(t *testing.T) {
	limiter := newKeyedRateLimiter(2, 5, time.Minute)
	var wg sync.WaitGroup
	for worker := 0; worker < 64; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				limiter.allow(fmt.Sprintf("client-%d", (worker+i)%128))
			}
		}(worker)
	}
	wg.Wait()

	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	if len(limiter.entries) > maxRateLimitEntries {
		t.Fatalf("la mappa ha superato il cap: %d", len(limiter.entries))
	}
	for key, entry := range limiter.entries {
		if entry.refs != 0 {
			t.Fatalf("bucket %q ancora referenziato dopo il completamento delle richieste: %d", key, entry.refs)
		}
	}
}
