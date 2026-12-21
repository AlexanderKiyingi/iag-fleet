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
// fuel and economy (defaults km, L, L_per_100km). Stored data never changes.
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
