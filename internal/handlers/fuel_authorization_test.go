package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/iag/fleet-tool/backend/internal/config"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/procurementclient"
)

// Fleet's approval authorizes the vehicle, driver and litres. It does not
// authorize the spend — procurement imports an approved fuel request as a
// sourcing requisition and walks it through PM -> Accounts Assistant -> GM
// (>= 5,000,000) -> CEO (>= 20,000,000), encumbering the budget. Before this
// gate, fulfil checked only `status != "approved"`, so anyone holding
// add_fuel_record could commit any amount without those desks signing.
//
// The gate is on AUTHORIZATION, never payment: fuel is routinely bought on
// credit, and procurement migration 022 removed the money desk from that chain
// precisely because it disburses nothing.

// approvedReq is a request fleet approved on 2026-12-01.
var approvedReq = models.FuelRequest{
	ID: "FREQ-1", Status: "approved", ApprovedAt: "2026-12-01T09:00:00.000Z",
	RequestedLitres: 100, EstUnitPrice: 5000, EstTotal: 500000,
}

type noopTokens struct{}

func (noopTokens) AuthorizeRequest(_ context.Context, _ *http.Request) error { return nil }

// procurementStub serves the by-origin lookup with a fixed status, or the given
// HTTP status when body is empty.
func procurementStub(t *testing.T, code int, status string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if status == "" {
			w.WriteHeader(code)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "PR-2026-0007", "status": status, "total": 8_000_000, "currency": "UGX",
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func gateFor(t *testing.T, srv *httptest.Server, cfg config.Config) (*FuelRequests, *gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	var client *procurementclient.Client
	if srv != nil {
		client = procurementclient.New(procurementclient.Options{
			BaseURL: srv.URL, Tokens: noopTokens{},
		})
	}
	f := &FuelRequests{procurement: client, cfg: cfg}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/fuel-requests/FREQ-1/fulfill", nil)
	return f, c, rec
}

func TestGateOffAllowsFulfilment(t *testing.T) {
	// Turning on the read-only procurement bridge must not start refusing
	// fulfilments as a side effect. The gate is its own switch.
	srv := procurementStub(t, 200, "GM Approved")
	f, c, _ := gateFor(t, srv, config.Config{FuelAuthorizationGateEnabled: false})

	if !f.commitmentAuthorized(c, approvedReq) {
		t.Error("gate disabled must allow fulfilment regardless of procurement state")
	}
}

func TestUnauthorizedCommitmentIsRefused(t *testing.T) {
	// The whole point: a requisition still sitting on a desk has not had the
	// bands above it sign, so the fuel must not be released.
	for _, desk := range []string{
		"Submitted", "PM Approved", "Accounts Assistant Approved",
		"GM Approved", "CEO Approved",
	} {
		srv := procurementStub(t, 200, desk)
		f, c, rec := gateFor(t, srv, config.Config{
			FuelAuthorizationGateEnabled: true,
			FuelAuthorizationFailOpen:    true,
		})
		if f.commitmentAuthorized(c, approvedReq) {
			t.Errorf("%q is not an authorized commitment; fulfilment must be refused", desk)
		}
		if rec.Code != http.StatusConflict {
			t.Errorf("%q: status = %d, want 409", desk, rec.Code)
		}
	}
}

func TestAuthorizedCommitmentIsAllowed(t *testing.T) {
	// "Approved for Procurement" is the live chain terminal (migration 022).
	// The other two are terminals of earlier revisions of the same chain and
	// must keep working, so a requisition raised before those migrations is not
	// stranded. None of them ever meant cash had moved.
	for _, status := range []string{
		"Approved for Procurement", "Approved", "Payment Authorized", "Paid",
	} {
		srv := procurementStub(t, 200, status)
		f, c, _ := gateFor(t, srv, config.Config{
			FuelAuthorizationGateEnabled: true,
			FuelAuthorizationFailOpen:    true,
		})
		if !f.commitmentAuthorized(c, approvedReq) {
			t.Errorf("%q is an authorized commitment; fulfilment must proceed", status)
		}
	}
}

func TestNoRequisitionWaitsForImport(t *testing.T) {
	// With the gate on, a request with no requisition has not been imported
	// yet. Treating that as authorized let a fulfilment racing the approval
	// event skip the GM and CEO bands, so it now waits. Fail-open does not
	// change this: procurement answered, it is not an outage.
	for _, failOpen := range []bool{true, false} {
		srv := procurementStub(t, http.StatusNotFound, "")
		f, c, rec := gateFor(t, srv, config.Config{
			FuelAuthorizationGateEnabled: true,
			FuelAuthorizationFailOpen:    failOpen,
		})
		if f.commitmentAuthorized(c, approvedReq) {
			t.Errorf("failOpen=%v: no requisition yet must not authorize the commitment", failOpen)
		}
		if rec.Code != http.StatusConflict {
			t.Errorf("failOpen=%v: status = %d, want 409", failOpen, rec.Code)
		}
	}
}

func TestNoRequisitionBeforeCutoverKeepsFleetApproval(t *testing.T) {
	// A request approved before the integration has no chain to wait for and
	// would otherwise be stranded.
	srv := procurementStub(t, http.StatusNotFound, "")
	f, c, _ := gateFor(t, srv, config.Config{
		FuelAuthorizationGateEnabled: true,
		FuelAuthorizationSince:       time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
	})
	if !f.commitmentAuthorized(c, approvedReq) {
		t.Error("a request approved before the cutover keeps fleet's approval")
	}

	srv = procurementStub(t, http.StatusNotFound, "")
	f, c, _ = gateFor(t, srv, config.Config{
		FuelAuthorizationGateEnabled: true,
		FuelAuthorizationSince:       time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
	})
	if f.commitmentAuthorized(c, approvedReq) {
		t.Error("a request approved after the cutover must wait for its requisition")
	}
}

func TestApprovedBefore(t *testing.T) {
	cut := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		at      string
		cutover time.Time
		want    bool
	}{
		{"2026-12-09T23:59:59.000Z", cut, true},
		{"2026-12-10T00:00:00.000Z", cut, false},
		{"2026-12-09T23:59:59Z", time.Time{}, false}, // no cutover: nothing grandfathered
		{"", cut, false}, // unreadable stamp: never grandfathered
		{"yesterday", cut, false},
	}
	for _, tc := range cases {
		if got := approvedBefore(tc.at, tc.cutover); got != tc.want {
			t.Errorf("approvedBefore(%q, %v) = %v, want %v", tc.at, tc.cutover, got, tc.want)
		}
	}
}

func TestFulfilmentWithinApproval(t *testing.T) {
	// 100 L at an estimated 500,000 total, 10% tolerance.
	cases := []struct {
		name          string
		litres, total float64
		wantErr       string
	}{
		{"as approved", 100, 500000, ""},
		{"inside tolerance", 110, 550000, ""},
		{"too many litres", 111, 500000, "L exceeds"},
		{"price rose past the estimate", 100, 560000, "total"},
	}
	for _, tc := range cases {
		err := fulfilmentWithinApproval(approvedReq, tc.litres, tc.total, 10)
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("%s: unexpected error %v", tc.name, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%s: err = %v, want containing %q", tc.name, err, tc.wantErr)
		}
	}

	// No estimate: only litres can be checked.
	noEst := approvedReq
	noEst.EstUnitPrice, noEst.EstTotal = 0, 0
	if err := fulfilmentWithinApproval(noEst, 100, 9_000_000, 10); err != nil {
		t.Errorf("no estimate: total must not be capped, got %v", err)
	}
	if err := fulfilmentWithinApproval(noEst, 150, 0, 10); err == nil {
		t.Error("no estimate: litres must still be capped")
	}
}

func TestProcurementOutageFailsOpenByDefault(t *testing.T) {
	// A procurement outage must not stop a fleet taking fuel. A stranded truck
	// is a worse and more immediate failure than a band bypass the audit trail
	// still records.
	srv := procurementStub(t, http.StatusInternalServerError, "")
	f, c, _ := gateFor(t, srv, config.Config{
		FuelAuthorizationGateEnabled: true,
		FuelAuthorizationFailOpen:    true,
	})
	if !f.commitmentAuthorized(c, approvedReq) {
		t.Error("fail-open must allow fulfilment when procurement is unreachable")
	}
}

func TestProcurementOutageCanFailClosed(t *testing.T) {
	// Deployments that would rather stop the fleet than risk an unauthorized
	// commitment can say so.
	srv := procurementStub(t, http.StatusInternalServerError, "")
	f, c, rec := gateFor(t, srv, config.Config{
		FuelAuthorizationGateEnabled: true,
		FuelAuthorizationFailOpen:    false,
	})
	if f.commitmentAuthorized(c, approvedReq) {
		t.Error("fail-closed must refuse when procurement cannot be reached")
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
}

func TestGateInertWithoutProcurementClient(t *testing.T) {
	// Gate on, integration off: nothing to ask, so nothing to refuse.
	f, c, _ := gateFor(t, nil, config.Config{FuelAuthorizationGateEnabled: true})
	if !f.commitmentAuthorized(c, approvedReq) {
		t.Error("gate must be inert when the procurement integration is disabled")
	}
}

// The default must be fail-open: only an explicit "false" flips it.
func TestFailOpenDefault(t *testing.T) {
	// Load validates the whole environment; supply the one required value.
	t.Setenv("DATABASE_URL", "postgres://u:p@localhost:5432/fleet?sslmode=disable")
	t.Setenv("FUEL_AUTHORIZATION_FAIL_OPEN", "")
	got, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if !got.FuelAuthorizationFailOpen {
		t.Error("unset FUEL_AUTHORIZATION_FAIL_OPEN must default to fail-open")
	}

	t.Setenv("FUEL_AUTHORIZATION_FAIL_OPEN", "false")
	got, err = config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if got.FuelAuthorizationFailOpen {
		t.Error("FUEL_AUTHORIZATION_FAIL_OPEN=false must fail closed")
	}
}
