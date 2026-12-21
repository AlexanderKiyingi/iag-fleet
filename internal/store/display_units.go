package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DisplayUnits is how one user's screens show distance, fuel and economy.
// Stored data is always km and L; this only drives display.
type DisplayUnits struct {
	Distance string `json:"distance"` // km | mi
	Fuel     string `json:"fuel"`     // L | gal
	Economy  string `json:"economy"`  // L_per_100km | km_per_L | mpg
}

// DefaultDisplayUnits is what a user who never chose reads.
var DefaultDisplayUnits = DisplayUnits{Distance: "km", Fuel: "L", Economy: "L_per_100km"}

// Valid reports whether every field is one of the allowed codes.
func (d DisplayUnits) Valid() bool {
	return (d.Distance == "km" || d.Distance == "mi") &&
		(d.Fuel == "L" || d.Fuel == "gal") &&
		(d.Economy == "L_per_100km" || d.Economy == "km_per_L" || d.Economy == "mpg")
}

// DisplayUnitsStore reads and writes user_display_units (one row per user).
type DisplayUnitsStore struct {
	pool *pgxpool.Pool
}

// Get returns the user's units, or the defaults when never set.
func (s *DisplayUnitsStore) Get(ctx context.Context, userID string) (DisplayUnits, error) {
	var d DisplayUnits
	err := s.pool.QueryRow(ctx,
		`SELECT distance, fuel, economy FROM user_display_units WHERE user_id = $1`, userID,
	).Scan(&d.Distance, &d.Fuel, &d.Economy)
	if errors.Is(err, pgx.ErrNoRows) {
		return DefaultDisplayUnits, nil
	}
	return d, err
}

// Put saves the user's units (caller validates).
func (s *DisplayUnitsStore) Put(ctx context.Context, userID string, d DisplayUnits) error {
	_, err := s.pool.Exec(ctx, `
        INSERT INTO user_display_units (user_id, distance, fuel, economy, updated_at)
        VALUES ($1, $2, $3, $4, now())
        ON CONFLICT (user_id) DO UPDATE SET
            distance = EXCLUDED.distance, fuel = EXCLUDED.fuel,
            economy = EXCLUDED.economy, updated_at = now()`,
		userID, d.Distance, d.Fuel, d.Economy)
	return err
}
