package httpx

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Un payload non serializzabile diventa 500 pulito, non 200 troncato.
func TestWriteJSONEncodeErrorIsClean500(t *testing.T) {
	rr := httptest.NewRecorder()
	WriteJSON(rr, http.StatusOK, map[string]any{"ch": make(chan int)})
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), `"error"`) {
		t.Fatalf("body 500 inatteso: %s", rr.Body.String())
	}
}

// Oltre il tetto del buffer si ricade sullo streaming con lo stesso body.
func TestWriteJSONLargePayloadStreams(t *testing.T) {
	rr := httptest.NewRecorder()
	WriteJSON(rr, http.StatusOK, map[string]string{"data": strings.Repeat("x", 2<<20)})
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	if rr.Body.Len() < 2<<20 {
		t.Fatalf("body troncato: %d byte", rr.Body.Len())
	}
}
