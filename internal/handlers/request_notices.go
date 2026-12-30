package handlers

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/iag/fleet-tool/backend/internal/auth"
	"github.com/iag/fleet-tool/backend/internal/events"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
)

// Emails about requests, sent by iag-notifications: a new vehicle or fuel
// request goes to the people who decide on it, its decision to whoever sent it,
// and an approved fuel request to Procurement, who import it as a requisition.
//
// Who that is, is kept in Fleet Settings (request_email_lists). A list with
// nobody on it uses the desk's own list in iag-notifications, and
// NOTIFY_DEFAULT_RECIPIENT until that has someone on it. All best effort: the
// request is saved either way.

const (
	senderFuelRequest = "fuel_request"
	senderRequest     = "service_request"

	listVehicle     = "vehicle"
	listFuel        = "fuel"
	listProcurement = "procurement"
)

// deskOf is the iag-notifications audience behind each list.
var deskOf = map[string]string{
	listVehicle:     "approvals.fleet",
	listFuel:        "approvals.fleet",
	listProcurement: "approvals.procurement",
}

// FleetAppURL is where the links in these emails point.
func FleetAppURL() string { return appURL("FLEET_APP_URL", "https://iag-fleet.vercel.app") }

// ProcurementAppURL is where Procurement's own email points.
func ProcurementAppURL() string {
	return appURL("PROCUREMENT_APP_URL", "https://iag-procurement-inspireafrcagroup.vercel.app")
}

func appURL(key, def string) string {
	if u := strings.TrimRight(strings.TrimSpace(os.Getenv(key)), "/"); u != "" {
		return u
	}
	return def
}

// canReceiveMail leaves out the made-up .local addresses of platform accounts.
func canReceiveMail(email string) bool {
	at := strings.LastIndex(email, "@")
	return at > 0 && at < len(email)-1 && !strings.HasSuffix(strings.ToLower(email), ".local")
}

// rememberSender keeps the address on the caller's own sign-in with the
// request. Another service's request has no person to write back to.
func rememberSender(c *gin.Context, repo *store.Repository, requestType, id string) {
	claims, ok := auth.PlatformClaimsFromContext(c)
	if !ok || claims == nil || claims.IsService() || repo == nil || repo.Notifications == nil {
		return
	}
	email := strings.TrimSpace(claims.Email)
	if !canReceiveMail(email) {
		return
	}
	if err := repo.Notifications.RememberSender(c.Request.Context(), requestType, id, email); err != nil {
		slog.Warn("request sender not kept; the decision will go to the desk", "type", requestType, "err", err)
	}
}

// tellList emails everyone on a list, or its desk when nobody is on it. One
// email each, so nobody's address is shown to the others.
func tellList(ctx context.Context, ev *events.Bus, repo *store.Repository, list, template, title, body, href string) {
	if !ev.Enabled() {
		return
	}
	vars := map[string]string{"Title": title, "Body": body, "Href": href}
	var emails []string
	if repo != nil && repo.Notifications != nil {
		lists, err := repo.Notifications.EmailLists(ctx)
		if err != nil {
			slog.Warn("request email list not read; using the desk", "list", list, "err", err)
		}
		emails = lists[list]
	}
	for _, to := range emails {
		ev.PublishFleetAlertTo(ctx, "email", "", to, template, vars)
	}
	if len(emails) == 0 {
		ev.PublishFleetAlertTo(ctx, "email", deskOf[list], events.DefaultNotifyRecipient(), template, vars)
	}
}

// tellSender emails the person who sent the request, or the list that decides
// on such requests when they cannot be reached.
func tellSender(ctx context.Context, ev *events.Bus, repo *store.Repository, requestType, list, id, title, body, href string) {
	if !ev.Enabled() {
		return
	}
	if repo != nil && repo.Notifications != nil {
		email, err := repo.Notifications.SenderEmail(ctx, requestType, id)
		if err != nil {
			slog.Warn("request sender lookup failed", "type", requestType, "err", err)
		}
		if email != "" {
			ev.PublishFleetAlertTo(ctx, "email", "", email, "approval.decision", map[string]string{
				"Title": title, "Body": body, "Href": href,
			})
			return
		}
	}
	tellList(ctx, ev, repo, list, "approval.decision", title, body, href)
}

func askedBy(name, dept string) string {
	name, dept = strings.TrimSpace(name), strings.TrimSpace(dept)
	switch {
	case name == "":
		name = "someone"
		fallthrough
	case dept == "":
		return name
	}
	return name + " (" + dept + ")"
}

func withReason(body, notes string) string {
	if notes = strings.TrimSpace(notes); notes != "" {
		body += " Note: " + notes
	}
	return body
}

// fuelName is the number people quote, never the database id.
func fuelName(r models.FuelRequest) string {
	return strings.TrimSpace("Fuel request " + r.RequestNo)
}

func fuelAmount(r models.FuelRequest) string {
	s := fmt.Sprintf("%.2f litres", r.RequestedLitres)
	if st := strings.TrimSpace(r.Station); st != "" {
		s += " at " + st
	}
	return s
}

func tellDeskOfFuelRequest(ctx context.Context, ev *events.Bus, repo *store.Repository, r models.FuelRequest) {
	if r.Status != "submitted" {
		return
	}
	tellList(ctx, ev, repo, listFuel, "approval.pending", fuelName(r)+" is waiting for a decision",
		withReason(fmt.Sprintf("%s asked for %s.", askedBy(r.RequesterName, r.RequesterDept), fuelAmount(r)), r.Notes),
		FleetAppURL()+"/fuel-requests")
}

// tellProcurement says an approved fuel request is now theirs to source.
func tellProcurement(ctx context.Context, ev *events.Bus, repo *store.Repository, r models.FuelRequest) {
	if r.Status != "approved" {
		return
	}
	body := fmt.Sprintf("%s asked for %s. Fleet approved it and sent it to Procurement as a purchase requisition.",
		askedBy(r.RequesterName, r.RequesterDept), fuelAmount(r))
	if r.EstTotal > 0 {
		body += fmt.Sprintf(" Estimated cost: %s %.0f.", envOr("FLEET_FUEL_CURRENCY", "UGX"), r.EstTotal)
	}
	tellList(ctx, ev, repo, listProcurement, "approval.pending", fuelName(r)+" is ready for Procurement",
		withReason(body, r.ReviewerNotes), ProcurementAppURL()+"/procurement-desk")
}

// requestTrip describes a vehicle request, which has no number of its own.
func requestTrip(r models.ServiceRequest) string {
	s := strings.TrimSpace(r.Purpose)
	if s == "" {
		s = "Vehicle"
	}
	if d := strings.TrimSpace(r.Destination); d != "" {
		s += " to " + d
	}
	if day, _, _ := strings.Cut(r.StartDate, "T"); day != "" {
		s += " on " + day
	}
	return s
}

func tellDeskOfRequest(ctx context.Context, ev *events.Bus, repo *store.Repository, r models.ServiceRequest) {
	if r.Status != "submitted" {
		return
	}
	body := fmt.Sprintf("%s asked for a vehicle: %s.", askedBy(r.RequesterName, r.RequesterDept), requestTrip(r))
	if u := strings.TrimSpace(r.Urgency); u != "" {
		body += " Urgency: " + u + "."
	}
	tellList(ctx, ev, repo, listVehicle, "approval.pending", "A vehicle request is waiting for a decision", body, FleetAppURL()+"/requests")
}

func tellSenderOfDecision(ctx context.Context, ev *events.Bus, repo *store.Repository, before, after models.ServiceRequest) {
	if before.Status == after.Status || (after.Status != "approved" && after.Status != "rejected") {
		return
	}
	tellSender(ctx, ev, repo, senderRequest, listVehicle, after.ID, "Vehicle request "+after.Status,
		withReason(fmt.Sprintf("The vehicle request from %s was %s: %s.",
			askedBy(after.RequesterName, after.RequesterDept), after.Status, requestTrip(after)), after.ReviewerNotes),
		FleetAppURL()+"/requests")
}
