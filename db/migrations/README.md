# Fleet SQL migrations

Migrations are **immutable** once applied (`schema_migrations` stores a sha256 checksum).

## Telemetry table history

| Version | Purpose |
|---------|---------|
| `0001_initial` | Creates legacy `telemetry_pings` (unchanged for checksum compatibility) |
| `0010_telemetry_timeseries` | Creates `telemetry_timeseries`, hypertable, migrates from `telemetry_pings`, drops legacy table |
| `0011_telemetry_timeseries_no_id` | Drops synthetic `id` column (Timescale-friendly) |
| `0012_timescale_existing_volume` | `CREATE EXTENSION timescaledb` + hypertable on upgraded Postgres volumes |

Fresh `go run ./cmd/seed --reset` still runs `0001` then `0010+`; the legacy table exists only briefly during migrate. Do **not** edit `0001_initial.sql` on deployed environments — add a new numbered file instead.

## Applying pending migrations

Production sets `ENVIRONMENT=production`, and `config.Validate` then refuses to
start the API unless `AUTO_MIGRATE=false` — several replicas racing to migrate
on boot is how a schema ends up half-applied. So in production the API never
migrates; `cmd/migrate` does, out of band.

```bash
DATABASE_URL=... go run ./cmd/migrate -dry-run   # report, change nothing
DATABASE_URL=... go run ./cmd/migrate            # apply
DATABASE_URL=... go run ./cmd/migrate -verify    # is this build safe to deploy?
```

`-verify` compares every column the models read against the live schema and
exits non-zero listing what is missing. It is the check for the other half of
the ordering problem: `-dry-run` tells you the database is behind the
migrations, `-verify` tells you the database is behind the **binary**, which is
what takes a table down. Run it between migrating and deploying, and again if a
deploy misbehaves.

It covers the nineteen generic `Collection` tables — the relational side, in
the `iag_fleet` schema. Tables are resolved with `to_regclass`, which follows
the same `search_path` (`iag_fleet, public`) the queries use, so a table living
in `public` is found rather than reported missing. The telemetry time-series
tables are owned by Fleet_IoT, read through their own pool and hand-written
SQL, and are **not** covered.

**Deploy order is: migrate, then start the API.** Running it when there is
nothing to do is a no-op, and running it twice applies nothing — versions are
recorded with a checksum.

Each file applies inside its own transaction, so a failure rolls back whole and
the schema is never left half-applied. What a failure does cost is the boot: if
`AUTO_MIGRATE` is left at its default of `true`, the API calls `os.Exit(1)` with
"auto-migrate failed; refusing to serve". Dry-run first.

### Pending as of 2026-08-28

| Version | Purpose | Shape |
|---------|---------|-------|
| `0040_vehicles_last_seen_default` | `vehicles.last_seen` had no default, so API vehicle creation was impossible | metadata only |
| `0044_form_fields_with_no_home` | Columns for fields the fleet forms already collect and the service had nowhere to put | 16 additive columns, 2 indexes |
| `0045_jmp_notes` | `jmps.notes` — missed by 0044; the journey-plan form has always had the field | 1 additive column |
| `0046_vehicles_driver_id_uuid` | `vehicles.driver_id` — missed by 0043; 20 of 42 vehicles point at a driver that cannot be found | type change + FK + index |

> **`0045` has no model field behind it yet, deliberately.** `JMP.Notes` was
> deployed with the migration still pending and every `jmps` read 500'd with
> `column "notes" does not exist` until it was backed out. Apply `0045` first,
> then add the field back — that is the order this file has been asking for
> all along, and shipping both at once into an auto-deploying branch is how
> it gets broken.

`0040`, `0044` and `0045` are additive and guarded with `IF NOT EXISTS`, so they apply to a populated
database without touching a row. `0044`'s DATE columns are deliberately nullable:
the generic CRUD resource inserts every column and an empty string cast to date
writes NULL, so a NOT NULL date with no value to supply would make creation
impossible — the same failure `0040` fixes for `vehicles.last_seen`.

`0046` is not additive — it retypes a populated column — but it is exact rather
than a guess: `fleet_id_to_uuid` was deterministic, and `drivers.id` was
converted from the very strings `vehicles.driver_id` still holds. All 20 links
were checked against production before it was written; every one maps onto a
driver and the names line up. A value that is already a uuid passes through
untouched, so it is safe on a database where some rows were written after 0043.

Unlike `0045`, `0046`'s model change ships with it. `dbcast:"uuid"` on
`Vehicle.DriverID` casts `driver_id::text` on read, which is valid whether the
column is still TEXT or already UUID, so the binary is safe either side of the
migration. `0045` was different: it added a column that does not exist until it
runs, and there is no cast that makes a missing column readable.

**Until `0044` is applied the columns do not exist.** The service omits them from
its JSON, the app reads them empty, and the app's own contract suite
(`npm run iag:contract` in the iag-fleet frontend) fails vehicle, driver and trip
with `[needs fleet migration 0044]`. That red IS the check: it goes green when
the migration has run, and it is how to confirm the deploy took.

Deploying the API before the migration is what broke production once already —
`7873109` reverted the vehicle-lifecycle and driver-authorisation work
("vehicles was 502 in production") because the model gained columns the database
did not have. **Migrate first, then start the API.** That revert is also why
`/api/vehicle-categories`, `/api/permit-classes` and `/api/permit-authorisations`
still 404: the handlers, router entries and migrations were removed together and
the frontend adapters for them were not. The code is recoverable from `7873109^`
when the deploy order can be guaranteed.

Numbers `0041`–`0043` were taken by other in-flight work after the revert freed
them, which is why this file jumps to `0044`.

`0077` changes `parts.stock` and `parts.reorder_point` from INTEGER to
NUMERIC(18,3). Every existing whole number converts exactly, the guard skips the
change when it already ran, and the API still returns JSON numbers (a whole
quantity reads `12`, not `"12.000"`). It also adds `parts.uom`, the vehicle
`meter_unit` / `fuel_unit` and the tracker `fuel_level_unit`; all default to the
behaviour before the migration. Migrate first, then start the API (the new model
fields read the new columns).

`0078` adds `part_base_unit_changes`, the ledger that makes Finance's
`finance.stock_item.base_unit_changed` apply once per `change_id`. Additive.

`0080` drops the CHECK constraints on `vehicles.meter_unit` / `fuel_unit` and on
`user_display_units.distance` / `fuel` / `economy` (found by definition, not by
name) and adds `user_display_units.energy` / `energy_economy`. A vehicle's meter
is now any length or time unit and its fuel any volume or energy unit of
Finance's catalogue, validated by the API. Catalogue-only: no rewrite, constraint
drops wait at most 3 s for their lock and retry.
