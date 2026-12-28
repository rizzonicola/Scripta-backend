package main

import (
	"path/filepath"
	"testing"
)

func TestAttachmentConfigDefaultsAndEnvironment(t *testing.T) {
	validEnv(t)
	for _, key := range []string{"ATTACHMENTS_ENABLED", "BLOB_DIR", "ATTACHMENT_MAX_BYTES", "ATTACHMENT_CHUNK_BYTES", "TURSO_SYNC_URL", "DB_PATH"} {
		t.Setenv(key, "")
	}
	t.Setenv("DB_PATH", filepath.Join(t.TempDir(), "db", "app.db"))
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig default: %v", err)
	}
	if !cfg.AttachmentsEnabled || cfg.BlobDir != filepath.Join(filepath.Dir(cfg.DBPath), "blobs") {
		t.Fatalf("default attachments config inattesa: enabled=%v dir=%q", cfg.AttachmentsEnabled, cfg.BlobDir)
	}
	if cfg.AttachmentMaxBytes != defaultAttachmentMaxBytes || cfg.AttachmentChunkBytes != defaultAttachmentChunkBytes {
		t.Fatalf("default limiti inattesi: max=%d chunk=%d", cfg.AttachmentMaxBytes, cfg.AttachmentChunkBytes)
	}

	// Fail-closed: ATTACHMENT_MAX_BYTES oltre il tetto di 2 GiB blocca
	// l'avvio (niente fallback silenzioso al default).
	t.Setenv("ATTACHMENT_MAX_BYTES", "2147483649")
	if _, err = loadConfig(); err == nil {
		t.Fatal("ATTACHMENT_MAX_BYTES oltre il massimo accettato")
	}

	t.Setenv("ATTACHMENTS_ENABLED", "OfF")
	t.Setenv("BLOB_DIR", "/tmp/scripta-blobs")
	t.Setenv("ATTACHMENT_MAX_BYTES", "2147483648")
	t.Setenv("ATTACHMENT_CHUNK_BYTES", "1")
	cfg, err = loadConfig()
	if err != nil {
		t.Fatalf("loadConfig override: %v", err)
	}
	if cfg.AttachmentsEnabled || cfg.BlobDir != "/tmp/scripta-blobs" {
		t.Fatalf("override boolean/path inattesi: enabled=%v dir=%q", cfg.AttachmentsEnabled, cfg.BlobDir)
	}
	if cfg.AttachmentMaxBytes != maxAttachmentMaxBytes || cfg.AttachmentChunkBytes != minAttachmentChunkBytes {
		t.Fatalf("clamp limiti inatteso: max=%d chunk=%d", cfg.AttachmentMaxBytes, cfg.AttachmentChunkBytes)
	}

	t.Setenv("ATTACHMENTS_ENABLED", "yes")
	t.Setenv("ATTACHMENT_CHUNK_BYTES", "999999999")
	cfg, err = loadConfig()
	if err != nil {
		t.Fatalf("loadConfig clamp massimo: %v", err)
	}
	if !cfg.AttachmentsEnabled || cfg.AttachmentChunkBytes != maxAttachmentChunkBytes {
		t.Fatalf("clamp massimo inatteso: enabled=%v chunk=%d", cfg.AttachmentsEnabled, cfg.AttachmentChunkBytes)
	}
}
