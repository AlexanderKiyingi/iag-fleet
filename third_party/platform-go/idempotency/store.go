// Package idempotency makes a write route safe to retry.
//
// A client sends an Idempotency-Key header with a POST (or PUT, PATCH,
// DELETE). The first request with that key runs the handler and its response
// is stored. A retry with the same key and the same request gets the stored
// response back, marked with "Idempotent-Replayed: true", and the handler does
// not run again. This is what lets an offline site node, or any client on a
// flaky link, resend a change until it gets an answer without creating the
// record twice.
//
// Typical wiring in a service:
//
//	store := idempotency.NewStore(pool, "iag_warehouse")
//	r.POST("/v1/receipts",
//	    middleware.Principal(verifier),
//	    idempotency.Middleware(store, idempotency.Options{Mode: idempotency.Optional}),
//	    h.CreateReceipt)
//
// The middleware must run after middleware.Principal, so that the key is
// scoped to the caller.
//
// The table comes from MigrationSQL, which a service copies into its own
// numbered migration. This package never creates tables at runtime.
package idempotency

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// DefaultRetention is how long stored keys are kept when Prune is called
// with a zero or negative age.
const DefaultRetention = 7 * 24 * time.Hour

// TableName is the unqualified name of the key table.
const TableName = "idempotency_keys"

const (
	statusInProgress = "in_progress"
	statusCompleted  = "completed"
)

// Querier is the subset of a pgx pool or connection the store needs, so a
// *pgxpool.Pool can be passed directly.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// MigrationSQL returns the DDL for the key table in the given schema. An
// empty schema leaves the table unqualified (it then lands in the first
// schema on the search_path). Services copy this into a numbered migration;
// the statements are safe to run more than once.
func MigrationSQL(schema string) string {
	table := qualified(schema)
	index := pgx.Identifier{TableName + "_created_at_idx"}.Sanitize()
	return fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %[1]s (
    scope            TEXT        NOT NULL,
    key              TEXT        NOT NULL,
    request_hash     TEXT        NOT NULL,
    status           TEXT        NOT NULL CHECK (status IN ('in_progress', 'completed')),
    response_code    INT,
    response_body    BYTEA,
    content_type     TEXT,
    response_headers JSONB,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at     TIMESTAMPTZ,
    PRIMARY KEY (scope, key)
);
CREATE INDEX IF NOT EXISTS %[2]s ON %[1]s (created_at);
`, table, index)
}

func qualified(schema string) string {
	if schema == "" {
		return pgx.Identifier{TableName}.Sanitize()
	}
	return pgx.Identifier{schema, TableName}.Sanitize()
}

// Store reads and writes idempotency keys in one service's table.
type Store struct {
	db    Querier
	table string
}

// NewStore returns a store over <schema>.idempotency_keys. The table must
// already exist (see MigrationSQL).
func NewStore(db Querier, schema string) *Store {
	if db == nil {
		panic("idempotency: NewStore requires a non-nil database")
	}
	return &Store{db: db, table: qualified(schema)}
}

// record is a stored key as read back after a lost insert.
type record struct {
	requestHash  string
	status       string
	responseCode int
	responseBody []byte
	contentType  string
	headers      map[string]string
	createdAt    time.Time
}

// acquire inserts the key as in_progress. It reports true when this caller
// now owns the key and must run the handler. When the key already exists it
// returns the existing row instead.
func (s *Store) acquire(ctx context.Context, scope, key, hash string, staleAfter time.Duration) (bool, *record, error) {
	// A row can vanish between the insert and the read (a failed first
	// attempt deletes it), so try again a few times.
	for attempt := 0; attempt < 3; attempt++ {
		tag, err := s.db.Exec(ctx, fmt.Sprintf(
			`INSERT INTO %s (scope, key, request_hash, status) VALUES ($1, $2, $3, '%s')
			 ON CONFLICT (scope, key) DO NOTHING`, s.table, statusInProgress),
			scope, key, hash)
		if err != nil {
			return false, nil, err
		}
		if tag.RowsAffected() == 1 {
			return true, nil, nil
		}

		var rec record
		var code *int32
		var ct *string
		err = s.db.QueryRow(ctx, fmt.Sprintf(
			`SELECT request_hash, status, response_code, response_body, content_type, response_headers, created_at
			   FROM %s WHERE scope = $1 AND key = $2`, s.table),
			scope, key).Scan(&rec.requestHash, &rec.status, &code, &rec.responseBody, &ct, &rec.headers, &rec.createdAt)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, nil, err
		}
		if code != nil {
			rec.responseCode = int(*code)
		}
		if ct != nil {
			rec.contentType = *ct
		}

		// An in_progress row older than staleAfter belongs to a request
		// whose process died. Take it over, but only for the same request,
		// and only if nobody else took it over first.
		if staleAfter > 0 && rec.status == statusInProgress && rec.requestHash == hash {
			tag, err := s.db.Exec(ctx, fmt.Sprintf(
				`UPDATE %s SET created_at = NOW()
				  WHERE scope = $1 AND key = $2 AND status = '%s' AND request_hash = $3
				    AND created_at < NOW() - make_interval(secs => $4)`, s.table, statusInProgress),
				scope, key, hash, staleAfter.Seconds())
			if err != nil {
				return false, nil, err
			}
			if tag.RowsAffected() == 1 {
				return true, nil, nil
			}
		}
		return false, &rec, nil
	}
	return false, nil, errors.New("idempotency: key kept changing while being read")
}

// complete stores the handler's response against the key.
func (s *Store) complete(ctx context.Context, scope, key string, code int, body []byte, contentType string, headers map[string]string) error {
	if body == nil {
		body = []byte{}
	}
	if headers == nil {
		headers = map[string]string{}
	}
	_, err := s.db.Exec(ctx, fmt.Sprintf(
		`UPDATE %s SET status = '%s', response_code = $3, response_body = $4,
		        content_type = $5, response_headers = $6, completed_at = NOW()
		  WHERE scope = $1 AND key = $2 AND status = '%s'`, s.table, statusCompleted, statusInProgress),
		scope, key, code, body, contentType, headers)
	return err
}

// release deletes an in_progress key so that the caller can retry.
func (s *Store) release(ctx context.Context, scope, key string) error {
	_, err := s.db.Exec(ctx, fmt.Sprintf(
		`DELETE FROM %s WHERE scope = $1 AND key = $2 AND status = '%s'`, s.table, statusInProgress),
		scope, key)
	return err
}

// Prune deletes keys created more than olderThan ago, completed or not, and
// returns how many it removed. A zero or negative age means DefaultRetention.
// Run it from a daily job; a retry that arrives after its key was pruned runs
// the handler again.
func (s *Store) Prune(ctx context.Context, olderThan time.Duration) (int64, error) {
	if olderThan <= 0 {
		olderThan = DefaultRetention
	}
	tag, err := s.db.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE created_at < $1`, s.table),
		time.Now().Add(-olderThan))
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
