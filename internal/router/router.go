// Package router wires Gin routes to handlers.
package router

import (
	"context"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin"

	"github.com/iag/fleet-iot/iot"
	"github.com/iag/fleet-tool/backend/internal/approvals"
	"github.com/iag/fleet-tool/backend/internal/auth"
	"github.com/iag/fleet-tool/backend/internal/cache"
	"github.com/iag/fleet-tool/backend/internal/config"
	"github.com/iag/fleet-tool/backend/internal/events"
	"github.com/iag/fleet-tool/backend/internal/handlers"
	fleetmw "github.com/iag/fleet-tool/backend/internal/middleware"
	"github.com/iag/fleet-tool/backend/internal/models"
	"github.com/iag/fleet-tool/backend/internal/notifications"
	"github.com/iag/fleet-tool/backend/internal/platform"
	"github.com/iag/fleet-tool/backend/internal/procurementclient"
	"github.com/iag/fleet-tool/backend/internal/security"
	"github.com/iag/fleet-tool/backend/internal/store"
	"github.com/iag/fleet-tool/backend/internal/warehouseclient"
)

// Options configures the router.
type Options struct {
	Config        config.Config
	AllowedOrigin string
	PlatformAuth  *fleetmw.PlatformAuth
	IoTStore      *iot.Store
	IoTHub        *iot.Hub
	// RoutingOSRMURL is the origin of an OSRM-compatible service, e.g. https://router.project-osrm.org
	// (no /route suffix). Empty = plan API still works using straight-line fallback only.
	RoutingOSRMURL string
	// Cache is optional response cache (Redis or [cache.NoOp]). Never nil after [New].
	Cache cache.Cache
	// TTLs apply when Cache is Redis; NoOp ignores them.
	TTLDashboard time.Duration
	TTLAnalytics time.Duration
	TTLReference time.Duration
	// NotificationsBroker is the in-process pubsub the producer publishes
	// to and the SSE handler subscribes from. nil falls back to a no-op
	// broker so the routes still register (handy for tests that don't
	// run the producer).
	NotificationsBroker *notifications.Broker
	Events              *events.Bus
	// Warehouse is the outbound iag-warehouse client. nil when stock
	// delegation is disabled.
	Warehouse *warehouseclient.Client
	// Procurement is the outbound iag-procurement client. nil when the
	// procurement integration is disabled; fuel-request reads then skip the
	// procurement-status enrichment.
	Procurement *procurementclient.Client
	Platform    platform.Services
	// Approvals runs the approval gates on stored chains. nil unless
	// APPROVAL_CHAINS_FROM_DB is on; then every gate behaves as before.
	Approvals *approvals.Gates
	// Lifecycle bounds the background goroutines New starts (currently the
	// shared fleet snapshot). Defaults to context.Background(); pass a
	// cancellable context from main so they stop on shutdown, and from tests
	// so they do not outlive the case that built the router.
	Lifecycle context.Context
}

// New builds the gin engine, attaches middleware, and registers all routes.
func New(repo *store.Repository, opts Options) *gin.Engine {
	if opts.Cache == nil {
		opts.Cache = cache.NoOp{}
	}
	if opts.TTLDashboard <= 0 {
		opts.TTLDashboard = 30 * time.Second
	}
	if opts.TTLAnalytics <= 0 {
		opts.TTLAnalytics = 45 * time.Second
	}
	if opts.TTLReference <= 0 {
		opts.TTLReference = 10 * time.Minute
	}

	r := gin.Default()
	// Pin trusted proxies so the per-IP rate limiters below key on the real,
	// non-spoofable client IP instead of a client-supplied X-Forwarded-For.
	// Only applied when TRUSTED_PROXIES is set (to the gateway/edge CIDR); left
	// unset it keeps gin's default so existing deployments don't regress.
	if len(opts.Config.TrustedProxies) > 0 {
		if err := r.SetTrustedProxies(opts.Config.TrustedProxies); err != nil {
			log.Fatalf("fleet: invalid TRUSTED_PROXIES: %v", err)
		}
	}
	// otelgin early so the server span covers the whole request chain; no-op
	// when the global tracer provider failed to init in main.
	r.Use(otelgin.Middleware("iag-fleet"))
	r.Use(corsMiddleware(opts.AllowedOrigin))
	r.Use(securityHeaders())
	r.Use(requestTimeout(getRequestTimeout()))

	health := func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
	r.GET("/healthz", health)
	r.GET("/health", health)
	r.GET("/ready", health)

	// Browsers can't set an Authorization header on a WebSocket, so the realtime
	// client passes the token as ?token=. Through the gateway this is lifted to a
	// Bearer header upstream; for a direct connection we lift it here so the
	// normal principal middleware authenticates the upgrade.
	r.Use(liftWebSocketToken())
	if opts.PlatformAuth != nil {
		r.Use(opts.PlatformAuth.AttachPrincipal())
	}
	r.Use(fleetmw.RequestAudit(repo))

	api := r.Group("/api")
	if opts.Config.StrictRBAC() {
		api.Use(auth.StrictRBAC())
	}
	// Before any route is registered: gin gives a route only the middleware
	// that was there first.
	if opts.Config.RepeatProtection {
		handlers.UseRepeatProtection(api, repo.RepeatKeys())
	}

	// Per-endpoint rate limits. The numbers are conservative defaults;
	// raise via env or a follow-up if real traffic warrants. Keys go to
	// the most discriminating identifier we have for the route. The
	// per-route limiters are stitched onto matching paths below via a
	// small dispatcher (gin doesn't let us reassign middleware after a
	// handler is registered, so we declare a tier middleware that picks
	// the right limiter by path).
	r.Use(perRouteRateLimits(map[string]gin.HandlerFunc{
		// Driver phones self-report GPS frequently while moving; give the route
		// its own bucket (~2/s sustained, burst 20) so a chatty app doesn't trip
		// the fleet-wide limiter, but a runaway client still gets capped.
		"/api/me/location": security.RateLimit(120, 20, security.ByIP),
	}, security.RateLimit(300, 60, security.ByIP)))

	(&handlers.Platform{Repo: repo}).Register(api)
	(&handlers.PlatformStatus{Services: opts.Platform, Procurement: opts.Procurement}).Register(api)

	// Resource Entity values match the codenames seeded in db/seed.sql so
	// "view_<entity>", "add_<entity>", "change_<entity>", "delete_<entity>"
	// resolve to real permissions.
	handlers.NewVehicleResource(repo, opts.Events).Register(api, "/vehicles")
	// Asset lifecycle is a transition, not a record edit — the vehicle resource
	// refuses to carry the fields, so this is the only way they move.
	(&handlers.VehicleLifecycle{Repo: repo, Events: opts.Events}).Register(api)

	handlers.NewDriverResource(repo).Register(api, "/drivers")

	// The driver–vehicle authorisation matrix (FR-DRV-04). Plain reference data:
	// an operator defines the categories, the licence classes, and which class may
	// operate which category. An empty matrix reads as "no opinion", so creating
	// these records is what turns the dispatch rule on.
	(&handlers.Resource[models.VehicleCategory, *models.VehicleCategory]{
		Repo: repo, Collection: repo.VehicleCategories, Entity: "vehicle_category", IDPrefix: "VCT",
	}).Register(api, "/vehicle-categories")

	(&handlers.Resource[models.PermitClass, *models.PermitClass]{
		Repo: repo, Collection: repo.PermitClasses, Entity: "permit_class", IDPrefix: "PCL",
	}).Register(api, "/permit-classes")

	(&handlers.Resource[models.PermitAuthorisation, *models.PermitAuthorisation]{
		Repo: repo, Collection: repo.PermitAuthorisations, Entity: "permit_authorisation", IDPrefix: "PAU",
		// Both references are NOT NULL uuids, so an unset one is a null-violation
		// 502 rather than a sentence telling the caller what they left out.
		BeforeCreate: handlers.RequireAuthorisationRefs,
		BeforeUpdate: handlers.RequireAuthorisationRefs,
	}).Register(api, "/permit-authorisations")

	handlers.NewJMPs(repo, opts.RoutingOSRMURL).Register(api, "/jmps")

	(&handlers.Resource[models.Cargo, *models.Cargo]{
		Repo: repo, Collection: repo.Cargo, Entity: "cargo", IDPrefix: "CRG",
	}).Register(api, "/cargo")

	(&handlers.Resource[models.CargoDoc, *models.CargoDoc]{
		Repo: repo, Collection: repo.CargoDocs, Entity: "cargo_doc", IDPrefix: "DOC",
	}).Register(api, "/cargo-docs")

	fuelRecords := handlers.NewFuelRecords(repo, opts.Events)
	fuelRecords.Register(api, "/fuel")
	fuelRequests := handlers.NewFuelRequests(repo, opts.Events, fuelRecords, opts.Procurement, opts.Config)
	fuelRequests.Chains = opts.Approvals
	fuelRequests.Register(api)
	handlers.MountApprovalChains(api, opts.Approvals)

	(&handlers.Resource[models.MaintenanceItem, *models.MaintenanceItem]{
		Repo: repo, Collection: repo.Maintenance, Entity: "maintenance_item", IDPrefix: "MX",
		// Completion is what draws the parts, and it refuses a work order that is
		// already completed. A form that could set the status directly left the
		// WO completed on screen with no stock moved and no way to complete it
		// properly, so the field belongs to the transitions.
		ServerOwnedFields: map[string]string{
			"status": "POST /api/maintenance/:id/complete or /advance-status",
		},
		// The odometer may be typed in miles (odoUnit); stored in km.
		EntryUnits:   []handlers.EntryUnitSpec{handlers.OdoEntryUnits("odo")},
		BeforeCreate: handlers.MaintenanceUnitsHook(repo),
		BeforeUpdate: handlers.MaintenanceUnitsHook(repo),
	}).Register(api, "/maintenance")

	handlers.NewPartResource(repo, handlers.PartRules{
		FollowFinance:    opts.Config.PartsFollowFinance,
		CreatedInFinance: opts.Config.PartsCreatedInFinance,
	}).Register(api, "/parts")
	handlers.RegisterUnlinkedParts(api, repo)

	handlers.NewTyreResource(repo).Register(api, "/tyres")

	(&handlers.Resource[models.Trip, *models.Trip]{
		Repo: repo, Collection: repo.Trips, Entity: "trip", IDPrefix: "TRP",
		// trips.vehicle_id and trips.driver_id are both NOT NULL. They used to
		// accept "" because the columns were TEXT; 0043 made them uuid, so an
		// unset reference is now NULL and Postgres refuses the insert. Without
		// this the caller gets a raw null-violation as a 502 instead of being
		// told which field they left out.
		EntryUnits:   []handlers.EntryUnitSpec{handlers.OdoEntryUnits("odometerStart", "odometerEnd")},
		BeforeCreate: handlers.TripBeforeCreate(repo),
		BeforeUpdate: handlers.TripBeforeUpdate(repo),
	}).Register(api, "/trips")

	// Vehicle pools and availability (0073).
	handlers.RegisterPools(api, repo)
	handlers.RegisterCostRates(api, repo)
	handlers.RegisterRequestEmails(api, repo)

	(&handlers.Resource[models.SafetyEvent, *models.SafetyEvent]{
		Repo: repo, Collection: repo.Safety, Entity: "safety_event", IDPrefix: "SAF",
		ServerOwnedFields: map[string]string{
			"status": "POST /api/safety/:id/advance-status",
		},
	}).Register(api, "/safety")

	handlers.NewComplianceResource(repo).Register(api, "/compliance")

	// The issues register (0083): faults reported against a vehicle.
	handlers.NewIssueResource(repo).Register(api, "/issues")

	// The Fleet desk's own lists (0084): budgets, purchase orders, counts…
	handlers.NewDeskRecordResource(repo).Register(api, "/desk-records")

	// Operations records and the carrier master (0057).
	handlers.RegisterOperationsResources(api, repo)
	// JMP waypoint library (0060) — researched places, not geofences.
	(&handlers.RoutePlaces{Repo: repo}).Register(api)

	handlers.NewRequestResource(repo, opts.Events).Register(api, "/requests")

	(&handlers.Resource[models.TaskItem, *models.TaskItem]{
		Repo: repo, Collection: repo.Tasks, Entity: "task_item", IDPrefix: "TSK",
	}).Register(api, "/tasks")

	(&handlers.Resource[models.DeploymentDay, *models.DeploymentDay]{
		Repo: repo, Collection: repo.Deployment, Entity: "deployment_day", IDPrefix: "DPL",
	}).Register(api, "/deployment")

	(&handlers.Admin{Repo: repo, Cache: opts.Cache, Config: opts.Config}).Register(api)
	(&handlers.Reference{Cache: opts.Cache, TTL: opts.TTLReference}).Register(api)
	(&handlers.Workflows{Chains: opts.Approvals, Repo: repo, Events: opts.Events, RoutingOSRMURL: opts.RoutingOSRMURL, Config: opts.Config, Warehouse: opts.Warehouse, IoTStore: opts.IoTStore, IoTHub: opts.IoTHub}).Register(api)
	(&handlers.Inspections{Repo: repo}).Register(api)
	(&handlers.PMSchedules{Repo: repo, Events: opts.Events}).Register(api)
	(&handlers.Dashboard{Repo: repo, Cache: opts.Cache, TTL: opts.TTLDashboard}).Register(api)
	(&handlers.Analytics{Repo: repo, Cache: opts.Cache, TTL: opts.TTLAnalytics}).Register(api)
	(&handlers.Reports{Repo: repo}).Register(api)
	(&handlers.Calendar{Repo: repo}).Register(api)
	// One shared gate caps total concurrent SSE streams (track + fleet-live)
	// across the service (FLEET_MAX_SSE_STREAMS, default 1000).
	streamGate := handlers.NewStreamGate()

	// One snapshot for the whole process, not one poll per connection. See
	// handlers.FleetSnapshotter for why: the per-connection version made the
	// live map's database cost scale with viewers rather than with fleet size.
	lifecycle := opts.Lifecycle
	if lifecycle == nil {
		lifecycle = context.Background()
	}
	fleetSnap := handlers.NewFleetSnapshotter(repo, opts.IoTHub, 3*time.Second, nil)
	go fleetSnap.Run(lifecycle)
	(&handlers.FleetLive{Repo: repo, Hub: opts.IoTHub, Gate: streamGate, Snap: fleetSnap}).Register(api)

	// Notifications. Always register so the route table matches the
	// frontend's expectations even if the producer ticker isn't started
	// (e.g. in tests); a missing broker degrades to a never-firing one.
	notifBroker := opts.NotificationsBroker
	if notifBroker == nil {
		notifBroker = notifications.NewBroker()
	}
	(&handlers.Notifications{Repo: repo, Broker: notifBroker}).Register(api)

	// Unified realtime WebSocket: multiplexes fleet positions, per-vehicle track,
	// and the notification bell over one connection (GET /api/realtime/ws).
	(&handlers.RealtimeWS{
		Repo: repo, Hub: opts.IoTHub, Store: opts.IoTStore, Snap: fleetSnap,
		Broker: notifBroker, AllowedOrigin: opts.AllowedOrigin,
	}).Register(api)

	(&handlers.Routing{OSRMBaseURL: opts.RoutingOSRMURL}).Register(api)

	// Always attach IoT routes so the route table matches the Next.js client
	// even if a test harness omits a store — handlers return 503 when
	// telemetry is not configured instead of 404-no-route.
	(&handlers.IoT{Store: opts.IoTStore, Hub: opts.IoTHub, Repo: repo, Events: opts.Events, Gate: streamGate}).Register(api)

	return r
}

// perRouteRateLimits dispatches to a path-specific limiter when one is
// configured, otherwise falls through to the fleet-wide default. We can't
// register middleware after a handler in gin, so this is the cleanest way
// to scope per-endpoint limits without splitting the route group up.
func perRouteRateLimits(byPath map[string]gin.HandlerFunc, fallback gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		if mw, ok := byPath[c.Request.URL.Path]; ok {
			mw(c)
			if c.IsAborted() {
				return
			}
			c.Next()
			return
		}
		fallback(c)
	}
}

// liftWebSocketToken copies a ?token= query param onto the Authorization header
// for WebSocket upgrade requests, so the standard principal middleware can
// authenticate a direct (non-gateway) realtime connection.
func liftWebSocketToken() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.GetHeader("Authorization") == "" && strings.EqualFold(c.GetHeader("Upgrade"), "websocket") {
			if t := c.Query("token"); t != "" {
				c.Request.Header.Set("Authorization", "Bearer "+t)
			}
		}
		c.Next()
	}
}

func corsMiddleware(allowed string) gin.HandlerFunc {
	allowedOrigins := splitAllowedOrigins(allowed)
	allowAny := allowed == "*"
	return func(c *gin.Context) {
		origin := c.GetHeader("Origin")
		if allowAny || (origin != "" && originAllowed(origin, allowedOrigins)) {
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Vary", "Origin")
		}
		c.Header("Access-Control-Allow-Credentials", "true")
		c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		c.Header("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Operator, X-CSRF-Token, Idempotency-Key")
		c.Header("Access-Control-Expose-Headers", "X-CSRF-Token, Idempotent-Replayed")
		c.Header("Access-Control-Max-Age", "86400")
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

func splitAllowedOrigins(allowed string) []string {
	if allowed == "" || allowed == "*" {
		return nil
	}
	parts := strings.Split(allowed, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func originAllowed(origin string, allowed []string) bool {
	for _, candidate := range allowed {
		if origin == candidate {
			return true
		}
	}
	return false
}

func securityHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'; connect-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; font-src 'self' data:")
		c.Header("X-Frame-Options", "DENY")
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("Referrer-Policy", "strict-origin-when-cross-origin")
		c.Header("Permissions-Policy", "geolocation=(), microphone=(), camera=(), interest-cohort=()")
		c.Header("X-XSS-Protection", "1; mode=block")
		if c.Request.TLS != nil {
			c.Header("Strict-Transport-Security", "max-age=31536000; includeSubDomains; preload")
		}
		c.Next()
	}
}

func getRequestTimeout() time.Duration {
	timeout := os.Getenv("REQUEST_TIMEOUT")
	if timeout == "" {
		return 30 * time.Second
	}
	d, err := time.ParseDuration(timeout)
	if err != nil {
		return 30 * time.Second
	}
	return d
}

func requestTimeout(timeout time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		path := c.Request.URL.Path
		if timeout <= 0 || strings.HasSuffix(path, "/stream") {
			c.Next()
			return
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
		defer cancel()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}
