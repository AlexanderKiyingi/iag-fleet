package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	platformauth "github.com/alvor-technologies/iag-platform-go/authclient"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/iag/fleet-tool/backend/internal/approvals"
	"github.com/iag/fleet-tool/backend/internal/config"
	"github.com/iag/fleet-tool/backend/internal/ctxkeys"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
	"github.com/iag/fleet-tool/backend/internal/testdb"
)

// Tests for APPROVAL_CHAINS_FROM_DB: the five gates on stored chains.
//
//	TEST_DATABASE_URL=... go test ./internal/handlers -run Integration_ApprovalChains -v

// chainsRig is a router with the approval verbs and the shared chain API, plus a
// way to sign in as different people.
type chainsRig struct {
	t      *testing.T
	repo   *store.Repository
	gates  *approvals.Gates
	engine *gin.Engine
	who    struct {
		email  string
		groups []string
		perms  []string
	}
}

func newChainsRig(t *testing.T, gateOrdering bool) (*chainsRig, func()) {
	t.Helper()
	pool, cleanup := testdb.Pool(t)
	repo := store.NewRepository(pool)
	g, err := approvals.New(context.Background(), pool)
	if err != nil {
		cleanup()
		t.Fatalf("approvals.New: %v", err)
	}
	gin.SetMode(gin.TestMode)
	rig := &chainsRig{t: t, repo: repo, gates: g}
	r := gin.New()
	r.Use(func(c *gin.Context) {
		claims := &platformauth.Claims{
			PrincipalType: platformauth.PrincipalUser, Email: rig.who.email,
			Groups: rig.who.groups, Permissions: rig.who.perms,
		}
		c.Set(ctxkeys.Claims, claims)
		c.Set(ctxkeys.Permissions, rig.who.perms)
		c.Set(ctxkeys.UserID, uuid.New())
		c.Next()
	})
	api := r.Group("/api")
	(&Workflows{Chains: g, Repo: repo, Config: config.Config{GateOrderingEnabled: gateOrdering}}).Register(api)
	fr := NewFuelRequests(repo, nil, nil, nil, config.Config{})
	fr.Chains = g
	fr.Register(api)
	MountApprovalChains(api, g)
	rig.engine = r
	return rig, cleanup
}

func (r *chainsRig) as(email string, groups []string, perms ...string) {
	r.who.email, r.who.groups, r.who.perms = email, groups, perms
}

func (r *chainsRig) do(method, path string, body any) (int, string) {
	w := do(r.engine, method, path, body)
	return w.Code, w.Body.String()
}

func seedSubmittedRequest(t *testing.T, repo *store.Repository, id, createdBy string) {
	t.Helper()
	if _, err := repo.Requests.Add(context.Background(), models.ServiceRequest{
		ID: id, RequesterName: "R", RequesterDept: "Ops", Purpose: "x", Destination: "Y",
		StartDate: "2031-05-01", EndDate: "2031-05-02", Status: "submitted",
		SubmittedAt: "2031-04-29T08:00:00Z", CreatedBy: createdBy,
	}); err != nil {
		t.Fatalf("seed request: %v", err)
	}
}

func seedFuelRequest(t *testing.T, repo *store.Repository, id string, litres float64, status string) {
	t.Helper()
	vid := testID("VEH-CH-FUEL")
	_, _ = repo.Vehicles.Add(context.Background(), integrationVehicle(vid, "CH-FUEL")) // once; later calls find it there
	if _, err := repo.FuelRequests.Add(context.Background(), models.FuelRequest{
		ID: id, VehicleID: vid, RequesterName: "R", RequestedLitres: litres, EstTotal: litres * 5000,
		Status: status, SubmittedAt: "2031-04-29T08:00:00Z", CreatedBy: "requester@iag.test",
	}); err != nil {
		t.Fatalf("seed fuel request: %v", err)
	}
}

func jsonOf(t *testing.T, body string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("not json: %q", body)
	}
	return m
}

// The seeded chains are the code they replace: one desk each, held by whoever
// holds the verb's permission, the requester allowed, no amount band; only fuel
// moves money.
func TestIntegration_ApprovalChainsSeedMatchesToday(t *testing.T) {
	rig, cleanup := newChainsRig(t, false)
	defer cleanup()
	defs, err := rig.gates.Store.Active(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		approvals.ChainRequest: "approve_service_request", approvals.ChainAssignment: "approve_assignment",
		approvals.ChainDispatch: "approve_jmp", approvals.ChainMileage: "approve_mileage_jmp",
		approvals.ChainFuel: "approve_fuel_request",
	}
	if len(defs) != len(want) {
		t.Fatalf("%d chains seeded, want %d", len(defs), len(want))
	}
	for _, d := range defs {
		perm, ok := want[d.Key]
		if !ok || d.Version != 1 || d.Status != "active" {
			t.Fatalf("unexpected chain %+v", d)
		}
		if len(d.Desks) != 1 {
			t.Fatalf("%s: %d desks, want 1", d.Key, len(d.Desks))
		}
		k := d.Desks[0]
		if k.Key != "approve" || k.MinValue != 0 || !k.AllowRequester || k.Skippable || k.Measure != "" ||
			k.RequiredPerm != "fleet."+perm || len(k.Groups) != 0 ||
			len(k.RolePatterns) != 1 || !strings.Contains(k.RolePatterns[0], "permission:fleet") {
			t.Errorf("%s: desk %+v does not match today's rule", d.Key, k)
		}
		if d.MovesMoney != (d.Key == approvals.ChainFuel) {
			t.Errorf("%s: movesMoney = %v", d.Key, d.MovesMoney)
		}
	}
	// Seeding again changes nothing.
	if err := rig.gates.Store.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if again, _ := rig.gates.Store.Active(context.Background()); len(again) != len(defs) || again[0].Version != 1 {
		t.Errorf("reseed changed the chains: %+v", again)
	}
}

// With the seeded one-desk chains the verbs answer as they did before.
func TestIntegration_ApprovalChainsOneDeskBehavesAsBefore(t *testing.T) {
	rig, cleanup := newChainsRig(t, true)
	defer cleanup()
	ctx := context.Background()
	id := testID("REQ-CH-1")
	seedSubmittedRequest(t, rig.repo, id, "requester@iag.test")

	// No permission: 403 naming it, as RequirePerm answered.
	rig.as("nobody@iag.test", nil, "fleet.view_service_request")
	code, body := rig.do(http.MethodPost, "/api/requests/"+id+"/approve", map[string]any{"approved": true})
	if code != http.StatusForbidden || !strings.Contains(body, "approve_service_request") {
		t.Fatalf("no permission: %d %s", code, body)
	}
	// A decline needs a reason.
	rig.as("boss@iag.test", nil, "fleet.approve_service_request", "fleet.approve_assignment")
	if code, _ = rig.do(http.MethodPost, "/api/requests/"+id+"/approve", map[string]any{"approved": false}); code != http.StatusBadRequest {
		t.Errorf("decline without reason: %d, want 400", code)
	}
	// Ordering: the assignment cannot be signed off before the request is approved.
	if _, err := rig.repo.Requests.Update(ctx, id, func(r *models.ServiceRequest) {
		r.AssignedVehicleID, r.AssignedDriverID = testID("VEH-CH-1"), testID("DRV-CH-1")
	}); err != nil {
		t.Fatal(err)
	}
	if code, body = rig.do(http.MethodPost, "/api/requests/"+id+"/approve-assignment", map[string]any{"approved": true}); code != http.StatusConflict ||
		!strings.Contains(body, "approve-assignment") {
		t.Fatalf("assignment before approval: %d %s, want 409", code, body)
	}
	// Approve: stamped at once, same body as before (the record).
	code, body = rig.do(http.MethodPost, "/api/requests/"+id+"/approve", map[string]any{"approved": true})
	if code != http.StatusOK {
		t.Fatalf("approve: %d %s", code, body)
	}
	got, _ := rig.repo.Requests.Get(ctx, id)
	if got.Status != "approved" || got.ApprovedBy != "boss@iag.test" || got.ApprovedAt == "" {
		t.Fatalf("after approve: %+v", got)
	}
	// Approving again is idempotent: no new stamp.
	stamp := got.ApprovedAt
	if code, _ = rig.do(http.MethodPost, "/api/requests/"+id+"/approve", map[string]any{"approved": true}); code != http.StatusOK {
		t.Errorf("second approve: %d", code)
	}
	if again, _ := rig.repo.Requests.Get(ctx, id); again.ApprovedAt != stamp {
		t.Errorf("re-approval re-stamped: %q -> %q", stamp, again.ApprovedAt)
	}
	// The assignment now signs off.
	if code, body = rig.do(http.MethodPost, "/api/requests/"+id+"/approve-assignment", map[string]any{"approved": true}); code != http.StatusOK {
		t.Fatalf("assignment: %d %s", code, body)
	}
	// Reject, then approve again (allowed today).
	if code, _ = rig.do(http.MethodPost, "/api/requests/"+id+"/approve", map[string]any{"approved": false, "notes": "wrong dates"}); code != http.StatusOK {
		t.Fatalf("reject: %d", code)
	}
	if r, _ := rig.repo.Requests.Get(ctx, id); r.Status != "rejected" {
		t.Errorf("status after reject = %q", r.Status)
	}
	if code, _ = rig.do(http.MethodPost, "/api/requests/"+id+"/approve", map[string]any{"approved": true}); code != http.StatusOK {
		t.Fatalf("approve after reject: %d", code)
	}
	if r, _ := rig.repo.Requests.Get(ctx, id); r.Status != "approved" {
		t.Errorf("status after re-approve = %q", r.Status)
	}

	// Fuel: only a submitted request can be decided, whoever asks.
	fid := testID("FREQ-CH-1")
	seedFuelRequest(t, rig.repo, fid, 40, "approved")
	rig.as("fuel@iag.test", nil, "fleet.approve_fuel_request")
	if code, body = rig.do(http.MethodPost, "/api/fuel-requests/"+fid+"/approve", map[string]any{"approved": true}); code != http.StatusConflict ||
		!strings.Contains(body, "only submitted requests") {
		t.Errorf("fuel not submitted: %d %s, want 409", code, body)
	}
	fid2 := testID("FREQ-CH-2")
	seedFuelRequest(t, rig.repo, fid2, 40, "submitted")
	if code, body = rig.do(http.MethodPost, "/api/fuel-requests/"+fid2+"/approve", map[string]any{"approved": true}); code != http.StatusOK {
		t.Fatalf("fuel approve: %d %s", code, body)
	}
	if f, _ := rig.repo.FuelRequests.Get(ctx, fid2); f.Status != "approved" || f.ApprovedBy != "fuel@iag.test" {
		t.Errorf("fuel after approve: %+v", f)
	}

	// Journeys: dispatch then mileage, each its own gate.
	jid := testID("JMP-CH-1")
	if _, err := rig.repo.JMPs.Add(ctx, integrationJMP(jid, testID("VEH-CH-1"), testID("DRV-CH-1"), "2031-05-01", "2031-05-02", "active")); err != nil {
		t.Fatal(err)
	}
	rig.as("dispatch@iag.test", nil, "fleet.approve_jmp")
	if code, body = rig.do(http.MethodPost, "/api/jmps/"+jid+"/approve-dispatch", map[string]any{"approved": true}); code != http.StatusOK {
		t.Fatalf("dispatch: %d %s", code, body)
	}
	if code, _ = rig.do(http.MethodPost, "/api/jmps/"+jid+"/approve-mileage", map[string]any{"approved": true}); code != http.StatusForbidden {
		t.Errorf("mileage with only the dispatch permission: %d, want 403", code)
	}
	rig.as("mileage@iag.test", nil, "fleet.approve_mileage_jmp")
	if code, body = rig.do(http.MethodPost, "/api/jmps/"+jid+"/approve-mileage", map[string]any{"approved": true}); code != http.StatusOK {
		t.Fatalf("mileage: %d %s", code, body)
	}
	if j, _ := rig.repo.JMPs.Get(ctx, jid); j.DispatchStatus != "Approved" || j.MileageStatus != "Approved" {
		t.Errorf("journey after approvals: dispatch %q mileage %q", j.DispatchStatus, j.MileageStatus)
	}
}

// A second desk makes the stamp wait; a request keeps the version it started on
// after the chain is changed again; the second desk's holder reaches the verb
// without the fleet permission.
func TestIntegration_ApprovalChainsPinningAndSecondDesk(t *testing.T) {
	rig, cleanup := newChainsRig(t, false)
	defer cleanup()
	ctx := context.Background()
	admin := func() { rig.as("admin@iag.test", nil, "fleet.manage_approval_chains") }

	twoDesks := map[string]any{
		"label": "Vehicle request approval", "terminalLabel": "Approved", "note": "add the fleet GM",
		"desks": []map[string]any{
			{"key": "approve", "label": "Approver", "groups": []string{}, "rolePatterns": []string{"^permission:fleet\\.approve_service_request$"},
				"requiredPerm": "fleet.approve_service_request", "allowRequester": true, "actionLabel": "Approve"},
			{"key": "gm", "label": "Fleet GM", "groups": []string{"fleet-gm"}, "actionLabel": "Approve"},
		},
	}
	admin()
	if code, body := rig.do(http.MethodPut, "/api/admin/approval-chains/request.approval", twoDesks); code != http.StatusOK {
		t.Fatalf("draft: %d %s", code, body)
	}
	// Not a money chain: the person who drafted may confirm.
	if code, body := rig.do(http.MethodPost, "/api/admin/approval-chains/request.approval/confirm", map[string]any{}); code != http.StatusOK {
		t.Fatalf("confirm: %d %s", code, body)
	}

	a, b := testID("REQ-CH-A"), testID("REQ-CH-B")
	seedSubmittedRequest(t, rig.repo, a, "requester@iag.test")
	seedSubmittedRequest(t, rig.repo, b, "requester@iag.test")

	rig.as("ann@iag.test", nil, "fleet.approve_service_request")
	code, body := rig.do(http.MethodPost, "/api/requests/"+a+"/approve", map[string]any{"approved": true})
	if code != http.StatusAccepted || jsonOf(t, body)["status"] != "awaiting_next_desk" {
		t.Fatalf("first desk of two: %d %s, want 202", code, body)
	}
	if r, _ := rig.repo.Requests.Get(ctx, a); r.Status != "submitted" || r.ApprovedAt != "" {
		t.Fatalf("stamped before the last desk: %+v", r)
	}
	if key, ok, _ := rig.gates.Pinned(ctx, "request", a, approvals.ChainRequest); !ok || key != "request.approval@2" {
		t.Fatalf("pinned %q, want request.approval@2", key)
	}
	// The same person cannot sign the second desk with the fleet permission alone.
	if code, _ = rig.do(http.MethodPost, "/api/requests/"+a+"/approve", map[string]any{"approved": true}); code != http.StatusForbidden {
		t.Errorf("second desk by a non-member: %d, want 403", code)
	}

	// Change the chain again while A is half approved: back to one desk.
	admin()
	oneDesk := map[string]any{"label": "Vehicle request approval", "terminalLabel": "Approved", "note": "GM no longer needed",
		"desks": []map[string]any{
			{"key": "approve", "label": "Approver", "rolePatterns": []string{"^permission:fleet\\.approve_service_request$"},
				"requiredPerm": "fleet.approve_service_request", "allowRequester": true},
		}}
	if code, body = rig.do(http.MethodPut, "/api/admin/approval-chains/request.approval", oneDesk); code != http.StatusOK {
		t.Fatalf("draft v3: %d %s", code, body)
	}
	if code, body = rig.do(http.MethodPost, "/api/admin/approval-chains/request.approval/confirm", map[string]any{}); code != http.StatusOK {
		t.Fatalf("confirm v3: %d %s", code, body)
	}

	// A keeps its two desks: the GM, who holds no fleet permission, finishes it.
	rig.as("gm@iag.test", []string{"fleet-gm"})
	code, body = rig.do(http.MethodPost, "/api/requests/"+a+"/approve", map[string]any{"approved": true})
	if code != http.StatusOK {
		t.Fatalf("GM desk: %d %s", code, body)
	}
	if r, _ := rig.repo.Requests.Get(ctx, a); r.Status != "approved" || r.ApprovedBy != "gm@iag.test" {
		t.Errorf("after the last desk: %+v", r)
	}
	if key, _, _ := rig.gates.Pinned(ctx, "request", a, approvals.ChainRequest); key != "request.approval@2" {
		t.Errorf("version changed under a request: %q", key)
	}
	p, ok, err := rig.gates.Progress(ctx, "request", a, approvals.ChainRequest)
	if err != nil || !ok || len(p.Steps) != 2 {
		t.Errorf("tracker for the pinned version: ok=%v err=%v %+v", ok, err, p)
	}

	// B starts after the change: the active version, one desk, stamped at once.
	rig.as("ann@iag.test", nil, "fleet.approve_service_request")
	if code, body = rig.do(http.MethodPost, "/api/requests/"+b+"/approve", map[string]any{"approved": true}); code != http.StatusOK {
		t.Fatalf("B: %d %s", code, body)
	}
	if key, _, _ := rig.gates.Pinned(ctx, "request", b, approvals.ChainRequest); key != "request.approval@3" {
		t.Errorf("B pinned %q, want request.approval@3", key)
	}
	// The read route draws a pinned version.
	code, body = rig.do(http.MethodGet, "/api/approval-progress/request.approval/"+a, nil)
	if code != http.StatusOK || !strings.Contains(body, "request.approval@2") {
		t.Errorf("progress: %d %s", code, body)
	}
}

// Fuel moves money: a change needs someone else with the finance permission. A
// desk on a measure engages only for the requests it names.
func TestIntegration_ApprovalChainsFuelMoneyAndMeasure(t *testing.T) {
	rig, cleanup := newChainsRig(t, false)
	defer cleanup()
	ctx := context.Background()

	withCFO := map[string]any{
		"label": "Fuel request approval", "terminalLabel": "Approved", "note": "big fills need the GM",
		"desks": []map[string]any{
			{"key": "approve", "label": "Approver", "rolePatterns": []string{"^permission:fleet\\.approve_fuel_request$"},
				"requiredPerm": "fleet.approve_fuel_request", "allowRequester": true},
			{"key": "gm", "label": "Fleet GM", "groups": []string{"fleet-gm"}, "measure": "litres", "minValue": 200},
		},
	}
	rig.as("maker@iag.test", nil, "fleet.manage_approval_chains", "finance.confirm_money_approval_chains")
	if code, body := rig.do(http.MethodPut, "/api/admin/approval-chains/fuel.request", withCFO); code != http.StatusOK {
		t.Fatalf("draft: %d %s", code, body)
	}
	// Same person: refused.
	if code, _ := rig.do(http.MethodPost, "/api/admin/approval-chains/fuel.request/confirm", map[string]any{}); code != http.StatusConflict {
		t.Errorf("drafter confirming a money chain: %d, want 409", code)
	}
	// Someone else without the finance permission: refused.
	rig.as("checker@iag.test", nil, "fleet.manage_approval_chains")
	if code, _ := rig.do(http.MethodPost, "/api/admin/approval-chains/fuel.request/confirm", map[string]any{}); code != http.StatusForbidden {
		t.Errorf("confirming without the finance permission: %d, want 403", code)
	}
	// Without the fleet permission the admin API is closed.
	rig.as("clerk@iag.test", nil, "fleet.view_fuel_request")
	if code, _ := rig.do(http.MethodGet, "/api/admin/approval-chains", nil); code != http.StatusForbidden {
		t.Errorf("admin list without manage_approval_chains: %d, want 403", code)
	}
	rig.as("checker@iag.test", nil, "fleet.manage_approval_chains", "finance.confirm_money_approval_chains")
	if code, body := rig.do(http.MethodPost, "/api/admin/approval-chains/fuel.request/confirm", map[string]any{}); code != http.StatusOK {
		t.Fatalf("second person confirming: %d %s", code, body)
	}

	small, big := testID("FREQ-CH-S"), testID("FREQ-CH-B")
	seedFuelRequest(t, rig.repo, small, 40, "submitted")
	seedFuelRequest(t, rig.repo, big, 500, "submitted")
	rig.as("fuel@iag.test", nil, "fleet.approve_fuel_request")
	if code, body := rig.do(http.MethodPost, "/api/fuel-requests/"+small+"/approve", map[string]any{"approved": true}); code != http.StatusOK {
		t.Fatalf("small fill: %d %s", code, body)
	}
	if code, body := rig.do(http.MethodPost, "/api/fuel-requests/"+big+"/approve", map[string]any{"approved": true}); code != http.StatusAccepted {
		t.Fatalf("big fill, first desk: %d %s, want 202", code, body)
	}
	if f, _ := rig.repo.FuelRequests.Get(ctx, big); f.Status != "submitted" {
		t.Errorf("big fill stamped early: %q", f.Status)
	}
	rig.as("gm@iag.test", []string{"fleet-gm"})
	if code, body := rig.do(http.MethodPost, "/api/fuel-requests/"+big+"/approve", map[string]any{"approved": true}); code != http.StatusOK {
		t.Fatalf("big fill, GM: %d %s", code, body)
	}
	if f, _ := rig.repo.FuelRequests.Get(ctx, big); f.Status != "approved" {
		t.Errorf("big fill status = %q", f.Status)
	}
}
