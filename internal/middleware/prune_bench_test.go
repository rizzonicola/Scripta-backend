package middleware

import (
	"fmt"
	"testing"
	"time"
)

func BenchmarkPrune10k(b *testing.B) {
	limiter := newKeyedRateLimiter(1, 1, time.Minute)
	old := time.Now().Add(-2 * time.Minute)
	for i := 0; i < maxRateLimitEntries; i++ {
		limiter.entries[fmt.Sprintf("old-%d", i)] = &rateLimitEntry{tokens: 1, lastSeen: old}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		limiter.mu.Lock()
		limiter.pruneLocked(time.Now())
		limiter.mu.Unlock()
	}
}
