package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/alvor-technologies/iag-platform-go/corsenv"
	"github.com/alvor-technologies/iag-platform-go/runtimeenv"
)

// Config holds runtime settings for the fleet API.
type Config struct {
	Addr                 string
	Environment          string
	DatabaseURL          string
	TelemetryDatabaseURL string
	JWTIssuer            string
	JWKSURL              string
	Audience             string // aud claim the service requires on inbound tokens
	GatewayAPIPrefix     string
	CORSOrigin           string
	PublicAPIURL         string
	AutoMigrate          bool
	KafkaBrokers         []string
	// TrustedProxies pins gin's trusted proxies (gateway/edge CIDR) so the
	// per-IP rate limiter keys on the real, non-spoofable client IP. Empty leaves
	// gin's default (trust all) — spoofable; set behind the gateway.
	TrustedProxies      []string
	EventBusEnabled     bool
	ServiceClientID     string
	ServiceClientSecret string
	AuthTokenURL        string

	// Warehouse ("stores") delegation. When WarehouseDelegationEnabled is
	// true, fleet stops decrementing its local parts.stock on maintenance WO
	// completion and instead posts a stock issue to iag-warehouse, the
	// system-of-record for spare-parts stock. The other fields configure how
	// fleet reaches and labels those issues.
	WarehouseBaseURL           string
	WarehouseAudience          string
	WarehouseDelegationEnabled bool
	WarehouseIssueDepartment   string
	WarehouseIssueFailOpen     bool
	// WarehouseStockDepartment is whose stock fleet's work-order issues draw
	// (WAREHOUSE_STOCK_DEPARTMENT): fleet's HR department name, so parts come
	// from fleet's own stock and then General. Empty keeps warehouse's default,
	// the item's own department.
	WarehouseStockDepartment string

	// Finance owns stock items. PartsFollowFinance runs a consumer on
	// KafkaFinanceTopic that links each part to its finance item and keeps its
	// name, sku and status in step (PARTS_FOLLOW_FINANCE). PartsCreatedInFinance
	// closes local part creation (PARTS_CREATED_IN_FINANCE): a new part starts
	// as a finance item. Turn it on once the unlinked list is clear.
	PartsFollowFinance    bool
	PartsCreatedInFinance bool
	KafkaFinanceTopic     string

	// Finance owns the unit catalogue. When FinanceBaseURL is set (FINANCE_BASE_URL,
	// e.g. http://iag-finance.railway.internal:3006) fleet loads GET /v1/units
	// with a service token at start and every FinanceUnitsRefresh, so a unit
	// added in Finance (an hour meter, kWh) becomes usable without a deploy.
	// FINANCE_UNITS_FOLLOW_EVENTS=true also applies finance.unit.* events from
	// KafkaFinanceTopic between loads. Unset, the built-in list serves.
	FinanceBaseURL           string
	FinanceAudience          string
	FinanceUnitsRefresh      time.Duration
	FinanceUnitsFollowEvents bool

	// Procurement integration. When ProcurementIntegrationEnabled is true,
	// fleet reads back the sourcing requisition procurement imports from an
	// approved fuel request (origin_system=fleet) so the request detail can
	// show procurement's approval state. The credentials reuse the same
	// SERVICE_CLIENT_* / AUTH_TOKEN_URL as warehouse delegation.
	ProcurementBaseURL            string
	ProcurementAudience           string
	ProcurementIntegrationEnabled bool

	// FuelAuthorizationGateEnabled makes fulfilment wait for procurement to
	// finish AUTHORIZING the commitment. Without it, fulfil checks only that
	// the fuel request is approved in fleet, so a caller holding
	// add_fuel_record commits spend of any size without the GM (>= 5,000,000)
	// or CEO (>= 20,000,000) desk signing — bands that exist and bind on the
	// requisition procurement imports for this request.
	//
	// Authorization, not payment. Procurement's requisition chain encumbers
	// budget and ends at "Approved for Procurement"; migration 022 removed its
	// money desk precisely because that chain disburses nothing. Fuel is
	// routinely bought on credit, so waiting for payment would ground vehicles
	// over an invoice that is not due yet — and the chain cannot reach a paid
	// state anyway.
	//
	// Off by default, and inert unless ProcurementIntegrationEnabled: turning
	// the read-only bridge on must not start refusing fulfilments as a side
	// effect.
	FuelAuthorizationGateEnabled bool

	// FuelAuthorizationFailOpen decides what happens when procurement cannot be
	// reached while the gate is on. Fail-open logs and lets the fulfilment
	// through; fail-closed refuses it.
	//
	// Defaults to fail-OPEN, which is the opposite of how a money control
	// usually reads. A procurement outage would otherwise stop every vehicle in
	// the fleet from taking fuel, and a stranded truck is a worse and more
	// immediate failure than a band bypass that the audit trail still records.
	// Set false to require a reachable procurement.
	FuelAuthorizationFailOpen bool

	// FuelAuthorizationSince is the cutover for the gate's "no requisition"
	// case. A request approved at or after it must have a requisition in
	// procurement before it can be fulfilled: none yet means the bridge has not
	// imported it, and fulfilment waits (409) instead of treating fleet's
	// approval as the whole authorization. Requests approved before it predate
	// the integration and keep fleet's approval as their authorization.
	// Zero (FUEL_AUTHORIZATION_SINCE unset) applies the rule to every request.
	FuelAuthorizationSince time.Time

	// LargeOrderLimit is the order total at or above which approving a
	// purchase order needs fleet.approve_large_order. 0 (unset) means no order
	// is large, so nobody is asked for it until a limit is set.
	LargeOrderLimit float64

	// FuelFulfilTolerancePct is how far a fulfilment may exceed the approved
	// litres and estimated total (default 10). Above it the pump actuals were
	// never authorized — not by fleet's approver, and not by the procurement
	// desks that signed the requisition for estTotal — so fulfilment is
	// refused and a further request is needed for the difference.
	FuelFulfilTolerancePct float64

	// GateOrderingEnabled turns on SOFT status-ordering for the dispatch chain
	// and the JMP gates: out-of-order transitions (deploy before approval,
	// approving an assignment before the request is approved, completing or
	// approving mileage on a JMP whose dispatch was rejected) return 409 —
	// unless the caller holds the gate-override permission, in which case the
	// bypass is audit-logged. Off by default: gates stay independent until set.
	GateOrderingEnabled bool

	// ApprovalChainsFromDB moves fleet's five approval gates (request,
	// assignment, dispatch, mileage, fuel) onto platform-go's chainstore:
	// stored, versioned chains an admin can edit, with a walk pinned to the
	// version it started on. Off by default, and then nothing changes.
	// Migration 0080 must be applied first. APPROVAL_CHAINS_FROM_DB.
	ApprovalChainsFromDB bool

	// EnvironmentExplicit records whether ENVIRONMENT/APP_ENV was actually set,
	// as opposed to falling back to the "development" default. The distinction
	// matters for the runtime safeguards below: an unset value on a deployed
	// instance must not be read as a deliberate "this is a dev box".
	EnvironmentExplicit bool

	// Deployed reports that this process looks like a hosted instance rather
	// than a laptop — Railway's injected vars, or gin in release mode (which
	// the Dockerfile sets). Mirrors the signal internal/db uses to reject
	// localhost DSNs.
	Deployed bool
}

// Load reads configuration from env. Hard cutover: no AUTH_MODE, no
// GATEWAY_INTERNAL_SECRET — every inbound request must carry a verifiable
// Bearer token with aud=iag.fleet.
func Load() (Config, error) {
	rawEnv := strings.TrimSpace(envOr("ENVIRONMENT", envOr("APP_ENV", "")))
	env := strings.ToLower(rawEnv)
	if env == "" {
		env = "development"
	}
	issuer := envOr("JWT_ISSUER", "http://localhost:3001")
	cfg := Config{
		EnvironmentExplicit:  rawEnv != "",
		Deployed:             deployedRuntime(),
		Addr:                 ListenAddr(),
		Environment:          env,
		DatabaseURL:          strings.TrimSpace(os.Getenv("DATABASE_URL")),
		TelemetryDatabaseURL: strings.TrimSpace(os.Getenv("TELEMETRY_DATABASE_URL")),
		JWTIssuer:            issuer,
		JWKSURL:              envOr("JWKS_URL", strings.TrimRight(issuer, "/")+"/.well-known/jwks.json"),
		Audience:             envOr("AUDIENCE", "iag.fleet"),
		GatewayAPIPrefix:     strings.TrimSpace(envOr("GATEWAY_API_PREFIX", "/api/v1/fleet")),
		CORSOrigin:           corsenv.Allowlist(corsenv.DefaultDevOrigins),
		PublicAPIURL:         strings.TrimRight(strings.TrimSpace(envOr("PUBLIC_API_URL", "")), "/"),
		AutoMigrate:          envOr("AUTO_MIGRATE", "true") != "false",
		EventBusEnabled:      strings.EqualFold(os.Getenv("EVENT_BUS_ENABLED"), "true"),
		ServiceClientID:      strings.TrimSpace(envOr("SERVICE_CLIENT_ID", "iag-fleet")),
		ServiceClientSecret:  strings.TrimSpace(os.Getenv("SERVICE_CLIENT_SECRET")),
		AuthTokenURL:         strings.TrimSpace(envOr("AUTH_TOKEN_URL", strings.TrimRight(issuer, "/")+"/oauth/token")),

		WarehouseBaseURL:           strings.TrimRight(strings.TrimSpace(envOr("WAREHOUSE_BASE_URL", "http://localhost:4005")), "/"),
		WarehouseAudience:          strings.TrimSpace(envOr("WAREHOUSE_AUDIENCE", "iag.warehouse")),
		WarehouseDelegationEnabled: strings.EqualFold(os.Getenv("WAREHOUSE_DELEGATION_ENABLED"), "true"),
		WarehouseIssueDepartment:   strings.TrimSpace(envOr("WAREHOUSE_ISSUE_DEPARTMENT", "fleet-maintenance")),
		WarehouseIssueFailOpen:     strings.EqualFold(os.Getenv("WAREHOUSE_ISSUE_FAIL_OPEN"), "true"),
		WarehouseStockDepartment:   strings.TrimSpace(os.Getenv("WAREHOUSE_STOCK_DEPARTMENT")),

		PartsFollowFinance:    strings.EqualFold(os.Getenv("PARTS_FOLLOW_FINANCE"), "true"),
		PartsCreatedInFinance: strings.EqualFold(os.Getenv("PARTS_CREATED_IN_FINANCE"), "true"),
		KafkaFinanceTopic:     strings.TrimSpace(envOr("KAFKA_FINANCE_TOPIC", "iag.finance")),
		FinanceBaseURL:           strings.TrimRight(strings.TrimSpace(os.Getenv("FINANCE_BASE_URL")), "/"),
		FinanceAudience:          strings.TrimSpace(envOr("FINANCE_AUDIENCE", "iag.finance")),
		FinanceUnitsRefresh:      time.Duration(secondsOr("FINANCE_UNITS_REFRESH_SEC", 900)) * time.Second,
		FinanceUnitsFollowEvents: !strings.EqualFold(os.Getenv("FINANCE_UNITS_FOLLOW_EVENTS"), "false"),

		ProcurementBaseURL:            strings.TrimRight(strings.TrimSpace(envOr("PROCUREMENT_BASE_URL", "http://localhost:4009")), "/"),
		ProcurementAudience:           strings.TrimSpace(envOr("PROCUREMENT_AUDIENCE", "iag.procurement")),
		ProcurementIntegrationEnabled: strings.EqualFold(os.Getenv("PROCUREMENT_INTEGRATION_ENABLED"), "true"),

		FuelAuthorizationGateEnabled: strings.EqualFold(os.Getenv("FUEL_AUTHORIZATION_GATE_ENABLED"), "true"),
		// Absent means fail-open; only an explicit "false" makes it fail-closed.
		FuelAuthorizationFailOpen: !strings.EqualFold(os.Getenv("FUEL_AUTHORIZATION_FAIL_OPEN"), "false"),
		FuelFulfilTolerancePct:    10,

		GateOrderingEnabled:  strings.EqualFold(os.Getenv("GATE_ORDERING_ENABLED"), "true"),
		ApprovalChainsFromDB: strings.EqualFold(os.Getenv("APPROVAL_CHAINS_FROM_DB"), "true"),
	}
	if brokers := strings.TrimSpace(os.Getenv("KAFKA_BROKERS")); brokers != "" {
		for _, b := range strings.Split(brokers, ",") {
			if t := strings.TrimSpace(b); t != "" {
				cfg.KafkaBrokers = append(cfg.KafkaBrokers, t)
			}
		}
	}
	if proxies := strings.TrimSpace(os.Getenv("TRUSTED_PROXIES")); proxies != "" {
		for _, p := range strings.Split(proxies, ",") {
			if t := strings.TrimSpace(p); t != "" {
				cfg.TrustedProxies = append(cfg.TrustedProxies, t)
			}
		}
	}
	if raw := strings.TrimSpace(os.Getenv("FUEL_FULFIL_TOLERANCE_PCT")); raw != "" {
		pct, err := strconv.ParseFloat(raw, 64)
		if err != nil || pct < 0 {
			return Config{}, fmt.Errorf("FUEL_FULFIL_TOLERANCE_PCT must be a non-negative number, got %q", raw)
		}
		cfg.FuelFulfilTolerancePct = pct
	}
	if raw := strings.TrimSpace(os.Getenv("FLEET_LARGE_ORDER_LIMIT")); raw != "" {
		limit, err := strconv.ParseFloat(raw, 64)
		if err != nil || limit < 0 {
			return Config{}, fmt.Errorf("FLEET_LARGE_ORDER_LIMIT must be a non-negative number, got %q", raw)
		}
		cfg.LargeOrderLimit = limit
	}
	if raw := strings.TrimSpace(os.Getenv("FUEL_AUTHORIZATION_SINCE")); raw != "" {
		since, err := parseCutover(raw)
		if err != nil {
			return Config{}, fmt.Errorf("FUEL_AUTHORIZATION_SINCE: %w", err)
		}
		cfg.FuelAuthorizationSince = since
	}
	if cfg.EventBusEnabled && len(cfg.KafkaBrokers) == 0 {
		cfg.KafkaBrokers = []string{"127.0.0.1:19092"}
	}

	if cfg.Audience == "" {
		return Config{}, fmt.Errorf("AUDIENCE is required (e.g. iag.fleet)")
	}
	if cfg.JWKSURL == "" {
		return Config{}, fmt.Errorf("JWKS_URL is required")
	}
	return cfg, cfg.Validate()
}

func (c Config) Validate() error {
	if c.DatabaseURL == "" {
		return fmt.Errorf("DATABASE_URL is required")
	}
	if c.WarehouseDelegationEnabled {
		if c.WarehouseBaseURL == "" {
			return fmt.Errorf("WAREHOUSE_BASE_URL is required when WAREHOUSE_DELEGATION_ENABLED=true")
		}
		if c.ServiceClientSecret == "" {
			return fmt.Errorf("SERVICE_CLIENT_SECRET is required when WAREHOUSE_DELEGATION_ENABLED=true (needed for service-to-service auth to iag-warehouse)")
		}
	}
	if c.ProcurementIntegrationEnabled {
		if c.ProcurementBaseURL == "" {
			return fmt.Errorf("PROCUREMENT_BASE_URL is required when PROCUREMENT_INTEGRATION_ENABLED=true")
		}
		if c.ServiceClientSecret == "" {
			return fmt.Errorf("SERVICE_CLIENT_SECRET is required when PROCUREMENT_INTEGRATION_ENABLED=true (needed for service-to-service auth to iag-procurement)")
		}
	}
	if c.IsProduction() {
		if c.HasWildcardCORS() {
			return fmt.Errorf("set ALLOWED_ORIGINS in production (not *)")
		}
		if c.ServiceClientSecret == "" {
			return fmt.Errorf("SERVICE_CLIENT_SECRET is required in production")
		}
		if len(c.ServiceClientSecret) < 16 {
			return fmt.Errorf("SERVICE_CLIENT_SECRET must be at least 16 characters in production")
		}
		if c.AutoMigrate {
			return fmt.Errorf("AUTO_MIGRATE must be false in production (run migrations out of band)")
		}
	}
	return nil
}

// IsProduction gates BOOT-TIME validation (see Validate). It stays strictly
// opt-in via ENVIRONMENT so that a misread signal can never refuse to start a
// running deployment. Runtime safeguards use HardenedRuntime instead.
func (c Config) IsProduction() bool {
	return c.Environment == "production" || c.Environment == "prod"
}

// HardenedRuntime reports whether production safeguards apply: fail-closed
// RBAC, and the demo-only endpoints (reset_data, simulate_vehicles) refusing to
// run.
//
// It deliberately does NOT reuse IsProduction. That rule required
// ENVIRONMENT=production, which docs/RAILWAY.md never told anyone to set — so a
// hosted instance defaulted to "development" and ran fail-OPEN, where
// auth.HasPerm grants a permissionless token every permission there is,
// reset_data included. An unset ENVIRONMENT on a deployed instance now hardens
// instead; only an explicit dev-like value opts out.
//
// Unlike the Validate checks this can't prevent boot — the worst case is a
// token that previously got god-mode by accident now getting 403.
//
// The rule itself now lives in shared/platform-go/runtimeenv so there is one
// copy of it across the platform. This service keeps its signals on Config,
// captured at Load, rather than re-reading the process here — which is why it
// calls the pure HardenedFrom rather than Hardened.
func (c Config) HardenedRuntime() bool {
	return runtimeenv.HardenedFrom(c.Environment, c.EnvironmentExplicit, c.Deployed)
}

// StrictRBAC denies access when JWT permissions are empty (fail-closed).
func (c Config) StrictRBAC() bool {
	return c.HardenedRuntime()
}

// deployedRuntime distinguishes a hosted instance from a laptop. Same signal as
// internal/db's localhost-DSN check; GIN_MODE=release is set by the Dockerfile,
// so anything built from it counts.
func deployedRuntime() bool { return runtimeenv.Deployed() }

func (c Config) HasWildcardCORS() bool {
	for _, o := range strings.Split(c.CORSOrigin, ",") {
		if strings.TrimSpace(o) == "*" {
			return true
		}
	}
	return c.CORSOrigin == "*"
}

func (c Config) TelemetrySplit() bool {
	return c.TelemetryDatabaseURL != "" && c.TelemetryDatabaseURL != c.DatabaseURL
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// parseCutover accepts an RFC 3339 timestamp or a plain date (midnight UTC).
func parseCutover(raw string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("want an RFC 3339 time or YYYY-MM-DD, got %q", raw)
}

// secondsOr reads a positive whole number of seconds from the environment.
func secondsOr(key string, fallback int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(key))); err == nil && n > 0 {
		return n
	}
	return fallback
}
