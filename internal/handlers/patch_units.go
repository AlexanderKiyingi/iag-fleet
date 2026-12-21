package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/alvor-technologies/iag-platform-go/uom"
)

// EntryUnitSpec names an entry-only unit field on a record and the stored
// values it applies to. Stored values are always in Base (km, L); a value typed
// in Alt (mi, gal) is converted on the way in.
//
// PATCH merges the body into the stored record before BeforeUpdate runs, so a
// unit converted in BeforeUpdate would also be applied to stored values the
// caller did not send (a unit-only PATCH, or a trip PATCH carrying only a new
// end reading, would rescale readings already in km). convertPatchEntryUnits
// therefore converts only the values present in the PATCH body, before the
// merge, and drops the unit key, so BeforeUpdate sees no unit.
type EntryUnitSpec struct {
	UnitKey string   // e.g. "odoUnit"
	Base    string   // stored unit, e.g. "km"
	Alt     string   // other accepted unit, e.g. "mi"
	Values  []string // stored values in Base, e.g. "odo"
	Places  int      // rounding for Values
	PerUnit []string // prices per Base unit, e.g. "unitPrice" (divided by the factor)
}

// OdoEntryUnits is the odoUnit field (km | mi) over the given reading keys.
func OdoEntryUnits(values ...string) EntryUnitSpec {
	return EntryUnitSpec{UnitKey: "odoUnit", Base: unitKm, Alt: unitMi, Values: values, Places: 1}
}

// FuelEntryUnits is the unit field (L | gal) over a quantity and its per-unit price.
func FuelEntryUnits(value, price string) EntryUnitSpec {
	return EntryUnitSpec{UnitKey: "unit", Base: unitL, Alt: unitGal, Values: []string{value}, Places: 3, PerUnit: []string{price}}
}

// convertPatchEntryUnits rewrites a PATCH body so values typed in an Alt unit
// are in the Base unit, converting only the keys the body carries, and removes
// the unit keys. Bodies without any unit key come back unchanged.
func convertPatchEntryUnits(patch []byte, specs []EntryUnitSpec) ([]byte, error) {
	if len(specs) == 0 {
		return patch, nil
	}
	dec := json.NewDecoder(bytes.NewReader(patch))
	dec.UseNumber()
	var body map[string]any
	if err := dec.Decode(&body); err != nil {
		return patch, nil // not an object: the merge reports it
	}
	changed := false
	cat := uom.Default()
	for _, s := range specs {
		raw, ok := body[s.UnitKey]
		if !ok {
			continue
		}
		delete(body, s.UnitKey)
		changed = true
		str, isStr := raw.(string)
		if raw != nil && !isStr {
			return nil, fmt.Errorf("%w: %s must be a string", errInvalidUnit, s.UnitKey)
		}
		u, err := normaliseUnit(str, s.Base, s.Alt)
		if err != nil {
			return nil, err
		}
		if u != s.Alt {
			continue
		}
		factor, err := cat.ConvertValue(1, s.Alt, s.Base)
		if err != nil || factor <= 0 {
			return nil, fmt.Errorf("%w: %s cannot be converted to %s", errInvalidUnit, s.Alt, s.Base)
		}
		for _, k := range s.Values {
			if v, ok := numberAt(body, k); ok {
				conv, err := cat.ConvertValue(v, s.Alt, s.Base)
				if err != nil {
					return nil, fmt.Errorf("%w: %v", errInvalidUnit, err)
				}
				body[k] = uom.Round(conv, s.Places)
			}
		}
		for _, k := range s.PerUnit {
			if v, ok := numberAt(body, k); ok {
				body[k] = uom.Round(v/factor, 4)
			}
		}
	}
	if !changed {
		return patch, nil
	}
	return json.Marshal(body)
}

// numberAt reads a numeric body value; null, absent and non-numbers are skipped
// (the merge and validation report bad types as they always have).
func numberAt(body map[string]any, key string) (float64, bool) {
	n, ok := body[key].(json.Number)
	if !ok {
		return 0, false
	}
	f, err := n.Float64()
	return f, err == nil
}
