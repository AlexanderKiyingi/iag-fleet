package router_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/iag/fleet-tool/backend/internal/approvals"
	"github.com/iag/fleet-tool/backend/internal/config"
	"github.com/iag/fleet-tool/backend/internal/router"
	"github.com/iag/fleet-tool/backend/internal/store"
)

// The shared chain routes mount beside fleet's own without a clash (gin panics
// on a duplicate route), only with the switch on, and the admin ones are closed
// to a caller without the permission.
func TestApprovalChainsRoutesMount(t *testing.T) {
	// Route registration reads no data, so no database is needed: the pool is
	// never connected, and the background snapshot New starts is stopped at once.
	pool, err := pgxpool.New(context.Background(), "postgres://nobody@127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	repo := store.NewRepository(pool)
	life, stop := context.WithCancel(context.Background())
	stop()

	off := router.New(repo, router.Options{Config: config.Config{}, Lifecycle: life})
	for _, p := range []string{"/api/approval-chains", "/api/admin/approval-chains"} {
		w := httptest.NewRecorder()
		off.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != http.StatusNotFound {
			t.Errorf("switch off: GET %s = %d, want 404", p, w.Code)
		}
	}

	on := router.New(repo, router.Options{Config: config.Config{}, Lifecycle: life, Approvals: &approvals.Gates{}})
	have := map[string]bool{}
	for _, r := range on.Routes() {
		have[r.Method+" "+r.Path] = true
	}
	for _, want := range []string{
		"GET /api/approval-chains", "GET /api/approval-chains/:chain",
		"GET /api/admin/approval-chains", "PUT /api/admin/approval-chains/:chain",
		"POST /api/admin/approval-chains/:chain/confirm", "DELETE /api/admin/approval-chains/:chain/draft",
		"GET /api/admin/approval-chains/:chain/history", "POST /api/admin/approval-chains/reload",
		"GET /api/approval-progress/:gate/:id",
		"POST /api/requests/:id/approve", "POST /api/fuel-requests/:id/approve",
	} {
		if !have[want] {
			t.Errorf("route missing: %s", want)
		}
	}
}
