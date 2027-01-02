// Package events publishes fleet domain events to iag.fleet on the IAG bus
// (Redpanda/Kafka). Post-cutover this is the ONLY topic fleet writes to —
// cross-domain consumers (notifications, finance) subscribe to iag.fleet and
// do their own translation.
package events

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/segmentio/kafka-go"
)

const (
	SpecVersion = "1.0"
	Source      = "iag.fleet"

	// TopicFleet is the canonical fleet domain topic.
	TopicFleet = "iag.fleet"

	// Domain event types emitted by fleet. Consumers in OTHER services
	// (notifications, finance, …) subscribe to iag.fleet and key off
	// these type strings.
	TypeFleetAlertRaised        = "fleet.alert.raised"
	TypeFinanceFuelRecorded     = "fleet.fuel.recorded"
	TypeVehicleCreated          = "fleet.vehicle.created"
	TypeVehicleUpdated          = "fleet.vehicle.updated"
	TypeVehicleDeleted          = "fleet.vehicle.deleted"
	TypeVehicleStatusChanged    = "fleet.vehicle.status_changed"
	TypeJMPCompleted            = "fleet.jmp.completed"
	TypeJMPCancelled            = "fleet.jmp.cancelled"
	TypeCargoStageAdvanced      = "fleet.cargo.stage_advanced"
	TypeCargoOffloaded          = "fleet.cargo.offloaded"
	TypeComplianceExpiring      = "fleet.compliance.expiring"
	TypeComplianceRenewed       = "fleet.compliance.renewed"
	TypeMaintenanceCreated      = "fleet.maintenance.created"
	TypeMaintenanceCompleted    = "fleet.maintenance.completed"
	TypePMDue                   = "fleet.pm.due"
	TypeTelemetryRefuelDetected = "fleet.telemetry.refuel_detected"
	TypeTelemetryFuelAnomaly    = "fleet.telemetry.fuel_anomaly"
	TypeServiceRequestAssigned  = "fleet.service_request.assigned"
	TypeFuelRequestApproved     = "fleet.fuel.request_approved"
	// TypeFuelRequestCancelled withdraws an approved fuel request, so
	// procurement can withdraw the requisition it imported and release the
	// budget it reserved for it.
	TypeFuelRequestCancelled = "fleet.fuel.request_cancelled"
	// TypeFuelRequestSnapshot carries one past fuel request in its final state
	// (and the fill that closed it), for procurement's history back-fill. Sent
	// only by POST /admin/fuel-requests/republish; live changes keep using the
	// approved / cancelled / recorded events.
	TypeFuelRequestSnapshot = "fleet.fuel.request_snapshot"
	// A purchase order Fleet's department approved, for Procurement to import
	// as a requisition, and one cancelled after that.
	TypePurchaseOrderApproved  = "fleet.purchase_order.approved"
	TypePurchaseOrderCancelled = "fleet.purchase_order.cancelled"
	// Dispatch-chain approval gates (independent of one another).
	TypeServiceRequestApproved           = "fleet.service_request.approved"
	TypeServiceRequestAssignmentApproved = "fleet.service_request.assignment_approved"
	TypeJMPDispatchApproved              = "fleet.jmp.dispatch_approved"
	TypeServiceRequestDeployed           = "fleet.service_request.deployed"
	TypeServiceRequestWithdrawn          = "fleet.service_request.withdrawn"
)

type outboxEnqueuer interface {
	Enqueue(ctx context.Context, eventType, key string, payload any) error
	EnqueueTx(ctx context.Context, tx pgx.Tx, eventType, key string, payload any) error
}

// Bus publishes fleet domain events to iag.fleet.
type Bus struct {
	fleetWriter *kafka.Writer
	enabled     bool
	store       outboxEnqueuer
}

// Config for optional Kafka publishing.
type Config struct {
	Brokers []string
	Enabled bool
}

// NewFromEnv builds a bus from EVENT_BUS_ENABLED and KAFKA_BROKERS.
func NewFromEnv() *Bus {
	return New(Config{
		Brokers: ParseBrokers(os.Getenv("KAFKA_BROKERS")),
		Enabled: strings.EqualFold(os.Getenv("EVENT_BUS_ENABLED"), "true"),
	})
}

// New constructs a Bus. Disabled bus is a safe no-op.
func New(cfg Config) *Bus {
	if !cfg.Enabled || len(cfg.Brokers) == 0 {
		return &Bus{enabled: false}
	}
	transport := &kafka.Transport{ClientID: Source}
	return &Bus{
		enabled: true,
		fleetWriter: &kafka.Writer{
			Addr:         kafka.TCP(cfg.Brokers...),
			Topic:        TopicFleet,
			Balancer:     &kafka.LeastBytes{},
			RequiredAcks: kafka.RequireAll,
			Transport:    transport,
		},
	}
}

// Close shuts down the underlying writer.
func (b *Bus) Close() error {
	if b == nil || !b.enabled {
		return nil
	}
	return b.fleetWriter.Close()
}

// Enabled reports whether Kafka publishing is active.
func (b *Bus) Enabled() bool { return b != nil && b.enabled }

// UsesOutbox reports whether an outbox is attached, i.e. whether events are
// durably queued for the relay instead of written straight to Kafka. Note this
// says nothing about atomicity: only PublishFleetTx enqueues inside the
// caller's transaction. PublishFleet still writes on a pooled connection.
func (b *Bus) UsesOutbox() bool { return b != nil && b.store != nil }

// SetOutbox attaches the transactional outbox store.
func (b *Bus) SetOutbox(store outboxEnqueuer) {
	if b == nil {
		return
	}
	b.store = store
}

// PlatformEvent is the canonical IAG envelope (mirrors @iag/events).
type PlatformEvent struct {
	ID            string         `json:"id"`
	Type          string         `json:"type"`
	Time          string         `json:"time"`
	Source        string         `json:"source"`
	SpecVersion   string         `json:"specversion"`
	CorrelationID string         `json:"correlationId,omitempty"`
	CausationID   string         `json:"causationId,omitempty"`
	Data          map[string]any `json:"data"`
}

func (b *Bus) publish(ctx context.Context, evt PlatformEvent, key string) error {
	if !b.enabled || b.fleetWriter == nil {
		return nil
	}
	if evt.ID == "" {
		evt.ID = uuid.NewString()
	}
	if evt.Time == "" {
		evt.Time = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if evt.Source == "" {
		evt.Source = Source
	}
	if evt.SpecVersion == "" {
		evt.SpecVersion = SpecVersion
	}
	body, err := json.Marshal(evt)
	if err != nil {
		return err
	}
	if key == "" {
		key = evt.ID
	}
	// No Topic here. fleetWriter is dedicated to TopicFleet and carries it, and
	// kafka-go rejects a Message that sets Topic when the Writer already has one
	// ("Topic must not be specified for both Writer and Message"). That error is
	// returned before anything is sent, so every publish failed, silently from
	// the caller's side, and the outbox retried until the rows dead-lettered.
	return b.fleetWriter.WriteMessages(ctx, kafka.Message{
		Key:   []byte(key),
		Value: body,
		Headers: []kafka.Header{
			{Key: "ce-type", Value: []byte(evt.Type)},
			{Key: "ce-source", Value: []byte(evt.Source)},
		},
	})
}

// PublishFleet emits a domain event on iag.fleet. Errors are logged; callers
// do not fail their HTTP request. When an outbox is configured, events are
// enqueued for the background publisher instead of written directly.
func (b *Bus) PublishFleet(ctx context.Context, eventType string, data map[string]any, key, correlationID string) {
	if !b.enabled {
		return
	}
	evt := b.newEvent(eventType, data, correlationID)
	if b.store != nil {
		if err := b.store.Enqueue(ctx, eventType, key, evt); err != nil {
			slog.Warn("fleet event enqueue failed", "type", eventType, "err", err)
		}
		return
	}
	if err := b.publish(ctx, evt, key); err != nil {
		slog.Warn("fleet event publish failed", "type", eventType, "err", err)
	}
}

// PublishFleetTx enqueues a domain event on the caller's open transaction, so
// the outbox row commits atomically with the write it describes.
//
// Prefer this over PublishFleet wherever a transaction is already open.
// PublishFleet enqueues after the caller has committed, on a different
// connection, so a crash in that window loses the event outright — no outbox
// row means the relay has nothing to retry.
//
// It returns an error instead of logging one: the caller is still inside its
// transaction and can abort. Failing the request is the better outcome, since a
// dropped event silently desyncs downstream consumers.
func (b *Bus) PublishFleetTx(ctx context.Context, tx pgx.Tx, eventType string, data map[string]any, key, correlationID string) error {
	if b == nil || !b.enabled {
		return nil
	}
	evt := b.newEvent(eventType, data, correlationID)
	if b.store == nil {
		// Bus enabled without an outbox — no transactional path exists, so fall
		// back to the direct write rather than dropping the event.
		return b.publish(ctx, evt, key)
	}
	if err := b.store.EnqueueTx(ctx, tx, eventType, key, evt); err != nil {
		return fmt.Errorf("enqueue %s: %w", eventType, err)
	}
	return nil
}

func (b *Bus) newEvent(eventType string, data map[string]any, correlationID string) PlatformEvent {
	return PlatformEvent{
		ID:            uuid.NewString(),
		Type:          eventType,
		Time:          time.Now().UTC().Format(time.RFC3339Nano),
		Source:        Source,
		SpecVersion:   SpecVersion,
		Data:          data,
		CorrelationID: correlationID,
	}
}

// DispatchOutbox writes a pre-serialized outbox envelope to Kafka.
func (b *Bus) DispatchOutbox(ctx context.Context, eventType, eventKey string, payload []byte) error {
	if !b.enabled || b.fleetWriter == nil {
		return nil
	}
	var evt PlatformEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		return fmt.Errorf("decode outbox payload: %w", err)
	}
	if evt.Type == "" {
		evt.Type = eventType
	}
	if evt.ID == "" {
		evt.ID = uuid.NewString()
	}
	if evt.Source == "" {
		evt.Source = Source
	}
	if evt.SpecVersion == "" {
		evt.SpecVersion = SpecVersion
	}
	if evt.Time == "" {
		evt.Time = time.Now().UTC().Format(time.RFC3339Nano)
	}
	key := eventKey
	if key == "" {
		key = evt.ID
	}
	return b.publish(ctx, evt, key)
}

// PublishFleetAlert emits fleet.alert.raised on iag.fleet. The notifications
// service subscribes to iag.fleet and converts these alerts into dispatch
// calls — fleet no longer writes to iag.notifications directly.
func (b *Bus) PublishFleetAlert(ctx context.Context, channel, recipient, templateID string, variables map[string]string) {
	b.PublishFleetAlertTo(ctx, channel, "", recipient, templateID, variables)
}

// PublishFleetAlertTo addresses a logical audience ("approvals.fleet") whose
// recipients an administrator maintains centrally, falling back to recipient
// until that audience is routed. Use it wherever the destination is a desk
// rather than a specific person — an audience aimed at a named recipient would
// redirect their notification to whoever is on the desk.
func (b *Bus) PublishFleetAlertTo(ctx context.Context, channel, audience, recipient, templateID string, variables map[string]string) {
	if !b.enabled || templateID == "" {
		return
	}
	if recipient == "" && audience == "" {
		warnNoNotifyRecipient()
		return
	}
	vars := map[string]any{}
	for k, v := range variables {
		vars[k] = v
	}
	data := map[string]any{
		"channel":    channel,
		"recipient":  recipient,
		"templateId": templateID,
		"variables":  vars,
	}
	if audience != "" {
		data["audience"] = audience
	}
	key := recipient
	if key == "" {
		key = audience
	}
	// Queued like every other event, so a caller does not wait on Kafka and a
	// broker that is down does not lose the email.
	b.PublishFleet(ctx, TypeFleetAlertRaised, data, key, "")
}

// FuelRecordedOrigin carries what a fuel record was raised against. Both fields
// are empty for fuel logged directly (POST /fuel) rather than by fulfilling a
// fuel request.
type FuelRecordedOrigin struct {
	// FuelRequestID is the fulfilled request. Procurement uses it to find the
	// requisition it imported and move that budget reservation to spent.
	FuelRequestID string
	// Dept is the department the request was raised for. Finance charges the
	// payable to this cost centre, which is the same department procurement
	// reserved the budget against. Empty falls back to MAINT in finance.
	Dept string
}

// PublishFuelRecorded posts fleet.fuel.recorded on iag.fleet. The finance
// service subscribes to iag.fleet (group iag.finance.fleet) and books the
// AP item; procurement (when its fleet bridge is on) settles the reservation
// of the fuel request the record fulfils.
func (b *Bus) PublishFuelRecorded(ctx context.Context, recordID string, amount float64, currency, vendorRef, vehicleID string, litres float64, origin FuelRecordedOrigin) {
	if !b.enabled || amount <= 0 || recordID == "" {
		return
	}
	data := map[string]any{
		"amount":      fmt.Sprintf("%.2f", amount),
		"currency":    currency,
		"vendorRef":   vendorRef,
		"documentRef": "fleet:" + recordID,
		"vehicleId":   vehicleID,
		"litres":      fmt.Sprintf("%.2f", litres),
	}
	if v := strings.TrimSpace(origin.FuelRequestID); v != "" {
		data["fuelRequestId"] = v
	}
	if v := strings.TrimSpace(origin.Dept); v != "" {
		data["dept"] = v
	}
	evt := PlatformEvent{
		Type:          TypeFinanceFuelRecorded,
		Data:          data,
		CorrelationID: recordID,
	}
	if err := b.publish(ctx, evt, recordID); err != nil {
		slog.Warn("fleet.fuel.recorded publish failed", "id", recordID, "err", err)
	}
}

// ParseBrokers splits a comma-separated KAFKA_BROKERS value.
func ParseBrokers(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// FleetEventData builds a minimal payload map with string values.
func FleetEventData(fields map[string]string) map[string]any {
	out := make(map[string]any, len(fields))
	for k, v := range fields {
		out[k] = v
	}
	return out
}

// ValidateEnvelope sanity-checks an event before publish (tests / debug).
func ValidateEnvelope(evt PlatformEvent) error {
	if evt.Type == "" || evt.Source == "" {
		return fmt.Errorf("type and source required")
	}
	return nil
}

var notifyRecipientWarnOnce sync.Once

// warnNoNotifyRecipient logs once when an alert is dropped for want of a
// recipient. Without it an unset NOTIFY_DEFAULT_RECIPIENT is indistinguishable
// from "no alerts were raised": the emitter returns early, nothing reaches the
// notifications service, and no error appears anywhere.
func warnNoNotifyRecipient() {
	notifyRecipientWarnOnce.Do(func() {
		slog.Warn("fleet alert dropped: no recipient and NOTIFY_DEFAULT_RECIPIENT is unset; fleet.alert.raised events will not be emitted")
	})
}

// DefaultNotifyRecipient is the fleet desk address used when a notification
// has no specific user to address (or the requester's email cannot be
// resolved). Empty means such notifications are skipped.
func DefaultNotifyRecipient() string {
	return strings.TrimSpace(os.Getenv("NOTIFY_DEFAULT_RECIPIENT"))
}
