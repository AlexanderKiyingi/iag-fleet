package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	platformauth "github.com/alvor-technologies/iag-platform-go/authclient"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/iag/fleet-tool/backend/internal/config"
	"github.com/iag/fleet-tool/backend/internal/ctxkeys"
	"github.com/iag/fleet-tool/backend/internal/events"
	"github.com/iag/fleet-tool/backend/internal/store"
	"github.com/iag/fleet-tool/backend/internal/testdb"
)

// sentEmails stands in for the outbox and keeps the email events.
type sentEmails struct{ all []map[string]any }

func (s *sentEmails) Enqueue(_ context.Context, eventType, _ string, payload any) error {
	if eventType == events.TypeFleetAlertRaised {
		s.all = append(s.all, payload.(events.PlatformEvent).Data)
	}
	return nil
}
func (s *sentEmails) EnqueueTx(ctx context.Context, _ pgx.Tx, t, k string, p any) error {
	return s.Enqueue(ctx, t, k, p)
}

// one returns the only email since the last call.
func (s *sentEmails) one(t *testing.T) (to, audience, template, text string) {
	t.Helper()
	if len(s.all) != 1 {
		t.Fatalf("want one email, got %v", s.all)
	}
	d := s.all[0]
	s.all = nil
	audience, _ = d["audience"].(string)
	v := d["variables"].(map[string]any)
	return d["recipient"].(string), audience, d["templateId"].(string), v["Title"].(string) + " | " + v["Body"].(string) + " | " + v["Href"].(string)
}

func TestIntegration_RequestEmails(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	testdb.TruncateRegistry(t, pool)
	t.Setenv("NOTIFY_DEFAULT_RECIPIENT", "")
	repo, ctx := store.NewRepository(pool), context.Background()
	veh, err := repo.Vehicles.Add(ctx, remediationVehicle("UBA 001A"))
	if err != nil {
		t.Fatal(err)
	}

	bus := events.New(events.Config{Brokers: []string{"unused:9092"}, Enabled: true})
	sent := &sentEmails{}
	bus.SetOutbox(sent)

	claims := &platformauth.Claims{PrincipalType: platformauth.PrincipalUser, Name: "Asha", Email: "asha@example.test", IsSuperuser: true}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxkeys.Claims, claims)
		c.Set(ctxkeys.UserID, uuid.New())
	})
	api := r.Group("/api")
	NewRequestResource(repo, bus).Register(api, "/requests")
	(&Workflows{Repo: repo, Events: bus}).Register(api)
	NewFuelRequests(repo, bus, nil, nil, config.Config{}).Register(api)
	post := func(want int, path string, body any) map[string]any {
		t.Helper()
		w := do(r, http.MethodPost, path, body)
		if w.Code != want {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	says := func(text string, id any, parts ...string) {
		t.Helper()
		for _, p := range parts {
			if !strings.Contains(text, p) {
				t.Errorf("email lacks %q: %s", p, text)
			}
		}
		if strings.Contains(text, id.(string)) {
			t.Errorf("email shows a database id: %s", text)
		}
	}

	// A vehicle request: the desk hears of it, the sender hears the answer.
	trip := gin.H{"requesterName": "Juliet", "requesterDept": "Construction", "purpose": "Site visit", "destination": "Ntungamo",
		"startDate": "2026-12-31", "urgency": "low", "status": "submitted", "submittedAt": "2026-12-30T09:00:00Z"}
	req := post(201, "/api/requests", trip)
	to, audience, template, text := sent.one(t)
	if to != "" || audience != "approvals.fleet" || template != "approval.pending" {
		t.Fatalf("new request: %q %q %q", to, audience, template)
	}
	says(text, req["id"], "Juliet (Construction)", "Site visit to Ntungamo on 2026-12-31", "https://iag-fleet.vercel.app/requests")

	approve := "/api/requests/" + req["id"].(string) + "/approve"
	post(200, approve, gin.H{"approved": true})
	if to, audience, template, text = sent.one(t); to != "asha@example.test" || audience != "" || template != "approval.decision" {
		t.Fatalf("decision: %q %q %q", to, audience, template)
	}
	says(text, req["id"], "Vehicle request approved")
	post(200, approve, gin.H{"approved": true})
	if len(sent.all) != 0 {
		t.Fatalf("approving twice emailed twice: %v", sent.all)
	}

	// A fuel request. created_by comes from the caller and must not choose the address.
	fuel := gin.H{"vehicleId": veh.ID, "requesterName": "Okello", "requestedLitres": 40, "station": "Total", "odo": 1200, "createdBy": "victim@example.test"}
	fr := post(201, "/api/fuel-requests", fuel)
	_, audience, _, text = sent.one(t)
	no, _ := fr["requestNo"].(string)
	if audience != "approvals.fleet" || no == "" {
		t.Fatalf("new fuel request: %q, number %q", audience, no)
	}
	says(text, fr["id"], no, "Okello", "40.00 litres at Total")
	post(200, "/api/fuel-requests/"+fr["id"].(string)+"/approve", gin.H{"approved": false, "notes": "tank is full"})
	if to, _, _, text = sent.one(t); to != "asha@example.test" {
		t.Fatalf("fuel decision went to %q", to)
	}
	says(text, fr["id"], no+" rejected", "tank is full")

	// An import is not a queue of new requests.
	post(201, "/api/requests/bulk", []any{trip, trip})
	if len(sent.all) != 0 {
		t.Fatalf("an import sent %d emails", len(sent.all))
	}

	// A sign-in without a real mailbox: the desk is told instead.
	claims.Email = "admin@iag.local"
	req = post(201, "/api/requests", trip)
	sent.one(t)
	post(200, "/api/requests/"+req["id"].(string)+"/approve", gin.H{"approved": false, "notes": "no car free"})
	if to, audience, _, _ = sent.one(t); to != "" || audience != "approvals.fleet" {
		t.Fatalf("no mailbox: %q %q", to, audience)
	}
}

// Fleet Settings → Request emails: once a list has people on it, they are told
// instead of the desk, and an approved fuel request reaches Procurement's list.
func TestIntegration_RequestEmailLists(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	testdb.TruncateRegistry(t, pool)
	if _, err := pool.Exec(context.Background(), `TRUNCATE request_email_lists`); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NOTIFY_DEFAULT_RECIPIENT", "")
	repo, ctx := store.NewRepository(pool), context.Background()
	veh, err := repo.Vehicles.Add(ctx, remediationVehicle("UBA 002A"))
	if err != nil {
		t.Fatal(err)
	}
	bus := events.New(events.Config{Brokers: []string{"unused:9092"}, Enabled: true})
	sent := &sentEmails{}
	bus.SetOutbox(sent)
	claims := &platformauth.Claims{PrincipalType: platformauth.PrincipalUser, Name: "Asha", Email: "asha@example.test", IsSuperuser: true}
	var perms []string
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxkeys.Claims, claims)
		c.Set(ctxkeys.UserID, uuid.New())
		c.Set(ctxkeys.Permissions, perms)
	})
	api := r.Group("/api")
	RegisterRequestEmails(api, repo)
	NewFuelRequests(repo, bus, nil, nil, config.Config{}).Register(api)

	raise := func(approve bool) map[string]any {
		t.Helper()
		w := do(r, http.MethodPost, "/api/fuel-requests", gin.H{"vehicleId": veh.ID, "requesterName": "Okello", "requestedLitres": 40, "estTotal": 200000, "odo": 1200})
		var fr map[string]any
		if _ = json.Unmarshal(w.Body.Bytes(), &fr); w.Code != 201 {
			t.Fatalf("create: %d %s", w.Code, w.Body)
		}
		if approve {
			if w = do(r, http.MethodPost, "/api/fuel-requests/"+fr["id"].(string)+"/approve", gin.H{"approved": true}); w.Code != 200 {
				t.Fatalf("approve: %d %s", w.Code, w.Body)
			}
		}
		return fr
	}
	told := func() (out []string) {
		for _, d := range sent.all {
			a, _ := d["audience"].(string)
			out = append(out, d["recipient"].(string)+a)
		}
		sent.all = nil
		return out
	}
	want := func(got []string, want ...string) {
		t.Helper()
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Fatalf("told %v, want %v", got, want)
		}
	}

	raise(true)
	want(told(), "approvals.fleet", "asha@example.test", "approvals.procurement")

	put := func(code int, body any) string {
		t.Helper()
		w := do(r, http.MethodPut, "/api/request-emails", body)
		if w.Code != code {
			t.Fatalf("put: %d %s", w.Code, w.Body)
		}
		return w.Body.String()
	}
	put(200, gin.H{"fuel": []string{" a@example.test ", "A@example.test", "b@example.test"}, "procurement": []string{"buyer@example.test"}})
	if w := do(r, http.MethodGet, "/api/request-emails", nil); w.Body.String() != `{"fuel":["a@example.test","b@example.test"],"procurement":["buyer@example.test"],"vehicle":[]}` {
		t.Fatalf("stored %s", w.Body)
	}
	fr := raise(true)
	last := sent.all[len(sent.all)-1]["variables"].(map[string]any)
	if b := last["Body"].(string); strings.Contains(b, fr["id"].(string)) || !strings.Contains(b, "UGX 200000") || !strings.Contains(last["Title"].(string), fr["requestNo"].(string)) {
		t.Errorf("procurement email: %v", last)
	}
	want(told(), "a@example.test", "b@example.test", "asha@example.test", "buyer@example.test")

	// Refused whole, in words, leaving what was there.
	for _, bad := range []string{"not-an-address", "admin@iag.local", "Asha <asha@example.test>"} {
		if msg := put(400, gin.H{"fuel": []string{}, "vehicle": []string{bad}}); !strings.Contains(msg, "cannot") && !strings.Contains(msg, "can receive mail") {
			t.Errorf("%s: %s", bad, msg)
		}
	}
	put(400, gin.H{"everyone": []string{"a@example.test"}})
	raise(false)
	want(told(), "a@example.test", "b@example.test")

	// Emptied: back to the desk.
	put(200, gin.H{"fuel": []string{}})
	raise(false)
	want(told(), "approvals.fleet")

	var logged int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_entries WHERE entity = 'request_emails'`).Scan(&logged); err != nil || logged != 2 {
		t.Errorf("activity log has %d list changes (%v), want 2", logged, err)
	}

	claims.IsSuperuser, perms = false, []string{"fleet.view_vehicle"}
	if w := do(r, http.MethodGet, "/api/request-emails", nil); w.Code != 403 {
		t.Errorf("without the permission: %d", w.Code)
	}
}
