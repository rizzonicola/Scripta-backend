package handlers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"notes-server/internal/middleware"
)

func TestSyncAdmissionWeightsByBodySize(t *testing.T) {
	h := &SyncHandler{syncBudget: newByteBudget(1000)}
	ctx := context.Background()

	heavy, res := h.admitSync(ctx, "u1", 800)
	if res != admissionGranted {
		t.Fatalf("prima admission: %d", res)
	}
	// 800+100 <= 1000: una sync piccola passa accanto a una grande.
	small, res := h.admitSync(ctx, "u2", 100)
	if res != admissionGranted {
		t.Fatalf("admission piccola bloccata: %d", res)
	}
	// 800+100+200 > 1000: questa deve attendere.
	waitCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, res := h.admitSync(waitCtx, "u3", 200); res != admissionCanceled {
		t.Fatalf("atteso blocco per budget pieno, ottenuto %d", res)
	}

	heavy.Release()
	other, res := h.admitSync(ctx, "u3", 200)
	if res != admissionGranted {
		t.Fatalf("dopo il rilascio: %d", res)
	}
	small.Release()
	other.Release()
	// Il budget è tornato libero.
	probe, res := h.admitSync(ctx, "u4", 1000)
	if res != admissionGranted {
		t.Fatalf("budget non rilasciato: %d", res)
	}
	probe.Release()
}

func TestSyncAdmissionReleaseUsesAdmittedBudget(t *testing.T) {
	oldBudget := newByteBudget(1000)
	h := &SyncHandler{syncBudget: oldBudget}
	a, res := h.admitSync(context.Background(), "u1", 400)
	if res != admissionGranted {
		t.Fatalf("admission: %d", res)
	}

	// Sostituire il budget non deve far addebitare il rilascio al nuovo.
	h.SetSyncMemoryBudget(2000)
	a.Release()
	if oldBudget.used != 0 {
		t.Fatalf("budget acquisito non rilasciato: used=%d", oldBudget.used)
	}
	if h.syncBudget.used != 0 {
		t.Fatalf("rilascio addebitato al budget sbagliato: used=%d", h.syncBudget.used)
	}
}

func TestSyncReturns503WhenMemoryBudgetSaturated(t *testing.T) {
	oldWait := syncBudgetWait
	syncBudgetWait = 50 * time.Millisecond
	t.Cleanup(func() { syncBudgetWait = oldWait })

	h := &SyncHandler{syncBudget: newByteBudget(100), MaxBodyBytes: 1 << 20}
	if !h.syncBudget.acquire(context.Background(), 100) {
		t.Fatal("saturazione del budget fallita")
	}
	defer h.syncBudget.release(100)

	ctx := context.WithValue(context.Background(), middleware.CtxUserID, "u1")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sync", strings.NewReader(`{"last_synced_at":0}`)).WithContext(ctx)
	rec := httptest.NewRecorder()
	h.Sync(rec, req)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("status=%d Retry-After=%q body=%s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
}

type chunkReader struct {
	chunks []string
	i      int
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if c.i >= len(c.chunks) {
		return 0, io.EOF
	}
	n := copy(p, c.chunks[c.i])
	c.i++
	return n, nil
}

func (c *chunkReader) Close() error { return nil }

func TestIdleDeadlineBodyExtendsAndCaps(t *testing.T) {
	start := time.Now()
	var deadlines []time.Time
	body := newIdleDeadlineBodyWithSet(func(d time.Time) error {
		deadlines = append(deadlines, d)
		return nil
	}, &chunkReader{chunks: []string{"ab", "cd", "ef"}}, 100*time.Millisecond, 50*time.Millisecond)

	// La deadline iniziale non deve superare il tetto assoluto (tolleranza
	// per il time.Now interno al costruttore).
	cap := start.Add(70 * time.Millisecond)
	if len(deadlines) != 1 || deadlines[0].After(cap) {
		t.Fatalf("deadline iniziale fuori tetto: %v", deadlines)
	}
	buf := make([]byte, 8)
	for i := 0; i < 3; i++ {
		if n, err := body.Read(buf); err != nil || n == 0 {
			t.Fatalf("read %d: n=%d err=%v", i, n, err)
		}
	}
	if len(deadlines) != 4 {
		t.Fatalf("deadline aggiornate %d volte, attese 4", len(deadlines))
	}
	if last := deadlines[len(deadlines)-1]; last.After(cap) {
		t.Fatalf("deadline oltre il tetto assoluto: %v", last)
	}
}
