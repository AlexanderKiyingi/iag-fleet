package store

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	platformdb "github.com/alvor-technologies/iag-platform-go/db"
)

// fleet_api_audit takes a row for every request, GETs included. An INSERT per
// request made every read a commit on the primary (and put it on the request
// path), which is what stops a read replica from taking load off it. Rows are
// now queued and COPYed once a second; Close flushes on shutdown. Up to one
// second of rows can be lost on a crash — this is operational monitoring, not
// a security ledger.
var apiAuditColumns = []string{"logged_at", "method", "path", "status_code", "user_name", "duration_ms", "client_ip"}

func newAPIAuditWriter(pool *pgxpool.Pool) *platformdb.BatchWriter {
	if pool == nil {
		return nil
	}
	return platformdb.NewBatchWriter(pool, platformdb.BatchConfig{
		Table:   pgx.Identifier{"fleet_api_audit"},
		Columns: apiAuditColumns,
		OnError: func(err error, rows int) {
			slog.Warn("api audit batch lost", "table", "fleet_api_audit", "rows", rows, "err", err)
		},
	})
}

// LogAPIRequest queues one audit row. It never blocks and never fails the
// request; a full queue drops the row (counted by the writer).
func (r *Repository) LogAPIRequest(_ context.Context, method, path string, statusCode int, userName string, durationMs int, clientIP string) error {
	if r == nil {
		return nil
	}
	r.apiAudit.Add(time.Now().UTC(), method, path, int32(statusCode), userName, int32(durationMs), clientIP)
	return nil
}

// CloseAudit flushes queued audit rows. Call it after the HTTP server has
// drained and before the pool closes.
func (r *Repository) CloseAudit(ctx context.Context) error {
	if r == nil {
		return nil
	}
	return r.apiAudit.Close(ctx)
}

func (r *Repository) ListAPIAuditLogs(ctx context.Context, limit int) ([]map[string]any, int, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var total int
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*)::int FROM fleet_api_audit`).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := r.pool.Query(ctx, `
		SELECT method, path, status_code, user_name, duration_ms, logged_at, client_ip
		FROM fleet_api_audit ORDER BY logged_at DESC LIMIT $1
	`, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var method, path, user, ip string
		var status, dur int
		var at time.Time
		if err := rows.Scan(&method, &path, &status, &user, &dur, &at, &ip); err != nil {
			return nil, 0, err
		}
		out = append(out, map[string]any{
			"method": method, "path": path, "status": status,
			"user": user, "duration_ms": dur, "logged_at": at, "client_ip": ip,
		})
	}
	return out, total, rows.Err()
}
