-- Schema storico path-based: il test verifica esclusivamente conservazione/quarantena,
-- non introduce una conversione automatica nel modello ID-based.
CREATE TABLE notes (
    id TEXT PRIMARY KEY,
    relative_path TEXT NOT NULL,
    checksum TEXT NOT NULL DEFAULT '',
    is_folder INTEGER NOT NULL DEFAULT 0,
    content TEXT NOT NULL DEFAULT ''
);
