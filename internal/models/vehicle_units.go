package models

import (
	"strings"

	"github.com/alvor-technologies/iag-platform-go/uom"
)

// A vehicle reads its meter in one family and its fuel in one family, both
// chosen from Finance's unit catalogue:
//
//	meter: length (km, mi: an odometer)      or time   (h: an hour meter)
//	fuel:  volume (L, gal: a tank)           or energy (kWh: a battery)
//
// Whatever unit a vehicle shows, stored figures use the family's base unit, so
// two vehicles of the same family always add up and two of different families
// never do:
//
//	length -> km    time -> h    volume -> L    energy -> kWh
//
// The same columns hold the figure of either family (vehicles.odo, a fuel
// record's litres, a PM schedule's interval_km / next_due_km); the vehicle's
// own unit says which one it is. Anything that adds figures across vehicles
// must group by family or leave the other family out.

// Base units stored for each family.
const (
	BaseDistance = "km"
	BaseHours    = "h"
	BaseVolume   = "L"
	BaseEnergy   = "kWh"
)

// MeterFamilies and FuelFamilies are the families a vehicle may use.
var (
	MeterFamilies = []uom.Family{uom.Length, uom.Time}
	FuelFamilies  = []uom.Family{uom.Volume, uom.Energy}
)

// BaseOf returns the unit stored for a family ("" when the family has none).
func BaseOf(f uom.Family) string {
	switch f {
	case uom.Length:
		return BaseDistance
	case uom.Time:
		return BaseHours
	case uom.Volume:
		return BaseVolume
	case uom.Energy:
		return BaseEnergy
	}
	return ""
}

// unitFamily returns the family of a unit label, or "" when unknown.
func unitFamily(label string) uom.Family {
	u, ok := uom.Default().Lookup(label)
	if !ok {
		return ""
	}
	return u.Family
}

// MeterFamily is the family of the vehicle's meter (an empty unit is km).
func (v Vehicle) MeterFamily() uom.Family { return MeterFamilyOf(v.MeterUnit) }

// FuelFamily is the family of the vehicle's fuel (an empty unit is L).
func (v Vehicle) FuelFamily() uom.Family { return FuelFamilyOf(v.FuelUnit) }

// MeterFamilyOf is MeterFamily for a bare unit label.
func MeterFamilyOf(unit string) uom.Family {
	if strings.TrimSpace(unit) == "" {
		return uom.Length
	}
	return unitFamily(unit)
}

// FuelFamilyOf is FuelFamily for a bare unit label.
func FuelFamilyOf(unit string) uom.Family {
	if strings.TrimSpace(unit) == "" {
		return uom.Volume
	}
	return unitFamily(unit)
}

// MeterBase is the unit the vehicle's odo, intervals and next-due are stored in.
func (v Vehicle) MeterBase() string {
	if b := BaseOf(v.MeterFamily()); b != "" {
		return b
	}
	return BaseDistance
}

// FuelBase is the unit the vehicle's fuel figures are stored in.
func (v Vehicle) FuelBase() string {
	if b := BaseOf(v.FuelFamily()); b != "" {
		return b
	}
	return BaseVolume
}

// TracksDistance is true for a vehicle with an odometer (km, mi).
func (v Vehicle) TracksDistance() bool { return v.MeterFamily() == uom.Length }

// BurnsVolume is true for a vehicle fuelled by volume (L, gal).
func (v Vehicle) BurnsVolume() bool { return v.FuelFamily() == uom.Volume }
