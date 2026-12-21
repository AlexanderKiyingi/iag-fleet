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
	if err := applyFuelEntryUnits(&rec); err != nil {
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
	if err := applyFuelEntryUnits(&rec); err != nil {
		t.Fatal(err)
	}
	if rec.Litres != before.Litres || rec.UnitPrice != before.UnitPrice || rec.Odo != before.Odo {
		t.Errorf("record changed: %+v", rec)
	}
	// Explicit L and km are also exact.
	rec.Unit, rec.OdoUnit = "litres", "KM"
	if err := applyFuelEntryUnits(&rec); err != nil || rec.Litres != 40.5 || rec.Odo != 12345.6 {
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
		err := applyFuelEntryUnits(&tc)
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
