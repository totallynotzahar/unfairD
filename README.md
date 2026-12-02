# unfairD

**unfairD** is a lightweight, hardware-agnostic, event-driven Linux CPU priority and core-affinity daemon written in pure Go (`CGO_ENABLED=0`) with safe Real-Time (`SCHED_FIFO` / `SCHED_RR`) support and seamless **Live Hot-Swap** (`balanced ↔ performance`).

## Key Principles

* **Hardware-Agnostic Topology:** Discovers P-cores, E-cores, SMT pairs, and L3 domains dynamically from `/sys` (`intel_pmu` → `cpu_capacity` → `smt_asymmetry` / `max_freq` → `homogeneous`) using semantic roles (`all`, `p_cores_all`, `p_cores_phys`, `e_cores`). No hardcoded CPU IDs or vendor/laptop-specific hooks.
* **Consumer > Producer (Compositor State Machine):** Before any workload enters RT, `unfaird` synchronously boosts the active desktop compositor stack (`kwin_wayland` native `SCHED_RR` threads + `Xwayland`, or `Xorg` + `kwin_x11`) strictly above `max(RT)` (clamped below IRQ `FIFO 50`). When RT workloads exit or the daemon stops, all RT workloads revert to `SCHED_OTHER` + `affinity: all` **strictly before** compositor threads are restored from their pre-boost per-TID snapshots.
* **Safe Real-Time Guarantees:**
  * Always sets `SCHED_RESET_ON_FORK` when applying `SCHED_FIFO` / `SCHED_RR`.
  * **Cold-start RT warm-up (`rt_delay_ms`):** On a fresh `EXEC` of an RT-eligible profile (e.g. `osu.hjson` uses `rt_delay_ms: 5000`), `unfaird` holds the process in its non-RT `base` policy (`OTHER -20`, `affinity: all`, `compositor_boost: false`) **without** `SCHED_RESET_ON_FORK` so PipeWire/BASS can claim native `FIFO 83` / `RR 2` audio threads without hitting Linux kernel `EPERM` and falling back to `rtkit` (`RR 20`). Already-running processes older than `rt_delay_ms` (measured via `/proc/<pid>/stat` + `/proc/uptime`) skip the delay immediately on daemon restart or reload.
  * Automatic `RLIMIT_RTTIME` guard (`prlimit64` with `CAP_SYS_RESOURCE`, default `rt_time_limit: "10s"`, supports `0`/`"infinity"`): raises the per-process RT timeout strictly **before** RT promotion so `rtkit-daemon`/PipeWire's 200ms limit does not trigger kernel `SIGKILL` (exit 137), re-checks on rolling resyncs if `rtkit` lowers it again, and restores the original snapshot strictly **after** all threads return to `SCHED_OTHER`.
  * Strict per-TID syscalls (`sched_setscheduler`, `setpriority`, `sched_setaffinity`) with Strict Delta-Check.
  * Strict RT revert sequence per TID: `sched_setscheduler(tid, SCHED_OTHER, 0)` (clearing `SCHED_RESET_ON_FORK`) → `setpriority(PRIO_PROCESS, tid, nice)` → `sched_setaffinity`.
  * Worker `protected_threads` supports both lower-bound `min_priority` and exact `priority` (defaults: `SCHED_BATCH`, `FIFO >= 50`, `RR >= 2`) so native audio/engine threads (`PipeWire FF 83/88`, `Audio RR 2`, `rtkit RR 20`) are never demoted to a worker's RT priority (`FF 1/2`), while never interfering with the compositor state machine.
  * Hardcoded self-exclusion prevents `unfaird` from ever altering its own PID/threads.
* **Event-Driven Engine:** Subscribes to Linux Netlink `CN_IDX_PROC` (`EXEC`/`FORK`/`EXIT` with `ENOBUFS` full `/proc` resync) and `power-profiles-daemon` over D-Bus (`org.freedesktop.UPower.PowerProfiles` with `net.hadess.PowerProfiles` fallback).

## Build & Verification

```bash
# Run go vet, race detector tests, pure-Go (CGO_ENABLED=0) tests, and static build
make verify

# Run read-only smoke checks against live /sys and /proc (no OS mutations)
make smoke
```

## CLI Usage

### Standalone Commands (no running daemon required)

```bash
# Inspect discovered CPU topology and semantic core masks
./bin/unfaird topology

# Preview matched processes, resolved policies, and decision traces without touching any PID
./bin/unfaird dry-run --config ./configs/config.hjson
./bin/unfaird dry-run --config ./configs/config.hjson --power-profile performance

# Preview automatic ananicy-cpp override files without modifying /etc/ananicy.d
./bin/unfaird ananicy preview --config ./configs/config.hjson

# Sync / clean managed /etc/ananicy.d/99-unfaird-*.rules overrides (run automatically by unfaird.service)
sudo unfaird ananicy sync --config /etc/unfaird/config.hjson
sudo unfaird ananicy clean

# Print version
./bin/unfaird version
```

### Daemon & IPC Control Commands

```bash
# Run daemon (typically managed by systemd)
unfaird daemon --config /etc/unfaird/config.hjson

# Query live status, compositor boost state, active tags, and managed workers
unfaird status

# Inspect a specific PID (match status, resolved contract, and reason trace)
unfaird inspect --pid 1234

# Reload HJSON configuration live (or send SIGHUP / systemctl reload unfaird)
unfaird reload

# Apply or clear a temporary manual override
unfaird override --target osu --scheduler OTHER --nice -10 --affinity all
unfaird override --target osu --clear
```

All inspection/status commands support `--json` for scripting.

## Configuration (HJSON)

* Global settings, compositor ladder, `protected_threads`, and `global_caps`: [configs/config.hjson](configs/config.hjson)
* Modular per-application profiles: [configs/profiles.d/](configs/profiles.d/)
  * `osu.hjson` — `OTHER -20` + `all` base; `rt_delay_ms: 5000` warm-up on fresh `EXEC`, then `FIFO 1` + `p_cores_phys` + `compositor_boost` in `performance`
  * `sunshine.hjson` — `OTHER -20` + `all` base; `FIFO 2` + `all` + `compositor_boost` in `performance`
  * `minecraft.hjson` — `OTHER -15` + `all` (no RT, no pinning)
  * `vpn.hjson` — `oneshot`, `OTHER -15` + `all`, capped to `OTHER -10` while `game` or `streaming` tags are active
  * `moonlight.hjson` — `OTHER -15` + `all`

Policy resolution follows a deterministic 3-layer pipeline: `Base → Context Overrides (ordered by specificity) → Global Caps` (caps never elevate weaker policies; the strictest cap wins). Fields inside `match` evaluate with logical **AND**.

## Installation

### Arch Linux / CachyOS (Recommended — Native `pacman` Package)

Build and install `unfaird` as a standard `pacman` package (automatically provisions user/group `unfaird`, protects `/etc/unfaird/*` via `backup=()`, enables `unfaird.service`, syncs `/etc/ananicy.d/99-unfaird-*.rules` if `ananicy-cpp` is installed, and removes cleanly via `sudo pacman -Rns unfaird`):

```bash
# One-command build, pacman install, group setup, and systemd enable
make arch-install

# Or build the .pkg.tar.zst package into ./dist/arch/ without installing
make arch-pkg
```

### Manual Systemd Installation (Other Distros)

```bash
sudo install -Dm755 ./bin/unfaird /usr/bin/unfaird
sudo install -Dm644 ./packaging/systemd/unfaird.sysusers /usr/lib/sysusers.d/unfaird.conf
sudo install -Dm644 ./packaging/systemd/unfaird.tmpfiles /usr/lib/tmpfiles.d/unfaird.conf
sudo install -Dm644 ./packaging/systemd/unfaird.service /etc/systemd/system/unfaird.service

sudo systemd-sysusers
sudo systemd-tmpfiles --create

sudo install -Dm644 ./configs/config.hjson /etc/unfaird/config.hjson
sudo install -Dm644 ./configs/profiles.d/*.hjson -t /etc/unfaird/profiles.d/

# Allow your user to run `unfaird status/inspect/reload/override` without sudo
sudo usermod -aG unfaird "$USER"

sudo systemctl daemon-reload
sudo systemctl enable --now unfaird.service
```

> **Notes on conflicting tools:**
> * **`ananicy-cpp`:** Handled **automatically** — `unfaird.service` runs `unfaird ananicy sync` on start and reload (`ExecStartPre=+-` / `ExecReload=+-`, keeping the daemon itself strictly confined under `ProtectSystem=strict`) to generate `/etc/ananicy.d/99-unfaird-<id>.rules` no-op overrides for all enabled profiles and managed compositors, and reloads `ananicy-cpp` only when files change. Hand-written files lacking `# unfaird-managed: true` are never touched.
> * **`gamemoded` / `gamemodeauto`:** Do not wrap `unfaird`-managed games (such as `osu!`) with `gamemoderun` / `gamemodeauto`, as `gamemoded` independently pins CPU affinity and alters priorities/governors.
> * **`rtkit-daemon` / `RLIMIT_RTTIME`:** Modern audio-using processes (PipeWire/PulseAudio) set `RLIMIT_RTTIME=200ms` via `rtkit`. `unfaird` handles this automatically via `rt_time_limit` (default `"10s"`, requires `CAP_SYS_RESOURCE`, included in `unfaird.service`).
