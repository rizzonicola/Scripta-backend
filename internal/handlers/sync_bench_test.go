package handlers

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"notes-server/internal/db"
	"notes-server/internal/models"
)

func benchmarkSync(b *testing.B, notesPerBatch int) {
	b.Helper()
	sqlDB, err := db.Open(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = sqlDB.Close() })
	user, err := db.NewUsersRepo(sqlDB).Create(context.Background(), "bench", "hash")
	if err != nil {
		b.Fatal(err)
	}

	h := NewSyncHandler(sqlDB)
	ctx := context.Background()
	last := int64(0)
	base := time.Now().Add(-time.Hour).UnixMilli()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := &models.SyncRequest{
			LastSyncedAt: last,
			Notes:        make([]models.NoteDTO, notesPerBatch),
		}
		for j := range req.Notes {
			ts := base + int64(i*notesPerBatch+j)
			req.Notes[j] = models.NoteDTO{
				ID:        fmt.Sprintf("note-%d-%d", i, j),
				Title:     "nota",
				Content:   "contenuto della nota",
				CreatedAt: ts,
				UpdatedAt: ts,
			}
		}
		res := h.process(ctx, user.ID, req)
		if res.resp == nil {
			b.Fatalf("sync fallita: status=%d message=%q rejected=%v", res.status, res.message, res.rejected)
		}
		last = res.resp.ServerTime
	}
}

func BenchmarkSyncProcess100Notes(b *testing.B) {
	benchmarkSync(b, 100)
}

func BenchmarkSyncProcess1000Notes(b *testing.B) {
	benchmarkSync(b, 1000)
}

// BenchmarkFullResyncProcess misura costruzione della risposta completa con
// un dataset sintetico residente nel DB. Non include serializzazione HTTP o
// tempo di trasmissione al client: è un benchmark del solo handler/process.
func BenchmarkFullResyncProcess1000Notes(b *testing.B) {
	benchmarkFullResync(b, 1000)
}

func BenchmarkFullResyncProcess10000Notes(b *testing.B) {
	benchmarkFullResync(b, 10000)
}

func benchmarkFullResync(b *testing.B, noteCount int) {
	b.Helper()
	sqlDB, err := db.Open(filepath.Join(b.TempDir(), "full-resync.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = sqlDB.Close() })
	user, err := db.NewUsersRepo(sqlDB).Create(context.Background(), "bench", "hash")
	if err != nil {
		b.Fatal(err)
	}
	h := NewSyncHandler(sqlDB)
	base := time.Now().Add(-time.Hour).UnixMilli()
	// 5 KB per nota: un contenuto da 30 byte non fa emergere il costo del
	// TEMP B-TREE che ordina la riga intera (vedi SCR-07).
	content := strings.Repeat("contenuto della nota ", 250)
	seed := &models.SyncRequest{Notes: make([]models.NoteDTO, noteCount)}
	for i := range seed.Notes {
		ts := base + int64(i)
		seed.Notes[i] = models.NoteDTO{ID: fmt.Sprintf("full-%d", i), Title: "titolo", Content: content, CreatedAt: ts, UpdatedAt: ts}
	}
	if result := h.process(context.Background(), user.ID, seed); result.resp == nil {
		b.Fatalf("seed full resync fallito: status=%d message=%q", result.status, result.message)
	}
	request := &models.SyncRequest{LastSyncedAt: -1}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		result := h.process(context.Background(), user.ID, request)
		if result.resp == nil || !result.resp.FullResync || len(result.resp.Notes) != noteCount {
			b.Fatalf("full resync non completo: status=%d notes=%d", result.status, len(result.resp.Notes))
		}
	}
}
