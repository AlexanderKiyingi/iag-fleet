package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	platformauth "github.com/alvor-technologies/iag-platform-go/authclient"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/iag/fleet-tool/backend/internal/config"
	"github.com/iag/fleet-tool/backend/internal/ctxkeys"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
	"github.com/iag/fleet-tool/backend/internal/testdb"
)

func deskRouter(repo *store.Repository, cfg config.Config, perms ...string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxkeys.Claims, &platformauth.Claims{PrincipalType: platformauth.PrincipalUser, Name: "Asha", Permissions: perms})
		c.Set(ctxkeys.Permissions, perms)
		c.Set(ctxkeys.UserID, uuid.New())
		c.Next()
	})
	api := r.Group("/api")
	NewDeskRecordResource(repo, cfg).Register(api, "/desk-records")
	NewFuelRequests(repo, nil, nil, nil, cfg).Register(api)
	return r
}

// Approving a large order, deciding a budget request and approving fuel over
// budget each need their own permission, judged on the server.
func TestIntegration_OverrideBudgetAndLargeOrder(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	testdb.TruncateRegistry(t, pool)
	repo, ctx := store.NewRepository(pool), context.Background()
	cfg := config.Config{LargeOrderLimit: 1000}
	base := []string{"fleet.view_desk_record", "fleet.add_desk_record", "fleet.change_desk_record", "fleet.approve_fuel_request"}
	plain := deskRouter(repo, cfg, base...)
	senior := deskRouter(repo, cfg, append([]string{"fleet.override_budget", "fleet.approve_large_order"}, base...)...)

	send := func(r *gin.Engine, method, path string, body any) (int, map[string]any) {
		t.Helper()
		w := do(r, method, path, body)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	create := func(kind string, data map[string]string) string {
		t.Helper()
		code, out := send(plain, http.MethodPost, "/api/desk-records", gin.H{"kind": kind, "data": data})
		if code != http.StatusCreated {
			t.Fatalf("create %s: %d %v", kind, code, out)
		}
		return out["id"].(string)
	}
	setStatus := func(r *gin.Engine, id, status string) int {
		code, _ := send(r, http.MethodPatch, "/api/desk-records/"+id, gin.H{"data": map[string]string{"status": status}})
		return code
	}

	// Purchase orders: only one at or above the limit needs the permission.
	big := create("purchase-order", map[string]string{"status": "Awaiting approval", "quantity": "10", "unitCost": "200"})
	small := create("purchase-order", map[string]string{"status": "Awaiting approval", "quantity": "1", "unitCost": "100"})
	if got := setStatus(plain, small, "Ordered"); got != 200 {
		t.Errorf("small order: %d", got)
	}
	if got := setStatus(plain, big, "Ordered"); got != http.StatusForbidden {
		t.Errorf("large order without the permission: %d", got)
	}
	if got := setStatus(senior, big, "Ordered"); got != 200 {
		t.Errorf("large order with the permission: %d", got)
	}
	// With no limit set nothing is large.
	open := deskRouter(repo, config.Config{}, base...)
	free := create("purchase-order", map[string]string{"status": "Awaiting approval", "quantity": "100", "unitCost": "9999"})
	if got := setStatus(open, free, "Ordered"); got != 200 {
		t.Errorf("no limit set: %d", got)
	}

	// Budget requests: asking is free, deciding and logging an override are not.
	ask := create("budget-request", map[string]string{"status": "Pending", "amount": "50"})
	if got := setStatus(plain, ask, "Approved"); got != http.StatusForbidden {
		t.Errorf("decide without the permission: %d", got)
	}
	if got := setStatus(senior, ask, "Approved"); got != 200 {
		t.Errorf("decide with the permission: %d", got)
	}
	if code, _ := send(plain, http.MethodPost, "/api/desk-records", gin.H{"kind": "budget-request", "data": map[string]string{"status": "Override", "amount": "5"}}); code != http.StatusForbidden {
		t.Errorf("log an override without the permission: %d", code)
	}

	// Fuel: a request that fits is approved by anyone who may approve fuel; one
	// past the department's budget needs the override permission.
	month := time.Now().UTC().Format("2006-01")
	create("budget", map[string]string{"month": month, "department": "Ops", "costType": "Fuel", "amount": "1000", "status": "Active"})
	veh, err := repo.Vehicles.Add(ctx, remediationVehicle("UBA 777B"))
	if err != nil {
		t.Fatal(err)
	}
	raise := func(total float64) string {
		fr, err := repo.FuelRequests.Add(ctx, models.FuelRequest{
			ID: uuid.NewString(), VehicleID: veh.ID, RequesterName: "Asha", RequesterDept: "Ops",
			RequestedLitres: 10, EstTotal: total, Status: "submitted", SubmittedAt: time.Now().UTC().Format(time.RFC3339),
		})
		if err != nil {
			t.Fatal(err)
		}
		return fr.ID
	}
	approve := func(r *gin.Engine, id string) int {
		code, _ := send(r, http.MethodPost, "/api/fuel-requests/"+id+"/approve", gin.H{"approved": true})
		return code
	}
	fits := raise(400)
	if got := approve(plain, fits); got != 200 {
		t.Errorf("fuel within budget: %d", got)
	}
	over := raise(700) // 400 already taken + 700 > 1000
	if got := approve(plain, over); got != http.StatusForbidden {
		t.Errorf("fuel over budget without the permission: %d", got)
	}
	if got := approve(senior, over); got != 200 {
		t.Errorf("fuel over budget with the permission: %d", got)
	}
	// A department with no fuel budget is not held to one.
	other, _ := repo.FuelRequests.Add(ctx, models.FuelRequest{
		ID: uuid.NewString(), VehicleID: veh.ID, RequesterName: "Asha", RequesterDept: "Sales",
		RequestedLitres: 10, EstTotal: 99999, Status: "submitted", SubmittedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if got := approve(plain, other.ID); got != 200 {
		t.Errorf("no budget set: %d", got)
	}
}
