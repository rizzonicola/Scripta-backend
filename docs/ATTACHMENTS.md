# CONTRATTO API "ALLEGATI" v1 (PDF e immagini) — Scripta

> **Questo file è identico nello zip front-end e nello zip back-end ed è la FONTE DI VERITÀ.**
> Se il codice e questo file divergono, vince questo file. Se l'agente ritiene che il contratto sia
> sbagliato o ambiguo, NON lo corregge da solo: lo scrive in `DECISIONI_E_DEVIAZIONI.md` e implementa
> la lettura più prudente possibile (vedi sezione 9, "Regole di tolleranza").

Versione contratto: `attachments-v1`. Il protocollo di sync resta `caps.proto = 2` (nessun bump):
l'estensione è **additiva** e annunciata con la capability booleana `caps.attachments`.

---

## 1. Principio: due piani separati

| Piano | Cosa trasporta | Come | Dimensione tipica |
|---|---|---|---|
| **Controllo** (metadati) | nome, cartella, tipo, hash, dimensione, preferito/fissato, date, tombstone | si aggiunge all'esistente `POST /api/v1/sync` come array `attachments` (LWW, cursore server, tombstone: identico a note/cartelle) | < 1 KB per allegato |
| **Dati** (contenuto) | i byte del PDF/immagine | rotte dedicate `/api/v1/blobs/*`: upload a blocchi riprendibile, download con `Range` | fino a `max_file_bytes` |

**Regola d'oro:** i byte di un file NON viaggiano MAI dentro `/api/v1/sync` (niente base64 nel JSON).
Il body di sync resta piccolo, il limite `SYNC_MAX_BODY_BYTES` e la RAM del server non sono toccati.

**Ordine corretto per un nuovo allegato (lato client):**
1. importa il file nello store locale e calcola SHA-256 → riga locale con `upload_state=1` (da caricare);
2. carica il blob (piano dati) → `upload_state=0`;
3. SOLO ORA la riga entra nel push di sync (piano controllo).
Il server rifiuta (422 `blob_missing`) una riga attiva il cui blob non esiste: è una rete di sicurezza, non il flusso normale.

---

## 2. Capability e configurazione

### 2.1 `caps.attachments`
Le risposte `200` di `POST /api/v1/sync` e di `GET /healthz` contengono:
```json
"caps": { "proto": 2, "attachments": true }
```
- La chiave `attachments` è presente (e `true`) **solo** se la funzione è attiva sul server (vedi back-end §Config).
- Se la funzione è disattivata la chiave è **assente** (quindi `caps` resta `{"proto":2}` byte-per-byte: i golden test esistenti non cambiano).
- Il client tratta "chiave assente" come `false` (regola Y-14 già in uso: `ServerCaps.has('attachments')`).

### 2.2 `GET /api/v1/blobs/config` (JWT)
`200`:
```json
{
  "enabled": true,
  "max_file_bytes": 104857600,
  "chunk_bytes": 4194304,
  "min_chunk_bytes": 262144,
  "max_chunk_bytes": 16777216,
  "allowed_mime": ["application/pdf","image/jpeg","image/png","image/webp","image/gif"],
  "upload_ttl_seconds": 86400
}
```
Funzione disattivata: `404 {"error":"...","code":"attachments_disabled"}` (vale per **tutte** le rotte `/api/v1/blobs/*`).

---

## 3. Piano di controllo: estensione di `POST /api/v1/sync`

### 3.1 Opt-in
- **Richiesta:** il campo `"attachments"` (array, anche vuoto `[]`) è l'opt-in. Un client che NON lo invia non vede mai nulla di nuovo.
- **Risposta:** il campo `"attachments"` è presente **se e solo se** la richiesta conteneva la chiave `attachments` (non `null`) **e** la funzione è attiva. Altrimenti è assente (non `[]`).
- Un server vecchio ignora la chiave sconosciuta (il decoder non usa `DisallowUnknownFields`): nessuna rottura.

### 3.2 `AttachmentDTO`
```json
{
  "id": "a-uuid",
  "name": "Contratto.pdf",
  "folder_id": "f-1",
  "kind": "pdf",
  "mime": "application/pdf",
  "size_bytes": 2345678,
  "sha256": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
  "is_favorite": false,
  "is_pinned": false,
  "created_at": 1756800000000,
  "updated_at": 1756900000000,
  "deleted_at": null
}
```
| Campo | Regola |
|---|---|
| `id` | come note/cartelle: ≤ 64 byte, niente caratteri di controllo |
| `name` | il server fa `TrimSpace`, rimuove caratteri di controllo, tronca a 255 **caratteri** (rune); vuoto → `"Senza nome"`. Per i tombstone il server salva `""` |
| `folder_id` | `null` = radice; altrimenti cartella **dello stesso utente** (trigger di ownership, come le note) |
| `kind` | `"pdf"` oppure `"image"` |
| `mime` | `pdf` ⇒ `application/pdf`; `image` ⇒ uno fra `image/jpeg`,`image/png`,`image/webp`,`image/gif`. **Deve coincidere** col MIME rilevato dal server sul blob (§4.6) |
| `size_bytes` | intero `1 ≤ n ≤ max_file_bytes`; **deve coincidere** con la dimensione del blob |
| `sha256` | 64 caratteri esadecimali **minuscoli** |
| `is_favorite`,`is_pinned` | booleani, LWW insieme al resto della riga |
| `created_at`,`updated_at`,`deleted_at` | unix **millisecondi**; stesse regole di clamp/normalizzazione delle note (`created_at` obbligatorio > 0, `created_at ≤ updated_at`, futuro > +5 min riportato all'ora server) |

### 3.3 Semantica server (dentro la stessa transazione di sync)
1. **Push** – upsert condizionale LWW per riga (`excluded.updated_at >= attachments.updated_at`), come `NotesRepo.UpsertLWW`. Se il client perde il LWW, la versione vincente viene ri-consegnata nella pull (`TouchSynced`).
2. **Controllo blob** – per le righe **attive** il server verifica che esista `(user_id, sha256)` nella tabella `blobs` con `size_bytes` e `mime` coerenti; altrimenti rifiuta la riga con motivo `blob_missing` (o `invalid_mime`/`invalid_size`). Per i **tombstone** non si controlla il blob.
3. **Cascata** – la cancellazione di una cartella mette in tombstone anche gli allegati attivi nel sottoalbero (come per le note: `TombstoneSubtree`).
4. **Rilascio blob** – per ogni `sha256` messo in tombstone nel batch (o dalla cascata), se non resta nessuna riga **attiva** dello stesso utente che lo referenzia, la riga `blobs` viene eliminata **nella stessa transazione** (spazio/quota liberati subito); il file su disco viene rimosso dopo il commit (best-effort; lo spazzino lo recupera comunque).
5. **Pull** – gli allegati con `synced_at ∈ (last_synced_at, server_time]` (tombstone inclusi solo se `since > 0`; con `full_resync` solo attivi). Risposta ordinata per `synced_at ASC, id ASC`.
6. **Quota** – vedi §6.
7. **Limite batch** – gli allegati contano in `maxBatchSize` (100 000 totali con cartelle e note).

### 3.4 Rifiuti (422)
Elementi di `rejected[]` con `kind: "attachment"` e `reason` ∈
`invalid_id`, `invalid_folder_id`, `invalid_created_at`, `invalid_updated_at`, `invalid_kind`, `invalid_mime`, `invalid_size`, `invalid_sha256`, `blob_missing`.
Il batch è atomico: un solo rifiuto ⇒ rollback totale (come oggi). Il client ripara (§7.4) e riprova.

---

## 4. Piano dati: rotte `/api/v1/blobs/*`

Tutte richiedono `Authorization: Bearer <JWT>` (stesso middleware `RequireJWT`) e hanno un rate limit **per utente** dedicato (default 20 req/s, burst 200), con le stesse regole di esenzione/toggle globale della sync. Risposte di errore: `{"error":"...","code":"..."}` come il resto dell'API. **Niente gzip** su queste rotte (i byte sono già compressi e `Range` richiede byte identici).

### 4.1 Creare/riprendere una sessione di upload
`POST /api/v1/blobs/upload` — body JSON (≤ 4 KiB):
```json
{ "sha256": "<hex64 minuscolo>", "size": 2345678, "mime": "application/pdf" }
```
`mime` è solo un suggerimento (può mancare); il MIME vero è rilevato dal server sui byte.

| Esito | Quando | Body |
|---|---|---|
| `200` | il blob `(utente, sha256)` esiste già (dedupe **solo dentro lo stesso utente**) | `{"status":"exists","sha256":"…","size":N,"mime":"…"}` |
| `200` | esiste già una sessione aperta con stesso `(utente, sha256, size)` | `{"status":"resumed","upload_id":"…","offset":N,"chunk_bytes":B,"expires_at":<unix secondi>}` |
| `201` | nuova sessione | `{"status":"created","upload_id":"…","offset":0,"chunk_bytes":B,"expires_at":<unix secondi>}` |
| `400` | JSON/sha/size non validi | code `invalid_request` |
| `404` | funzione disattivata | code `attachments_disabled` |
| `409` | quota esaurita | code `quota_exceeded` |
| `413` | `size > max_file_bytes` | code `file_too_large` |
| `415` | `mime` suggerito non ammesso | code `unsupported_media_type` |
| `429` | troppe sessioni aperte (max 8 per utente) oppure rate limit | code `too_many_uploads` / `rate_limited` (+ `Retry-After`) |
| `422` | blob esistente ma `size` dichiarata diversa da quella registrata (`mime` è solo un hint: se sbagliato, `exists` riporta il MIME vero) | code `invalid_size` |

Se la riga blob esiste ma il file su disco manca, ha dimensione incoerente o il suo SHA-256 non coincide (corruzione anche a parità di dimensione),
il server **non** risponde `exists`: apre una sessione normale di re-upload
(guarigione), senza contare la quota due volte.

`upload_id`: 32 caratteri esadecimali casuali (128 bit, `crypto/rand`).

### 4.2 Offset corrente
`HEAD /api/v1/blobs/upload?id=<upload_id>` → `200` con header
`Upload-Offset: <n>` e `Upload-Length: <size>`; `Cache-Control: no-store`.
`404 upload_not_found` se sconosciuta, scaduta o di un altro utente (stesso messaggio: nessun oracolo di esistenza).

### 4.3 Inviare un blocco
`PATCH /api/v1/blobs/upload?id=<upload_id>`
Header obbligatori: `Upload-Offset: <n>`, `Content-Type: application/offset+octet-stream` (parametri e maiuscole nel media type sono tollerati), `Content-Length` (obbligatorio; `411 length_required` se manca, es. chunked; `Content-Length: 0` esplicito → `400 invalid_request`). Body: da `1` a `max_chunk_bytes` byte. Se la lettura si interrompe a metà ma i byte ricevuti sono stati salvati, la risposta è `409 offset_mismatch` con header `Upload-Offset` aggiornato: il client riallinea e continua, l'upload non è perso.

| Esito | Quando |
|---|---|
| `204` + `Upload-Offset: <nuovo>` | blocco accodato, upload non completo |
| `200` `{"status":"complete","sha256":"…","size":N,"mime":"…"}` | l'ultimo blocco ha completato `size`; hash e tipo verificati; blob pubblicato |
| `409 offset_mismatch` + header `Upload-Offset: <offset reale>` | l'offset inviato ≠ offset del server (il client riallinea e riparte da lì) |
| `404 upload_not_found` | sessione sconosciuta/scaduta |
| `413 chunk_too_large` | blocco > `max_chunk_bytes` |
| `413 chunk_overflow` | `offset + len > size` dichiarata |
| `422 checksum_mismatch` | a upload completo l'SHA-256 non coincide: sessione e file parziale **eliminati** |
| `415 unsupported_media_type` | a upload completo i byte non sono PDF/JPEG/PNG/WebP/GIF validi (firma): sessione eliminata |
| `409 quota_exceeded` | ricontrollo quota al completamento |
| `507 insufficient_storage` | disco pieno (ENOSPC) |
| `400 invalid_request` | header mancanti/malformati |

Il server **non assembla mai** a fine upload: appende ogni blocco al file parziale (`<BLOB_DIR>/.uploads/<id>.part`), quindi la finalizzazione è O(verifica hash + rename). Questo evita il classico timeout di 100 s dei proxy (es. Cloudflare 524) sull'ultimo passo.
L'offset reale è **sempre** la dimensione del file parziale su disco (fonte di verità; sopravvive ai riavvii).

### 4.4 Annullare
`DELETE /api/v1/blobs/upload?id=<upload_id>` → `204` (idempotente: anche se la sessione non esiste).

### 4.5 Scaricare
`GET|HEAD /api/v1/blobs/download?sha256=<hex64>`
- `200` oppure `206` (supporto completo `Range`/`If-Range` via `http.ServeContent`);
- header: `Content-Type: <mime rilevato>`, `Content-Length`, `Accept-Ranges: bytes`, `ETag: "<sha256>"`, `Content-Disposition: attachment; filename*=UTF-8''<nome ripulito>` (se noto dalla riga allegato, altrimenti `blob`), `Content-Security-Policy: default-src 'none'; sandbox`, `X-Content-Type-Options: nosniff` (già globale);
- `404 blob_not_found` se non esiste **per quell'utente** (anche se esiste per un altro);
- `500` generico se il file su disco è incoerente con la dimensione registrata (byte corrotti non vengono mai serviti con ETag SHA); il re-upload via §4.1 guarisce il blob;
- `400 invalid_request` se `sha256` non è esadecimale di 64 caratteri (nessun percorso viene mai costruito con input non validato).

### 4.6 Rilevamento del tipo (server, sui byte; il Content-Type del client non è mai creduto)
| MIME | Firma |
|---|---|
| `application/pdf` | `%PDF-` entro i primi 1024 byte |
| `image/jpeg` | `FF D8 FF` |
| `image/png` | `89 50 4E 47 0D 0A 1A 0A` |
| `image/gif` | `GIF87a` o `GIF89a` |
| `image/webp` | `RIFF` (byte 0-3) + `WEBP` (byte 8-11) |
Qualsiasi altro contenuto ⇒ `415`. **SVG, HEIC/HEIF, AVIF, TIFF, BMP NON sono ammessi in v1.**

---

## 5. Archiviazione server (riassunto normativo)
- File su disco, **non** in SQLite (SQLite stessa documenta che oltre ~100 KB i file esterni sono più veloci; inoltre il WAL e la replica Turso non devono gonfiarsi).
- Percorso finale: `<BLOB_DIR>/<user_id>/<sha[0:2]>/<sha256>` — nome interamente derivato da valori validati (`user_id` ∈ `[A-Za-z0-9_-]{1,64}`, sha esadecimale di 64). Permessi directory `0750`, file `0640`.
- Namespace **per utente**: niente dedupe fra utenti (un "esiste già?" fra utenti sarebbe un oracolo di esistenza dei file altrui).
- Tabelle: `attachments` (metadati), `blobs` (indice dei blob completati), `blob_uploads` (sessioni). Schema completo nel prompt back-end.
- Modalità replica Turso (`TURSO_SYNC_URL` valorizzato): funzione **disattivata** (i file non verrebbero replicati) — `caps.attachments` assente, log esplicativo all'avvio.

## 6. Quota
`storageUsageSQL` (unica formula, già usata da `Usage` e dalla dashboard admin) viene estesa con:
- `SUM(size_bytes + 256)` su `blobs` dell'utente (blob **completati**, referenziati o no);
- `SUM(256 + LENGTH(name))` su `attachments` dell'utente (righe, tombstone inclusi, come per le note).
In più, alla creazione di una sessione: `usage + Σ(size delle sessioni aperte dell'utente) + size_nuova > quota` ⇒ `409 quota_exceeded` (le sessioni aperte riservano spazio, così non si aggira la quota con upload parziali). `quota = 0` ⇒ illimitata.
I blob **non referenziati** vengono eliminati dopo 24 h dal loro completamento (periodo di grazia: un client offline può caricare il blob e inviare la riga ore dopo).

---

## 7. Comportamento del client (normativo)

### 7.1 Stati locali (colonna `upload_state` della tabella locale `attachments`)
`0` = nessun upload necessario (il blob è sul server) · `1` = da caricare · `2` = rifiutato in modo permanente (es. 413/415/422): l'utente può ritentare o rimuovere.
Lo stato "scaricato / non scaricato" **non** è una colonna: è l'esistenza del file nello store locale (`<ApplicationSupport>/attachments/<sha[0:2]>/<sha256>`), verificato alla scrittura (hash) e mai ricalcolato a ogni apertura.

### 7.2 Selezione delle righe per il push di sync
Una riga entra nel push solo se `dirty = 1` **e** (`deleted_at IS NOT NULL` **oppure** `upload_state = 0`). Le righe con `upload_state ∈ {1,2}` e attive restano `dirty=1` ma non vengono inviate.
Il client invia **sempre** la chiave `attachments` (anche `[]`) come opt-in; invia righe vere solo se la capability `attachments` è nota dal server (altrimenti attende e ripianifica un giro di sync appena la capability è nota).

### 7.3 Upload (algoritmo)
1. `POST /api/v1/blobs/upload`. `exists` ⇒ salta all'esito. `created`/`resumed` ⇒ continua dall'`offset` ricevuto.
2. Ripeti: leggi dal file locale `[offset, offset+chunk)`, `PATCH` con `Upload-Offset: offset`. `204` ⇒ `offset = Upload-Offset` della risposta. `200 complete` ⇒ fine.
3. `409 offset_mismatch` ⇒ `offset = header Upload-Offset` (massimo 3 riallineamenti consecutivi, poi errore transitorio).
4. Errore di rete/timeout/5xx/`429`/`503` ⇒ `HEAD` per riallinearsi, attesa con backoff esponenziale (1,5 s → 15 s, rispettando `Retry-After`), massimo 5 tentativi per blocco; poi l'upload resta `1` e viene ripreso al prossimo "pump".
5. `404 upload_not_found` ⇒ ricomincia con un nuovo `POST` (massimo 2 volte).
6. `413`, `415`, `422 checksum_mismatch` ⇒ `upload_state = 2` (permanente). `409 quota_exceeded` ⇒ si imposta lo stato "quota esaurita" già presente in `SyncNotifier` e si mette in pausa.
7. `401` ⇒ rinnovo sessione con il meccanismo esistente (`_authorizedRequest`) e un solo nuovo tentativo.
8. Al completamento: `upload_state = 0`, riga ancora `dirty=1`, si richiede una sync.
Dimensione blocco: `min(chunk_bytes del server, 4 MiB)`. Timeout: nessun byte per 30 s ⇒ errore; blocco intero max 90 s (deve restare ben sotto i 100 s di un proxy Cloudflare).
Un solo upload alla volta; fino a 2 download in parallelo.

### 7.4 Riparazione dei 422
`blob_missing` ⇒ se il file locale esiste: `upload_state=1` (si ricarica); altrimenti riga in errore visibile. `invalid_folder_id` ⇒ la riga passa alla radice. `invalid_id` ⇒ nuovo id (come le note). Dopo la riparazione si riprova (stessa logica a 2 tentativi di `_runSync`).

### 7.5 Download (algoritmo)
`GET /api/v1/blobs/download?sha256=…` verso `<sha>.part`; se `.part` esiste già: `Range: bytes=<lunghezza .part>-` (se il server risponde `200` anziché `206`, si riparte da zero). A fine flusso: la lunghezza deve essere `size_bytes`, poi SHA-256 (in un isolate) deve coincidere ⇒ rename atomico in `<sha>`. Mismatch ⇒ si elimina il `.part`, un solo nuovo tentativo, poi stato errore "corrotto". `404 blob_not_found` ⇒ stato "mancante sul server".
Auto-download (impostazione utente): `never` | `small` (default: file ≤ 5 MiB) | `always`. L'apertura manuale scarica sempre.

### 7.6 Sicurezza lato client
- Il nome del file dell'utente NON è mai usato per costruire percorsi: lo store usa solo `sha256` esadecimale validato.
- Dopo il download, i byte non vengono mai eseguiti né aperti con app esterne senza azione esplicita dell'utente.
- Cambio account ⇒ si cancellano righe locali **e** cartella `attachments/` (privacy); logout semplice ⇒ si conservano.

---

## 8. Variabili d'ambiente server (nuove)
| Variabile | Default | Significato |
|---|---|---|
| `ATTACHMENTS_ENABLED` | `true` | `false`/`0` disattiva la funzione |
| `BLOB_DIR` | `<cartella di DB_PATH>/blobs` (Docker: `/data/blobs`) | radice dei file |
| `ATTACHMENT_MAX_BYTES` | `104857600` (100 MiB) | massimo per file; tetto assoluto accettato `2147483648` |
| `ATTACHMENT_CHUNK_BYTES` | `4194304` (4 MiB) | blocco consigliato (`min 262144`, `max_chunk_bytes = 16 MiB`) |

Se `BLOB_DIR` non è creabile/scrivibile all'avvio: **avviso nel log e funzione disattivata**; il resto del server parte normalmente.

## 9. Regole di tolleranza (compatibilità)
- Campi sconosciuti nei JSON si ignorano (entrambi i lati).
- Vecchia app + nuovo server ⇒ nessuna differenza osservabile.
- Nuova app + vecchio server ⇒ nessun errore: funzione allegati "non disponibile finché il server non è aggiornato"; gli allegati creati restano locali (`upload_state=1`).
- Gli ID di allegati possono comparire nel blob opaco `ordering` solo se il client lo decide; **in v1 il client NON ve li inserisce** (l'ordine manuale riguarda solo le note).

---

## Operatività lato server

Questa sezione integra il contratto con le procedure operative del back-end.

- La manutenzione periodica elimina sessioni scadute e file parziali senza sessione, rimuove i blob non referenziati dopo il periodo di grazia di 24 ore e applica la retention dei tombstone già configurata dal server.
- Il controllo della quota è centralizzato in `storageUsageSQL`: conteggia i blob completati (`size_bytes` più overhead), le righe allegato (nome in byte più overhead, tombstone inclusi) e le altre entità già previste. Le sessioni aperte riservano inoltre i byte dichiarati fino alla scadenza.
- I file vivono nella directory configurata da `BLOB_DIR`. I backup devono preservare insieme il database SQLite/libSQL e la cartella `blobs`, mantenendo la relazione fra i record `blobs` e i file sul disco.
- Il nome originale non viene mai usato come componente di un percorso. I percorsi sono derivati da `user_id`, `upload_id` e SHA-256 validati; ogni lettura DB di blob/sessione è limitata all'utente autenticato.
- Il MIME viene determinato dai byte al completamento dell'upload; il MIME dichiarato dal client è solo un suggerimento. Il server non esegue OCR, anteprime, scansione antivirus o sanitizzazione CDR.
- In modalità replica Turso gli allegati sono disattivati, perché i file locali non partecipano alla replica. La presenza delle tabelle nel database non implica che la funzionalità sia esposta.
- Per il reverse proxy configurare un limite di body almeno pari a 16 MiB per i PATCH e timeout compatibili con le richieste di blocco. La dimensione consigliata è 4 MiB; non viene effettuata una ricomposizione finale O(dimensione) del file.

Per una copia coerente in modalità locale, fermare il servizio e copiare insieme il database e la cartella `blobs` (inclusa `.uploads` se si desidera preservare anche gli upload in corso). Prima di affidare un backup alla produzione, verificarne il ripristino su una copia isolata.
