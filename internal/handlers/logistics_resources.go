package handlers

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/iag/fleet-tool/backend/internal/auth"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
)

// The Logistics desk's resources (migration 0069). The rules here are the ones
// the desk's form already applies, repeated server-side so a direct API call
// or a stale tab cannot skip them — above all, a shipment is Delivered only
// with a confirmed proof of delivery in good condition.

var shipmentStatuses = []string{"Draft", "Scheduled", "In transit", "Delivered", "Failed", "Cancelled"}

var shipmentDocumentStatuses = []string{"missing", "received", "query"}

// canonical returns the allowed value matching v case-insensitively, or "".
func canonical(v string, allowed []string) string {
	v = strings.TrimSpace(v)
	for _, a := range allowed {
		if strings.EqualFold(a, v) {
			return a
		}
	}
	return ""
}

const codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// mintCode returns prefix-XXXXXXXX from an unambiguous alphabet.
func mintCode(prefix string, n int) string {
	var b strings.Builder
	b.WriteString(prefix)
	b.WriteByte('-')
	for i := 0; i < n; i++ {
		k, err := rand.Int(rand.Reader, big.NewInt(int64(len(codeAlphabet))))
		if err != nil {
			k = big.NewInt(int64(time.Now().UnixNano() % int64(len(codeAlphabet))))
		}
		b.WriteByte(codeAlphabet[k.Int64()])
	}
	return b.String()
}

func nonNegative(name string, v *float64) error {
	if v != nil && *v < 0 {
		return fmt.Errorf("%s cannot be negative", name)
	}
	return nil
}

// errNoConfirmedPOD is returned when a shipment is moved to Delivered without
// a proof of delivery that confirms it.
var errNoConfirmedPOD = errors.New("a confirmed proof of delivery in good condition is required before a shipment can be Delivered")

// hasConfirmedPOD reports whether a POD for any of the shipment's keys
// (reference, id, tracking code) is delivered in good condition. Fleet's POD
// vocabulary is lowercase: status `delivered` is the desk's "Confirmed".
func hasConfirmedPOD(ctx context.Context, repo *store.Repository, s *models.Shipment) (bool, error) {
	keys := make([]string, 0, 3)
	for _, k := range []string{s.Reference, s.ID, s.TrackingCode} {
		if k = strings.TrimSpace(k); k != "" {
			keys = append(keys, strings.ToLower(k))
		}
	}
	if len(keys) == 0 {
		return false, nil
	}
	var ok bool
	err := repo.Pool().QueryRow(ctx,
		`SELECT EXISTS (
		   SELECT 1 FROM trip_pods
		    WHERE lower(shipment_ref) = ANY($1)
		      AND lower(status) = 'delivered'
		      AND lower(condition) = 'good')`, keys).Scan(&ok)
	return ok, err
}

// NewShipmentResource is the last-mile shipment.
func NewShipmentResource(repo *store.Repository) *Resource[models.Shipment, *models.Shipment] {
	r := &Resource[models.Shipment, *models.Shipment]{
		Repo: repo, Collection: repo.Shipments,
		Entity: "shipment", IDPrefix: "SHP",
	}
	hook := func(c *gin.Context, s *models.Shipment) error {
		s.Reference = strings.TrimSpace(s.Reference)
		s.Customer = strings.TrimSpace(s.Customer)
		if s.Kind = strings.TrimSpace(s.Kind); s.Kind == "" {
			s.Kind = "Last-mile"
		}
		if strings.EqualFold(s.Kind, "corridor") {
			return fmt.Errorf("corridor cargo is recorded as cargo, not as a last-mile shipment")
		}
		if s.Customer == "" {
			return fmt.Errorf("customer is required")
		}
		status := "Draft"
		if strings.TrimSpace(s.Status) != "" {
			if status = canonical(s.Status, shipmentStatuses); status == "" {
				return fmt.Errorf("status must be one of %s", strings.Join(shipmentStatuses, ", "))
			}
		}
		s.Status = status
		for name, v := range map[string]*float64{"weightKg": s.WeightKg, "declaredValue": s.DeclaredValue, "freightCharge": s.FreightCharge} {
			if err := nonNegative(name, v); err != nil {
				return err
			}
		}
		if s.Reference == "" {
			s.Reference = mintCode("SHP", 6)
		}
		if strings.TrimSpace(s.TrackingCode) == "" {
			s.TrackingCode = mintCode("TRK", 8)
		}

		// Delivered is checked on the way in, not on every later edit: a POD
		// disputed after the fact must not lock the shipment's notes.
		if s.Status == "Delivered" {
			wasDelivered := false
			if s.ID != "" {
				if before, err := repo.Shipments.Get(c.Request.Context(), s.ID); err == nil {
					wasDelivered = before.Status == "Delivered"
				}
			}
			if !wasDelivered {
				ok, err := hasConfirmedPOD(c.Request.Context(), repo, s)
				if err != nil {
					return fmt.Errorf("could not check proof of delivery: %w", err)
				}
				if !ok {
					return errNoConfirmedPOD
				}
			}
			if strings.TrimSpace(s.DeliveredDate) == "" {
				s.DeliveredDate = time.Now().UTC().Format("2006-01-02")
			}
		}
		return nil
	}
	r.BeforeCreate, r.BeforeUpdate = hook, hook
	return r
}

// NewNamedRouteResource is a route the desk plans with.
func NewNamedRouteResource(repo *store.Repository) *Resource[models.NamedRoute, *models.NamedRoute] {
	r := &Resource[models.NamedRoute, *models.NamedRoute]{
		Repo: repo, Collection: repo.NamedRoutes,
		Entity: "named_route", IDPrefix: "RTE",
	}
	hook := func(_ *gin.Context, n *models.NamedRoute) error {
		if strings.TrimSpace(n.Name) == "" {
			return fmt.Errorf("name is required")
		}
		if err := nonNegative("distanceKm", n.DistanceKm); err != nil {
			return err
		}
		if err := nonNegative("estHours", n.EstHours); err != nil {
			return err
		}
		if strings.TrimSpace(n.Status) == "" {
			n.Status = "Active"
		}
		return nil
	}
	r.BeforeCreate, r.BeforeUpdate = hook, hook
	return r
}

// NewLaneRateResource is one lane on the freight rate card.
func NewLaneRateResource(repo *store.Repository) *Resource[models.LaneRate, *models.LaneRate] {
	r := &Resource[models.LaneRate, *models.LaneRate]{
		Repo: repo, Collection: repo.LaneRates,
		Entity: "lane_rate", IDPrefix: "RATE",
	}
	hook := func(_ *gin.Context, l *models.LaneRate) error {
		l.FromLocation, l.ToLocation = strings.TrimSpace(l.FromLocation), strings.TrimSpace(l.ToLocation)
		if l.FromLocation == "" || l.ToLocation == "" {
			return fmt.Errorf("fromLocation and toLocation are required")
		}
		if strings.EqualFold(l.FromLocation, l.ToLocation) {
			return fmt.Errorf("a lane needs two different ends")
		}
		for name, v := range map[string]float64{"baseCharge": l.BaseCharge, "perTonne": l.PerTonne, "fuelSurchargePct": l.FuelSurchargePct, "borderFee": l.BorderFee} {
			if v < 0 {
				return fmt.Errorf("%s cannot be negative", name)
			}
		}
		if l.Currency = strings.ToUpper(strings.TrimSpace(l.Currency)); l.Currency == "" {
			l.Currency = "UGX"
		}
		if strings.TrimSpace(l.Status) == "" {
			l.Status = "Active"
		}
		return nil
	}
	r.BeforeCreate, r.BeforeUpdate = hook, hook
	return r
}

// NewRecordNoteResource is a note on a desk record. The author is whoever is
// signed in when it is written, and an edit keeps the original author.
func NewRecordNoteResource(repo *store.Repository) *Resource[models.RecordNote, *models.RecordNote] {
	r := &Resource[models.RecordNote, *models.RecordNote]{
		Repo: repo, Collection: repo.RecordNotes,
		Entity: "record_note", IDPrefix: "NOTE",
		ServerOwnedFields: map[string]string{"author": "set from the signed-in user"},
	}
	check := func(n *models.RecordNote) error {
		n.SubjectType = strings.ToLower(strings.TrimSpace(n.SubjectType))
		n.SubjectKey = strings.TrimSpace(n.SubjectKey)
		if n.SubjectType == "" || n.SubjectKey == "" {
			return fmt.Errorf("subjectType and subjectKey are required")
		}
		if strings.TrimSpace(n.Body) == "" {
			return fmt.Errorf("body is required")
		}
		return nil
	}
	r.BeforeCreate = func(c *gin.Context, n *models.RecordNote) error {
		if err := check(n); err != nil {
			return err
		}
		n.Author = auth.OperatorName(c)
		return nil
	}
	r.BeforeUpdate = func(c *gin.Context, n *models.RecordNote) error {
		if err := check(n); err != nil {
			return err
		}
		if before, err := repo.RecordNotes.Get(c.Request.Context(), n.ID); err == nil {
			n.Author = before.Author
		}
		return nil
	}
	return r
}

// NewShipmentDocumentResource is one required paper on one shipment.
func NewShipmentDocumentResource(repo *store.Repository) *Resource[models.ShipmentDocument, *models.ShipmentDocument] {
	r := &Resource[models.ShipmentDocument, *models.ShipmentDocument]{
		Repo: repo, Collection: repo.ShipmentDocuments,
		Entity: "shipment_document", IDPrefix: "SDOC",
	}
	hook := func(_ *gin.Context, d *models.ShipmentDocument) error {
		d.ShipmentRef, d.Name = strings.TrimSpace(d.ShipmentRef), strings.TrimSpace(d.Name)
		if d.ShipmentRef == "" || d.Name == "" {
			return fmt.Errorf("shipmentRef and name are required")
		}
		status := "missing"
		if strings.TrimSpace(d.Status) != "" {
			if status = canonical(d.Status, shipmentDocumentStatuses); status == "" {
				return fmt.Errorf("status must be one of %s", strings.Join(shipmentDocumentStatuses, ", "))
			}
		}
		d.Status = status
		return nil
	}
	r.BeforeCreate, r.BeforeUpdate = hook, hook
	return r
}

// RegisterLogisticsResources mounts the 0069 resources.
func RegisterLogisticsResources(api *gin.RouterGroup, repo *store.Repository) {
	NewShipmentResource(repo).Register(api, "/shipments")
	NewNamedRouteResource(repo).Register(api, "/named-routes")
	NewLaneRateResource(repo).Register(api, "/lane-rates")
	NewRecordNoteResource(repo).Register(api, "/record-notes")
	NewShipmentDocumentResource(repo).Register(api, "/shipment-documents")
}
