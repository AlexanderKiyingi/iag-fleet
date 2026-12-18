package store

import (
	"context"
	"time"
)

// VehicleUseRow is one department's vehicle use in one currency.
type VehicleUseRow struct {
	Department string  `json:"department"`
	Currency   string  `json:"currency"`
	Trips      int64   `json:"trips"`
	Km         float64 `json:"km"`
	Days       int64   `json:"days"`
	Cost       float64 `json:"cost"`
}

// VehicleUseUnrated counts trips no rate covered.
type VehicleUseUnrated struct {
	Trips int64   `json:"trips"`
	Km    float64 `json:"km"`
}

// vehicleUseSQL prices every trip dated in [$1, $2] that was not cancelled.
//
//   - km: distance_km, else the odometer difference, else 0.
//   - days: calendar days from started_at to ended_at, else 1.
//   - rate: the one covering the trip's date for the vehicle's category, else
//     the default (no category). An open rate wins over a closed one, then the
//     latest start. Closed rates still price the days they covered, so closing
//     a rate does not wipe last month's charges.
//   - department: the trip's; ” is reported as "Not set".
const vehicleUseSQL = `
WITH priced AS (
    SELECT COALESCE(NULLIF(BTRIM(t.department), ''), 'Not set') AS department,
           CASE WHEN t.distance_km > 0 THEN t.distance_km
                WHEN t.odometer_end > t.odometer_start THEN t.odometer_end - t.odometer_start
                ELSE 0 END AS km,
           CASE WHEN t.started_at IS NOT NULL AND t.ended_at IS NOT NULL AND t.ended_at >= t.started_at
                THEN (t.ended_at::date - t.started_at::date) + 1
                ELSE 1 END AS days,
           r.currency, r.per_km, r.per_day
      FROM trips t
      LEFT JOIN vehicles v ON v.id::text = t.vehicle_id::text
      LEFT JOIN LATERAL (
            SELECT cr.currency, cr.per_km, cr.per_day
              FROM vehicle_cost_rates cr
             WHERE t.date BETWEEN cr.starts_on AND COALESCE(cr.ends_on, 'infinity'::date)
               AND (cr.category_id IS NULL OR cr.category_id = v.category_id)
             ORDER BY (cr.category_id IS NULL), (cr.status <> 'open'), cr.starts_on DESC
             LIMIT 1
      ) r ON TRUE
     WHERE t.date BETWEEN $1 AND $2
       AND LOWER(COALESCE(t.status, '')) <> 'cancelled'
)
SELECT department, COALESCE(currency, ''), COUNT(*), COALESCE(SUM(km), 0), COALESCE(SUM(days), 0),
       COALESCE(SUM(km * COALESCE(per_km, 0) + days * COALESCE(per_day, 0)), 0)
  FROM priced
 GROUP BY 1, 2
 ORDER BY (department = 'Not set'), department, 2`

// VehicleUseByDepartment prices trips dated from..to (inclusive) by department.
func (r *Repository) VehicleUseByDepartment(ctx context.Context, from, to time.Time) ([]VehicleUseRow, VehicleUseUnrated, error) {
	rows, err := r.pool.Query(ctx, vehicleUseSQL, from.Format("2006-01-02"), to.Format("2006-01-02"))
	if err != nil {
		return nil, VehicleUseUnrated{}, err
	}
	defer rows.Close()
	out := []VehicleUseRow{}
	var unrated VehicleUseUnrated
	for rows.Next() {
		var row VehicleUseRow
		if err := rows.Scan(&row.Department, &row.Currency, &row.Trips, &row.Km, &row.Days, &row.Cost); err != nil {
			return nil, VehicleUseUnrated{}, err
		}
		if row.Currency == "" { // no rate covered these trips
			unrated.Trips += row.Trips
			unrated.Km += row.Km
			continue
		}
		out = append(out, row)
	}
	return out, unrated, rows.Err()
}
