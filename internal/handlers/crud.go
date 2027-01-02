// Package handlers contains the HTTP layer. Generic CRUD lives here;
// resource-specific endpoints (ticker, audit, admin) live alongside.
package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/iag/fleet-tool/backend/internal/auth"
	"github.com/iag/fleet-tool/backend/internal/events"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
)

var errDriverNotFound = errors.New("driver not found")

// Resource binds a Collection to a route group with full CRUD.
//
//	GET    /<base>          → list
//	GET    /<base>/:id      → fetch
//	POST   /<base>          → create (server-generates ID if missing)
//	PUT    /<base>/:id      → full replace
//	PATCH  /<base>/:id      → partial update via JSON-merge into stored value
//	DELETE /<base>/:id      → remove
type Resource[T any, PT store.IdentifiablePtr[T]] struct {
	Repo       *store.Repository
	Collection *store.Collection[T, PT]
	// Entity is the noun used in audit logs and to derive permission codenames.
	Entity string
	// IDPrefix is used when generating IDs for items posted without one.
	IDPrefix string
	Events   *events.Bus
	// ServerOwnedFields names JSON fields a record write must not set, mapped to
	// the endpoint that does own them.
	//
	// Several fields on these models are state-machine outputs, not form values:
	// a maintenance work order becomes `completed` by POST /:id/complete, which
	// is the call that draws the parts. A record PATCH that set `status` directly
	// skipped the draw — and because completion refuses an already-completed row,
	// the work order was then stranded: completed on screen, no stock moved, and
	// no way to complete it properly.
	//
	// PATCH names its fields explicitly, so a named server-owned field is a
	// mistake worth reporting: it 409s and says which endpoint to use. PUT
	// replaces the whole object, so a client echoing back what it read is not
	// making a claim about these fields — there they are quietly carried forward
	// from the stored row instead.
	ServerOwnedFields map[string]string
	// EntryUnits lists entry-only unit fields (odoUnit, unit). On PATCH they are
	// applied to the values in the body before the merge; see EntryUnitSpec.
	EntryUnits []EntryUnitSpec
	// Optional hooks for entity-specific validation and side effects.
	BeforeCreate func(c *gin.Context, item *T) error
	BeforeUpdate func(c *gin.Context, item *T) error
	BeforeDelete func(ctx context.Context, id string) error
	AfterCreate  func(ctx context.Context, item T)
	// AfterSingleCreate runs for one record someone added, not for each row of
	// a bulk import: an import must not send an email per row.
	AfterSingleCreate func(ctx context.Context, item T)
	AfterUpdate  func(ctx context.Context, before, after T)
	AfterDelete  func(ctx context.Context, id string)
}

func (r *Resource[T, PT]) Register(rg *gin.RouterGroup, base string) {
	g := rg.Group(base)
	// Fail fast at startup if this entity's CRUD permissions are not in the
	// registered catalogue: an enforced-but-unseeded permission can never be
	// granted, so the routes would 403 forever. Surfacing it here (panic on
	// boot / in router tests) beats a silent permanent denial in production.
	for _, verb := range []string{"view_", "add_", "change_", "delete_"} {
		if !models.IsCatalogued(verb + r.Entity) {
			panic(fmt.Sprintf("fleet: CRUD resource %q enforces uncatalogued permission %q — add %q to models.crudEntities", r.Entity, verb+r.Entity, r.Entity))
		}
	}
	view := auth.RequirePerm("view_" + r.Entity)
	add := auth.RequirePerm("add_" + r.Entity)
	change := auth.RequirePerm("change_" + r.Entity)
	del := auth.RequirePerm("delete_" + r.Entity)
	g.GET("", view, r.list)
	// /search is the Django-admin-style filter+pagination endpoint —
	// returns { items, total, limit, offset } and accepts arbitrary
	// `?<column>=value` query params plus limit/offset/orderBy.
	// /list keeps backwards compat with anything that wants the flat
	// array (the existing Next.js store, CSV exporters, etc.).
	g.GET("/search", view, r.search)
	g.GET("/:id", view, r.get)
	g.POST("", add, r.create)
	g.POST("/bulk", add, r.bulkCreate)
	// PUT does a strict full-replace — any field absent from the body is
	// reset to its zero value. PATCH below preserves the existing fields
	// and merges the body in. The Next.js frontend only ever uses PATCH
	// because its mutator pattern is `{ ...item, ...patch }`. PUT is kept
	// for non-Next clients (admin tooling, scripts, future mobile apps)
	// that legitimately want full-replace semantics — collapsing the two
	// would force those callers to read-then-PATCH for a behaviour the
	// HTTP standard already names.
	g.PUT("/:id", change, r.replace)
	g.PATCH("/:id", change, r.patch)
	g.PATCH("/bulk", change, r.bulkPatch)
	g.DELETE("/:id", del, r.remove)
	g.DELETE("/bulk", del, r.bulkDelete)
}

// maxBulkItems caps the array size accepted by /bulk. The whole batch is
// inserted under one transaction; very large batches hold locks for too
// long and exceed pgx's protocol-level memory ceilings. 1000 is well
// above any realistic CSV import while staying comfortable on the
// server side.
const maxBulkItems = 1000

// listFlatMaxRows bounds the flat-array GET /<base>.
//
// The endpoint predates /search and still answers with a bare array, so it has
// no envelope to carry a "there is more" flag — which is exactly why it needed
// a bound and never got one. On append-only tables (trips, fuel, api_audit) an
// unbounded array grows forever, and the CSV exporters and the Next.js store
// that use it both slow down every month.
//
// The cap is set well above any real page and the response says when it bites,
// via X-Result-Truncated, so a truncated export is detectable rather than
// silently short. Callers that want more paginate through /search.
const listFlatMaxRows = 5000

func (r *Resource[T, PT]) list(c *gin.Context) {
	items, err := r.Collection.ListCapped(c.Request.Context(), listFlatMaxRows)
	if err != nil {
		respondError(c, err)
		return
	}
	if items == nil {
		items = []T{}
	}
	if len(items) == listFlatMaxRows {
		c.Header("X-Result-Truncated", "true")
		c.Header("X-Result-Limit", strconv.Itoa(listFlatMaxRows))
	}
	c.JSON(http.StatusOK, items)
}

func (r *Resource[T, PT]) get(c *gin.Context) {
	item, err := r.Collection.Get(c.Request.Context(), c.Param("id"))
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, item)
}

func (r *Resource[T, PT]) create(c *gin.Context) {
	var item T
	if err := bindJSONCoerced(c, &item); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if id := PT(&item).GetID(); id == "" {
		PT(&item).SetID(generateID(r.IDPrefix))
	}
	if r.BeforeCreate != nil {
		if err := r.BeforeCreate(c, &item); err != nil {
			respondMutationError(c, err)
			return
		}
	}
	created, err := r.Collection.Add(c.Request.Context(), item)
	if err != nil {
		respondError(c, err)
		return
	}
	if r.AfterCreate != nil {
		r.AfterCreate(c.Request.Context(), created)
	}
	if r.AfterSingleCreate != nil {
		r.AfterSingleCreate(c.Request.Context(), created)
	}
	r.Repo.LogBest(c.Request.Context(), "create", r.Entity, PT(&created).GetID(), "", currentUser(c, r.Repo))
	c.JSON(http.StatusCreated, created)
}

// bulkCreate accepts an array of items and inserts them all in one tx.
// Items missing an `id` get one server-generated using the same prefix
// as the per-row POST. The whole batch rolls back on the first failure;
// the response includes the index where the failure happened so the
// caller can fix that row in their CSV without rerunning everything.
func (r *Resource[T, PT]) bulkCreate(c *gin.Context) {
	var items []T
	if err := bindJSONCoercedSlice(c, &items); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if len(items) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "empty batch"})
		return
	}
	if len(items) > maxBulkItems {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{
			"error":  "batch too large",
			"limit":  maxBulkItems,
			"actual": len(items),
		})
		return
	}
	for i := range items {
		if id := PT(&items[i]).GetID(); id == "" {
			PT(&items[i]).SetID(generateID(r.IDPrefix))
		}
	}
	ctx := c.Request.Context()
	for i := range items {
		if r.BeforeCreate != nil {
			if err := r.BeforeCreate(c, &items[i]); err != nil {
				respondMutationError(c, err)
				return
			}
		}
	}
	created, err := r.Collection.BulkAdd(ctx, items)
	if err != nil {
		respondError(c, err)
		return
	}
	user := currentUser(c, r.Repo)
	for i := range created {
		if r.AfterCreate != nil {
			r.AfterCreate(ctx, created[i])
		}
		r.Repo.LogBest(ctx, "create", r.Entity, PT(&created[i]).GetID(), "bulk", user)
	}
	c.JSON(http.StatusCreated, gin.H{
		"added": len(created),
		"items": created,
	})
}

// search is the Django-admin-style filterable + paginated list endpoint.
// Sibling of `list` to keep the unfiltered flat-array contract intact for
// existing callers (Next.js store, CSV exporters).
//
// Query params:
//
//	limit=N         page size, capped at the Collection's listMaxLimit
//	offset=N        starting row (0-based)
//	orderBy=<col>   sort column; unknown columns are ignored
//	orderDesc=true  default; set to false for ascending
//	<column>=value  exact-match filter on any model column. Unknown
//	                column names are dropped silently.
//
// Response:
//
//	{ "items": [...T], "total": <int>, "limit": <int>, "offset": <int> }
func (r *Resource[T, PT]) search(c *gin.Context) {
	f := store.ListFilter{
		Filters: make(map[string]string),
	}

	// All non-reserved query params become filter candidates. The
	// Collection silently drops unknown columns, which keeps the surface
	// forgiving without exposing SQL injection (only known db tags map
	// through to the WHERE clause).
	reserved := map[string]struct{}{
		"limit": {}, "offset": {}, "orderBy": {}, "orderDesc": {},
	}
	for key, vals := range c.Request.URL.Query() {
		if _, skip := reserved[key]; skip {
			continue
		}
		if len(vals) > 0 && vals[0] != "" {
			f.Filters[key] = vals[0]
		}
	}

	if v := c.Query("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			f.Limit = n
		}
	}
	if v := c.Query("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			f.Offset = n
		}
	}
	f.OrderBy = c.Query("orderBy")
	// Default DESC matches the existing List() ordering. Pass
	// `orderDesc=false` to flip to ASC.
	f.OrderAsc = c.Query("orderDesc") == "false"

	items, total, err := r.Collection.ListFiltered(c.Request.Context(), f)
	if err != nil {
		respondError(c, err)
		return
	}
	if items == nil {
		items = []T{}
	}
	effLimit := f.Limit
	if effLimit <= 0 {
		effLimit = 100 // mirrors store.listDefaultLimit
	}
	c.JSON(http.StatusOK, gin.H{
		"items":  items,
		"total":  total,
		"limit":  effLimit,
		"offset": f.Offset,
	})
}

// bulkPatchBody applies one shared patch to many ids. Mirrors Django
// admin's "make selected active" pattern — a queryset and an action.
// For per-row variable patches, callers should issue PATCH /:id N times
// (or we add PATCH /bulk-rows later if the use case shows up).
type bulkPatchBody struct {
	IDs   []string        `json:"ids" binding:"required"`
	Patch json.RawMessage `json:"patch" binding:"required"`
}

func (r *Resource[T, PT]) bulkPatch(c *gin.Context) {
	var body bulkPatchBody
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if len(body.IDs) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ids: empty"})
		return
	}
	if len(body.IDs) > maxBulkItems {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{
			"error":  "batch too large",
			"limit":  maxBulkItems,
			"actual": len(body.IDs),
		})
		return
	}
	if len(strings.TrimSpace(string(body.Patch))) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "patch: empty"})
		return
	}
	if field, owner := rejectServerOwned(body.Patch, r.ServerOwnedFields); field != "" {
		c.JSON(http.StatusConflict, gin.H{
			"error": fmt.Sprintf("%q is not editable on a %s record — use %s", field, r.Entity, owner),
			"field": field,
			"owner": owner,
		})
		return
	}

	ctx := c.Request.Context()
	// Read the existing rows in ONE query, then merge in memory. Reading
	// before the BulkReplace is what keeps a missing-id error from rolling
	// anything back — the tx hasn't started yet — and that property does not
	// require reading them one at a time.
	existingByID, err := r.Collection.GetMany(ctx, body.IDs)
	if err != nil {
		respondError(c, err)
		return
	}

	// A unit typed in the patch must fit the family of every row's vehicle
	// (hours on an odometer vehicle, kWh on a tank vehicle are refused).
	patch, err := convertPatchEntryUnits(body.Patch, r.EntryUnits, nil)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if len(r.EntryUnits) > 0 && string(patch) != string(body.Patch) {
		for _, id := range body.IDs {
			if existing, ok := existingByID[id]; ok {
				vu := lookupVehicleUnits(ctx, r.Repo, vehicleIDOf(body.Patch, existing))
				if _, err := convertPatchEntryUnits(body.Patch, r.EntryUnits, vu); err != nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": err.Error(), "id": id})
					return
				}
			}
		}
	}
	body.Patch = patch

	merged := make([]T, 0, len(body.IDs))
	before := make([]T, 0, len(body.IDs))
	// Iterate body.IDs, not the map: BulkReplace returns rows in the order it
	// was given them, and `before[i]` has to line up with `updated[i]` below.
	// Reporting the FIRST missing id also matches what the serial loop did.
	for _, id := range body.IDs {
		existing, ok := existingByID[id]
		if !ok {
			c.JSON(http.StatusNotFound, gin.H{"error": "not found", "id": id})
			return
		}
		m, err := mergeJSON(existing, body.Patch)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error(), "id": id})
			return
		}
		if r.BeforeUpdate != nil {
			if err := r.BeforeUpdate(c, &m); err != nil {
				respondMutationError(c, err)
				return
			}
		}
		before = append(before, existing)
		merged = append(merged, m)
	}

	updated, err := r.Collection.BulkReplace(ctx, merged)
	if err != nil {
		respondError(c, err)
		return
	}

	user := currentUser(c, r.Repo)
	for i := range updated {
		if r.AfterUpdate != nil {
			r.AfterUpdate(ctx, before[i], updated[i])
		}
		r.Repo.LogBest(ctx, "update", r.Entity, PT(&updated[i]).GetID(), "bulk", user)
	}
	c.JSON(http.StatusOK, gin.H{
		"updated": len(updated),
		"items":   updated,
	})
}

// bulkDeleteBody is `{ "ids": ["...", "..."] }`. Returns the count
// actually removed; rows that didn't exist are silently absent from the
// count, which matches what `DELETE /:id` does on a stale id (404) — the
// bulk endpoint just doesn't 404 if some are missing, since "delete
// what's there" is the common batch intent. Resources with a BeforeDelete
// guard may also return "blocked": [{id, error}] for rows the guard
// refused (see bulkDelete).
type bulkDeleteBody struct {
	IDs []string `json:"ids" binding:"required"`
}

func (r *Resource[T, PT]) bulkDelete(c *gin.Context) {
	var body bulkDeleteBody
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if len(body.IDs) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ids: empty"})
		return
	}
	if len(body.IDs) > maxBulkItems {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{
			"error":  "batch too large",
			"limit":  maxBulkItems,
			"actual": len(body.IDs),
		})
		return
	}

	ctx := c.Request.Context()
	user := currentUser(c, r.Repo)

	// Fast path: with no per-row delete guard or side-effect, the whole
	// batch is one atomic DELETE … WHERE id = ANY. This covers every
	// entity that doesn't register BeforeDelete/AfterDelete.
	if r.BeforeDelete == nil && r.AfterDelete == nil {
		deleted, err := r.Collection.BulkDelete(ctx, body.IDs)
		if err != nil {
			respondError(c, err)
			return
		}
		for _, id := range body.IDs {
			r.Repo.LogBest(ctx, "delete", r.Entity, id, "bulk", user)
		}
		c.JSON(http.StatusOK, gin.H{"deleted": deleted})
		return
	}

	// Hook path: BeforeDelete/AfterDelete must run per id exactly as the
	// single-row remove() does — otherwise bulk delete would bypass the
	// referential guards (e.g. a vehicle/driver on a live journey) and skip
	// the domain-event emission. A row blocked by its guard is collected
	// into "blocked" and the rest still delete, matching the "delete what's
	// deletable" intent the missing-id behavior already implies. The batch
	// is capped at maxBulkItems and only two entities take this path, so the
	// per-row statements are bounded.
	deleted := 0
	blocked := make([]gin.H, 0)
	for _, id := range body.IDs {
		if r.BeforeDelete != nil {
			if err := r.BeforeDelete(ctx, id); err != nil {
				blocked = append(blocked, gin.H{"id": id, "error": err.Error()})
				continue
			}
		}
		if err := r.Collection.Delete(ctx, id); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				// Stale id — silently absent from the count, same as a
				// single DELETE /:id 404 against a missing row.
				continue
			}
			respondError(c, err)
			return
		}
		if r.AfterDelete != nil {
			r.AfterDelete(ctx, id)
		}
		r.Repo.LogBest(ctx, "delete", r.Entity, id, "bulk", user)
		deleted++
	}

	resp := gin.H{"deleted": deleted}
	if len(blocked) > 0 {
		resp["blocked"] = blocked
	}
	c.JSON(http.StatusOK, resp)
}

func (r *Resource[T, PT]) replace(c *gin.Context) {
	var item T
	if err := bindJSONCoerced(c, &item); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	id := c.Param("id")
	if len(r.ServerOwnedFields) > 0 {
		// A PUT carries the whole object, so a client echoing back what it read
		// is not asking to move these. Restore them from the stored row before
		// validation, so BeforeUpdate sees what will actually be written.
		stored, err := r.Collection.Get(c.Request.Context(), id)
		if err != nil {
			respondError(c, err)
			return
		}
		if err := preserveServerOwned(&item, stored, r.ServerOwnedFields); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	if r.BeforeUpdate != nil {
		if err := r.BeforeUpdate(c, &item); err != nil {
			respondMutationError(c, err)
			return
		}
	}
	existing, err := r.Collection.Get(c.Request.Context(), id)
	if err != nil {
		respondError(c, err)
		return
	}
	updated, err := r.Collection.Replace(c.Request.Context(), id, item)
	if err != nil {
		respondError(c, err)
		return
	}
	if r.AfterUpdate != nil {
		r.AfterUpdate(c.Request.Context(), existing, updated)
	}
	r.Repo.LogBest(c.Request.Context(), "update", r.Entity, id, "", currentUser(c, r.Repo))
	c.JSON(http.StatusOK, updated)
}

// patch reads the existing item, marshals it, applies the request body as a
// JSON merge, and unmarshals the result back. This matches the frontend's
// `{ ...item, ...patch }` semantics regardless of which fields are present.
func (r *Resource[T, PT]) patch(c *gin.Context) {
	id := c.Param("id")
	ctx := c.Request.Context()
	existing, err := r.Collection.Get(ctx, id)
	if err != nil {
		respondError(c, err)
		return
	}

	patchBytes, err := c.GetRawData()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if len(strings.TrimSpace(string(patchBytes))) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "empty body"})
		return
	}
	if field, owner := rejectServerOwned(patchBytes, r.ServerOwnedFields); field != "" {
		c.JSON(http.StatusConflict, gin.H{
			"error": fmt.Sprintf("%q is not editable on a %s record — use %s", field, r.Entity, owner),
			"field": field,
			"owner": owner,
		})
		return
	}

	patchBytes, err = convertPatchEntryUnits(patchBytes, r.EntryUnits,
		unitsIfTyped(ctx, r.Repo, r.EntryUnits, patchBytes, existing))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	merged, err := mergeJSON(existing, patchBytes)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if r.BeforeUpdate != nil {
		if err := r.BeforeUpdate(c, &merged); err != nil {
			respondMutationError(c, err)
			return
		}
	}

	updated, err := r.Collection.Replace(ctx, id, merged)
	if err != nil {
		respondError(c, err)
		return
	}
	if r.AfterUpdate != nil {
		r.AfterUpdate(ctx, existing, updated)
	}
	r.Repo.LogBest(ctx, "update", r.Entity, id, "", currentUser(c, r.Repo))
	c.JSON(http.StatusOK, updated)
}

func (r *Resource[T, PT]) remove(c *gin.Context) {
	id := c.Param("id")
	if r.BeforeDelete != nil {
		if err := r.BeforeDelete(c.Request.Context(), id); err != nil {
			respondMutationError(c, err)
			return
		}
	}
	if err := r.Collection.Delete(c.Request.Context(), id); err != nil {
		respondError(c, err)
		return
	}
	if r.AfterDelete != nil {
		r.AfterDelete(c.Request.Context(), id)
	}
	r.Repo.LogBest(c.Request.Context(), "delete", r.Entity, id, "", currentUser(c, r.Repo))
	c.Status(http.StatusNoContent)
}

// rejectServerOwned reports the first server-owned field named in a patch body,
// or "" when the body names none. It works on the raw JSON because that is the
// only place the caller's intent survives: after the merge, a field the caller
// set and a field it inherited are indistinguishable.
func rejectServerOwned(patch []byte, owned map[string]string) (field, owner string) {
	if len(owned) == 0 {
		return "", ""
	}
	var asMap map[string]json.RawMessage
	if err := json.Unmarshal(patch, &asMap); err != nil {
		// Not an object — the merge below rejects it with a better message.
		return "", ""
	}
	// Iterate `owned` in a fixed order rather than `asMap`, so a body naming
	// several reports the same one every time. Go map order is not stable, and an
	// error message that changes between identical requests is its own bug.
	for _, name := range sortedKeys(owned) {
		if _, present := asMap[name]; present {
			return name, owned[name]
		}
	}
	return "", ""
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// preserveServerOwned copies the server-owned fields from the stored row over
// whatever a PUT supplied, so a full replace cannot move them.
func preserveServerOwned[T any](incoming *T, stored T, owned map[string]string) error {
	if len(owned) == 0 {
		return nil
	}
	storedBytes, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	incomingBytes, err := json.Marshal(*incoming)
	if err != nil {
		return err
	}
	var storedMap, incomingMap map[string]json.RawMessage
	if err := json.Unmarshal(storedBytes, &storedMap); err != nil {
		return err
	}
	if err := json.Unmarshal(incomingBytes, &incomingMap); err != nil {
		return err
	}
	for name := range owned {
		if value, ok := storedMap[name]; ok {
			incomingMap[name] = value
		} else {
			// `omitempty` drops an unset field from the stored row entirely.
			// Deleting it here restores the zero value on unmarshal, which is
			// what "unset upstream" has to mean.
			delete(incomingMap, name)
		}
	}
	out, err := json.Marshal(incomingMap)
	if err != nil {
		return err
	}
	var fresh T
	if err := json.Unmarshal(out, &fresh); err != nil {
		return err
	}
	*incoming = fresh
	return nil
}

func mergeJSON[T any](existing T, patch []byte) (T, error) {
	base, err := json.Marshal(existing)
	if err != nil {
		return existing, err
	}
	var asMap map[string]any
	if err := json.Unmarshal(base, &asMap); err != nil {
		return existing, err
	}
	var patchMap map[string]any
	if err := json.Unmarshal(patch, &patchMap); err != nil {
		return existing, err
	}
	for k, v := range patchMap {
		asMap[k] = v
	}
	// The Next.js store submits form fields verbatim, so numeric/bool columns
	// can arrive as JSON strings ({"lat":"0.31"}). Coerce them to the target
	// struct field's scalar type before the round-trip; otherwise a plain
	// number column rejects the string with a 400 ("cannot unmarshal string
	// into Go struct field …"). Genuine string fields and unparseable input
	// are left untouched, so real bad input still surfaces its error below.
	coerceScalarStrings(reflect.TypeOf(existing), asMap)
	out, err := json.Marshal(asMap)
	if err != nil {
		return existing, err
	}
	var merged T
	if err := json.Unmarshal(out, &merged); err != nil {
		return existing, err
	}
	return merged, nil
}

// coerceScalarStrings rewrites string values in a merged patch map to the
// scalar Go type of the matching struct field, keyed by json tag. It exists
// because the frontend submits HTML form values as strings, so numeric and
// boolean columns (lat, lng, year, fuel, …) can arrive quoted and would
// otherwise fail the map→struct unmarshal. Only string values whose target
// field is a numeric/bool kind are touched (pointer fields are unwrapped):
// a blank "" is nulled out (so an unset lat/lng/year doesn't 400), and a
// non-empty value is parsed. Genuine string fields and unparseable non-empty
// values are left as-is so legitimately bad input still errors in the caller.
// bindJSONCoerced decodes a single JSON object request body into dst, first
// coercing string-encoded numeric/bool fields to dst's scalar field types —
// the same tolerance mergeJSON applies on PATCH. create (POST) and replace
// (PUT) bind whole models directly, and the Next.js store submits form values
// as strings, so without this a body like {"lat":"0.31"} would 400 here even
// though the equivalent PATCH succeeds. Domain validation still runs in the
// BeforeCreate/BeforeUpdate hooks; the models carry no gin `binding` tags, so
// nothing is lost by reading the raw body instead of ShouldBindJSON.
func bindJSONCoerced[T any](c *gin.Context, dst *T) error {
	raw, err := c.GetRawData()
	if err != nil {
		return err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	coerceScalarStrings(reflect.TypeOf(*dst), m)
	out, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return json.Unmarshal(out, dst)
}

// bindJSONCoercedSlice is the array-body form of bindJSONCoerced, used by the
// bulk-create / CSV-import path so each row gets the same string coercion.
func bindJSONCoercedSlice[T any](c *gin.Context, dst *[]T) error {
	raw, err := c.GetRawData()
	if err != nil {
		return err
	}
	var rows []map[string]any
	if err := json.Unmarshal(raw, &rows); err != nil {
		return err
	}
	var zero T
	rt := reflect.TypeOf(zero)
	for _, m := range rows {
		coerceScalarStrings(rt, m)
	}
	out, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	return json.Unmarshal(out, dst)
}

func coerceScalarStrings(t reflect.Type, m map[string]any) {
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return
	}
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		s, ok := m[name].(string)
		if !ok {
			continue
		}
		ft := t.Field(i).Type
		for ft.Kind() == reflect.Ptr {
			ft = ft.Elem()
		}
		isScalar := false
		switch ft.Kind() {
		case reflect.Float32, reflect.Float64,
			reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
			reflect.Bool:
			isScalar = true
		}
		if !isScalar {
			continue
		}
		// A blank form value for a numeric/bool column arrives as "" and must
		// be nulled out: JSON null unmarshals cleanly into both pointer fields
		// (→ nil) and value fields (→ zero), whereas "" fails the map→struct
		// unmarshal with "cannot unmarshal string into … float64". This is the
		// common case of editing a record whose lat/lng/etc. is unset.
		if s == "" {
			m[name] = nil
			continue
		}
		switch ft.Kind() {
		case reflect.Float32, reflect.Float64:
			if v, err := strconv.ParseFloat(s, 64); err == nil {
				m[name] = v
			}
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			if v, err := strconv.ParseInt(s, 10, 64); err == nil {
				m[name] = v
			}
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			if v, err := strconv.ParseUint(s, 10, 64); err == nil {
				m[name] = v
			}
		case reflect.Bool:
			if v, err := strconv.ParseBool(s); err == nil {
				m[name] = v
			}
		}
	}
}

func respondError(c *gin.Context, err error) {
	if errors.Is(err, store.ErrNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	if isUniqueViolation(err) {
		c.JSON(http.StatusConflict, gin.H{"error": "duplicate value"})
		return
	}
	// 0073: a vehicle put in two open pools on the same day.
	if msg, ok := exclusionViolation(err); ok {
		c.JSON(http.StatusConflict, gin.H{"error": msg})
		return
	}
	// A constraint violation is the request's fault, not the server's. Without
	// this the fallback below answered 500 with the raw driver text — and the
	// web app shows the service's error verbatim, so whoever was filling the
	// form got "null value in column \"permit_expiry\" of relation \"drivers\"
	// violates not-null constraint (SQLSTATE 23502)".
	if msg, ok := badRequestFromPg(err); ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
}

func respondMutationError(c *gin.Context, err error) {
	if errors.Is(err, errNotAllowed) {
		c.JSON(http.StatusForbidden, gin.H{"error": strings.TrimPrefix(err.Error(), errNotAllowed.Error()+": ")})
		return
	}
	if errors.Is(err, errDriverDoubleBooked) || errors.Is(err, errVehicleDoubleBooked) ||
		errors.Is(err, errDriverAlreadyOnVehicle) || errors.Is(err, errVehicleNotDispatchable) ||
		errors.Is(err, errToolboxIncomplete) || errors.Is(err, errVehicleInUse) || errors.Is(err, errVehicleHasHistory) ||
		errors.Is(err, errDriverInUse) || errors.Is(err, errTyrePositionTaken) ||
		errors.Is(err, errVehicleUnavailable) || errors.Is(err, errRequestWithdrawn) ||
		errors.Is(err, errPartsCreatedInFinance) || errors.Is(err, errPartOwnedByFinance) {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	if errors.Is(err, errDriverEligibility) || errors.Is(err, errInvalidFuelRecord) ||
		errors.Is(err, errInvalidFuelRequest) || errors.Is(err, errInvalidUnit) ||
		errors.Is(err, errVehicleNotFound) ||
		errors.Is(err, errDriverNotFound) || errors.Is(err, errDriverPermitInvalid) ||
		errors.Is(err, store.ErrNotFound) ||
		errors.Is(err, errInvalidPMSchedule) || errors.Is(err, errInvalidMaintenanceStatus) ||
		errors.Is(err, errInvalidComplianceDoc) || errors.Is(err, errInvalidComplianceExpiry) ||
		errors.Is(err, errInvalidTyre) || errors.Is(err, errInvalidInspectionTemplate) ||
		errors.Is(err, errTripRefsRequired) ||
		errors.Is(err, errInvalidTripKind) ||
		errors.Is(err, errInvalidPool) || errors.Is(err, errInvalidRequestSrc) ||
		errors.Is(err, errInvalidCostRate) ||
		errors.Is(err, errInvalidDeskRecord) ||
		errors.Is(err, errAuthorisationRefsRequired) ||
		errors.Is(err, errPermitNotAuthorised) {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	respondError(c, err)
}

// generateID mints a row id.
//
// It used to build a readable "VEH-DB70BF84" from a per-entity prefix. Migration
// 0043 retyped every entity id column to UUID, so a prefixed id is no longer a
// value those columns can hold — creation failed outright with `invalid input
// syntax for type uuid: "VEH-DB70BF84"`. The prefix is not recoverable: it was
// carried in the id itself, and the id is now a uuid.
//
// The prefix parameter is kept so the ~18 call sites still read as the entity
// they create, and because the ids stay client-minted. 0043 also set DEFAULT
// gen_random_uuid() on those columns, but several callers need the id before
// the insert — a workflow that creates a JMP and links a request to it in the
// same transaction cannot wait for RETURNING.
func generateID(prefix string) string {
	_ = prefix
	return uuid.NewString()
}

// generateYearID built a year-prefixed id like "JMP-2026-A3F7B1" so workflow-
// created rows sorted and displayed alongside client-generated ones. 0043 ended
// that for the same reason as generateID: the column is a uuid. Kept as its own
// function so the call sites that wanted the year shape are still findable if
// the display ordering is ever restored as a separate column.
func generateYearID(prefix string) string {
	return generateID(prefix)
}

// currentUser returns the username for audit purposes. Prefers the
// authenticated session user, then the X-Operator header (used by tooling /
// CSV imports running with a service account), then the stored ticker name.
// On DB error the ticker fallback returns empty; the audit row records
// "anonymous" rather than failing the request.
func currentUser(c *gin.Context, repo *store.Repository) string {
	if name := auth.OperatorName(c); name != "" {
		return name
	}
	if u := c.GetHeader("X-Operator"); u != "" {
		return u
	}
	t, err := repo.Ticker(c.Request.Context())
	if err != nil || t.Operator == "" {
		return "anonymous"
	}
	return t.Operator
}
