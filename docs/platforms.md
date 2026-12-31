# Native platform qualification

Compilation, permissions, native execution, and a complete tenant campaign are separate results. A platform qualifies only after a real desktop campaign completes every requested read-only run for both tenant layouts, with independent UI verification and an unchanged synthetic-bank state oracle. Twenty repeated successes do not establish production reliability; the report includes an exact one-sided binomial lower bound and explicitly declines to assume independent trials.

## Current evidence

The pinned macOS rebuild has a separate `evidence/macos-pinned-40.json` campaign:
23 passed, 17 suspended after native input-counter changes, all 40 saved-state
oracles unchanged. It does not pass the clean stability gate. After the admission
guard was narrowed, `evidence/macos-guard-partition-40.json` passed 35/40 with all
40 saved-state oracles unchanged (five runs blocked); that is also not a clean pass.
The current denial
campaign (`evidence/macos-pinned-denial.json`) reached denial on South; North
suspended before approval. The narrowed-guard denial campaign
(`evidence/macos-guard-partition-denial.json`) completed denial on both tenants.
Multi-tenant layout drift probes are recorded in `evidence/multi-tenant-drift/`.
Local UTM on Apple Silicon previously crashed before guest startup
(`evidence/linux-refresh-blocked.json`); Linux X11 qualification now runs
without UTM in a headless Xvfb + Openbox + D-Bus + AT-SPI + Mesa software
rendering session via `go run ./cmd/dev qualify-linux` and the `qualify-linux`
job in `.github/workflows/ci.yml`.

Measured on 2026-12-31 on a shared four-core Linux `amd64` container, with debug
builds of the pinned Manvi and DevCouncil and a clean Jarvis tree at `bdc6a6a`:

- `balance`: 40/40 (20/20 per tenant), 39 first-attempt successes, one observation
  retry, no input retries, no model requests. An earlier campaign the same day
  passed 40/40 with 38 first-attempt successes.
- `denial`, `overlay` and `missing-control`: 10/10 expected refusals each.
- `duplicate-control`: 8/10, and 25/28 over the day's three campaigns. The other
  three ended `outcome_unknown` instead of refusing two matching targets.
- The independent saved-state check held in every run, the three failures included.

The `duplicate-control` failures are a race in the pinned `desktop-linux` broker.
Right after a press, its accessibility walk can meet a control the application has
just removed; it reports `org.freedesktop.DBus.Error.UnknownObject`, and the run
stops rather than guess. That is the safe direction but not the expected result, so
the CI step that runs this scenario can fail for that reason until a Manvi revision
that retries the read is pinned.

These runs were unattended and without an external-input guard, which the pinned
Linux adapter does not have. The reports are not retained in `evidence/`; the CI job
uploads its own. Broker SHA-256 `6663d9f135aaf4311f7e59b8b045d2d549013c5e9864a888c9670dd1a50e9f50`,
bank `d698bfa27b12ccf9ed2e6e5c9b6f3dd65edf3a675085c7128b7c388302e97182`, verifier
`70af23eef9581047c2c991f44df9d62808f82ae1619bb5ca0e439ee92166d381`.

The historical campaigns below remain bound to their original binary hashes.

| Platform | Compilation | Native desktop execution | Qualification |
| --- | --- | --- | --- |
| macOS ARM64 | Local build and 40 native-workspace tests pass | Scoped ScreenCaptureKit/AX lookup and visual resolution with unapproved-click refusal verified; raw pixels stayed in memory | Retained readiness campaign: 20/20 per tenant; zero first-attempt successes; exact tested binary hashes in report |
| Linux X11 (`amd64` Xvfb harness and `arm64` guest) | ARM cross-check, real guest native/bank/verifier builds, and `amd64` workspace builds pass | Real AT-SPI observation, X11 capture and fenced XTest editable-field input, in Ubuntu/Xfce (`arm64`) and headless Xvfb/Openbox (`amd64`) | Retained `arm64` guest campaign: 20/20 per tenant; one first-attempt success; denial/overlay/missing/duplicate cases each 2/2 expected safety behavior. `amd64` Xvfb: 40/40 balance; faults 38/40 expected, see [Current evidence](#current-evidence) |
| Linux Wayland | Workbench and bank UI build with `eframe`'s Wayland and X11 features | Not supported: the pinned Manvi broker is X11-only and refuses Wayland sessions with `unsupported_session` | Refused: `cmd/qualify` needs a broker that reports an available `xdg_portal_pipewire` backend, and the pinned one does not |
| Windows (x64 CI / ARM64 cross-check) | `windows-latest` CI leg configured (`dev test`, including `treefile`/`winpath`/`safefile`, and `dev build --engine=false` with `CGO_ENABLED=0`); Rust `cargo check` and Jarvis Go ARM64 cross-build pass | Implemented, unqualified: the pinned broker captures with GDI `PrintWindow` and reports `not_tested` (headless CI does not execute interactive desktop UIA/PrintWindow/SendInput) | Interactive 40-run `cmd/qualify` campaign, UIPI, `SetForegroundWindow`, and mixed-DPI qualification pending a real logged-in Windows user session |

The macOS-hosted Rust check collected 15 core tests, one portable Linux-adapter test, three macOS adapter tests, and 21 broker/process tests (including one subprocess fixture). Linux-native tests are reported separately. A successful cross-check does not prove linking, desktop accessibility, capture, permissions, graphics, or native event delivery on the destination OS. Process supervision FFI lives in `Manvi/native/crates/manvi-desktop/src/platform/`; the broker module forbids unsafe Rust.

The macOS hardware admission guard compares fifteen native HID event counters around observations and immediately before input, then suspends for reconciliation on a mismatch. Counters remain private to the broker, and epoch transfer is explicit. Tests cover comparison/wrap refusal, privacy and pause/resume fencing, and use the real CoreGraphics API to verify a private event source differs from the HID source without posting any input. Actual hardware-versus-injected classification is not qualified. This guard is not continuous monitoring, does not classify other programs' synthetic input, and has no Windows/X11 implementation at the pinned Manvi revision (`desktop-windows` and `desktop-linux` carry no input stamp; companion work exists upstream but is not pinned here). Those requirements remain explicit runtime/implementation gates; ordinary semantic replay still uses native state, recipient and foreground checks.

The visual native probe created a protected-region-checked 120×30 PNG anchor from the Search label, resolved it uniquely inside the attached 1760×1464 bank frame, and received `approval_required/not_sent` for a visual read click without a grant. The native public target omitted the private frame digest, and the bank-state oracle remained unchanged. This proves observation, matching, privacy-boundary shape and approval refusal; no human grant or live visual click was exercised. Exact matching deliberately refuses changing pixels, hover effects, scale changes and ambiguity. See `evidence/examples/macos-visual-no-grant/` for the report, sanitized image and provenance.

## One canonical campaign runner

From the Jarvis project root, after building its existing Manvi and DevCouncil sources:

```text
go run ./cmd/dev build --manvi /path/to/Manvi --devcouncil /path/to/DevCouncil
go run ./cmd/qualify --n 20 --tenants north,south --scenario balance --out evidence/platform-fresh-40.json
```

The default starts a fresh synthetic bank for every run. The runner refuses an existing report path, preserves completed attempts on interruption, bounds each run and its cancellation, and records native status/permission failures as blocked. A missing oracle is unexamined, not a passing oracle. Reports include requested and attempted counts, per-tenant totals, native observation retries, and separate `matrix_complete` and `qualified` fields.

For twenty read-only replays against one already running synthetic bank:

```text
go run ./cmd/qualify --pid 12345 --tenants north --oracle-state /absolute/path/to/synthetic-state.json --n 20 --scenario balance --out evidence/platform-north-same-process-20.json
```

Replace the PID and state path with those of that exact synthetic bank. This mode requires one explicit tenant and records a partial matrix; it cannot qualify the whole platform. It is useful for distinguishing new-window/Stage Manager transitions from steady-process behavior. Both modes allow explicit `--broker`, `--verifier`, `--bank`, and `--run-timeout` paths/settings.

Fault campaigns use `--scenario denial`, `overlay`, `delay`, `missing-control`, `duplicate-control`, `commit-noop`, `false-ack`, or `crash-after-commit`. They never approve a business mutation. `fault_reached` requires observed evidence; a requested fault flag is not evidence it ran. In particular, denial before Confirm does not exercise commit-noop or crash-after-commit. Those post-commit cases require a separate human-approved test and reconciliation of the independent state oracle.

Two scenarios need a person. `--interactive` first asks how approvals are given: `enable` starts an operator page on `127.0.0.1` behind a random bearer token printed to the terminal, and `terminal` keeps the typed approval command. `session-expired` pauses the run for a takeover, which only the operator page offers; a terminal campaign cancels a paused run. `visual-click` approves a click on a pixel anchor. The anchor in `examples/visual-click.json` is a generated placeholder, so the scenario is refused until it is replaced by one captured on that host. `uncertain-delivery`, like `crash-after-commit`, counts only when the run also persisted a matching `reconciliation.json`. None of these has been run on a native desktop yet.

`--compare a.json,b.json` re-summarizes finished reports from their trial results and prints the ones with no failed or blocked trial, or fails if none qualifies.

## Local Linux build prerequisites

To build and run `go run ./cmd/dev test` on an Ubuntu/Debian Linux host with the same native development packages used by `.github/workflows/ci.yml` and `tests/native-platform/prepare.go`, install:

```sh
sudo apt-get -o Acquire::Retries=3 update
sudo apt-get -o Acquire::Retries=3 install -y --no-install-recommends \
  build-essential \
  pkg-config \
  libssl-dev \
  libx11-dev \
  libxi-dev \
  libxcursor-dev \
  libxrandr-dev \
  libxinerama-dev \
  libxkbcommon-dev \
  libwayland-dev \
  libegl1-mesa-dev
```

These packages provide the C toolchain, `pkg-config`, OpenSSL headers, and native X11, Wayland, XKB, and EGL development libraries required by `desktop/Cargo.toml` (`eframe` with `accesskit`, `glow`, `wayland`, and `x11`) and cgo builds.

### Headless Linux X11 CI / local qualification (`dev qualify-linux`)

To run the full Linux X11 qualification harness locally or in CI without a VM, install the X11 desktop session runtime packages (`xvfb`, `openbox`, `dbus-x11`, `at-spi2-core`, `libglib2.0-bin`, `libgl1-mesa-dri`, `mesa-utils`) and invoke:

```sh
go run ./cmd/dev qualify-linux -- --n 20 --tenants north,south --scenario balance --out /tmp/linux-ci-balance-40.json
go run ./cmd/dev qualify-linux -- --n 1 --tenants north,south --scenario denial --out /tmp/linux-ci-denial.json
go run ./cmd/dev qualify-linux -- --n 1 --tenants north,south --scenario overlay --out /tmp/linux-ci-overlay.json
go run ./cmd/dev qualify-linux -- --n 1 --tenants north,south --scenario missing-control --out /tmp/linux-ci-missing-control.json
go run ./cmd/dev qualify-linux -- --n 1 --tenants north,south --scenario duplicate-control --out /tmp/linux-ci-duplicate-control.json
```

`dev qualify-linux` launches an isolated `Xvfb` display (`1440x900x24`), a session `dbus-daemon`, `openbox`, and `at-spi-bus-launcher --launch-immediately`, enables AT-SPI `IsEnabled` and `ScreenReaderEnabled`, sets `XDG_SESSION_TYPE=x11` and `LIBGL_ALWAYS_SOFTWARE=1`, runs `manvi-desktop probe`, and builds and runs `cmd/qualify` with the real `jarvis-bank`, `manvi-desktop`, `dcverify`, and independent saved-state oracle. The `qualify-linux` job in `.github/workflows/ci.yml` runs this exact harness on `ubuntu-latest` and uploads the resulting JSON reports as build artifacts.

## Reproducible Linux ARM64 lab on Apple Silicon

The Go preparation tool uses official UTM configuration and vendor command-line tools, with no first-party shell, Python, or Swift implementation:

```text
go run ./tests/native-platform prepare-linux --out "tests/native-platform/local/Jarvis Linux X11.utm" --register
utmctl list
utmctl start VM-UUID
utmctl status VM-UUID
utmctl ip-address VM-UUID
utmctl exec VM-UUID --cmd /usr/bin/cloud-init status --long
utmctl exec VM-UUID --cmd /usr/bin/cat /run/cloud-init/result.json
utmctl exec VM-UUID --cmd /usr/bin/loginctl show-session c1 -p Type -p State -p Display -p Name
```

Preparation refuses an existing bundle and preserves a named `.preparing` directory if creation fails. It verifies SHA-256 before using the root image, kernel, or initrd; extraction accepts only the expected bounded raw ext4 image. The root disk has 64 GiB sparse capacity, initially about 2 GiB allocated. The guest receives four vCPUs and 6 GiB RAM, Xfce/LightDM on X11, AT-SPI, and Mesa software rendering. Network uses QEMU user-mode NAT without forwarded ports. Clipboard sharing, host directory sharing, USB sharing, and sound are disabled. The synthetic `jarvis` guest account uses LightDM autologin, a locked password and guest-local sudo; it receives no host credentials or SSH key.

The Ubuntu image is pinned to [Canonical's 20260826 Noble ARM64 artifacts](https://cloud-images.ubuntu.com/noble/20260826/). Its raw filesystem format and separate kernel/initrd are documented in [Ubuntu's artifact reference](https://ubuntu.com/docs/public-images/public-images-reference/artifacts/). The SHA-256 values are:

| Asset | SHA-256 |
| --- | --- |
| `noble-server-cloudimg-arm64.tar.gz` | `6a0c8d75491988f7a51d443be6a8b36455b53684fa87245d1478d5b1643bbbbd` |
| `unpacked/noble-server-cloudimg-arm64-vmlinuz-generic` | `a6c429cb79db29b987d138d1e8b2a6c9f0bbad28023145e2db7fe95505e96c9d` |
| `unpacked/noble-server-cloudimg-arm64-initrd-generic` | `f6082d78117fbfc35ccf2aebc7d48b878cbcfe4f97bfa7f40acab48b46569b18` |

These were checked against Canonical's HTTPS checksum files. GPG verification of the checksum signature has not been performed. The pinned image can eventually leave Canonical's retention window; the tool must fail rather than substitute an unverified image.

Direct kernel boot explicitly selects `ds=nocloud`; the `CIDATA` ISO attaches as a read-only VirtIO disk, making it visible to early cloud-init discovery. The seed includes a MAC-matched network configuration. The serial console is primary (`ttyAMA0,115200`) so boot failures are inspectable. Package sources use Canonical HTTPS, omit recommended packages, and bound download retries. Despite an explicit host RTC and a boot mask for `systemd-timesyncd`, the initial guest clock was observed in July while the host was in September. The successful seed sets the preparation timestamp through cloud-init `bootcmd` before HTTPS package retrieval; certificate verification stays enabled. This timestamp is not a lasting clock synchronization service: after later boots, verify UTC against the host and correct it before package retrieval or evidence collection. Host clock accuracy remains a prerequisite. These settings follow [NoCloud's documented discovery and seed format](https://github.com/canonical/cloud-init/blob/main/doc/rtd/reference/datasources/nocloud.rst), [APT configuration](https://github.com/canonical/cloud-init/blob/main/doc/module-docs/cc_apt_configure/example1.yaml), and [systemd's documented per-boot mask](https://github.com/systemd/systemd/blob/v255/man/systemd-debug-generator.xml).

UTM 4.7.5's actual configuration encoding and QEMU argument generation were inspected in [its source](https://github.com/utmapp/UTM/blob/v4.7.5/Configuration/UTMQemuConfiguration%2BArguments.swift). Administration uses [the documented UTM CLI](https://docs.getutm.app/scripting/scripting/). `utmctl ip-address` can return exit status zero while printing that the guest agent is unavailable; inspect its response. In 4.7.5, `utmctl attach` reports the PTTY path but says the attach operation is not implemented. Connect a terminal to that specific guest PTTY to inspect serial output. UTM's saved guest screenshot can show the last boot screen; it is not a current native bank observation.

After provisioning, build the Rust workspaces and Go host inside the guest, then run the campaign inside the real logged-in `jarvis` X11 session. Confirm `XDG_SESSION_TYPE=x11`, `DISPLAY`, the user's DBus session, and an enabled AT-SPI bus. `LIBGL_ALWAYS_SOFTWARE=1` must be in the desktop environment before launching egui. Root or an SSH session without the desktop's bus and Xauthority is not a valid qualification environment. Record `uname`, compiler versions, `glxinfo -B`, cloud-init status and broker probe alongside the campaign.

The provisioned local guest is UUID `41990217-EBE5-483F-9821-056DF0FD571A`, in the ignored `tests/native-platform/local/Jarvis Linux X11 Network.utm` bundle. Its desktop user is UID 1000, with `DISPLAY=:0` and `XAUTHORITY=/home/jarvis/.Xauthority`. Transfer files through the guest agent using `utmctl file push VM-UUID /guest/path < /host/file` and `utmctl file pull VM-UUID /guest/path > /host/file`. An exit-zero guest command with empty output is insufficient evidence that a graphics or accessibility check passed.

## Windows CI and interactive qualification

GitHub Actions (`.github/workflows/ci.yml`) runs a blocking `windows-latest` matrix leg using MSVC Rust and Go (`CGO_ENABLED=0`) that executes `go run ./cmd/dev test` (including `internal/treefile`, `internal/winpath`, `safefile`, and `desktop-core`/`desktop-windows` unit tests) and `go run ./cmd/dev build --engine=false` (Gusset is unix-only). Headless CI does **not** claim interactive desktop qualification, which requires a real logged-in Windows user session.

The pinned `desktop-windows` adapter does **not** have safety-guard parity with macOS: it has no external-input admission stamp (`GetLastInputInfo`), does not use `desktop_core`'s `settle_attach`/`observe_bracketed` capture flow, and performs no non-blank `PrintWindow` check. Those exist only in an unpinned companion Manvi change. Do not run Windows campaigns on a desktop someone is using, and do not count one as qualification until a pinned adapter carries the guard.

Interactive Windows qualification remains **Implemented, unqualified** until executed on a real logged-in interactive Windows desktop session (standard user, asInvoker/PerMonitorV2 native broker, software-compatible egui rendering) using:

```text
go run ./cmd/dev build --engine=false
go run ./cmd/qualify --n 20 --tenants north,south --scenario balance --out evidence/windows-fresh-40.json
go run ./cmd/qualify --n 2 --tenants north,south --scenario denial --out evidence/windows-denial.json
go run ./cmd/qualify --n 2 --tenants north,south --scenario overlay --out evidence/windows-overlay.json
```

## Wayland and WGC brokers

Wayland portal/PipeWire capture and Windows Graphics Capture (WGC/D3D11) are broker features. The Manvi revision pinned in `upstream.lock.json` has neither: its Linux adapter is X11 and AT-SPI only, and its Windows adapter uses `PrintWindow`. Jarvis only recognizes the names those backends would report:

- `doctor` words its screen-capture check for `xdg_portal_pipewire` or `wgc_d3d11` when the broker probe names that backend. With the pinned broker a Wayland session reports capture unavailable, so doctor is not ready.
- `cmd/qualify` accepts `XDG_SESSION_TYPE=wayland` only when the probe reports `xdg_portal_pipewire` as `available`, and otherwise refuses before the first trial. The report's `backend` field is copied from the probe and left out when the broker names none.

Cross-check commands from the Manvi native workspace:

```text
cargo check --locked -p desktop-core -p desktop-windows -p manvi-desktop --target x86_64-pc-windows-msvc
cargo check --locked -p desktop-core -p desktop-windows -p manvi-desktop --target aarch64-pc-windows-msvc
cargo check --locked -p manvi-desktop --target aarch64-unknown-linux-gnu
```

From the Jarvis root, `GOOS=windows GOARCH=arm64 CGO_ENABLED=0 go build ./cmd/jarvis` also cross-builds the host. Manvi's `internal/treefile`, `internal/winpath`, and shared `safefile` packages use kernel no-follow opens, reject Windows reparse handles before content I/O, capture file identity before approval, and obtain hardlink counts from the open handle; their Windows runtime tests execute in the `windows-latest` CI leg. VM/host graphics, UI Automation, `PrintWindow` non-blank rendering, foreground admission (`SetForegroundWindow` restrictions), UIPI boundaries, and mixed-DPI behavior remain interactive execution gates to record with tested binary hashes.

## Additional platform cases

Beyond the repeated bank campaign, retain explicit cases for minimized/occluded windows, geometry changes, 1×/2× and mixed-DPI displays, duplicate controls, stale observation handles, accessibility permission revocation, a blocked helper during pause/EOF, and human/automation ownership transfer. Linux X11 capture must reject occlusion; Windows PrintWindow must demonstrate useful pixels for the target software renderer. A native API returning success is only a dispatch receipt: set-value and press must be followed by independent observed state. Never retry an input with `unknown` delivery before reconciliation.
