package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/alvor-technologies/iag-platform-go/authclient"
	platformotel "github.com/alvor-technologies/iag-platform-go/otel"
	platformserviceauth "github.com/alvor-technologies/iag-platform-go/serviceauth"
	"github.com/alvor-technologies/iag-platform-go/uom"
	"github.com/iag/fleet-iot/iot"
	"github.com/iag/fleet-tool/backend/db"
	"github.com/iag/fleet-tool/backend/internal/approvals"
	"github.com/iag/fleet-tool/backend/internal/cache"
	"github.com/iag/fleet-tool/backend/internal/config"
	"github.com/iag/fleet-tool/backend/internal/consumer"
	pgdb "github.com/iag/fleet-tool/backend/internal/db"
	"github.com/iag/fleet-tool/backend/internal/events"
	"github.com/iag/fleet-tool/backend/internal/handlers"
	"github.com/iag/fleet-tool/backend/internal/jobs"
	fleetmw "github.com/iag/fleet-tool/backend/internal/middleware"
	"github.com/iag/fleet-tool/backend/internal/migrate"
	"github.com/iag/fleet-tool/backend/internal/notifications"
	"github.com/iag/fleet-tool/backend/internal/outbox"
	"github.com/iag/fleet-tool/backend/internal/platform"
	"github.com/iag/fleet-tool/backend/internal/platformregister"
	"github.com/iag/fleet-tool/backend/internal/procurementclient"
	"github.com/iag/fleet-tool/backend/internal/router"
	"github.com/iag/fleet-tool/backend/internal/store"
	"github.com/iag/fleet-tool/backend/internal/warehouseclient"
)

func main() {
	configureLogger()

	cfg, err := config.Load()
	if err != nil {
		slog.Error("config", "err", err)
		os.Exit(1)
	}

	appCtx, cancelApp := context.WithCancel(context.Background())
	defer cancelApp()

	// OpenTelemetry tracing → otel-collector:4317 (non-blocking dial). Degrade
	// to a no-op tracer on error rather than failing boot; tracing is
	// observability, not correctness.
	if tp, oerr := platformotel.Init(appCtx, platformotel.Config{
		ServiceName: "iag-fleet",
		Environment: cfg.Environment,
	}); oerr != nil {
		slog.Warn("otel disabled", "err", oerr)
	} else {
		defer func() {
			shutCtx, c := context.WithTimeout(context.Background(), 5*time.Second)
			defer c()
			_ = tp.Shutdown(shutCtx)
		}()
	}

	connectCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	operationalPool, err := pgdb.Connect(connectCtx, cfg.DatabaseURL)
	cancel()
	if err != nil {
		slog.Error("connect operational Postgres", "err", err)
		os.Exit(1)
	}
	defer operationalPool.Close()

	var telemetryPool *pgxpool.Pool
	if cfg.TelemetrySplit() {
		connectCtx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
		telemetryPool, err = pgdb.Connect(connectCtx, cfg.TelemetryDatabaseURL)
		cancel()
		if err != nil {
			slog.Error("connect telemetry Postgres", "err", err)
			os.Exit(1)
		}
		defer telemetryPool.Close()
		slog.Info("dual-database mode", "telemetry", "enabled")
	}

	if cfg.AutoMigrate {
		if err := autoMigrate(context.Background(), operationalPool); err != nil {
			slog.Error("auto-migrate failed; refusing to serve", "err", err)
			os.Exit(1)
		}
	} else {
		slog.Info("auto-migrate disabled — assuming schema is current")
	}

	repo := store.NewRepository(operationalPool)
	repo.AttachTelemetry(telemetryPool)
	reportSchemaDrift(context.Background(), operationalPool, repo)
	reportTelemetryLocation(context.Background(), operationalPool, telemetryPool)
	iotStore := iot.NewSplitStore(operationalPool, telemetryPool)
	// Keep the in-process geofence set current for ping evaluation on this
	// service. Gateways run the same loop; CRUD also refreshes immediately.
	{
		geoCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		if err := iotStore.RefreshGeofencePOIs(geoCtx); err != nil {
			slog.Warn("initial geofence POI load failed; using built-in until refresh succeeds", "err", err)
		}
		cancel()
		go iotStore.StartGeofenceRefresh(appCtx)
	}
	verifier := authclient.NewVerifier(authclient.Options{
		JWKSURL:  cfg.JWKSURL,
		Issuer:   cfg.JWTIssuer,
		Audience: cfg.Audience,
	})
	// Tolerate transient JWKS failure on boot (auth gateway cold start,
	// network blip, etc.) instead of os.Exit(1) + Railway restart loop.
	// bootstrapJWKS retries with exponential backoff; if the budget is
	// exhausted, the server still starts so /health stays green for
	// Railway, the verifier returns "no verification key" until the
	// background loop succeeds (fails closed), and the background loop
	// retries every few seconds until it does.
	bootstrapJWKS(verifier)
	go jwksRefreshLoop(appCtx, verifier)
	platformAuth := fleetmw.NewPlatformAuth(fleetmw.PlatformAuthOptions{
		Verifier: verifier,
	})

	appCache := cache.Cache(cache.NoOp{})
	if redisURL := strings.TrimSpace(os.Getenv("REDIS_URL")); redisURL != "" {
		rdb, err := cache.NewRedis(redisURL)
		if err != nil {
			slog.Warn("REDIS_URL set but Redis unavailable; continuing without cache", "err", err)
		} else {
			appCache = rdb
			defer func() { _ = rdb.Close() }()
		}
	}
	iotHub := iot.NewHubFromEnv()
	if strings.TrimSpace(os.Getenv("REDIS_URL")) != "" {
		slog.Info("telemetry hub ready (Redis pub/sub when connected)")
	}

	notifBroker := notifications.NewBroker()
	// Cross-instance bell wake-ups. The producer's wake-up has to reach bell
	// streams held by every replica; without Redis it reaches only this one,
	// which is correct for a single replica and quietly incomplete for more.
	// Its own client (not the cache's) so a Redis that is down at boot is
	// picked up when it comes back instead of disabling the relay for good.
	if redisURL := strings.TrimSpace(os.Getenv("REDIS_URL")); redisURL == "" {
		slog.Info("REDIS_URL unset; bell wake-ups stay per-instance (run a single replica)")
	} else if opt, err := redis.ParseURL(redisURL); err != nil {
		slog.Warn("invalid REDIS_URL; bell wake-ups stay per-instance", "err", err)
	} else {
		notifBroker.EnableRedis(appCtx, redis.NewClient(opt))
		slog.Info("cross-instance bell wake-ups enabled (redis)")
	}

	eventBus := events.New(events.Config{
		Brokers: cfg.KafkaBrokers,
		Enabled: cfg.EventBusEnabled,
	})
	defer func() { _ = eventBus.Close() }()
	if eventBus.Enabled() {
		outboxStore := outbox.NewStore(operationalPool)
		eventBus.SetOutbox(outboxStore)
		outboxPublisher := outbox.NewPublisher(outboxStore, outboxDispatcher{bus: eventBus})
		go outboxPublisher.Run(appCtx)
		slog.Info("event bus enabled", "brokers", cfg.KafkaBrokers, "outbox", true)
	}

	platformSvc := platform.LoadServices()
	if cfg.PublicAPIURL != "" {
		platformSvc.PublicAPIURL = cfg.PublicAPIURL
	}

	// Warehouse ("stores") stock delegation: build the outbound client only
	// when enabled. Config.Validate has already ensured the credentials are
	// present, so New won't panic.
	var warehouseClient *warehouseclient.Client
	if cfg.WarehouseDelegationEnabled {
		warehouseClient = warehouseclient.New(warehouseclient.Options{
			BaseURL:      cfg.WarehouseBaseURL,
			Audience:     cfg.WarehouseAudience,
			TokenURL:     cfg.AuthTokenURL,
			ClientID:     cfg.ServiceClientID,
			ClientSecret: cfg.ServiceClientSecret,
		})
		slog.Info("warehouse stock delegation enabled", "warehouse", cfg.WarehouseBaseURL, "audience", cfg.WarehouseAudience)

		// Inbound projection sync: keep parts.stock in step with warehouse
		// movements. Only meaningful under delegation, so gate it here.
		if len(cfg.KafkaBrokers) > 0 {
			whConsumer := consumer.New(consumer.Config{
				Brokers: cfg.KafkaBrokers,
				GroupID: strings.TrimSpace(os.Getenv("WAREHOUSE_CONSUMER_GROUP")),
			}, operationalPool, warehouseClient)
			go whConsumer.Run(appCtx)
		} else {
			slog.Warn("warehouse delegation enabled but KAFKA_BROKERS unset — stock projection will not auto-sync")
		}

		// Periodic full reconcile: drift-correcting backstop for the event
		// consumer (missed/out-of-order events self-heal). WAREHOUSE_RECONCILE_SEC=0
		// disables it (e.g. when running the reconcile out-of-band via fleet-jobs).
		if sec := strings.TrimSpace(os.Getenv("WAREHOUSE_RECONCILE_SEC")); sec != "0" {
			interval := durationFromEnvSec("WAREHOUSE_RECONCILE_SEC", 900)
			go runWarehouseReconcileLoop(appCtx, operationalPool, warehouseClient, interval)
			slog.Info("warehouse stock reconcile loop started", "interval", interval)
		}
	}

	// Finance owns the unit catalogue: load its units (hour meters, kWh, a new
	// mass unit) at start and on a timer, and apply finance.unit.* events.
	// Without service credentials it is skipped with a warning rather than
	// stopping the boot (the token client refuses to be built without them).
	if cfg.FinanceBaseURL != "" && (cfg.AuthTokenURL == "" || cfg.ServiceClientID == "" || cfg.ServiceClientSecret == "") {
		slog.Warn("FINANCE_BASE_URL set but AUTH_TOKEN_URL / SERVICE_CLIENT_ID / SERVICE_CLIENT_SECRET are not — units stay on the built-in list")
		cfg.FinanceBaseURL = ""
	}
	if cfg.FinanceBaseURL != "" {
		finTokens := platformserviceauth.NewClient(platformserviceauth.Options{
			TokenURL:     cfg.AuthTokenURL,
			ClientID:     cfg.ServiceClientID,
			ClientSecret: cfg.ServiceClientSecret,
			Audience:     cfg.FinanceAudience,
			HTTPClient:   &http.Client{Timeout: 10 * time.Second},
		})
		go uom.RunRefresher(appCtx, cfg.FinanceUnitsRefresh, func(ctx context.Context) ([]uom.Unit, map[string]string, error) {
			return uom.FetchFinanceUnits(ctx, nil, cfg.FinanceBaseURL, func(ctx context.Context) (string, error) {
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, cfg.FinanceBaseURL, nil)
				if err := finTokens.AuthorizeRequest(ctx, req); err != nil {
					return "", err
				}
				return strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "), nil
			})
		}, slog.Default())
		slog.Info("units follow finance", "finance", cfg.FinanceBaseURL, "refresh", cfg.FinanceUnitsRefresh, "events", cfg.FinanceUnitsFollowEvents)
	}

	// Finance owns stock items: keep parts linked to them and their names and
	// SKUs in step; the same consumer applies unit events. Independent of
	// warehouse delegation.
	if followUnitEvents := cfg.FinanceBaseURL != "" && cfg.FinanceUnitsFollowEvents; cfg.PartsFollowFinance || followUnitEvents {
		if len(cfg.KafkaBrokers) > 0 {
			fc := consumer.NewFinanceItems(consumer.Config{
				Brokers: cfg.KafkaBrokers,
				GroupID: strings.TrimSpace(os.Getenv("FINANCE_ITEMS_CONSUMER_GROUP")),
				Topic:   cfg.KafkaFinanceTopic,
			}, repo)
			fc.Units = followUnitEvents
			fc.SkipParts = !cfg.PartsFollowFinance
			go fc.Run(appCtx)
		} else {
			slog.Warn("PARTS_FOLLOW_FINANCE / unit events set but KAFKA_BROKERS unset — parts and units will not follow finance events")
		}
	}

	// Procurement integration: build the outbound client only when enabled.
	// Config.Validate has already ensured the credentials are present.
	var procurementClient *procurementclient.Client
	if cfg.ProcurementIntegrationEnabled {
		procurementClient = procurementclient.New(procurementclient.Options{
			BaseURL:      cfg.ProcurementBaseURL,
			Audience:     cfg.ProcurementAudience,
			TokenURL:     cfg.AuthTokenURL,
			ClientID:     cfg.ServiceClientID,
			ClientSecret: cfg.ServiceClientSecret,
		})
		slog.Info("procurement integration enabled", "procurement", cfg.ProcurementBaseURL, "audience", cfg.ProcurementAudience)
	}

	go platformregister.PermissionsLoop(context.Background(), cfg)

	// The maintenance jobs, optionally in this process.
	//
	// They are meant to run as a separate long-lived worker (fleet-jobs
	// --schedule). That worker was never deployed: telemetry_daily held zero
	// rows, so no rollups existed, no retention ran and no partitions were
	// pre-created, while raw pings accumulated. Standing up a worker is a
	// deployment change; this is the same code path with nothing to provision.
	//
	// Off unless FLEET_RUN_JOBS_IN_PROCESS is set, so a deployment that already
	// runs the worker cannot end up running the jobs twice. Where it is on, an
	// advisory lock means exactly one replica runs them.
	if os.Getenv("FLEET_RUN_JOBS_IN_PROCESS") == "1" || os.Getenv("FLEET_RUN_JOBS_IN_PROCESS") == "true" {
		jobs.StartInProcess(context.Background(), operationalPool, jobs.SchedulerDeps{
			IotStore: iotStore,
			EventBus: eventBus,
			FuelDB:   store.FuelDB{Operational: operationalPool, Telemetry: telemetryPool},
			Repo:     repo,
		})
	}

	var approvalGates *approvals.Gates
	if cfg.ApprovalChainsFromDB {
		// A chainstore that cannot start would leave the gates on rules nobody
		// is editing any more; refuse to start instead of guessing.
		seedCtx, seedCancel := context.WithTimeout(context.Background(), 30*time.Second)
		approvalGates, err = approvals.New(seedCtx, operationalPool)
		seedCancel()
		if err != nil {
			slog.Error("approval chains: cannot start", "err", err)
			os.Exit(1)
		}
		slog.Info("approval chains: stored chains on (APPROVAL_CHAINS_FROM_DB)")
	}

	r := router.New(repo, router.Options{
		Approvals:           approvalGates,
		Config:              cfg,
		AllowedOrigin:       cfg.CORSOrigin,
		PlatformAuth:        platformAuth,
		Platform:            platformSvc,
		IoTStore:            iotStore,
		IoTHub:              iotHub,
		RoutingOSRMURL:      strings.TrimSpace(os.Getenv("ROUTING_OSRM_URL")),
		Cache:               appCache,
		TTLDashboard:        durationFromEnvSec("CACHE_TTL_DASHBOARD_SEC", 30),
		TTLAnalytics:        durationFromEnvSec("CACHE_TTL_ANALYTICS_SEC", 45),
		TTLReference:        durationFromEnvSec("CACHE_TTL_REFERENCE_SEC", 600),
		NotificationsBroker: notifBroker,
		Events:              eventBus,
		Warehouse:           warehouseClient,
		Procurement:         procurementClient,
	})

	notifCtx, cancelNotif := context.WithCancel(context.Background())
	defer cancelNotif()
	notifInterval := durationFromEnvSec("NOTIFICATIONS_SCAN_SEC", 60)
	go (&notifications.Producer{
		Repo:   repo,
		Broker: notifBroker,
		Events: eventBus,
	}).Run(notifCtx, notifInterval)
	slog.Info("notifications producer started", "interval", notifInterval)

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           r,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	listenErr := make(chan error, 1)
	go func() {
		_, redisCache := appCache.(*cache.Redis)
		slog.Info("API listening",
			"addr", cfg.Addr,
			"audience", cfg.Audience,
			"corsOrigin", cfg.CORSOrigin,
			"cache", map[bool]string{true: "redis", false: "disabled"}[redisCache],
		)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			listenErr <- err
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	select {
	case sig := <-stop:
		slog.Info("shutdown signal received", "signal", sig.String())
	case err := <-listenErr:
		slog.Error("listener died", "err", err)
		os.Exit(1)
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelShutdown()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("graceful shutdown failed", "err", err)
	} else {
		slog.Info("graceful shutdown complete")
	}
	// After the server drains (no more requests to audit), before the
	// deferred pool.Close.
	if err := repo.CloseAudit(shutdownCtx); err != nil {
		slog.Warn("api audit flush incomplete", "err", err)
	}
	cancelApp()
}

type outboxDispatcher struct {
	bus *events.Bus
}

func (d outboxDispatcher) DispatchOutbox(ctx context.Context, row outbox.Row) error {
	if d.bus == nil {
		return nil
	}
	return d.bus.DispatchOutbox(ctx, row.EventType, row.EventKey, row.Payload)
}

func configureLogger() {
	var handler slog.Handler
	level := slog.LevelInfo
	if strings.EqualFold(os.Getenv("LOG_LEVEL"), "debug") {
		level = slog.LevelDebug
	}
	switch strings.ToLower(os.Getenv("LOG_FORMAT")) {
	case "json":
		handler = slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level})
	default:
		handler = slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})
	}
	slog.SetDefault(slog.New(handler))
}

func durationFromEnvSec(key string, defaultSec int) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return time.Duration(defaultSec) * time.Second
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return time.Duration(defaultSec) * time.Second
	}
	return time.Duration(n) * time.Second
}

// bootstrapJWKS performs an initial JWKS fetch with exponential backoff
// so a transient failure (auth gateway cold start, network blip,
// Client.Timeout while awaiting headers, etc.) does not crash the
// container. Total budget ~2 minutes. Returns when keys are loaded or
// the budget is exhausted; callers should kick off the background
// refresh loop afterwards either way.
func bootstrapJWKS(v *authclient.Verifier) {
	backoff := time.Second
	const (
		maxBackoff   = 15 * time.Second
		totalBudget  = 2 * time.Minute
		perAttemptTO = 10 * time.Second
	)
	deadline := time.Now().Add(totalBudget)
	for attempt := 1; ; attempt++ {
		attemptCtx, cancel := context.WithTimeout(context.Background(), perAttemptTO)
		err := v.Refresh(attemptCtx)
		cancel()
		if err == nil {
			slog.Info("jwks bootstrap ok", "attempt", attempt)
			return
		}
		if time.Now().After(deadline) {
			slog.Error("jwks bootstrap budget exhausted; continuing with empty key set", "attempts", attempt, "err", err)
			return
		}
		slog.Warn("jwks bootstrap failed; retrying", "attempt", attempt, "err", err, "backoff", backoff)
		time.Sleep(backoff)
		if backoff < maxBackoff {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

// runWarehouseReconcileLoop periodically refreshes the parts-stock projection
// from the authoritative warehouse on-hand. It runs one pass immediately, then
// on the interval, until ctx is cancelled.
func runWarehouseReconcileLoop(ctx context.Context, pool *pgxpool.Pool, wh jobs.WarehouseOnHand, interval time.Duration) {
	tick := func() {
		passCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		res, err := jobs.ReconcileWarehouseStock(passCtx, pool, wh)
		if err != nil {
			slog.Warn("warehouse stock reconcile pass failed", "err", err)
			return
		}
		slog.Info("warehouse stock reconcile pass", "checked", res.Checked, "updated", res.Updated, "errors", res.Errors)
	}
	tick()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tick()
		}
	}
}

// jwksRefreshLoop keeps the verifier's key set current. It runs at two speeds:
// the steady rotation interval once keys are loaded, and a much shorter one
// while the key set is empty. Empty is not a mild degradation — every
// authenticated request fails closed — so when boot exhausts its budget (auth
// service redeploying, JWKS 404) the recovery window must be seconds, not the
// five minutes it takes for the rotation tick to come round.
func jwksRefreshLoop(ctx context.Context, v *authclient.Verifier) {
	const (
		steadyInterval   = 5 * time.Minute
		degradedInterval = 15 * time.Second
	)
	for {
		wait := steadyInterval
		if !v.HasKeys() {
			wait = degradedInterval
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}

		hadKeys := v.HasKeys()
		refreshCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := v.Refresh(refreshCtx)
		cancel()
		switch {
		case err != nil && hadKeys:
			// Last good key set is still in memory; tokens keep verifying.
			slog.Warn("jwks refresh failed; serving with the previous key set", "err", err)
		case err != nil:
			slog.Error("jwks still unavailable; all authenticated requests are being rejected", "err", err)
		case !hadKeys:
			slog.Info("jwks recovered; token verification restored")
		}
	}
}

func autoMigrate(parent context.Context, pool *pgxpool.Pool) error {
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()

	applied, err := migrate.Up(ctx, pool, db.Migrations())
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if len(applied) == 0 {
		slog.Info("schema already up to date")
	} else {
		slog.Info("schema migrations applied", "count", len(applied), "versions", applied)
	}

	body, err := db.Seed()
	if err != nil {
		return fmt.Errorf("read embedded seed.sql: %w", err)
	}
	if len(strings.TrimSpace(string(body))) > 0 {
		if _, err := pool.Exec(ctx, string(body)); err != nil {
			return fmt.Errorf("exec seed.sql: %w", err)
		}
		slog.Info("seed.sql applied")
	}
	return nil
}

// unmappedColumnsAllowlist are database columns no model maps on purpose.
//
// Every other name VerifyUnmappedColumns returns is a migration whose model
// never followed — the jmps.notes shape, where the column exists, the table
// works, and the data in it is invisible to every caller.
var unmappedColumnsAllowlist = map[string]bool{}

// reportSchemaDrift compares the models against the live schema in both
// directions and says what it finds.
//
// Missing columns are fatal: the model selects them on every read, so the table
// answers `column "x" does not exist` as a 500 per request with nothing at boot
// to explain it. That has happened twice (see VerifySchema).
//
// Unmapped columns only warn. Nothing breaks at runtime — the column is simply
// unreadable and unwritable through the API — so refusing to serve over one
// would trade a quiet data gap for an outage.
// reportTelemetryLocation says, once at boot, which physical table each pool
// reaches for pings.
//
// This service holds two pools and they need not agree: migrations run on the
// operational pool, so that is where telemetry_timeseries gets CREATED, while
// pings are READ through the telemetry pool. A split between those two is
// invisible to every other check here — reportSchemaDrift looks for missing
// COLUMNS, and the columns are all present on the wrong relation.
//
// It cost a day to find that the gateway was writing to one table called
// telemetry_timeseries while this service read another. Both logged success
// throughout. Two lines at boot end that argument permanently.
//
// Logged, never fatal. Unlike the gateway — which can refuse to start because
// it has somewhere else to put the data, namely nowhere — this service is the
// reader. Refusing to serve the whole fleet API over a telemetry misconfig
// would turn a missing map layer into an outage.
func reportTelemetryLocation(parent context.Context, operational, telemetry *pgxpool.Pool) {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()

	pools := []struct {
		name string
		pool *pgxpool.Pool
	}{
		{"operational (migrations, hot state)", operational},
		{"telemetry (ping reads)", telemetry},
	}
	var locs []handlers.TelemetryLocation
	for _, p := range pools {
		if p.pool == nil {
			continue // single-pool deployment; the operational entry covers it
		}
		loc := handlers.DescribeTelemetryLocation(ctx, p.name, p.pool, iot.PingsTable)
		locs = append(locs, loc)
		slog.Info("telemetry table location",
			"pool", loc.Pool, "database", loc.Database, "search_path", loc.SearchPath,
			"resolves_to", loc.Resolved, "also_in", loc.AlsoIn, "approx_rows", loc.ApproxRows,
			"err", loc.Error)
	}

	// The comparison is the point. Two pools reaching different databases or
	// different schemas means pings written through one are unreadable through
	// the other, which is exactly the fault this exists to surface.
	if len(locs) == 2 && locs[0].Error == "" && locs[1].Error == "" {
		if locs[0].Database != locs[1].Database || locs[0].Resolved != locs[1].Resolved {
			slog.Error("telemetry pools disagree about where pings live — history written by the gateway may be unreadable here",
				"operational", locs[0].Database+"."+locs[0].Resolved,
				"telemetry", locs[1].Database+"."+locs[1].Resolved)
		}
	}
}

func reportSchemaDrift(parent context.Context, pool *pgxpool.Pool, repo *store.Repository) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()

	specs := repo.SchemaSpecs()

	missing, err := store.VerifySchema(ctx, pool, specs)
	if err != nil {
		slog.Warn("schema check failed; continuing", "err", err)
		return
	}
	if len(missing) > 0 {
		slog.Error("models select columns the database does not have; refusing to serve",
			"columns", missing,
			"hint", "a migration has not been applied, or a db tag is misspelled")
		os.Exit(1)
	}

	unmapped, err := store.VerifyUnmappedColumns(ctx, pool, specs)
	if err != nil {
		slog.Warn("unmapped-column check failed; continuing", "err", err)
		return
	}
	var drift []string
	for _, col := range unmapped {
		if !unmappedColumnsAllowlist[col] {
			drift = append(drift, col)
		}
	}
	if len(drift) > 0 {
		slog.Warn("database has columns no model reads or writes — that data is invisible to the API",
			"columns", drift,
			"hint", "add the field to the model, or list it in unmappedColumnsAllowlist with a reason")
		return
	}
	slog.Info("schema matches the models in both directions")
}
