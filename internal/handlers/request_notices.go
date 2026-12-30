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
// request goes to the Fleet desk, its decision to whoever sent it.
//
// The desk is the audience "approvals.fleet", whose addresses an administrator
// keeps in the notifications service. NOTIFY_DEFAULT_RECIPIENT stands in until
// that list has someone on it. All best effort: the request is saved either way.

const (
	fleetDesk         = "approvals.fleet"
	senderFuelRequest = "fuel_request"
	senderRequest     = "service_request"
)

// FleetAppURL is where the links in these emails point.
func FleetAppURL() string {
	if u := strings.TrimRight(strings.TrimSpace(os.Getenv("FLEET_APP_URL")), "/"); u != "" {
		return u
	}
	return "https://iag-fleet.vercel.app"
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

func tellDesk(ctx context.Context, ev *events.Bus, title, body, page string) {
	if !ev.Enabled() {
		return
	}
	ev.PublishFleetAlertTo(ctx, "email", fleetDesk, events.DefaultNotifyRecipient(), "approval.pending", map[string]string{
		"Title": title, "Body": body, "Href": FleetAppURL() + page,
	})
}

// tellSender emails the person who sent the request. A named person carries no
// audience: that would redirect their email to the desk. Only when they cannot
// be reached does the desk stand in.
func tellSender(ctx context.Context, ev *events.Bus, repo *store.Repository, requestType, id, title, body, page string) {
	if !ev.Enabled() {
		return
	}
	recipient, audience := "", ""
	if repo != nil && repo.Notifications != nil {
		email, err := repo.Notifications.SenderEmail(ctx, requestType, id)
		if err != nil {
			slog.Warn("request sender lookup failed", "type", requestType, "err", err)
		}
		recipient = email
	}
	if recipient == "" {
		recipient, audience = events.DefaultNotifyRecipient(), fleetDesk
	}
	ev.PublishFleetAlertTo(ctx, "email", audience, recipient, "approval.decision", map[string]string{
		"Title": title, "Body": body, "Href": FleetAppURL() + page,
	})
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

func tellDeskOfFuelRequest(ctx context.Context, ev *events.Bus, r models.FuelRequest) {
	if r.Status != "submitted" {
		return
	}
	tellDesk(ctx, ev, fuelName(r)+" is waiting for a decision",
		withReason(fmt.Sprintf("%s asked for %s.", askedBy(r.RequesterName, r.RequesterDept), fuelAmount(r)), r.Notes),
		"/fuel-requests")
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

func tellDeskOfRequest(ctx context.Context, ev *events.Bus, r models.ServiceRequest) {
	if r.Status != "submitted" {
		return
	}
	body := fmt.Sprintf("%s asked for a vehicle: %s.", askedBy(r.RequesterName, r.RequesterDept), requestTrip(r))
	if u := strings.TrimSpace(r.Urgency); u != "" {
		body += " Urgency: " + u + "."
	}
	tellDesk(ctx, ev, "A vehicle request is waiting for a decision", body, "/requests")
}

func tellSenderOfDecision(ctx context.Context, ev *events.Bus, repo *store.Repository, before, after models.ServiceRequest) {
	if before.Status == after.Status || (after.Status != "approved" && after.Status != "rejected") {
		return
	}
	tellSender(ctx, ev, repo, senderRequest, after.ID, "Vehicle request "+after.Status,
		withReason(fmt.Sprintf("The vehicle request from %s was %s: %s.",
			askedBy(after.RequesterName, after.RequesterDept), after.Status, requestTrip(after)), after.ReviewerNotes),
		"/requests")
}
