package handlers

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/iag/fleet-tool/backend/internal/auth"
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

// guardBudgetDecision holds back a budget request being decided, or an
// over-budget override being logged, for someone who may go over budget
// (fleet.override_budget). old is the stored record, nil on create.
func guardBudgetDecision(c *gin.Context, r, old *models.DeskRecord) error {
	status, oldStatus := strings.ToLower(strings.TrimSpace(r.Data["status"])), ""
	if old != nil {
		oldStatus = strings.ToLower(strings.TrimSpace(old.Data["status"]))
	}
	if status != oldStatus && (status == "approved" || status == "declined" || status == "override") && !auth.HasPerm(c, "override_budget") {
		return fmt.Errorf("%w: only someone allowed to override budgets can decide this", errNotAllowed)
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
func NewDeskRecordResource(repo *store.Repository, orders *PurchaseOrders) *Resource[models.DeskRecord, *models.DeskRecord] {
	r := &Resource[models.DeskRecord, *models.DeskRecord]{
		Repo: repo, Collection: repo.DeskRecords, Entity: "desk_record",
	}
	guard := func(c *gin.Context, rec, old *models.DeskRecord) error {
		if err := validateDeskRecord(c, rec); err != nil {
			return err
		}
		if old != nil && old.Kind != rec.Kind {
			return fmt.Errorf("%w: a record cannot move to another list", errInvalidDeskRecord)
		}
		switch rec.Kind {
		case "purchase-order":
			return orders.guard(c, rec, old)
		case "budget-request":
			return guardBudgetDecision(c, rec, old)
		}
		return nil
	}
	r.BeforeCreate = func(c *gin.Context, rec *models.DeskRecord) error { return guard(c, rec, nil) }
	r.BeforeUpdate = func(c *gin.Context, rec *models.DeskRecord) error {
		stored, err := repo.DeskRecords.Get(c.Request.Context(), rec.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil // the save itself answers "not found"
		}
		if err != nil {
			return err // judged against the stored record, or not at all
		}
		return guard(c, rec, &stored)
	}
	r.BeforeDelete = func(ctx context.Context, id string) error {
		stored, err := repo.DeskRecords.Get(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			return nil // the removal itself answers "not found"
		}
		if err != nil {
			return err
		}
		if s := poStatus(&stored); stored.Kind == "purchase-order" && poApproved(s) && s != "received" {
			return fmt.Errorf("%w: cancel this order before removing it", errNotAllowed)
		}
		return nil
	}
	r.AfterCreate = func(ctx context.Context, rec models.DeskRecord) { orders.saved(ctx, nil, rec) }
	r.AfterUpdate = func(ctx context.Context, before, after models.DeskRecord) { orders.saved(ctx, &before, after) }
	return r
}
