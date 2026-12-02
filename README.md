# unfairD

**unfairD** is a lightweight, hardware-agnostic, event-driven Linux CPU priority and core-affinity daemon written in pure Go (`CGO_ENABLED=0`) with safe Real-Time (`SCHED_FIFO` / `SCHED_RR`) support, seamless **Live Hot-Swap** (`performance ↔ balanced ↔ power-saver`), and automatic `ananicy-cpp` conflict avoidance.

---

## Quick Install

Install with a single command (POSIX `sh` compatible):

```sh
curl -fsSL https://raw.githubusercontent.com/totallynotzahar/unfairD/main/install.sh | sh
```

What `install.sh` does automatically:
- **On Arch Linux / CachyOS** (detected via `pacman` + `makepkg`): builds and installs `unfaird` as a **native `pacman` package** (`PKGBUILD`), runs Go tests during packaging, provisions system user/group `unfaird` and `/run/unfaird` via `systemd-sysusers`/`systemd-tmpfiles`, protects `/etc/unfaird/config.hjson` via `backup=()` while keeping `/etc/unfaird/profiles/defaults/` package-managed and `/etc/unfaird/profiles/user/` completely untouched on upgrades, adds your user to the `unfaird` group, enables/starts `unfaird.service` (which automatically generates `/etc/ananicy.d/99-unfaird-*.rules` if `ananicy-cpp` is present), and prints live `unfaird status`.
- **On other systemd Linux distros**: compiles a static `CGO_ENABLED=0` binary (requires `go`), installs the binary, systemd unit, and `/etc/unfaird/profiles/defaults/*.hjson` (without overwriting existing `/etc/unfaird/config.hjson` or `/etc/unfaird/profiles/user/*`), provisions user/group `unfaird`, and enables `unfaird.service`.

### Installer Options & Local Install

```sh
# Pass options through curl | sh:
curl -fsSL https://raw.githubusercontent.com/totallynotzahar/unfairD/main/install.sh | sh -s -- --no-enable

# Install from a local git clone:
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

> Use `sudo pacman -R unfaird` instead of `-Rns` if you want `pacman` to keep your modified `/etc/unfaird/config.hjson` as `.pacsave`. Custom files in `/etc/unfaird/profiles/user/` are untracked by `pacman` and preserved automatically.

---

## Everyday Usage (CLI)

Once your user is in the `unfaird` group (takes effect after re-login/reboot), IPC commands work **without `sudo`**. Until re-login, prefix them with `sudo`.

### Live Daemon Control

```bash
# Show live power profile, sensor status, compositor boost state, active tags, managed procs, and warnings
unfaird status

# Inspect how a specific PID is classified, resolved, and scheduled (with decision trace)
unfaird inspect --pid 1234

# Reload HJSON configs + sync /etc/ananicy.d/ overrides (recommended after editing profiles or enabled_profiles)
sudo systemctl reload unfaird

# Instant IPC config reload without sudo (when process names / enabled_profiles did not change)
unfaird reload

# Apply or clear a temporary manual override for a profile or PID
unfaird override --target osu --scheduler OTHER --nice -10 --affinity all
unfaird override --target osu --clear
```

### Standalone Read-Only Diagnostics (No Daemon Required)

```bash
# Inspect dynamically discovered CPU topology and semantic core masks
unfaird topology

# List all discovered profiles across defaults/ and user/, and see which are enabled
unfaird profile list --config /etc/unfaird/config.hjson

# Show the final merged profile, field sources (default vs user vs builtin vs fallback), and warnings
unfaird profile show osu --config /etc/unfaird/config.hjson

# Preview matched processes, resolved policies, traces, and warnings without modifying any PID
unfaird dry-run --config /etc/unfaird/config.hjson
unfaird dry-run --config /etc/unfaird/config.hjson --power-profile performance

# Preview automatic ananicy-cpp override files without writing to /etc/ananicy.d
unfaird ananicy preview --config /etc/unfaird/config.hjson

# Print version
unfaird version
```

All inspection, profile, and status commands accept `--json` for scripting and GUI integration.

---

## Configuration Guide (HJSON)

Configuration lives in `/etc/unfaird/` and uses **HJSON** (human-friendly JSON with `#` comments, optional commas, and trailing commas):

```text
/etc/unfaird/
├── config.hjson              # Global settings, sensors, compositor ladder, ananicy, and enabled_profiles
└── profiles/
    ├── defaults/             # Package-managed recommended templates (updated on upgrade — do not edit here)
    │   ├── osu.hjson
    │   ├── sunshine.hjson
    │   ├── minecraft.hjson
    │   ├── moonlight.hjson
    │   └── vpn.hjson
    └── user/                 # Your partial overrides on top of defaults/ AND your own custom profiles
```

### Overlay Inheritance (`"default"`) & Graceful Fallback

- **Explicit activation (`enabled_profiles`):** Only profiles listed in `enabled_profiles` inside [`/etc/unfaird/config.hjson`](configs/config.hjson) are active (and only those generate `/etc/ananicy.d/99-unfaird-*.rules` files).
- **Partial overrides & `"default"` inheritance:** Every field omitted in `/etc/unfaird/profiles/user/<name>.hjson` — or explicitly set to `"default"` — automatically inherits from `/etc/unfaird/profiles/defaults/<name>.hjson` (or the engine's built-in default if no default template exists). Nested objects (`match`, `general`, `power_plans.*`) merge key-by-key.
- **Graceful fallback on invalid values:** If you accidentally type an invalid value for an individual field (e.g. an unknown `affinity` role, out-of-range `nice`, `compositor.max_priority >= 50`, or `compositor.step <= compositor.xwayland_step`), `unfairD` does **not** crash — it falls back that specific field to its default value and surfaces a structured `WARN` (`invalid_value_fallback`) in logs, `status`, `dry-run`, and `profile show`.

### Policy Resolution Pipeline

Every application profile owns its complete scheduling behavior directly (no hidden global caps):

1. **`general`** — baseline policy for the application overall (used whenever `sensors.power_profiles.enabled` is `false`, the power profile is `unknown`, or a field is not overridden by the active power plan).
2. **`power_plans`** (`power-saver`, `balanced`, `performance`) — optional per-power-plan patches layered on top of `general` (applied only when `sensors.power_profiles.enabled` is `true`).
3. **`overrides`** — optional context rules (e.g. `active_tags_any: ["game", "streaming"]` capping VPN nice to `-10`).
4. **Manual CLI `override`** — temporary runtime override via `unfaird override`.

> **Desktop without `power-profiles-daemon`?** Set `sensors: { power_profiles: { enabled: false } }` in `/etc/unfaird/config.hjson`, and every profile will run strictly on its `general` policy.

### Example 1: Partially Overriding a Built-in Profile

To tweak only `rt_delay_ms` and `performance.affinity` for `osu` (inheriting everything else from `profiles/defaults/osu.hjson`), create `/etc/unfaird/profiles/user/osu.hjson`:

```hjson
{
  rt_delay_ms: 3000
  power_plans: {
    power-saver: "default"      # explicitly inherit from profiles/defaults/osu.hjson
    performance: {
      affinity: "p_cores_all"   # scheduler: FIFO, priority: 1, compositor_boost: true inherited
    }
  }
}
```

### Example 2: Creating a Brand-New Custom Profile

1. Create `/etc/unfaird/profiles/user/mygame.hjson`:

```hjson
{
  name: "mygame"
  description: "My low-latency game"
  priority_order: 90          # Higher number wins if multiple profiles match the same PID
  tags: ["game"]              # Tags can trigger overrides in other profiles (e.g. capping VPN)
  worker_mode: "rolling"      # "rolling" tracks new threads; "oneshot" applies once on match
  debounce_ms: 100
  resync_ms: 1000
  rt_delay_ms: 5000           # Warm-up in non-RT `general` so PipeWire claims native RT audio cleanly

  # All specified fields inside `match` evaluate with logical AND
  match: {
    comm_regex: "^mygame$"
    exclude_cmdline_regex: "(updater|crashpad|unfaird)"
  }

  # Optional: omit `threads` to inherit default native thread protection (FIFO >= 50, RR >= 2, BATCH).
  # Set `action: "apply"` + `policy` (or just `policy`) to override a native thread's priority;
  # unfairD automatically snapshots and restores overridden native threads on revert/shutdown.
  threads: [
    {
      category: "native"
      label: "PipeWire / JACK / high-prio RT audio"
      match: { scheduler: "FIFO", min_priority: 50 }
      action: "protect"
    }
    {
      category: "native"
      label: "Native RR audio / rtkit threads"
      match: { scheduler: "RR", min_priority: 2 }
      action: "protect"
    }
    {
      category: "native"
      label: "Shader compilers / disk I/O workers"
      match: { scheduler: "BATCH" }
      action: "protect"
    }
  ]

  # General baseline policy (outside power_plans)
  general: {
    scheduler: "OTHER"
    nice: -20
    affinity: "all"
  }

  # Per-power-plan overrides on top of `general`
  power_plans: {
    power-saver: {
      nice: -5
    }
    performance: {
      scheduler: "FIFO"
      priority: 1
      affinity: "p_cores_phys"
      compositor_boost: true
    }
  }
}
```

2. Add `"mygame"` to `enabled_profiles` in `/etc/unfaird/config.hjson`.
3. Validate safely (read-only) and apply live:

```bash
unfaird profile show mygame --config /etc/unfaird/config.hjson
unfaird dry-run --config /etc/unfaird/config.hjson --power-profile performance
unfaird ananicy preview --config /etc/unfaird/config.hjson

# Syncs /etc/ananicy.d/99-unfaird-*.rules AND reloads the daemon (SIGHUP)
sudo systemctl reload unfaird
```

### Semantic Affinity Roles

`unfairD` never hardcodes CPU numbers. Instead, it discovers your CPU topology from `/sys` (`intel_pmu` → `cpu_capacity` → `smt_asymmetry` / `max_freq` → `homogeneous`) and maps these roles automatically:

| Role | Meaning |
| --- | --- |
| `all` | All online logical CPUs |
| `p_cores_all` | All logical CPUs on performance cores (including SMT siblings) |
| `p_cores_phys` | One physical thread per performance core (avoids SMT contention for latency-critical RT) |
| `e_cores` | Efficiency cores on hybrid CPUs (falls back to `all` on homogeneous CPUs) |

Run `unfaird topology` to see the exact CPU masks resolved on your machine.

### Built-in Default Profiles (`configs/profiles/defaults/`)

| Profile | Match | `general` (and `balanced`) | `power-saver` | `performance` / Context Override |
| --- | --- | --- | --- | --- |
| [`osu.hjson`](configs/profiles/defaults/osu.hjson) | `^osu!$` | `OTHER -20`, `all` | `nice -5` | `rt_delay_ms: 5000` warm-up, then `FIFO 1`, `p_cores_phys`, `compositor_boost: true` |
| [`sunshine.hjson`](configs/profiles/defaults/sunshine.hjson) | `^sunshine$` | `OTHER -20`, `all` | `nice -5` | `FIFO 2`, `all`, `compositor_boost: true` (above `osu!`, below compositor) |
| [`minecraft.hjson`](configs/profiles/defaults/minecraft.hjson) | `^java$` + Minecraft cmdline | `OTHER -15`, `all` | `nice -5` | Inherits `general` (no RT, no core pinning) |
| [`moonlight.hjson`](configs/profiles/defaults/moonlight.hjson) | `^moonlight(-qt)?$` | `OTHER -15`, `all` | `nice -5` | Inherits `general` (no RT, no core pinning) |
| [`vpn.hjson`](configs/profiles/defaults/vpn.hjson) | `^(sing-box\|xray)$` (`oneshot`) | `OTHER -15`, `all` | `nice -5` | Capped to `OTHER -10` while `game` or `streaming` tags are active |

---

## Real-Time Priority Theory & Safety Guarantees

### Priority Hierarchy (`Consumer > Producer`)

```text
Linux IRQ / driver kernel threads   FIFO 50+    (never exceed with heavy workloads)
  > compositor.max_priority         default 45  (hard limit < 50)
  >= Native compositor (kwin_wayland / Xorg)   RR max(RT) + step          (default +2)
  >  Translation layer (Xwayland / kwin_x11)   RR max(RT) + xwayland_step (default +1)
  >  RT applications                           recommended 1..40          (1..99 allowed with WARN)
```

- **Why `step` (+2) MUST be strictly greater than `xwayland_step` (+1):** `Xwayland` is a translation layer feeding into `kwin_wayland`. Keeping `step > xwayland_step` (enforced by validator) guarantees `Xwayland` can never sit above or equal to the Wayland compositor itself.
- **Why applications are recommended to stay in `1..40` (not hard-blocked):** Higher RT priority numbers do **not** give a process more CPU speed or power — they only define preemption order among already-RT threads. Linux IRQ/driver threads start at `FIFO 50`, so putting heavy workloads above drivers can freeze the entire system. However, because specialized micro-quantum workloads (like PipeWire `FIFO 84`) legitimately use higher RT priorities, `unfairD` allows `1..99` and emits **two independent warnings** instead of hard-blocking:
  1. `rt_above_recommended`: triggered whenever an application sets RT `> 40`.
  2. `compositor_ceiling_exceeded`: triggered whenever a `compositor_boost: true` policy has `priority + compositor.step > compositor.max_priority` (warning that the compositor will cap at `max_priority` and cannot climb `+step` above the app).

### Additional Real-Time Safeguards

* **Strict Live Hot-Swap & Shutdown Order:** Entering RT boosts the compositor (`EnsureBoost`) and raises `RLIMIT_RTTIME` strictly **before** promoting any workload thread. Leaving RT or stopping (`SIGINT`/`SIGTERM`) reverts all RT workloads (`SCHED_OTHER` clearing `SCHED_RESET_ON_FORK` → `setpriority` → `affinity: all`), restores any overridden native threads from their per-TID snapshots, restores `RLIMIT_RTTIME`, and only **then** restores compositor threads from their pre-boost per-TID snapshots.
* **Cold-start RT warm-up (`rt_delay_ms`):** Holds newly launched RT profiles in non-RT `general` (without `SCHED_RESET_ON_FORK`) during initialization so PipeWire/BASS can claim native `FIFO 83` / `RR 2` audio threads without hitting Linux kernel `EPERM` and falling back to `rtkit` (`RR 20`). Already-running processes older than `rt_delay_ms` skip the delay on daemon restart/reload.
* **Automatic `RLIMIT_RTTIME` guard (`prlimit64` + `CAP_SYS_RESOURCE`):** Raises `RLIMIT_RTTIME` (default `"10s"`, supports `0`/`"infinity"`) strictly before RT promotion so `rtkit`/PipeWire's 200ms limit never triggers kernel `SIGKILL` (exit 137), re-checks on rolling resyncs, and restores the original snapshot after RT exit.
* **Per-Profile Native Thread Control (`threads`):** Defaults protect `FIFO >= 50`, `RR >= 2`, and `BATCH` (`category: "native"`, `action: "protect"`). If you explicitly override a native rule (`policy` / `action: "apply"` or `action: "inherit"`), `unfairD` snapshots the original native thread state and restores it on reload back to `protect`, unmatch, or daemon shutdown.
* **Hardcoded self-exclusion:** `unfaird` never touches its own PID/threads.

---

## Automatic `ananicy-cpp` Conflict Avoidance

If `ananicy-cpp` is installed on your system, `unfairD` prevents priority fights **automatically**:

- `unfaird.service` runs `unfaird ananicy sync --config /etc/unfaird/config.hjson --quiet-if-absent` on both `start` (`ExecStartPre=+-`) and `reload` (`ExecReload=+-`), keeping `unfaird daemon` strictly confined under `User=unfaird` and `ProtectSystem=strict`.
- Generates atomic no-op files `/etc/ananicy.d/99-unfaird-<id>.rules` (with `# unfaird-managed: true`) strictly for profiles listed in `enabled_profiles` and managed compositors, reloading `ananicy-cpp` only when files change.
- Hand-written user files in `/etc/ananicy.d/` (lacking `# unfaird-managed: true`) are never modified or deleted.
- Disabling a profile in `enabled_profiles` + `sudo systemctl reload unfaird` (or removing the package via `pacman -Rns unfaird`) automatically prunes its managed `.rules` file.

> **Other conflicting tools:**
> * **`gamemoded` / `gamemodeauto`:** Do not wrap `unfaird`-managed games with `gamemoderun` or `gamemodeauto` — `gamemoded` independently pins CPU cores (`pin_cores`) and conflicts with `unfaird` affinity and Live Hot-Swap.
> * **XWayland clients & Real-Time:** Granting `SCHED_FIFO`/`SCHED_RR` is recommended only for native graphical clients (Wayland client in a Wayland session, or X11 client in an X11 session). For games running via XWayland inside a Wayland session, prefer `SCHED_OTHER nice -20`.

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
