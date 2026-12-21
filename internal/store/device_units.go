package store

import (
	"context"
	"fmt"
)

// A tracker's fuel reading is a percentage of the tank or litres (0077). The
// column is ” until someone sets it, which keeps what the code did before:
// read it as a percentage, and turn it into litres only when the tank size is
// known.
const (
	FuelLevelUnset   = ""
	FuelLevelPercent = "pct"
	FuelLevelLitres  = "L"
)

// ValidFuelLevelUnit reports whether u may be stored (” clears it).
func ValidFuelLevelUnit(u string) bool {
	return u == FuelLevelUnset || u == FuelLevelPercent || u == FuelLevelLitres
}

// DeviceFuelLevelUnits returns fuel_level_unit for every tracker, by device id.
func (r *Repository) DeviceFuelLevelUnits(ctx context.Context) (map[int64]string, error) {
	rows, err := r.pool.Query(ctx, `SELECT id, fuel_level_unit FROM iot_devices`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var u string
		if err := rows.Scan(&id, &u); err != nil {
			return nil, err
		}
		out[id] = u
	}
	return out, rows.Err()
}

// SetDeviceFuelLevelUnit sets one tracker's fuel reading unit.
func (r *Repository) SetDeviceFuelLevelUnit(ctx context.Context, deviceID int64, unit string) error {
	if !ValidFuelLevelUnit(unit) {
		return fmt.Errorf("fuel level unit must be pct or L")
	}
	_, err := r.pool.Exec(ctx, `UPDATE iot_devices SET fuel_level_unit = $2 WHERE id = $1`, deviceID, unit)
	return err
}

// VehicleFuelLevelUnit is the fuel reading unit of the vehicle's active
// tracker; ” when none is set (or the vehicle has no tracker).
func (r *Repository) VehicleFuelLevelUnit(ctx context.Context, vehicleID string) string {
	var u string
	err := r.pool.QueryRow(ctx, `
		SELECT fuel_level_unit FROM iot_devices
		 WHERE vehicle_id = $1 AND is_active AND fuel_level_unit <> ''
		 ORDER BY id LIMIT 1`, vehicleID).Scan(&u)
	if err != nil {
		return ""
	}
	return u
}
