package handlers

import (
	"errors"
	"testing"

	"github.com/alvor-technologies/iag-platform-go/uom"

	"github.com/iag/fleet-tool/backend/internal/models"
)

var (
	distanceVehicle = &vehicleUnits{Meter: "km", Fuel: "L"}
	hourVehicle     = &vehicleUnits{Meter: "h", Fuel: "L"}
	electricVehicle = &vehicleUnits{Meter: "km", Fuel: "kWh"}
)

func TestEntryUnits_HourMeterStoresHours(t *testing.T) {
	// 90 minutes typed on an hour-meter vehicle is 1.5 h.
	m := models.MaintenanceItem{Odo: 90, OdoUnit: "min"}
	if err := applyServiceEntryUnits(&m, hourVehicle); err != nil || !near(m.Odo, 1.5, 0.001) {
		t.Fatalf("min -> h: %+v %v", m, err)
	}
	// hours typed as hours are unchanged.
	m = models.MaintenanceItem{Odo: 1200, OdoUnit: "h"}
	if err := applyServiceEntryUnits(&m, hourVehicle); err != nil || m.Odo != 1200 {
		t.Fatalf("h: %+v %v", m, err)
	}
	// miles on a distance vehicle still become km.
	m = models.MaintenanceItem{Odo: 100, OdoUnit: "mi"}
	if err := applyServiceEntryUnits(&m, distanceVehicle); err != nil || !near(m.Odo, 160.9, 0.06) {
		t.Fatalf("mi: %+v %v", m, err)
	}
}

func TestEntryUnits_FamilyMismatchIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"km on an hour meter", applyServiceEntryUnits(&models.MaintenanceItem{Odo: 1, OdoUnit: "km"}, hourVehicle)},
		{"mi on an hour meter", applyServiceEntryUnits(&models.MaintenanceItem{Odo: 1, OdoUnit: "mi"}, hourVehicle)},
		{"h on an odometer", applyServiceEntryUnits(&models.MaintenanceItem{Odo: 1, OdoUnit: "h"}, distanceVehicle)},
		{"kWh on a tank", applyFuelEntryUnits(&models.FuelRecord{Litres: 1, Unit: "kWh"}, distanceVehicle)},
		{"gal on a battery", applyFuelEntryUnits(&models.FuelRecord{Litres: 1, Unit: "gal"}, electricVehicle)},
		{"L on a battery", applyFuelRequestEntryUnits(&models.FuelRequest{RequestedLitres: 1, Unit: "L"}, electricVehicle)},
		{"hours as a fuel", applyFuelEntryUnits(&models.FuelRecord{Litres: 1, Unit: "h"}, nil)},
		{"kg as a meter", applyServiceEntryUnits(&models.MaintenanceItem{Odo: 1, OdoUnit: "kg"}, nil)},
	} {
		if !errors.Is(tc.err, errInvalidUnit) {
			t.Errorf("%s: err = %v, want errInvalidUnit", tc.name, tc.err)
		}
	}
}

func TestEntryUnits_EnergyStoresKWh(t *testing.T) {
	// 36 MJ is 10 kWh; the price per MJ becomes a price per kWh.
	rec := models.FuelRecord{Litres: 36, UnitPrice: 100, Unit: "MJ"}
	if err := applyFuelEntryUnits(&rec, electricVehicle); err != nil {
		t.Fatal(err)
	}
	if !near(rec.Litres, 10, 0.001) || !near(rec.UnitPrice, 360, 0.01) || rec.Unit != "" {
		t.Errorf("MJ: %+v", rec)
	}
	// kWh typed as kWh on a battery vehicle is exact.
	rec = models.FuelRecord{Litres: 42.5, UnitPrice: 700, Unit: "kWh"}
	if err := applyFuelEntryUnits(&rec, electricVehicle); err != nil || rec.Litres != 42.5 || rec.UnitPrice != 700 {
		t.Errorf("kWh: %+v %v", rec, err)
	}
}

func TestEntryUnits_FinanceUnitAppearsWithoutDeploy(t *testing.T) {
	// A length unit Finance adds later (a nautical mile) is usable at once.
	if _, err := catalogueUnit(roleMeter, "nmi"); err == nil {
		t.Skip("nmi already in the built-in list")
	}
	uom.ApplyUnit(uom.Unit{Code: "nmi", Name: "Nautical mile", Symbol: "nmi", Family: uom.Length, ToRef: 1852, Decimals: 2, Active: true})
	m := models.MaintenanceItem{Odo: 10, OdoUnit: "nmi"}
	if err := applyServiceEntryUnits(&m, distanceVehicle); err != nil || !near(m.Odo, 18.52, 0.06) {
		t.Errorf("nmi: %+v %v", m, err)
	}
	// ...and shows in the choices the frontend reads.
	found := false
	for _, u := range unitChoices(uom.Length) {
		if u.Code == "nmi" && near(u.ToBase, 1.852, 0.0001) && u.Base == "km" {
			found = true
		}
	}
	if !found {
		t.Error("nmi missing from choices")
	}
}

func TestUnitChoices(t *testing.T) {
	ch := currentChoices()
	has := func(list []unitChoice, code string) bool {
		for _, u := range list {
			if u.Code == code {
				return true
			}
		}
		return false
	}
	if !has(ch.Distance, "km") || !has(ch.Distance, "mi") || has(ch.Distance, "h") {
		t.Errorf("distance choices: %+v", ch.Distance)
	}
	if !has(ch.Hours, "h") || has(ch.Hours, "km") {
		t.Errorf("hours choices: %+v", ch.Hours)
	}
	if !has(ch.Fuel, "L") || !has(ch.Fuel, "gal") || has(ch.Fuel, "kWh") {
		t.Errorf("fuel choices: %+v", ch.Fuel)
	}
	if !has(ch.Energy, "kWh") || has(ch.Energy, "L") {
		t.Errorf("energy choices: %+v", ch.Energy)
	}
	for _, u := range append(append([]unitChoice{}, ch.Distance...), ch.Energy...) {
		if u.Base == "" || u.ToBase <= 0 {
			t.Errorf("%s has no base factor", u.Code)
		}
	}
}

func TestVehicleFamilies(t *testing.T) {
	v := models.Vehicle{}
	if !v.TracksDistance() || !v.BurnsVolume() || v.MeterBase() != "km" || v.FuelBase() != "L" {
		t.Errorf("empty units must read km and L: %q %q", v.MeterBase(), v.FuelBase())
	}
	v = models.Vehicle{MeterUnit: "h", FuelUnit: "kWh"}
	if v.TracksDistance() || v.BurnsVolume() || v.MeterBase() != "h" || v.FuelBase() != "kWh" {
		t.Errorf("hours/kWh: %q %q", v.MeterBase(), v.FuelBase())
	}
	v = models.Vehicle{MeterUnit: "mi", FuelUnit: "gal"}
	if !v.TracksDistance() || !v.BurnsVolume() || v.MeterBase() != "km" || v.FuelBase() != "L" {
		t.Errorf("mi/gal: %q %q", v.MeterBase(), v.FuelBase())
	}
}

func TestConvertPatchEntryUnits_Family(t *testing.T) {
	trip := []EntryUnitSpec{OdoEntryUnits("odometerEnd")}
	out, err := convertPatchEntryUnits([]byte(`{"odometerEnd":120,"odoUnit":"min"}`), trip, hourVehicle)
	if err != nil {
		t.Fatal(err)
	}
	if m := patchMap(t, out); m["odometerEnd"] != 2.0 {
		t.Errorf("min -> h: %v", m)
	}
	if _, err := convertPatchEntryUnits([]byte(`{"odometerEnd":1,"odoUnit":"km"}`), trip, hourVehicle); !errors.Is(err, errInvalidUnit) {
		t.Errorf("km on hour meter: %v", err)
	}
}
