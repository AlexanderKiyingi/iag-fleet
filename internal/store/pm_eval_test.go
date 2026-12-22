package store

import (
	"testing"
	"time"

	"github.com/iag/fleet-tool/backend/internal/models"
)

func TestRecomputePMNextDue(t *testing.T) {
	km := 10000.0
	days := 90
	lastOdo := 50000.0
	s := models.PMSchedule{
		IntervalKm:      &km,
		IntervalDays:      &days,
		LastServiceOdo:    &lastOdo,
		LastServiceDate:   "2026-01-01",
	}
	RecomputePMNextDue(&s)
	if s.NextDueKm == nil || *s.NextDueKm != 60000 {
		t.Fatalf("nextDueKm %+v", s.NextDueKm)
	}
	wantDate := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, 90).Format("2006-01-02")
	if s.NextDueDate != wantDate {
		t.Fatalf("nextDueDate %q want %q", s.NextDueDate, wantDate)
	}
}

func TestPmDueReason(t *testing.T) {
	today := time.Date(2026, 6, 7, 0, 0, 0, 0, time.UTC)
	nextKm := 10500.0
	s := models.PMSchedule{NextDueKm: &nextKm, NextDueDate: "2026-08-01"}
	veh := &models.Vehicle{Odo: 10000}
	reason, dueKm, _ := pmDueReason(s, veh, today, 14, 500)
	if reason != "odo" {
		t.Fatalf("reason %q", reason)
	}
	if dueKm == nil || *dueKm != 500 {
		t.Fatalf("dueKm %+v", dueKm)
	}
}

func TestPMWindowFollowsTheMeter(t *testing.T) {
	odo := &models.Vehicle{MeterUnit: "km"}
	hrs := &models.Vehicle{MeterUnit: "h"}
	if meterWindow(odo, 500) != 500 || meterWindow(nil, 500) != 500 {
		t.Error("distance vehicles keep the km window")
	}
	if meterWindow(hrs, 500) != 50 {
		t.Errorf("hour meter window = %v, want 50 h", meterWindow(hrs, 500))
	}
	// 40 h left on a 250 h service is due within 50 h; 80 h left is not.
	due := 1250.0
	veh := &models.Vehicle{MeterUnit: "h", Odo: 1210}
	if r, left, _ := pmDueReason(models.PMSchedule{NextDueKm: &due}, veh, time.Now(), 0, meterWindow(veh, 500)); r != "odo" || *left != 40 {
		t.Errorf("40 h left: %q %v", r, left)
	}
	veh.Odo = 1170
	if r, _, _ := pmDueReason(models.PMSchedule{NextDueKm: &due}, veh, time.Now(), 0, meterWindow(veh, 500)); r != "" {
		t.Errorf("80 h left must not be due: %q", r)
	}
	if meterBaseOf(hrs) != "h" || meterBaseOf(nil) != "km" {
		t.Error("PM row unit")
	}
}
