package handlers

import (
	"errors"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
)

func TestPartCreateRules(t *testing.T) {
	open := NewPartResource(store.NewRepository(nil), PartRules{FollowFinance: true})
	p := models.Part{Name: "Oil filter", SKU: "FLT-1", FinanceItemID: "7d4f8a1e-2b3c-4d5e-8f90-112233445566", FinanceStatus: "active"}
	if err := open.BeforeCreate(nil, &p); err != nil {
		t.Fatalf("create while finance does not own creation: %v", err)
	}
	if p.FinanceItemID != "" || p.FinanceStatus != "" {
		t.Errorf("a create set the finance link: %+v", p)
	}

	closed := NewPartResource(store.NewRepository(nil), PartRules{FollowFinance: true, CreatedInFinance: true})
	if err := closed.BeforeCreate(nil, &models.Part{Name: "x", SKU: "y"}); !errors.Is(err, errPartsCreatedInFinance) {
		t.Fatalf("create with PARTS_CREATED_IN_FINANCE: got %v", err)
	}

	for _, f := range []string{"financeItemId", "financeStatus"} {
		if _, ok := open.ServerOwnedFields[f]; !ok {
			t.Errorf("%s is writable by the record API", f)
		}
	}
}

// /parts/unlinked sits beside the resource's /parts/:id; gin must accept both.
func TestUnlinkedPartsRouteRegisters(t *testing.T) {
	gin.SetMode(gin.TestMode)
	api := gin.New().Group("/api")
	repo := store.NewRepository(nil)
	NewPartResource(repo, PartRules{}).Register(api, "/parts")
	RegisterUnlinkedParts(api, repo)
}
