package db

import (
	"context"
	"path/filepath"
	"testing"
)

// BenchmarkReserveStampOldNew confronta la sequenza storica (allocazione +
// lettura HWM + eventuale scrittura) con la nuova istruzione RETURNING.
func BenchmarkReserveStampOldNew(b *testing.B) {
	ctx := context.Background()
	run := func(b *testing.B, old bool) {
		sqlDB, err := Open(filepath.Join(b.TempDir(), "stamp.db"))
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { _ = sqlDB.Close() })
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			tx, err := sqlDB.Begin()
			if err != nil {
				b.Fatal(err)
			}
			state := NewSyncStateRepo(tx)
			candidate := int64(1_800_000_000_000 + i)
			var stamp, hwm int64
			if old {
				if stamp, err = state.AllocateStamp(ctx, candidate); err != nil {
					_ = tx.Rollback()
					b.Fatal(err)
				}
				if hwm, err = state.GetInt(ctx, StampHWMKey); err != nil {
					_ = tx.Rollback()
					b.Fatal(err)
				}
			} else {
				if stamp, hwm, _, err = state.AllocateStampAndHWM(ctx, candidate); err != nil {
					_ = tx.Rollback()
					b.Fatal(err)
				}
			}
			if stamp >= hwm {
				if err := state.SetMaxInt(ctx, StampHWMKey, stamp+60000); err != nil {
					_ = tx.Rollback()
					b.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.Run("old", func(b *testing.B) { run(b, true) })
	b.Run("new", func(b *testing.B) { run(b, false) })
}
