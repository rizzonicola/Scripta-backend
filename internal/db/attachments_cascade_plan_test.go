package db

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestAttachmentsCascadeQueryPlan blocca la regressione del piano: la query
// della cascata deve partire dalle cartelle cancellate e non scandire gli
// allegati dell'utente.
func TestAttachmentsCascadeQueryPlan(t *testing.T) {
	conn, err := Open(filepath.Join(t.TempDir(), "cascade-plan.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	rows, err := conn.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+cascadeFromDeletedFoldersSQL, "u", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&plan, "%v\n", vals[len(vals)-1])
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	got := plan.String()
	if strings.Contains(got, "SCAN") {
		t.Fatalf("piano con SCAN:\n%s", got)
	}
	if strings.Contains(got, "idx_attachments_synced") {
		t.Fatalf("piano che parte dagli allegati:\n%s", got)
	}
	if !strings.Contains(got, "idx_folders_synced") || !strings.Contains(got, "idx_attachments_folder") {
		t.Fatalf("piano inatteso:\n%s", got)
	}
}
