// Package approvals runs a service's approval gates on stored chains
// (platform-go chainstore) when APPROVAL_CHAINS_FROM_DB is on.
//
// Each gate is a chain of its own, and the record it guards keeps the stamps it
// has today (approved_at, approval.state and so on). What a gate adds is the
// walk: a row per record and gate holding the engine's State, pinned to the
// chain version the walk started on. A gate whose chain has one desk behaves
// exactly as the permission check it replaces; a second desk added on the admin
// screen makes the stamp wait until every desk has signed.
package approvals

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/alvor-technologies/iag-platform-go/approvalchain"
	"github.com/alvor-technologies/iag-platform-go/approvalchain/chainstore"
)

// ErrConflict means another decision on the same record and gate landed first.
var ErrConflict = errors.New("approvals: another decision was recorded first; reload and try again")

// DB is what the gates need from a pool. *pgxpool.Pool satisfies it.
type DB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Gates walks records through stored chains.
type Gates struct {
	Store *chainstore.Store
	DB    DB
	// Table is the service's own state table (created by its migration).
	Table string
}

// DecideInput is one approve or reject decision on a record.
type DecideInput struct {
	Entity string // "request", "jmp", "fuel_request", "work_order"
	ID     string
	Chain  string // chain key, e.g. "request.approval"
	// Requester is who raised the record; it is recorded when the walk starts
	// and drives the four-eyes rule for desks that do not allow the requester.
	Requester string
	Amount    float64
	Measures  map[string]float64
	Approve   bool
	Reason    string
	Actor     approvalchain.Actor
}

// Outcome is where the walk stands after a decision.
type Outcome struct {
	State    approvalchain.State
	Progress approvalchain.Progress
	// Decided is true when the chain has finished: Approved or Rejected says how.
	Decided  bool
	Approved bool
	Rejected bool
}

// Decide applies one decision.
//
// When it finishes the chain (every engaged desk passed, or a desk rejected) it
// calls apply to write the record's own stamp and only then stores the walk, so
// a failed write leaves the walk where it was. When desks remain it stores the
// walk and does not call apply.
//
// A walk is opened lazily, on the first decision for the record and gate: it
// pins the active chain version then, and keeps it. A record whose last walk has
// finished (approved or rejected) starts a new one, pinned to whatever is active
// now, which is how a rejected record is approved again today.
func (g *Gates) Decide(ctx context.Context, in DecideInput, apply func(context.Context) error) (Outcome, error) {
	eng, err := g.Store.Engine(ctx)
	if err != nil {
		return Outcome{}, err
	}
	cur, rev, found, err := g.load(ctx, in.Entity, in.ID, in.Chain)
	if err != nil {
		return Outcome{}, err
	}
	opts := approvalchain.Options{Amount: in.Amount, Measures: in.Measures}
	s := cur
	if !found || s.Status.Terminal() {
		key, err := g.Store.Pin(ctx, in.Chain)
		if err != nil {
			return Outcome{}, fmt.Errorf("approvals: unknown chain %q: %w", in.Chain, err)
		}
		requester := strings.TrimSpace(in.Requester)
		if requester == "" {
			requester = "system"
		}
		s, err = eng.Submit(approvalchain.New(key, requester, opts), approvalchain.Actor{ID: requester})
		if err != nil {
			return Outcome{}, err
		}
	} else if in.Amount != s.Amount {
		if s, err = eng.Rebase(s, in.Amount); err != nil {
			return Outcome{}, err
		}
	}

	var next approvalchain.State
	if in.Approve {
		next, err = eng.Advance(s, in.Actor, in.Reason)
	} else {
		next, err = eng.Reject(s, in.Actor, in.Reason)
	}
	if err != nil {
		return Outcome{}, err
	}
	out := Outcome{State: next}
	out.Approved = next.Status == approvalchain.StatusApproved
	out.Rejected = next.Status == approvalchain.StatusRejected
	out.Decided = out.Approved || out.Rejected
	if out.Progress, err = eng.Progress(next); err != nil {
		return Outcome{}, err
	}
	if out.Decided && apply != nil {
		if err := apply(ctx); err != nil {
			return Outcome{}, err
		}
	}
	if err := g.save(ctx, in.Entity, in.ID, in.Chain, next, rev); err != nil {
		if out.Decided && !errors.Is(err, ErrConflict) {
			// The record is already stamped; an unsaved walk would only be
			// replaced by a new one on the next decision. Say so, do not undo.
			slog.Warn("approvals: walk not stored after the record was stamped",
				"entity", in.Entity, "id", in.ID, "chain", in.Chain, "err", err)
			return out, nil
		}
		return Outcome{}, err
	}
	return out, nil
}

// Start opens a walk now, pinned to the chain version active now, when the
// record has no walk in progress. Use it where a record's approval begins at a
// known moment (a work order raised over its factory's threshold), so the walk
// keeps the desks that were in force then. Without it Decide opens the walk on
// the first decision.
func (g *Gates) Start(ctx context.Context, entity, id, chain, requester string, amount float64, measures map[string]float64) error {
	eng, err := g.Store.Engine(ctx)
	if err != nil {
		return err
	}
	cur, rev, found, err := g.load(ctx, entity, id, chain)
	if err != nil {
		return err
	}
	if found && !cur.Status.Terminal() {
		return nil
	}
	key, err := g.Store.Pin(ctx, chain)
	if err != nil {
		return fmt.Errorf("approvals: unknown chain %q: %w", chain, err)
	}
	requester = strings.TrimSpace(requester)
	if requester == "" {
		requester = "system"
	}
	s, err := eng.Submit(approvalchain.New(key, requester, approvalchain.Options{Amount: amount, Measures: measures}),
		approvalchain.Actor{ID: requester})
	if err != nil {
		return err
	}
	return g.save(ctx, entity, id, chain, s, rev)
}

// Progress is the tracker for a record's walk on a gate. ok is false when no
// walk has started.
func (g *Gates) Progress(ctx context.Context, entity, id, chain string) (approvalchain.Progress, bool, error) {
	s, _, found, err := g.load(ctx, entity, id, chain)
	if err != nil || !found {
		return approvalchain.Progress{}, false, err
	}
	eng, err := g.Store.Engine(ctx)
	if err != nil {
		return approvalchain.Progress{}, false, err
	}
	p, err := eng.Progress(s)
	return p, err == nil, err
}

// Pinned is the chain key a record's walk was pinned to ("request.approval@2").
func (g *Gates) Pinned(ctx context.Context, entity, id, chain string) (string, bool, error) {
	s, _, found, err := g.load(ctx, entity, id, chain)
	return s.ChainKey, found, err
}

func (g *Gates) load(ctx context.Context, entity, id, chain string) (approvalchain.State, int, bool, error) {
	var raw []byte
	var rev int
	err := g.DB.QueryRow(ctx, `SELECT state, rev FROM `+g.Table+`
		WHERE entity = $1 AND entity_id = $2 AND gate = $3`, entity, id, chain).Scan(&raw, &rev)
	if errors.Is(err, pgx.ErrNoRows) {
		return approvalchain.State{}, 0, false, nil
	}
	if err != nil {
		return approvalchain.State{}, 0, false, err
	}
	var s approvalchain.State
	if err := json.Unmarshal(raw, &s); err != nil {
		return approvalchain.State{}, 0, false, fmt.Errorf("approvals: stored walk for %s %s: %w", entity, id, err)
	}
	return s, rev, true, nil
}

func (g *Gates) save(ctx context.Context, entity, id, chain string, s approvalchain.State, rev int) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tag, err := g.DB.Exec(ctx, `
		INSERT INTO `+g.Table+` (entity, entity_id, gate, chain_key, state, rev)
		VALUES ($1, $2, $3, $4, $5, 1)
		ON CONFLICT (entity, entity_id, gate) DO UPDATE
		   SET chain_key = EXCLUDED.chain_key, state = EXCLUDED.state,
		       rev = `+g.Table+`.rev + 1, updated_at = now()
		 WHERE `+g.Table+`.rev = $6`, entity, id, chain, s.ChainKey, raw, rev)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrConflict
	}
	return nil
}

// HTTPStatus maps an engine error to the status a handler should answer with.
// ok is false for errors that are not about the walk.
func HTTPStatus(err error) (status int, ok bool) {
	switch {
	case errors.Is(err, approvalchain.ErrForbidden), errors.Is(err, approvalchain.ErrMissingPermission),
		errors.Is(err, approvalchain.ErrSelfApproval), errors.Is(err, approvalchain.ErrNotRequester):
		return 403, true
	case errors.Is(err, approvalchain.ErrReasonRequired):
		return 400, true
	case errors.Is(err, approvalchain.ErrNotWaiting), errors.Is(err, approvalchain.ErrWrongDesk),
		errors.Is(err, approvalchain.ErrSelfSuccession), errors.Is(err, approvalchain.ErrRepeatApprover),
		errors.Is(err, approvalchain.ErrAmountChanged), errors.Is(err, approvalchain.ErrNoEngagedDesks),
		errors.Is(err, approvalchain.ErrUnknownChain), errors.Is(err, ErrConflict):
		return 409, true
	}
	return 0, false
}

// StateSQL creates a service's state table; services copy it into a migration
// under their own table name.
func StateSQL(table string) string {
	return `CREATE TABLE IF NOT EXISTS ` + table + ` (
    entity     TEXT NOT NULL,
    entity_id  TEXT NOT NULL,
    gate       TEXT NOT NULL,
    chain_key  TEXT NOT NULL,
    state      JSONB NOT NULL,
    rev        INTEGER NOT NULL DEFAULT 1,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (entity, entity_id, gate)
)`
}
