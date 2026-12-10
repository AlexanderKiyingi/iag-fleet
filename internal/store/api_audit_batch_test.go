package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/iag/fleet-tool/backend/internal/store"
	"github.com/iag/fleet-tool/backend/internal/testdb"
)

// Rows queued by LogAPIRequest reach fleet_api_audit by CloseAudit at the
// latest, stamped with the request time rather than the flush time.
// Needs TEST_DATABASE_URL; skips without one.
func TestLogAPIRequestIsBatchedAndFlushedOnClose(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	ctx := context.Background()

	marker := "/__audit_batch_probe/" + time.Now().Format("150405.000000")
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM fleet_api_audit WHERE path = $1`, marker) })

	repo := store.NewRepository(pool)
	before := time.Now().Add(-time.Second)
	for i := 0; i < 250; i++ {
		if err := repo.LogAPIRequest(ctx, "GET", marker, 200, "probe", i, "10.0.0.1"); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.CloseAudit(ctx); err != nil {
		t.Fatal(err)
	}

	var n int
	var oldest time.Time
	if err := pool.QueryRow(ctx,
		`SELECT count(*), min(logged_at) FROM fleet_api_audit WHERE path = $1`, marker,
	).Scan(&n, &oldest); err != nil {
		t.Fatal(err)
	}
	if n != 250 {
		t.Fatalf("rows after CloseAudit = %d, want 250", n)
	}
	if oldest.Before(before) {
		t.Fatalf("logged_at %v predates the requests (%v)", oldest, before)
	}
}

func TestNilRepositoryAuditIsInert(t *testing.T) {
	var r *store.Repository
	if err := r.LogAPIRequest(context.Background(), "GET", "/", 200, "", 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := r.CloseAudit(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := store.NewRepository(nil).CloseAudit(context.Background()); err != nil {
		t.Fatal(err)
	}
}
