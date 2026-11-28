package middleware

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
)

func TestRequestIDIsServerGeneratedAndCorrelatable(t *testing.T) {
	var contextID string
	h := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contextID = RequestIDFromContext(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Request-ID", "client-controlled\r\ninjected")
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)

	id := res.Header().Get("X-Request-ID")
	if id == "" || id != contextID || !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`).MatchString(id) {
		t.Fatalf("request ID non valido o non correlato: header=%q context=%q", id, contextID)
	}
	if id == req.Header.Get("X-Request-ID") {
		t.Fatal("l'header client non deve essere considerato trusted")
	}
}
