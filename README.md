# unfairD

**unfairD** is a lightweight, hardware-agnostic, event-driven Linux CPU priority and core-affinity daemon written in pure Go (`CGO_ENABLED=0`) with safe Real-Time (`SCHED_FIFO` / `SCHED_RR`) support, seamless **Live Hot-Swap** (`performance ↔ balanced ↔ power-saver`), and automatic `ananicy-cpp` conflict avoidance.

---

## Quick Install

Install with a single command (POSIX `sh` compatible):

```sh
curl -fsSL https://raw.githubusercontent.com/totallynotzahar/unfairD/main/install.sh | sh
```

What `install.sh` does automatically:
- **On Arch Linux / CachyOS** (detected via `pacman` + `makepkg`): builds and installs `unfaird` as a **native `pacman` package** (`PKGBUILD`), runs Go tests during packaging, provisions system user/group `unfaird` and `/run/unfaird` via `systemd-sysusers`/`systemd-tmpfiles`, marks `/etc/unfaird/*` in `backup=()` so upgrades preserve your edits, adds your user to the `unfaird` group, enables/starts `unfaird.service` (which automatically generates `/etc/ananicy.d/99-unfaird-*.rules` if `ananicy-cpp` is present), and prints live `unfaird status`.
- **On other systemd Linux distros**: compiles a static `CGO_ENABLED=0` binary (requires `go`), installs the binary, systemd unit, and default HJSON configs (without overwriting existing edits), provisions user/group `unfaird`, and enables `unfaird.service`.

### Installer Options & Local Install

```sh
# Pass options through curl | sh:
curl -fsSL https://raw.githubusercontent.com/totallynotzahar/unfairD/main/install.sh | sh -s -- --no-enable

# Install from a local git clone (also works if the repo is private):
git clone https://github.com/totallynotzahar/unfairD.git
cd unfairD
./install.sh

# Arch helpers via Makefile:
make arch-install   # Build pacman package, install, add $USER to group, enable service
make arch-pkg       # Build .pkg.tar.zst into ./dist/arch/ without installing
```

Supported flags for `install.sh`:
- `--ref <branch|tag>` — Git ref to fetch when run remotely (default: `main`)
- `--method <auto|arch|systemd>` — override auto-detection
- `--pkg-only` — Arch only: build `.pkg.tar.*` into `./dist/arch/` without installing
- `--no-enable` — install package/files without modifying groups or starting `unfaird.service`

### Uninstall

**Arch Linux / CachyOS:**

```bash
# Stops & disables unfaird.service, cleans /etc/ananicy.d/99-unfaird-*.rules, and removes the package
sudo pacman -Rns unfaird
```

> Use `sudo pacman -R unfaird` instead of `-Rns` if you want `pacman` to keep modified `/etc/unfaird/*.hjson` files as `.pacsave`.

---

## Everyday Usage (CLI)

Once your user is in the `unfaird` group (takes effect after re-login/reboot), IPC commands work **without `sudo`**. Until re-login, prefix them with `sudo`.

### Live Daemon Control

```bash
# Show live power profile, compositor boost state, active tags, and managed processes
unfaird status

# Inspect how a specific PID is classified, resolved, and scheduled (with decision trace)
unfaird inspect --pid 1234

# Reload HJSON configs + sync /etc/ananicy.d/ overrides (recommended after editing profiles)
sudo systemctl reload unfaird

# Instant IPC config reload without sudo (when process names / ananicy rules did not change)
unfaird reload

# Apply or clear a temporary manual override for a profile or PID
unfaird override --target osu --scheduler OTHER --nice -10 --affinity all
unfaird override --target osu --clear
```

### Standalone Read-Only Diagnostics (No Daemon Required)

```bash
# Inspect dynamically discovered CPU topology and semantic core masks
unfaird topology

# Preview matched processes, resolved policies, and traces without modifying any PID
unfaird dry-run --config /etc/unfaird/config.hjson
unfaird dry-run --config /etc/unfaird/config.hjson --power-profile performance

# Preview automatic ananicy-cpp override files without writing to /etc/ananicy.d
unfaird ananicy preview --config /etc/unfaird/config.hjson

# Print version
unfaird version
```

All inspection and status commands accept `--json` for scripting.

---

## Configuration Guide (HJSON)

Configuration lives in `/etc/unfaird/` and uses **HJSON** (human-friendly JSON with `#` comments, optional commas, and trailing commas):

- **Global config:** [`/etc/unfaird/config.hjson`](configs/config.hjson) — socket path, `rt_time_limit`, `ananicy`, `compositor` ladder, `protected_threads`, and `global_caps`.
- **Modular app profiles:** [`/etc/unfaird/profiles.d/*.hjson`](configs/profiles.d/) — one file per application or workload group. Any `*.hjson` file dropped into this directory is loaded automatically.

### How Policy Resolution Works

For every matched process, `unfairD` evaluates a deterministic 3-layer pipeline:

1. **`base`** — default policy of the matched profile (e.g. `OTHER -20` on `all`).
2. **`overrides`** — context rules inside the profile (`when`), ordered by specificity. An override can set a stronger `policy`, enforce a `cap`, or set `force_affinity`.
3. **`global_caps`** — system-wide safety ceilings from `config.hjson` (e.g. disabling RT and core pinning outside `performance`, or capping nice to `-5` in `power-saver`).

> **Invariants:** A `cap` never elevates a weaker policy; when multiple caps match, the strictest cap wins. All fields inside `match` and `when` evaluate with logical **AND**.

### Editing Configs & Adding Your Own Profile

1. **Create or edit a profile** in `/etc/unfaird/profiles.d/`, for example `/etc/unfaird/profiles.d/mygame.hjson`:

```hjson
{
  name: "mygame"
  enabled: true
  priority_order: 90          # Higher number wins if multiple profiles match the same PID
  tags: ["game"]              # Tags can trigger overrides in other profiles (e.g. capping VPN)
  worker_mode: "rolling"      # "rolling" tracks new threads; "oneshot" applies once on match
  debounce_ms: 100            # Coalesce bursts of thread creation (FORK events)
  resync_ms: 1000             # Safety-net delta-check interval for rolling workers

  # Optional: wait before entering RT on a fresh EXEC so PipeWire/BASS can initialize
  # native RT audio threads cleanly before SCHED_RESET_ON_FORK is applied.
  rt_delay_ms: 5000

  # Optional: extra process names to neutralize in /etc/ananicy.d/ (in addition to comm_regex)
  # ananicy_names: ["mygame.exe"]
  # ananicy_sync: true        # Set false to skip generating an ananicy-cpp override

  # All specified fields inside `match` must match (logical AND)
  match: {
    comm_regex: "^mygame$"
    # exe_regex: "/mygame$"
    # cmdline_regex: "--fullscreen"
    exclude_cmdline_regex: "(updater|crashpad|unfaird)"
  }

  # Default policy (used in balanced mode and during rt_delay_ms warm-up)
  base: {
    scheduler: "OTHER"        # OTHER, FIFO, RR, BATCH, IDLE
    nice: -20                 # -20..19 (used for OTHER / BATCH)
    affinity: "all"           # all, p_cores_all, p_cores_phys, e_cores
  }

  # Optional context overrides
  overrides: [
    {
      when: {
        power_profile: ["performance"]
        # Optional extra conditions (logical AND):
        # active_tags_any: ["streaming"]
        # active_tags_all: ["game", "streaming"]
        # active_tags_none: ["battery_save"]
        # compositor: ["wayland", "x11"]
      }
      policy: {
        scheduler: "FIFO"
        priority: 1           # 1..99 (keep below protected_threads FIFO min_priority 50)
        affinity: "p_cores_phys"
        compositor_boost: true
      }
      reason: "promote mygame to RT FIFO 1 on physical P-cores in performance profile"
    }
  ]
}
```

2. **Test your changes safely (read-only)** before applying:

```bash
unfaird dry-run --config /etc/unfaird/config.hjson
unfaird dry-run --config /etc/unfaird/config.hjson --power-profile performance
unfaird ananicy preview --config /etc/unfaird/config.hjson
```

3. **Apply live without restarting the service:**

```bash
# Syncs /etc/ananicy.d/99-unfaird-*.rules AND reloads the daemon (SIGHUP)
sudo systemctl reload unfaird
```

> If you only tweaked numeric parameters (e.g. `nice`, `affinity`, `rt_delay_ms`) and did not add/remove profiles or change matched process names, `unfaird reload` applies changes immediately over IPC without `sudo`.

### Semantic Affinity Roles

`unfairD` never hardcodes CPU numbers. Instead, it discovers your CPU topology from `/sys` (`intel_pmu` → `cpu_capacity` → `smt_asymmetry` / `max_freq` → `homogeneous`) and maps these roles automatically:

| Role | Meaning |
| --- | --- |
| `all` | All online logical CPUs |
| `p_cores_all` | All logical CPUs on performance cores (including SMT siblings) |
| `p_cores_phys` | One physical thread per performance core (avoids SMT contention for latency-critical RT) |
| `e_cores` | Efficiency cores on hybrid CPUs (falls back to `all` on homogeneous CPUs) |

Run `unfaird topology` to see the exact CPU masks resolved on your machine.

### Built-in Profiles

| Profile | Match | Base (`balanced`) | `performance` / Context Override |
| --- | --- | --- | --- |
| [`osu.hjson`](configs/profiles.d/osu.hjson) | `^osu!$` | `OTHER -20`, `all` | `rt_delay_ms: 5000` warm-up, then `FIFO 1`, `p_cores_phys`, `compositor_boost: true` |
| [`sunshine.hjson`](configs/profiles.d/sunshine.hjson) | `^sunshine$` | `OTHER -20`, `all` | `FIFO 2`, `all`, `compositor_boost: true` (sits above `osu!`, below compositor) |
| [`minecraft.hjson`](configs/profiles.d/minecraft.hjson) | `^java$` + Minecraft cmdline | `OTHER -15`, `all` | No RT, no core pinning |
| [`moonlight.hjson`](configs/profiles.d/moonlight.hjson) | `^moonlight(-qt)?$` | `OTHER -15`, `all` | No RT, no core pinning |
| [`vpn.hjson`](configs/profiles.d/vpn.hjson) | `^(sing-box\|xray)$` (`oneshot`) | `OTHER -15`, `all` | Capped to `OTHER -10` while `game` or `streaming` tags are active |

---

## Automatic `ananicy-cpp` Conflict Avoidance

If `ananicy-cpp` is installed on your system, `unfairD` prevents priority fights **automatically**:

- `unfaird.service` runs `unfaird ananicy sync --config /etc/unfaird/config.hjson --quiet-if-absent` on both `start` (`ExecStartPre=+-`) and `reload` (`ExecReload=+-`). Using systemd's `+` prefix elevates only that brief sync step while keeping the long-running `unfaird daemon` strictly confined under `User=unfaird` and `ProtectSystem=strict`.
- For every enabled profile (extracting literal process names from `match.comm_regex` plus any extra `ananicy_names`) and managed compositor, `unfairD` writes an atomic no-op override file `/etc/ananicy.d/99-unfaird-<id>.rules` containing `{ "name": "<proc>" }` and a `# unfaird-managed: true` header.
- `ananicy-cpp --reload` is triggered **only when files actually change**.
- Hand-written user rules in `/etc/ananicy.d/` (without `# unfaird-managed: true`) are **never modified or deleted**.
- Removing the Arch package (`pacman -Rns unfaird`) or running `sudo unfaird ananicy clean` automatically removes all managed `99-unfaird-*.rules` files and reloads `ananicy-cpp`.
- If `ananicy-cpp` is not installed, sync silently no-ops.

Manual commands:

```bash
unfaird ananicy preview --config /etc/unfaird/config.hjson
sudo unfaird ananicy sync --config /etc/unfaird/config.hjson
sudo unfaird ananicy clean
```

---

## Key Principles & Safety Guarantees

* **Hardware-Agnostic Topology:** Dynamic `/sys` discovery with semantic roles — zero hardcoded CPU IDs or vendor/laptop-specific power/thermal hooks.
* **Consumer > Producer (Compositor State Machine):** Before any workload enters RT (`SCHED_FIFO` or `SCHED_RR`), `unfaird` synchronously boosts all native `SCHED_RR` threads of the active compositor (`kwin_wayland` + `Xwayland`, or `Xorg` + `kwin_x11`) strictly above `max(RT)` (clamped below IRQ `FIFO 50`). When RT workloads exit or the daemon stops (`SIGINT`/`SIGTERM`), all RT workloads revert to `SCHED_OTHER` + `affinity: all` **strictly before** compositor threads are restored from their exact pre-boost per-TID snapshots.
* **Safe Real-Time Guarantees:**
  * Always sets `SCHED_RESET_ON_FORK` when applying `SCHED_FIFO` / `SCHED_RR`.
  * **Cold-start RT warm-up (`rt_delay_ms`):** Holds newly launched RT profiles in non-RT `base` (without `SCHED_RESET_ON_FORK`) during initialization so PipeWire/BASS can claim native `FIFO 83` / `RR 2` audio threads without hitting kernel `EPERM` and falling back to `rtkit` (`RR 20`). Processes already older than `rt_delay_ms` enter RT immediately on daemon restart/reload.
  * **Automatic `RLIMIT_RTTIME` guard (`prlimit64` + `CAP_SYS_RESOURCE`):** Raises `RLIMIT_RTTIME` (default `"10s"`, supports `0`/`"infinity"`) strictly **before** RT promotion so `rtkit`/PipeWire's 200ms limit never causes kernel `SIGKILL` (exit 137), delta-checks if `rtkit` lowers it again, and restores the original snapshot strictly **after** all threads return to `SCHED_OTHER`.
  * **Strict per-TID syscalls & revert order:** `sched_setscheduler(tid, SCHED_OTHER, 0)` (clearing `SCHED_RESET_ON_FORK`) → `setpriority(PRIO_PROCESS, tid, nice)` → `sched_setaffinity`.
  * **Native thread protection (`protected_threads`):** Defaults (`SCHED_BATCH`, `FIFO >= 50`, `RR >= 2`) protect PipeWire (`FF 83/88`), native audio (`RR 2`), and `rtkit` (`RR 20`) threads from worker demotion without affecting `compositor/manager`.
  * **Hardcoded self-exclusion:** `unfaird` never touches its own PID/threads.
* **Event-Driven Engine:** Linux Netlink `CN_IDX_PROC` (`EXEC`/`FORK`/`EXIT` with full `/proc` resync on startup, reload, and `ENOBUFS`) + `power-profiles-daemon` over D-Bus (`org.freedesktop.UPower.PowerProfiles` with `net.hadess.PowerProfiles` fallback).

> **Notes on compatibility & best practices:**
> * **`gamemoded` / `gamemodeauto`:** Do not wrap `unfaird`-managed games with `gamemoderun` or `gamemodeauto` — `gamemoded` independently pins CPU cores (`pin_cores`) and conflicts with `unfaird` affinity and Live Hot-Swap.
> * **XWayland clients & Real-Time:** Granting `SCHED_FIFO`/`SCHED_RR` is recommended only for native graphical clients (Wayland client in a Wayland session, or X11 client in an X11 session). For games running via XWayland inside a Wayland session, prefer `SCHED_OTHER nice -20` to avoid XWayland synchronization stalls.

---

## Build & Verification (For Contributors)

```bash
# Run go vet, race detector tests, pure-Go (CGO_ENABLED=0) tests, and static build
make verify

# Run read-only smoke checks against live /sys and /proc (no OS mutations)
make smoke

# Build Arch package without installing
make arch-pkg
```
