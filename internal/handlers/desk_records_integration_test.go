package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	platformauth "github.com/alvor-technologies/iag-platform-go/authclient"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/iag/fleet-tool/backend/internal/config"
	"github.com/iag/fleet-tool/backend/internal/ctxkeys"
	"github.com/iag/fleet-tool/backend/internal/store"
	"github.com/iag/fleet-tool/backend/internal/testdb"
)

// The calls the Fleet app makes: move a browser's row in under its own id, read
// one list a page at a time, change a record, remove it.
func TestIntegration_DeskRecords(t *testing.T) {
	pool, done := testdb.Pool(t)
	defer done()
	testdb.TruncateRegistry(t, pool)

	claims := &platformauth.Claims{PrincipalType: platformauth.PrincipalUser, Name: "Asha", IsSuperuser: true}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ctxkeys.Claims, claims)
		c.Set(ctxkeys.UserID, uuid.New())
		c.Set(ctxkeys.Permissions, claims.Permissions)
	})
	NewDeskRecordResource(store.NewRepository(pool), config.Config{}).Register(r.Group("/api"), "/desk-records")

	call := func(want int, method, path string, body any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(body)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, "/api/desk-records"+path, bytes.NewReader(raw)))
		if w.Code != want {
			t.Fatalf("%s %s: %d, want %d: %s", method, path, w.Code, want, w.Body)
		}
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	m := func(kv ...string) map[string]string {
		out := map[string]string{}
		for i := 0; i < len(kv); i += 2 {
			out[kv[i]] = kv[i+1]
		}
		return out
	}

	id := uuid.NewString()
	row := map[string]any{"id": id, "kind": "budget", "data": m("month", "2027-01", "amount", "5", "notes", "x")}
	if got := call(201, "POST", "", row); got["id"] != id || got["createdAt"] == "" {
		t.Fatalf("created %v", got)
	}
	// A second try at the same move must not make a second record.
	call(http.StatusConflict, "POST", "", row)

	for i := range 2 {
		call(201, "POST", "", map[string]any{"kind": "budget", "data": m("month", fmt.Sprint("2027-0", i+2))})
	}
	call(201, "POST", "", map[string]any{"kind": "warranty", "data": m("item", "Alternator")})
	first := call(200, "GET", "/search?kind=budget&limit=2&offset=0", nil)["items"].([]any)
	rest := call(200, "GET", "/search?kind=budget&limit=2&offset=2", nil)["items"].([]any)
	seen := map[any]bool{}
	for _, it := range append(first, rest...) {
		rec := it.(map[string]any)
		if rec["kind"] != "budget" {
			t.Errorf("another list's record: %v", rec)
		}
		seen[rec["id"]] = true
	}
	if len(seen) != 3 {
		t.Errorf("pages held %d budgets, want 3", len(seen))
	}

	// data is replaced whole: a field left out is gone, kind stays.
	got := call(200, "PATCH", "/"+id, map[string]any{"data": m("month", "2027-01", "amount", "9")})
	data := got["data"].(map[string]any)
	if got["kind"] != "budget" || data["amount"] != "9" || len(data) != 2 {
		t.Errorf("after the change: %v", got)
	}

	call(http.StatusBadRequest, "POST", "", map[string]any{"kind": "payroll", "data": m("a", "b")})
	call(http.StatusBadRequest, "POST", "", map[string]any{"kind": "budget", "data": m("month", " ")})

	call(200, "GET", "/"+id, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("DELETE", "/api/desk-records/"+id, nil))
	if w.Code >= 300 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	call(http.StatusNotFound, "GET", "/"+id, nil)

	claims = &platformauth.Claims{PrincipalType: platformauth.PrincipalUser, Permissions: []string{"fleet.view_desk_record"}}
	call(200, "GET", "/search?kind=budget", nil)
	call(http.StatusForbidden, "POST", "", row)
}
