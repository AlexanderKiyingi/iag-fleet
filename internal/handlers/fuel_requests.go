package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/iag/fleet-tool/backend/internal/approvals"
	"github.com/iag/fleet-tool/backend/internal/auth"
	"github.com/iag/fleet-tool/backend/internal/config"
	"github.com/iag/fleet-tool/backend/internal/events"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/procurementclient"
	"github.com/iag/fleet-tool/backend/internal/store"
)

var errInvalidFuelRequest = errors.New("invalid fuel request")

// FuelRequests is CRUD for fuel_requests plus the approval lifecycle:
// approve / reject, cancel, and fulfil (which spawns a fuel_record via the
// FuelRecords handler so the finance event and anomaly enrichment stay in one
// place). Modelled on the FuelRecords handler — it owns a generic Resource for
// CRUD and layers the workflow transitions on the same route group.
type FuelRequests struct {
	// Chains runs fuel approval on a stored chain. nil = the permission-gated
	// verb fleet has always had.
	Chains      *approvals.Gates
	inner       Resource[models.FuelRequest, *models.FuelRequest]
	Repo        *store.Repository
	Events      *events.Bus
	records     *FuelRecords
	procurement *procurementclient.Client
	cfg         config.Config
}

// NewFuelRequests wires the handler. records is the same *FuelRecords mounted
// at /fuel; fulfilment delegates record creation to it so validation,
// odometer checks, anomaly enrichment, and the finance event are not
// duplicated here. procurement is the optional iag-procurement client (nil when
// the integration is disabled) used to reconcile a request against the sourcing
// requisition procurement imports from the approval event.
func NewFuelRequests(repo *store.Repository, bus *events.Bus, records *FuelRecords, procurement *procurementclient.Client, cfg config.Config) *FuelRequests {
	f := &FuelRequests{
		inner: Resource[models.FuelRequest, *models.FuelRequest]{
			Repo:       repo,
			Collection: repo.FuelRequests,
			Entity:     "fuel_request",
			IDPrefix:   "FREQ",
			EntryUnits: []EntryUnitSpec{FuelEntryUnits("requestedLitres", "estUnitPrice"), OdoEntryUnits("odo")},
		},
		Repo:        repo,
		Events:      bus,
		records:     records,
		procurement: procurement,
		cfg:         cfg,
	}
	f.inner.BeforeCreate = f.beforeCreate
	f.inner.BeforeUpdate = f.beforeUpdate
	f.inner.AfterSingleCreate = func(ctx context.Context, r models.FuelRequest) {
		tellDeskOfFuelRequest(ctx, f.Events, f.Repo, r)
	}
	return f
}

func (f *FuelRequests) Register(rg *gin.RouterGroup) {
	g := rg.Group("/fuel-requests")
	e := f.inner.Entity
	view := auth.RequirePerm("view_" + e)
	add := auth.RequirePerm("add_" + e)
	change := auth.RequirePerm("change_" + e)
	del := auth.RequirePerm("delete_" + e)

	g.GET("", view, f.inner.list)
	g.GET("/search", view, f.inner.search)
	g.GET("/:id", view, f.get)
	g.POST("", add, f.inner.create)
	g.POST("/bulk", add, f.inner.bulkCreate)
	g.PUT("/:id", change, f.inner.replace)
	g.PATCH("/:id", change, f.inner.patch)
	g.PATCH("/bulk", change, f.inner.bulkPatch)
	g.DELETE("/:id", del, f.inner.remove)
	g.DELETE("/bulk", del, f.inner.bulkDelete)

	// Lifecycle transitions.
	g.POST("/:id/approve", gateGuard(f.Chains, "approve_fuel_request"), f.approve)
	g.POST("/:id/cancel", change, f.cancel)
	// Fulfilment writes a fuel_record, so it's gated on add_fuel_record —
	// the same permission a direct POST /fuel requires.
	g.POST("/:id/fulfill", auth.RequirePerm("add_fuel_record"), f.fulfill)

	// Raise a fuel request anchored to a service (vehicle) request, inheriting
	// its assignment. Mounted on the parent group alongside the other
	// /requests/:id/* dispatch-chain workflows (assign, create-jmp, deploy).
	rg.POST("/requests/:id/request-fuel", add, f.createFromRequest)

	// History back-fill for procurement: resend every past fuel request in its
	// final state. Admin-only, like the other bulk data routes.
	rg.POST("/admin/fuel-requests/republish", auth.RequirePerm("export_data"), f.republishHistory)
}

// procurementAuthorizedStatuses are the terminals of procurement's requisition
// chain — the point at which every desk the request's value engaged has signed
// and the commitment is authorized.
//
// "Approved for Procurement" is the live terminal. The other two are terminals
// of earlier revisions of the same chain (migration 020 seeded a Finance desk
// stamping "Paid"; 021 renamed it "Payment Authorized" because nothing was
// being paid; 022 removed it), accepted so a requisition raised before those
// migrations is not stranded. None of them ever meant cash had moved.
var procurementAuthorizedStatuses = map[string]bool{
	"approved for procurement": true,
	"approved":                 true,
	"payment authorized":       true,
	"paid":                     true,
}

// commitmentAuthorized reports whether fulfilment may proceed, writing the HTTP
// error itself when it may not. req must be the stored request: its ApprovedAt
// decides whether a missing requisition means "not imported yet" or "predates
// the integration".
//
// Fleet's own approval authorizes the vehicle, driver and litres. It does not
// authorize the spend: procurement imports an approved fuel request as a
// sourcing requisition and walks it through PM -> Accounts Assistant -> GM
// (>= 5,000,000) -> CEO (>= 20,000,000), encumbering the budget. Without this
// check a caller holding add_fuel_record commits any amount without those desks.
//
// Deliberately NOT a payment check. Fuel is routinely bought on credit and the
// requisition chain disburses nothing; waiting for payment would ground
// vehicles over an invoice that is not due.
func (f *FuelRequests) commitmentAuthorized(c *gin.Context, req models.FuelRequest) bool {
	if !f.cfg.FuelAuthorizationGateEnabled || f.procurement == nil {
		return true
	}
	id := req.ID

	reqn, err := f.procurement.GetRequisitionByOrigin(c.Request.Context(), id)
	if errors.Is(err, procurementclient.ErrRequisitionNotFound) {
		// A request approved before the cutover predates the integration:
		// there is no chain to wait for, and fleet's approval stands.
		if approvedBefore(req.ApprovedAt, f.cfg.FuelAuthorizationSince) {
			return true
		}
		// Otherwise the bridge has not imported it yet. Treating that as
		// authorized let any fulfilment racing the approval event — or any
		// request procurement could not import — skip the GM and CEO bands
		// entirely. Wait instead; the import normally lands within seconds.
		c.JSON(http.StatusConflict, gin.H{
			"error":              "procurement has not received this request yet; retry shortly",
			"requiredAuthorized": "Approved for Procurement",
		})
		return false
	}
	if err != nil {
		if f.cfg.FuelAuthorizationFailOpen {
			// A procurement outage must not stop a fleet taking fuel. The
			// bypass is recorded rather than silent.
			slog.Warn("procurement unreachable; allowing fuel fulfilment (fail-open)",
				"fuelRequest", id, "err", err)
			return true
		}
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error": "cannot confirm procurement authorization for this request",
		})
		return false
	}

	if procurementAuthorizedStatuses[strings.ToLower(strings.TrimSpace(reqn.Status))] {
		return true
	}
	c.JSON(http.StatusConflict, gin.H{
		"error":              "procurement has not authorized this commitment yet",
		"requisitionId":      reqn.ID,
		"procurementStatus":  reqn.Status,
		"requiredAuthorized": "Approved for Procurement",
	})
	return false
}

// approvedBefore reports whether a request's approval stamp falls before the
// gate cutover. A zero cutover means no request is grandfathered, and an
// unreadable stamp is never grandfathered.
func approvedBefore(approvedAt string, cutover time.Time) bool {
	if cutover.IsZero() {
		return false
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(approvedAt))
	if err != nil {
		return false
	}
	return t.Before(cutover)
}

// fulfilmentWithinApproval refuses pump actuals above what was approved, plus
// the configured tolerance. Litres are always checked (requestedLitres is
// required); the total only when the request carried an estimate, since that
// estimate is the amount procurement's desks signed for.
func fulfilmentWithinApproval(req models.FuelRequest, litres, total, tolerancePct float64) error {
	limit := 1 + tolerancePct/100
	if litres > req.RequestedLitres*limit+0.005 {
		return fmt.Errorf("fulfilment of %.2f L exceeds the %.2f L approved (tolerance %.0f%%); raise a further request for the difference",
			litres, req.RequestedLitres, tolerancePct)
	}
	if req.EstTotal > 0 && total > req.EstTotal*limit+0.005 {
		return fmt.Errorf("fulfilment total %.2f exceeds the %.2f approved (tolerance %.0f%%); raise a further request for the difference",
			total, req.EstTotal, tolerancePct)
	}
	return nil
}

// createFromRequestBody carries the fuel-specific fields the service request
// doesn't hold; vehicle/driver/requester/purpose are inherited from the request.
type createFromRequestBody struct {
	RequestedLitres float64 `json:"requestedLitres"`
	EstUnitPrice    float64 `json:"estUnitPrice"`
	Station         string  `json:"station"`
	Urgency         string  `json:"urgency"`
	Purpose         string  `json:"purpose"`
	Notes           string  `json:"notes"`
}

// createFromRequest raises a fuel request for a service request's assigned
// vehicle (mirrors POST /requests/:id/create-jmp). The request must have a
// vehicle assigned; the fuel request inherits it plus the driver/requester
// context and back-links via requestId (and the request's jmpId when present).
func (f *FuelRequests) createFromRequest(c *gin.Context) {
	id := c.Param("id")
	ctx := c.Request.Context()

	req, err := f.Repo.Requests.Get(ctx, id)
	if err != nil {
		respondError(c, err)
		return
	}
	if req.AssignedVehicleID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "assign a vehicle before requesting fuel"})
		return
	}

	// Body is optional — fuel-specific fields default to zero/empty and are
	// validated by the shared create path (litres must be positive).
	var body createFromRequestBody
	_ = c.ShouldBindJSON(&body)

	purpose := req.Purpose
	if body.Purpose != "" {
		purpose = body.Purpose
	}
	rec := models.FuelRequest{
		VehicleID:       req.AssignedVehicleID,
		DriverID:        req.AssignedDriverID,
		RequesterName:   req.RequesterName,
		RequesterDept:   req.RequesterDept,
		RequestedLitres: body.RequestedLitres,
		EstUnitPrice:    body.EstUnitPrice,
		Station:         body.Station,
		Urgency:         body.Urgency,
		Purpose:         purpose,
		Notes:           body.Notes,
		RequestID:       req.ID,
		JmpID:           req.JmpID,
	}

	created, err := f.CreateRequest(c, &rec)
	if err != nil {
		respondMutationError(c, err)
		return
	}
	c.JSON(http.StatusCreated, created)
}

// CreateRequest assigns an id, runs the standard create hooks (defaults, link
// enrichment, validation), persists, and audits — the shared path the generic
// POST and the from-request endpoint both go through, mirroring
// FuelRecords.CreateRecord.
func (f *FuelRequests) CreateRequest(c *gin.Context, rec *models.FuelRequest) (models.FuelRequest, error) {
	if rec.ID == "" {
		rec.ID = generateID(f.inner.IDPrefix)
	}
	if err := f.beforeCreate(c, rec); err != nil {
		return models.FuelRequest{}, err
	}
	created, err := f.inner.Collection.Add(c.Request.Context(), *rec)
	if err != nil {
		return models.FuelRequest{}, err
	}
	f.Repo.LogBest(c.Request.Context(), "create", f.inner.Entity, created.ID,
		"from-request:"+rec.RequestID, currentUser(c, f.Repo))
	tellDeskOfFuelRequest(c.Request.Context(), f.Events, f.Repo, created)
	return created, nil
}

// get returns one fuel request. When the procurement integration is enabled it
// best-effort enriches the response with the sourcing requisition procurement
// imported for this request (origin_ref = request id), so the detail view can
// show procurement's approval state. A missing or unreachable procurement is
// non-fatal — the request is returned without the procurement fields.
func (f *FuelRequests) get(c *gin.Context) {
	id := c.Param("id")
	rec, err := f.Repo.FuelRequests.Get(c.Request.Context(), id)
	if err != nil {
		respondError(c, err)
		return
	}
	if f.procurement != nil {
		if req, perr := f.procurement.GetRequisitionByOrigin(c.Request.Context(), id); perr == nil {
			rec.ProcurementRequisitionID = req.ID
			rec.ProcurementStatus = req.Status
		} else if !errors.Is(perr, procurementclient.ErrRequisitionNotFound) {
			slog.Warn("procurement state not shown on a fuel request", "fuelRequest", id, "err", perr)
		}
	}
	c.JSON(http.StatusOK, rec)
}

func (f *FuelRequests) beforeCreate(c *gin.Context, rec *models.FuelRequest) error {
	if err := applyFuelRequestEntryUnits(rec, lookupVehicleUnits(c.Request.Context(), f.Repo, rec.VehicleID)); err != nil {
		return err
	}
	user := currentUser(c, f.Repo)
	if rec.Status == "" {
		rec.Status = "submitted"
	}
	if rec.SubmittedAt == "" {
		rec.SubmittedAt = nowISO()
	}
	if rec.CreatedBy == "" {
		rec.CreatedBy = user
	}
	// Resolve the service-request / JMP link first so any inherited requester
	// wins over the fallback below.
	if err := f.linkToServiceRequest(c.Request.Context(), rec); err != nil {
		return err
	}
	if rec.RequesterName == "" {
		rec.RequesterName = user
	}
	// The reading is what the fill-up, the efficiency figures and the next
	// service are checked against, so a new request must carry one. Requests
	// from before 0080 have none and stay editable without it.
	if rec.Odo <= 0 {
		return fmt.Errorf("%w: odo: the vehicle's current odometer reading is required", errInvalidFuelRequest)
	}
	if err := f.validate(c.Request.Context(), rec); err != nil {
		return err
	}
	rememberSender(c, f.Repo, senderFuelRequest, rec.ID)
	return nil
}

// linkToServiceRequest validates and enriches a fuel request from the service
// request / journey plan it references. Linking is OPTIONAL: a request with no
// requestId/jmpId is a standalone request against a vehicle and passes through
// unchanged. When a link IS given it must resolve, and the fuel request inherits
// the assigned vehicle/driver and requester/purpose context when those fields
// were left blank — so a fuel request raised "for request X" can't drift from
// X's assignment. A vehicle that contradicts the linked assignment is rejected.
func (f *FuelRequests) linkToServiceRequest(ctx context.Context, rec *models.FuelRequest) error {
	if rec.RequestID != "" {
		req, err := f.Repo.Requests.Get(ctx, rec.RequestID)
		if err != nil {
			return fmt.Errorf("%w: source request %q not found", errInvalidFuelRequest, rec.RequestID)
		}
		if rec.VehicleID == "" {
			rec.VehicleID = req.AssignedVehicleID
		}
		if rec.DriverID == "" {
			rec.DriverID = req.AssignedDriverID
		}
		if rec.RequesterName == "" {
			rec.RequesterName = req.RequesterName
		}
		if rec.RequesterDept == "" {
			rec.RequesterDept = req.RequesterDept
		}
		if rec.Purpose == "" {
			rec.Purpose = req.Purpose
		}
		if req.AssignedVehicleID != "" && rec.VehicleID != req.AssignedVehicleID {
			return fmt.Errorf("%w: vehicle %q does not match request %s assignment %q",
				errInvalidFuelRequest, rec.VehicleID, req.ID, req.AssignedVehicleID)
		}
		// Default the JMP link to the request's journey plan when it has one.
		if rec.JmpID == "" && req.JmpID != "" {
			rec.JmpID = req.JmpID
		}
	}
	if rec.JmpID != "" {
		jmp, err := f.Repo.JMPs.Get(ctx, rec.JmpID)
		if err != nil {
			return fmt.Errorf("%w: source journey plan %q not found", errInvalidFuelRequest, rec.JmpID)
		}
		if rec.VehicleID == "" {
			rec.VehicleID = jmp.VehicleID
		}
		if rec.DriverID == "" {
			rec.DriverID = jmp.DriverID
		}
		if jmp.VehicleID != "" && rec.VehicleID != jmp.VehicleID {
			return fmt.Errorf("%w: vehicle %q does not match journey plan %s vehicle %q",
				errInvalidFuelRequest, rec.VehicleID, jmp.ID, jmp.VehicleID)
		}
	}
	return nil
}

// beforeUpdate guards direct PATCH/PUT edits. Status transitions must go
// through the lifecycle endpoints; a raw status edit is rejected so the
// approver/fulfilment bookkeeping (approvedBy, fuelRecordId) can't be bypassed.
func (f *FuelRequests) beforeUpdate(c *gin.Context, rec *models.FuelRequest) error {
	if err := applyFuelRequestEntryUnits(rec, lookupVehicleUnits(c.Request.Context(), f.Repo, rec.VehicleID)); err != nil {
		return err
	}
	return f.validate(c.Request.Context(), rec)
}

func (f *FuelRequests) validate(ctx context.Context, rec *models.FuelRequest) error {
	if rec.RequestedLitres <= 0 {
		return fmt.Errorf("%w: requestedLitres must be positive", errInvalidFuelRequest)
	}
	if rec.EstUnitPrice < 0 || rec.EstTotal < 0 {
		return fmt.Errorf("%w: estimates must be non-negative", errInvalidFuelRequest)
	}
	if rec.EstTotal == 0 && rec.EstUnitPrice > 0 {
		rec.EstTotal = rec.RequestedLitres * rec.EstUnitPrice
	}
	if !validFuelRequestStatus(rec.Status) {
		return fmt.Errorf("%w: unknown status %q", errInvalidFuelRequest, rec.Status)
	}
	if err := validateVehicleExists(ctx, f.Repo, rec.VehicleID); err != nil {
		return err
	}
	if err := validateFuelCardLink(ctx, f.Repo, rec.FuelCardID, rec.VehicleID, rec.DriverID); err != nil {
		return fmt.Errorf("%w: %v", errInvalidFuelRequest, err)
	}
	return f.validateOdo(ctx, rec)
}

// validateOdo refuses a reading below a fill-up logged for the same vehicle
// on an earlier day than the request was raised: odometers only go up. Same-day
// fill-ups are not compared (the order within the day is not known), and a
// request with no reading or no date is left alone.
func (f *FuelRequests) validateOdo(ctx context.Context, rec *models.FuelRequest) error {
	if rec.Odo < 0 {
		return fmt.Errorf("%w: odo must not be negative", errInvalidFuelRequest)
	}
	if rec.Odo == 0 || rec.VehicleID == "" || len(rec.SubmittedAt) < 10 {
		return nil
	}
	raised, err := parseDate(rec.SubmittedAt[:10])
	if err != nil {
		return nil
	}
	fills, err := f.Repo.Fuel.List(ctx)
	if err != nil {
		return err
	}
	for _, o := range fills {
		if o.VehicleID != rec.VehicleID || o.Odo <= rec.Odo {
			continue
		}
		od, e := parseDate(o.Date)
		if e != nil || !od.Before(raised) {
			continue
		}
		return fmt.Errorf("%w: odo %.0f km is below the fill-up reading %.0f km on %s", errInvalidFuelRequest, rec.Odo, o.Odo, o.Date)
	}
	return nil
}

func validFuelRequestStatus(s string) bool {
	for _, v := range models.FuelRequestStatuses {
		if v == s {
			return true
		}
	}
	return false
}

// ─────────────────────────── approve / reject ───────────────────────────

type fuelApproveBody struct {
	Approved bool   `json:"approved"`
	Notes    string `json:"notes"`
}

func (f *FuelRequests) approve(c *gin.Context) {
	var body fuelApproveBody
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if declineReasonMissing(c, body.Approved, body.Notes) {
		return
	}
	id := c.Param("id")
	ctx := c.Request.Context()
	user := currentUser(c, f.Repo)

	// Approving past the department's fuel budget is an override.
	if body.Approved && !auth.HasPerm(c, "override_budget") {
		if req, err := f.Repo.FuelRequests.Get(ctx, id); err == nil && req.Status == "submitted" {
			if over, _, _, err := fuelOverBudget(ctx, f.Repo, req); err == nil && over > 0 {
				c.JSON(http.StatusForbidden, gin.H{"error": "This request is over its department's fuel budget, so it needs someone allowed to override budgets."})
				return
			}
		}
	}

	if body.Approved {
		if req, err := f.Repo.FuelRequests.Get(ctx, id); err == nil && req.Status == "submitted" {
			if why := overDepartmentLimit(c, f.procurement, req.EstTotal, f.cfg.FuelAuthorizationFailOpen); why != "" {
				c.JSON(http.StatusForbidden, gin.H{"error": why})
				return
			}
		}
	}

	var blocked string
	var updated models.FuelRequest
	apply := func() error {
		var err error
		updated, err = f.Repo.FuelRequests.Update(ctx, id, func(r *models.FuelRequest) {
			if r.Status != "submitted" {
				blocked = r.Status
				return
			}
			if body.Approved {
				r.Status = "approved"
			} else {
				r.Status = "rejected"
			}
			r.ApprovedBy = user
			r.ApprovedAt = nowISO()
			r.ReviewerNotes = body.Notes
		})
		if err == nil && blocked != "" {
			f.writeFuelBlocked(c, blocked)
			return errGateBlocked
		}
		return err
	}
	if f.Chains != nil {
		// Only a submitted request is on a desk. Checked before the chain so a
		// request that is not submitted answers 409 whoever asks and whatever
		// the chain says, as it always has.
		before, err := f.Repo.FuelRequests.Get(ctx, id)
		if err != nil {
			respondError(c, err)
			return
		}
		if before.Status != "submitted" {
			f.writeFuelBlocked(c, before.Status)
			return
		}
		d, ok := runGate(c, f.Chains, approvals.ChainFuel, "fuel_request", id, before.CreatedBy,
			before.EstTotal, map[string]float64{approvals.MeasureLitres: before.RequestedLitres},
			body.Approved, body.Notes, false, apply)
		if !ok {
			return
		}
		if d.Pending {
			c.JSON(http.StatusAccepted, pendingBody(approvals.ChainFuel, d))
			return
		}
	} else if err := apply(); err != nil {
		if errors.Is(err, errGateBlocked) {
			return
		}
		respondError(c, err)
		return
	}

	action := "approve"
	if !body.Approved {
		action = "reject"
	}
	f.Repo.LogBest(ctx, action, "fuel_request", id, body.Notes, user)
	f.emitApproved(ctx, updated, user)
	f.notifyFuelDecision(ctx, updated)
	tellProcurement(ctx, f.Events, f.Repo, updated)
	c.JSON(http.StatusOK, updated)
}

// writeFuelBlocked is the 409 for a fuel request that is not awaiting a decision.
func (f *FuelRequests) writeFuelBlocked(c *gin.Context, status string) {
	c.JSON(http.StatusConflict, gin.H{
		"error":  "only submitted requests can be approved or rejected",
		"status": status,
	})
}

// notifyFuelDecision emails whoever sent the fuel request its outcome. The
// event emitted alongside it (fleet.fuel_request.approved) is for procurement's
// sourcing bridge, not for people.
func (f *FuelRequests) notifyFuelDecision(ctx context.Context, req models.FuelRequest) {
	tellSender(ctx, f.Events, f.Repo, senderFuelRequest, listFuel, req.ID, fuelName(req)+" "+req.Status,
		withReason(fmt.Sprintf("%s from %s, for %s, was %s.",
			fuelName(req), askedBy(req.RequesterName, req.RequesterDept), fuelAmount(req), req.Status), req.ReviewerNotes),
		FleetAppURL()+"/fuel-requests")
}

// ─────────────────────────────── cancel ─────────────────────────────────

func (f *FuelRequests) cancel(c *gin.Context) {
	id := c.Param("id")
	ctx := c.Request.Context()
	user := currentUser(c, f.Repo)

	var blocked, previous string
	updated, err := f.Repo.FuelRequests.Update(ctx, id, func(r *models.FuelRequest) {
		// Fulfilled requests are terminal — a fuel_record already exists.
		if r.Status == "fulfilled" || r.Status == "cancelled" {
			blocked = r.Status
			return
		}
		previous = r.Status
		r.Status = "cancelled"
	})
	if err != nil {
		respondError(c, err)
		return
	}
	if blocked != "" {
		c.JSON(http.StatusConflict, gin.H{
			"error":  "request cannot be cancelled in its current state",
			"status": blocked,
		})
		return
	}
	f.Repo.LogBest(ctx, "cancel", "fuel_request", id, "", user)
	// Only an approved request reached procurement (the approval event is
	// what imports it), so only that cancellation has a requisition — and
	// possibly a budget reservation — to withdraw.
	if previous == "approved" {
		f.emitCancelled(ctx, updated, user)
	}
	c.JSON(http.StatusOK, updated)
}

// ────────────────────────────── fulfil ──────────────────────────────────

// fuelFulfillBody carries the actuals captured at the pump. Every field is
// optional; absent fields fall back to the request's planned values (and the
// current date). Total is always derived from litres × unitPrice so it passes
// fuel-record validation.
type fuelFulfillBody struct {
	Litres    float64 `json:"litres"`
	UnitPrice float64 `json:"unitPrice"`
	Odo       float64 `json:"odo"`
	Station   string  `json:"station"`
	Invoice   string  `json:"invoice"`
	Date      string  `json:"date"`
}

func (f *FuelRequests) fulfill(c *gin.Context) {
	id := c.Param("id")
	ctx := c.Request.Context()

	req, err := f.Repo.FuelRequests.Get(ctx, id)
	if err != nil {
		respondError(c, err)
		return
	}
	if req.Status != "approved" {
		c.JSON(http.StatusConflict, gin.H{
			"error":  "only approved requests can be fulfilled",
			"status": req.Status,
		})
		return
	}
	if req.FuelRecordID != "" {
		c.JSON(http.StatusConflict, gin.H{
			"error":        "request already fulfilled",
			"fuelRecordId": req.FuelRecordID,
		})
		return
	}
	// Body is optional — a fulfilment with no overrides uses the planned values.
	var body fuelFulfillBody
	_ = c.ShouldBindJSON(&body)

	litres := req.RequestedLitres
	if body.Litres > 0 {
		litres = body.Litres
	}
	unitPrice := req.EstUnitPrice
	if body.UnitPrice > 0 {
		unitPrice = body.UnitPrice
	}
	station := req.Station
	if body.Station != "" {
		station = body.Station
	}
	// The pump reading when given; otherwise the reading taken when the
	// request was raised, so the fill-up still has one for efficiency.
	odo := body.Odo
	if odo <= 0 {
		odo = req.Odo
	}
	date := body.Date
	if date == "" {
		date = time.Now().UTC().Format("2006-01-02")
	}
	if err := fulfilmentWithinApproval(req, litres, litres*unitPrice, f.cfg.FuelFulfilTolerancePct); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	if !f.commitmentAuthorized(c, req) {
		return
	}

	rec := models.FuelRecord{
		VehicleID: req.VehicleID,
		DriverID:  req.DriverID,
		Date:      date,
		Litres:    litres,
		UnitPrice: unitPrice,
		Total:     litres * unitPrice,
		Station:   station,
		Invoice:   body.Invoice,
		Odo:       odo,
		Notes:     "Fulfils fuel request " + id,
	}
	created, err := f.records.CreateRecord(c, &rec, events.FuelRecordedOrigin{
		FuelRequestID: req.ID,
		Dept:          req.RequesterDept,
	})
	if err != nil {
		respondMutationError(c, err)
		return
	}

	user := currentUser(c, f.Repo)
	updated, err := f.Repo.FuelRequests.Update(ctx, id, func(r *models.FuelRequest) {
		r.Status = "fulfilled"
		r.FuelRecordID = created.ID
	})
	if err != nil {
		// The fuel record was created but the link write failed. Surface the
		// record id so the caller can reconcile rather than silently lose it.
		c.JSON(http.StatusInternalServerError, gin.H{
			"error":        err.Error(),
			"fuelRecordId": created.ID,
		})
		return
	}
	f.Repo.LogBest(ctx, "fulfill", "fuel_request", id, created.ID, user)
	c.JSON(http.StatusOK, gin.H{"request": updated, "fuelRecord": created})
}

func (f *FuelRequests) emitApproved(ctx context.Context, req models.FuelRequest, user string) {
	if f.Events == nil || !f.Events.Enabled() {
		return
	}
	// Payload is enriched (litres/estTotal/currency/station/requester/dept) so a
	// downstream consumer — procurement's fleet-fuel bridge — can turn an
	// approved fuel request into a sourcing requisition without a callback.
	// Numbers are formatted as strings to match the fleet.fuel.recorded shape.
	// requestNo and vehiclePlate are what people read; the ids are for matching.
	plate := ""
	if v, err := f.Repo.Vehicles.Get(ctx, req.VehicleID); err == nil {
		plate = v.Plate
	}
	f.Events.PublishFleet(ctx, events.TypeFuelRequestApproved, events.FleetEventData(map[string]string{
		"requestId":    req.ID,
		"requestNo":    req.RequestNo,
		"vehiclePlate": plate,
		"vehicleId":    req.VehicleID,
		"status":       req.Status,
		"approvedBy":   user,
		"litres":       fmt.Sprintf("%.2f", req.RequestedLitres),
		"estTotal":     fmt.Sprintf("%.2f", req.EstTotal),
		"currency":     envOr("FLEET_FUEL_CURRENCY", "UGX"),
		"station":      req.Station,
		"requester":    req.RequesterName,
		"dept":         req.RequesterDept,
		"purpose":      req.Purpose,
		// Chain linkage so consumers (and the audit trail) can tie the spend
		// back to the vehicle request / journey plan it was raised against.
		"serviceRequestId": req.RequestID,
		"jmpId":            req.JmpID,
	}), req.ID, req.ID)
}

// emitCancelled tells procurement an approved request was withdrawn, so the
// requisition it imported is withdrawn too and any budget it reserved returns
// to the envelope.
func (f *FuelRequests) emitCancelled(ctx context.Context, req models.FuelRequest, user string) {
	if f.Events == nil || !f.Events.Enabled() {
		return
	}
	f.Events.PublishFleet(ctx, events.TypeFuelRequestCancelled, events.FleetEventData(map[string]string{
		"requestId":   req.ID,
		"vehicleId":   req.VehicleID,
		"status":      req.Status,
		"cancelledBy": user,
	}), req.ID, req.ID)
}
