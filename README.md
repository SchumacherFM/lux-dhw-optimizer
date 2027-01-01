# lux-dhw-optimizer

Moves domestic hot water (DHW) heating of a Luxtronik 2.1 heat pump to

1. the **cheapest 4 h window** of the dynamic grid tariff from evcc (`/api/tariff/grid`), and
2. periods of **solar surplus** (grid export ≥ 1500 W for ≥ 30 min, battery SOC ≥ 20 %).

Outside those periods DHW is switched off, but never while a DHW run is in progress.
The DHW *temperature* stays under the control of evcc / the heat pump.

No dependencies beyond the Go standard library.

## How DHW is switched

The Luxtronik smart home interface (SHI, Modbus TCP, port 502, firmware ≥ **3.92.0**) has no
register for the DHW operating mode (Automatic/Party/Holidays/Off, that is parameter P0004 on the old
port 8889 protocol). It does have holding register **10051 `lock_hot_water`**:

| value | meaning |
|---|---|
| 0 | normal operation: the DHW mode set on the controller (Automatic) applies |
| 1 | DHW locked (off) |

SHI holdings are **volatile**: a controller restart resets the lock to 0. This is intentional. If
this program dies (SIGKILL, host crash), the worst case is "DHW locked until the controller restarts
or the program is back". It can never leave the persistent P0004 setting at "Off" by accident. The program
reads the lock back on every poll and writes it again if the controller dropped it.

Enable the Smart Home Interface (ModbusTCP) in the controller's service settings (parameter 1161).

Registers read (input registers, FC 0x04): 10002 operation mode, 10004 DHW status (0 off, 1 no demand, 2 requested, 3 active),
10120 DHW temperature, 10121 DHW target, 10400–10402 firmware version.

## Control logic (every `POLL_INTERVAL`)

DHW is **unlocked** if any of these is true, otherwise locked:

| reason | condition |
|---|---|
| `cheap-window` | now is inside the planned cheapest window |
| `solar-surplus` | `grid.power ≤ -SURPLUS_MIN_POWER` and SOC ≥ `SURPLUS_MIN_SOC` continuously for `SURPLUS_MIN_DURATION`. Ends `SURPLUS_OFF_DELAY` after the condition stops being met. No battery configured → SOC check skipped |
| `dhw-in-progress` | DHW is currently unlocked and a charge is running or pending: DHW status 3 "active" or 2 "requested", or operation mode 1 "hot water". "Requested" covers interruptions such as defrost, an EVU block, the compressor minimum off-time, or heating being served first. DHW is only switched off once the controller reports 1 "no demand" or 0 "off" |
| `dhw-below-min-temp` | tank < `DHW_MIN_TEMP`. Stays on until tank ≥ min + `DHW_MIN_TEMP_HYSTERESIS` and the run finished |
| `failsafe-evcc-unavailable` | tariff or state could not be fetched for `EVCC_FAILSAFE_AFTER` |

**Window planning.** Candidate windows start on tariff slot boundaries. The window with the lowest
time-weighted average price wins. Until a window starts it is re-planned on every tariff refresh
(next-day prices usually appear in the afternoon). Once started it is fixed. The next window starts
at least `MIN_WINDOW_GAP` after the previous one ended, which gives about one charge per day.
Prices within `PRICE_TIE_EPSILON` count as equal. Among equal windows, the one centred closest to
`PREFERRED_HOUR` wins (warmest time of day → best COP). With a flat tariff this gives 12:00–16:00.

**Shutdown.** On SIGTERM/SIGINT (e.g. `podman stop`) the lock is reset to 0 (automatic), with
retries for up to 7 s.

## Configuration

| variable | default | |
|---|---|---|
| `LUX_HOST` | – (required) | heat pump IP/hostname |
| `LUX_PORT` | `502` | Modbus TCP port |
| `LUX_UNIT_ID` | `1` | Modbus unit id |
| `LUX_TIMEOUT` | `5s` | per Modbus request |
| `EVCC_URL` | `http://evcc:7070` | e.g. `https://evcc.example.org` |
| `EVCC_INSECURE_TLS` | `false` | skip TLS verification (self-signed certs) |
| `EVCC_TIMEOUT` | `10s` | |
| `POLL_INTERVAL` | `30s` | |
| `TARIFF_REFRESH` | `15m` | |
| `WINDOW_DURATION` | `4h` | |
| `PLAN_HORIZON` | `24h` | how far ahead a window may be planned; tariff slots beyond it are dropped |
| `MIN_WINDOW_GAP` | `8h` | minimum time between two windows |
| `PREFERRED_HOUR` | `14` | tie-break, local time (`TZ`) |
| `PRICE_TIE_EPSILON` | `0.002` | currency/kWh |
| `SURPLUS_MIN_POWER` | `1500` | W of grid export |
| `SURPLUS_MIN_DURATION` | `30m` | |
| `SURPLUS_OFF_DELAY` | `5m` | ignore short clouds |
| `SURPLUS_MIN_SOC` | `20` | % |
| `DHW_MIN_TEMP` | `35` | °C, `0` disables |
| `DHW_MIN_TEMP_HYSTERESIS` | `5` | K |
| `EVCC_FAILSAFE_AFTER` | `15m` | `0` disables |
| `STATUS_ADDR` | `:8080` | `/status` (JSON) and `/healthz`; empty disables |
| `DRY_RUN` | `true` | read everything, write nothing, only log DHW mode changes. Set `false` to control the heat pump |
| `DEBUG` | `true` | |
| `TZ` | `Europe/Zurich` (image) | |

## Dry run

Dry run is the **default**. Set `DRY_RUN=false` to let the program write to the heat pump.

In dry run (`DRY_RUN=true` or the `--dry-run` flag) it reads evcc and the heat pump as usual but never writes
`lock_hot_water`. The program tracks the simulated DHW mode instead, starting from the heat
pump's real state, and logs each change once:

```
level=INFO msg="dry run: would set DHW mode" mode="off (locked)" lock_hot_water=1 reasons=""
level=INFO msg="dry run: would set DHW mode" mode=automatic lock_hot_water=0 reasons=cheap-window
level=INFO msg="dry run: would set DHW mode on shutdown" mode=automatic lock_hot_water=0
```

In `/status`, `heatPump.locked` shows the simulated state and `realLocked` the heat pump's
actual one.

## Build & run with Podman

```sh
podman build --format docker -t lux-dhw-optimizer -f Containerfile .

# multi-arch (the build stage cross-compiles, no QEMU needed):
podman build --format docker --platform linux/amd64,linux/arm64 \
  --manifest lux-dhw-optimizer -f Containerfile .

# first try without writing anything (dry run is the default):
podman run --rm --network evcc -e LUX_HOST=192.168.1.50 lux-dhw-optimizer

# real operation:
podman run -d --name lux-dhw-optimizer --network evcc --restart=always --stop-timeout=30 \
  -e LUX_HOST=192.168.1.50 -e DRY_RUN=false -p 127.0.0.1:8080:8080 lux-dhw-optimizer
curl -s localhost:8080/status
```

`--network evcc` must be the Podman network your evcc container is in, so that
`http://evcc:7070` resolves. For systemd, see the Quadlet unit `lux-dhw-optimizer.container`.

## Development

```sh
go test -race ./...
```

Tests cover the planner, the decision logic, and Modbus/evcc round-trips against in-process fakes.
