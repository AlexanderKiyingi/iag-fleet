package handlers

import (
	"errors"
	"testing"

	"github.com/iag/fleet-tool/backend/internal/models"
)

func TestValidateRequestSource(t *testing.T) {
	neg := -1.0
	cases := []struct {
		name string
		req  models.ServiceRequest
		ok   bool
	}{
		{"fleet's own form", models.ServiceRequest{}, true},
		{"logistics with its shipment", models.ServiceRequest{SourceApp: "Logistics", SourceRef: "SHP-2026-0042", TripKind: "Delivery"}, true},
		{"logistics without a number", models.ServiceRequest{SourceApp: "logistics"}, false},
		{"unknown app", models.ServiceRequest{SourceApp: "crm", SourceRef: "X"}, false},
		{"unknown trip kind", models.ServiceRequest{TripKind: "party"}, false},
		{"negative weight", models.ServiceRequest{WeightKg: &neg}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.req
			err := validateRequestSource(&r)
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok=%v", err, tc.ok)
			}
			if err != nil && !errors.Is(err, errInvalidRequestSrc) {
				t.Fatalf("err = %v, want errInvalidRequestSrc", err)
			}
			if err == nil && tc.req.SourceApp != "" && r.SourceApp != "logistics" {
				t.Fatalf("sourceApp not normalised: %q", r.SourceApp)
			}
		})
	}
}

func TestValidatePool(t *testing.T) {
	good := models.VehiclePool{Name: "East vans", Team: "Distribution", StartsOn: "2026-12-01"}
	if err := validatePool(nil, &good); err != nil {
		t.Fatalf("good pool refused: %v", err)
	}
	if good.Team != "distribution" || good.Status != "open" {
		t.Fatalf("not normalised: %+v", good)
	}
	for _, bad := range []models.VehiclePool{
		{Team: "distribution", StartsOn: "2026-12-01"},
		{Name: "x", Team: "sales", StartsOn: "2026-12-01"},
		{Name: "x", Team: "logistics"},
		{Name: "x", Team: "logistics", StartsOn: "2026-12-10", EndsOn: "2026-12-01"},
		{Name: "x", Team: "logistics", StartsOn: "2026-12-10", Status: "paused"},
	} {
		b := bad
		if err := validatePool(nil, &b); !errors.Is(err, errInvalidPool) {
			t.Fatalf("pool %+v: err = %v, want errInvalidPool", bad, err)
		}
	}
}

func TestTripForRequest(t *testing.T) {
	req := models.ServiceRequest{
		AssignedVehicleID: "veh", AssignedDriverID: "drv", StartDate: "2026-12-20T00:00:00Z",
		FromLocation: "Kampala depot", Destination: "Jinja", Purpose: "Deliveries", RequesterDept: "Logistics",
		TripKind: "delivery", SourceApp: "logistics", SourceRef: "SHP-2026-0042",
	}
	tr := tripForRequest(req)
	if tr.Date != "2026-12-20" || tr.Kind != "delivery" || tr.VehicleID != "veh" || tr.DriverID != "drv" ||
		tr.StartLocation != "Kampala depot" || tr.EndLocation != "Jinja" || tr.Department != "Logistics" || tr.ID == "" {
		t.Fatalf("trip = %+v", tr)
	}
	if tripForRequest(models.ServiceRequest{}).Kind != "other" {
		t.Fatal("a request without a kind should book an 'other' trip")
	}
}
