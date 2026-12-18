package handlers

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/iag/fleet-tool/backend/internal/auth"
	"github.com/iag/fleet-tool/backend/internal/events"
	"github.com/iag/fleet-tool/backend/internal/models"
)

// Withdrawing a vehicle request (0074).
//
// Logistics and Distribution send Fleet vehicle requests. Until Fleet releases
// the vehicle, the person who sent one may withdraw it (or anyone who manages
// Fleet's requests). The request stays, marked withdrawn with who, when and
// why; it can then no longer be assigned, approved or released.

const requestWithdrawn = "withdrawn"

// teamWithdrawApps: the permission that lets a team's lead withdraw any
// request that team's app sent.
var teamWithdrawApps = map[string]string{
	"logistics":    "withdraw_logistics_requests",
	"distribution": "withdraw_distribution_requests",
}

type withdrawBody struct {
	Reason string `json:"reason"`
}

// withdrawRefusal says why a request can no longer be withdrawn, or "".
func withdrawRefusal(r models.ServiceRequest) string {
	switch {
	case r.DeployedAt != "":
		return "Fleet has already released the vehicle for this request; ask Fleet to cancel the trip"
	case r.Status == requestWithdrawn:
		return "this request was already withdrawn"
	case r.Status == "rejected":
		return "Fleet already declined this request"
	case r.Status == "completed":
		return "this request is already completed"
	}
	return ""
}

// senderName is who a request is recorded as sent by: the person's name, else
// their email. Never the token subject, which can be an id and the request
// list shows this.
func senderName(c *gin.Context) string {
	claims, ok := auth.PlatformClaimsFromContext(c)
	if !ok || claims == nil {
		return ""
	}
	if n := strings.TrimSpace(claims.Name); n != "" {
		return n
	}
	return strings.TrimSpace(claims.Email)
}

// mayWithdraw: the person who sent it, their team's lead (any request the
// team's app sent: withdraw_logistics_requests, withdraw_distribution_requests),
// or a Fleet request manager.
func mayWithdraw(c *gin.Context, r models.ServiceRequest) bool {
	if auth.HasPerm(c, "change_service_request") {
		return true
	}
	if app := teamWithdrawApps[r.SourceApp]; app != "" && auth.HasPerm(c, app) {
		return true
	}
	sender := strings.TrimSpace(r.CreatedBy)
	return sender != "" && strings.EqualFold(sender, senderName(c))
}

func (w *Workflows) withdrawRequest(c *gin.Context) {
	var body withdrawBody
	if c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	reason := strings.TrimSpace(body.Reason)
	if len(reason) > 500 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "keep the reason under 500 characters"})
		return
	}
	id := c.Param("id")
	ctx := c.Request.Context()
	user := senderName(c)
	if user == "" {
		user = currentUser(c, w.Repo)
	}

	req, err := w.Repo.Requests.Get(ctx, id)
	if err != nil {
		respondError(c, err)
		return
	}
	if !mayWithdraw(c, req) {
		c.JSON(http.StatusForbidden, gin.H{"error": "only the person who sent this request, their team's lead, or Fleet can withdraw it"})
		return
	}
	if why := withdrawRefusal(req); why != "" {
		c.JSON(http.StatusConflict, gin.H{"error": why})
		return
	}

	// Checked again on the locked row: Fleet may have released the vehicle
	// between the read above and this write, and that release must win.
	refused := ""
	updated, err := w.Repo.Requests.Update(ctx, id, func(r *models.ServiceRequest) {
		if refused = withdrawRefusal(*r); refused != "" {
			return // unchanged; the UPDATE writes the row back as it was
		}
		r.Status = requestWithdrawn
		r.WithdrawnAt = nowISO()
		r.WithdrawnBy = user
		r.WithdrawReason = reason
	})
	if err != nil {
		respondError(c, err)
		return
	}
	if refused != "" {
		c.JSON(http.StatusConflict, gin.H{"error": refused})
		return
	}
	w.Repo.LogBest(ctx, "withdraw", "request", id, reason, user)
	w.emitFleet(ctx, events.TypeServiceRequestWithdrawn, map[string]string{
		"requestId": id, "sourceApp": req.SourceApp, "sourceRef": req.SourceRef, "withdrawnBy": user,
	}, id)
	c.JSON(http.StatusOK, updated)
}

// notWithdrawn stops the assign / approve / release steps on a withdrawn request.
func (w *Workflows) notWithdrawn(c *gin.Context) {
	req, err := w.Repo.Requests.Get(c.Request.Context(), c.Param("id"))
	if err != nil {
		respondError(c, err)
		c.Abort()
		return
	}
	if req.Status == requestWithdrawn {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "this request was withdrawn by the person who sent it"})
		return
	}
	c.Next()
}
