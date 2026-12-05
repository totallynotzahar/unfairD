<div align="center">

# unfairD

**Контекстно-залежний подієвий демон керування пріоритетами CPU та прив'язкою до ядер для Linux на чистому Go (`CGO_ENABLED=0`)**

*Бо ритм-гра не повинна стояти в спільній черзі за фоновим JIT-компілятором.*

[🇬🇧 English](README.md) · [🇷🇺 Русский](README.ru.md) · 🇺🇦 **Українська**

[![Go](https://img.shields.io/badge/Go-CGO__ENABLED%3D0-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Platform](https://img.shields.io/badge/Linux-Wayland%20%7C%20X11-FCC624?logo=linux&logoColor=black)](#протестоване-залізо-та-плани-адаптації)
[![Distro](https://img.shields.io/badge/Arch%20%7C%20CachyOS-Native%20PKGBUILD-1793D1?logo=archlinux&logoColor=white)](#швидке-встановлення)
[![Scheduler](https://img.shields.io/badge/Рекомендовано-scx__lavd%20(sched__ext)-7B61FF)](#чому-unfaird-та-синергія-з-scx_lavd)

</div>

---

**unfairD** (іронія над *Completely Fair Scheduler*) — легковагий, залізонезалежний системний демон, який робить **Real-Time (`SCHED_FIFO` / `SCHED_RR`)** безпечним і безшовним на сучасному Linux-десктопі та ноутбуці. Він поєднує **0% фонового полінгу** (ядерний Netlink `CN_IDX_PROC`), **попотокову ізоляцію**, автоматичний **буст композитора Wayland/X11** (`Споживач > Виробник`), миттєвий **Live Hot-Swap** при зміні профілю живлення (`performance ↔ balanced ↔ power-saver`) та автоматичне розмежування зон з **`ananicy-cpp`**.

---

## Початково створювався для `osu!lazer` — підтверджено живими вимірами

Ідея `unfairD` виросла з конкретної задачі: витиснути абсолютний мінімум інпут-лагу та максимально рівний фреймтайм із **`osu!lazer` на Linux/Wayland**, де драйвер графічного планшета працює в userspace (`HID`/`libusb`), а рантайм `.NET` постійно створює десятки важких фонових потоків (JIT-компіляція, Satori GC, завантаження карт із диска, компіляція шейдерів).

Замість того щоб наосліп кидати всі ~60–200 потоків `osu!` у Real-Time (або обмежуватися статичним `nice`), `unfairD` у режимі **`performance`** хірургічно розділяє процес по потоках:

```text
  Ядерні IRQ / драйвери      FIFO 50+           (межа ядра — застосункам не рекомендовано вище 40)
  kwin_wayland / Xorg        RR  max(RT) + 2    (автобуст СТРОГО ДО входу гри в RT -> RR 4)
  Xwayland (лише X11-ігри)   RR  max(RT) + 1    (строго нижче Wayland -> RR 3; потрібен лише для X11, напр. на NVIDIA)
  ├─ osu! input              FIFO 2  [p_cores_phys]  *osu! main, wl_event_thread, HID/libusb (<4% CPU)
  ├─ osu! gameplay           FIFO 1  [p_cores_phys]  Draw, Update, osu!:gdrv0, ігровий Audio, alsa-pipewire
  ├─ osu! gc                 OTHER -15 [all]         .NET BGC, .NET Finalizer, Satori GC (НІКОЛИ в RT!)
  ├─ osu! background         OTHER -5  [all]         ThreadedTaskSch, .NET JIT/TP, шейдери osu!:sh0
  └─ protected_threads       недоторканий натив      PipeWire FIFO 83, BASS Audio RR 2, Mesa BATCH 19
```

### Реальний вимір: чистий Stock Linux (без `unfairD`) vs з `unfairD`

Знято з частотою 10 Гц під час живого геймплею `osu!lazer` + активного спаму `F2` по випадкових картах на **ASUS Vivobook S 16 (`S3607VA`) / Intel Core 5 210H** (CachyOS, KDE Plasma Wayland, `scx_lavd`, `performance`):

| Потік / Група | Stock Linux (`OTHER 0`, `0-11`, 188 с, 163 TID) | З `unfairD` (`performance`, 166 с + F2, 224 TID) | Виміряний профіт |
| :--- | :--- | :--- | :--- |
| **`* osu!` (головний SDL / ввід)** | `OTHER 0` · `2.57%` · **`4 395` витісн.** (`23.3/с`) | **`FIFO 2`** (`p_cores_phys`) · `2.31%` · **`2` витісн.** (`0.01/с`) | Витіснення впали у **~2 200 разів** |
| **`wl_event_thread` (ввід Wayland)** | `OTHER 0` · `2.80%` · **`296` витісн.** (`1.6/с`) | **`FIFO 2`** (`p_cores_phys`) · `1.27%` · **`0` витісн.** | **0 витіснень** і **-55% CPU** (не злітає на E-ядра) |
| **`Update (GameThread)` (таймінг/фізика)** | `OTHER 0` · `45.9%` · **`27 212` витісн.** (`144/с`!) | **`FIFO 1`** (`p_cores_phys`) · `40.3%` · **`4 257` витісн.** | Витіснень менше в **5.6×** і **-12% CPU** |
| **`Draw (GameThread)` (рендер)** | `OTHER 0` · `64.7%` CPU (штовханина на HT/E-ядрах) | **`FIFO 1`** (`p_cores_phys`) · `56.1%` CPU | **-13% CPU**, стабільні **1000 FPS** |
| **`osu!:gdrv0` (GPU-драйвер Mesa)** | `OTHER 0` · `18.9%` CPU | **`FIFO 1`** (`p_cores_phys`) · `14.8%` CPU | **-22% CPU** на чистих фізичних P-ядрах |
| **`ThreadedTaskSch` / `.NET JIT` / `TP`** | Спільний `OTHER 0` (піки `110%` нарівні з грою) | `OTHER -5` на `all` (**~19 с `100%`-спайків F2** поза P-ядрами) | **Жодних мікрофризів** на F2 та в UI |
| **`Satori GC Worke` (динаміч. пул)** | Спільний `OTHER 0` | `OTHER -15` на `all` (**4.2 с CPU**, пік 50%, без RT) | Швидкий GC без захоплення P-ядер |
| **`PipeWire` (`FF 83`) та `Audio` (`RR 2`)** | Нативний RT (`0` та `0` витіснень) | Захищені (`0` та `0` витіснень) | Нативний звук 100% недоторканий |

### Живий CLI-дашборд (`unfaird watch`)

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

> **Не лише для `osu!`:** той самий модульний рушій профілів працює для стрімінгу (**`Sunshine` на `FIFO 3`** строго вище ігор), важких багатопотокових ігор (**`Minecraft` / JVM** на `OTHER -15` на всіх ядрах без RT) та фонових сервісів (**VPN `sing-box` / `xray`** на `OTHER -15`, який сам поступається до `-10` під час гри або стріму).

---

## Чому `unfairD` та синергія з `scx_lavd`

| Можливість | `ananicy-cpp` | `gamemoded` | **`unfairD`** |
| :--- | :---: | :---: | :---: |
| **Навантаження у простої** | Періодичний полінг (~15 с) | Обгортка при запуску | **0% полінгу** (Netlink `CN_IDX_PROC`) |
| **Live Hot-Swap за планом живлення** | Ні | Статичний прапорець | **Миттєво через D-Bus** (`perf ↔ bal ↔ saver`) |
| **Безпечний RT + буст композитора** | Ні | Ні | **Так** (`Consumer > Producer` + `RLIMIT_RTTIME`) |
| **Попотокове розділення (`thread_rules`)** | Лише весь процес | Лише весь процес | **Так** (`input` / `gameplay` / `gc` / `background` / `protected`) |
| **Співіснування з `ananicy-cpp`** | — | Вручну | **Автоматична** синхронізація `/etc/ananicy.d/` |

> [!TIP]
> **Дуже бажано використовувати разом із `scx_lavd` (`sched_ext`)**
>
> `unfairD` спроєктовано як оркестратор політик **поверх розумного системного планувальника**. Коли демон скидає фонові потоки (`ThreadedTaskSch`, `.NET JIT`, `Satori GC`, шейдери `osu!:sh0`) або всю гру в `balanced` / `power-saver` у звичайний `SCHED_OTHER` (`nice`) із маскою `affinity: all`, розрахунок спирається саме на те, що **`scx_lavd`** сам грамотно розкладе ці задачі по вільних фізичних ядрах (минаючи зайняті RT-потоками P-ядра, враховуючи P/E-кластери й уникаючи інверсії пріоритетів на `futex`). На стандартному `EEVDF`/`BORE` демон також працює, але з `scx_lavd` розкривається на повну.

---

## Протестоване залізо та плани адаптації

Кодова база `unfairD` **повністю залізонезалежна** — номери CPU ніде не захардкожені, топологія кристала зчитується динамічно з `/sys` (`intel_pmu` → `cpu_capacity` → `smt_asymmetry` / `max_freq` → `homogeneous`). При цьому на практиці тестування й адаптація наразі виглядають так:

| Статус | Залізо / Платформа | Стек і подробиці |
| :--- | :--- | :--- |
| ✅ **Протестовано й налаштовано** | **ASUS Vivobook S 16 (`S3607VA`)**<br>Intel Core 5 210H (4 P-ядра з HT + 4 E-ядра, вбудована Intel) | **CachyOS Linux**, **KDE Plasma Wayland**, нативний Wayland-клієнт **`osu!lazer`**, **`scx_lavd`**, `power-profiles-daemon`, PipeWire. |
| 🧪 **У найближчих тестах** | **MSI GF76**<br>Intel Core i5-11400H + **NVIDIA RTX 3050 Mobile** (Optimus) | Тестування та оптимізація зв'язки **`osu!` у режимі X11 на дискретній NVIDIA** всередині **KDE Plasma Wayland на вбудованій Intel** (гібридна графіка Optimus + XWayland, оскільки на Linux `osu!` на NVIDIA часто працює краще в режимі X11), а також класичний SMP Intel (`p_cores_phys`). |
| 🗓️ **Заплановано** | **AMD Ryzen (багаточиплетні CCD та X3D V-Cache)** | Повноцінна адаптація та семантичні ролі для L3/CCD-доменів (поверх уже реалізованого виявлення `l3_domains` із `sysfs`). |
| ⚙️ **Інші x86_64 CPU** | Будь-який x86_64 Linux (`sysfs` автодетект) | Запускається й працює через семантичні ролі (`all`, `p_cores_all`, `p_cores_phys`, `e_cores`), польові відгуки вітаються! |

---

## Архітектура та запобіжники Real-Time

```mermaid
flowchart LR
    S["1. Сенсори (0% полінгу)<br/>Netlink CN_IDX_PROC · D-Bus PowerProfiles<br/>Топологія sysfs · Детектор композитора"]
    D["2. Контекстний диспетчер<br/>General -> Power Plans -> Overrides<br/>3-фазний бар'єр Live Hot-Swap"]
    W["3. Воркери (1 PID = 1 горутина)<br/>oneshot / rolling + FORK debounce<br/>Прогрів rt_delay_ms на старті"]
    C["Машина станів композитора<br/>kwin_wayland / Xorg (+2)<br/>Xwayland / kwin_x11 (+1) <= 45"]
    E["4. Енфорсер (per-TID сисколи)<br/>Strict Delta-Check · RLIMIT_RTTIME Guard<br/>protected_threads -> thread_rules -> baseline"]
    U["5. Площина керування (Unix-сокет)<br/>CLI: watch, status, inspect, reload, override<br/>JSON API для майбутнього Web UI"]

    S --> D
    D --> W
    D --> C
    W --> E
    C --> E
    U <--> D
```

### Перевірені в бою запобіжники
1. **Жорсткий порядок Live Hot-Swap і `SIGINT`/`SIGTERM`:** вхід у RT спершу бустить композитор (`EnsureBoost`) і підіймає `RLIMIT_RTTIME`, і лише потім переводить потоки цілі в RT. Вихід із RT або зупинка демона спершу синхронно відкочує всі RT/pinned потоки (`SCHED_OTHER` зі зняттям `SCHED_RESET_ON_FORK` → `setpriority` → `affinity: all`), відновлює перевизначені `protected_threads` за per-TID знімками, повертає `RLIMIT_RTTIME`, і лише **після** цього відкочує композитор.
2. **Прогрів на холодному старті (`rt_delay_ms`):** тримає новий RT-процес 5 секунд у не-RT `general` (без `SCHED_RESET_ON_FORK`), щоб PipeWire/BASS спокійно отримали нативні `FIFO 83` / `RR 2`, не ловлячи `EPERM` від ядра і fallback на `rtkit` (`RR 20`). Процеси, які вже працюють довше за `rt_delay_ms`, пропускають затримку при рестарті/`reload`.
3. **Захист від `RLIMIT_RTTIME` (`prlimit64` + `CAP_SYS_RESOURCE`):** підіймає `RLIMIT_RTTIME` (за замовчуванням `"10s"`, підтримує `0`/`"infinity"`) до входу в RT, щоб ліміт `rtkit`/PipeWire (`200ms`) не вбивав процес сигналом `SIGKILL` (exit `137`), перевіряє дельту на `resync` і відновлює вихідний ліміт після виходу з RT.
4. **Два незалежні RT-попередження (`1..99` дозволено, стеля композитора `< 50`):** застосункам не ставиться жорстке блокування (задля мікроквантових задач на кшталт PipeWire `FF 84`), але видаються два окремі `WARN`: `rt_above_recommended` (`> 40` — драйвери/IRQ ядра починаються з `FIFO 50`, а вище число не додає «потужності») та `compositor_ceiling_exceeded` (`priority + step > compositor.max_priority`). Валідатор гарантує `step > xwayland_step` і `max_priority < 50`.
5. **Самозахист та ізоляція `systemd`:** працює від безправного користувача `unfaird` (`ProtectSystem=strict`, `ProtectHome=yes`, `NoNewPrivileges=yes`) лише з 5 точковими capability (`CAP_SYS_NICE`, `CAP_SYS_RESOURCE`, `CAP_NET_ADMIN`, `CAP_SYS_PTRACE`, `CAP_DAC_READ_SEARCH`).

---

## Швидке встановлення

Встановлення однією командою (POSIX `sh`):

```sh
curl -fsSL https://raw.githubusercontent.com/totallynotzahar/unfairD/main/install.sh | sh
```

- **Arch Linux / CachyOS** (визначається автоматично через `pacman` + `makepkg`): збирає і встановлює `unfaird` як **нативний пакунок `pacman`** (`PKGBUILD`), проганяє Go-тести під час збірки, створює користувача/групу `unfaird` і `/run/unfaird`, захищає `/etc/unfaird/config.hjson` через `backup=()`, оновлює шаблони `/etc/unfaird/profiles/defaults/`, ніколи не чіпає `/etc/unfaird/profiles/user/`, додає `$USER` до групи `unfaird` і запускає `unfaird.service` (автоматично створюючи `/etc/ananicy.d/99-unfaird-*.rules`, якщо встановлений `ananicy-cpp`).
- **Інші systemd-дистрибутиви:** компілює статичний бінарник `CGO_ENABLED=0` (потрібен `go`), встановлює юніти та дефолтні профілі без перезапису користувацьких конфігів і запускає `unfaird.service`.

<details>
<summary><b>Прапорці інсталятора, локальне встановлення та чисте видалення</b></summary>

```sh
# Передати прапорці при запуску через curl | sh:
curl -fsSL https://raw.githubusercontent.com/totallynotzahar/unfairD/main/install.sh | sh -s -- --no-enable

# Встановлення з локального клону:
git clone https://github.com/totallynotzahar/unfairD.git
cd unfairD
./install.sh

# Помічники Makefile для Arch:
make arch-install   # Зібрати pacman-пакунок, встановити, увімкнути сервіс
make arch-pkg       # Лише зібрати .pkg.tar.zst у ./dist/arch/ без встановлення

# Повне чисте видалення (Arch / CachyOS — зупиняє сервіс і чистить /etc/ananicy.d/99-unfaird-*.rules):
sudo pacman -Rns unfaird
```
Підтримувані прапорці `install.sh`: `--ref <branch|tag>`, `--method <auto|arch|systemd>`, `--pkg-only`, `--no-enable`.

</details>

---

## Щоденне використання (CLI)

Після перелогіну/перезавантаження (щоб підхопилася група `unfaird`) усі IPC-команди працюють **без `sudo`**. Усі команди діагностики підтримують `--json` і `--no-color`.

```bash
# Живий монітор у стилі btop (вихід по Ctrl+C; з --pid — жива попотокова таблиця)
unfaird watch
unfaird watch --pid "$(pgrep -x 'osu!' | head -n1)" --interval 500ms

# Разовий дашборд: план живлення, буст композитора, теги, процеси та розбивка за групами потоків
unfaird status

# Детальна інспекція PID: трасування рішення та жива таблиця кожного TID
unfaird inspect 1234 --threads

# Перезавантаження конфігів HJSON + синхронізація /etc/ananicy.d/ (після редагування профілів)
sudo systemctl reload unfaird
unfaird reload                     # Миттєве перезавантаження через IPC без sudo

# Тимчасовий ручний override (перекриває всі незахищені потоки цілі)
unfaird override --target osu --scheduler OTHER --nice -10 --affinity all
unfaird override --target osu --clear

# Автономні read-only команди (демон не потрібен)
unfaird topology
unfaird profile list --config /etc/unfaird/config.hjson
unfaird profile show osu --config /etc/unfaird/config.hjson
unfaird dry-run --config /etc/unfaird/config.hjson --power-profile performance --threads
```

---

## Налаштування конфігів (HJSON · Config v2 + Модель 2A)

```text
/etc/unfaird/
├── config.hjson              # Глобальні налаштування, сенсори, композитор, ananicy, enabled_profiles
└── profiles/
    ├── defaults/             # Шаблони від пакунка (оновлюються при апгрейді — не редагувати напряму)
    │   ├── osu.hjson
    │   ├── csgo.hjson
    │   ├── sunshine.hjson
    │   ├── minecraft.hjson
    │   ├── moonlight.hjson
    │   └── vpn.hjson
    └── user/                 # Твої часткові оверрайди поверх defaults/ та власні профілі
```

- **Наслідування `"default"` і часткові оверрайди:** будь-яке пропущене поле (або явно вказане `"default"`) у `profiles/user/<name>.hjson` наслідується з `profiles/defaults/<name>.hjson`. Елементи `thread_rules` і `protected_threads` зливаються за `name` (а вимкнути дефолтну групу можна одним рядком `enabled: false`).
- **Graceful fallback:** одрук або невалідне значення окремого поля не «роняє» демон — поле відкочується до безпечного дефолту зі структурованим `WARN` (`invalid_value_fallback`).
- **Десктоп без `power-profiles-daemon`?** Вистав `sensors: { power_profiles: { enabled: false } }` у `config.hjson` — усі профілі та `thread_rules` працюватимуть строго за своєю політикою `general`.

### Семантичні ролі ядер (`unfaird topology`)

| Роль | Значення |
| :--- | :--- |
| `all` | Усі доступні логічні CPU |
| `p_cores_all` | Усі логічні потоки продуктивних P-ядер (разом із SMT/HT) |
| `p_cores_phys` | По одному фізичному потоку на кожне P-ядро (без HT-конкуренції для RT) |
| `e_cores` | Енергоефективні E-ядра на гібридних CPU (на однорідних відкочується в `all`) |

### Вбудовані профілі (`configs/profiles/defaults/`)

| Профіль | Матчінг | `general` (`balanced`) | `power-saver` | `performance` / Потоки й контекст |
| :--- | :--- | :--- | :--- | :--- |
| [`osu.hjson`](configs/profiles/defaults/osu.hjson) | `^osu!$` | фон: `OTHER -5 all`<br>`input`/`gameplay`: `OTHER -20 all`<br>`gc`: `OTHER -15 all` | фон: `nice 0`<br>групи: `nice -5` | `rt_delay_ms: 5000` прогрів, далі **`input`** → `FIFO 2 p_cores_phys`, **`gameplay`** → `FIFO 1 p_cores_phys`, **`gc`** → `OTHER -15 all`, шейдери/фон → `OTHER -5 all` |
| [`sunshine.hjson`](configs/profiles/defaults/sunshine.hjson) | `^sunshine$` | `OTHER -20`, `all` | `nice -5` | `FIFO 3`, `all`, `compositor_boost: true` (строго вище `osu! input FF 2` та `gameplay FF 1`) |
| [`minecraft.hjson`](configs/profiles/defaults/minecraft.hjson) | `^java$` + MC cmdline | `OTHER -15`, `all` | `nice -5` | Наслідує `general` (без RT і прив'язки ядер — JVM масштабується вільно) |
| [`moonlight.hjson`](configs/profiles/defaults/moonlight.hjson) | `^moonlight(-qt)?$` | `OTHER -15`, `all` | `nice -5` | Наслідує `general` (без RT і прив'язки ядер) |
| [`vpn.hjson`](configs/profiles/defaults/vpn.hjson) | `^(sing-box\|xray)$` | `OTHER -15`, `all` | `nice -5` | `oneshot`-воркер; автоматично поступається до `OTHER -10`, поки активні `game`/`streaming` |

<details>
<summary><b>Приклад 1: Частковий оверрайд <code>osu</code> у <code>/etc/unfaird/profiles/user/osu.hjson</code></b></summary>

```hjson
{
  rt_delay_ms: 3000
  thread_rules: [
    {
      name: "gameplay"
      power_plans: {
        performance: {
          affinity: "p_cores_all"   # scheduler: FIFO, priority: 1, input, gc і protected_threads наслідуються
        }
      }
    }
  ]
}
```

</details>

<details>
<summary><b>Приклад 2: Створення власного профілю з <code>thread_rules</code> + <code>protected_threads</code></b></summary>

Створи `/etc/unfaird/profiles/user/mygame.hjson` і додай `"mygame"` до `enabled_profiles` всередині `/etc/unfaird/config.hjson`:

```hjson
{
  name: "mygame"
  description: "Моя динамічна гра"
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

  # Базова політика для всіх звичайних/фонових потоків процесу
  general: { scheduler: "OTHER", nice: -5, affinity: "all" }
  power_plans: { power-saver: { nice: 0 } }

  # Особливі групи потоків (Модель 2A Whitelist; підтримує match або match_any + main_thread: true)
  thread_rules: [
    {
      name: "input"
      label: "Ввід і головний цикл"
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
  # Якщо пропустити `protected_threads`, автоматично підтягнеться захист нативних потоків (FIFO >= 50, RR >= 2, BATCH).
}
```

</details>

---

## Сумісність з іншими демонами (`ananicy-cpp` та `gamemoded`)

- **`ananicy-cpp` — конфлікт вирішується автоматично:** `unfaird.service` на `start` (`ExecStartPre=+-`) і `reload` (`ExecReload=+-`) запускає `unfaird ananicy sync --quiet-if-absent` й атомарно генерує no-op файли `/etc/ananicy.d/99-unfaird-*.rules` (з маркером `# unfaird-managed: true`) строго для активних `enabled_profiles` і композиторів. Ручні правила користувача не чіпаються ніколи, а `pacman -Rns unfaird` чисто видаляє всі створені файли.
- **`gamemoded` (`gamemoderun` / `gamemodeauto`) — рекомендовано прибрати з параметрів запуску ігор:**
  > [!WARNING]
  > **Прибери `gamemoderun` / `gamemodeauto`** із параметрів запуску ігор, якими керує `unfairD`. `gamemoded` підставляє власні налаштування планувальника й примусово прив'язує ядра (`pin_cores`), що заважає `unfairD` керувати `affinity`, попотоковою ізоляцією та Live Hot-Swap відкотом до `all`. `unfairD` автоматично виявляє `libgamemodeauto.so` (через `/proc/<pid>/maps`, `LD_PRELOAD` та живих батьківських обгорток) і показує попередження `gamemoded_detected` у логах демона, `watch`, `status`, `inspect`, `dry-run` та `--json`.

---

## Дорожня карта (Roadmap)

- [x] Подієве ядро (`Netlink CN_IDX_PROC`, D-Bus `power-profiles-daemon`, топологія `sysfs`, 0% полінгу у простої)
- [x] Безпечний Real-Time із Live Hot-Swap, `Compositor State Machine` (`+2/+1`, стеля `< 50`), захистом `RLIMIT_RTTIME` і прогрівом `rt_delay_ms`
- [x] Автоматичні оверрайди `ananicy-cpp`, нативний Arch/CachyOS `PKGBUILD` та однорядковий `install.sh`
- [x] Config v2 (`profiles/{defaults,user}`, наслідування `"default"`, graceful fallback, два незалежні RT-попередження)
- [x] Попотокове розділення Моделі 2A (`thread_rules` + `protected_threads`, `main_thread`/`match_any`, `osu!` `input FF 2 > gameplay FF 1`) та CLI-монітор у стилі `btop` (`unfaird watch`, `inspect --threads`)
- [ ] **Підтримка AMD Ryzen (multi-CCD / X3D V-Cache):** семантичні ролі під CCD / L3-домени
- [ ] **Тестування й оптимізація NVIDIA Optimus + X11 / XWayland** (**MSI GF76**: Intel i5-11400H + RTX 3050 Mobile, запуск `osu!` у режимі X11 на NVIDIA всередині KDE Plasma Wayland на вбудованій Intel) + **прокачка бусту композитора й per-process детекція XWayland через `NETLINK_SOCK_DIAG`:** поле профілю `wayland: "auto" | "yes" | "no"` (відмова від бусту `Xwayland` для нативних Wayland-застосунків) та перемикач бусту `kwin_wayland (RR 2) > Xwayland (RR 1)` навіть для `SCHED_OTHER` (`nice`) ігор, щоб `Xwayland` не сидів на `nice 0` нижче гри з `nice -20`
- [ ] **Трекінг фокуса вікна, fullscreen і згорнутого стану** через легкий user-міст KWin → IPC-сокет + антидребезг `unfocus_delay_ms`
- [ ] **Розумний гейт готовності до RT (`rt_ready_when`):** швидкий вхід у RT одразу після появи нативних аудіопотоків + страхувальний таймаут `rt_delay_max_ms`
- [ ] **Драбинка `input > gameplay` по `nice` у `balanced` / `power-saver`** (`-20 > -18` у `balanced`, `-10 > -5` у `power-saver`)
- [ ] **Ownership Ledger для профілів із `SCHED_RR >= 2`** без конфлікту зі stateless-захистом `RR >= 2`
- [ ] **Вбудований «сплячий» Web UI (`embed.FS` + WebSocket/SSE)** поверх готового `--json` API та **каталог шаблонів профілів**

---

## Збірка та перевірка (для розробників)

```bash
make verify     # go vet, тести з -race (CGO_ENABLED=1), pure-Go тести (CGO_ENABLED=0), статична збірка
make smoke      # read-only перевірка на живих /sys та /proc (нічого не змінює в ОС)
make arch-pkg   # збірка нативного Arch-пакунка .pkg.tar.zst без встановлення
```
