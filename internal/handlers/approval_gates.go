package handlers

import (
	"context"
	"errors"
	"net/http"

	"github.com/alvor-technologies/iag-platform-go/apierr"
	"github.com/alvor-technologies/iag-platform-go/approvalchain"
	"github.com/alvor-technologies/iag-platform-go/approvalchain/chainhttp"
	"github.com/gin-gonic/gin"

	"github.com/iag/fleet-tool/backend/internal/approvals"
	"github.com/iag/fleet-tool/backend/internal/auth"
)

// With APPROVAL_CHAINS_FROM_DB on, fleet's five approval gates (request,
// assignment, dispatch, mileage, fuel) run on stored chains. Each gate still
// writes the stamp it always wrote — approved_at, dispatch_status, status — but
// only when its chain has finished: with one desk (the seeded default) that is
// the same moment as before; with more, the stamp waits for the last desk.
//
// Steps that are data entry stay code: assigning a vehicle and driver,
// submitting mileage, fulfilling fuel. So do the 409 ordering rules (gateOrder),
// which run before the chain is asked.

// errGateBlocked is returned by a gate's apply func when the record was in the
// wrong state after all (a concurrent change): the func has written its own 409
// and nothing is stamped or stored.
var errGateBlocked = errors.New("gate blocked")

// MountApprovalChains serves the shared admin API (list, history, draft,
// confirm, discard, reload) and the read API for the iag-admin "Approval chains"
// screen and the apps. A no-op when stored chains are off.
func MountApprovalChains(api *gin.RouterGroup, g *approvals.Gates) {
	if g == nil {
		return
	}
	h := &chainhttp.Handlers{
		Store:   g.Store,
		ActorID: func(c *gin.Context) string { return auth.OperatorName(c) },
		MayConfirmMoney: func(c *gin.Context) bool {
			return auth.HasPerm(c, "finance.confirm_money_approval_chains")
		},
	}
	signedIn := api.Group("", requireSignedIn)
	h.MountRead(signedIn)
	h.MountAdmin(api.Group("", auth.RequirePerm("manage_approval_chains")))
	// Where a record stands on a gate: who it waits on, and who has signed.
	signedIn.GET("/approval-progress/:gate/:id", func(c *gin.Context) {
		entity := approvals.EntityFor(c.Param("gate"))
		if entity == "" {
			c.JSON(http.StatusNotFound, gin.H{"error": "unknown approval gate"})
			return
		}
		p, ok, err := g.Progress(c.Request.Context(), entity, c.Param("id"), c.Param("gate"))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if !ok {
			c.JSON(http.StatusNotFound, gin.H{"error": "no approval has started on this record"})
			return
		}
		c.JSON(http.StatusOK, p)
	})
}

// gateGuard is the route check for an approval verb. Off, it is the permission
// check the verb always had. On, any signed-in caller reaches the handler and
// the chain decides: a desk added for a group that does not hold the fleet
// permission would otherwise never get past the route.
func gateGuard(g *approvals.Gates, perm string) gin.HandlerFunc {
	if g == nil {
		return auth.RequirePerm(perm)
	}
	return requireSignedIn
}

func requireSignedIn(c *gin.Context) {
	if !auth.IsAuthenticated(c) {
		apierr.Unauthorized(c, "authentication required")
		return
	}
	c.Next()
}

// denyPerm writes the 403 RequirePerm would have.
func denyPerm(c *gin.Context, perm string) {
	apierr.WriteWith(c, http.StatusForbidden, apierr.CodeForbidden,
		"permission denied: "+perm, gin.H{"required_permission": perm})
}

// gateDecision is what a handler needs back from runGate.
type gateDecision struct {
	// Pending: the decision was recorded but desks remain; nothing was stamped.
	Pending bool
	Outcome approvals.Outcome
}

// runGate applies one approve or reject decision through the gate's chain.
// apply writes the record's own stamp and is called only when the chain
// finishes. skipChain is for a decision that changes nothing a desk decides —
// approving what is already approved — which keeps today's idempotent path and
// the permission check it had. It returns ok=false after writing the response.
func runGate(c *gin.Context, g *approvals.Gates, chain, entity, id, requester string,
	amount float64, measures map[string]float64, approve bool, reason string, skipChain bool,
	apply func() error) (gateDecision, bool) {
	if skipChain {
		if perm := approvals.Perm(chain); !auth.HasPerm(c, perm) {
			denyPerm(c, perm)
			return gateDecision{}, false
		}
		if err := apply(); err != nil {
			respondGateApplyError(c, err)
			return gateDecision{}, false
		}
		return gateDecision{}, true
	}
	out, err := g.Decide(c.Request.Context(), approvals.DecideInput{
		Entity: entity, ID: id, Chain: chain, Requester: requester,
		Amount: amount, Measures: measures, Approve: approve, Reason: reason,
		Actor: approvals.Actor(c),
	}, func(_ context.Context) error { return apply() })
	if err != nil {
		if status, ok := approvals.HTTPStatus(err); ok {
			body := gin.H{"error": err.Error(), "gate": chain}
			if errors.Is(err, approvalchain.ErrForbidden) || errors.Is(err, approvalchain.ErrMissingPermission) {
				perm := approvals.Perm(chain)
				body = gin.H{"error": "permission denied: " + perm, "required_permission": perm, "gate": chain}
			}
			c.JSON(status, body)
			return gateDecision{}, false
		}
		respondGateApplyError(c, err)
		return gateDecision{}, false
	}
	return gateDecision{Pending: !out.Decided, Outcome: out}, true
}

func respondGateApplyError(c *gin.Context, err error) {
	if errors.Is(err, errGateBlocked) {
		return // the apply func has already written its 409
	}
	respondError(c, err)
}

// pendingBody is the answer when a decision was recorded but later desks remain:
// the record is unchanged, and the tracker says who it waits on now.
func pendingBody(chain string, d gateDecision) gin.H {
	return gin.H{
		"status":   "awaiting_next_desk",
		"gate":     chain,
		"progress": d.Outcome.Progress,
	}
}
