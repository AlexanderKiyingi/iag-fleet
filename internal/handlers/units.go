package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/alvor-technologies/iag-platform-go/uom"
	"github.com/gin-gonic/gin"
	"github.com/iag/fleet-tool/backend/internal/auth"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
)

// Units of measure. Finance owns the unit catalogue (uom.Default() follows it);
// fleet only decides which families a vehicle may use. A vehicle's meter is a
// length unit (odometer) or a time unit (hour meter); its fuel is a volume unit
// (tank) or an energy unit (battery). Stored figures always use the family's
// base unit (km, h, L, kWh; models.BaseOf), whatever unit the vehicle shows. An
// entry may name the unit it was typed in and is converted here, on the way in,
// within the family of the vehicle it belongs to: hours never become km and kWh
// never become litres, so a mismatched family is a 400.

var errInvalidUnit = errors.New("invalid unit")

// vehicleUnits is the pair of units a record's vehicle reads in. A nil
// *vehicleUnits means "no vehicle to check against" (unit tests, records
// without a vehicle): the typed unit is converted within its own family.
type vehicleUnits struct{ Meter, Fuel string }

func unitsOfVehicle(v models.Vehicle) *vehicleUnits {
	return &vehicleUnits{Meter: v.MeterUnit, Fuel: v.FuelUnit}
}

// lookupVehicleUnits reads the vehicle a record belongs to. A missing id or an
// unknown vehicle gives nil (the vehicle reference is validated elsewhere).
func lookupVehicleUnits(ctx context.Context, repo *store.Repository, vehicleID string) *vehicleUnits {
	if repo == nil || vehicleID == "" {
		return nil
	}
	v, err := repo.Vehicles.Get(ctx, vehicleID)
	if err != nil {
		return nil
	}
	return unitsOfVehicle(v)
}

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

// unitRole is what a typed unit is for.
type unitRole int

const (
	roleMeter unitRole = iota // an odometer or hour-meter reading
	roleFuel                  // a fuel or energy quantity
)

func (r unitRole) families() []uom.Family {
	if r == roleMeter {
		return models.MeterFamilies
	}
	return models.FuelFamilies
}

func (r unitRole) what() string {
	if r == roleMeter {
		return "meter reading"
	}
	return "fuel quantity"
}

func inFamilies(f uom.Family, fams []uom.Family) bool {
	for _, x := range fams {
		if x == f {
			return true
		}
	}
	return false
}

// catalogueUnit looks a unit up and checks it can be a vehicle's meter or fuel
// unit: known, fixed factor, and in one of the role's families.
func catalogueUnit(role unitRole, s string) (uom.Unit, error) {
	u, ok := uom.Default().Lookup(s)
	if !ok {
		return uom.Unit{}, fmt.Errorf("%w: %q is not a known unit", errInvalidUnit, s)
	}
	if !inFamilies(u.Family, role.families()) || !u.Convertible() {
		return uom.Unit{}, fmt.Errorf("%w: %s (%s) cannot be used for a %s; use a unit of %v",
			errInvalidUnit, u.Code, u.Family, role.what(), role.families())
	}
	return u, nil
}

// vehicleFamily is the family the vehicle reads for this role.
func (vu *vehicleUnits) family(role unitRole) uom.Family {
	if role == roleMeter {
		return models.MeterFamilyOf(vu.Meter)
	}
	return models.FuelFamilyOf(vu.Fuel)
}

// entryFactor resolves a typed unit for a role: the family's base unit the
// figure is stored in, and how many base units one typed unit is. A typed unit
// of another family than the vehicle's is refused. typed == "" is no
// conversion (ok false): the figure is already in the vehicle's base unit.
func entryFactor(role unitRole, typed string, vu *vehicleUnits) (base string, factor float64, ok bool, err error) {
	if strings.TrimSpace(typed) == "" {
		return "", 1, false, nil
	}
	u, err := catalogueUnit(role, typed)
	if err != nil {
		return "", 0, false, err
	}
	if vu != nil {
		if want := vu.family(role); want != u.Family {
			wantBase := models.BaseOf(want)
			return "", 0, false, fmt.Errorf("%w: this vehicle's %s is in %s; %s is a %s unit, give the figure in %s",
				errInvalidUnit, role.what(), wantBase, u.Code, u.Family, wantBase)
		}
	}
	base = models.BaseOf(u.Family)
	if u.Code == base {
		return base, 1, true, nil
	}
	f, err := uom.Default().ConvertValue(1, u.Code, base)
	if err != nil || f <= 0 {
		return "", 0, false, fmt.Errorf("%w: %s cannot be converted to %s", errInvalidUnit, u.Code, base)
	}
	return base, f, true, nil
}

// placesFor is how many decimals a stored figure of a base unit keeps.
func placesFor(base string) int {
	switch base {
	case models.BaseVolume, models.BaseEnergy:
		return 3
	case models.BaseHours:
		return 2
	}
	return 1
}

// toBase converts a figure typed in `typed` to the base unit of its family.
func toBase(role unitRole, v float64, typed string, vu *vehicleUnits) (float64, error) {
	base, f, ok, err := entryFactor(role, typed, vu)
	if err != nil || !ok || f == 1 {
		return v, err
	}
	return uom.Round(v*f, placesFor(base)), nil
}

// applyFuelEntryUnits converts a fuel record typed in another volume or energy
// unit (gal, MJ) and/or another meter unit (mi, min) to the figures it is
// stored in (L or kWh, km or h) and clears the entry-only fields. Only an
// explicit unit converts: a record sent without one is already in the stored
// units, which keeps every existing client (and a PUT of a stored record)
// exact. The price per unit is converted too, so quantity x unitPrice still
// matches the total.
func applyFuelEntryUnits(rec *models.FuelRecord, vu *vehicleUnits) error {
	base, f, ok, err := entryFactor(roleFuel, rec.Unit, vu)
	if err != nil {
		return err
	}
	if ok && f != 1 {
		rec.Litres = uom.Round(rec.Litres*f, placesFor(base))
		rec.UnitPrice = uom.Round(rec.UnitPrice/f, 4)
	}
	if rec.Odo, err = toBase(roleMeter, rec.Odo, rec.OdoUnit, vu); err != nil {
		return err
	}
	rec.Unit, rec.OdoUnit = "", ""
	return nil
}

// applyServiceEntryUnits converts a service record's meter reading to the
// vehicle's stored unit and clears the entry-only field.
func applyServiceEntryUnits(m *models.MaintenanceItem, vu *vehicleUnits) error {
	v, err := toBase(roleMeter, m.Odo, m.OdoUnit, vu)
	if err != nil {
		return err
	}
	m.Odo, m.OdoUnit = v, ""
	return nil
}

// applyTripEntryUnits converts a trip's start and end readings and clears the
// entry-only field. DistanceKm is the client's own sum of the two and is not
// touched.
func applyTripEntryUnits(t *models.Trip, vu *vehicleUnits) error {
	for _, p := range []*float64{t.OdometerStart, t.OdometerEnd} {
		if p == nil {
			continue
		}
		v, err := toBase(roleMeter, *p, t.OdoUnit, vu)
		if err != nil {
			return err
		}
		*p = v
	}
	if _, _, _, err := entryFactor(roleMeter, t.OdoUnit, vu); err != nil {
		return err
	}
	t.OdoUnit = ""
	return nil
}

// applyPMEntryUnits converts a PM schedule's last-service reading (create and
// PUT; PATCH is converted before the merge, see EntryUnitSpec) and clears the
// entry-only field. Intervals and next-due are never converted: they are
// planning figures in the vehicle's stored meter unit (km or h).
func applyPMEntryUnits(s *models.PMSchedule, vu *vehicleUnits) error {
	if s.LastServiceOdo != nil {
		v, err := toBase(roleMeter, *s.LastServiceOdo, s.OdoUnit, vu)
		if err != nil {
			return err
		}
		s.LastServiceOdo = &v
	} else if _, _, _, err := entryFactor(roleMeter, s.OdoUnit, vu); err != nil {
		return err
	}
	s.OdoUnit = ""
	return nil
}

// applyFuelRequestEntryUnits converts a requested quantity typed in another
// volume/energy unit, with the estimated price per unit converted so quantity x
// price still matches the estimate. No unit means the stored unit.
func applyFuelRequestEntryUnits(r *models.FuelRequest, vu *vehicleUnits) error {
	base, f, ok, err := entryFactor(roleFuel, r.Unit, vu)
	if err != nil {
		return err
	}
	if ok && f != 1 {
		r.RequestedLitres = uom.Round(r.RequestedLitres*f, placesFor(base))
		r.EstUnitPrice = uom.Round(r.EstUnitPrice/f, 4)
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

// fixVehicleUnits validates a vehicle's units against Finance's catalogue and
// fills an empty one from the stored vehicle (an old client's PUT never sends
// them) or the default (km and L) for a new vehicle. The meter must be a length
// or time unit, the fuel a volume or energy unit. A retired unit stays on the
// vehicles that already have it but cannot be newly chosen. Changing a vehicle
// from one family to another (odometer to hour meter, litres to kWh) is refused
// once it holds readings in the old one: its stored figures would change
// meaning.
func fixVehicleUnits(ctx context.Context, repo *store.Repository, v *models.Vehicle) error {
	var stored *models.Vehicle
	if v.ID != "" {
		if s, err := repo.Vehicles.Get(ctx, v.ID); err == nil {
			stored = &s
		}
	}
	pick := func(role unitRole, typed, kept, def string) (string, error) {
		if strings.TrimSpace(typed) == "" {
			if kept != "" {
				return kept, nil
			}
			return def, nil
		}
		u, err := catalogueUnit(role, typed)
		if err != nil {
			return "", err
		}
		if !u.Active && !strings.EqualFold(u.Code, kept) {
			return "", fmt.Errorf("%w: %s has been retired in Finance's unit list", errInvalidUnit, u.Code)
		}
		return u.Code, nil
	}
	var keptM, keptF string
	if stored != nil {
		keptM, keptF = stored.MeterUnit, stored.FuelUnit
	}
	m, err := pick(roleMeter, v.MeterUnit, keptM, models.BaseDistance)
	if err != nil {
		return err
	}
	f, err := pick(roleFuel, v.FuelUnit, keptF, models.BaseVolume)
	if err != nil {
		return err
	}
	if stored != nil {
		if models.MeterFamilyOf(m) != stored.MeterFamily() {
			if stored.Odo > 0 || repo.VehicleHasMeterHistory(ctx, v.ID) {
				return fmt.Errorf("%w: this vehicle already has %s readings; add a new vehicle to track it in %s",
					errInvalidUnit, stored.MeterBase(), models.BaseOf(models.MeterFamilyOf(m)))
			}
		}
		if models.FuelFamilyOf(f) != stored.FuelFamily() {
			if repo.VehicleHasFuelHistory(ctx, v.ID) {
				return fmt.Errorf("%w: this vehicle already has %s fuel records; add a new vehicle to track it in %s",
					errInvalidUnit, stored.FuelBase(), models.BaseOf(models.FuelFamilyOf(f)))
			}
		}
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

// unitChoice is one selectable unit, read from the live catalogue.
type unitChoice struct {
	Code     string  `json:"code"`
	Name     string  `json:"name"`
	Symbol   string  `json:"symbol"`
	Family   string  `json:"family"`
	Decimals int     `json:"decimals"`
	Base     string  `json:"base"`   // the unit figures of this family are stored in
	ToBase   float64 `json:"toBase"` // how many Base one of this unit is (mi -> 1.609344)
}

// unitChoices lists the active, convertible units of the given families.
func unitChoices(fams ...uom.Family) []unitChoice {
	cat := uom.Default()
	out := []unitChoice{}
	for _, u := range cat.Units() {
		if !u.Active || !u.Convertible() || !inFamilies(u.Family, fams) {
			continue
		}
		base := models.BaseOf(u.Family)
		f, err := cat.ConvertValue(1, u.Code, base)
		if err != nil || f <= 0 {
			continue
		}
		sym := u.Symbol
		if sym == "" {
			sym = u.Code
		}
		out = append(out, unitChoice{Code: u.Code, Name: u.Name, Symbol: sym, Family: string(u.Family),
			Decimals: u.Decimals, Base: base, ToBase: f})
	}
	return out
}

type economyChoice struct {
	Code  string `json:"code"`
	Label string `json:"label"`
}

// displayChoices is what one user may pick, and what a vehicle may use.
type displayChoices struct {
	Distance      []unitChoice    `json:"distance"`
	Fuel          []unitChoice    `json:"fuel"`
	Energy        []unitChoice    `json:"energy"`
	Hours         []unitChoice    `json:"hours"`
	Economy       []economyChoice `json:"economy"`
	EnergyEconomy []economyChoice `json:"energyEconomy"`
}

func currentChoices() displayChoices {
	return displayChoices{
		Distance: unitChoices(uom.Length),
		Fuel:     unitChoices(uom.Volume),
		Energy:   unitChoices(uom.Energy),
		Hours:    unitChoices(uom.Time),
		Economy: []economyChoice{
			{"km_per_L", "Distance per volume (km/L)"},
			{"L_per_100km", "Volume per 100 km (L/100 km)"},
			{"mpg", "Miles per gallon (mpg)"},
		},
		EnergyEconomy: []economyChoice{
			{"kWh_per_100km", "kWh per 100 km"},
			{"km_per_kWh", "km per kWh"},
		},
	}
}

type displayUnitsResponse struct {
	store.DisplayUnits
	Choices displayChoices `json:"choices"`
}

// GET /users/me/display-units returns how this user's screens show distance,
// fuel, energy and economy (defaults km, L, kWh, km_per_L, kWh_per_100km), with
// the units they may choose from, read from Finance's catalogue. Stored data
// never changes.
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
	c.JSON(http.StatusOK, displayUnitsResponse{d, currentChoices()})
}

// PUT /users/me/display-units saves the caller's own choice only. Fields left
// out keep the defaults (or, for a user with a saved choice, are re-sent by
// the client from its GET).
func (p *Platform) putDisplayUnits(c *gin.Context) {
	uid, ok := auth.ActorUserKey(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return
	}
	d, err := p.Repo.DisplayUnits.Get(c.Request.Context(), uid)
	if err != nil {
		d = store.DefaultDisplayUnits
	}
	if err := c.ShouldBindJSON(&d); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	if msg := d.Check(); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	if err := p.Repo.DisplayUnits.Put(c.Request.Context(), uid, d); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "save display units"})
		return
	}
	d, _ = p.Repo.DisplayUnits.Get(c.Request.Context(), uid)
	c.JSON(http.StatusOK, displayUnitsResponse{d, currentChoices()})
}

// GET /units lists what a vehicle may use, from Finance's live catalogue: meter
// units (distance and hours) and fuel units (volume and energy), each with the
// unit its figures are stored in and the factor to it. The vehicle form and
// every screen that converts read this instead of carrying a list.
func (p *Platform) getUnits(c *gin.Context) {
	ch := currentChoices()
	c.JSON(http.StatusOK, gin.H{
		"meter":         append(append([]unitChoice{}, ch.Distance...), ch.Hours...),
		"fuel":          append(append([]unitChoice{}, ch.Fuel...), ch.Energy...),
		"economy":       ch.Economy,
		"energyEconomy": ch.EnergyEconomy,
		"bases": gin.H{
			"length": models.BaseDistance, "time": models.BaseHours,
			"volume": models.BaseVolume, "energy": models.BaseEnergy,
		},
		"catalogueAppliedAt": uom.LastApplied(),
	})
}

// MaintenanceUnitsHook is the BeforeCreate/BeforeUpdate step for service
// records: the reading is converted within the family of the record's vehicle.
func MaintenanceUnitsHook(repo *store.Repository) func(*gin.Context, *models.MaintenanceItem) error {
	return func(c *gin.Context, m *models.MaintenanceItem) error {
		return applyServiceEntryUnits(m, lookupVehicleUnits(c.Request.Context(), repo, m.VehicleID))
	}
}

// InspectionUnitsHook is the BeforeCreate/BeforeUpdate step for inspections.
func InspectionUnitsHook(repo *store.Repository) func(*gin.Context, *models.VehicleInspection) error {
	return func(c *gin.Context, v *models.VehicleInspection) error {
		var vu *vehicleUnits
		if c != nil {
			vu = lookupVehicleUnits(c.Request.Context(), repo, v.VehicleID)
		}
		odo, err := toBase(roleMeter, v.Odo, v.OdoUnit, vu)
		if err != nil {
			return err
		}
		v.Odo, v.OdoUnit = odo, ""
		return nil
	}
}
