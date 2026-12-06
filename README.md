# LP-100A Server

WebSocket bridge for the Telepost LP-100A RF Power Meter. One server owns the
serial port; many clients (browsers, logging PCs, phones) get live telemetry
and can issue control actions, with every client kept in sync.

See [PROPOSAL.md](PROPOSAL.md) for the design and [CLAUDE.md](CLAUDE.md) for
the LP-100A serial protocol reference.

## Quick start (development, on a Mac)

```sh
go mod tidy            # first run only — fetches deps and writes go.sum
go test ./...
go run . -config deploy/config.example.toml
# open http://localhost:8088/
```

Without a meter attached the server will retry the serial port forever (with
backoff) and clients will see only heartbeat frames — that's expected.

The reference web client is embedded in the binary — no separate frontend
build step.

## Building for Raspberry Pi

From a dev machine with Go installed (Mac, Linux, or WSL):

```sh
# Pi 3/4/5 with 64-bit Raspberry Pi OS (recommended):
./deploy/build-pi.sh
# -> dist/lp100a-server-linux-arm64

# Pi Zero/1, or 32-bit OS:
ARCH=arm ./deploy/build-pi.sh
# -> dist/lp100a-server-linux-armv7
```

Cross-compilation needs no C toolchain — the serial library is pure Go.

## CI / releases

Two GitHub Actions workflows ship with the repo:

- [`.github/workflows/ci.yml`](.github/workflows/ci.yml) runs on every push
  and pull request to `main`: `go vet`, `go test -race`, `go build`. Required
  before merging a branch.
- [`.github/workflows/release.yml`](.github/workflows/release.yml) cuts a
  release **for every PR merged into `main`**:
  1. Bump the patch of the highest `vX.Y.Z` tag (`v0.2.0` → `v0.2.1`),
  2. `go vet` + `go test -race`, then cross-compile binaries for
     `linux/{amd64,arm64,armv7}`, `darwin/{amd64,arm64}`, and `windows/amd64`,
  3. Tag the merge commit and publish a GitHub Release with the binaries + a
     `SHA256SUMS` file and notes generated from the merged PRs.

  Direct pushes to `main` and docs-only PRs (`*.md`, `docs/**`, `LICENSE`)
  don't release. For a minor / major bump, or a release on demand, use the
  **Actions** tab: *Release* → *Run workflow*, with a version like `v0.3.0`
  (blank = the next patch). Watchers of the repo get a GitHub notification
  when a release is published.

## Deploying on the Raspberry Pi

1. Copy the project to the Pi (or just the binary plus `deploy/`):
   ```sh
   scp -r dist/lp100a-server-linux-arm64 deploy pi@raspberrypi.local:~/lp100a/
   ```
2. SSH in and install:
   ```sh
   ssh pi@raspberrypi.local
   cd ~/lp100a
   sudo ./deploy/install.sh ./lp100a-server-linux-arm64
   ```
3. Confirm:
   ```sh
   systemctl status lp100a-server
   journalctl -u lp100a-server -f
   curl http://raspberrypi.local:8088/healthz
   ```

The installer:
- creates a system user `lp100a` and adds it to `dialout` for serial access,
- installs the binary to `/usr/local/bin/lp100a-server`,
- writes `/etc/lp100a-server/config.toml` (preserving any existing config),
- installs the systemd unit and starts it,
- installs a udev rule that creates `/dev/ttyUSB_LPM` for the meter.

### Verifying the udev rule

The default rule assumes an FTDI FT232 USB-serial chip (VID:PID `0403:6001`).
If your meter uses a different adapter, find its IDs and edit the rule:

```sh
lsusb                                         # find the meter's bus/device
udevadm info -a -n /dev/ttyUSB0 | head -40    # read its idVendor/idProduct
sudo nano /etc/udev/rules.d/99-lp100a.rules
sudo udevadm control --reload-rules && sudo udevadm trigger
ls -l /dev/ttyUSB_LPM
```

If `/dev/ttyUSB_LPM` is missing, set `port = "/dev/ttyUSB0"` (or whatever the
device is) in `/etc/lp100a-server/config.toml` and restart the service.

## Redeploying after a code change

After the first install, push subsequent changes from your dev machine with
[`deploy/redeploy.sh`](deploy/redeploy.sh):

```sh
./deploy/redeploy.sh pi@raspberrypi.local           # rebuild, scp, restart
./deploy/redeploy.sh pi@host --service              # also push systemd unit
./deploy/redeploy.sh pi@host --keep-config          # binary only (skip toml/udev)
./deploy/redeploy.sh pi@host --restart-only         # skip build; just bounce the service
ARCH=arm ./deploy/redeploy.sh pi@host               # 32-bit ARMv7 target
```

By default redeploy refreshes both the application binary **and** the
`config.toml` / udev rule from the templates in `deploy/`. The user's
`serial.port` value is detected and re-applied to the new config so a
custom device path (e.g. `/dev/serial/by-id/usb-FTDI_…`) survives the
update. The previous `config.toml` and udev rule are saved alongside
themselves with `.bak.YYYYMMDD-HHMMSS` suffixes before they're replaced,
so you can always diff or roll back.

Pass `--keep-config` if you've heavily customized `config.toml` (e.g.
edited `enabled_views` or `listen`) and want to keep it untouched —
only the binary will be updated.

## Configuration

`/etc/lp100a-server/config.toml`. Defaults are sensible; the fields you might
change:

| Field                       | Default              | Notes                                            |
|-----------------------------|----------------------|--------------------------------------------------|
| `serial.port`               | `auto`               | `auto`, `/dev/ttyUSB_LPM`, `COM3`, etc.          |
| `serial.poll_interval_ms`   | `100`                | 50–250 ms range; matches LP-100-VCP              |
| `server.listen`             | `0.0.0.0:8088`       | Bind to a LAN IP for safety                      |
| `server.allow_control`      | `true`               | Set `false` for a read-only port                 |
| `server.max_clients`        | `32`                 |                                                  |
| `tcp.enabled`               | `false`              | Raw-TCP meter emulation — see [below](#raw-tcp-other-applications) |
| `tcp.listen`                | `0.0.0.0:4001`       |                                                  |
| `tcp.max_clients`           | `8`                  |                                                  |
| `ui.enabled_views`          | `["normal","vector"]`| Web Mode-button cycle: `normal` (power + SWR) and `vector` (|Z|, phase, R, X). These are the LP-100A's two always-on display modes; the dBm/RL, Direct Input (FS), and Peak-to-Avg views were removed because the meter's serial protocol doesn't always carry usable values for them. |

After editing: `sudo systemctl restart lp100a-server`.

### Logging

The server defaults to **error**-level logging so the systemd journal stays
quiet. Two ways to turn it up:

- **At start time:** pass `-v` (sets debug). The deployed unit edits this via
  `systemctl edit lp100a-server` → `ExecStart=/usr/local/bin/lp100a-server -v
  -config /etc/lp100a-server/config.toml`.
- **At runtime, no restart:** open the web client, click **SETUP**, and pick a
  level (ERROR / WARN / INFO / DEBUG). Or hit the API directly:
  ```sh
  curl -s http://host:8088/api/log-level
  curl -s -XPOST http://host:8088/api/log-level -d '{"level":"debug"}'
  ```
  The change is in-memory; a restart resets to whatever `-v` produces.

### Serial port recovery

The server reopens the meter's port by itself:

- **After an error** (adapter unplugged, a read or write fails) it retries
  after 1 s, doubling up to 30 s. The delay starts over once the meter has
  answered again.
- **After 2 s of silence** (20 missed polls) it closes the port and opens it
  again at once. This recovers a USB read that stalled under transmit RF
  (kernel `usb_serial_generic_read_bulk_callback - urb stopped: -32`). In
  that state the port stays open and the polls still go out, but no reply
  arrives and no error is reported. A switched-off meter is silent too, so
  while the silence lasts the limit doubles up to 60 s. The port stays open
  in between, so a meter switched back on is read at the next poll.

A silence is logged once, at **error** level so the default journal shows it:
`no reply from the meter; reopening the serial port …`. The recovery is
logged at info: `meter replying again`.

## Raw TCP: other applications

Some applications (watt-meter panels, loggers) expect to talk to an LP-100A
directly. With `[tcp] enabled = true` the server also listens on
`tcp.listen` and speaks the meter's own serial protocol there, so those
applications can share the meter with the web UI instead of fighting over
its COM port:

- `P` is answered at once with the meter's latest frame, byte for byte as the
  meter sent it.
- `A`, `M` and `F` go through the same command queue as the web UI's buttons
  (subject to `server.allow_control`), so every client sees the change.
- Every other byte is dropped. Clients never reach the serial port itself.
- If the meter stops answering (unplugged, powered off), polls go unanswered
  after about 3 seconds, as they would from the meter, so the application
  reports it offline rather than showing a frozen reading.

Pointing an application at it:

- **The application has a TCP / network option:** give it `host:4001`.
- **It only knows COM ports (Windows):** install a virtual serial port driver
  that maps a COM port to a TCP *client* connection (for example com0com with
  hub4com, or HW Virtual Serial Port), set it to `host:4001` in plain/raw TCP
  mode with RFC 2217 / telnet negotiation off, and pick that COM port in the
  application. The baud rate setting doesn't matter.
- **macOS:** use a virtual serial port pair plus a TCP bridge; see
  [macOS: virtual port pair + SDC COM-Spider](#macos-virtual-port-pair--sdc-com-spider).
- **Linux:** `socat pty,link=$HOME/lp100a,raw,echo=0 tcp:raspberrypi.local:4001`
  and point the application at `~/lp100a`. (On macOS, most applications
  don't list a socat pty among their serial ports.)

Check it from any machine:

```sh
printf P | nc -w 1 raspberrypi.local 4001
# ;0000.00,048.5,080.4,3,N8LP  ,2,1,00.8,1.00
```

The reply is one frame exactly as the meter sent it: 43 bytes, with no line
ending.

### macOS: virtual port pair + SDC COM-Spider

Tested with SDR Workbench polling the meter at about 10 Hz. It takes two
tools, because neither does the whole job alone:

- **[Virtual Serial Port Controller](https://apps.apple.com/us/app/virtual-serial-port-controller/id6742438113)**
  (Mac App Store; the app is named VSPClient) creates linked pairs of virtual
  ports that applications see as ordinary serial ports (`/dev/cu.vspN`). Its
  own TCP feature only *listens* for TCP clients, so it can't connect to this
  server, which listens too.
- **COM-Spider**, a module of [SDC](https://www.lw-sdc.com) (Software Defined
  Connectors, by UT4LW), connects one end of the pair to the server as a TCP
  client.

```
application ─► /dev/cu.vsp4 ══ virtual pair ══ /dev/cu.vsp3 ◄─ SDC COM-Spider ─TCP─► Pi :4001
```

1. **VSPClient:** create two ports and link them (here `vsp3` ↔ `vsp4`),
   115200 8N1.
2. **SDC → COM Spider:** add two ports with **[+]** and set them up as below,
   then press **Start**:

   |                 | Port A    | Port B                       |
   |-----------------|-----------|------------------------------|
   | Port list       | `cu.vsp3` | **TCP-C**                    |
   | Host / Port     | —         | the Pi's address, `4001`     |
   | Send Data to    | ☑ Port B  | ☑ Port A                     |
   | Send DTR/RTS to | ☐         | ☐                            |
   | as Server       | off       | off                          |
   | Filter          | empty     | empty                        |

3. **Application:** pick `/dev/cu.vsp4` as the LP-100A port, 115200 8N1.

Things that trip this up:

- **The port type comes from the port list.** Port B must say **TCP-C**.
  Filling in Host and Port while the list says *N/A* leaves the port with
  nothing to connect: its icon stays red and the server sees no client.
- **«as Server» is not a TCP server.** It makes a port send replies only to
  the port that asked, instead of to every port under *Send Data to*. With
  one application it changes nothing; leave it off.
- **Leave DTR/RTS unticked.** SDC carries DTR/RTS changes over its TCP links;
  the meter's protocol doesn't use them.
- **Check the link** on the Pi: `ss -tn '( sport = :4001 )'` should list the
  Mac's address. If it doesn't, the problem is on the SDC side.

## Security

**There is no authentication.** Anyone with network access to the listen
address can read telemetry and issue control commands. This is intentional for
LAN-only deployment. For remote access use a VPN (Tailscale, WireGuard) and
keep the listen address bound to the VPN interface or `127.0.0.1`.

**The raw TCP port** (when enabled) has no authentication either and does
not go through a reverse proxy. Bind `tcp.listen` to a LAN or VPN address;
`server.allow_control = false` makes it read-only too.

**Browser origin check.** `/ws` refuses a WebSocket upgrade whose `Origin`
header names a different host:port than the request, so a web page on
another site can't use a browser on your LAN to drive the meter. The
embedded web client (same origin), native apps and Node-RED (no `Origin`)
are unaffected.

**Adding a login and TLS.** Set `listen = "127.0.0.1:8088"` and put a
reverse proxy (e.g. Caddy with `basicauth` + `tls`) on the LAN address. The
proxy must pass the original `Host` header through, which Caddy does by
default, or the origin check will refuse the browser client. Step by step,
with a tested Caddyfile, certificate requirements for Mac clients and
troubleshooting: [docs/REVERSE-PROXY.md](docs/REVERSE-PROXY.md).

## HTTP / WebSocket surface

| Path             | Purpose                                                                   |
|------------------|---------------------------------------------------------------------------|
| `/`              | Embedded reference web client                                             |
| `/ws`            | WebSocket — telemetry stream + control verbs (see [PROPOSAL.md §4](PROPOSAL.md)) |
| `/healthz`       | `ok\n` — for systemd / monitoring probes                                  |
| `/api/config`    | `{views, allow_control}` — UI bootstrap                                   |
| `/api/log-level` | GET / POST the running slog level (`error`/`warn`/`info`/`debug`)         |

Smoke test from the command line:

```sh
# requires websocat: brew install websocat / cargo install websocat
websocat ws://raspberrypi.local:8088/ws
# {"type":"telemetry","seq":1,"ts":"...","data":{"power_w":0,"swr":1.00,...}}
echo '{"type":"command","id":"1","action":"mode_step"}' | websocat ws://raspberrypi.local:8088/ws
```

## Layout

```
.
├── main.go                       # entry point: wires config -> serial -> hub -> http
├── internal/
│   ├── config/                   # TOML loader with defaults + validation
│   ├── meter/                    # serial port owner, parser, snapshot model
│   ├── hub/                      # WebSocket hub: fan-out, fan-in, heartbeats
│   ├── rawtcp/                   # optional raw-TCP LP-100A protocol emulation
│   └── web/static/index.html     # reference web client (embedded via go:embed)
├── deploy/
│   ├── config.example.toml
│   ├── lp100a-server.service     # systemd unit
│   ├── 99-lp100a.rules           # udev rule for /dev/ttyUSB_LPM
│   ├── build-pi.sh               # cross-compile from dev box
│   ├── install.sh                # first-time install on the Pi
│   └── redeploy.sh               # subsequent updates (build + scp + restart)
└── .support/                     # vendor + 3rd-party references (read-only)
```

## Operations cheatsheet

```sh
# Tail logs
journalctl -u lp100a-server -f

# Restart after config change
sudo systemctl restart lp100a-server

# Stop / disable
sudo systemctl disable --now lp100a-server

# Health check
curl -sf http://localhost:8088/healthz && echo OK

# Run in the foreground for debugging (as the lp100a user)
sudo -u lp100a /usr/local/bin/lp100a-server -config /etc/lp100a-server/config.toml -v

# Bump log verbosity on a running instance without a restart
curl -s -XPOST http://localhost:8088/api/log-level -d '{"level":"debug"}'
```

## Web client

The embedded page mirrors the LP-100A LCD for the **Normal** and **Vector**
display modes. Power is shown with the meter's own unit suffix — `w`
(Average), `W` (Peak Hold), `T` (Tune) — so the web view tracks whichever
Peak-mode the device is in. The mode cycle on the page is driven client-side;
if it ever drifts from the LCD (e.g. after a meter power-cycle), open
**SETUP** and click the Peak-mode the meter is actually showing to re-align.

Opening multiple tabs / devices is the point of this server: any control
button pressed on one client is reflected on every other client within one
poll cycle.
