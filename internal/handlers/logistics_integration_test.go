package handlers

import (
	"context"
	"errors"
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

// A shipment is Delivered only with a confirmed POD in good condition that
// names it — the same rule the Logistics desk's form applies, held here so a
// direct API call cannot skip it.
func TestIntegration_ShipmentDeliveredNeedsConfirmedPOD(t *testing.T) {
	pool, cleanup := testdb.Pool(t)
	defer cleanup()
	ctx := context.Background()
	repo := fleetstore.NewRepository(pool)
	res := NewShipmentResource(repo)

	s := models.Shipment{ID: testID("SHP-GATE"), Reference: "SHP-GATE-1", Customer: "Café Javas",
		FromLocation: "Kampala", ToLocation: "Jinja", Status: "In transit"}
	if err := res.BeforeCreate(hookContext(), &s); err != nil {
		t.Fatalf("create in transit: %v", err)
	}
	if s.TrackingCode == "" {
		t.Fatal("tracking code was not minted")
	}
	if _, err := repo.Shipments.Add(ctx, s); err != nil {
		t.Fatalf("add: %v", err)
	}

	s.Status = "delivered" // any casing
	if err := res.BeforeUpdate(hookContext(), &s); !errors.Is(err, errNoConfirmedPOD) {
		t.Fatalf("delivered without a POD: err = %v, want errNoConfirmedPOD", err)
	}

	// A draft POD and a damaged one do not count.
	for i, p := range []models.TripPOD{
		{ShipmentRef: s.Reference, ReceivedBy: "A", Condition: "good", Status: "draft"},
		{ShipmentRef: s.TrackingCode, ReceivedBy: "B", Condition: "damaged", Status: "delivered"},
	} {
		p.ID = testID("POD-GATE-" + string(rune('A'+i)))
		p.PhotoIDs = models.PhotoIDs{}
		if _, err := repo.TripPODs.Add(ctx, p); err != nil {
			t.Fatalf("seed POD %d: %v", i, err)
		}
	}
	s.Status = "Delivered"
	if err := res.BeforeUpdate(hookContext(), &s); !errors.Is(err, errNoConfirmedPOD) {
		t.Fatalf("delivered with only draft/damaged PODs: err = %v, want errNoConfirmedPOD", err)
	}

	// A confirmed, good POD against the tracking code closes it.
	ok := models.TripPOD{ID: testID("POD-GATE-OK"), ShipmentRef: s.TrackingCode, ReceivedBy: "C",
		Condition: "good", Status: "delivered", PhotoIDs: models.PhotoIDs{}}
	if _, err := repo.TripPODs.Add(ctx, ok); err != nil {
		t.Fatalf("seed confirmed POD: %v", err)
	}
	s.Status = "Delivered"
	if err := res.BeforeUpdate(hookContext(), &s); err != nil {
		t.Fatalf("delivered with a confirmed POD: %v", err)
	}
	if s.Status != "Delivered" || s.DeliveredDate == "" {
		t.Errorf("status %q deliveredDate %q, want Delivered and today", s.Status, s.DeliveredDate)
	}
}

func TestShipmentRejectsCorridorAndUnknownStatus(t *testing.T) {
	res := NewShipmentResource(&fleetstore.Repository{})
	for _, s := range []models.Shipment{
		{Customer: "X", Kind: "Corridor"},
		{Customer: "X", Status: "Teleported"},
		{Status: "Draft"},
	} {
		s := s
		if err := res.BeforeCreate(hookContext(), &s); err == nil {
			t.Errorf("accepted %+v", s)
		}
	}
}

// A carrier's delivery has no Fleet trip: a POD needs a trip or a shipment,
// and only a confirmed one completes its trip.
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

func TestIntegration_LogisticsRecordsRoundTrip(t *testing.T) {
	pool, cleanup := testdb.Pool(t)
	defer cleanup()
	ctx := context.Background()
	repo := fleetstore.NewRepository(pool)

	w, km := 120.5, 160.0
	s := models.Shipment{ID: testID("SHP-RT"), Reference: "SHP-RT", Customer: "Kakira", FromLocation: "Jinja",
		ToLocation: "Kampala", Vehicle: "UBK 123A", WeightKg: &w, Status: "Draft", ETA: "2026-12-20"}
	if _, err := repo.Shipments.Add(ctx, s); err != nil {
		t.Fatalf("shipment: %v", err)
	}
	got, err := repo.Shipments.Get(ctx, s.ID)
	if err != nil || got.Vehicle != "UBK 123A" || got.WeightKg == nil || *got.WeightKg != w || got.ETA != "2026-12-20" {
		t.Fatalf("shipment read back %+v, %v", got, err)
	}

	if _, err := repo.NamedRoutes.Add(ctx, models.NamedRoute{ID: testID("RTE-RT"), Name: "Jinja run", DistanceKm: &km, Status: "Active"}); err != nil {
		t.Fatalf("route: %v", err)
	}
	if _, err := repo.LaneRates.Add(ctx, models.LaneRate{ID: testID("RATE-RT"), FromLocation: "Mombasa", ToLocation: "Kampala",
		BaseCharge: 2400000, PerTonne: 160000, FuelSurchargePct: 6, BorderFee: 350000, CrossBorder: true, Currency: "UGX", Status: "Active"}); err != nil {
		t.Fatalf("lane rate: %v", err)
	}

	docs := NewShipmentDocumentResource(repo)
	doc := models.ShipmentDocument{ID: testID("SDOC-RT"), ShipmentRef: "SHP-RT", Name: "Customs entry", Status: "Query"}
	if err := docs.BeforeCreate(hookContext(), &doc); err != nil || doc.Status != "query" {
		t.Fatalf("document status %q, %v", doc.Status, err)
	}
	if _, err := repo.ShipmentDocuments.Add(ctx, doc); err != nil {
		t.Fatalf("document: %v", err)
	}
	dup := models.ShipmentDocument{ID: testID("SDOC-RT2"), ShipmentRef: "SHP-RT", Name: "customs ENTRY", Status: "missing"}
	if _, err := repo.ShipmentDocuments.Add(ctx, dup); err == nil {
		t.Error("a second row for the same paper on the same shipment was accepted")
	}

	notes := NewRecordNoteResource(repo)
	n := models.RecordNote{ID: testID("NOTE-RT"), SubjectType: "Shipment", SubjectKey: "SHP-RT", Body: "Called the receiver", Author: "forged@x"}
	if err := notes.BeforeCreate(hookContext(), &n); err != nil {
		t.Fatalf("note: %v", err)
	}
	if n.Author == "forged@x" || n.SubjectType != "shipment" {
		t.Errorf("note author %q subject %q: the author must come from the session", n.Author, n.SubjectType)
	}
}
