package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/alvor-technologies/iag-platform-go/uom"
	"github.com/segmentio/kafka-go"

	"github.com/iag/fleet-tool/backend/internal/store"
)

// TopicFinance is the topic finance publishes its stock item events to.
const TopicFinance = "iag.finance"

// financeItemApplier is the slice of the repository the finance consumer needs.
type financeItemApplier interface {
	ApplyFinanceItem(ctx context.Context, fi store.FinanceItem) (string, error)
	ApplyBaseUnitChange(ctx context.Context, ch store.BaseUnitChange) (string, error)
}

// FinanceItems makes fleet's parts follow finance's stock item master
// (finance.stock_item.* on iag.finance). It links and refreshes parts; it never
// creates one. Applying an event is an absolute SET, so redelivery is harmless
// and no dedupe ledger is needed.
//
// A new consumer group starts at the newest offset, so after switching it on
// run finance's resend (POST /v1/admin/stock-items/republish) to link the
// parts fleet already has.
type FinanceItems struct {
	cfg   Config
	parts financeItemApplier
	// Units applies finance.unit.* events to the live unit catalogue.
	// SkipParts leaves the stock item events alone (the consumer is running
	// only to follow units).
	Units     bool
	SkipParts bool
}

// NewFinanceItems builds the consumer. Topic defaults to iag.finance and the
// group to iag-fleet-finance-items.
func NewFinanceItems(cfg Config, parts financeItemApplier) *FinanceItems {
	if cfg.Topic == "" {
		cfg.Topic = TopicFinance
	}
	if cfg.GroupID == "" {
		cfg.GroupID = "iag-fleet-finance-items"
	}
	return &FinanceItems{cfg: cfg, parts: parts}
}

// Run blocks until ctx is cancelled. An empty broker list is a no-op.
func (f *FinanceItems) Run(ctx context.Context) {
	if len(f.cfg.Brokers) == 0 {
		slog.Info("fleet finance item consumer: KAFKA_BROKERS unset — skipping")
		return
	}
	r := kafka.NewReader(kafka.ReaderConfig{
		Brokers:     f.cfg.Brokers,
		GroupID:     f.cfg.GroupID,
		GroupTopics: []string{f.cfg.Topic},
		MinBytes:    1,
		MaxBytes:    10e6,
	})
	defer r.Close()

	slog.Info("fleet finance item consumer listening", "topic", f.cfg.Topic, "group", f.cfg.GroupID)
	for {
		msg, err := r.FetchMessage(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Warn("fleet finance item consumer fetch", "err", err)
			continue
		}
		if err := f.handle(ctx, msg.Value); err != nil {
			slog.Warn("fleet finance item consumer handle", "err", err)
			// Not committed: redelivered after a restart or rebalance.
			continue
		}
		if err := r.CommitMessages(ctx, msg); err != nil {
			slog.Warn("fleet finance item consumer commit", "err", err)
		}
	}
}

// handle applies one message. Malformed or unrelated messages return nil so
// they are committed and never block the partition; a database error is
// returned so the message is retried.
func (f *FinanceItems) handle(ctx context.Context, value []byte) error {
	var env platformEvent
	if err := json.Unmarshal(value, &env); err != nil {
		slog.Warn("fleet finance item consumer: undecodable message; skipping", "err", err)
		return nil
	}
	if uom.IsUnitEvent(env.Type) {
		if !f.Units {
			return nil
		}
		u, err := uom.UnitFromEvent(env.Data)
		if err != nil {
			slog.Warn("fleet finance consumer: dropping malformed unit event", "id", env.ID, "err", err)
			return nil
		}
		uom.ApplyUnit(u)
		slog.Info("finance unit applied", "code", u.Code, "family", u.Family, "type", env.Type)
		return nil
	}
	if f.SkipParts {
		return nil
	}
	if env.Type == store.FinanceBaseUnitChanged {
		// Before the plain item events: this one rescales.
		return f.handleBaseUnitChanged(ctx, env)
	}
	if !store.IsFinanceItemEvent(env.Type) {
		return nil
	}
	fi, err := store.ParseFinanceItem(env.Data)
	if err != nil {
		if errors.Is(err, store.ErrInvalidFinanceItem) {
			slog.Warn("fleet finance item consumer: dropping malformed event", "id", env.ID, "err", err)
			return nil
		}
		return err
	}
	outcome, err := f.parts.ApplyFinanceItem(ctx, fi)
	if err != nil {
		return err
	}
	slog.Debug("finance item applied to parts", "code", fi.Code, "outcome", outcome)
	return nil
}

// handleBaseUnitChanged rescales one part for finance's base unit change. The
// change_id makes a replay a no-op; a malformed event is dropped.
func (f *FinanceItems) handleBaseUnitChanged(ctx context.Context, env platformEvent) error {
	ch, err := store.ParseBaseUnitChange(env.Data)
	if err != nil {
		if errors.Is(err, store.ErrInvalidFinanceItem) {
			slog.Warn("fleet finance item consumer: dropping malformed base unit change", "id", env.ID, "err", err)
			return nil
		}
		return err
	}
	outcome, err := f.parts.ApplyBaseUnitChange(ctx, ch)
	if err != nil {
		return err
	}
	slog.Info("finance base unit change applied to parts", "code", ch.Item.Code, "change", ch.ChangeID, "outcome", outcome)
	return nil
}
