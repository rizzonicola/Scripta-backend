package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// L'esempio di ADMIN_PASS comparso in passato nel README è un valore
// pubblico: deve essere rifiutato, così come le sue varianti ovvie e i
// placeholder con suffisso numerico.
func TestConfigRejectsReadmeExampleAndNumericPlaceholders(t *testing.T) {
	for _, pass := range []string{
		"a-long-unique-admin-password",
		"A-Long-Unique-Admin-Password",
		"long-unique-admin-password",
		"your-admin-password",
		"password1234",
		"changeme1234",
		"admin12345678",
		"password-1234",
		"change-me1234",
	} {
		validEnv(t)
		t.Setenv("ADMIN_PASS", pass)
		if _, err := loadConfig(); err == nil {
			t.Errorf("ADMIN_PASS placeholder %q accettata", pass)
		}
	}
}

func TestConfigRejectsEqualAndLowEntropySecrets(t *testing.T) {
	validEnv(t)
	t.Setenv("ADMIN_PASS", testSecret) // JWT_SECRET == ADMIN_PASS
	if _, err := loadConfig(); err == nil {
		t.Fatal("JWT_SECRET uguale ad ADMIN_PASS accettato")
	}

	validEnv(t)
	t.Setenv("JWT_SECRET", strings.Repeat("a", 40))
	if _, err := loadConfig(); err == nil {
		t.Fatal("JWT_SECRET con un solo carattere ripetuto accettato")
	}

	validEnv(t)
	t.Setenv("JWT_SECRET", strings.Repeat("abcdefg", 6)) // 7 caratteri distinti < 8
	if _, err := loadConfig(); err == nil {
		t.Fatal("JWT_SECRET con 7 caratteri distinti accettato")
	}

	validEnv(t)
	t.Setenv("ADMIN_PASS", strings.Repeat("b", 16))
	if _, err := loadConfig(); err == nil {
		t.Fatal("ADMIN_PASS con un solo carattere ripetuto accettata")
	}

	validEnv(t)
	t.Setenv("ADMIN_PASS", strings.Repeat("abcde", 3)) // 5 caratteri distinti < 6
	if _, err := loadConfig(); err == nil {
		t.Fatal("ADMIN_PASS con 5 caratteri distinti accettata")
	}
}

// Fail-closed: ogni variabile di configurazione presente ma invalida deve
// bloccare l'avvio, mai ricadere in silenzio sul default.
func TestConfigInvalidEnvFailsClosed(t *testing.T) {
	cases := []struct{ key, value string }{
		{"ADMIN_SESSION_TTL", "tanto"},
		{"ADMIN_SESSION_TTL", "-1h"},
		{"ADMIN_SESSION_TTL", "0s"},
		{"ADMIN_SESSION_TTL", "169h"}, // oltre il tetto di 7 giorni
		{"TURSO_SYNC_INTERVAL", "tanto"},
		{"TURSO_SYNC_INTERVAL", "-1m"},
		{"SYNC_MAX_BODY_BYTES", "abc"},
		{"SYNC_MAX_BODY_BYTES", "0"},
		{"SYNC_MAX_BODY_BYTES", "-5"},
		{"SYNC_MEMORY_BUDGET_BYTES", "abc"},
		{"SYNC_MEMORY_BUDGET_BYTES", "0"},
		{"ACCOUNT_CACHE_TTL", "tanto"},
		{"ACCOUNT_CACHE_TTL", "-1s"},
		{"ATTACHMENTS_ENABLED", "forse"},
		{"ATTACHMENT_MAX_BYTES", "abc"},
		{"ATTACHMENT_MAX_BYTES", "0"},
		{"ATTACHMENT_MAX_BYTES", "-1"},
		{"ATTACHMENT_CHUNK_BYTES", "abc"},
		{"ATTACHMENT_CHUNK_BYTES", "0"},
		{"ATTACHMENT_CHUNK_BYTES", "-1"},
	}
	for _, c := range cases {
		t.Run(c.key+"="+c.value, func(t *testing.T) {
			validEnv(t)
			t.Setenv(c.key, c.value)
			if _, err := loadConfig(); err == nil {
				t.Fatalf("%s=%q accettato, atteso errore fail-closed", c.key, c.value)
			}
		})
	}

	// Valori limite validi: tetto sessione admin, zero dove ha senso.
	validEnv(t)
	t.Setenv("ADMIN_SESSION_TTL", "168h")
	t.Setenv("TURSO_SYNC_INTERVAL", "0")
	t.Setenv("ACCOUNT_CACHE_TTL", "0")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("configurazione limite valida rifiutata: %v", err)
	}
	if cfg.AdminSessionTTL != 168*time.Hour || cfg.TursoInterval != 0 || cfg.AccountCacheTTL != 0 {
		t.Fatalf("valori limite inattesi: admin=%s turso=%s cache=%s", cfg.AdminSessionTTL, cfg.TursoInterval, cfg.AccountCacheTTL)
	}
}

func TestConfigHostDefaultAndValidation(t *testing.T) {
	validEnv(t)
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig default: %v", err)
	}
	if cfg.Host != "127.0.0.1" {
		t.Fatalf("HOST default = %q, atteso 127.0.0.1 (solo loopback per il binario nudo)", cfg.Host)
	}

	for _, host := range []string{"0.0.0.0", "::1", "localhost", "my-host.example", "192.168.1.10"} {
		validEnv(t)
		t.Setenv("HOST", host)
		cfg, err := loadConfig()
		if err != nil {
			t.Errorf("HOST=%q valido rifiutato: %v", host, err)
		} else if cfg.Host != host {
			t.Errorf("HOST=%q letto come %q", host, cfg.Host)
		}
	}

	for _, host := range []string{"127.0.0.1:8080", "[::1]", "[::1]:8080", "bad host", "-bad", "a..b", "*", "host/path"} {
		validEnv(t)
		t.Setenv("HOST", host)
		if _, err := loadConfig(); err == nil {
			t.Errorf("HOST=%q invalido accettato", host)
		}
	}
}

func TestTrustedProxiesWildcardDetection(t *testing.T) {
	for _, proxies := range [][]string{
		{"0.0.0.0/0"}, {"::/0"}, {"127.0.0.1", "0.0.0.0/0"},
	} {
		if !trustedProxiesWildcard(proxies) {
			t.Errorf("wildcard non rilevato in %v", proxies)
		}
	}
	for _, proxies := range [][]string{
		nil, {"127.0.0.1"}, {"10.0.0.0/8"}, {"0.0.0.0"},
	} {
		if trustedProxiesWildcard(proxies) {
			t.Errorf("falso positivo wildcard per %v", proxies)
		}
	}
}

func TestRoutingMethodNotAllowedAndNotFoundJSON(t *testing.T) {
	e := newEnv(t)
	tok := e.login("mario")

	// 405 con Allow dove il controllo metodo è in main.go.
	code, _, h := e.do(http.MethodPut, "/admin/login", "", nil, nil)
	if code != http.StatusMethodNotAllowed || h.Get("Allow") != "GET, HEAD, POST" {
		t.Errorf("PUT /admin/login = %d Allow=%q, atteso 405 GET, HEAD, POST", code, h.Get("Allow"))
	}
	code, _, h = e.do(http.MethodDelete, "/api/v1/user/settings", tok, nil, nil)
	if code != http.StatusMethodNotAllowed || h.Get("Allow") != "GET, HEAD, PUT" {
		t.Errorf("DELETE settings = %d Allow=%q, atteso 405 GET, HEAD, PUT", code, h.Get("Allow"))
	}

	// Health/readiness: solo GET/HEAD.
	for _, path := range []string{"/healthz", "/health", "/readyz"} {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			code, body, h := e.do(method, path, "", nil, nil)
			if code != http.StatusMethodNotAllowed || h.Get("Allow") != "GET, HEAD" {
				t.Errorf("%s %s = %d Allow=%q, atteso 405 GET, HEAD", method, path, code, h.Get("Allow"))
			}
			if ct := h.Get("Content-Type"); ct != jsonUTF8 {
				t.Errorf("%s %s Content-Type=%q body=%s, atteso JSON", method, path, ct, body)
			}
		}
		if code, _, _ := e.do(http.MethodHead, path, "", nil, nil); code != http.StatusOK {
			t.Errorf("HEAD %s = %d, atteso 200", path, code)
		}
		if code, _, _ := e.do(http.MethodGet, path, "", nil, nil); code != http.StatusOK {
			t.Errorf("GET %s = %d, atteso 200", path, code)
		}
	}

	// Catch-all 404 JSON con codice stabile.
	for _, path := range []string{"/nope", "/api/v1/nope", "/admin/nope"} {
		code, body, h := e.do(http.MethodGet, path, "", nil, nil)
		if code != http.StatusNotFound {
			t.Errorf("GET %s = %d, atteso 404: %s", path, code, body)
			continue
		}
		if ct := h.Get("Content-Type"); ct != jsonUTF8 {
			t.Errorf("GET %s Content-Type=%q, atteso JSON", path, ct)
		}
		var decoded map[string]any
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Errorf("GET %s body non JSON: %v (%s)", path, err, body)
			continue
		}
		if decoded["error"] != "not found" || decoded["code"] != "not_found" {
			t.Errorf("GET %s body = %s, atteso error=not found code=not_found", path, body)
		}
	}
}
