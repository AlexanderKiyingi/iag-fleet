# Units of measure

Finance owns the unit list. Fleet follows it; nothing about units is compiled in
except the built-in starter list used until Finance has answered.

## Where the units come from

| Source | How | Switch |
|---|---|---|
| Built-in starter list (`third_party/platform-go/uom/defaults.go`) | always | — |
| Finance `GET /v1/units?include_retired=true`, service token | at start and every `FINANCE_UNITS_REFRESH_SEC` (900) | `FINANCE_BASE_URL` (unset = off) |
| `finance.unit.created/updated/retired` events on `KAFKA_FINANCE_TOPIC` | applied as they arrive | on with `FINANCE_BASE_URL` unless `FINANCE_UNITS_FOLLOW_EVENTS=false`; needs `KAFKA_BROKERS` |

Also read: `FINANCE_AUDIENCE` (default `iag.finance`), `AUTH_TOKEN_URL`,
`SERVICE_CLIENT_ID`, `SERVICE_CLIENT_SECRET`. Without service credentials the
Finance load is skipped with a warning and the built-in list serves. Unit events
are applied by the same consumer as `PARTS_FOLLOW_FINANCE`; with parts off it
runs for units only and leaves stock item events alone.

## What a vehicle may use

- **Meter** (`vehicles.meter_unit`): any unit of the **length** family (odometer: km, mi) or the **time** family (hour meter: h).
- **Fuel** (`vehicles.fuel_unit`): any unit of the **volume** family (tank: L, gal) or the **energy** family (battery: kWh, MJ).

Checked in code against the live catalogue (migration 0080 dropped the CHECKs).
A retired unit stays on vehicles that have it but cannot be newly chosen. A
vehicle with readings cannot move between families (its stored numbers would
change meaning).

## What is stored

Whatever unit a vehicle shows, stored figures use the family's base unit:

| Family | Stored in | Columns |
|---|---|---|
| length | km | `vehicles.odo`, fuel/service/inspection `odo`, trip odometers |
| time | h | the same columns, on an hour-meter vehicle |
| volume | L | `litres`, `requested_litres`, `fuel_level` figures |
| energy | kWh | `litres` / `requested_litres` on an electric vehicle |

The same column holds either family; the vehicle's own unit says which. PM
`interval_km`, `next_due_km`, `last_service_odo` and `vehicles.next_service_km`
are in the vehicle's meter base (km or h). PM due rows carry
`unit` (`km` | `h`); `dueInKm` is in that unit. The "due within N km" window is
scaled to hours for hour meters (`store.PMHoursPerKmThreshold` = 0.1: 500 km
becomes 50 h).

Entry: `odoUnit` / `unit` on a record name the unit the figure was typed in; it
is converted within the family of that record's vehicle (60 min on an hour
meter is 1 h; 10 mi on an odometer is 16.1 km). A unit of another family than
the vehicle's is a 400.

## Keeping families apart

Fleet totals only add what shares a unit: total odometer (km vehicles only),
cost per km (vehicles with an odometer), L/100 km (odometer + tank vehicles),
`energyEfficiency` kWh/100 km (odometer + battery vehicles, a separate list),
driver L/100 km (trips on odometer + tank vehicles), vehicle-use km pricing
(0 km for hour meters), fuel anomaly efficiency checks (off for hour meters and
EVs), JMP litre estimates (not for EVs).

## API

- `GET /api/units` — meter and fuel choices from the live catalogue, each with
  `code, name, symbol, family, decimals, base, toBase`, plus `bases`.
- `GET|PUT /api/users/me/display-units` — `distance` (length unit), `fuel`
  (volume unit), `energy` (energy unit), `economy` (`km_per_L|L_per_100km|mpg`),
  `energyEconomy` (`kWh_per_100km|km_per_kWh`), and `choices` for the pickers.
