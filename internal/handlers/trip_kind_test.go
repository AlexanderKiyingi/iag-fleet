package handlers

import (
	"errors"
	"testing"

	"github.com/iag/fleet-tool/backend/internal/models"
)

// A trip's kind is checked before it reaches the 0072 CHECK, so a bad value
// is a 400 naming the allowed values rather than a constraint error.
func TestRequireTripRefs_kind(t *testing.T) {
	base := func(kind string) *models.Trip {
		return &models.Trip{VehicleID: "v", DriverID: "d", Kind: kind}
	}

	for _, kind := range []string{"", "staff", "delivery", "goods", "equipment", "other"} {
		if err := RequireTripRefs(nil, base(kind)); err != nil {
			t.Errorf("kind %q rejected: %v", kind, err)
		}
	}

	tr := base("  Staff ")
	if err := RequireTripRefs(nil, tr); err != nil || tr.Kind != "staff" {
		t.Errorf("kind not normalised: %q, %v", tr.Kind, err)
	}

	for _, kind := range []string{"passenger", "Delivery run", "x"} {
		err := RequireTripRefs(nil, base(kind))
		if !errors.Is(err, errInvalidTripKind) {
			t.Errorf("kind %q: got %v, want errInvalidTripKind", kind, err)
		}
	}

	// The update hook is the same rule.
	if err := RequireTripRefsOnUpdate(nil, base("bus")); !errors.Is(err, errInvalidTripKind) {
		t.Errorf("update with an unknown kind: got %v", err)
	}
}
