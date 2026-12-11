package middleware

import (
	"compress/gzip"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// gzipMinBytes è la soglia sotto la quale la risposta viaggia in chiaro:
// comprimere un JSON di 40 byte o un redirect aggiunge header e CPU senza
// ridurre i byte utili. Sopra la soglia si comprime come prima.
const gzipMinBytes = 1 << 10

// gzipWriterPool riusa i *gzip.Writer tra una richiesta e l'altra: allocare
// un nuovo writer (e i relativi buffer interni, ~32-64KB) ad ogni risposta
// sarebbe pressione GC inutile su un server che comprime ogni singola
// risposta JSON/HTML/Markdown. Reset(w) sull'istanza presa dal pool sposta
// solo il destinatario dei byte, senza ri-allocare nulla.
var gzipWriterPool = sync.Pool{
	New: func() any {
		gw, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return gw
	},
}

// gzipResponseWriter trattiene i primi gzipMinBytes byte prima di decidere:
// se la risposta finisce prima, la scrive in chiaro (Content-Length e header
// originali intatti); altrimenti attiva gzip e svuota il buffer compresso.
// Un Flush esplicito dell'handler forza subito gzip: lo streaming non può
// aspettare la soglia.
type gzipResponseWriter struct {
	http.ResponseWriter
	gz *gzip.Writer

	status        int  // status passato a WriteHeader, 0 se non ancora chiamato
	headerWritten bool // header fisici già inviati al client
	gzipStarted   bool
	buf           []byte
}

func (g *gzipResponseWriter) WriteHeader(status int) {
	if g.status != 0 {
		return // come net/http: le chiamate successive sono ignorate
	}
	g.status = status
}

func (g *gzipResponseWriter) Write(b []byte) (int, error) {
	if g.status == 0 {
		g.status = http.StatusOK
	}
	if !g.gzipStarted {
		if len(g.buf)+len(b) < gzipMinBytes {
			g.buf = append(g.buf, b...)
			return len(b), nil
		}
		g.startGzip()
	}
	return g.gz.Write(b)
}

// startGzip invia gli header con Content-Encoding e comprime il buffer.
func (g *gzipResponseWriter) startGzip() {
	g.gzipStarted = true
	g.Header().Del("Content-Length")
	g.Header().Set("Content-Encoding", "gzip")
	g.writeHeader()
	if len(g.buf) > 0 {
		_, _ = g.gz.Write(g.buf)
		g.buf = nil
	}
}

func (g *gzipResponseWriter) writeHeader() {
	if g.headerWritten {
		return
	}
	g.headerWritten = true
	status := g.status
	if status == 0 {
		status = http.StatusOK
	}
	g.ResponseWriter.WriteHeader(status)
}

// finish chiude la risposta: se la soglia non è stata superata scrive il
// buffer in chiaro, altrimenti termina lo stream gzip.
func (g *gzipResponseWriter) finish() {
	if g.gzipStarted {
		_ = g.gz.Close()
		return
	}
	if g.status == 0 && len(g.buf) == 0 {
		return // nessuna scrittura: lascia decidere a net/http (200, no body)
	}
	g.writeHeader()
	if len(g.buf) > 0 {
		_, _ = g.ResponseWriter.Write(g.buf)
	}
}

// Unwrap permette a http.ResponseController (e alle API che lo usano) di
// raggiungere il writer HTTP sottostante invece di fermarsi al wrapper.
func (g *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return g.ResponseWriter
}

// Flush forza l'attivazione di gzip: un handler che fa streaming non può
// aspettare la soglia. Poi inoltra il flush al gzip.Writer e al writer HTTP.
func (g *gzipResponseWriter) Flush() {
	if !g.gzipStarted {
		g.startGzip()
	}
	_ = g.gz.Flush()
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// acceptsGzip interpreta Accept-Encoding secondo la semantica q-value:
// gzip esplicito prevale su "*", e q=0 (o un q malformato) disabilita la
// codifica. Il vecchio strings.Contains accettava anche "gzip;q=0" e
// "xgzip", comprimendo una risposta che il client aveva dichiarato di non
// volere.
func acceptsGzip(values []string) bool {
	gzipQ := -1.0
	wildcardQ := -1.0
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			fields := strings.Split(part, ";")
			coding := strings.ToLower(strings.TrimSpace(fields[0]))
			if coding != "gzip" && coding != "*" {
				continue
			}
			q := 1.0
			for _, param := range fields[1:] {
				key, val, ok := strings.Cut(strings.TrimSpace(param), "=")
				if !ok || !strings.EqualFold(strings.TrimSpace(key), "q") {
					continue
				}
				parsed, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
				if err != nil || parsed < 0 || parsed > 1 {
					parsed = 0
				}
				q = parsed
				break
			}
			if coding == "gzip" {
				if q > gzipQ {
					gzipQ = q
				}
			} else if q > wildcardQ {
				wildcardQ = q
			}
		}
	}
	if gzipQ >= 0 {
		return gzipQ > 0
	}
	return wildcardQ > 0
}

// Gzip comprime il corpo delle risposte quando il client dichiara supporto
// per gzip (header Accept-Encoding), senza alcun impatto sui contratti API:
// stessi status code, stesso JSON/HTML/Markdown nel body, semplicemente
// trasferito compresso. Le risposte più corte di gzipMinBytes restano in
// chiaro: comprimerle costerebbe CPU e header in più.
//
// Non comprime se il client non dichiara Accept-Encoding: gzip (es. la
// HEALTHCHECK di Docker via wget senza opzioni), lasciando la risposta
// invariata in quel caso.
func Gzip(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// I blob sono byte opachi: la compressione altererebbe il flusso Range.
		if strings.HasPrefix(r.URL.Path, "/api/v1/blobs/") {
			next.ServeHTTP(w, r)
			return
		}
		// HEAD non ha un body: comprimerlo aggiungerebbe solo header e un
		// flusso gzip vuoto che il server scarterebbe comunque.
		if r.Method == http.MethodHead ||
			!acceptsGzip(r.Header.Values("Accept-Encoding")) {
			next.ServeHTTP(w, r)
			return
		}

		gz := gzipWriterPool.Get().(*gzip.Writer)
		gz.Reset(w)
		grw := &gzipResponseWriter{ResponseWriter: w, gz: gz}
		defer func() {
			grw.finish()
			gzipWriterPool.Put(gz)
		}()

		// Vale anche per le risposte piccole servite in chiaro: un proxy non
		// deve riusare la variante gzip per un client che non la accetta.
		w.Header().Add("Vary", "Accept-Encoding")

		next.ServeHTTP(grw, r)
	})
}
