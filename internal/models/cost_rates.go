package models

// VehicleCostRate prices vehicle use for charging departments (0075):
// a trip costs distance x PerKm + days x PerDay. CategoryID empty is the
// default rate for vehicles whose category has none. Closed, not deleted.
type VehicleCostRate struct {
	ID         string  `json:"id"                   db:"id" dbcast:"uuid"`
	Name       string  `json:"name"                 db:"name"`
	CategoryID string  `json:"categoryId,omitempty" db:"category_id" dbcast:"uuid"`
	PerKm      float64 `json:"perKm"                db:"per_km"`
	PerDay     float64 `json:"perDay"               db:"per_day"`
	Currency   string  `json:"currency"             db:"currency"`
	StartsOn   string  `json:"startsOn"             db:"starts_on" dbcast:"date"`
	EndsOn     string  `json:"endsOn,omitempty"     db:"ends_on"   dbcast:"date"`
	Status     string  `json:"status"               db:"status"`
	Notes      string  `json:"notes,omitempty"      db:"notes"`
	CreatedAt  string  `json:"createdAt" db:"created_at" dbcast:"timestamptz" dbdefault:"true"`
	UpdatedAt  string  `json:"updatedAt" db:"updated_at" dbcast:"timestamptz" dbdefault:"true"`
}

func (r VehicleCostRate) GetID() string    { return r.ID }
func (r *VehicleCostRate) SetID(id string) { r.ID = id }
