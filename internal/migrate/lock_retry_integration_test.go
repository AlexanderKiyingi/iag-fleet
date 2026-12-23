package migrate

import (
	"context"
	"os"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// A migration whose DDL needs a lock held by a long transaction must give up
// after lock_timeout and retry, not queue indefinitely (which would outlast
// Railway's healthcheck) and not fail the deploy outright when the holder
// finishes within the retry budget.
//
//	TEST_DATABASE_URL=postgres://...&search_path=iag_fleet,public \
//	  go test ./internal/migrate/... -run Integration_UpRetriesLockTimeout -p 1
func TestIntegration_UpRetriesLockTimeout(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	oldT, oldN, oldP := migrationLockTimeout, migrationLockRetries, migrationRetryPause
	t.Cleanup(func() { migrationLockTimeout, migrationLockRetries, migrationRetryPause = oldT, oldN, oldP })
	migrationLockTimeout, migrationRetryPause = "500ms", 200*time.Millisecond

	suffix := time.Now().Format("150405.000")
	create := fstest.MapFS{
		"9990_lockretry_create_" + suffix + ".sql": {Data: []byte(
			`CREATE TABLE IF NOT EXISTS iag_fleet.lockretry_t (id int); INSERT INTO iag_fleet.lockretry_t VALUES (1);`)},
	}
	if _, err := Up(ctx, pool, create); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { pool.Exec(ctx, `DROP TABLE IF EXISTS iag_fleet.lockretry_t`) })

	alter := fstest.MapFS{
		"9991_lockretry_alter_" + suffix + ".sql": {Data: []byte(
			`ALTER TABLE iag_fleet.lockretry_t ADD COLUMN IF NOT EXISTS v int NOT NULL DEFAULT 0;`)},
	}

	hold := func(d time.Duration) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT * FROM iag_fleet.lockretry_t`); err != nil {
			t.Fatal(err)
		}
		go func() { time.Sleep(d); tx.Rollback(ctx) }()
	}

	// Holder outlives every attempt: Up fails with the lock error, quickly.
	migrationLockRetries = 2
	hold(3 * time.Second)
	start := time.Now()
	if _, err := Up(ctx, pool, alter); err == nil || !isLockTimeout(err) {
		t.Fatalf("want lock timeout error, got %v", err)
	}
	if el := time.Since(start); el > 2500*time.Millisecond {
		t.Fatalf("gave up after %v, want about 2×500ms", el)
	}
	var n int
	pool.QueryRow(ctx, `SELECT count(*) FROM iag_fleet.schema_migrations WHERE version LIKE '9991_lockretry_alter_%'`).Scan(&n)
	if n != 0 {
		t.Fatalf("failed attempt left %d ledger rows", n)
	}
	time.Sleep(3 * time.Second)

	// Holder finishes within the budget: Up retries and applies the file.
	migrationLockRetries = 8
	hold(1500 * time.Millisecond)
	got, err := Up(ctx, pool, alter)
	if err != nil {
		t.Fatalf("retry should succeed: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("applied %v, want the alter", got)
	}
	var v int
	if err := pool.QueryRow(ctx, `SELECT v FROM iag_fleet.lockretry_t`).Scan(&v); err != nil {
		t.Fatalf("column not added: %v", err)
	}
	pool.Exec(ctx, `DELETE FROM iag_fleet.schema_migrations WHERE version LIKE '999%_lockretry_%'`)
}
