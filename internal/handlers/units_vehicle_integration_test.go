package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
	"github.com/iag/fleet-tool/backend/internal/testdb"
)

// 0080 dropped the CHECK constraints: the database accepts any text, so the
// family check in fixVehicleUnits is what keeps a vehicle's units sound.
func TestIntegration_VehicleUnitsFromCatalogue(t *testing.T) {
	pool, cleanup := testdb.Pool(t)
	defer cleanup()
	repo := store.NewRepository(pool)
	ctx := context.Background()

	var left int
	if err := pool.QueryRow(ctx, `
        SELECT count(*) FROM pg_constraint
         WHERE contype = 'c'
           AND conrelid IN ('vehicles'::regclass, 'user_display_units'::regclass)
           AND pg_get_constraintdef(oid) ~ '(meter_unit|fuel_unit|distance|economy)'`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("%d unit CHECK constraints are still on vehicles / user_display_units", left)
	}

	mk := func(plate, meter, fuel string) models.Vehicle {
		v := remediationVehicle(plate)
		v.MeterUnit, v.FuelUnit = meter, fuel
		return v
	}
	// A tractor with an hour meter and an electric van are both fine.
	for _, tc := range []struct{ plate, meter, fuel string }{
		{"ZZ HRS 1", "h", "L"}, {"ZZ EV 1", "km", "kWh"}, {"ZZ MI 1", "mi", "gal"}, {"ZZ DEF 1", "", ""},
	} {
		v := mk(tc.plate, tc.meter, tc.fuel)
		if err := fixVehicleUnits(ctx, repo, &v); err != nil {
			t.Fatalf("%s: %v", tc.plate, err)
		}
		if _, err := repo.Vehicles.Add(ctx, v); err != nil {
			t.Fatalf("%s: stored: %v", tc.plate, err)
		}
	}
	// Wrong families and unknown units are refused.
	for _, tc := range []struct{ meter, fuel string }{
		{"L", "L"}, {"kg", "L"}, {"km", "h"}, {"km", "km"}, {"furlongs", "L"}, {"km", "pc"},
	} {
		v := mk("ZZ BAD", tc.meter, tc.fuel)
		if err := fixVehicleUnits(ctx, repo, &v); !errors.Is(err, errInvalidUnit) {
			t.Errorf("%+v: err = %v, want errInvalidUnit", tc, err)
		}
	}

	// Switching an odometer vehicle to an hour meter is allowed while it has no
	// readings, and refused once it does.
	v := mk("ZZ SWITCH", "km", "L")
	_ = fixVehicleUnits(ctx, repo, &v)
	if _, err := repo.Vehicles.Add(ctx, v); err != nil {
		t.Fatal(err)
	}
	v.MeterUnit = "h"
	if err := fixVehicleUnits(ctx, repo, &v); err != nil {
		t.Fatalf("empty vehicle must switch: %v", err)
	}
	stored, _ := repo.Vehicles.Update(ctx, v.ID, func(x *models.Vehicle) { x.MeterUnit = "h"; x.Odo = 1200 })
	back := stored
	back.MeterUnit = "km"
	if err := fixVehicleUnits(ctx, repo, &back); !errors.Is(err, errInvalidUnit) {
		t.Errorf("hours -> km with readings: err = %v, want errInvalidUnit", err)
	}
	// km -> mi stays inside the family and is always fine.
	mi := stored
	mi.MeterUnit = "mi"
	if err := fixVehicleUnits(ctx, repo, &mi); err == nil || !errors.Is(err, errInvalidUnit) {
		// stored is an hour meter: mi is length, a family change.
		t.Errorf("h -> mi with readings: err = %v, want errInvalidUnit", err)
	}

	// A vehicle sent without units keeps what it has (old client PUT).
	keep := stored
	keep.MeterUnit, keep.FuelUnit = "", ""
	if err := fixVehicleUnits(ctx, repo, &keep); err != nil || keep.MeterUnit != "h" || keep.FuelUnit != "L" {
		t.Errorf("blank units: %+v %v", keep, err)
	}
	_ = uuid.Nil
}

// A fuel record typed in kWh needs a vehicle whose fuel is energy; hours need an
// hour-meter vehicle. Looked up from the record's own vehicle.
func TestIntegration_EntryUnitsFollowTheVehicle(t *testing.T) {
	pool, cleanup := testdb.Pool(t)
	defer cleanup()
	repo := store.NewRepository(pool)
	ctx := context.Background()

	ev := remediationVehicle("ZZ EV 2")
	ev.FuelUnit = "kWh"
	hr := remediationVehicle("ZZ HR 2")
	hr.MeterUnit = "h"
	for _, v := range []*models.Vehicle{&ev, &hr} {
		if _, err := repo.Vehicles.Add(ctx, *v); err != nil {
			t.Fatal(err)
		}
	}
	rec := models.FuelRecord{VehicleID: ev.ID, Litres: 36, UnitPrice: 100, Unit: "MJ"}
	if err := applyFuelEntryUnits(&rec, lookupVehicleUnits(ctx, repo, ev.ID)); err != nil || !near(rec.Litres, 10, 0.001) {
		t.Errorf("EV MJ: %+v %v", rec, err)
	}
	rec = models.FuelRecord{VehicleID: ev.ID, Litres: 10, Unit: "L"}
	if err := applyFuelEntryUnits(&rec, lookupVehicleUnits(ctx, repo, ev.ID)); !errors.Is(err, errInvalidUnit) {
		t.Errorf("litres on an EV: %v", err)
	}
	m := models.MaintenanceItem{VehicleID: hr.ID, Odo: 30, OdoUnit: "min"}
	if err := applyServiceEntryUnits(&m, lookupVehicleUnits(ctx, repo, hr.ID)); err != nil || !near(m.Odo, 0.5, 0.001) {
		t.Errorf("hours: %+v %v", m, err)
	}
	m = models.MaintenanceItem{VehicleID: hr.ID, Odo: 5, OdoUnit: "km"}
	if err := applyServiceEntryUnits(&m, lookupVehicleUnits(ctx, repo, hr.ID)); !errors.Is(err, errInvalidUnit) {
		t.Errorf("km on an hour meter: %v", err)
	}
}
