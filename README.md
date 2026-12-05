<div align="center">

# unfairD

**Context-aware, event-driven Linux CPU priority & core-affinity daemon in pure Go (`CGO_ENABLED=0`)**

*Because your rhythm game shouldn't wait in line behind a background JIT compiler.*

🇬🇧 **English** · [🇷🇺 Русский](README.ru.md) · [🇺🇦 Українська](README.uk.md)

[![Go](https://img.shields.io/badge/Go-CGO__ENABLED%3D0-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Platform](https://img.shields.io/badge/Linux-Wayland%20%7C%20X11-FCC624?logo=linux&logoColor=black)](#tested-hardware--planned-targets)
[![Distro](https://img.shields.io/badge/Arch%20%7C%20CachyOS-Native%20PKGBUILD-1793D1?logo=archlinux&logoColor=white)](#quick-install)
[![Scheduler](https://img.shields.io/badge/Recommended-scx__lavd%20(sched__ext)-7B61FF)](#why-unfaird--recommended-scx_lavd-synergy)

</div>

---

**unfairD** (an ironic nod to Linux's *Completely Fair Scheduler*) is a lightweight, hardware-agnostic system daemon that makes **Real-Time (`SCHED_FIFO` / `SCHED_RR`)** safe and effortless on modern Linux desktops and laptops. It combines **0% idle polling** (kernel Netlink `CN_IDX_PROC`), **per-thread isolation**, automatic **Wayland/X11 compositor boosting** (`Consumer > Producer`), seamless **Live Hot-Swap** on power-profile changes (`performance ↔ balanced ↔ power-saver`), and automatic **`ananicy-cpp`** conflict avoidance.

---

## Built for `osu!lazer` — Proven on Live Gameplay

`unfairD` originally started with one concrete goal: squeezing the absolute lowest input latency and smoothest frametimes out of **`osu!lazer` on Linux/Wayland** — where the tablet driver runs in userspace (`HID`/`libusb`) and the `.NET` runtime spawns dozens of heavy background threads (JIT compilation, Satori GC, beatmap loaders, shader compilers).

Instead of blindly throwing all ~60–200 threads of `osu!` into Real-Time (or leaving everything to static `nice`), `unfairD` slices the process per thread in **`performance`** mode:

```text
  Linux IRQ / Drivers      FIFO 50+           (kernel boundary — apps recommended <= 40)
  kwin_wayland / Xorg      RR  max(RT) + 2    (auto-boosted BEFORE app enters RT -> RR 4)
  Xwayland (X11 apps only) RR  max(RT) + 1    (strictly below Wayland -> RR 3; only needed for X11 games, e.g. NVIDIA)
  ├─ osu! input            FIFO 2  [p_cores_phys]  *osu! main, wl_event_thread, HID/libusb (<4% CPU)
  ├─ osu! gameplay         FIFO 1  [p_cores_phys]  Draw, Update, osu!:gdrv0, game Audio, alsa-pipewire
  ├─ osu! gc               OTHER -15 [all]         .NET BGC, .NET Finalizer, Satori GC (NEVER RT!)
  ├─ osu! background       OTHER -5  [all]         ThreadedTaskSch, .NET JIT/TP, osu!:sh0 shaders
  └─ protected_threads     untouched native        PipeWire FIFO 83, BASS Audio RR 2, Mesa BATCH 19
```

### Real-World Benchmark: Stock Linux vs `unfairD`

Measured at 10 Hz during live `osu!lazer` gameplay + rapid `F2` beatmap-switching stress testing on **ASUS Vivobook S 16 (`S3607VA`) / Intel Core 5 210H** (CachyOS, KDE Plasma Wayland, `scx_lavd`, `performance`):

| Thread / Group | Stock Linux (`OTHER 0`, `0-11`, 188s, 163 TIDs) | With `unfairD` (`performance`, 166s + F2 spam, 224 TIDs) | Measured Impact |
| :--- | :--- | :--- | :--- |
| **`* osu!` (SDL / main input)** | `OTHER 0` · `2.57%` · **`4,395` preempts** (`23.3/s`) | **`FIFO 2`** (`p_cores_phys`) · `2.31%` · **`2` preempts** (`0.01/s`) | **~2,200× fewer preemptions** |
| **`wl_event_thread` (Wayland input)** | `OTHER 0` · `2.80%` · **`296` preempts** (`1.6/s`) | **`FIFO 2`** (`p_cores_phys`) · `1.27%` · **`0` preempts** | **0 preemptions** & **-55% CPU** (stays on hot P-cores) |
| **`Update (GameThread)` (timing/physics)** | `OTHER 0` · `45.9%` · **`27,212` preempts** (`144/s`!) | **`FIFO 1`** (`p_cores_phys`) · `40.3%` · **`4,257` preempts** | **~5.6× fewer preemptions** & **-12% CPU** |
| **`Draw (GameThread)` (rendering)** | `OTHER 0` · `64.7%` CPU (SMT/E-core contention) | **`FIFO 1`** (`p_cores_phys`) · `56.1%` CPU | **-13% CPU**, effortless **1000 FPS** |
| **`osu!:gdrv0` (Mesa GPU driver)** | `OTHER 0` · `18.9%` CPU | **`FIFO 1`** (`p_cores_phys`) · `14.8%` CPU | **-22% CPU** on uncontested P-cores |
| **`ThreadedTaskSch` / `.NET JIT` / `TP`** | Equal `OTHER 0` (`110%` bursts competing with game) | `OTHER -5` on `all` (**~19s of `100%` F2 bursts** off P-cores) | **No micro-stutters** on F2 / UI load |
| **`Satori GC Worke` (dynamic pool)** | Equal `OTHER 0` | `OTHER -15` on `all` (**4.2s CPU**, 50% peak, no RT) | Fast GC without stealing P-cores |
| **`PipeWire` (`FF 83`) & `Audio` (`RR 2`)** | Native RT (`0` & `0` preempts) | Protected (`0` & `0` preempts) | Native audio 100% untouched |

### Live CLI Dashboard (`unfaird watch`)

```text
╭─ unfairD 0.1.0  •  LIVE STATUS ──────────────────────────────────────────────────────────────╮
│ Power Plan: ⚡ PERFORMANCE    Time: 21:14:08                                                 │
│ Compositor: wayland  BOOSTED (maxRT=2 → comp RR 4, xway RR 3, 7 TIDs)                        │
│ Active Tags: game, network, rt_sensitive, vpn    Managed: 2    Resyncs: 1                    │
╰──────────────────────────────────────────────────────────────────────────────────────────────╯
╭─ MANAGED PROCESSES (2) ──────────────────────────────────────────────────────────────────────╮
│ PID 3223    sing-box  [vpn] (oneshot)                                                        │
│   Baseline: OTHER nice=-10 affinity=all   Threads: 18  Updated: 18  Protected: 0             │
│   └─ [BASE] default         ×18   OTHER nice=-10 affinity=all                                │
├──────────────────────────────────────────────────────────────────────────────────────────────┤
│ PID 65854   osu!  [osu] (rolling) [RT≤2]                                                     │
│   Baseline: OTHER nice=-5 affinity=all   Threads: 59  Updated: 0  Protected: 4               │
│   ├─ [RULE] input           ×6    FIFO prio=2 affinity=p_cores_phys                          │
│   ├─ [RULE] gameplay        ×12   FIFO prio=1 affinity=p_cores_phys                          │
│   ├─ [RULE] gc              ×1    OTHER nice=-15 affinity=all                                │
│   ├─ [BASE] default         ×36   OTHER nice=-5 affinity=all                                 │
│   ├─ [PROT] batch_workers   ×2    native (BATCH nice=19)                                     │
│   ├─ [PROT] rt_audio_fifo   ×1    native (FIFO 83)                                           │
│   └─ [PROT] rt_audio_rr     ×1    native (RR 2)                                              │
╰──────────────────────────────────────────────────────────────────────────────────────────────╯
```

> **Not just for `osu!`:** The same modular profile engine handles game streaming (**`Sunshine` at `FIFO 3`** strictly above games), heavy multi-threaded games (**`Minecraft` / JVM** at `OTHER -15` across all cores without RT), and background services (**`sing-box` / `xray` VPN** at `OTHER -15` that automatically yields to `-10` whenever a game or stream launches).

---

## Why `unfairD` & Recommended `scx_lavd` Synergy

| Capability | `ananicy-cpp` | `gamemoded` | **`unfairD`** |
| :--- | :---: | :---: | :---: |
| **Idle CPU overhead** | Periodic polling (~15s) | On-demand wrapper | **0% polling** (Netlink `CN_IDX_PROC`) |
| **Power-plan Live Hot-Swap** | No | Static toggle | **Instant D-Bus Hot-Swap** (`perf ↔ bal ↔ saver`) |
| **Safe Real-Time + Compositor Boost** | No | No | **Yes** (`Consumer > Producer` + `RLIMIT_RTTIME` guard) |
| **Per-thread isolation (`thread_rules`)** | Process-wide only | Process-wide only | **Yes** (`input` / `gameplay` / `gc` / `background` / `protected`) |
| **`ananicy-cpp` coexistence** | — | Manual | **Automatic** no-op override sync in `/etc/ananicy.d/` |

> [!TIP]
> **Strongly recommended: run `scx_lavd` (`sched_ext`) alongside `unfairD`**
>
> `unfairD` is intentionally designed as a policy orchestrator **on top of a smart kernel scheduler**. Whenever `unfairD` places background threads (`ThreadedTaskSch`, `.NET JIT`, `Satori GC`, `osu!:sh0` shaders) — or the entire game in `balanced` / `power-saver` — into `SCHED_OTHER` (`nice`) with `affinity: all`, it relies on **`scx_lavd`** to automatically steer those `SCHED_OTHER` tasks onto free physical cores (preferring E-cores or idle P-cores while avoiding RT-occupied cores and preventing `futex` priority inversion). `unfairD` also works on standard `EEVDF`/`BORE`, but `scx_lavd` unlocks its full potential.

---

## Tested Hardware & Planned Targets

`unfairD`'s code is **100% hardware-agnostic** — it never hardcodes CPU numbers and discovers hybrid/SMP topology dynamically from `/sys` (`intel_pmu` → `cpu_capacity` → `smt_asymmetry` / `max_freq` → `homogeneous`). However, real-world tuning and field validation currently cover:

| Status | Hardware / Platform | Stack & Notes |
| :--- | :--- | :--- |
| ✅ **Tested & Tuned** | **ASUS Vivobook S 16 (`S3607VA`)**<br>Intel Core 5 210H (4 P-cores w/ HT + 4 E-cores, Intel iGPU) | **CachyOS Linux**, **KDE Plasma Wayland**, native Wayland **`osu!lazer`**, **`scx_lavd`**, `power-profiles-daemon`, PipeWire. |
| 🧪 **Planned Testing** | **MSI GF76**<br>Intel Core i5-11400H + **NVIDIA RTX 3050 Mobile** (Optimus) | Testing & optimizing **`osu!` in X11 mode on discrete NVIDIA** inside **KDE Plasma Wayland running on Intel iGPU** (Optimus + XWayland stack, where `osu!` on NVIDIA often performs better in X11), plus non-hybrid Intel SMP (`p_cores_phys`). |
| 🗓️ **Planned Support** | **AMD Ryzen (multi-CCD & X3D V-Cache)** | Adding CCD / L3-domain semantic affinity roles (building on existing `l3_domains` sysfs discovery) for multi-chiplet & 3D V-Cache Ryzen CPUs. |
| ⚙️ **Generic Linux** | Any x86_64 Linux CPU (`sysfs` auto-discovery) | Works out of the box via semantic roles (`all`, `p_cores_all`, `p_cores_phys`, `e_cores`); community field reports welcome! |

---

## Architecture & Real-Time Safeguards

```mermaid
flowchart LR
    S["1. Sensors (0% Idle Polling)<br/>Netlink CN_IDX_PROC · D-Bus PowerProfiles<br/>sysfs CPU Topology · Compositor Detector"]
    D["2. Context Dispatcher<br/>General -> Power Plans -> Overrides<br/>3-Phase Live Hot-Swap Barrier"]
    W["3. Per-PID Workers<br/>oneshot / rolling + FORK debounce<br/>rt_delay_ms cold-start warm-up"]
    C["Compositor State Machine<br/>kwin_wayland / Xorg (+2)<br/>Xwayland / kwin_x11 (+1) <= 45"]
    E["4. Enforcer (Per-TID Syscalls)<br/>Strict Delta-Check · RLIMIT_RTTIME Guard<br/>protected_threads -> thread_rules -> baseline"]
    U["5. Control Plane (Unix Socket)<br/>CLI: watch, status, inspect, reload, override<br/>JSON API for future Web UI"]

    S --> D
    D --> W
    D --> C
    W --> E
    C --> E
    U <--> D
```

### Battle-Tested Real-Time Safeguards
1. **Strict Live Hot-Swap & Shutdown Order:** Entering RT boosts the compositor (`EnsureBoost`) and raises `RLIMIT_RTTIME` strictly **before** promoting any workload thread. Leaving RT or stopping (`SIGINT`/`SIGTERM`) reverts all RT/pinned threads (`SCHED_OTHER` clearing `SCHED_RESET_ON_FORK` → `setpriority` → `affinity: all`), restores any overridden `protected_threads` from per-TID snapshots, restores `RLIMIT_RTTIME`, and only **then** restores compositor threads from snapshot.
2. **Cold-Start RT Warm-Up (`rt_delay_ms`):** Holds newly launched RT profiles in non-RT `general` (without `SCHED_RESET_ON_FORK`) for 5s so PipeWire/BASS claim native `FIFO 83` / `RR 2` without hitting Linux kernel `EPERM` and falling back to `rtkit` (`RR 20`). Already-running processes older than `rt_delay_ms` skip the delay on daemon restart/reload.
3. **Automatic `RLIMIT_RTTIME` Guard (`prlimit64` + `CAP_SYS_RESOURCE`):** Raises `RLIMIT_RTTIME` (default `"10s"`, supports `0`/`"infinity"`) strictly before RT promotion so `rtkit`/PipeWire's 200ms limit never kills RT workloads with `SIGKILL` (exit `137`), re-checks on rolling resyncs, and restores the original limit after RT exit.
4. **Two Independent RT Warnings (`1..99` allowed, `< 50` compositor cap):** Applications are never hard-blocked (allowing micro-quantum cases like PipeWire `FIFO 84`), but emit two independent warnings: `rt_above_recommended` (`> 40`, since Linux IRQ/driver threads start at `FIFO 50` and higher numbers add no speed) and `compositor_ceiling_exceeded` (`priority + step > compositor.max_priority`). Validator enforces `compositor.step > compositor.xwayland_step` and `max_priority < 50`.
5. **Hardcoded Self-Exclusion & Systemd Hardening:** Runs as unprivileged user `unfaird` with `ProtectSystem=strict`, `ProtectHome=yes`, `NoNewPrivileges=yes`, and only 5 capabilities (`CAP_SYS_NICE`, `CAP_SYS_RESOURCE`, `CAP_NET_ADMIN`, `CAP_SYS_PTRACE`, `CAP_DAC_READ_SEARCH`).

---

## Quick Install

Install with a single POSIX `sh` command:

```sh
curl -fsSL https://raw.githubusercontent.com/totallynotzahar/unfairD/main/install.sh | sh
```

- **Arch Linux / CachyOS** (auto-detected via `pacman` + `makepkg`): builds and installs `unfaird` as a **native `pacman` package** (`PKGBUILD`), runs Go unit tests during packaging, provisions system user/group `unfaird` and `/run/unfaird`, keeps `/etc/unfaird/config.hjson` backed up (`backup=()`), updates `/etc/unfaird/profiles/defaults/`, never touches `/etc/unfaird/profiles/user/`, adds `$USER` to the `unfaird` group, and enables `unfaird.service` (auto-syncing `/etc/ananicy.d/99-unfaird-*.rules` if `ananicy-cpp` is installed).
- **Other systemd distros**: compiles a static `CGO_ENABLED=0` binary (requires `go`), installs binary/units/default profiles without overwriting user configs, and enables `unfaird.service`.

<details>
<summary><b>Installer flags, local install, and clean uninstall</b></summary>

```sh
# Pass flags through curl | sh:
curl -fsSL https://raw.githubusercontent.com/totallynotzahar/unfairD/main/install.sh | sh -s -- --no-enable

# Local clone install:
git clone https://github.com/totallynotzahar/unfairD.git
cd unfairD
./install.sh

# Arch Makefile helpers:
make arch-install   # Build pacman package, install, enable service
make arch-pkg       # Build .pkg.tar.zst into ./dist/arch/ without installing

# Clean uninstall (Arch / CachyOS — stops service & cleans /etc/ananicy.d/99-unfaird-*.rules):
sudo pacman -Rns unfaird
```
Supported flags for `install.sh`: `--ref <branch|tag>`, `--method <auto|arch|systemd>`, `--pkg-only`, `--no-enable`.

</details>

---

## Everyday CLI Usage

Once your user is in the `unfaird` group (effective after re-login/reboot), IPC commands work **without `sudo`**. All diagnostic/status commands support `--json` and `--no-color`.

```bash
# Live refreshing btop-style monitor (Ctrl+C to exit; pass --pid for live per-thread table)
unfaird watch
unfaird watch --pid "$(pgrep -x 'osu!' | head -n1)" --interval 500ms

# Snapshot dashboard: power plan, compositor boost, active tags, managed procs & thread groups
unfaird status

# Inspect a PID's match, contract resolution trace, and live per-TID table
unfaird inspect 1234 --threads

# Reload HJSON configs + sync /etc/ananicy.d/ overrides (recommended after editing profiles)
sudo systemctl reload unfaird
unfaird reload                     # Instant IPC reload without sudo

# Temporary manual override (governs all non-protected threads of target)
unfaird override --target osu --scheduler OTHER --nice -10 --affinity all
unfaird override --target osu --clear

# Standalone read-only diagnostics (no daemon required)
unfaird topology
unfaird profile list --config /etc/unfaird/config.hjson
unfaird profile show osu --config /etc/unfaird/config.hjson
unfaird dry-run --config /etc/unfaird/config.hjson --power-profile performance --threads
```

---

## Configuration Guide (HJSON · Config v2 + Model 2A)

```text
/etc/unfaird/
├── config.hjson              # Global settings, sensors, compositor ladder, ananicy, enabled_profiles
└── profiles/
    ├── defaults/             # Package-managed templates (updated on upgrade — do not edit here)
    │   ├── osu.hjson
    │   ├── csgo.hjson
    │   ├── sunshine.hjson
    │   ├── minecraft.hjson
    │   ├── moonlight.hjson
    │   └── vpn.hjson
    └── user/                 # Your partial overrides on top of defaults/ AND custom profiles
```

- **Partial overlay & `"default"` inheritance:** Omit any field (or write `"default"`) in `profiles/user/<name>.hjson` to inherit from `profiles/defaults/<name>.hjson`. Even `thread_rules` and `protected_threads` merge partially by `name` (or disable a default rule with `enabled: false`).
- **Graceful fallback:** Invalid individual fields fall back to safe defaults with a structured `WARN` (`invalid_value_fallback`) instead of crashing the daemon.
- **Desktop without `power-profiles-daemon`?** Set `sensors: { power_profiles: { enabled: false } }` in `config.hjson` — every profile and thread rule will run strictly on its `general` policy.

### Semantic Affinity Roles (`unfaird topology`)

| Role | Meaning |
| :--- | :--- |
| `all` | All online logical CPUs |
| `p_cores_all` | All logical CPUs on performance cores (including SMT/HT siblings) |
| `p_cores_phys` | One physical thread per performance core (avoids SMT contention for latency-critical RT) |
| `e_cores` | Efficiency cores on hybrid CPUs (falls back to `all` on homogeneous CPUs) |

### Built-in Default Profiles (`configs/profiles/defaults/`)

| Profile | Match | `general` (`balanced`) | `power-saver` | `performance` / Per-Thread & Context |
| :--- | :--- | :--- | :--- | :--- |
| [`osu.hjson`](configs/profiles/defaults/osu.hjson) | `^osu!$` | bg: `OTHER -5 all`<br>`input`/`gameplay`: `OTHER -20 all`<br>`gc`: `OTHER -15 all` | bg: `nice 0`<br>rules: `nice -5` | `rt_delay_ms: 5000` warm-up, then **`input`** → `FIFO 2 p_cores_phys`, **`gameplay`** → `FIFO 1 p_cores_phys`, **`gc`** → `OTHER -15 all`, shaders/bg → `OTHER -5 all` |
| [`sunshine.hjson`](configs/profiles/defaults/sunshine.hjson) | `^sunshine$` | `OTHER -20`, `all` | `nice -5` | `FIFO 3`, `all`, `compositor_boost: true` (strictly above `osu! input FF 2` & `gameplay FF 1`) |
| [`minecraft.hjson`](configs/profiles/defaults/minecraft.hjson) | `^java$` + MC cmdline | `OTHER -15`, `all` | `nice -5` | Inherits `general` (no RT, no core pinning — lets JVM scale freely) |
| [`moonlight.hjson`](configs/profiles/defaults/moonlight.hjson) | `^moonlight(-qt)?$` | `OTHER -15`, `all` | `nice -5` | Inherits `general` (no RT, no core pinning) |
| [`vpn.hjson`](configs/profiles/defaults/vpn.hjson) | `^(sing-box\|xray)$` | `OTHER -15`, `all` | `nice -5` | `oneshot` worker; auto-capped to `OTHER -10` while `game` or `streaming` is active |

<details>
<summary><b>Example 1: Partially overriding <code>osu</code> in <code>/etc/unfaird/profiles/user/osu.hjson</code></b></summary>

```hjson
{
  rt_delay_ms: 3000
  thread_rules: [
    {
      name: "gameplay"
      power_plans: {
        performance: {
          affinity: "p_cores_all"   # scheduler: FIFO, priority: 1, input, gc, protected_threads inherited
        }
      }
    }
  ]
}
```

</details>

<details>
<summary><b>Example 2: Creating a custom profile with <code>thread_rules</code> + <code>protected_threads</code></b></summary>

Create `/etc/unfaird/profiles/user/mygame.hjson` and add `"mygame"` to `enabled_profiles` in `/etc/unfaird/config.hjson`:

```hjson
{
  name: "mygame"
  description: "My low-latency game"
  priority_order: 90
  tags: ["game"]
  worker_mode: "rolling"
  debounce_ms: 100
  resync_ms: 1000
  rt_delay_ms: 5000

  match: {
    comm_regex: "^mygame$"
    exclude_cmdline_regex: "(updater|crashpad|unfaird)"
  }

  # Baseline policy for all ordinary/background threads of this process
  general: { scheduler: "OTHER", nice: -5, affinity: "all" }
  power_plans: { power-saver: { nice: 0 } }

  # Special tuned thread groups (Model 2A Whitelist; supports match or match_any + main_thread: true)
  thread_rules: [
    {
      name: "input"
      label: "Input & main loop"
      match_any: [
        { main_thread: true }
        { comm_regex: "^(InputThread|wl_event_thread)$" }
      ]
      general: { scheduler: "OTHER", nice: -20, affinity: "all" }
      power_plans: {
        power-saver: { nice: -5 }
        performance: { scheduler: "FIFO", priority: 2, affinity: "p_cores_phys", compositor_boost: true }
      }
    }
  ]
  # Omit `protected_threads` to inherit default native protection (FIFO >= 50, RR >= 2, BATCH).
}
```

</details>

---

## Coexistence with Other Daemons (`ananicy-cpp` & `gamemoded`)

- **`ananicy-cpp` — handled automatically:** `unfaird.service` runs `unfaird ananicy sync --quiet-if-absent` on `start` (`ExecStartPre=+-`) and `reload` (`ExecReload=+-`), atomically generating `/etc/ananicy.d/99-unfaird-*.rules` (marked `# unfaird-managed: true`) strictly for active `enabled_profiles` and managed compositors. Hand-written user rules are never touched, and `pacman -Rns unfaird` cleans up all managed files automatically.
- **`gamemoded` (`gamemoderun` / `gamemodeauto`) — remove from game launch options:**
  > [!WARNING]
  > Do **not** wrap `unfairD`-managed games with `gamemoderun` or `gamemodeauto`. `gamemoded` injects its own scheduling settings and pins CPU cores (`pin_cores`), which directly conflicts with `unfairD`'s semantic `affinity`, per-thread isolation, and Live Hot-Swap revert to `all`. `unfairD` automatically detects `libgamemodeauto.so` (via `/proc/<pid>/maps`, `LD_PRELOAD`, and live wrapper ancestors) and surfaces a `gamemoded_detected` warning in daemon logs, `watch`, `status`, `inspect`, `dry-run`, and `--json`.

---

## Roadmap

- [x] Event-driven core (`Netlink CN_IDX_PROC`, D-Bus `power-profiles-daemon`, `sysfs` topology, 0% idle polling)
- [x] Safe Real-Time with Live Hot-Swap, `Compositor State Machine` (`+2/+1`, cap `< 50`), `RLIMIT_RTTIME` guard, and `rt_delay_ms` warm-up
- [x] Automatic `ananicy-cpp` no-op override sync & native Arch/CachyOS `PKGBUILD` + one-line `install.sh`
- [x] Config v2 (`profiles/{defaults,user}`, `"default"` inheritance, graceful fallback, dual independent RT warnings)
- [x] Model 2A per-thread isolation (`thread_rules` + `protected_threads`, `main_thread`/`match_any`, `osu!` `input FF 2 > gameplay FF 1`) & `btop`-style CLI monitor (`unfaird watch`, `inspect --threads`)
- [ ] **AMD Ryzen multi-CCD / X3D V-Cache support:** semantic CCD / L3-domain affinity roles
- [ ] **NVIDIA Optimus + X11 / XWayland field testing & optimization** (`MSI GF76`: i5-11400H + RTX 3050 Mobile running `osu!` in X11 on NVIDIA inside KDE Plasma Wayland on Intel iGPU) + **smart compositor boost & per-process XWayland detection via `NETLINK_SOCK_DIAG`:** per-profile `wayland: "auto" | "yes" | "no"` (skip boosting `Xwayland` for native Wayland apps) and a toggle to boost `kwin_wayland (RR 2) > Xwayland (RR 1)` even for `SCHED_OTHER` (`nice`) games so `Xwayland` never sits at `nice 0` below a `nice -20` game
- [ ] **Window focus / fullscreen / minimized tracking** via lightweight user-session KWin IPC bridge + `unfocus_delay_ms` debounce
- [ ] **Smart RT Ready Gate (`rt_ready_when`):** fast-path RT entry once native audio threads initialize + slow-path safety cap (`rt_delay_max_ms`)
- [ ] **`input > gameplay` `nice` ladder in `balanced` / `power-saver`** (`-20 > -18` in `balanced`, `-10 > -5` in `power-saver`)
- [ ] **Ownership Ledger for `SCHED_RR >= 2` profiles** without conflicting with stateless `RR >= 2` protection
- [ ] **Built-in sleeping Web UI (`embed.FS` + WebSocket/SSE)** on top of the existing `--json` API & **profile template catalog**

---

## Build & Verification (For Contributors)

```bash
make verify     # go vet, race detector tests (CGO_ENABLED=1), pure-Go tests (CGO_ENABLED=0), static build
make smoke      # read-only smoke checks against live /sys and /proc (no OS mutations)
make arch-pkg   # build native Arch .pkg.tar.zst without installing
```
