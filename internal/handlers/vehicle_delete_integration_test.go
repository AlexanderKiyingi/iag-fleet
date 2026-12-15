package handlers

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/iag/fleet-tool/backend/internal/store"
	"github.com/iag/fleet-tool/backend/internal/testdb"
)

// Only a vehicle with no history can be deleted; one that has been used is
// disposed of, because procurement, finance and DMS hold its id.
func TestIntegration_VehicleDeleteOnlyWithoutHistory(t *testing.T) {
	pool, cleanup := testdb.Pool(t)
	defer cleanup()
	repo := store.NewRepository(pool)
	ctx := context.Background()

	fresh := integrationVehicle(testID("VEH-DEL-NEW"), "DEL-001")
	if _, err := repo.Vehicles.Add(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if err := validateVehicleDeletable(ctx, repo, fresh.ID); err != nil {
		t.Fatalf("a vehicle added by mistake should be deletable: %v", err)
	}

	used := integrationVehicle(testID("VEH-DEL-USED"), "DEL-002")
	if _, err := repo.Vehicles.Add(ctx, used); err != nil {
		t.Fatal(err)
	}
	drv := integrationDriver(testID("DRV-DEL"))
	if _, err := repo.Drivers.Add(ctx, drv); err != nil {
		t.Fatal(err)
	}
	// A finished journey: not live, but history.
	if _, err := repo.JMPs.Add(ctx, integrationJMP(testID("JMP-DEL"), used.ID, drv.ID, "2026-01-01", "2026-01-02", "completed")); err != nil {
		t.Fatal(err)
	}
	err := validateVehicleDeletable(ctx, repo, used.ID)
	if !errors.Is(err, errVehicleHasHistory) || !strings.Contains(err.Error(), "journeys") || !strings.Contains(err.Error(), "lifecycle") {
		t.Fatalf("err = %v, want a history refusal naming journeys and the lifecycle route", err)
	}
}
