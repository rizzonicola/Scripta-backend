package handlers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"notes-server/internal/models"
)

func TestByteBudgetWaitsAndReleases(t *testing.T) {
	b := newByteBudget(10)
	if !b.acquire(context.Background(), 8) {
		t.Fatal("prima acquisizione fallita")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if b.acquire(ctx, 5) {
		t.Fatal("acquisizione oltre la capacità riuscita")
	}
	b.release(8)
	if !b.acquire(context.Background(), 5) {
		t.Fatal("acquisizione dopo il rilascio fallita")
	}
	b.release(5)
}

// gatedBody eroga un byte, segnala l'inizio della lettura e attende il via per
// il resto: simula un PATCH su rete lenta.
type gatedBody struct {
	started chan struct{}
	release chan struct{}
	mu      sync.Mutex
	sent    int
	total   int
}

func (g *gatedBody) Read(p []byte) (int, error) {
	g.mu.Lock()
	if g.sent == 0 {
		g.sent++
		g.mu.Unlock()
		close(g.started)
		p[0] = 'a'
		return 1, nil
	}
	g.mu.Unlock()
	if g.sent >= g.total {
		return 0, io.EOF
	}
	<-g.release
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sent >= g.total {
		return 0, io.EOF
	}
	p[0] = 'b'
	g.sent++
	return 1, nil
}

func TestPatchSlowBodyDoesNotBlockSync(t *testing.T) {
	f := newBlobHandlerFixture(t)
	content := []byte("abcd")
	sha := blobSHA(content)
	id, _ := createBlobSession(t, f, content, sha)

	body := &gatedBody{started: make(chan struct{}), release: make(chan struct{}), total: 2}
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/blobs/upload?id="+id, body).WithContext(f.ctx)
	req.ContentLength = 2
	req.Header.Set("Content-Type", "application/offset+octet-stream")
	req.Header.Set("Upload-Offset", "0")
	rr := httptest.NewRecorder()
	patchDone := make(chan struct{})
	go func() {
		defer close(patchDone)
		f.h.Upload(rr, req)
	}()
	select {
	case <-body.started:
	case <-time.After(2 * time.Second):
		close(body.release)
		t.Fatal("PATCH non ha iniziato a leggere il body")
	}

	// Mentre il PATCH attende la rete, la sync di sole note dello stesso
	// utente deve poter completare: nessun lock è ancora stato preso.
	syncH := NewSyncHandler(f.db)
	ctx, cancel := context.WithTimeout(f.ctx, 500*time.Millisecond)
	defer cancel()
	syncDone := make(chan syncResult, 1)
	go func() { syncDone <- syncH.process(ctx, f.userID, &models.SyncRequest{}) }()
	select {
	case res := <-syncDone:
		if res.status != 0 && res.status != http.StatusOK {
			t.Fatalf("sync durante PATCH: status=%d message=%q", res.status, res.message)
		}
	case <-ctx.Done():
		close(body.release)
		t.Fatal("sync bloccata da un PATCH lento")
	}

	close(body.release)
	select {
	case <-patchDone:
	case <-time.After(2 * time.Second):
		t.Fatal("PATCH non è terminato dopo lo sblocco")
	}
	if rr.Code != http.StatusNoContent {
		t.Fatalf("PATCH: status=%d body=%s", rr.Code, rr.Body.String())
	}
}
