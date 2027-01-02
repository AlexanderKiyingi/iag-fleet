package handlers

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/iag/fleet-tool/backend/internal/auth"
	"github.com/iag/fleet-tool/backend/internal/config"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
)

// deskKinds are the lists desk_records holds; the table checks the same six.
var deskKinds = []string{"budget", "budget-request", "purchase-order", "stock-count", "contract", "warranty"}

const (
	maxDeskFields = 100
	maxDeskBytes  = 64 << 10
)

var errInvalidDeskRecord = errors.New("desk record not saved")

// errNotAllowed is a save the person's permissions do not cover (403).
var errNotAllowed = errors.New("not allowed")

func deskNum(v string) float64 {
	f, _ := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(v), ",", ""), 64)
	return f
}

// guardDeskPermissions holds back the two decisions that need a senior
// permission, judged on the server from what is being saved:
//   - a purchase order moving to Ordered when its total reaches the large-order
//     limit (fleet.approve_large_order);
//   - a budget request being decided, or an over-budget override being logged
//     (fleet.override_budget).
//
// old is the stored record, nil on create.
func guardDeskPermissions(c *gin.Context, cfg config.Config, r *models.DeskRecord, old *models.DeskRecord) error {
	status := strings.ToLower(strings.TrimSpace(r.Data["status"]))
	oldStatus := ""
	if old != nil {
		oldStatus = strings.ToLower(strings.TrimSpace(old.Data["status"]))
	}
	if status == oldStatus {
		return nil
	}
	switch r.Kind {
	case "purchase-order":
		// A save that leaves out the quantity or cost is judged on the stored ones.
		field := func(k string) string {
			if v, ok := r.Data[k]; ok || old == nil {
				return v
			}
			return old.Data[k]
		}
		total := deskNum(field("quantity")) * deskNum(field("unitCost"))
		if status == "ordered" && cfg.LargeOrderLimit > 0 && total >= cfg.LargeOrderLimit && !auth.HasPerm(c, "approve_large_order") {
			return fmt.Errorf("%w: this order is large, so it needs someone allowed to approve large orders", errNotAllowed)
		}
	case "budget-request":
		if (status == "approved" || status == "declined" || status == "override") && !auth.HasPerm(c, "override_budget") {
			return fmt.Errorf("%w: only someone allowed to override budgets can decide this", errNotAllowed)
		}
	}
	return nil
}

func validateDeskRecord(_ *gin.Context, r *models.DeskRecord) error {
	kind := canonical(r.Kind, deskKinds)
	if kind == "" {
		return fmt.Errorf("%w: kind must be one of %s", errInvalidDeskRecord, strings.Join(deskKinds, ", "))
	}
	r.Kind = kind
	size, filled := 0, false
	for name, value := range r.Data {
		size += len(name) + len(value)
		filled = filled || strings.TrimSpace(value) != ""
	}
	if !filled {
		return fmt.Errorf("%w: fill in at least one field", errInvalidDeskRecord)
	}
	if len(r.Data) > maxDeskFields || size > maxDeskBytes {
		return fmt.Errorf("%w: too large, up to %d fields and %d KB", errInvalidDeskRecord, maxDeskFields, maxDeskBytes>>10)
	}
	return nil
}

// NewDeskRecordResource mounts the Fleet desk's own lists (0084).
func NewDeskRecordResource(repo *store.Repository, cfg config.Config) *Resource[models.DeskRecord, *models.DeskRecord] {
	r := &Resource[models.DeskRecord, *models.DeskRecord]{
		Repo: repo, Collection: repo.DeskRecords, Entity: "desk_record",
	}
	r.BeforeCreate = func(c *gin.Context, rec *models.DeskRecord) error {
		if err := validateDeskRecord(c, rec); err != nil {
			return err
		}
		return guardDeskPermissions(c, cfg, rec, nil)
	}
	r.BeforeUpdate = func(c *gin.Context, rec *models.DeskRecord) error {
		if err := validateDeskRecord(c, rec); err != nil {
			return err
		}
		var old *models.DeskRecord
		if stored, err := repo.DeskRecords.Get(c.Request.Context(), rec.ID); err == nil {
			old = &stored
		}
		return guardDeskPermissions(c, cfg, rec, old)
	}
	return r
}
