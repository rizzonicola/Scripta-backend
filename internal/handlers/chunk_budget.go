package handlers

import (
	"context"
	"sync"
)

// defaultChunkBudgetBytes limita la somma dei buffer dei PATCH in lettura:
// i body vengono letti prima dei lock (SCR-02.B), quindi senza un tetto N
// client lenti potrebbero tenere N×16 MiB in RAM.
const defaultChunkBudgetBytes int64 = 64 << 20

// chunkBudget limita la memoria dei blocchi in lettura. Il peso è la
// dimensione del blocco: i chunk piccoli non si serializzano tra loro.
var chunkBudget = newByteBudget(defaultChunkBudgetBytes)

// byteBudget è un semaforo pesato ctx-aware.
type byteBudget struct {
	mu       sync.Mutex
	capacity int64
	used     int64
	changed  chan struct{}
}

func newByteBudget(capacity int64) *byteBudget {
	return &byteBudget{capacity: capacity, changed: make(chan struct{})}
}

func (b *byteBudget) acquire(ctx context.Context, n int64) bool {
	if n > b.capacity {
		n = b.capacity
	}
	for {
		b.mu.Lock()
		if b.used+n <= b.capacity {
			b.used += n
			b.mu.Unlock()
			return true
		}
		ch := b.changed
		b.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return false
		}
	}
}

func (b *byteBudget) release(n int64) {
	if n > b.capacity {
		n = b.capacity
	}
	b.mu.Lock()
	b.used -= n
	close(b.changed)
	b.changed = make(chan struct{})
	b.mu.Unlock()
}
