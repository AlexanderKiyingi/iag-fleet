package handlers

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/iag/fleet-tool/backend/internal/events"
)

// fuelRequestHistoryRow is one past fuel request as the history back-fill
// sends it: the request in its current (final) state and, when it was
// fulfilled, the fill that closed it.
type fuelRequestHistoryRow struct {
	ID, RequestNo, Status        string
	RequesterName, RequesterDept string
	VehicleID, Station, Purpose  string
	ApprovedBy                   string
	Litres, EstTotal             float64
	CreatedAt                    time.Time
	SubmittedAt, ApprovedAt      *time.Time
	FillID, FillNo               string
	FillDate                     *time.Time
	FillTotal, FillLitres        float64
}

func rfc3339(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// fuelRequestSnapshotData is the payload of fleet.fuel.request_snapshot. Numbers
// are decimal strings, like fleet.fuel.request_approved and fleet.fuel.recorded.
// raisedAt is when the request was raised (submitted, else created); fill
// fields are present only for a fulfilled request with its fill on record.
func fuelRequestSnapshotData(r fuelRequestHistoryRow, currency string) map[string]any {
	raised := r.SubmittedAt
	if raised == nil || raised.IsZero() {
		c := r.CreatedAt
		raised = &c
	}
	data := map[string]any{
		"requestId":  r.ID,
		"requestNo":  r.RequestNo,
		"status":     r.Status,
		"vehicleId":  r.VehicleID,
		"requester":  r.RequesterName,
		"dept":       r.RequesterDept,
		"station":    r.Station,
		"purpose":    r.Purpose,
		"litres":     fmt.Sprintf("%.2f", r.Litres),
		"estTotal":   fmt.Sprintf("%.2f", r.EstTotal),
		"currency":   currency,
		"raisedAt":   rfc3339(raised),
		"approvedAt": rfc3339(r.ApprovedAt),
		"approvedBy": r.ApprovedBy,
	}
	if r.FillID != "" && r.FillTotal > 0 {
		data["fill"] = map[string]any{
			"recordId": r.FillID,
			"fillNo":   r.FillNo,
			// documentRef is what finance keyed the payable on.
			"documentRef": "fleet:" + r.FillID,
			"date":        rfc3339(r.FillDate),
			"total":       fmt.Sprintf("%.2f", r.FillTotal),
			"litres":      fmt.Sprintf("%.2f", r.FillLitres),
		}
	}
	return data
}

// loadFuelRequestHistory reads every fuel request that left the submitted
// state, oldest first, with the fill that fulfilled it. Requests still waiting
// for approval are not history: they reach procurement through the live
// approval event.
func (f *FuelRequests) loadFuelRequestHistory(ctx context.Context) ([]fuelRequestHistoryRow, error) {
	rows, err := f.Repo.Pool().Query(ctx, `
		SELECT r.id::text, COALESCE(r.request_no, ''), r.status,
		       COALESCE(r.requester_name, ''), COALESCE(r.requester_dept, ''),
		       COALESCE(r.vehicle_id::text, ''), COALESCE(r.station, ''), COALESCE(r.purpose, ''),
		       COALESCE(r.approved_by, ''),
		       r.requested_litres, r.est_total, r.created_at, r.submitted_at, r.approved_at,
		       COALESCE(fr.id::text, ''), COALESCE(fr.fill_no, ''), (fr.date::timestamp AT TIME ZONE 'UTC'),
		       COALESCE(fr.total, 0), COALESCE(fr.litres, 0)
		FROM fuel_requests r
		LEFT JOIN fuel_records fr ON fr.id = r.fuel_record_id
		WHERE r.status <> 'submitted'
		ORDER BY COALESCE(r.approved_at, r.submitted_at, r.created_at), r.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []fuelRequestHistoryRow
	for rows.Next() {
		var r fuelRequestHistoryRow
		if err := rows.Scan(&r.ID, &r.RequestNo, &r.Status, &r.RequesterName, &r.RequesterDept,
			&r.VehicleID, &r.Station, &r.Purpose, &r.ApprovedBy,
			&r.Litres, &r.EstTotal, &r.CreatedAt, &r.SubmittedAt, &r.ApprovedAt,
			&r.FillID, &r.FillNo, &r.FillDate, &r.FillTotal, &r.FillLitres); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// republishHistory handles POST /admin/fuel-requests/republish: one
// fleet.fuel.request_snapshot per past fuel request, so procurement can
// back-fill the requisitions it never imported (its fleet bridge was off).
// Procurement applies them idempotently, so running this twice is harmless.
func (f *FuelRequests) republishHistory(c *gin.Context) {
	if f.Events == nil || !f.Events.Enabled() {
		c.JSON(http.StatusConflict, gin.H{"error": "the event bus is off (KAFKA_BROKERS), so nothing can be sent"})
		return
	}
	ctx := c.Request.Context()
	history, err := f.loadFuelRequestHistory(ctx)
	if err != nil {
		respondError(c, err)
		return
	}
	currency := envOr("FLEET_FUEL_CURRENCY", "UGX")
	byStatus := map[string]int{}
	for _, r := range history {
		f.Events.PublishFleet(ctx, events.TypeFuelRequestSnapshot, fuelRequestSnapshotData(r, currency), r.ID, r.ID)
		byStatus[r.Status]++
	}
	f.Repo.LogBest(ctx, "republish", "fuel_request", "history", fmt.Sprintf("%d snapshots", len(history)), currentUser(c, f.Repo))
	c.JSON(http.StatusOK, gin.H{"published": len(history), "byStatus": byStatus})
}
