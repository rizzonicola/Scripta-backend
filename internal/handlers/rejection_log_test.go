package handlers

import (
	"bytes"
	"fmt"
	"log"
	"strings"
	"testing"

	"notes-server/internal/models"
)

// TestLogRejectedIsBounded: il log per elemento è limitato ai primi 20; il
// resto resta nei conteggi per motivo (SCR-21.A). Senza il limite un batch
// interamente invalido produce una riga per elemento.
func TestLogRejectedIsBounded(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	rejected := make([]models.RejectedItem, 1000)
	for i := range rejected {
		rejected[i] = models.RejectedItem{Kind: "note", ID: fmt.Sprintf("id-%d", i), Reason: "invalid_folder_id"}
	}
	logRejected(rejected, "client-test")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 21 { // 1 riepilogo + 20 dettagli
		t.Fatalf("righe di log = %d, attese 21", len(lines))
	}
	if !strings.Contains(lines[0], "1000 elementi rifiutati") ||
		!strings.Contains(lines[0], "invalid_folder_id:1000") {
		t.Fatalf("riepilogo assente: %q", lines[0])
	}
	if strings.Contains(buf.String(), "id-100") {
		t.Fatal("loggato un elemento oltre i primi 20")
	}
}

// TestLogRejectedEscapesControlCharacters: un ID con a-capo non deve produrre
// righe di log aggiuntive (log injection), ma restare una sola riga quotata.
func TestLogRejectedEscapesControlCharacters(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	logRejected([]models.RejectedItem{{Kind: "note", ID: "evil\nfake: quota", Reason: "invalid_id"}}, "client-test")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 { // 1 riepilogo + 1 dettaglio
		t.Fatalf("righe di log = %d, attese 2: %q", len(lines), buf.String())
	}
	if strings.Contains(buf.String(), "evil\nfake") {
		t.Fatalf("a-capo non escapato: %q", buf.String())
	}
	if !strings.Contains(buf.String(), `evil\nfake: quota`) {
		t.Fatalf("ID quotato assente: %q", buf.String())
	}
}
