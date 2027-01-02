package handlers

import (
	"os"
	"strings"
	"time"

	"github.com/alvor-technologies/iag-platform-go/settings"

	"github.com/iag/fleet-tool/backend/internal/config"
	"github.com/iag/fleet-tool/backend/internal/events"
	"github.com/iag/fleet-tool/backend/internal/fuel"
	jmpplan "github.com/iag/fleet-tool/backend/internal/jmp"
	"github.com/iag/fleet-tool/backend/internal/platform"
)

// hiddenSettings are variables this service reads that IAG Admin does not
// list: secrets it must never show and platform plumbing (ports, databases,
// audiences, topics, consumer groups, caches, job timing, tuning) nobody
// should change from a settings page. settings_test.go fails when the code
// reads a variable that is in neither list.
var hiddenSettings = []string{
	"ENVIRONMENT", "APP_ENV", "PORT", "ADDR", "HTTP_PORT", "GIN_MODE", "RAILWAY_ENVIRONMENT", "RAILWAY_PROJECT_ID",
	"LOG_LEVEL", "LOG_FORMAT", "AUTO_MIGRATE", "TRUSTED_PROXIES", "REQUEST_TIMEOUT", "FLEET_MAX_SSE_STREAMS",
	"DATABASE_URL", "TELEMETRY_DATABASE_URL", "WAREHOUSE_DATABASE_URL", "TEST_DATABASE_URL", "REDIS_URL",
	"DB_MAX_CONNS", "DB_MIN_CONNS",
	"AUDIENCE", "JWT_ISSUER", "JWKS_URL", "SERVICE_CLIENT_ID", "SERVICE_CLIENT_SECRET", "AUTH_TOKEN_URL", "GATEWAY_API_PREFIX",
	"WAREHOUSE_AUDIENCE", "FINANCE_AUDIENCE", "PROCUREMENT_AUDIENCE", "PLATFORM_CHECK_DEPS",
	"KAFKA_FINANCE_TOPIC", "WAREHOUSE_CONSUMER_GROUP", "FINANCE_ITEMS_CONSUMER_GROUP",
	"WAREHOUSE_RECONCILE_SEC", "FLEET_RUN_JOBS_IN_PROCESS", "FLEET_SCHED_STALE_INTERVAL", "FLEET_SCHED_DAILY_INTERVAL",
	"NOTIFICATIONS_SCAN_SEC", "CACHE_TTL_DASHBOARD_SEC", "CACHE_TTL_ANALYTICS_SEC", "CACHE_TTL_REFERENCE_SEC",
	// Older names of CORS_ALLOWED_ORIGINS (declared below).
	"CORS_ALLOW_ORIGIN", "CORS_ORIGIN", "ALLOWED_ORIGINS", "CORS_ORIGINS",
}

// SettingsRegistry describes Fleet's settings for IAG Admin
// (GET /api/v1/admin/settings, through the gateway under /api/v1/fleet).
func SettingsRegistry(c config.Config) *settings.Registry {
	envTrimmed := func(key string) func() any {
		return func() any { return strings.TrimSpace(os.Getenv(key)) }
	}
	return settings.New("iag-fleet",
		// Approvals
		settings.Setting{
			Key: "APPROVAL_CHAINS_FROM_DB", Group: "Approvals", Kind: settings.Bool, Default: "false",
			Label:       "Use the approval chains set in IAG Admin",
			Description: "Approvals follow the chains admins edit in IAG Admin (who approves, in what order, above which amounts), each record keeping the chain version it started on. Off: the built-in rules apply. Turn on one service at a time after a rehearsal.",
			Critical:    true,
			Current:     func() any { return c.ApprovalChainsFromDB },
		},

		// Purchase orders
		settings.Setting{
			Key: "FLEET_LARGE_ORDER_LIMIT", Group: "Purchase orders", Kind: settings.Decimal, Default: "0",
			Label:       "Purchase orders at or above this total need a senior approver",
			Description: "Approving a purchase order of this total or more needs the large-order approval permission. 0 means no order is treated as large.",
			Current:     func() any { return c.LargeOrderLimit },
		},

		// Fuel: authorisation and spending
		settings.Setting{
			Key: "FUEL_AUTHORIZATION_GATE_ENABLED", Group: "Fuel", Kind: settings.Bool, Default: "false",
			Label:       "Fuel can be given out only after Procurement has authorised it",
			Description: "On: fulfilling a fuel request waits for Procurement's approval desks, so spending above the General Manager and CEO limits is signed. Off: Fleet's own approval is enough.",
			Critical:    true,
			ConnectsTo:  "procurement",
			Needs: []settings.Need{
				{Tool: "fleet", Key: "PROCUREMENT_INTEGRATION_ENABLED", Value: "true", Why: "the gate is inert unless Fleet reads back Procurement's requisition"},
				{Tool: "procurement", Key: "PROCUREMENT_FLEET_FUEL_BRIDGE_ENABLED", Value: "true", Why: "a request with no requisition in Procurement cannot be fulfilled while the gate is on"},
			},
			Current: func() any { return c.FuelAuthorizationGateEnabled },
		},
		settings.Setting{
			Key: "FUEL_AUTHORIZATION_FAIL_OPEN", Group: "Fuel", Kind: settings.Bool, Default: "true",
			Label:       "Give out fuel when Procurement cannot be reached",
			Description: "On: a Procurement outage does not stop vehicles taking fuel (it is logged). Off: fuel waits until Procurement answers.",
			Critical:    true,
			ConnectsTo:  "procurement",
			Current:     func() any { return c.FuelAuthorizationFailOpen },
		},
		settings.Setting{
			Key: "FUEL_AUTHORIZATION_SINCE", Group: "Fuel", Kind: settings.Text,
			Label:       "Requests approved before this date need no Procurement requisition",
			Description: "A date (YYYY-MM-DD) or time (RFC 3339). Unset: every request needs one while the gate is on.",
			Critical:    true,
			ConnectsTo:  "procurement",
			Current: func() any {
				if c.FuelAuthorizationSince.IsZero() {
					return ""
				}
				return c.FuelAuthorizationSince.Format(time.RFC3339)
			},
		},
		settings.Setting{
			Key: "FUEL_FULFIL_TOLERANCE_PCT", Group: "Fuel", Kind: settings.Decimal, Default: "10",
			Label:       "Fuel may exceed the approved amount by (percent)",
			Description: "Above this the pump figures need a further request.",
			Critical:    true,
			Current:     func() any { return c.FuelFulfilTolerancePct },
		},
		settings.Setting{
			Key: "PROCUREMENT_INTEGRATION_ENABLED", Group: "Fuel", Kind: settings.Bool, Default: "false",
			Label:       "Show Procurement's approval state on fuel requests",
			Description: "Read the requisition Procurement raises from an approved fuel request. Read-only; it changes nothing in Procurement.",
			ConnectsTo:  "procurement",
			Needs: []settings.Need{
				{Tool: "procurement", Key: "PROCUREMENT_FLEET_FUEL_BRIDGE_ENABLED", Value: "true", Why: "Procurement only creates the requisition when its fuel link is on"},
			},
			Current: func() any { return c.ProcurementIntegrationEnabled },
		},
		settings.Setting{
			Key: "FLEET_FUEL_CURRENCY", Group: "Fuel", Kind: settings.Text, Default: "UGX",
			Label:       "Currency of fuel costs",
			Description: "Sent with each fuel record to Finance.",
			ConnectsTo:  "finance",
			Current:     func() any { return envOr("FLEET_FUEL_CURRENCY", "UGX") },
		},
		settings.Setting{
			Key: "FLEET_BASE_DIESEL_UGX", Group: "Fuel", Kind: settings.Decimal, Default: "5100",
			Label:       "Reference diesel price per litre (UGX)",
			Description: "Used to flag unusual fuel prices and to budget trips.",
			Current:     func() any { return fuel.BaseDieselPriceUGX() },
		},

		// Fuel checks
		settings.Setting{
			Key: "FLEET_FUEL_TANK_OVERFLOW_RATIO", Group: "Fuel checks", Kind: settings.Decimal, Default: "1.05",
			Label:   "Flag a fill larger than the tank by this multiple",
			Current: func() any { return fuel.TankOverflowRatio() },
		},
		settings.Setting{
			Key: "FLEET_FUEL_TELEMETRY_LITRES_TOLERANCE", Group: "Fuel checks", Kind: settings.Decimal, Default: "0.2",
			Label:       "Flag litres that differ from the tracker's reading by this share",
			Description: "A fraction: 0.2 is 20 percent.",
			Current:     func() any { return fuel.TelemetryLitresTolerance() },
		},
		settings.Setting{
			Key: "FLEET_FUEL_EFFICIENCY_LOW_RATIO", Group: "Fuel checks", Kind: settings.Decimal, Default: "0.7",
			Label:   "Flag poor efficiency below this share of the vehicle's average",
			Current: func() any { return fuel.EfficiencyLowRatio() },
		},
		settings.Setting{
			Key: "FLEET_FUEL_EFFICIENCY_HIGH_RATIO", Group: "Fuel checks", Kind: settings.Decimal, Default: "1.4",
			Label:   "Flag unlikely efficiency above this multiple of the vehicle's average",
			Current: func() any { return fuel.EfficiencyHighRatio() },
		},
		settings.Setting{
			Key: "FLEET_FUEL_EFFICIENCY_MIN_SAMPLES", Group: "Fuel checks", Kind: settings.Int, Default: "3",
			Label:   "Fills needed before efficiency is checked",
			Current: func() any { return fuel.EfficiencyMinSamples() },
		},
		settings.Setting{
			Key: "FLEET_FUEL_EFFICIENCY_MAX_SAMPLES", Group: "Fuel checks", Kind: settings.Int, Default: "6",
			Label:   "Recent fills used for the average",
			Current: func() any { return fuel.EfficiencyMaxSamples() },
		},

		// Trips
		settings.Setting{
			Key: "FLEET_JMP_FUEL_VARIANCE_RATIO", Group: "Trips", Kind: settings.Decimal, Default: "1.25",
			Label:   "Flag a trip as over budget when fuel used is this multiple of the estimate",
			Current: func() any { return fuel.JmpFuelVarianceRatio() },
		},
		settings.Setting{
			Key: "FLEET_JMP_L_PER_100KM", Group: "Trips", Kind: settings.Decimal, Default: "32",
			Label:       "Fuel per 100 km assumed when a vehicle has none of its own",
			Description: "Litres per 100 km.",
			Current:     func() any { return jmpplan.LPer100KmDefault() },
		},
		settings.Setting{
			Key: "GATE_ORDERING_ENABLED", Group: "Trips", Kind: settings.Bool, Default: "false",
			Label:       "Dispatch and trip steps must happen in order",
			Description: "On: a step taken out of order (for example deploying before approval) is refused unless the person may override, which is logged. Off: the steps are independent.",
			Current:     func() any { return c.GateOrderingEnabled },
		},

		// Spare parts and Warehouse
		settings.Setting{
			Key: "WAREHOUSE_DELEGATION_ENABLED", Group: "Spare parts", Kind: settings.Bool, Default: "false",
			Label:       "Warehouse holds spare-parts stock",
			Description: "On: completing a work order issues the parts from Warehouse instead of reducing Fleet's own count.",
			Critical:    true,
			ConnectsTo:  "warehouse",
			Current:     func() any { return c.WarehouseDelegationEnabled },
		},
		settings.Setting{
			Key: "WAREHOUSE_ISSUE_FAIL_OPEN", Group: "Spare parts", Kind: settings.Bool, Default: "false",
			Label:       "Finish a work order even if Warehouse cannot issue the parts",
			Description: "On: the work order completes and the issue is not posted. Off: it waits for Warehouse.",
			Critical:    true,
			ConnectsTo:  "warehouse",
			Current:     func() any { return c.WarehouseIssueFailOpen },
		},
		settings.Setting{
			Key: "WAREHOUSE_ISSUE_DEPARTMENT", Group: "Spare parts", Kind: settings.Text, Default: "fleet-maintenance",
			Label:      "Department parts are issued to",
			ConnectsTo: "warehouse",
			Current:    func() any { return c.WarehouseIssueDepartment },
		},
		settings.Setting{
			Key: "WAREHOUSE_STOCK_DEPARTMENT", Group: "Spare parts", Kind: settings.Text,
			Label:       "Department whose stock parts are drawn from",
			Description: "Fleet's department name in HR. Unset: Warehouse uses each item's own department.",
			ConnectsTo:  "warehouse",
			Current:     func() any { return c.WarehouseStockDepartment },
		},
		settings.Setting{
			Key: "PARTS_FOLLOW_FINANCE", Group: "Spare parts", Kind: settings.Bool, Default: "false",
			Label:       "Parts follow Finance's stock items",
			Description: "Link each part to its Finance item and keep its name, code and status in step.",
			ConnectsTo:  "finance",
			Current:     func() any { return c.PartsFollowFinance },
		},
		settings.Setting{
			Key: "PARTS_CREATED_IN_FINANCE", Group: "Spare parts", Kind: settings.Bool, Default: "false",
			Label:       "New parts are created in Finance",
			Description: "On: a new part starts as a Finance item. Turn on once the list of unlinked parts is clear.",
			ConnectsTo:  "finance",
			Needs: []settings.Need{
				{Tool: "fleet", Key: "PARTS_FOLLOW_FINANCE", Value: "true", Why: "existing parts must be linked to Finance's items first"},
			},
			Current: func() any { return c.PartsCreatedInFinance },
		},
		settings.Setting{
			Key: "FINANCE_UNITS_FOLLOW_EVENTS", Group: "Units of measure", Kind: settings.Bool, Default: "true",
			Label:       "Apply Finance's unit changes as they happen",
			Description: "Between the timed reloads, follow units added or changed in Finance.",
			ConnectsTo:  "finance",
			Current:     func() any { return c.FinanceUnitsFollowEvents },
		},
		settings.Setting{
			Key: "FINANCE_UNITS_REFRESH_SEC", Group: "Units of measure", Kind: settings.Duration, Default: "900 seconds",
			Label:      "Re-read Finance's units every (seconds)",
			ConnectsTo: "finance",
			Current:    func() any { return c.FinanceUnitsRefresh },
		},

		// Alerts
		settings.Setting{
			Key: "NOTIFY_DEFAULT_RECIPIENT", Group: "Alerts", Kind: settings.Text,
			Label:       "Send fleet alerts to",
			Description: "Used when an alert has no person to address. Unset: such alerts are dropped.",
			Current:     func() any { return events.DefaultNotifyRecipient() },
		},
		settings.Setting{
			Key: "FLEET_APP_URL", Group: "Alerts", Kind: settings.Text, Default: "https://iag-fleet.vercel.app",
			Label:       "Fleet web address",
			Description: "Where the links in request emails point.",
			Current:     func() any { return FleetAppURL() },
		},
		settings.Setting{
			Key: "PROCUREMENT_APP_URL", Group: "Alerts", Kind: settings.Text, Default: "https://iag-procurement-inspireafrcagroup.vercel.app",
			Label:       "Procurement web address",
			Description: "Where the link in Procurement's fuel request email points.",
			Current:     func() any { return ProcurementAppURL() },
		},
		settings.Setting{
			Key: "EVENT_BUS_ENABLED", Group: "Integrations", Kind: settings.Bool, Default: "false",
			Label:       "Publish and follow events",
			Description: "Off: Fleet neither announces its records nor follows other tools' events.",
			Current:     func() any { return c.EventBusEnabled },
		},

		// Connections
		settings.Setting{Key: "WAREHOUSE_BASE_URL", Group: "Connections", Kind: settings.Address, ConnectsTo: "warehouse",
			Label: "Warehouse address", Current: func() any { return c.WarehouseBaseURL }},
		settings.Setting{Key: "PROCUREMENT_BASE_URL", Group: "Connections", Kind: settings.Address, ConnectsTo: "procurement",
			Label: "Procurement address", Current: func() any { return c.ProcurementBaseURL }},
		settings.Setting{Key: "FINANCE_BASE_URL", Group: "Connections", Kind: settings.Address, ConnectsTo: "finance",
			Label: "Finance address", Description: "Units are read from here. Unset: built-in units only.",
			Current: func() any { return c.FinanceBaseURL }},
		settings.Setting{Key: "AUTHENTICATION_URL", Group: "Connections", Kind: settings.Address, ConnectsTo: "platform",
			Label: "Sign-in service address", Current: func() any { return platform.LoadServices().AuthenticationURL }},
		settings.Setting{Key: "NOTIFICATIONS_URL", Group: "Connections", Kind: settings.Address, ConnectsTo: "platform",
			Label: "Notifications address", Current: func() any { return platform.LoadServices().NotificationsURL }},
		settings.Setting{Key: "ACCOUNTS_URL", Group: "Connections", Kind: settings.Address, ConnectsTo: "platform",
			Label: "Accounts address", Current: func() any { return platform.LoadServices().AccountsURL }},
		settings.Setting{Key: "ROUTING_OSRM_URL", Group: "Connections", Kind: settings.Address,
			Label: "Route planning service", Description: "Used to plan routes.",
			Current: envTrimmed("ROUTING_OSRM_URL")},
		settings.Setting{Key: "KAFKA_BROKERS", Group: "Connections", Kind: settings.Address,
			Label: "Event bus", Current: func() any { return c.KafkaBrokers }},
		settings.Setting{Key: "PUBLIC_API_URL", Group: "Connections", Kind: settings.Address,
			Label: "This service's public address", Current: func() any { return c.PublicAPIURL }},
		settings.Setting{Key: "CORS_ALLOWED_ORIGINS", Group: "Connections", Kind: settings.List,
			Label: "Web apps allowed to call Fleet", Description: "Older names of this variable are also read.",
			Current: func() any { return c.CORSOrigin }},

		// Tracker connections
		settings.Setting{Key: "TELEMETRY_INGEST_URL", Group: "Tracker connections", Kind: settings.Address,
			Label: "Public address trackers send positions to", Description: "Shown in the set-up guide for tracker installers. Unset: the guide says it is not configured.",
			Current: func() any { return strings.TrimRight(os.Getenv("TELEMETRY_INGEST_URL"), "/") }},
		settings.Setting{Key: "SINOTRACK_PUBLIC_ADDR", Group: "Tracker connections", Kind: settings.Address,
			Label: "Public address for SinoTrack trackers", Current: envTrimmed("SINOTRACK_PUBLIC_ADDR")},
		settings.Setting{Key: "SEEWORLD_GT06_PUBLIC_ADDR", Group: "Tracker connections", Kind: settings.Address,
			Label: "Public address for SEEWORLD GT06 trackers", Current: envTrimmed("SEEWORLD_GT06_PUBLIC_ADDR")},
		settings.Setting{Key: "SEEWORLD_JT808_PUBLIC_ADDR", Group: "Tracker connections", Kind: settings.Address,
			Label: "Public address for SEEWORLD JT808 trackers", Current: envTrimmed("SEEWORLD_JT808_PUBLIC_ADDR")},
		settings.Setting{Key: "TELTONIKA_PUBLIC_ADDR", Group: "Tracker connections", Kind: settings.Address,
			Label: "Public address for Teltonika trackers", Current: envTrimmed("TELTONIKA_PUBLIC_ADDR")},
	)
}
