package handlers

import (
	"errors"
	"math"
	"testing"

	"github.com/iag/fleet-tool/backend/internal/models"
)

func near(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

func TestApplyFuelEntryUnits_GallonsAndMiles(t *testing.T) {
	rec := models.FuelRecord{Litres: 10, UnitPrice: 3.785411784 * 2, Total: 75.71, Odo: 100, Unit: "gal", OdoUnit: "miles"}
	if err := applyFuelEntryUnits(&rec, nil); err != nil {
		t.Fatal(err)
	}
	if !near(rec.Litres, 37.854, 0.0006) {
		t.Errorf("litres = %v, want 37.854", rec.Litres)
	}
	if !near(rec.UnitPrice, 2, 0.0001) {
		t.Errorf("price per litre = %v, want 2", rec.UnitPrice)
	}
	if !near(rec.Odo, 160.9, 0.06) {
		t.Errorf("odo = %v km, want 160.9", rec.Odo)
	}
	if rec.Unit != "" || rec.OdoUnit != "" {
		t.Errorf("entry units must be cleared, got %q %q", rec.Unit, rec.OdoUnit)
	}
	// Litres x price now agrees with the typed total.
	if err := validateFuelValues(&rec); err != nil {
		t.Errorf("converted record fails validation: %v", err)
	}
}

func TestApplyFuelEntryUnits_NoUnitIsUntouched(t *testing.T) {
	rec := models.FuelRecord{Litres: 40.5, UnitPrice: 5000, Odo: 12345.6}
	before := rec
	if err := applyFuelEntryUnits(&rec, nil); err != nil {
		t.Fatal(err)
	}
	if rec.Litres != before.Litres || rec.UnitPrice != before.UnitPrice || rec.Odo != before.Odo {
		t.Errorf("record changed: %+v", rec)
	}
	// Explicit L and km are also exact.
	rec.Unit, rec.OdoUnit = "litres", "KM"
	if err := applyFuelEntryUnits(&rec, nil); err != nil || rec.Litres != 40.5 || rec.Odo != 12345.6 {
		t.Errorf("L/km changed the value: %+v %v", rec, err)
	}
}

func TestApplyFuelEntryUnits_Rejects(t *testing.T) {
	for _, tc := range []models.FuelRecord{
		{Litres: 1, Unit: "kg"},       // not a volume the vehicle takes
		{Litres: 1, Unit: "bananas"},  // unknown
		{Odo: 1, OdoUnit: "L"},        // volume as distance
		{Odo: 1, OdoUnit: "furlongs"}, // unknown
	} {
		err := applyFuelEntryUnits(&tc, nil)
		if !errors.Is(err, errInvalidUnit) {
			t.Errorf("%+v: err = %v, want errInvalidUnit", tc, err)
		}
	}
}

func TestNormaliseUnit(t *testing.T) {
	for in, want := range map[string]string{"": "", "litres": "L", "L": "L", "Gal": "gal", "mi": "mi", "miles": "mi"} {
		allowed := []string{"L", "gal", "mi", "km"}
		got, err := normaliseUnit(in, allowed...)
		if err != nil || got != want {
			t.Errorf("normaliseUnit(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestParseFuelLevelUnit(t *testing.T) {
	s := func(v string) *string { return &v }
	for _, tc := range []struct {
		in   *string
		want string
		bad  bool
	}{
		{nil, "", false}, {s(""), "", false}, {s("%"), "pct", false}, {s("pct"), "pct", false},
		{s("L"), "L", false}, {s("litres"), "L", false}, {s("gal"), "", true}, {s("xx"), "", true},
	} {
		got, err := parseFuelLevelUnit(tc.in)
		if (err != nil) != tc.bad || got != tc.want {
			t.Errorf("parseFuelLevelUnit(%v) = %q, %v", tc.in, got, err)
		}
	}
}

func TestNormalisePartUom(t *testing.T) {
	if got := normalisePartUom("KGS"); got != "kg" {
		t.Errorf("KGS -> %q", got)
	}
	if got := normalisePartUom("drum of 20"); got != "drum of 20" {
		t.Errorf("free text changed: %q", got)
	}
	if got := fmtQty(2.5); got != "2.5" {
		t.Errorf("fmtQty = %q", got)
	}
	if got := fmtQty(12); got != "12" {
		t.Errorf("fmtQty = %q", got)
	}
}

func TestApplyServiceEntryUnits(t *testing.T) {
	m := models.MaintenanceItem{Odo: 100, OdoUnit: "mi"}
	if err := applyServiceEntryUnits(&m, nil); err != nil || !near(m.Odo, 160.9, 0.06) || m.OdoUnit != "" {
		t.Errorf("miles: %+v %v", m, err)
	}
	m = models.MaintenanceItem{Odo: 12345.6}
	if err := applyServiceEntryUnits(&m, nil); err != nil || m.Odo != 12345.6 {
		t.Errorf("no unit changed the value: %+v %v", m, err)
	}
	m = models.MaintenanceItem{Odo: 5, OdoUnit: "km"}
	if err := applyServiceEntryUnits(&m, nil); err != nil || m.Odo != 5 {
		t.Errorf("km changed the value: %+v %v", m, err)
	}
	for _, bad := range []string{"L", "gal", "furlongs"} {
		m = models.MaintenanceItem{Odo: 1, OdoUnit: bad}
		if err := applyServiceEntryUnits(&m, nil); !errors.Is(err, errInvalidUnit) {
			t.Errorf("%q: err = %v, want errInvalidUnit", bad, err)
		}
	}
}

func TestApplyTripEntryUnits(t *testing.T) {
	s, e := 100.0, 150.0
	tr := models.Trip{OdometerStart: &s, OdometerEnd: &e, OdoUnit: "miles"}
	if err := applyTripEntryUnits(&tr, nil); err != nil {
		t.Fatal(err)
	}
	if !near(*tr.OdometerStart, 160.9, 0.06) || !near(*tr.OdometerEnd, 241.4, 0.06) || tr.OdoUnit != "" {
		t.Errorf("miles: %v %v %q", *tr.OdometerStart, *tr.OdometerEnd, tr.OdoUnit)
	}
	// Missing readings stay missing; no unit leaves them alone.
	tr = models.Trip{OdometerEnd: &e, OdoUnit: "mi"}
	if err := applyTripEntryUnits(&tr, nil); err != nil || tr.OdometerStart != nil {
		t.Errorf("nil start: %+v %v", tr, err)
	}
	e = 150
	tr = models.Trip{OdometerEnd: &e}
	if err := applyTripEntryUnits(&tr, nil); err != nil || *tr.OdometerEnd != 150 {
		t.Errorf("no unit: %v", err)
	}
	tr = models.Trip{OdoUnit: "gal"}
	if err := applyTripEntryUnits(&tr, nil); !errors.Is(err, errInvalidUnit) {
		t.Errorf("gal as odometer: %v", err)
	}
}

func TestApplyFuelRequestEntryUnits(t *testing.T) {
	r := models.FuelRequest{RequestedLitres: 10, EstUnitPrice: 3.785411784 * 2, Unit: "gal"}
	if err := applyFuelRequestEntryUnits(&r, nil); err != nil {
		t.Fatal(err)
	}
	if !near(r.RequestedLitres, 37.854, 0.0006) || !near(r.EstUnitPrice, 2, 0.0001) || r.Unit != "" {
		t.Errorf("gallons: %+v", r)
	}
	r = models.FuelRequest{RequestedLitres: 40.5, EstUnitPrice: 5000}
	if err := applyFuelRequestEntryUnits(&r, nil); err != nil || r.RequestedLitres != 40.5 || r.EstUnitPrice != 5000 {
		t.Errorf("no unit: %+v %v", r, err)
	}
	for _, bad := range []string{"kg", "mi", "bananas"} {
		r = models.FuelRequest{RequestedLitres: 1, Unit: bad}
		if err := applyFuelRequestEntryUnits(&r, nil); !errors.Is(err, errInvalidUnit) {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}

func TestApplyFuelRequestEntryUnitsOdometer(t *testing.T) {
	r := models.FuelRequest{RequestedLitres: 10, Odo: 100, OdoUnit: "mi"}
	if err := applyFuelRequestEntryUnits(&r, nil); err != nil || !near(r.Odo, 160.9, 0.06) || r.OdoUnit != "" {
		t.Errorf("miles: %+v %v", r, err)
	}
	r = models.FuelRequest{RequestedLitres: 10, Odo: 45210}
	if err := applyFuelRequestEntryUnits(&r, nil); err != nil || r.Odo != 45210 {
		t.Errorf("km by default: %+v %v", r, err)
	}
	r = models.FuelRequest{RequestedLitres: 10, Odo: 1, OdoUnit: "gal"}
	if err := applyFuelRequestEntryUnits(&r, nil); !errors.Is(err, errInvalidUnit) {
		t.Errorf("gal as an odometer unit: %v", err)
	}
	// An hour-meter vehicle reports its reading in hours; 90 min is 1.5 h and
	// a distance unit is refused.
	r = models.FuelRequest{RequestedLitres: 10, Odo: 90, OdoUnit: "min"}
	if err := applyFuelRequestEntryUnits(&r, hourVehicle); err != nil || !near(r.Odo, 1.5, 0.001) {
		t.Errorf("minutes on an hour meter: %+v %v", r, err)
	}
	r = models.FuelRequest{RequestedLitres: 10, Odo: 100, OdoUnit: "mi"}
	if err := applyFuelRequestEntryUnits(&r, hourVehicle); !errors.Is(err, errInvalidUnit) {
		t.Errorf("miles on an hour meter: %v", err)
	}
}

func TestInspectionUnitsHook(t *testing.T) {
	v := models.VehicleInspection{Odo: 100, OdoUnit: "mi"}
	if err := InspectionUnitsHook(nil)(nil, &v); err != nil || !near(v.Odo, 160.9, 0.06) || v.OdoUnit != "" {
		t.Errorf("miles: %+v %v", v, err)
	}
	v = models.VehicleInspection{Odo: 100, OdoUnit: "gal"}
	if err := InspectionUnitsHook(nil)(nil, &v); !errors.Is(err, errInvalidUnit) {
		t.Errorf("gal: %v", err)
	}
}
