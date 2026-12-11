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
