package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	platformauth "github.com/alvor-technologies/iag-platform-go/authclient"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/iag/fleet-tool/backend/internal/ctxkeys"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
	"github.com/iag/fleet-tool/backend/internal/testdb"
)

func TestWithdrawRefusal(t *testing.T) {
	cases := map[string]models.ServiceRequest{
		"":                  {Status: "submitted"},
		"released":          {Status: "assigned", DeployedAt: "2026-12-18T10:00:00Z"},
		"already withdrawn": {Status: "withdrawn"},
		"declined":          {Status: "rejected"},
		"completed":         {Status: "completed"},
	}
	for want, r := range cases {
		got := withdrawRefusal(r)
		if (got == "") != (want == "") {
			t.Errorf("%+v: refusal %q, want refused=%v", r, got, want != "")
		}
	}
	if withdrawRefusal(models.ServiceRequest{Status: "assigned"}) != "" {
		t.Error("an assigned, unreleased request should be withdrawable")
	}
}

// A router with the request routes, the caller set by a test middleware.
func withdrawRouter(repo *store.Repository, name string, perms ...string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxkeys.Claims, &platformauth.Claims{PrincipalType: platformauth.PrincipalUser, Name: name, Permissions: perms})
		c.Set(ctxkeys.Permissions, perms)
		c.Set(ctxkeys.UserID, uuid.New())
		c.Next()
	})
	api := r.Group("/api")
	NewRequestResource(repo, nil).Register(api, "/requests")
	(&Workflows{Repo: repo}).Register(api)
	return r
}

func do(r *gin.Engine, method, path string, body any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

func TestIntegration_WithdrawVehicleRequest(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	repo := store.NewRepository(pool)
	ctx := context.Background()

	planner := withdrawRouter(repo, "Lydia Planner", "fleet.add_service_request", "fleet.view_service_request")
	other := withdrawRouter(repo, "Someone Else", "fleet.add_service_request")
	fleet := withdrawRouter(repo, "Fleet Desk", "fleet.change_service_request", "fleet.approve_service_request")

	send := func() models.ServiceRequest {
		w := do(planner, http.MethodPost, "/api/requests", map[string]any{
			"requesterName": "Lydia Planner", "requesterDept": "Logistics", "purpose": "Deliveries",
			"destination": "Jinja", "startDate": "2026-12-30", "urgency": "normal", "status": "submitted",
			"sourceApp": "logistics", "sourceRef": "SHP-2026-0099", "tripKind": "delivery",
			"createdBy": "Spoofed Name",
		})
		if w.Code != http.StatusCreated {
			t.Fatalf("send: %d %s", w.Code, w.Body.String())
		}
		var r models.ServiceRequest
		_ = json.Unmarshal(w.Body.Bytes(), &r)
		return r
	}

	r := send()
	if r.CreatedBy != "Lydia Planner" {
		t.Errorf("createdBy = %q, want the sign-in's name", r.CreatedBy)
	}
	if w := do(other, http.MethodPost, "/api/requests/"+r.ID+"/withdraw", map[string]string{}); w.Code != http.StatusForbidden {
		t.Errorf("someone else withdrawing: %d, want 403", w.Code)
	}
	if w := do(withdrawRouter(repo, "Distribution Lead", "fleet.add_service_request", "fleet.withdraw_distribution_requests"),
		http.MethodPost, "/api/requests/"+r.ID+"/withdraw", map[string]string{}); w.Code != http.StatusForbidden {
		t.Errorf("another team's lead withdrawing: %d, want 403", w.Code)
	}
	w := do(planner, http.MethodPost, "/api/requests/"+r.ID+"/withdraw", map[string]string{"reason": "Customer collected"})
	if w.Code != http.StatusOK {
		t.Fatalf("withdraw: %d %s", w.Code, w.Body.String())
	}
	got, _ := repo.Requests.Get(ctx, r.ID)
	if got.Status != "withdrawn" || got.WithdrawnBy != "Lydia Planner" || got.WithdrawReason != "Customer collected" || got.WithdrawnAt == "" {
		t.Errorf("after withdraw: %+v", got)
	}
	if w := do(planner, http.MethodPost, "/api/requests/"+r.ID+"/withdraw", nil); w.Code != http.StatusConflict {
		t.Errorf("second withdraw: %d, want 409", w.Code)
	}
	if w := do(fleet, http.MethodPost, "/api/requests/"+r.ID+"/approve", nil); w.Code != http.StatusConflict {
		t.Errorf("approving a withdrawn request: %d, want 409", w.Code)
	}
	if w := do(fleet, http.MethodPatch, "/api/requests/"+r.ID, map[string]string{"status": "approved"}); w.Code != http.StatusConflict {
		t.Errorf("reopening by PATCH: %d %s, want 409", w.Code, w.Body.String())
	}

	// Fleet may withdraw on someone's behalf; a released request can't be.
	r2 := send()
	if w := do(fleet, http.MethodPost, "/api/requests/"+r2.ID+"/withdraw", nil); w.Code != http.StatusOK {
		t.Errorf("Fleet withdrawing: %d %s", w.Code, w.Body.String())
	}
	// Logistics' lead may withdraw a colleague's Logistics request.
	r4 := send()
	lead := withdrawRouter(repo, "Logistics Lead", "fleet.add_service_request", "fleet.withdraw_logistics_requests")
	if w := do(lead, http.MethodPost, "/api/requests/"+r4.ID+"/withdraw", map[string]string{"reason": "Covered by another van"}); w.Code != http.StatusOK {
		t.Errorf("Logistics lead withdrawing a colleague's request: %d %s", w.Code, w.Body.String())
	}
	if got, _ := repo.Requests.Get(ctx, r4.ID); got.WithdrawnBy != "Logistics Lead" {
		t.Errorf("withdrawn by %q, want the lead", got.WithdrawnBy)
	}
	r3 := send()
	if _, err := repo.Requests.Update(ctx, r3.ID, func(x *models.ServiceRequest) { x.DeployedAt = "2026-12-18T09:00:00Z" }); err != nil {
		t.Fatal(err)
	}
	if w := do(planner, http.MethodPost, "/api/requests/"+r3.ID+"/withdraw", nil); w.Code != http.StatusConflict {
		t.Errorf("withdrawing a released request: %d, want 409", w.Code)
	}
}
