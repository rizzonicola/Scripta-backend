package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"notes-server/internal/db"
	"notes-server/internal/models"
)

func readStats() runtime.MemStats {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m
}

var memSink any

// TestScr15MemoryMeasure non è un test: stampa i picchi di heap di push e
// pull per il report SCR-15. Si esegue manualmente con -run e -v.
func TestScr15MemoryMeasure(t *testing.T) {
	if os.Getenv("SCR15_MEASURE") == "" {
		t.Skip("misura manuale: eseguire con SCR15_MEASURE=1")
	}
	ctx := context.Background()

	// Push: body JSON sintetico da 64 MiB (12.000 note da ~5 KB).
	const noteCount = 12000
	content := strings.Repeat("x", 5*1024)
	req := &models.SyncRequest{Notes: make([]models.NoteDTO, noteCount)}
	for i := range req.Notes {
		req.Notes[i] = models.NoteDTO{ID: fmt.Sprintf("push-%d", i), Title: "t", Content: content, CreatedAt: 1, UpdatedAt: 1}
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("body push: %.1f MiB", float64(len(body))/(1<<20))
	runtime.GC()
	before := readStats()
	decoded, ok := decodeSyncRequest(httptest.NewRecorder(),
		httptest.NewRequest("POST", "/api/v1/sync", bytes.NewReader(body)), int64(len(body))+1)
	if !ok {
		t.Fatal("decode fallita")
	}
	after := readStats()
	runtime.KeepAlive(body)
	memSink = decoded
	t.Logf("push decode: heap %.1f -> %.1f MiB (delta %.1f MiB, x%.1f del body); TotalAlloc +%.1f MiB (x%.1f)",
		float64(before.HeapAlloc)/(1<<20), float64(after.HeapAlloc)/(1<<20),
		float64(after.HeapAlloc-before.HeapAlloc)/(1<<20), float64(after.HeapAlloc-before.HeapAlloc)/float64(len(body)),
		float64(after.TotalAlloc-before.TotalAlloc)/(1<<20), float64(after.TotalAlloc-before.TotalAlloc)/float64(len(body)))

	// Pull: account da ~200 MB (40.000 note da 5 KB).
	sqlDB, err := db.Open(filepath.Join(t.TempDir(), "mem-pull.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	user, err := db.NewUsersRepo(sqlDB).Create(ctx, "mem", "hash")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40000; i++ {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO notes (id, user_id, title, content, created_at, updated_at, synced_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			fmt.Sprintf("pull-%d", i), user.ID, "titolo", content, 1, 1, i+1); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	h := NewSyncHandler(sqlDB)
	runtime.GC()
	before = readStats()
	result := h.process(ctx, user.ID, &models.SyncRequest{LastSyncedAt: -1})
	if result.resp == nil || len(result.resp.Notes) != 40000 {
		t.Fatalf("pull: %+v", result)
	}
	after = readStats()
	memSink = result
	t.Logf("pull 40k note (%.0f MiB di contenuti): heap %.1f -> %.1f MiB (delta %.1f MiB); TotalAlloc +%.1f MiB",
		float64(40000*5*1024)/(1<<20),
		float64(before.HeapAlloc)/(1<<20), float64(after.HeapAlloc)/(1<<20), float64(after.HeapAlloc-before.HeapAlloc)/(1<<20),
		float64(after.TotalAlloc-before.TotalAlloc)/(1<<20))

	// Tempo indicativo del pull, per contestualizzare i numeri.
	start := time.Now()
	result = h.process(ctx, user.ID, &models.SyncRequest{LastSyncedAt: -1})
	t.Logf("pull 40k note: %v", time.Since(start))
	memSink = result
}
