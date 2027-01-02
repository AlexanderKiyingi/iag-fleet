package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	platformauth "github.com/alvor-technologies/iag-platform-go/authclient"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/iag/fleet-tool/backend/internal/ctxkeys"
	"github.com/iag/fleet-tool/backend/internal/events"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/procurementclient"
	"github.com/iag/fleet-tool/backend/internal/store"
	"github.com/iag/fleet-tool/backend/internal/testdb"
)

type keptEvents struct{ types []string }

func (k *keptEvents) Enqueue(_ context.Context, t, _ string, _ any) error {
	k.types = append(k.types, t)
	return nil
}
func (k *keptEvents) EnqueueTx(ctx context.Context, _ pgx.Tx, t, key string, v any) error {
	return k.Enqueue(ctx, t, key, v)
}
func (k *keptEvents) count(t string) int {
	n := 0
	for _, have := range k.types {
		if have == t {
			n++
		}
	}
	return n
}

type noTokens struct{}

func (noTokens) AuthorizeRequest(context.Context, *http.Request) error { return nil }

// Fleet's department approves an order, Procurement approves it next, and only
// then is it ordered — whatever the amount.
func TestIntegration_PurchaseOrderApproval(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	testdb.TruncateRegistry(t, pool)
	repo, ctx := store.NewRepository(pool), context.Background()

	answer := "" // Procurement's status for any order; "" = not there yet
	limit := 1e12 // what Asha may approve, kept by Procurement; below 0 = its list is down
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/approval-limits/check" {
			var in struct {
				Department, Email string
				Roles             []string
				Amount            float64
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			switch {
			case limit < 0:
				w.WriteHeader(http.StatusBadGateway)
			case in.Department != "FLEET" || in.Email != "asha@x.co" || len(in.Roles) != 1:
				w.WriteHeader(http.StatusBadRequest)
			case in.Amount > limit:
				_ = json.NewEncoder(w).Encode(map[string]any{"allowed": false, "reason": "You may approve up to UGX 5."})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"allowed": true})
			}
			return
		}
		if answer == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "x", "docNo": "PR-2027-0001", "status": answer})
	}))
	defer srv.Close()
	kept := &keptEvents{}
	bus := events.New(events.Config{Enabled: true, Brokers: []string{"127.0.0.1:1"}})
	bus.SetOutbox(kept)
	linked := &PurchaseOrders{Repo: repo, Events: bus, Procurement: procurementclient.New(procurementclient.Options{BaseURL: srv.URL, Tokens: noTokens{}})}

	router := func(p *PurchaseOrders, perms ...string) *gin.Engine {
		perms = append(perms, "fleet.view_desk_record", "fleet.add_desk_record", "fleet.change_desk_record", "fleet.delete_desk_record")
		gin.SetMode(gin.TestMode)
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set(ctxkeys.Claims, &platformauth.Claims{PrincipalType: platformauth.PrincipalUser, Name: "Asha", Email: "asha@x.co", Groups: []string{"fleet-manager"}, Permissions: perms})
			c.Set(ctxkeys.Permissions, perms)
			c.Set(ctxkeys.UserID, uuid.New())
		})
		NewDeskRecordResource(repo, p).Register(r.Group("/api"), "/desk-records")
		return r
	}
	clerk, manager := router(linked), router(linked, "fleet.approve_purchase_order")

	raise := func(status string) models.DeskRecord {
		t.Helper()
		w := do(manager, http.MethodPost, "/api/desk-records", gin.H{"kind": "purchase-order", "data": gin.H{
			"reference": "PO-7", "supplier": "Parts Ltd", "part": "Brake pads", "quantity": "4", "unitCost": "90000000", "status": status}})
		var r models.DeskRecord
		if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil || w.Code != http.StatusCreated {
			t.Fatalf("raise: %d %s", w.Code, w.Body)
		}
		return r
	}
	save := func(as *gin.Engine, r models.DeskRecord, change map[string]string) (int, models.DeskRecord) {
		t.Helper()
		stored, err := repo.DeskRecords.Get(ctx, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		data := map[string]string{}
		for k, v := range stored.Data {
			data[k] = v
		}
		for k, v := range change {
			data[k] = v
		}
		w := do(as, http.MethodPatch, "/api/desk-records/"+r.ID, gin.H{"data": data})
		var out models.DeskRecord
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	status := func(r models.DeskRecord) string {
		t.Helper()
		got, err := repo.DeskRecords.Get(ctx, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.Data["status"]
	}
	sync := func() {
		t.Helper()
		if err := linked.Sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	want := func(what string, got, want any) {
		t.Helper()
		if got != want {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
	}

	po := raise("Awaiting approval")
	code, _ := save(clerk, po, map[string]string{"status": "Ordered"})
	want("approve without the permission", code, 403)
	code, _ = save(manager, po, map[string]string{"status": "Received"})
	want("receive before any approval", code, 403)
	for _, limit = range []float64{5, -1} {
		code, _ = save(manager, po, map[string]string{"status": "Ordered"})
		want("approve above one's limit, or with the limits unreachable", code, 403)
	}
	limit = 1e12
	// The approver cannot be typed in.
	code, got := save(manager, po, map[string]string{"status": "Ordered", "approvedBy": "Somebody Else", "procurementStatus": "Approved"})
	want("department approval", code, 200)
	want("an approved order goes to Procurement", got.Data["status"], "With Procurement")
	want("who approved", got.Data["approvedBy"], "asha@x.co")
	want("Procurement's answer is not taken from a form", got.Data["procurementStatus"], "")
	want("sent", kept.count(events.TypePurchaseOrderApproved), 1)

	for _, s := range []string{"Received", "Partly received", "Awaiting approval", "Declined by Procurement"} {
		code, _ = save(manager, po, map[string]string{"status": s})
		want("before Procurement decides, to "+s, code, 403)
	}
	_, got = save(manager, po, map[string]string{"status": "Ordered"})
	want("ordered by hand before Procurement decides", got.Data["status"], "With Procurement")
	code, _ = save(manager, po, map[string]string{"quantity": "400"})
	want("change what was approved", code, 403)
	code, _ = save(manager, po, map[string]string{"quantity": "4.0", "notes": "Call first"})
	want("a note may still change", code, 200)
	want("remove a live order", do(manager, http.MethodDelete, "/api/desk-records/"+po.ID, nil).Code, 403)

	sync()
	want("not there yet", status(po), "With Procurement")
	want("sent again at once", kept.count(events.TypePurchaseOrderApproved), 1)
	if _, err := pool.Exec(ctx, `UPDATE desk_records SET data = jsonb_set(data, '{approvedAt}', '"2026-01-01T00:00:00Z"') WHERE id = $1`, po.ID); err != nil {
		t.Fatal(err)
	}
	sync()
	want("a lost order is sent again", kept.count(events.TypePurchaseOrderApproved), 2)
	answer = "Pending Approval"
	sync()
	want("still deciding", status(po), "With Procurement")
	answer = "Approved for Procurement"
	sync()
	want("Procurement approved", status(po), "Ordered")
	if r, _ := repo.DeskRecords.Get(ctx, po.ID); r.Data["procurementNumber"] != "PR-2027-0001" || r.Data["notes"] != "Call first" {
		t.Errorf("after Procurement: %v", r.Data)
	}
	code, _ = save(clerk, po, map[string]string{"status": "Received", "receivedQty": "4"})
	want("receive an ordered one", code, 200)

	// Cancelling, and what Procurement has already placed.
	second := raise("Ordered")
	want("raised as ordered still goes to Procurement", second.Data["status"], "With Procurement")
	answer = "Ordered"
	code, _ = save(manager, second, map[string]string{"status": "Cancelled"})
	want("cancel what the supplier already has", code, 403)
	answer = "Pending Approval"
	code, _ = save(manager, second, map[string]string{"status": "Cancelled"})
	want("cancel", code, 200)
	want("Procurement is told", kept.count(events.TypePurchaseOrderCancelled), 1)
	code, _ = save(manager, second, map[string]string{"status": "Ordered"})
	want("reopen a cancelled order", code, 403)

	third := raise("Ordered")
	answer = "Rejected"
	sync()
	want("Procurement declined", status(third), "Declined by Procurement")

	// Without the link Fleet's own approval is enough.
	alone := router(&PurchaseOrders{Repo: repo}, "fleet.approve_purchase_order")
	last := raise("Awaiting approval")
	_, got = save(alone, last, map[string]string{"status": "Ordered"})
	want("no Procurement link", got.Data["status"], "Ordered")
}
