package handlers

import (
	"context"
	"strings"
	"time"

	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
)

// fuelOverBudget says how far approving req would take its department's fuel
// budget for the month over, and which department and month that is. 0 means it
// fits, or the department has no fuel budget set (budgets are then not in use).
//
// Budget lines are the Fleet desk's "budget" records (month, department,
// costType, amount, status; a closed line does not count). What is already
// taken is the department's other fuel requests that month which were not
// rejected or cancelled, at their estimated totals.
func fuelOverBudget(ctx context.Context, repo *store.Repository, req models.FuelRequest) (over float64, dept, month string, err error) {
	dept = strings.TrimSpace(req.RequesterDept)
	month = time.Now().UTC().Format("2006-01")
	if len(req.SubmittedAt) >= 7 {
		month = req.SubmittedAt[:7]
	}
	lines, err := repo.DeskRecords.List(ctx)
	if err != nil {
		return 0, dept, month, err
	}
	var budget float64
	for _, l := range lines {
		d := l.Data
		if l.Kind != "budget" || strings.TrimSpace(d["month"]) != month || !strings.EqualFold(strings.TrimSpace(d["department"]), dept) ||
			!strings.EqualFold(strings.TrimSpace(d["costType"]), "Fuel") || strings.EqualFold(strings.TrimSpace(d["status"]), "closed") {
			continue
		}
		budget += deskNum(d["amount"])
	}
	if budget <= 0 {
		return 0, dept, month, nil
	}
	others, err := repo.FuelRequests.List(ctx)
	if err != nil {
		return 0, dept, month, err
	}
	taken := 0.0
	for _, o := range others {
		st := strings.ToLower(o.Status)
		if o.ID == req.ID || st == "rejected" || st == "cancelled" || !strings.EqualFold(strings.TrimSpace(o.RequesterDept), dept) {
			continue
		}
		m := month
		if len(o.SubmittedAt) >= 7 {
			m = o.SubmittedAt[:7]
		}
		if m == month {
			taken += o.EstTotal
		}
	}
	if over = req.EstTotal - (budget - taken); over < 0 {
		over = 0
	}
	return over, dept, month, nil
}
