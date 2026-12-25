package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/alvor-technologies/iag-platform-go/uom"
	"github.com/iag/fleet-tool/backend/internal/store"
)

// EntryUnitSpec names an entry-only unit field on a record and the stored
// values it applies to. Stored values are always in the base unit of the
// vehicle's family (km or h, L or kWh); a value typed in another unit of that
// family (mi, gal, MJ) is converted on the way in. A unit of the wrong family
// for the record's vehicle is refused.
//
// PATCH merges the body into the stored record before BeforeUpdate runs, so a
// unit converted in BeforeUpdate would also be applied to stored values the
// caller did not send (a unit-only PATCH, or a trip PATCH carrying only a new
// end reading, would rescale readings already stored). convertPatchEntryUnits
// therefore converts only the values present in the PATCH body, before the
// merge, and drops the unit key, so BeforeUpdate sees no unit.
type EntryUnitSpec struct {
	UnitKey string   // e.g. "odoUnit"
	Role    unitRole // meter reading or fuel quantity
	Values  []string // stored values in the base unit, e.g. "odo"
	PerUnit []string // prices per base unit, e.g. "unitPrice" (divided by the factor)
}

// OdoEntryUnits is the odoUnit field (any length or time unit) over the given
// reading keys.
func OdoEntryUnits(values ...string) EntryUnitSpec {
	return EntryUnitSpec{UnitKey: "odoUnit", Role: roleMeter, Values: values}
}

// FuelEntryUnits is the unit field (any volume or energy unit) over a quantity
// and its per-unit price.
func FuelEntryUnits(value, price string) EntryUnitSpec {
	return EntryUnitSpec{UnitKey: "unit", Role: roleFuel, Values: []string{value}, PerUnit: []string{price}}
}

// convertPatchEntryUnits rewrites a PATCH body so values typed in another unit
// are in the stored base unit, converting only the keys the body carries, and
// removes the unit keys. vu is the units of the record's vehicle (nil: no
// vehicle to check against). Bodies without any unit key come back unchanged.
func convertPatchEntryUnits(patch []byte, specs []EntryUnitSpec, vu *vehicleUnits) ([]byte, error) {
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
		base, factor, conv, err := entryFactor(s.Role, str, vu)
		if err != nil {
			return nil, err
		}
		if !conv || factor == 1 {
			continue
		}
		for _, k := range s.Values {
			if v, ok := numberAt(body, k); ok {
				body[k] = uom.Round(v*factor, placesFor(base))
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

// vehicleIDOf finds the vehicle a PATCH is about: the one in the body, else
// the one on the stored record.
func vehicleIDOf(patch []byte, stored any) string {
	var in struct {
		VehicleID *string `json:"vehicleId"`
	}
	if json.Unmarshal(patch, &in) == nil && in.VehicleID != nil {
		return *in.VehicleID
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return ""
	}
	in.VehicleID = nil
	_ = json.Unmarshal(raw, &in)
	if in.VehicleID != nil {
		return *in.VehicleID
	}
	return ""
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

// unitsIfTyped looks up the record's vehicle only when the body carries an
// entry unit, so an ordinary PATCH costs no extra query.
func unitsIfTyped(ctx context.Context, repo *store.Repository, specs []EntryUnitSpec, patch []byte, stored any) *vehicleUnits {
	if len(specs) == 0 {
		return nil
	}
	var body map[string]json.RawMessage
	if json.Unmarshal(patch, &body) != nil {
		return nil
	}
	typed := false
	for _, s := range specs {
		if _, ok := body[s.UnitKey]; ok {
			typed = true
		}
	}
	if !typed {
		return nil
	}
	return lookupVehicleUnits(ctx, repo, vehicleIDOf(patch, stored))
}
