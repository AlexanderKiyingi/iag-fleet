package models

// VehiclePool is a set of Fleet vehicles given to a team for a period (0073).
// The team picks freely inside its pool; anything outside it is a vehicle
// request. Closed, not deleted, while trips point at it.
type VehiclePool struct {
	ID        string `json:"id"               db:"id" dbcast:"uuid"`
	Name      string `json:"name"             db:"name"`
	Team      string `json:"team"             db:"team"`
	Area      string `json:"area,omitempty"   db:"area"`
	StartsOn  string `json:"startsOn"         db:"starts_on" dbcast:"date"`
	EndsOn    string `json:"endsOn,omitempty" db:"ends_on"   dbcast:"date"`
	Status    string `json:"status"           db:"status"`
	Notes     string `json:"notes,omitempty"  db:"notes"`
	CreatedAt string `json:"createdAt" db:"created_at" dbcast:"timestamptz" dbdefault:"true"`
	UpdatedAt string `json:"updatedAt" db:"updated_at" dbcast:"timestamptz" dbdefault:"true"`
}

func (p VehiclePool) GetID() string    { return p.ID }
func (p *VehiclePool) SetID(id string) { p.ID = id }

// VehiclePoolMember puts one vehicle in one pool for a period. A vehicle is in
// at most one open pool on any day (0073 trigger).
type VehiclePoolMember struct {
	ID        string `json:"id"               db:"id" dbcast:"uuid"`
	PoolID    string `json:"poolId"           db:"pool_id"    dbcast:"uuid"`
	VehicleID string `json:"vehicleId"        db:"vehicle_id" dbcast:"uuid"`
	StartsOn  string `json:"startsOn"         db:"starts_on"  dbcast:"date"`
	EndsOn    string `json:"endsOn,omitempty" db:"ends_on"    dbcast:"date"`
	Notes     string `json:"notes,omitempty"  db:"notes"`
	CreatedAt string `json:"createdAt" db:"created_at" dbcast:"timestamptz" dbdefault:"true"`
	UpdatedAt string `json:"updatedAt" db:"updated_at" dbcast:"timestamptz" dbdefault:"true"`
}

func (m VehiclePoolMember) GetID() string    { return m.ID }
func (m *VehiclePoolMember) SetID(id string) { m.ID = id }

// PoolTeams mirrors vehicle_pools_team_check.
var PoolTeams = []string{"logistics", "distribution", "fleet", "other"}

// RequestSourceApps mirrors service_requests_source_app_check (empty = Fleet's own form).
var RequestSourceApps = []string{"fleet", "logistics", "distribution", "other"}
