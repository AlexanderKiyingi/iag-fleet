package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/alvor-technologies/iag-platform-go/uom"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DisplayUnits is how one user's screens show distance, fuel volume, energy and
// economy. Stored data is always in the family's base unit (km, L, kWh); this
// only drives display. The unit codes are checked against Finance's live
// catalogue (distance: a length unit, fuel: a volume unit, energy: an energy
// unit), not against a fixed list.
type DisplayUnits struct {
	Distance      string `json:"distance"`      // a length unit: km, mi, ...
	Fuel          string `json:"fuel"`          // a volume unit: L, gal, ...
	Economy       string `json:"economy"`       // L_per_100km | km_per_L | mpg
	Energy        string `json:"energy"`        // an energy unit: kWh, MJ, ...
	EnergyEconomy string `json:"energyEconomy"` // kWh_per_100km | km_per_kWh
}

// DefaultDisplayUnits is what a user who never chose reads.
var DefaultDisplayUnits = DisplayUnits{Distance: "km", Fuel: "L", Economy: "km_per_L", Energy: "kWh", EnergyEconomy: "kWh_per_100km"}

// Check returns "" when every field is allowed, else a sentence naming the
// first one that is not.
func (d DisplayUnits) Check() string {
	chk := func(label, code string, fam uom.Family) string {
		u, ok := uom.Default().Lookup(code)
		if !ok || u.Family != fam || !u.Convertible() || !u.Active {
			return fmt.Sprintf("%s must be an active %s unit from the unit list", label, fam)
		}
		return ""
	}
	if m := chk("distance", d.Distance, uom.Length); m != "" {
		return m
	}
	if m := chk("fuel", d.Fuel, uom.Volume); m != "" {
		return m
	}
	if m := chk("energy", d.Energy, uom.Energy); m != "" {
		return m
	}
	switch d.Economy {
	case "L_per_100km", "km_per_L", "mpg":
	default:
		return "economy must be L_per_100km, km_per_L or mpg"
	}
	switch d.EnergyEconomy {
	case "kWh_per_100km", "km_per_kWh":
	default:
		return "energyEconomy must be kWh_per_100km or km_per_kWh"
	}
	return ""
}

// Valid reports whether every field is allowed.
func (d DisplayUnits) Valid() bool { return d.Check() == "" }

// DisplayUnitsStore reads and writes user_display_units (one row per user).
type DisplayUnitsStore struct {
	pool *pgxpool.Pool
}

// Get returns the user's units, or the defaults when never set.
func (s *DisplayUnitsStore) Get(ctx context.Context, userID string) (DisplayUnits, error) {
	var d DisplayUnits
	err := s.pool.QueryRow(ctx,
		`SELECT distance, fuel, economy, energy, energy_economy FROM user_display_units WHERE user_id = $1`, userID,
	).Scan(&d.Distance, &d.Fuel, &d.Economy, &d.Energy, &d.EnergyEconomy)
	if errors.Is(err, pgx.ErrNoRows) {
		return DefaultDisplayUnits, nil
	}
	return d, err
}

// Put saves the user's units (caller validates).
func (s *DisplayUnitsStore) Put(ctx context.Context, userID string, d DisplayUnits) error {
	_, err := s.pool.Exec(ctx, `
        INSERT INTO user_display_units (user_id, distance, fuel, economy, energy, energy_economy, updated_at)
        VALUES ($1, $2, $3, $4, $5, $6, now())
        ON CONFLICT (user_id) DO UPDATE SET
            distance = EXCLUDED.distance, fuel = EXCLUDED.fuel,
            economy = EXCLUDED.economy, energy = EXCLUDED.energy,
            energy_economy = EXCLUDED.energy_economy, updated_at = now()`,
		userID, d.Distance, d.Fuel, d.Economy, d.Energy, d.EnergyEconomy)
	return err
}

// VehicleHasMeterHistory reports whether anything holds a meter reading or
// interval for the vehicle, i.e. whether switching its meter between distance
// and hours would change what those figures mean.
func (r *Repository) VehicleHasMeterHistory(ctx context.Context, vehicleID string) bool {
	var n bool
	err := r.pool.QueryRow(ctx, `
        SELECT EXISTS (SELECT 1 FROM pm_schedules WHERE vehicle_id::text = $1)
            OR EXISTS (SELECT 1 FROM fuel_records WHERE vehicle_id::text = $1 AND odo > 0)
            OR EXISTS (SELECT 1 FROM maintenance_items WHERE vehicle_id::text = $1 AND odo > 0)`, vehicleID).Scan(&n)
	return err != nil || n // when unsure, refuse
}

// VehicleHasFuelHistory reports whether the vehicle has fuel records, whose
// quantity is in litres or kWh according to the vehicle's fuel unit.
func (r *Repository) VehicleHasFuelHistory(ctx context.Context, vehicleID string) bool {
	var n bool
	err := r.pool.QueryRow(ctx, `
        SELECT EXISTS (SELECT 1 FROM fuel_records WHERE vehicle_id::text = $1)
            OR EXISTS (SELECT 1 FROM fuel_requests WHERE vehicle_id::text = $1)`, vehicleID).Scan(&n)
	return err != nil || n
}
