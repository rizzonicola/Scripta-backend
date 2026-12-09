package blobs

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestIdentifiers(t *testing.T) {
	sha := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name string
		fn   func(string) bool
		good string
		bad  []string
	}{
		{"sha", IsSHA256Hex, sha, []string{strings.ToUpper(sha), sha[:63], sha + "a", "../" + sha, strings.Repeat("g", 64), strings.Repeat("é", 32), strings.Repeat("\x00", 64)}},
		{"upload", IsUploadID, strings.Repeat("0", 32), []string{strings.Repeat("A", 32), strings.Repeat("0", 31), strings.Repeat("0", 33), "../" + strings.Repeat("0", 27), strings.Repeat("é", 16), strings.Repeat("\x00", 32)}},
		{"user", IsSafeUserID, "User_01-9", []string{"", "..", "../x", "a/b", "a\\b", "a\x00b", "é", strings.Repeat("a", 65)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.fn(tc.good) {
				t.Fatalf("valore valido rifiutato: %q", tc.good)
			}
			for _, bad := range tc.bad {
				if tc.fn(bad) {
					t.Errorf("valore non valido accettato: %q", bad)
				}
			}
		})
	}
}

func TestDetectMIME(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"pdf", []byte("%PDF-1.7"), MimePDF},
		{"pdf-header-offset", append(append([]byte("x"), make([]byte, 900)...), []byte("%PDF-")...), MimePDF},
		{"jpeg", []byte{0xff, 0xd8, 0xff, 0x00}, MimeJPEG},
		{"png", []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, MimePNG},
		{"gif87", []byte("GIF87a..."), MimeGIF},
		{"gif89", []byte("GIF89a..."), MimeGIF},
		{"webp", []byte("RIFF1234WEBPdata"), MimeWebP},
		{"webp-without-marker", []byte("RIFF1234JUNKdata"), ""},
		{"text", []byte("hello world"), ""},
		{"html", []byte("<html><body>hello</body></html>"), ""},
		{"svg", []byte("<svg xmlns=\"http://www.w3.org/2000/svg\"></svg>"), ""},
		{"zip", []byte{'P', 'K', 3, 4, 0, 0}, ""},
		{"pdf-too-late", append(make([]byte, 1024), []byte("%PDF-")...), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DetectMIME(tc.data); got != tc.want {
				t.Fatalf("DetectMIME() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStoreLifecycleAndTraversal(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("1", 32)
	sha := strings.Repeat("a", 64)
	if err := store.CreatePart(id); err != nil {
		t.Fatal(err)
	}
	if n, err := store.PartSize(id); err != nil || n != 0 {
		t.Fatalf("PartSize vuoto = %d, %v", n, err)
	}
	f, err := store.OpenPartForAppend(id, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("contenuto di prova")); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := store.PartSize(id); err != nil || n != int64(len("contenuto di prova")) {
		t.Fatalf("PartSize dopo append = %d, %v", n, err)
	}
	created, err := store.Publish(id, "utente_1", sha)
	if err != nil || !created {
		t.Fatalf("Publish = %v, %v", created, err)
	}
	f2, info, err := store.Open("utente_1", sha)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(f2)
	_ = f2.Close()
	if err != nil || string(data) != "contenuto di prova" || info.Size() != int64(len(data)) {
		t.Fatalf("Open: dati %q, info=%v, err=%v", data, info, err)
	}

	// Una seconda sessione con lo stesso hash viene trattata come dedupe.
	id2 := strings.Repeat("2", 32)
	if err := store.CreatePart(id2); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mustPartPath(t, store, id2), []byte("duplicato"), 0o640); err != nil {
		t.Fatal(err)
	}
	created, err = store.Publish(id2, "utente_1", sha)
	if err != nil || created {
		t.Fatalf("Publish dedupe = %v, %v", created, err)
	}
	if err := store.Remove("utente_1", sha); err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveUser("utente_1"); err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveUser("../escape"); err == nil {
		t.Fatal("RemoveUser ha accettato path traversal")
	}
	if _, err := store.PartPath("../escape"); err == nil {
		t.Fatal("PartPath ha accettato path traversal")
	}
	if _, err := store.FinalPath("../escape", sha); err == nil {
		t.Fatal("FinalPath ha accettato userID non valido")
	}
	if _, err := store.FinalPath("utente_1", "../"+sha); err == nil {
		t.Fatal("FinalPath ha accettato sha non valido")
	}
}

func mustPartPath(t *testing.T, store *Store, id string) string {
	t.Helper()
	p, err := store.PartPath(id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestStorePublishConcurrentDedupe(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const userID = "user_1"
	const sha = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	ids := []string{"11111111111111111111111111111111", "22222222222222222222222222222222"}
	for _, id := range ids {
		if err := store.CreatePart(id); err != nil {
			t.Fatal(err)
		}
		path, err := store.PartPath(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("contenuto identico"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	type result struct {
		created bool
		err     error
	}
	results := make(chan result, len(ids))
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(uploadID string) {
			defer wg.Done()
			created, err := store.Publish(uploadID, userID, sha)
			results <- result{created: created, err: err}
		}(id)
	}
	wg.Wait()
	close(results)
	createdCount := 0
	for result := range results {
		if result.err != nil {
			t.Fatal(result.err)
		}
		if result.created {
			createdCount++
		}
	}
	if createdCount != 1 {
		t.Fatalf("una sola pubblicazione deve creare il blob, got %d", createdCount)
	}
	f, _, err := store.Open(userID, sha)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
}

func TestStoreListUsersBlobsAndParts(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	userID := "utente-1"
	sha := "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	partID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if err := store.CreatePart(partID); err != nil {
		t.Fatal(err)
	}
	parts, err := store.ListParts()
	if err != nil || len(parts) != 1 {
		t.Fatalf("ListParts: %v %v", parts, err)
	}
	path, err := store.PartPath(partID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("contenuto"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Publish(partID, userID, sha); err != nil {
		t.Fatal(err)
	}
	users, err := store.ListUsers()
	if err != nil || len(users) != 1 || users[0] != userID {
		t.Fatalf("ListUsers: %v %v", users, err)
	}
	shas, err := store.ListUserBlobs(userID)
	if err != nil || len(shas) != 1 || shas[0] != sha {
		t.Fatalf("ListUserBlobs: %v %v", shas, err)
	}
	if err := store.RemoveUser(userID); err != nil {
		t.Fatal(err)
	}
	users, err = store.ListUsers()
	if err != nil || len(users) != 0 {
		t.Fatalf("ListUsers dopo RemoveUser: %v %v", users, err)
	}
	if err := store.RemovePart(partID); err != nil {
		t.Fatal(err)
	}
}

func TestStoreLocksAreSharedAndContextAware(t *testing.T) {
	first, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	release, ok := first.LockUser(context.Background(), "utente_1")
	if !ok {
		t.Fatal("LockUser non acquisito")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, ok := second.LockUser(ctx, "utente_1"); ok {
		t.Fatal("due Store nello stesso processo hanno acquisito il lock dello stesso utente")
	}
	release()

	// Due download possono convivere, mentre una modifica esclusiva attende.
	releaseRead1, ok := first.RLockUser(context.Background(), "utente_1")
	if !ok {
		t.Fatal("RLockUser 1 non acquisito")
	}
	releaseRead2, ok := second.RLockUser(context.Background(), "utente_1")
	if !ok {
		t.Fatal("RLockUser 2 non acquisito in parallelo")
	}
	ctxWrite, cancelWrite := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelWrite()
	if _, ok := first.LockUser(ctxWrite, "utente_1"); ok {
		t.Fatal("LockUser esclusivo acquisito mentre erano attivi due lettori")
	}
	releaseRead1()
	releaseRead2()

	releasePart, ok := first.LockUpload(context.Background(), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if !ok {
		t.Fatal("LockUpload non acquisito")
	}
	ctxPart, cancelPart := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelPart()
	if _, ok := second.LockUpload(ctxPart, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"); ok {
		t.Fatal("due Store nello stesso processo hanno acquisito il lock della stessa sessione")
	}
	releasePart()

	if _, ok := first.LockUser(context.Background(), "../utente"); ok {
		t.Fatal("LockUser ha accettato un ID non sicuro")
	}
	if _, ok := first.LockUpload(context.Background(), "../part"); ok {
		t.Fatal("LockUpload ha accettato un ID non valido")
	}
}
