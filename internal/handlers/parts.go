package handlers

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/iag/fleet-tool/backend/internal/auth"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
)

var (
	errPartsCreatedInFinance = errors.New("new parts start as stock items in Finance; ask Finance to add the item and it will appear here")
	errPartOwnedByFinance    = errors.New("this part's name and SKU come from Finance's item list; change them in Finance")
)

// PartRules are the finance switches that shape part writes.
type PartRules struct {
	// FollowFinance: a part linked to a finance item takes its name and sku
	// from finance, so a local edit to either is refused.
	FollowFinance bool
	// CreatedInFinance: fleet no longer creates parts; finance does.
	CreatedInFinance bool
}

// NewPartResource is the /parts CRUD resource. The finance link and status are
// written only by the finance consumer.
func NewPartResource(repo *store.Repository, rules PartRules) *Resource[models.Part, *models.Part] {
	r := &Resource[models.Part, *models.Part]{
		Repo: repo, Collection: repo.Parts, Entity: "part", IDPrefix: "PRT",
		ServerOwnedFields: map[string]string{
			"financeItemId": "Finance's item list (linked automatically)",
			"financeStatus": "Finance's item list",
		},
	}
	r.BeforeCreate = func(_ *gin.Context, p *models.Part) error {
		if rules.CreatedInFinance {
			return errPartsCreatedInFinance
		}
		p.FinanceItemID, p.FinanceStatus = "", ""
		p.Uom = normalisePartUom(p.Uom)
		return nil
	}
	r.BeforeUpdate = func(c *gin.Context, p *models.Part) error {
		p.Uom = normalisePartUom(p.Uom)
		stored, err := repo.Parts.Get(c.Request.Context(), p.ID)
		if err != nil {
			if !rules.FollowFinance {
				return nil
			}
			return err
		}
		if p.Uom == "" {
			p.Uom = stored.Uom // an older client that never sends the unit keeps it
		}
		if !rules.FollowFinance || stored.FinanceItemID == "" {
			return nil
		}
		if p.Name != stored.Name || p.SKU != stored.SKU || (stored.Uom != "" && p.Uom != stored.Uom) {
			return errPartOwnedByFinance
		}
		return nil
	}
	return r
}

// RegisterUnlinkedParts serves GET /parts/unlinked: parts no finance item has
// claimed, with SKUs shared by several parts flagged.
func RegisterUnlinkedParts(rg *gin.RouterGroup, repo *store.Repository) {
	rg.GET("/parts/unlinked", auth.RequirePerm("view_part"), func(c *gin.Context) {
		parts, err := repo.ListUnlinkedParts(c.Request.Context())
		if err != nil {
			respondError(c, err)
			return
		}
		if parts == nil {
			parts = []store.UnlinkedPart{}
		}
		c.JSON(http.StatusOK, gin.H{"items": parts, "total": len(parts)})
	})
}
