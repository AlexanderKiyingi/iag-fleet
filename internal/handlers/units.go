package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/alvor-technologies/iag-platform-go/uom"
	"github.com/gin-gonic/gin"
	"github.com/iag/fleet-tool/backend/internal/auth"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
)

// Units of measure (plan phase 8). Fleet stores distance in km and fuel in L
// whatever a vehicle shows; a vehicle's meter_unit / fuel_unit only decide how
// its screens read. An entry may name the unit it was typed in and is converted
// here, on the way in.

var errInvalidUnit = errors.New("invalid unit")

const (
	unitKm  = "km"
	unitMi  = "mi"
	unitL   = "L"
	unitGal = "gal"
)

// normaliseUnit maps a typed unit ("litres", "Miles", "GAL") onto the code and
// checks it is one of allowed. Empty stays empty.
func normaliseUnit(s string, allowed ...string) (string, error) {
	if s == "" {
		return "", nil
	}
	code, ok := uom.Default().Canonical(s)
	if !ok {
		return "", fmt.Errorf("%w: %q is not a known unit", errInvalidUnit, s)
	}
	for _, a := range allowed {
		if code == a {
			return code, nil
		}
	}
	return "", fmt.Errorf("%w: %s is not allowed here; use one of %v", errInvalidUnit, code, allowed)
}

// applyFuelEntryUnits converts a fuel record typed in gallons and/or miles to
// the litres and km it is stored in, then clears the entry-only fields. Only an
// explicit unit converts: a record sent without one is already L and km, which
// keeps every existing client (and a PUT of a stored record) exact. The price
// per unit is converted too, so litres x unitPrice still matches the total.
func applyFuelEntryUnits(rec *models.FuelRecord) error {
	cat := uom.Default()
	fuelUnit, err := normaliseUnit(rec.Unit, unitL, unitGal)
	if err != nil {
		return err
	}
	odoUnit, err := normaliseUnit(rec.OdoUnit, unitKm, unitMi)
	if err != nil {
		return err
	}
	if fuelUnit == unitGal {
		l, err := cat.ConvertValue(rec.Litres, unitGal, unitL)
		if err != nil {
			return fmt.Errorf("%w: %v", errInvalidUnit, err)
		}
		perL, err := cat.ConvertValue(1, unitGal, unitL) // litres in one gallon
		if err != nil || perL <= 0 {
			return fmt.Errorf("%w: gallons cannot be converted", errInvalidUnit)
		}
		rec.Litres = uom.Round(l, 3)
		rec.UnitPrice = uom.Round(rec.UnitPrice/perL, 4)
	}
	if odoUnit == unitMi {
		km, err := cat.ConvertValue(rec.Odo, unitMi, unitKm)
		if err != nil {
			return fmt.Errorf("%w: %v", errInvalidUnit, err)
		}
		rec.Odo = uom.Round(km, 1)
	}
	rec.Unit, rec.OdoUnit = "", ""
	return nil
}

// odoToKm converts a meter reading typed in unit ("" or km, mi) to km.
func odoToKm(v float64, unit string) (float64, error) {
	u, err := normaliseUnit(unit, unitKm, unitMi)
	if err != nil {
		return 0, err
	}
	if u != unitMi {
		return v, nil
	}
	km, err := uom.Default().ConvertValue(v, unitMi, unitKm)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", errInvalidUnit, err)
	}
	return uom.Round(km, 1), nil
}

// applyServiceEntryUnits converts a service record's odometer typed in miles to
// km and clears the entry-only field. No unit means km, as before.
func applyServiceEntryUnits(m *models.MaintenanceItem) error {
	km, err := odoToKm(m.Odo, m.OdoUnit)
	if err != nil {
		return err
	}
	m.Odo, m.OdoUnit = km, ""
	return nil
}

// applyTripEntryUnits converts a trip's start and end readings typed in miles to
// km and clears the entry-only field. DistanceKm is the client's own sum of the
// two, in km, and is not touched.
func applyTripEntryUnits(t *models.Trip) error {
	u, err := normaliseUnit(t.OdoUnit, unitKm, unitMi)
	if err != nil {
		return err
	}
	if u == unitMi {
		for _, p := range []*float64{t.OdometerStart, t.OdometerEnd} {
			if p == nil {
				continue
			}
			if *p, err = odoToKm(*p, u); err != nil {
				return err
			}
		}
	}
	t.OdoUnit = ""
	return nil
}

// applyPMEntryUnits converts a PM schedule's last-service reading typed in miles
// to km (create and PUT; PATCH is converted before the merge, see
// EntryUnitSpec) and clears the entry-only field.
func applyPMEntryUnits(s *models.PMSchedule) error {
	u, err := normaliseUnit(s.OdoUnit, unitKm, unitMi)
	if err != nil {
		return err
	}
	if u == unitMi && s.LastServiceOdo != nil {
		km, err := odoToKm(*s.LastServiceOdo, u)
		if err != nil {
			return err
		}
		s.LastServiceOdo = &km
	}
	s.OdoUnit = ""
	return nil
}

// applyFuelRequestEntryUnits converts requested litres typed in gallons to
// litres, with the estimated price per unit converted to per litre so litres x
// price still matches the estimate. No unit means litres, as before.
func applyFuelRequestEntryUnits(r *models.FuelRequest) error {
	u, err := normaliseUnit(r.Unit, unitL, unitGal)
	if err != nil {
		return err
	}
	if u == unitGal {
		cat := uom.Default()
		l, err := cat.ConvertValue(r.RequestedLitres, unitGal, unitL)
		if err != nil {
			return fmt.Errorf("%w: %v", errInvalidUnit, err)
		}
		perL, err := cat.ConvertValue(1, unitGal, unitL)
		if err != nil || perL <= 0 {
			return fmt.Errorf("%w: gallons cannot be converted", errInvalidUnit)
		}
		r.RequestedLitres = uom.Round(l, 3)
		r.EstUnitPrice = uom.Round(r.EstUnitPrice/perL, 4)
	}
	odoUnit, err := normaliseUnit(r.OdoUnit, unitKm, unitMi)
	if err != nil {
		return err
	}
	if odoUnit == unitMi {
		km, err := uom.Default().ConvertValue(r.Odo, unitMi, unitKm)
		if err != nil {
			return fmt.Errorf("%w: %v", errInvalidUnit, err)
		}
		r.Odo = uom.Round(km, 1)
	}
	r.Unit, r.OdoUnit = "", ""
	return nil
}

// fixVehicleUnits validates a vehicle's display units and fills an empty one
// from the stored vehicle (an old client's PUT never sends them) or the default
// (km and L) for a new vehicle.
func fixVehicleUnits(ctx context.Context, repo *store.Repository, v *models.Vehicle) error {
	m, err := normaliseUnit(v.MeterUnit, unitKm, unitMi)
	if err != nil {
		return err
	}
	f, err := normaliseUnit(v.FuelUnit, unitL, unitGal)
	if err != nil {
		return err
	}
	if (m == "" || f == "") && v.ID != "" {
		if stored, err := repo.Vehicles.Get(ctx, v.ID); err == nil {
			if m == "" {
				m = stored.MeterUnit
			}
			if f == "" {
				f = stored.FuelUnit
			}
		}
	}
	if m == "" {
		m = unitKm
	}
	if f == "" {
		f = unitL
	}
	v.MeterUnit, v.FuelUnit = m, f
	return nil
}

// vehicleUnitsHook is the BeforeCreate/BeforeUpdate step for vehicles.
func vehicleUnitsHook(repo *store.Repository) func(*gin.Context, *models.Vehicle) error {
	return func(c *gin.Context, v *models.Vehicle) error {
		return fixVehicleUnits(c.Request.Context(), repo, v)
	}
}

// normalisePartUom canonicalises a part's unit ("KGS" -> "kg"); text the
// catalogue does not know is kept as typed, as legacy parts carry free text.
func normalisePartUom(s string) string {
	if code, ok := uom.Default().Canonical(s); ok {
		return code
	}
	return s
}

// GET /users/me/display-units returns how this user's screens show distance,
// fuel and economy (defaults km, L, km_per_L). Stored data never changes.
func (p *Platform) getDisplayUnits(c *gin.Context) {
	uid, ok := auth.ActorUserKey(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return
	}
	d, err := p.Repo.DisplayUnits.Get(c.Request.Context(), uid)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "load display units"})
		return
	}
	c.JSON(http.StatusOK, d)
}

// PUT /users/me/display-units saves the caller's own choice only.
func (p *Platform) putDisplayUnits(c *gin.Context) {
	uid, ok := auth.ActorUserKey(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return
	}
	d := store.DefaultDisplayUnits
	if err := c.ShouldBindJSON(&d); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	if !d.Valid() {
		c.JSON(http.StatusBadRequest, gin.H{"error": "distance must be km or mi, fuel L or gal, economy L_per_100km, km_per_L or mpg"})
		return
	}
	if err := p.Repo.DisplayUnits.Put(c.Request.Context(), uid, d); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "save display units"})
		return
	}
	c.JSON(http.StatusOK, d)
}

// MaintenanceUnitsHook is the BeforeCreate/BeforeUpdate step for service records.
func MaintenanceUnitsHook(_ *gin.Context, m *models.MaintenanceItem) error {
	return applyServiceEntryUnits(m)
}

// InspectionUnitsHook is the BeforeCreate/BeforeUpdate step for inspections.
func InspectionUnitsHook(_ *gin.Context, v *models.VehicleInspection) error {
	km, err := odoToKm(v.Odo, v.OdoUnit)
	if err != nil {
		return err
	}
	v.Odo, v.OdoUnit = km, ""
	return nil
}
