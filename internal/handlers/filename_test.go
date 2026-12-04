package handlers

import (
	"strings"
	"testing"
)

func TestSanitizeFilenameRemovesControlChars(t *testing.T) {
	got := sanitizeFilename("Riunione\r\nSet-Cookie: x")
	for _, r := range got {
		if r < 0x20 || r == 0x7f {
			t.Fatalf("carattere di controllo %q sopravvissuto in %q", r, got)
		}
	}
	if strings.ContainsAny(got, "\r\n\"") {
		t.Fatalf("nome file non sicuro per Content-Disposition: %q", got)
	}
}

func TestSanitizeFilenameRemovesPathSeparators(t *testing.T) {
	if got := sanitizeFilename("../etc/passwd"); strings.ContainsAny(got, `/\`) {
		t.Fatalf("separatore di percorso sopravvissuto: %q", got)
	}
}

func TestSanitizeFilenameFallbackAndUnicode(t *testing.T) {
	if got := sanitizeFilename(" \r\n "); got != "nota" {
		t.Fatalf("fallback = %q, atteso \"nota\"", got)
	}
	if got := sanitizeFilename("Riunione àèì"); got != "Riunione àèì" {
		t.Fatalf("caratteri Unicode alterati: %q", got)
	}
}

func TestMarkdownContentDispositionAddsRFC5987Filename(t *testing.T) {
	got := markdownContentDisposition(sanitizeFilename("Réunion — 日本"))
	if !strings.Contains(got, `filename="Réunion — 日本.md"`) {
		t.Fatalf("filename legacy non preservato: %q", got)
	}
	const encoded = "filename*=UTF-8''R%C3%A9union%20%E2%80%94%20%E6%97%A5%E6%9C%AC.md"
	if !strings.Contains(got, encoded) {
		t.Fatalf("filename* UTF-8 assente o errato: %q", got)
	}
}

func TestMarkdownContentDispositionKeepsSanitizedHeaderSafe(t *testing.T) {
	filename := sanitizeFilename("Riunione\r\n\"x\"; bad")
	got := markdownContentDisposition(filename)
	if strings.ContainsAny(got, "\r\n") || strings.Contains(got, `"x"`) {
		t.Fatalf("header contiene input non sanificato: %q", got)
	}
	if !strings.Contains(got, "filename*=") {
		t.Fatalf("filename* mancante: %q", got)
	}
}
