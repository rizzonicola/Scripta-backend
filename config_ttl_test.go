package main

// Y-13-A (lato server): JWT_TTL configurabile e passata al container.

import (
	"os"
	"strings"
	"testing"
	"time"
)

func validEnv(t *testing.T) {
	t.Helper()
	// Isola il test da qualunque variabile di configurazione presente
	// nell'ambiente del runner: loadConfig è fail-closed sui valori
	// invalidi, quindi un env sporco renderebbe i test non deterministici.
	for _, key := range []string{
		"HOST", "PORT", "DB_PATH", "BLOB_DIR", "TRUSTED_PROXIES",
		"TRUSTED_CLIENT_IP_HEADER", "JWT_TTL", "REFRESH_TOKEN_TTL",
		"ADMIN_SESSION_TTL", "TURSO_SYNC_URL", "TURSO_AUTH_TOKEN",
		"TURSO_SYNC_INTERVAL", "SYNC_MAX_BODY_BYTES",
		"SYNC_MEMORY_BUDGET_BYTES", "ACCOUNT_CACHE_TTL",
		"ATTACHMENTS_ENABLED", "ATTACHMENT_MAX_BYTES",
		"ATTACHMENT_CHUNK_BYTES",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("JWT_SECRET", testSecret)
	t.Setenv("ADMIN_USER", "root")
	t.Setenv("ADMIN_PASS", "a-very-long-admin-pass")
}

func TestJWTTTLFromEnvironment(t *testing.T) {
	cases := []struct {
		name    string
		env     string
		want    time.Duration
		wantErr bool
	}{
		{"assente = default 1h", "", 1 * time.Hour, false},
		{"720h", "720h", 720 * time.Hour, false},
		{"12h", "12h", 12 * time.Hour, false},
		// Fail-closed: un valore presente ma invalido blocca l'avvio,
		// non ricade in silenzio sul default.
		{"non valido = errore", "tanto", 0, true},
		{"negativo = errore", "-5h", 0, true},
		{"zero = errore", "0s", 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			validEnv(t)
			t.Setenv("JWT_TTL", c.env)
			cfg, err := loadConfig()
			if c.wantErr {
				if err == nil {
					t.Fatalf("loadConfig con JWT_TTL=%q accettata, atteso errore", c.env)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadConfig: %v", err)
			}
			if cfg.JWTTTL != c.want {
				t.Fatalf("JWTTTL = %s, atteso %s", cfg.JWTTTL, c.want)
			}
		})
	}
}

func TestRefreshTTLFromEnvironment(t *testing.T) {
	cases := []struct {
		name    string
		env     string
		want    time.Duration
		wantErr bool
	}{
		{"assente = default 90g", "", 90 * 24 * time.Hour, false},
		{"2160h", "2160h", 2160 * time.Hour, false},
		{"8760h = tetto 1 anno", "8760h", 8760 * time.Hour, false},
		{"oltre il tetto = errore", "8761h", 0, true},
		{"non valido = errore", "tanto", 0, true},
		{"negativo = errore", "-5h", 0, true},
		{"zero = errore", "0s", 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			validEnv(t)
			t.Setenv("REFRESH_TOKEN_TTL", c.env)
			cfg, err := loadConfig()
			if c.wantErr {
				if err == nil {
					t.Fatalf("loadConfig con REFRESH_TOKEN_TTL=%q accettata, atteso errore", c.env)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadConfig: %v", err)
			}
			if cfg.RefreshTTL != c.want {
				t.Fatalf("RefreshTTL = %s, atteso %s", cfg.RefreshTTL, c.want)
			}
		})
	}
}

// docker-compose.yml deve inoltrare JWT_TTL al container (con default vuoto),
// altrimenti chi usa compose non può cambiarla.
func TestComposePassesJWTTTL(t *testing.T) {
	raw, err := os.ReadFile("docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `JWT_TTL: "${JWT_TTL:-}"`) {
		t.Fatal("docker-compose.yml non inoltra JWT_TTL al container")
	}
	if !strings.Contains(string(raw), `REFRESH_TOKEN_TTL: "${REFRESH_TOKEN_TTL:-}"`) {
		t.Fatal("docker-compose.yml non inoltra REFRESH_TOKEN_TTL al container")
	}
	if !strings.Contains(string(raw), `HOST: "0.0.0.0"`) {
		t.Fatal("docker-compose.yml non forza HOST=0.0.0.0 nel container")
	}
	env, err := os.ReadFile(".env.example")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(env), "JWT_TTL") {
		t.Fatal(".env.example non documenta JWT_TTL")
	}
	if !strings.Contains(string(env), "REFRESH_TOKEN_TTL") {
		t.Fatal(".env.example non documenta REFRESH_TOKEN_TTL")
	}
}
