package store

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/iag/fleet-tool/backend/internal/testdb"
)

// 0088: these six are numbered by the service when the client sends no number,
// keep one that is sent, and never lose the stored one to a blank update.
func TestIntegration_ReferenceGivenWhenBlank(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	ctx := context.Background()
	repo := NewRepository(pool)
	vehicleID, driverID := seedVehicleAndDriver(t, ctx, repo)
	trip, err := repo.Trips.Add(ctx, newTrip(vehicleID, driverID))
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ table, prefix, cols, vals string }{
		{"weighbridge_tickets", "WGH", "", ""},
		{"vehicle_diagnostics", "DTC", "", ""},
		{"fuel_card_reconciliations", "CARD", "", ""},
		{"emissions_entries", "CO2", "", ""},
		{"route_etas", "ETA", "", ""},
		{"trip_pods", "POD", ", trip_id", ", '" + trip.ID + "'"},
	} {
		t.Run(tc.table, func(t *testing.T) {
			insert := func(ref string) string {
				var got string
				q := fmt.Sprintf("INSERT INTO %s (id, reference%s) VALUES ($1, $2%s) RETURNING reference", tc.table, tc.cols, tc.vals)
				if err := pool.QueryRow(ctx, q, uuid.NewString(), ref).Scan(&got); err != nil {
					t.Fatal(err)
				}
				return got
			}
			want := func(n int) string { return fmt.Sprintf("%s-%d-%06d", tc.prefix, documentYear, n) }
			if got := insert(""); got != want(1) {
				t.Fatalf("first blank = %q, want %q", got, want(1))
			}
			if got := insert("  "); got != want(2) {
				t.Fatalf("second blank = %q, want %q", got, want(2))
			}
			if got := insert("TICKET 77"); got != "TICKET 77" {
				t.Fatalf("a number that was sent became %q", got)
			}
			var kept string
			if err := pool.QueryRow(ctx, "UPDATE "+tc.table+" SET reference = '' WHERE reference = $1 RETURNING reference", want(1)).Scan(&kept); err != nil {
				t.Fatal(err)
			}
			if kept != want(1) {
				t.Fatalf("a blank update left %q, want %q", kept, want(1))
			}
		})
	}
}
