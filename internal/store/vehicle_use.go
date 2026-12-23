package store

import (
	"context"
	"strings"
	"time"

	"github.com/alvor-technologies/iag-platform-go/uom"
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
//   - department: the trip's; else the team whose pool the vehicle came from
//     (trips Logistics and Distribution book from their pool carry none);
//     else "Not set".
//   - km: distance_km, else the odometer difference, else 0. Charged per trip.
//     A vehicle whose meter is an hour meter has no km: 0 ($3 lists the time
//     units), so hours are never priced per kilometre.
//   - days: the calendar days from started_at to ended_at, else the trip's
//     date. The day rate is charged once per vehicle per day per department,
//     so a van doing three runs in one day is one day, not three.
//   - rate: the one covering the trip's date for the vehicle's category, else
//     the default (no category). An open rate wins over a closed one, then the
//     latest start. Closed rates still price the days they covered, so closing
//     a rate does not wipe last month's charges.
const vehicleUseSQL = `
WITH priced AS (
    SELECT COALESCE(NULLIF(BTRIM(t.department), ''),
                    CASE p.team WHEN 'logistics' THEN 'Logistics' WHEN 'distribution' THEN 'Distribution'
                                WHEN 'fleet' THEN 'Fleet' END,
                    'Not set') AS department,
           t.vehicle_id::text AS vehicle_id,
           CASE WHEN LOWER(COALESCE(v.meter_unit, '')) = ANY($3::text[]) THEN 0 -- hour meter: hours are not km
                WHEN t.distance_km > 0 THEN t.distance_km
                WHEN t.odometer_end > t.odometer_start THEN t.odometer_end - t.odometer_start
                ELSE 0 END AS km,
           CASE WHEN t.started_at IS NOT NULL AND t.ended_at IS NOT NULL AND t.ended_at >= t.started_at
                THEN t.started_at::date ELSE t.date END AS first_day,
           CASE WHEN t.started_at IS NOT NULL AND t.ended_at IS NOT NULL AND t.ended_at >= t.started_at
                THEN LEAST(t.ended_at::date, t.started_at::date + 92) ELSE t.date END AS last_day,
           r.currency, r.per_km, r.per_day
      FROM trips t
      LEFT JOIN vehicles v ON v.id::text = t.vehicle_id::text
      LEFT JOIN vehicle_pools p ON p.id = t.pool_id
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
),
by_trip AS (
    SELECT department, COALESCE(currency, '') AS currency, COUNT(*) AS trips,
           COALESCE(SUM(km), 0) AS km, COALESCE(SUM(km * COALESCE(per_km, 0)), 0) AS km_cost
      FROM priced
     GROUP BY 1, 2
),
vehicle_days AS (
    SELECT DISTINCT ON (department, vehicle_id, d)
           department, COALESCE(currency, '') AS currency, COALESCE(per_day, 0) AS per_day
      FROM priced, generate_series(first_day, last_day, interval '1 day') AS d
     ORDER BY department, vehicle_id, d, per_day DESC
),
by_day AS (
    SELECT department, currency, COUNT(*) AS days, SUM(per_day) AS day_cost
      FROM vehicle_days
     GROUP BY 1, 2
)
SELECT b.department, b.currency, b.trips, b.km, COALESCE(d.days, 0), b.km_cost + COALESCE(d.day_cost, 0)
  FROM by_trip b
  LEFT JOIN by_day d ON d.department = b.department AND d.currency = b.currency
 ORDER BY (b.department = 'Not set'), b.department, b.currency`

// VehicleUseByDepartment prices trips dated from..to (inclusive) by department.
func (r *Repository) VehicleUseByDepartment(ctx context.Context, from, to time.Time) ([]VehicleUseRow, VehicleUseUnrated, error) {
	hourUnits := []string{}
	for _, u := range uom.Default().Units() {
		if u.Family == uom.Time {
			hourUnits = append(hourUnits, strings.ToLower(u.Code))
		}
	}
	rows, err := r.pool.Query(ctx, vehicleUseSQL, from.Format("2006-01-02"), to.Format("2006-01-02"), hourUnits)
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
