package handlers

import (
	"errors"
	"fmt"
	"strings"

	"github.com/gin-gonic/gin"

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
func NewDeskRecordResource(repo *store.Repository) *Resource[models.DeskRecord, *models.DeskRecord] {
	r := &Resource[models.DeskRecord, *models.DeskRecord]{
		Repo: repo, Collection: repo.DeskRecords, Entity: "desk_record",
	}
	r.BeforeCreate, r.BeforeUpdate = validateDeskRecord, validateDeskRecord
	return r
}
