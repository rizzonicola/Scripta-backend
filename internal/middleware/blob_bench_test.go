package middleware

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type noReaderFrom struct{ http.ResponseWriter }

func hideReaderFrom(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(noReaderFrom{w}, r)
	})
}

func benchmarkBlobDownload(b *testing.B, wrap func(http.Handler) http.Handler) {
	path := filepath.Join(b.TempDir(), "blob.bin")
	if err := os.WriteFile(path, make([]byte, 100<<20), 0o600); err != nil {
		b.Fatal(err)
	}
	h := wrap(timing(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, err := os.Open(path)
		if err != nil {
			http.Error(w, "open", http.StatusInternalServerError)
			return
		}
		defer f.Close()
		http.ServeContent(w, r, "blob.bin", time.Unix(0, 0), f)
	}), time.Hour, noLog))
	srv := httptest.NewServer(h)
	defer srv.Close()
	client := srv.Client()
	b.SetBytes(100 << 20)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, err := client.Get(srv.URL + "/api/v1/blobs/download")
		if err != nil {
			b.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			b.Fatal(err)
		}
		resp.Body.Close()
	}
}

func BenchmarkBlobDownload100MB(b *testing.B) {
	b.Run("new", func(b *testing.B) {
		benchmarkBlobDownload(b, func(h http.Handler) http.Handler { return h })
	})
	b.Run("old-simulated", func(b *testing.B) {
		benchmarkBlobDownload(b, hideReaderFrom)
	})
}
