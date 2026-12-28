# --- Stage 1: build ---
# NB: go-libsql è un binding CGO che linka una libreria nativa Rust
# precompilata per linux/amd64 e linux/arm64 (github.com/tursodatabase/go-libsql/lib).
# Quella libreria è compilata contro glibc: build e runtime DEVONO essere
# glibc-based (Debian/Ubuntu). Alpine (musl) causa un mismatch del linker
# dinamico e il binario non parte ("invalid ELF header" / crash al primo
# uso del DB). Per questo la migrazione sposta anche l'immagine base.
# Go 1.26.12: include le correzioni stdlib segnalate da govulncheck
# (GO-2026-6859, GO-2026-7037, GO-2026-7039, GO-2026-7052) e linka
# l'archivio precompilato di go-libsql.
# Il tag è fissato alla patch verificata per rendere la build riproducibile.
# Digest multi-arch (OCI index) fissato: il tag da solo può essere ripuntato.
FROM golang:1.26.12-bookworm@sha256:3b99e9aac875be108f84977411858dff8155b1ee26f154a4c025139f7b3353ff AS builder

WORKDIR /src

# gcc/libc6-dev: necessari per compilare la parte CGO del driver libSQL.
RUN apt-get update -qq && apt-get install -y --no-install-recommends \
    gcc \
    libc6-dev \
    ca-certificates \
    && rm -rf /var/lib/apt/lists/*

COPY go.mod go.sum ./
RUN go mod download

COPY . .

# CGO abilitato: go-libsql (github.com/tursodatabase/go-libsql) richiede CGO
# per collegarsi alla libreria nativa libSQL. GOOS/GOARCH sono impliciti
# (build nativa nel container); per cross-compilare verso un'altra arch è
# necessario anche il toolchain gcc corrispondente (es. gcc-aarch64-linux-gnu).
ENV CGO_ENABLED=1
RUN go build -ldflags="-s -w" -o /out/notes-server .

# --- Stage 2: runtime ---
# debian-slim (glibc) invece di alpine: vedi nota sopra sul binding nativo.
FROM debian:bookworm-slim@sha256:99c0b25c46d0214d5a2091092e7908907dcaecd6a962cde0ac700acee222b6f3

RUN apt-get update -qq && apt-get install -y --no-install-recommends \
    ca-certificates \
    tzdata \
    wget \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd -r app && useradd -r -g app app

WORKDIR /app
COPY --from=builder /out/notes-server /app/notes-server

# Directory dati persistente: database SQLite e contenuti binari degli allegati.
RUN mkdir -p /data /data/blobs && chown -R app:app /data /app

USER app

ENV DB_PATH=/data/app.db
ENV BLOB_DIR=/data/blobs
# Il binario nudo ascolta solo su 127.0.0.1 (default HOST); nel container
# deve ascoltare su tutte le interfacce, altrimenti il port publishing di
# Docker/Compose non lo raggiunge. L'esposizione resta controllata dal
# binding pubblicato (compose: solo 127.0.0.1 dell'host).
ENV HOST=0.0.0.0
ENV PORT=8080
# JWT_SECRET, ADMIN_USER e ADMIN_PASS NON hanno default: vanno passati a
# runtime (docker run -e / compose / secret), altrimenti il server si rifiuta
# di partire. Dietro un reverse proxy impostare anche TRUSTED_PROXIES (IP/CIDR
# del proxy) per far leggere l'IP reale del client al rate limiter.
# Opzionali, per abilitare la modalità embedded replica verso Turso/libSQL
# server: se TURSO_SYNC_URL è vuoto il server resta in modalità file locale.
ENV TURSO_SYNC_URL=""
ENV TURSO_AUTH_TOKEN=""
ENV TURSO_SYNC_INTERVAL=""

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=3s --start-period=120s --retries=3 \
  CMD wget -qO- "http://127.0.0.1:${PORT:-8080}/readyz" || exit 1

ENTRYPOINT ["/app/notes-server"]
