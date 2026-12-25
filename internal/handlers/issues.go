package handlers

import (
	"fmt"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
)

// The issues register (0083). The values are the ones the Issues form offers;
// a write in any letter case is stored in this casing so the page's filters
// and counts ("Open", "High or critical") find it.
var (
	issueStatuses   = []string{"Open", "In work order", "Resolved"}
	issuePriorities = []string{"Low", "Medium", "High", "Critical"}
	issueSources    = []string{"Driver", "Inspection", "Fault code", "Workshop", "Fleet desk"}
)

// canonical returns the entry of allowed that v matches, ignoring case and
// surrounding space, or "" when it matches none.
func canonical(v string, allowed []string) string {
	v = strings.TrimSpace(v)
	for _, a := range allowed {
		if strings.EqualFold(v, a) {
			return a
		}
	}
	return ""
}

func validateIssue(_ *gin.Context, f *models.FleetIssue) error {
	if strings.TrimSpace(f.VehicleID) == "" {
		return fmt.Errorf("vehicleId is required: an issue is reported against a vehicle")
	}
	f.Description = strings.TrimSpace(f.Description)
	if f.Description == "" {
		return fmt.Errorf("description is required: say what is wrong")
	}
	if strings.TrimSpace(f.Date) == "" {
		return fmt.Errorf("date is required")
	}
	for _, field := range []struct {
		name, def string
		value     *string
		allowed   []string
	}{
		{"status", "Open", &f.Status, issueStatuses},
		{"priority", "Medium", &f.Priority, issuePriorities},
		{"source", "Fleet desk", &f.Source, issueSources},
	} {
		if strings.TrimSpace(*field.value) == "" {
			*field.value = field.def
			continue
		}
		c := canonical(*field.value, field.allowed)
		if c == "" {
			return fmt.Errorf("%s must be one of %s", field.name, strings.Join(field.allowed, ", "))
		}
		*field.value = c
	}
	f.WorkOrder = strings.TrimSpace(f.WorkOrder)
	if f.Status == "In work order" && f.WorkOrder == "" {
		return fmt.Errorf("workOrder is required when the issue is in a work order")
	}
	return nil
}

// NewIssueResource mounts the issues register.
func NewIssueResource(repo *store.Repository) *Resource[models.FleetIssue, *models.FleetIssue] {
	r := &Resource[models.FleetIssue, *models.FleetIssue]{
		Repo: repo, Collection: repo.Issues, Entity: "fleet_issue", IDPrefix: "ISS",
	}
	r.BeforeCreate, r.BeforeUpdate = validateIssue, validateIssue
	return r
}
