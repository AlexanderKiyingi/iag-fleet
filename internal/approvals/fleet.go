package approvals

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alvor-technologies/iag-platform-go/approvalchain"
	"github.com/alvor-technologies/iag-platform-go/approvalchain/chainstore"
	"github.com/iag/fleet-tool/backend/internal/auth"
)

// Service is the name fleet's chains are stored under.
const Service = "fleet"

// StateTable holds one walk per record and gate (migration 0080).
const StateTable = "fleet_approval_states"

// The five approval gates. Each is a chain of its own because each is its own
// step on its own record: approving a request, signing off its assignment,
// approving a journey's dispatch, approving its mileage, approving a fuel
// request. The steps in between (assigning a vehicle, submitting mileage,
// fulfilling fuel) are data entry and stay code.
const (
	ChainRequest    = "request.approval"
	ChainAssignment = "request.assignment"
	ChainDispatch   = "jmp.dispatch"
	ChainMileage    = "jmp.mileage"
	ChainFuel       = "fuel.request"
)

// DeskApprove is the one desk every seeded chain has.
const DeskApprove approvalchain.DeskKey = "approve"

// Measure names fuel supplies besides the amount (the estimated total).
const MeasureLitres = "litres"

type gateDef struct {
	chain, label, terminal, perm, action string
	moves                                bool
	measures                             []string
}

var gates = []gateDef{
	{ChainRequest, "Vehicle request approval", "Approved", "approve_service_request", "Approve", false, nil},
	{ChainAssignment, "Vehicle and driver assignment sign-off", "Assignment approved", "approve_assignment", "Approve assignment", false, nil},
	{ChainDispatch, "Journey dispatch approval", "Dispatch approved", "approve_jmp", "Approve dispatch", false, nil},
	{ChainMileage, "Journey mileage approval", "Mileage approved", "approve_mileage_jmp", "Approve mileage", false, nil},
	// Fuel commits money: procurement imports an approved fuel request as a
	// sourcing requisition. Changes to who approves it wait for a second person.
	{ChainFuel, "Fuel request approval", "Approved", "approve_fuel_request", "Approve", true, []string{MeasureLitres}},
}

// PermissionRole is the role name a caller carries for each gate permission
// they hold. The seeded desks are held by it, so "whoever holds approve_x" —
// today's rule — is a desk holder until someone names groups on the screen.
func PermissionRole(perm string) string { return "permission:fleet." + perm }

// Defaults are the five chains exactly as the code ran before they were stored:
// one desk, held by whoever holds the gate's permission, the requester allowed
// to act (nothing stopped them), no amount band.
func Defaults() []chainstore.Default {
	out := make([]chainstore.Default, 0, len(gates))
	for _, g := range gates {
		out = append(out, chainstore.Default{
			Chain: approvalchain.Chain{
				Key:           g.chain,
				Label:         g.label,
				TerminalLabel: g.terminal,
				Desks: []approvalchain.Desk{{
					Key:          DeskApprove,
					Label:        "Approver",
					RolePatterns: []string{"^" + regexp.QuoteMeta(PermissionRole(g.perm)) + "$"},
					RequiredPerm: "fleet." + g.perm,
					// Today the requester may approve their own record.
					AllowRequester: true,
					ActionLabel:    g.action,
				}},
			},
			MovesMoney: g.moves,
			// No desk is skippable and nothing in the code depends on a desk
			// key: the stamp is written when the chain finishes, whatever its
			// desks are called.
			Measures: g.measures,
		})
	}
	return out
}

// Perm is the permission code behind a chain (without the "fleet." prefix).
func Perm(chain string) string {
	for _, g := range gates {
		if g.chain == chain {
			return g.perm
		}
	}
	return ""
}

// New builds the gates over fleet's pool, seeds the chains (version 1 = today)
// and returns them. The tables come from migration 0080; New does not create
// them, and fails if they are missing.
func New(ctx context.Context, pool *pgxpool.Pool) (*Gates, error) {
	st, err := chainstore.New(pool, Service, Defaults())
	if err != nil {
		return nil, err
	}
	if err := st.Seed(ctx); err != nil {
		return nil, fmt.Errorf("seed fleet approval chains (is migration 0080 applied?): %w", err)
	}
	return &Gates{Store: st, DB: pool, Table: StateTable}, nil
}

// Actor is the signed-in caller as the engine sees them. The caller's id is
// what fleet records as created_by (their email), so the requester check and
// the history agree.
func Actor(c *gin.Context) approvalchain.Actor {
	a := approvalchain.Actor{ID: auth.OperatorName(c)}
	if claims, ok := auth.PlatformClaimsFromContext(c); ok && claims != nil {
		a.Groups = append(a.Groups, claims.Groups...)
		a.Admin = claims.IsSuperuser
	}
	for _, g := range gates {
		if auth.HasPerm(c, g.perm) {
			a.Roles = append(a.Roles, PermissionRole(g.perm))
		}
	}
	a.HasPerm = func(code string) bool { return auth.HasPerm(c, strings.TrimPrefix(code, "fleet.")) }
	return a
}

// EntityFor is the record kind a gate's walks are stored under ("" if the gate
// is unknown).
func EntityFor(chain string) string {
	switch chain {
	case ChainRequest, ChainAssignment:
		return "request"
	case ChainDispatch, ChainMileage:
		return "jmp"
	case ChainFuel:
		return "fuel_request"
	}
	return ""
}
