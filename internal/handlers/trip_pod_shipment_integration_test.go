package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/iag/fleet-tool/backend/internal/models"
	fleetstore "github.com/iag/fleet-tool/backend/internal/store"
	"github.com/iag/fleet-tool/backend/internal/testdb"
)

func hookContext() *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	return c
}

// Proof of delivery stays in fleet. A last-mile shipment's POD (the shipment
// itself now lives in iag-logistics-service) names it by shipmentRef, with no
// fleet trip.
func TestIntegration_TripPODShipmentOnlyAndDraftKeepsTripOpen(t *testing.T) {
	pool, cleanup := testdb.Pool(t)
	defer cleanup()
	ctx := context.Background()
	repo := fleetstore.NewRepository(pool)
	res := NewTripPODResource(repo)

	none := models.TripPOD{ReceivedBy: "A"}
	if err := res.BeforeCreate(hookContext(), &none); err == nil {
		t.Fatal("a POD with neither trip nor shipment was accepted")
	}

	shipOnly := models.TripPOD{ID: testID("POD-SHIPONLY"), ShipmentRef: "SHP-9", ReceivedBy: "A", PhotoIDs: models.PhotoIDs{}}
	if err := res.BeforeCreate(hookContext(), &shipOnly); err != nil {
		t.Fatalf("shipment-only POD: %v", err)
	}
	if _, err := repo.TripPODs.Add(ctx, shipOnly); err != nil {
		t.Fatalf("store shipment-only POD (trip_id must be nullable): %v", err)
	}
	got, err := repo.TripPODs.Get(ctx, shipOnly.ID)
	if err != nil || got.ShipmentRef != "SHP-9" || got.TripID != "" {
		t.Fatalf("read back %+v, %v", got, err)
	}

	v := integrationVehicle(testID("VEH-PODDRAFT"), "POD-DRAFT")
	d := integrationDriver(testID("DRV-PODDRAFT"))
	if _, err := repo.Vehicles.Add(ctx, v); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Drivers.Add(ctx, d); err != nil {
		t.Fatal(err)
	}
	trip := models.Trip{ID: testID("TRIP-PODDRAFT"), DriverID: d.ID, VehicleID: v.ID, Date: "2026-12-15",
		StartLocation: "Kampala", EndLocation: "Jinja", Status: "in-progress"}
	if _, err := repo.Trips.Add(ctx, trip); err != nil {
		t.Fatal(err)
	}
	draft := models.TripPOD{ID: testID("POD-DRAFTTRIP"), TripID: trip.ID, ReceivedBy: "B", Status: "draft", PhotoIDs: models.PhotoIDs{}}
	res.AfterCreate(ctx, draft)
	if after, _ := repo.Trips.Get(ctx, trip.ID); after.Status != "in-progress" {
		t.Errorf("a draft POD moved the trip to %q", after.Status)
	}
	draft.Status = "delivered"
	res.AfterCreate(ctx, draft)
	if after, _ := repo.Trips.Get(ctx, trip.ID); after.Status != "completed" {
		t.Errorf("a confirmed POD left the trip %q", after.Status)
	}
}
