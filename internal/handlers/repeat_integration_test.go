package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	platformauth "github.com/alvor-technologies/iag-platform-go/authclient"
	"github.com/alvor-technologies/iag-platform-go/idempotency"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/iag/fleet-tool/backend/internal/auth"
	"github.com/iag/fleet-tool/backend/internal/ctxkeys"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/store"
	"github.com/iag/fleet-tool/backend/internal/testdb"
)

// What an offline location relies on: a record sent twice, at the same moment
// or before the record it depends on, ends up saved once and correct.
func TestIntegration_RepeatProtection(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	repo := store.NewRepository(pool)
	gin.SetMode(gin.TestMode)

	build := func(protect bool) *gin.Engine {
		r := gin.New()
		// "<user>" may do everything, "none:<user>" nothing.
		r.Use(func(c *gin.Context) {
			who := c.GetHeader("X-Test-User")
			if who == "" {
				return
			}
			cl := &platformauth.Claims{PrincipalType: platformauth.PrincipalUser, IsSuperuser: c.GetHeader("X-Test-None") == ""}
			cl.Subject = who
			c.Set(ctxkeys.Claims, cl)
			c.Set(ctxkeys.UserID, uuid.MustParse(who))
			c.Set(ctxkeys.Permissions, []string{})
		})
		api := r.Group("/api")
		api.Use(auth.StrictRBAC()) // as in production
		if protect {
			UseRepeatProtection(api, repo.RepeatKeys())
		}
		(&Resource[models.Trip, *models.Trip]{
			Repo: repo, Collection: repo.Trips, Entity: "trip", IDPrefix: "TRP",
			BeforeCreate: TripBeforeCreate(repo), BeforeUpdate: TripBeforeUpdate(repo),
		}).Register(api, "/trips")
		NewFuelRecords(repo, nil).Register(api, "/fuel")
		NewTripPODResource(repo).Register(api, "/trip-pods")
		NewWeighbridgeResource(repo).Register(api, "/weighbridge-tickets")
		(&Inspections{Repo: repo}).Register(api)
		return r
	}
	on, off := build(true), build(false)

	asha, ben := uuid.NewString(), uuid.NewString()
	type opt func(*http.Request)
	noPerm := func(r *http.Request) { r.Header.Set("X-Test-None", "1") }
	send := func(r *gin.Engine, method, path, user, key string, body any, opts ...opt) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, "/api"+path, bytes.NewReader(raw))
		if user != "" {
			req.Header.Set("X-Test-User", user)
		}
		if key != "" {
			req.Header.Set(idempotency.HeaderKey, key)
		}
		for _, o := range opts {
			o(req)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	want := func(t *testing.T, w *httptest.ResponseRecorder, code int, replayed bool) {
		t.Helper()
		if w.Code != code || (w.Header().Get(idempotency.HeaderReplayed) == "true") != replayed {
			t.Fatalf("got %d replayed=%q, want %d replayed=%v: %s",
				w.Code, w.Header().Get(idempotency.HeaderReplayed), code, replayed, w.Body)
		}
	}
	count := func(t *testing.T, table string) (n int) {
		t.Helper()
		if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	driver, vehicle := uuid.NewString(), uuid.NewString()
	seedCrew(t, repo, []string{driver}, []string{vehicle})
	// Trips on different days: a vehicle is refused a second trip on one day.
	day := 0
	trip := func(id string) map[string]any {
		day++
		m := map[string]any{"driverId": driver, "vehicleId": vehicle, "date": fmt.Sprintf("2026-11-%02d", day),
			"startLocation": "A", "endLocation": "B", "status": "scheduled"}
		if id != "" {
			m["id"] = id
		}
		return m
	}
	baseTrip := uuid.NewString()
	want(t, send(on, "POST", "/trips", asha, "", trip(baseTrip)), 201, false)
	tpl := send(on, "POST", "/inspection-templates", asha, "", map[string]any{"name": "Daily", "kind": "pre-trip", "active": true, "checklist": []any{}})
	want(t, tpl, 201, false)
	var tplRow struct{ ID string }
	_ = json.Unmarshal(tpl.Body.Bytes(), &tplRow)

	// No id in the bodies: the key alone has to stop the second record.
	for _, k := range []struct {
		path, table string
		body        func() map[string]any
	}{
		{"/trips", "trips", func() map[string]any { return trip("") }},
		{"/trip-pods", "trip_pods", func() map[string]any {
			return map[string]any{"tripId": baseTrip, "date": "2026-11-01", "receivedBy": "Shop"}
		}},
		{"/fuel", "fuel_records", func() map[string]any {
			return map[string]any{"vehicleId": vehicle, "driverId": driver, "date": "2026-11-01", "litres": 20, "unitPrice": 5000, "total": 100000, "station": "Depot", "odo": 1000}
		}},
		{"/inspections", "vehicle_inspections", func() map[string]any {
			return map[string]any{"templateId": tplRow.ID, "vehicleId": vehicle, "kind": "pre-trip", "status": "draft"}
		}},
		{"/weighbridge-tickets", "weighbridge_tickets", func() map[string]any {
			return map[string]any{"vehicleId": vehicle, "date": "2026-11-01", "site": "Mbale", "grossWeightKg": 9000, "status": "recorded"}
		}},
	} {
		t.Run(k.table, func(t *testing.T) {
			before := count(t, k.table)
			body, key := k.body(), "twice-"+k.table
			first := send(on, "POST", k.path, asha, key, body)
			want(t, first, 201, false)
			again := send(on, "POST", k.path, asha, key, body)
			want(t, again, 201, true)
			if first.Body.String() != again.Body.String() {
				t.Errorf("second answer differs:\n%s\n%s", first.Body, again.Body)
			}

			body, key = k.body(), "together-"+k.table
			var wg sync.WaitGroup
			codes := make([]int, 10)
			for i := range codes {
				wg.Add(1)
				go func() { defer wg.Done(); codes[i] = send(on, "POST", k.path, asha, key, body).Code }()
			}
			wg.Wait()
			for _, c := range codes {
				if c != 201 && c != 409 {
					t.Errorf("ten at once: %v", codes)
					break
				}
			}
			want(t, send(on, "POST", k.path, asha, key, body), 201, true)
			if got := count(t, k.table) - before; got != 2 {
				t.Errorf("%d new records, want 2", got)
			}
		})
	}

	t.Run("edit before its record", func(t *testing.T) {
		id := uuid.NewString()
		edit := map[string]any{"notes": "late"}
		if w := send(on, "PATCH", "/trips/"+id, asha, "edit-1", edit); w.Code != 404 {
			t.Fatalf("edit of a missing trip: %d %s", w.Code, w.Body)
		}
		want(t, send(on, "POST", "/trips", asha, "make-1", trip(id)), 201, false)
		want(t, send(on, "PATCH", "/trips/"+id, asha, "edit-1", edit), 200, false)
		want(t, send(on, "PATCH", "/trips/"+id, asha, "edit-1", edit), 200, true)
	})
	t.Run("keys belong to one person", func(t *testing.T) {
		a := send(on, "POST", "/trips", asha, "shared", trip(""))
		want(t, a, 201, false)
		b := send(on, "POST", "/trips", ben, "shared", trip(""))
		want(t, b, 201, false)
		if a.Body.String() == b.Body.String() {
			t.Error("Ben was given Asha's record")
		}
	})
	t.Run("same key, other record", func(t *testing.T) {
		want(t, send(on, "POST", "/trips", asha, "reused", trip("")), 201, false)
		want(t, send(on, "POST", "/trips", asha, "reused", trip("")), 422, false)
	})
	t.Run("permission is checked every time", func(t *testing.T) {
		body := trip("")
		want(t, send(on, "POST", "/trips", asha, "perm", body, noPerm), 403, false)
		want(t, send(on, "POST", "/trips", asha, "perm", body), 201, false)
		want(t, send(on, "POST", "/trips", asha, "perm", body, noPerm), 403, false)
		if w := send(on, "POST", "/trips", "", "perm", body); w.Code != 401 {
			t.Errorf("no caller: %d", w.Code)
		}
	})
	t.Run("without the header or the switch nothing changes", func(t *testing.T) {
		keys := count(t, "idempotency_keys")
		before := count(t, "fuel_records")
		f := map[string]any{"vehicleId": vehicle, "driverId": driver, "date": "2026-11-02", "litres": 20, "unitPrice": 5000, "total": 100000, "station": "Depot", "odo": 1100}
		want(t, send(on, "POST", "/fuel", asha, "", f), 201, false)
		want(t, send(off, "POST", "/fuel", asha, "k", f), 201, false)
		want(t, send(off, "POST", "/fuel", asha, "k", f), 201, false)
		if got := count(t, "fuel_records") - before; got != 3 {
			t.Errorf("%d new records, want 3", got)
		}
		if count(t, "idempotency_keys") != keys {
			t.Error("a key was stored with the switch off")
		}
	})
}
