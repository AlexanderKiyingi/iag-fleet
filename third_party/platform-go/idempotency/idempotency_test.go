package idempotency

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alvor-technologies/iag-platform-go/middleware"
)

func init() { gin.SetMode(gin.TestMode) }

// ---- unit tests (no database) ----

func TestValidKey(t *testing.T) {
	cases := map[string]bool{
		"":                        false,
		"a":                       true,
		"550e8400-e29b-41d4-a716": true,
		"with space ok":           true,
		strings.Repeat("k", 255):  true,
		strings.Repeat("k", 256):  false,
		"tab\there":               false,
		"nl\n":                    false,
		"caf\xc3\xa9":             false,
	}
	for k, want := range cases {
		if got := validKey(k); got != want {
			t.Errorf("validKey(%q) = %v, want %v", k, got, want)
		}
	}
}

func TestStorable(t *testing.T) {
	for code, want := range map[int]bool{200: true, 201: true, 204: true, 400: true, 404: true, 409: true, 422: true,
		408: false, 425: false, 429: false, 500: false, 502: false, 503: false} {
		if got := storable(code); got != want {
			t.Errorf("storable(%d) = %v, want %v", code, got, want)
		}
	}
}

func TestMigrationSQLQuotesSchema(t *testing.T) {
	sql := MigrationSQL("iag_warehouse")
	if !strings.Contains(sql, `"iag_warehouse"."idempotency_keys"`) {
		t.Fatalf("schema not qualified:\n%s", sql)
	}
	if !strings.Contains(MigrationSQL(`x"; DROP TABLE y; --`), `"x""; DROP TABLE y; --"`) {
		t.Fatal("schema name not escaped")
	}
	if !strings.Contains(sql, "response_headers JSONB") {
		t.Fatal("migration lacks response_headers")
	}
	if !strings.Contains(MigrationSQL(""), `CREATE TABLE IF NOT EXISTS "idempotency_keys"`) {
		t.Fatal("empty schema should leave the table unqualified")
	}
}

// Required mode refuses before touching the store, so a store over a nil-ish
// querier is never called.
func TestRequiredModeWithoutKey(t *testing.T) {
	r := gin.New()
	var ran int32
	r.POST("/x", Middleware(NewStore(panicQuerier{}, "s"), Options{Mode: Required}), func(c *gin.Context) {
		atomic.AddInt32(&ran, 1)
		c.Status(201)
	})
	w := do(r, "POST", "/x", "", `{}`, "")
	if w.Code != 400 || errCode(t, w) != CodeKeyRequired || ran != 0 {
		t.Fatalf("got %d %s, ran=%d", w.Code, w.Body, ran)
	}
}

func TestOptionalModeWithoutKeyPassesThrough(t *testing.T) {
	r := gin.New()
	r.POST("/x", Middleware(NewStore(panicQuerier{}, "s"), Options{}), func(c *gin.Context) { c.Status(201) })
	if w := do(r, "POST", "/x", "", `{}`, ""); w.Code != 201 {
		t.Fatalf("got %d", w.Code)
	}
}

func TestInvalidKey(t *testing.T) {
	r := gin.New()
	r.POST("/x", Middleware(NewStore(panicQuerier{}, "s"), Options{}), func(c *gin.Context) { c.Status(201) })
	w := do(r, "POST", "/x", strings.Repeat("k", 256), `{}`, "")
	if w.Code != 400 || errCode(t, w) != CodeKeyInvalid {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
}

// The codes follow apierr's UPPER_CASE convention.
func TestErrorCodesAreUpperCase(t *testing.T) {
	for _, c := range []string{CodeKeyRequired, CodeKeyInvalid, CodeInProgress, CodeKeyReused, CodeBodyTooLarge, CodeStoreUnavailable} {
		if c != strings.ToUpper(c) || !strings.HasPrefix(c, "IDEMPOTENCY_") {
			t.Errorf("code %q", c)
		}
	}
	r := gin.New()
	r.POST("/x", Middleware(NewStore(panicQuerier{}, "s"), Options{Mode: Required}), func(c *gin.Context) {})
	if got := errCode(t, do(r, "POST", "/x", "", `{}`, "")); got != "IDEMPOTENCY_KEY_REQUIRED" {
		t.Fatalf("wire code %q", got)
	}
}

func TestReplayHeadersAllowlist(t *testing.T) {
	h := http.Header{}
	h.Set("Location", "/v1/orders/7")
	h.Set("ETag", `"v3"`)
	h.Set("Set-Cookie", "s=1")
	h.Set("X-Request-ID", "abc")
	got := replayHeaders(h)
	if len(got) != 2 || got["Location"] != "/v1/orders/7" || got["ETag"] != `"v3"` {
		t.Fatalf("got %v", got)
	}
}

type panicQuerier struct{}

func (panicQuerier) QueryRow(context.Context, string, ...any) pgx.Row { panic("store used") }
func (panicQuerier) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	panic("store used")
}

// ---- live tests (real Postgres) ----

func livePool(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	url := os.Getenv("PLATFORM_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PLATFORM_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("idem_test_%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, `CREATE SCHEMA `+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, MigrationSQL(schema)); err != nil {
		t.Fatal(err)
	}
	// Running the migration twice must be harmless.
	if _, err := pool.Exec(ctx, MigrationSQL(schema)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DROP SCHEMA `+pgx.Identifier{schema}.Sanitize()+` CASCADE`)
		pool.Close()
	})
	return pool, schema
}

// asPrincipal stands in for middleware.Principal.
func asPrincipal(id string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if id != "" {
			c.Set(middleware.CtxPrincipalID, id)
		}
		c.Next()
	}
}

func principalFromHeader(c *gin.Context) {
	if p := c.GetHeader("X-Test-Principal"); p != "" {
		c.Set(middleware.CtxPrincipalID, p)
	}
	c.Next()
}

func do(r http.Handler, method, path, key, body, principal string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set(HeaderKey, key)
	}
	if principal != "" {
		req.Header.Set("X-Test-Principal", principal)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func errCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var b struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatalf("body %q is not an apierr envelope: %v", w.Body, err)
	}
	return b.Error.Code
}

func rowCount(t *testing.T, pool *pgxpool.Pool, schema string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM `+qualified(schema)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// counterRouter: POST /orders/:id creates an "order" and echoes the body,
// counting how often the handler runs.
func counterRouter(store *Store, opts Options, runs *int32) *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery(), principalFromHeader)
	r.POST("/orders/:id", Middleware(store, opts), func(c *gin.Context) {
		n := atomic.AddInt32(runs, 1)
		var in map[string]any
		_ = c.ShouldBindJSON(&in)
		c.JSON(http.StatusCreated, gin.H{"order": c.Param("id"), "run": n, "in": in})
	})
	return r
}

func TestFirstCallAndReplayLive(t *testing.T) {
	pool, schema := livePool(t)
	var runs int32
	r := counterRouter(NewStore(pool, schema), Options{}, &runs)

	first := do(r, "POST", "/orders/1", "k-1", `{"qty":3}`, "user-a")
	if first.Code != 201 || first.Header().Get(HeaderReplayed) != "" {
		t.Fatalf("first: %d %q replayed=%q", first.Code, first.Body, first.Header().Get(HeaderReplayed))
	}
	second := do(r, "POST", "/orders/1", "k-1", `{"qty":3}`, "user-a")
	if second.Code != 201 || second.Body.String() != first.Body.String() {
		t.Fatalf("replay differs: %d %q vs %q", second.Code, second.Body, first.Body)
	}
	if second.Header().Get(HeaderReplayed) != "true" {
		t.Fatal("replay missing Idempotent-Replayed header")
	}
	if ct := second.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("replay content type %q", ct)
	}
	if runs != 1 {
		t.Fatalf("handler ran %d times", runs)
	}
	// The handler saw the full body on the first call.
	if !strings.Contains(first.Body.String(), `"qty":3`) {
		t.Fatalf("handler did not get the body: %s", first.Body)
	}
}

func TestReplayStoresHeadersLive(t *testing.T) {
	pool, schema := livePool(t)
	var runs int32
	r := gin.New()
	r.Use(principalFromHeader)
	r.POST("/orders", Middleware(NewStore(pool, schema), Options{}), func(c *gin.Context) {
		atomic.AddInt32(&runs, 1)
		c.Header("Location", "/v1/orders/42")
		c.Header("ETag", `"v1"`)
		c.Header("X-Not-Stored", "yes")
		c.JSON(201, gin.H{"id": 42})
	})
	do(r, "POST", "/orders", "k-h", `{}`, "user-a")
	w := do(r, "POST", "/orders", "k-h", `{}`, "user-a")
	if w.Code != 201 || w.Header().Get(HeaderReplayed) != "true" || runs != 1 {
		t.Fatalf("got %d replayed=%q runs=%d", w.Code, w.Header().Get(HeaderReplayed), runs)
	}
	if w.Header().Get("Location") != "/v1/orders/42" || w.Header().Get("ETag") != `"v1"` {
		t.Fatalf("headers not replayed: %v", w.Header())
	}
	if w.Header().Get("X-Not-Stored") != "" {
		t.Fatal("non-allowlisted header was replayed")
	}
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("content type %q", w.Header().Get("Content-Type"))
	}

	// A response with none of the headers replays with none, and the
	// column holds an empty object rather than NULL.
	r.POST("/plain", Middleware(NewStore(pool, schema), Options{}), func(c *gin.Context) { c.String(200, "ok") })
	do(r, "POST", "/plain", "k-p", `{}`, "user-a")
	w = do(r, "POST", "/plain", "k-p", `{}`, "user-a")
	if w.Body.String() != "ok" || w.Header().Get("Location") != "" || w.Header().Get("ETag") != "" {
		t.Fatalf("plain replay: %q %v", w.Body, w.Header())
	}
	var stored string
	if err := pool.QueryRow(context.Background(), `SELECT response_headers::text FROM `+qualified(schema)+
		` WHERE key = 'k-p'`).Scan(&stored); err != nil || stored != "{}" {
		t.Fatalf("stored headers %q, %v", stored, err)
	}
}

func TestBodyMismatchLive(t *testing.T) {
	pool, schema := livePool(t)
	var runs int32
	r := counterRouter(NewStore(pool, schema), Options{}, &runs)

	do(r, "POST", "/orders/1", "k-2", `{"qty":3}`, "user-a")
	w := do(r, "POST", "/orders/1", "k-2", `{"qty":4}`, "user-a")
	if w.Code != 422 || errCode(t, w) != CodeKeyReused {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
	// Same route template, different concrete path: also a different request.
	w = do(r, "POST", "/orders/2", "k-2", `{"qty":3}`, "user-a")
	if w.Code != 422 || errCode(t, w) != CodeKeyReused {
		t.Fatalf("other path: got %d %s", w.Code, w.Body)
	}
	if runs != 1 {
		t.Fatalf("handler ran %d times", runs)
	}
}

func TestConcurrentPairLive(t *testing.T) {
	pool, schema := livePool(t)
	store := NewStore(pool, schema)
	var runs int32
	release := make(chan struct{})
	r := gin.New()
	r.Use(principalFromHeader)
	r.POST("/slow", Middleware(store, Options{}), func(c *gin.Context) {
		atomic.AddInt32(&runs, 1)
		<-release
		c.JSON(201, gin.H{"ok": true})
	})

	for round := 0; round < 20; round++ {
		key := fmt.Sprintf("pair-%d", round)
		var wg sync.WaitGroup
		results := make([]*httptest.ResponseRecorder, 2)
		start := make(chan struct{})
		for i := range results {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				results[i] = do(r, "POST", "/slow", key, `{}`, "user-a")
			}(i)
		}
		close(start)
		// Let both reach the store, then let the winner finish.
		time.Sleep(50 * time.Millisecond)
		release <- struct{}{}
		wg.Wait()

		var created, other int
		for _, w := range results {
			switch {
			case w.Code == 201 && w.Header().Get(HeaderReplayed) == "":
				created++
			case w.Code == 201 && w.Header().Get(HeaderReplayed) == "true":
				other++
			case w.Code == 409 && errCode(t, w) == CodeInProgress:
				other++
			default:
				t.Fatalf("round %d: unexpected %d %s", round, w.Code, w.Body)
			}
		}
		if created != 1 || other != 1 {
			t.Fatalf("round %d: created=%d other=%d", round, created, other)
		}
	}
	if runs != 20 {
		t.Fatalf("handler ran %d times for 20 keys", runs)
	}
}

func TestServerErrorNotStoredLive(t *testing.T) {
	pool, schema := livePool(t)
	store := NewStore(pool, schema)
	var runs int32
	r := gin.New()
	r.Use(gin.Recovery(), principalFromHeader)
	r.POST("/flaky", Middleware(store, Options{}), func(c *gin.Context) {
		switch atomic.AddInt32(&runs, 1) {
		case 1:
			c.JSON(503, gin.H{"error": "down"})
		case 2:
			panic("boom")
		default:
			c.JSON(201, gin.H{"ok": true})
		}
	})

	if w := do(r, "POST", "/flaky", "k-5", `{}`, "user-a"); w.Code != 503 {
		t.Fatalf("first: %d", w.Code)
	}
	if n := rowCount(t, pool, schema); n != 0 {
		t.Fatalf("5xx left %d rows", n)
	}
	if w := do(r, "POST", "/flaky", "k-5", `{}`, "user-a"); w.Code != 500 {
		t.Fatalf("panic: %d", w.Code)
	}
	if n := rowCount(t, pool, schema); n != 0 {
		t.Fatalf("panic left %d rows", n)
	}
	if w := do(r, "POST", "/flaky", "k-5", `{}`, "user-a"); w.Code != 201 || w.Header().Get(HeaderReplayed) != "" {
		t.Fatalf("third: %d replayed=%q", w.Code, w.Header().Get(HeaderReplayed))
	}
	if w := do(r, "POST", "/flaky", "k-5", `{}`, "user-a"); w.Code != 201 || w.Header().Get(HeaderReplayed) != "true" {
		t.Fatalf("fourth should replay: %d", w.Code)
	}
	if runs != 3 {
		t.Fatalf("handler ran %d times, want 3", runs)
	}
}

func TestClientErrorIsStoredLive(t *testing.T) {
	pool, schema := livePool(t)
	var runs int32
	r := gin.New()
	r.Use(principalFromHeader)
	r.POST("/bad", Middleware(NewStore(pool, schema), Options{}), func(c *gin.Context) {
		atomic.AddInt32(&runs, 1)
		c.JSON(400, gin.H{"error": gin.H{"code": "VALIDATION_ERROR"}})
	})
	do(r, "POST", "/bad", "k-6", `{}`, "user-a")
	w := do(r, "POST", "/bad", "k-6", `{}`, "user-a")
	if w.Code != 400 || w.Header().Get(HeaderReplayed) != "true" || runs != 1 {
		t.Fatalf("got %d replayed=%q runs=%d", w.Code, w.Header().Get(HeaderReplayed), runs)
	}
}

func TestSuccessOnlyReleasesRefusalsLive(t *testing.T) {
	pool, schema := livePool(t)
	runs := 0
	r := gin.New()
	r.Use(principalFromHeader)
	r.POST("/late", Middleware(NewStore(pool, schema), Options{SuccessOnly: true}), func(c *gin.Context) {
		runs++
		if runs == 1 {
			c.JSON(404, gin.H{"error": "not here yet"})
			return
		}
		c.JSON(200, gin.H{"runs": runs})
	})
	if w := do(r, "POST", "/late", "k-7", `{}`, "user-a"); w.Code != 404 {
		t.Fatalf("first: %d", w.Code)
	}
	if w := do(r, "POST", "/late", "k-7", `{}`, "user-a"); w.Code != 200 || w.Header().Get(HeaderReplayed) != "" {
		t.Fatalf("after a refusal: %d replayed=%q", w.Code, w.Header().Get(HeaderReplayed))
	}
	if w := do(r, "POST", "/late", "k-7", `{}`, "user-a"); w.Code != 200 || w.Header().Get(HeaderReplayed) != "true" || runs != 2 {
		t.Fatalf("after a success: %d replayed=%q runs=%d", w.Code, w.Header().Get(HeaderReplayed), runs)
	}
}

func TestRequiredModeLive(t *testing.T) {
	pool, schema := livePool(t)
	var runs int32
	r := counterRouter(NewStore(pool, schema), Options{Mode: Required}, &runs)
	w := do(r, "POST", "/orders/1", "", `{}`, "user-a")
	if w.Code != 400 || errCode(t, w) != CodeKeyRequired {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
	if w := do(r, "POST", "/orders/1", "k-7", `{}`, "user-a"); w.Code != 201 {
		t.Fatalf("with key: %d", w.Code)
	}
	if runs != 1 {
		t.Fatalf("runs=%d", runs)
	}
}

func TestPrincipalsDoNotCollideLive(t *testing.T) {
	pool, schema := livePool(t)
	var runs int32
	r := counterRouter(NewStore(pool, schema), Options{}, &runs)

	a := do(r, "POST", "/orders/1", "shared", `{"qty":1}`, "user-a")
	b := do(r, "POST", "/orders/1", "shared", `{"qty":1}`, "client:site-node")
	anon := do(r, "POST", "/orders/1", "shared", `{"qty":1}`, "")
	for name, w := range map[string]*httptest.ResponseRecorder{"a": a, "b": b, "anon": anon} {
		if w.Code != 201 || w.Header().Get(HeaderReplayed) != "" {
			t.Fatalf("%s: %d replayed=%q", name, w.Code, w.Header().Get(HeaderReplayed))
		}
	}
	// A different body from another principal is not a reuse either.
	if w := do(r, "POST", "/orders/1", "shared", `{"qty":9}`, "user-c"); w.Code != 201 {
		t.Fatalf("user-c: %d %s", w.Code, w.Body)
	}
	if runs != 4 {
		t.Fatalf("runs=%d", runs)
	}
	var scopes []string
	rows, err := pool.Query(context.Background(), `SELECT scope FROM `+qualified(schema)+` ORDER BY scope`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		scopes = append(scopes, s)
	}
	want := []string{"anonymous POST /orders/:id", "client:site-node POST /orders/:id", "user-a POST /orders/:id", "user-c POST /orders/:id"}
	if fmt.Sprint(scopes) != fmt.Sprint(want) {
		t.Fatalf("scopes %v, want %v", scopes, want)
	}
}

func TestStaleTakeoverLive(t *testing.T) {
	pool, schema := livePool(t)
	store := NewStore(pool, schema)
	ctx := context.Background()
	var runs int32
	r := gin.New()
	r.Use(asPrincipal("user-a"))
	r.POST("/x", Middleware(store, Options{StaleAfter: time.Minute}), func(c *gin.Context) {
		atomic.AddInt32(&runs, 1)
		c.JSON(201, gin.H{"ok": true})
	})
	// A crashed request left an in_progress row behind, two minutes old.
	req := httptest.NewRequest("POST", "/x", strings.NewReader(`{}`))
	hash := requestHash(req, []byte(`{}`))
	if _, err := pool.Exec(ctx, `INSERT INTO `+qualified(schema)+
		` (scope, key, request_hash, status, created_at) VALUES ($1, 'k-8', $2, 'in_progress', NOW() - interval '2 minutes')`,
		"user-a POST /x", hash); err != nil {
		t.Fatal(err)
	}
	if w := do(r, "POST", "/x", "k-8", `{}`, ""); w.Code != 201 || w.Header().Get(HeaderReplayed) != "" || runs != 1 {
		t.Fatalf("takeover: %d runs=%d", w.Code, runs)
	}

	// Without StaleAfter the same situation is a 409.
	r2 := gin.New()
	r2.Use(asPrincipal("user-a"))
	r2.POST("/x", Middleware(store, Options{}), func(c *gin.Context) { atomic.AddInt32(&runs, 1) })
	if _, err := pool.Exec(ctx, `INSERT INTO `+qualified(schema)+
		` (scope, key, request_hash, status, created_at) VALUES ($1, 'k-9', $2, 'in_progress', NOW() - interval '2 minutes')`,
		"user-a POST /x", hash); err != nil {
		t.Fatal(err)
	}
	if w := do(r2, "POST", "/x", "k-9", `{}`, ""); w.Code != 409 || errCode(t, w) != CodeInProgress || runs != 1 {
		t.Fatalf("no takeover: %d runs=%d", w.Code, runs)
	}
}

func TestPruneLive(t *testing.T) {
	pool, schema := livePool(t)
	store := NewStore(pool, schema)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO `+qualified(schema)+` (scope, key, request_hash, status, created_at) VALUES
		('s', 'old', 'h', 'completed', NOW() - interval '8 days'),
		('s', 'stuck', 'h', 'in_progress', NOW() - interval '8 days'),
		('s', 'new', 'h', 'completed', NOW() - interval '1 day')`); err != nil {
		t.Fatal(err)
	}
	n, err := store.Prune(ctx, 0)
	if err != nil || n != 2 {
		t.Fatalf("Prune = %d, %v; want 2", n, err)
	}
	if rowCount(t, pool, schema) != 1 {
		t.Fatal("recent key was pruned")
	}
}
