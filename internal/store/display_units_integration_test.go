package store

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/iag/fleet-tool/backend/internal/testdb"
)

func TestIntegration_DisplayUnits(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	ctx := context.Background()
	repo := NewRepository(pool)
	a, b := uuid.NewString(), uuid.NewString()

	got, err := repo.DisplayUnits.Get(ctx, a)
	if err != nil || got != DefaultDisplayUnits {
		t.Fatalf("unset user must read defaults: %+v %v", got, err)
	}
	want := DisplayUnits{Distance: "mi", Fuel: "gal", Economy: "mpg", Energy: "MJ", EnergyEconomy: "km_per_kWh"}
	if err := repo.DisplayUnits.Put(ctx, a, want); err != nil {
		t.Fatal(err)
	}
	if got, _ = repo.DisplayUnits.Get(ctx, a); got != want {
		t.Fatalf("saved: %+v", got)
	}
	// Another user is untouched.
	if got, _ = repo.DisplayUnits.Get(ctx, b); got != DefaultDisplayUnits {
		t.Fatalf("other user changed: %+v", got)
	}
	// Re-saving updates in place.
	want.Economy = "km_per_L"
	if err := repo.DisplayUnits.Put(ctx, a, want); err != nil {
		t.Fatal(err)
	}
	if got, _ = repo.DisplayUnits.Get(ctx, a); got != want {
		t.Fatalf("resaved: %+v", got)
	}
}

func TestDisplayUnitsValid(t *testing.T) {
	if !DefaultDisplayUnits.Valid() {
		t.Fatal("defaults invalid")
	}
	for _, bad := range []DisplayUnits{
		{"yd", "L", "mpg", "kWh", "kWh_per_100km"}, {"km", "pt", "mpg", "kWh", "kWh_per_100km"}, {"km", "L", "mph", "kWh", "kWh_per_100km"}, {"km", "L", "mpg", "L", "kWh_per_100km"}, {"h", "L", "mpg", "kWh", "kWh_per_100km"}, {},
	} {
		if bad.Valid() {
			t.Errorf("%+v should be invalid", bad)
		}
	}
}
