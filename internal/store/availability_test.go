package store

import (
	"strings"
	"testing"
	"time"

	"github.com/iag/fleet-tool/backend/internal/models"
)

func day(s string) time.Time {
	t, _ := time.Parse("2006-01-02", s)
	return t
}

func span(team, name, from string, to string) poolSpan {
	p := poolSpan{PoolRef: PoolRef{ID: name + "-id", Name: name, Team: team}, MemberStarts: day(from)}
	if to != "" {
		end := day(to)
		p.MemberEnds = &end
	}
	return p
}

func okVehicle() models.Vehicle {
	return models.Vehicle{ID: "v1", Plate: "UBA 123A", Status: "idle", MechStatus: "operational", LifecycleState: "Active"}
}

func TestDecideAvailability(t *testing.T) {
	from, to := day("2026-12-20"), day("2026-12-21")
	cases := []struct {
		name      string
		team      string
		facts     vehicleFacts
		available bool
		blocked   []string
		warnings  []string
	}{
		{"fleet, unpooled, fine", "fleet", vehicleFacts{Vehicle: okVehicle()}, true, nil, nil},
		{"fleet, in distribution's pool", "fleet",
			vehicleFacts{Vehicle: okVehicle(), Pools: []poolSpan{span("distribution", "East vans", "2026-12-01", "")}},
			false, []string{ReasonOtherPool}, nil},
		{"fleet, in a fleet pool", "fleet",
			vehicleFacts{Vehicle: okVehicle(), Pools: []poolSpan{span("fleet", "Pool cars", "2026-12-01", "")}},
			true, nil, nil},
		{"distribution, its own pool covering the range", "distribution",
			vehicleFacts{Vehicle: okVehicle(), Pools: []poolSpan{span("distribution", "East vans", "2026-12-01", "2026-12-31")}},
			true, nil, nil},
		{"distribution, pool ends mid-range", "distribution",
			vehicleFacts{Vehicle: okVehicle(), Pools: []poolSpan{span("distribution", "East vans", "2026-12-01", "2026-12-20")}},
			false, []string{ReasonNotInPool}, nil},
		{"distribution, unpooled", "distribution", vehicleFacts{Vehicle: okVehicle()}, false, []string{ReasonNotInPool}, nil},
		{"logistics, in distribution's pool", "logistics",
			vehicleFacts{Vehicle: okVehicle(), Pools: []poolSpan{span("distribution", "East vans", "2026-12-01", "")}},
			false, []string{ReasonOtherPool}, nil},
		{"in the workshop", "fleet", vehicleFacts{Vehicle: okVehicle(), WorkOrders: 1}, false, []string{ReasonInWorkshop}, nil},
		{"grounded", "fleet", vehicleFacts{Vehicle: func() models.Vehicle { v := okVehicle(); v.MechStatus = "grounded"; return v }()},
			false, []string{ReasonNotRoadworthy}, nil},
		{"status maintenance", "fleet", vehicleFacts{Vehicle: func() models.Vehicle { v := okVehicle(); v.Status = "maintenance"; return v }()},
			false, []string{ReasonNotRoadworthy}, nil},
		{"retired", "fleet", vehicleFacts{Vehicle: func() models.Vehicle { v := okVehicle(); v.LifecycleState = "Disposed"; return v }()},
			false, []string{ReasonRetired}, nil},
		{"service due and other trips only warn", "fleet", vehicleFacts{Vehicle: okVehicle(), ServiceDue: true, Trips: 2},
			true, nil, []string{WarnServiceDue, WarnHasTrips}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decideAvailability(tc.team, from, to, tc.facts)
			if got.Available != tc.available {
				t.Fatalf("available = %v, want %v (reasons %v)", got.Available, tc.available, got.Reasons)
			}
			if strings.Join(got.Blocked, ",") != strings.Join(tc.blocked, ",") {
				t.Fatalf("blocked = %v, want %v", got.Blocked, tc.blocked)
			}
			if strings.Join(got.Warnings, ",") != strings.Join(tc.warnings, ",") {
				t.Fatalf("warnings = %v, want %v", got.Warnings, tc.warnings)
			}
			if len(got.Reasons) != len(got.Blocked)+len(got.Warnings) {
				t.Fatalf("reasons %v don't line up with blocked %v + warnings %v", got.Reasons, got.Blocked, got.Warnings)
			}
		})
	}
}

func TestDecideAvailabilityReportsOwnPool(t *testing.T) {
	f := vehicleFacts{Vehicle: okVehicle(), Pools: []poolSpan{span("distribution", "East vans", "2026-12-01", "")}}
	got := decideAvailability("distribution", day("2026-12-20"), day("2026-12-20"), f)
	if got.Pool == nil || got.Pool.Name != "East vans" {
		t.Fatalf("pool = %+v, want East vans", got.Pool)
	}
}
