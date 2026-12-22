package handlers

import (
	"encoding/json"
	"errors"
	"testing"
)

func patchMap(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal %s: %v", b, err)
	}
	return m
}

func TestConvertPatchEntryUnits(t *testing.T) {
	trip := []EntryUnitSpec{OdoEntryUnits("odometerStart", "odometerEnd")}
	fuel := []EntryUnitSpec{FuelEntryUnits("litres", "unitPrice"), OdoEntryUnits("odo")}

	t.Run("converts only the readings the body carries", func(t *testing.T) {
		out, err := convertPatchEntryUnits([]byte(`{"odometerEnd":100,"odoUnit":"mi","note":"x"}`), trip, nil)
		if err != nil {
			t.Fatal(err)
		}
		m := patchMap(t, out)
		if m["odometerEnd"] != 160.9 {
			t.Fatalf("odometerEnd = %v, want 160.9", m["odometerEnd"])
		}
		if _, ok := m["odometerStart"]; ok {
			t.Fatal("odometerStart must not appear: the stored start is already km")
		}
		if _, ok := m["odoUnit"]; ok {
			t.Fatal("odoUnit must be dropped so BeforeUpdate does not convert the merged record")
		}
		if m["note"] != "x" {
			t.Fatal("other keys must pass through")
		}
	})

	t.Run("a unit with no reading changes nothing stored", func(t *testing.T) {
		out, err := convertPatchEntryUnits([]byte(`{"odoUnit":"mi"}`), trip, nil)
		if err != nil {
			t.Fatal(err)
		}
		if m := patchMap(t, out); len(m) != 0 {
			t.Fatalf("got %v, want an empty patch", m)
		}
	})

	t.Run("gallons convert quantity and price per litre", func(t *testing.T) {
		out, err := convertPatchEntryUnits([]byte(`{"litres":10,"unitPrice":3.785411784,"unit":"gal","odo":5,"odoUnit":"km"}`), fuel, nil)
		if err != nil {
			t.Fatal(err)
		}
		m := patchMap(t, out)
		if m["litres"] != 37.854 || m["unitPrice"] != 1.0 || m["odo"] != 5.0 {
			t.Fatalf("got %v", m)
		}
	})

	t.Run("no unit key leaves the body byte for byte", func(t *testing.T) {
		in := []byte(`{"odometerEnd": 100}`)
		out, err := convertPatchEntryUnits(in, trip, nil)
		if err != nil || string(out) != string(in) {
			t.Fatalf("got %s, %v", out, err)
		}
	})

	t.Run("a wrong unit is refused", func(t *testing.T) {
		for _, body := range []string{`{"odo":1,"odoUnit":"gal"}`, `{"litres":1,"unit":"kg"}`, `{"odo":1,"odoUnit":5}`} {
			if _, err := convertPatchEntryUnits([]byte(body), fuel, nil); !errors.Is(err, errInvalidUnit) {
				t.Fatalf("%s: err = %v, want errInvalidUnit", body, err)
			}
		}
	})
}

// PATCH entry units convert within the family of the record's vehicle, and a
// unit of the other family is refused (an hour meter cannot take miles, an
// electric vehicle cannot take litres).
func TestConvertPatchEntryUnitsByVehicleFamily(t *testing.T) {
	odo := []EntryUnitSpec{OdoEntryUnits("odo")}
	fuel := []EntryUnitSpec{FuelEntryUnits("litres", "unitPrice")}
	hourMeter := &vehicleUnits{Meter: "h", Fuel: "L"}
	electric := &vehicleUnits{Meter: "km", Fuel: "kWh"}

	out, err := convertPatchEntryUnits([]byte(`{"odo":90,"odoUnit":"min"}`), odo, hourMeter)
	if err != nil {
		t.Fatal(err)
	}
	if m := patchMap(t, out); m["odo"] != 1.5 {
		t.Fatalf("90 min on an hour meter = %v h, want 1.5", m["odo"])
	}
	if _, err := convertPatchEntryUnits([]byte(`{"odo":1,"odoUnit":"mi"}`), odo, hourMeter); !errors.Is(err, errInvalidUnit) {
		t.Fatalf("miles on an hour meter: err = %v, want errInvalidUnit", err)
	}

	out, err = convertPatchEntryUnits([]byte(`{"litres":36,"unitPrice":1,"unit":"MJ"}`), fuel, electric)
	if err != nil {
		t.Fatal(err)
	}
	m := patchMap(t, out)
	if v, _ := m["litres"].(float64); v < 9.999 || v > 10.001 {
		t.Fatalf("36 MJ on an EV = %v kWh, want 10", m["litres"])
	}
	if p, _ := m["unitPrice"].(float64); p < 3.599 || p > 3.601 {
		t.Fatalf("price per MJ 1 = %v per kWh, want 3.6", m["unitPrice"])
	}
	if _, err := convertPatchEntryUnits([]byte(`{"litres":1,"unit":"L"}`), fuel, electric); !errors.Is(err, errInvalidUnit) {
		t.Fatalf("litres on an EV: err = %v, want errInvalidUnit", err)
	}
}
