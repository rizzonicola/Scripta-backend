package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// La chiave di rate limit aggrega IPv6 al /64: ruotare indirizzo dentro lo
// stesso /64 non crea bucket nuovi. IPv4 invariato.
func TestRateLimitKeyAggregatesIPv6Slash64(t *testing.T) {
	res, err := NewClientIPResolver(nil, "none")
	if err != nil {
		t.Fatal(err)
	}
	key := func(remote string) string {
		r := httptest.NewRequest("POST", "/api/v1/auth/login", nil)
		r.RemoteAddr = remote
		return res.RateLimitKey(r)
	}
	a := key("[2001:db8:1:2::1]:1234")
	b := key("[2001:db8:1:2:ffff:ffff:ffff:ffff]:1234")
	if a != b {
		t.Fatalf("stesso /64, chiavi diverse: %q %q", a, b)
	}
	if c := key("[2001:db8:1:3::1]:1234"); c == a {
		t.Fatalf("/64 diverso, stessa chiave: %q", c)
	}
	if got := key("192.0.2.10:1234"); got != "192.0.2.10" {
		t.Fatalf("IPv4 alterato: %q", got)
	}
	// ClientIP resta l'indirizzo esatto (solo la chiave aggrega).
	r := httptest.NewRequest("POST", "/", nil)
	r.RemoteAddr = "[2001:db8:1:2::99]:1234"
	if got := res.ClientIP(r); got != "2001:db8:1:2::99" {
		t.Fatalf("ClientIP aggregato per errore: %q", got)
	}
}

// Matrice CSRF: Sec-Fetch-Site primario; Origin http solo loopback.
func TestRequireSameOriginMatrix(t *testing.T) {
	handler := RequireSameOrigin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for _, tc := range []struct {
		name    string
		host    string
		headers map[string]string
		want    int
	}{
		{"sec-fetch same-origin", "example.com", map[string]string{"Sec-Fetch-Site": "same-origin"}, 200},
		{"sec-fetch cross-site vince su origin ok", "example.com", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://example.com"}, 403},
		{"sec-fetch same-site rifiutato", "example.com", map[string]string{"Sec-Fetch-Site": "same-site"}, 403},
		{"origin https stesso host", "example.com", map[string]string{"Origin": "https://example.com"}, 200},
		{"origin http host pubblico rifiutato", "example.com", map[string]string{"Origin": "http://example.com"}, 403},
		{"origin http localhost ok", "localhost:8080", map[string]string{"Origin": "http://localhost:8080"}, 200},
		{"origin http 127.0.0.1 ok", "127.0.0.1:8080", map[string]string{"Origin": "http://127.0.0.1:8080"}, 200},
		{"origin http ::1 ok", "[::1]:8080", map[string]string{"Origin": "http://[::1]:8080"}, 200},
		{"origin http loopback ma host diverso", "example.com", map[string]string{"Origin": "http://localhost"}, 403},
		{"origin https host diverso", "example.com", map[string]string{"Origin": "https://evil.example"}, 403},
		{"origin null rifiutato", "example.com", map[string]string{"Origin": "null"}, 403},
		{"nessun header rifiutato", "example.com", nil, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/admin/users/create", nil)
			r.Host = tc.host
			for k, v := range tc.headers {
				r.Header.Set(k, v)
			}
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, r)
			if rr.Code != tc.want {
				t.Fatalf("status=%d atteso %d", rr.Code, tc.want)
			}
		})
	}
	// GET non è soggetta al controllo.
	r := httptest.NewRequest("GET", "/admin", nil)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, r)
	if rr.Code != 200 {
		t.Fatalf("GET bloccata: %d", rr.Code)
	}
}
