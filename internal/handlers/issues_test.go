package handlers

import (
	"strings"
	"testing"

	"github.com/iag/fleet-tool/backend/internal/models"
)

func TestValidateIssue(t *testing.T) {
	ok := func() models.FleetIssue {
		return models.FleetIssue{VehicleID: "v1", Date: "2026-12-24", Description: " Brake light out "}
	}

	f := ok()
	if err := validateIssue(nil, &f); err != nil {
		t.Fatalf("valid issue refused: %v", err)
	}
	if f.Status != "Open" || f.Priority != "Medium" || f.Source != "Fleet desk" || f.Description != "Brake light out" {
		t.Fatalf("defaults not applied: %+v", f)
	}

	f = ok()
	f.Status, f.Priority, f.Source = "open", "HIGH", "driver"
	if err := validateIssue(nil, &f); err != nil || f.Status != "Open" || f.Priority != "High" || f.Source != "Driver" {
		t.Fatalf("casing not normalised: %+v %v", f, err)
	}

	cases := map[string]func(*models.FleetIssue){
		"vehicleId":   func(f *models.FleetIssue) { f.VehicleID = "" },
		"description": func(f *models.FleetIssue) { f.Description = "  " },
		"date":        func(f *models.FleetIssue) { f.Date = "" },
		"priority":    func(f *models.FleetIssue) { f.Priority = "Whenever" },
		"status must": func(f *models.FleetIssue) { f.Status = "Closed" },
		"workOrder":   func(f *models.FleetIssue) { f.Status = "In work order" },
	}
	for want, mutate := range cases {
		f := ok()
		mutate(&f)
		err := validateIssue(nil, &f)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}
