package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/iag/fleet-tool/backend/internal/auth"
	"github.com/iag/fleet-tool/backend/internal/events"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/procurementclient"
	"github.com/iag/fleet-tool/backend/internal/store"
)

// A Fleet purchase order is approved twice. Fleet's own department approves it
// here (fleet.approve_purchase_order); it then goes to Procurement as a
// requisition, and Procurement's desks sign for the amount. Who signs there is
// Procurement's rule, not Fleet's, so nothing here looks at the total.
//
//	Awaiting approval -> With Procurement -> Ordered -> Partly received -> Received
//	                          |-> Declined by Procurement
//
// Without the Procurement link an approved order is simply Ordered.

const (
	poWithProcurement = "With Procurement"
	poOrdered         = "Ordered"
	poDeclined        = "Declined by Procurement"
	poCancelled       = "Cancelled"
)

// poServerFields are written here only; what a form sends for them is ignored.
var poServerFields = []string{"approvedBy", "approvedAt", "procurementNumber", "procurementStatus"}

// poApprovedFields are what the approval was given for.
var poApprovedFields = []string{"supplier", "part", "quantity", "unitCost"}

// PurchaseOrders is the life of a Fleet purchase order.
type PurchaseOrders struct {
	Repo        *store.Repository
	Events      *events.Bus
	Procurement *procurementclient.Client
}

// handsOn reports whether approved orders go to Procurement.
func (p *PurchaseOrders) handsOn() bool {
	return p != nil && p.Procurement != nil && p.Events.Enabled()
}

func poStatus(r *models.DeskRecord) string {
	if r == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(r.Data["status"]))
}

// poApproved reports a status only an approved order has.
func poApproved(status string) bool {
	switch status {
	case "with procurement", "ordered", "partly received", "received":
		return true
	}
	return false
}

func poClosed(status string) bool {
	return status == "cancelled" || status == "declined by procurement"
}

// guard judges a save on the server and sets the status it ends up with. old is
// the stored record, nil on create.
func (p *PurchaseOrders) guard(c *gin.Context, r, old *models.DeskRecord) error {
	if r.Data == nil {
		r.Data = models.DeskFields{}
	}
	now, was := poStatus(r), poStatus(old)
	for _, k := range poServerFields {
		delete(r.Data, k)
		if old != nil && old.Data[k] != "" {
			r.Data[k] = old.Data[k]
		}
	}

	if poApproved(was) {
		for _, k := range poApprovedFields {
			v, sent := r.Data[k]
			if !sent {
				r.Data[k] = old.Data[k]
			} else if !sameValue(v, old.Data[k]) {
				return fmt.Errorf("%w: this order is already approved, so its supplier, part, quantity and cost cannot change. Cancel it and raise a new one", errNotAllowed)
			}
		}
	}
	if now == was {
		return nil
	}

	handsOn := p.handsOn()
	switch {
	case poClosed(was):
		return fmt.Errorf("%w: this order is closed. Raise a new one", errNotAllowed)

	case now == "declined by procurement":
		return fmt.Errorf("%w: only Procurement can decline an order this way", errNotAllowed)

	case poApproved(now) && !poApproved(was):
		if !auth.HasPerm(c, "approve_purchase_order") {
			return fmt.Errorf("%w: this order needs someone in Fleet who is allowed to approve orders", errNotAllowed)
		}
		if handsOn && (now == "partly received" || now == "received") && old != nil {
			return fmt.Errorf("%w: Procurement has to approve this order before anything is received on it", errNotAllowed)
		}
		if now == "ordered" || now == "with procurement" {
			for _, k := range []string{"supplier", "part"} {
				if strings.TrimSpace(r.Data[k]) == "" {
					return fmt.Errorf("%w: fill in the %s before approving the order", errInvalidDeskRecord, k)
				}
			}
			if deskNum(r.Data["quantity"]) <= 0 || deskNum(r.Data["unitCost"]) <= 0 {
				return fmt.Errorf("%w: fill in the quantity and unit cost before approving the order", errInvalidDeskRecord)
			}
			if why := overDepartmentLimit(c, p.Procurement, poTotal(*r), false); why != "" {
				return fmt.Errorf("%w: %s", errNotAllowed, why)
			}
			r.Data["status"] = poOrdered
			if handsOn {
				r.Data["status"] = poWithProcurement
			}
		}
		r.Data["approvedBy"] = auth.OperatorName(c)
		r.Data["approvedAt"] = nowISO()

	case was == "with procurement" && now == "ordered" && handsOn:
		// The app before this rule marked an approved order Ordered itself.
		r.Data["status"] = poWithProcurement

	case was == "with procurement" && poApproved(now) && handsOn:
		return fmt.Errorf("%w: Procurement has not approved this order yet", errNotAllowed)

	case now == "cancelled" && poApproved(was):
		return p.mayCancel(c.Request.Context(), old)

	case poApproved(was) && !poApproved(now):
		return fmt.Errorf("%w: an approved order cannot go back. Cancel it and raise a new one", errNotAllowed)

	case now == "with procurement":
		return fmt.Errorf("%w: this order has already been through Procurement", errNotAllowed)
	}
	return nil
}

// fleetDepartment is this service's department on Procurement's list of who may
// approve how much.
const fleetDepartment = "FLEET"

// overDepartmentLimit says why the caller may not approve this amount for
// Fleet, "" when they may. Procurement and Finance set the limits. When
// Procurement cannot be reached, failOpen decides.
func overDepartmentLimit(c *gin.Context, client *procurementclient.Client, amount float64, failOpen bool) string {
	claims, ok := auth.PlatformClaimsFromContext(c)
	if client == nil || !ok || claims == nil {
		return ""
	}
	why, err := client.MayApprove(c.Request.Context(), fleetDepartment, claims.Email, claims.Groups, amount)
	if err != nil {
		slog.Warn("approval limit: Procurement not reached", "err", err)
		if failOpen {
			return ""
		}
		return "Your approval limit could not be checked with Procurement. Try again shortly."
	}
	return why
}

// mayCancel refuses an order Procurement has already placed with the supplier:
// cancelling it here would leave theirs standing.
func (p *PurchaseOrders) mayCancel(ctx context.Context, old *models.DeskRecord) error {
	if !p.handsOn() || old.Data["approvedAt"] == "" {
		return nil
	}
	req, err := p.Procurement.GetRequisitionByOrigin(ctx, old.ID)
	if errors.Is(err, procurementclient.ErrRequisitionNotFound) {
		return nil
	}
	if err != nil {
		slog.Warn("purchase order cancel: Procurement not reached", "order", old.ID, "err", err)
		return fmt.Errorf("%w: Procurement could not be reached, so the order was not cancelled. Try again shortly", errNotAllowed)
	}
	switch strings.ToLower(strings.TrimSpace(req.Status)) {
	case "ordered", "closed", "fulfilled":
		return fmt.Errorf("%w: Procurement has already placed this order with the supplier. Ask them to cancel it", errNotAllowed)
	}
	return nil
}

func sameValue(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	return a == b || deskNum(a) != 0 && deskNum(a) == deskNum(b)
}

// saved tells Procurement about an order that was just approved or cancelled.
func (p *PurchaseOrders) saved(ctx context.Context, before *models.DeskRecord, after models.DeskRecord) {
	if after.Kind != "purchase-order" || !p.handsOn() {
		return
	}
	was, now := poStatus(before), poStatus(&after)
	switch {
	case now == "with procurement" && was != now:
		p.send(ctx, after)
		tellList(ctx, p.Events, p.Repo, listProcurement, "approval.pending", poName(after)+" is ready for Procurement",
			fmt.Sprintf("Fleet approved an order for %s × %s from %s, %s %.0f, and sent it to Procurement as a purchase requisition.",
				after.Data["quantity"], after.Data["part"], after.Data["supplier"], envOr("FLEET_FUEL_CURRENCY", "UGX"), poTotal(after)),
			ProcurementAppURL()+"/procurement-desk")
	case now == "cancelled" && poApproved(was) && after.Data["approvedAt"] != "":
		p.Events.PublishFleet(ctx, events.TypePurchaseOrderCancelled, events.FleetEventData(map[string]string{
			"orderId": after.ID,
		}), after.ID, after.ID)
	}
}

// send publishes an approved order. Procurement takes each order once, so
// sending it again is harmless.
func (p *PurchaseOrders) send(ctx context.Context, r models.DeskRecord) {
	p.Events.PublishFleet(ctx, events.TypePurchaseOrderApproved, events.FleetEventData(map[string]string{
		"orderId":      r.ID,
		"reference":    r.Data["reference"],
		"supplier":     r.Data["supplier"],
		"part":         r.Data["part"],
		"quantity":     fmt.Sprint(deskNum(r.Data["quantity"])),
		"unitCost":     fmt.Sprintf("%.2f", deskNum(r.Data["unitCost"])),
		"total":        fmt.Sprintf("%.2f", poTotal(r)),
		"currency":     envOr("FLEET_FUEL_CURRENCY", "UGX"),
		"dept":         r.Data["department"],
		"expectedDate": r.Data["expectedDate"],
		"approvedBy":   r.Data["approvedBy"],
		"notes":        r.Data["notes"],
	}), r.ID, r.ID)
}

func poTotal(r models.DeskRecord) float64 {
	return deskNum(r.Data["quantity"]) * deskNum(r.Data["unitCost"])
}

// poName is the number people quote, never the database id.
func poName(r models.DeskRecord) string {
	return strings.TrimSpace("Fleet order " + strings.TrimSpace(r.Data["reference"]))
}

// poAfterProcurement is the order's status for what Procurement has decided;
// "" while it is still deciding.
func poAfterProcurement(status string) string {
	s := strings.ToLower(strings.TrimSpace(status))
	switch {
	case procurementAuthorizedStatuses[s], s == "ordered", s == "closed", s == "fulfilled":
		return poOrdered
	case s == "rejected":
		return poDeclined
	case s == "cancelled":
		return poCancelled
	}
	return ""
}

// poResendAfter is how long Procurement has to take an order before it is sent
// again: long enough for a queue, short enough that a lost message is not
// waited on for a day.
const poResendAfter = 15 * time.Minute

// Sync brings Procurement's decision back onto every order that waits for one.
func (p *PurchaseOrders) Sync(ctx context.Context) error {
	if !p.handsOn() {
		return nil
	}
	orders, err := p.Repo.PurchaseOrdersWithProcurement(ctx)
	if err != nil {
		return err
	}
	for _, o := range orders {
		req, err := p.Procurement.GetRequisitionByOrigin(ctx, o.ID)
		if errors.Is(err, procurementclient.ErrRequisitionNotFound) {
			sent, perr := time.Parse(time.RFC3339, o.Data["approvedAt"])
			if perr == nil && time.Since(sent) > poResendAfter {
				p.send(ctx, o)
			}
			continue
		}
		if err != nil {
			return err // Procurement is down for all of them; the next run tries again
		}
		next := poAfterProcurement(req.Status)
		if next == "" && o.Data["procurementStatus"] == req.Status && o.Data["procurementNumber"] == req.DocNo {
			continue
		}
		_, err = p.Repo.DeskRecords.Update(ctx, o.ID, func(r *models.DeskRecord) {
			if poStatus(r) != "with procurement" {
				return // somebody cancelled it meanwhile
			}
			// A copy: the map read from the store is shared with the caller.
			data := models.DeskFields{}
			for k, v := range r.Data {
				data[k] = v
			}
			data["procurementStatus"], data["procurementNumber"] = req.Status, req.DocNo
			if next != "" {
				data["status"] = next
			}
			r.Data = data
		})
		if err != nil {
			slog.Warn("purchase order: Procurement's decision not saved", "order", o.ID, "err", err)
			continue
		}
		if next != "" {
			p.Repo.LogBest(ctx, "procurement_decision", "desk_record", o.ID, next, "Procurement")
		}
	}
	return nil
}

// Run keeps orders in step with Procurement until ctx is done. Every replica
// may run it: a second pass finds nothing left to change.
func (p *PurchaseOrders) Run(ctx context.Context, every time.Duration) {
	if !p.handsOn() {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		runCtx, cancel := context.WithTimeout(ctx, every)
		if err := p.Sync(runCtx); err != nil && ctx.Err() == nil {
			slog.Warn("purchase orders: Procurement not read", "err", err)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
