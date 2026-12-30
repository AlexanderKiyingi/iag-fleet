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
