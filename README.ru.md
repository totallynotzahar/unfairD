<div align="center">

# unfairD

**Контекстно-зависимый событийный демон управления приоритетами CPU и привязкой к ядрам для Linux на чистом Go (`CGO_ENABLED=0`)**

*Потому что ритм-игра не должна стоять в общей очереди за фоновым JIT-компилятором.*

[🇬🇧 English](README.md) · 🇷🇺 **Русский** · [🇺🇦 Українська](README.uk.md)

[![Go](https://img.shields.io/badge/Go-CGO__ENABLED%3D0-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Platform](https://img.shields.io/badge/Linux-Wayland%20%7C%20X11-FCC624?logo=linux&logoColor=black)](#протестированное-железо-и-планы-адаптации)
[![Distro](https://img.shields.io/badge/Arch%20%7C%20CachyOS-Native%20PKGBUILD-1793D1?logo=archlinux&logoColor=white)](#быстрая-установка)
[![Scheduler](https://img.shields.io/badge/Рекомендуется-scx__lavd%20(sched__ext)-7B61FF)](#почему-unfaird-и-синергия-с-scx_lavd)

</div>

---

**unfairD** (ирония над *Completely Fair Scheduler*) — легковесный, железонезависимый системный демон, который делает **Real-Time (`SCHED_FIFO` / `SCHED_RR`)** безопасным и бесшовным на современном Linux-десктопе и ноутбуке. Он объединяет **0% фонового поллинга** (ядерный Netlink `CN_IDX_PROC`), **попотоковую изоляцию**, автоматический **буст композитора Wayland/X11** (`Потребитель > Производитель`), мгновенный **Live Hot-Swap** при смене профиля питания (`performance ↔ balanced ↔ power-saver`) и автоматическое разграничение зон с **`ananicy-cpp`**.

---

## Изначально строился для `osu!lazer` — подтверждено живыми замерами

Идея `unfairD` выросла из конкретной задачи: выжать абсолютный минимум инпутлага и максимально ровный фреймтайм из **`osu!lazer` на Linux/Wayland**, где драйвер графического планшета работает в userspace (`HID`/`libusb`), а рантайм `.NET` постоянно спавнит десятки тяжёлых фоновых потоков (JIT-компиляция, Satori GC, загрузка карт с диска, компиляция шейдеров).

Вместо того чтобы вслепую кидать все ~60–200 потоков `osu!` в Real-Time (или ограничиваться статичным `nice`), `unfairD` в режиме **`performance`** хирургически разделяет процесс по потокам:

```text
  Ядерные IRQ / драйверы      FIFO 50+           (граница ядра — приложениям не рекомендуется выше 40)
  kwin_wayland / Xorg         RR  max(RT) + 2    (автобуст СТРОГО ДО входа игры в RT -> RR 4)
  Xwayland (только X11-игры)  RR  max(RT) + 1    (строго ниже Wayland -> RR 3; нужен лишь для X11, напр. на NVIDIA)
  ├─ osu! input               FIFO 2  [p_cores_phys]  *osu! main, wl_event_thread, HID/libusb (<4% CPU)
  ├─ osu! gameplay            FIFO 1  [p_cores_phys]  Draw, Update, osu!:gdrv0, игровой Audio, alsa-pipewire
  ├─ osu! gc                  OTHER -15 [all]         .NET BGC, .NET Finalizer, Satori GC (НИКОГДА в RT!)
  ├─ osu! background          OTHER -5  [all]         ThreadedTaskSch, .NET JIT/TP, шейдеры osu!:sh0
  └─ protected_threads        нетронутый натив        PipeWire FIFO 83, BASS Audio RR 2, Mesa BATCH 19
```

### Реальный замер: чистый Stock Linux (без `unfairD`) vs с `unfairD`

Снято с частотой 10 Гц во время живого геймплея `osu!lazer` + активного спама `F2` по случайным картам на **ASUS Vivobook S 16 (`S3607VA`) / Intel Core 5 210H** (CachyOS, KDE Plasma Wayland, `scx_lavd`, `performance`):

| Поток / Группа | Stock Linux (`OTHER 0`, `0-11`, 188 с, 163 TID) | С `unfairD` (`performance`, 166 с + F2, 224 TID) | Измеренный профит |
| :--- | :--- | :--- | :--- |
| **`* osu!` (главный SDL / ввод)** | `OTHER 0` · `2.57%` · **`4 395` вытесн.** (`23.3/с`) | **`FIFO 2`** (`p_cores_phys`) · `2.31%` · **`2` вытесн.** (`0.01/с`) | Вытеснения упали в **~2 200 раз** |
| **`wl_event_thread` (ввод Wayland)** | `OTHER 0` · `2.80%` · **`296` вытесн.** (`1.6/с`) | **`FIFO 2`** (`p_cores_phys`) · `1.27%` · **`0` вытесн.** | **0 вытеснений** и **-55% CPU** (не улетает на E-ядра) |
| **`Update (GameThread)` (тайминг/физика)** | `OTHER 0` · `45.9%` · **`27 212` вытесн.** (`144/с`!) | **`FIFO 1`** (`p_cores_phys`) · `40.3%` · **`4 257` вытесн.** | Вытеснений меньше в **5.6×** и **-12% CPU** |
| **`Draw (GameThread)` (рендер)** | `OTHER 0` · `64.7%` CPU (толкотня на HT/E-ядрах) | **`FIFO 1`** (`p_cores_phys`) · `56.1%` CPU | **-13% CPU**, стабильные **1000 FPS** |
| **`osu!:gdrv0` (GPU-драйвер Mesa)** | `OTHER 0` · `18.9%` CPU | **`FIFO 1`** (`p_cores_phys`) · `14.8%` CPU | **-22% CPU** на чистых физических P-ядрах |
| **`ThreadedTaskSch` / `.NET JIT` / `TP`** | Общий `OTHER 0` (пики `110%` наравне с игрой) | `OTHER -5` на `all` (**~19 с `100%`-спайков F2** вне P-ядер) | **Нет подфризов** при F2 и открытии UI |
| **`Satori GC Worke` (динамич. пул)** | Общий `OTHER 0` | `OTHER -15` на `all` (**4.2 с CPU**, пик 50%, без RT) | Быстрый GC без захвата P-ядер |
| **`PipeWire` (`FF 83`) и `Audio` (`RR 2`)** | Нативный RT (`0` и `0` вытеснений) | Защищены (`0` и `0` вытеснений) | Нативный звук 100% нетронут |

### Живой CLI-дашборд (`unfaird watch`)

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

> **Не только для `osu!`:** тот же модульный движок профилей работает для стриминга (**`Sunshine` на `FIFO 3`** строго выше игр), тяжёлых многопоточных игр (**`Minecraft` / JVM** на `OTHER -15` на всех ядрах без RT) и фоновых сервисов (**VPN `sing-box` / `xray`** на `OTHER -15`, который сам уступает до `-10` при запуске игры или стрима).

---

## Почему `unfairD` и синергия с `scx_lavd`

| Возможность | `ananicy-cpp` | `gamemoded` | **`unfairD`** |
| :--- | :---: | :---: | :---: |
| **Нагрузка в простое** | Периодический поллинг (~15 с) | Обёртка при запуске | **0% поллинга** (Netlink `CN_IDX_PROC`) |
| **Live Hot-Swap по плану питания** | Нет | Статический флаг | **Мгновенно по D-Bus** (`perf ↔ bal ↔ saver`) |
| **Безопасный RT + буст композитора** | Нет | Нет | **Да** (`Consumer > Producer` + `RLIMIT_RTTIME`) |
| **Попотоковое разделение (`thread_rules`)** | Только весь процесс | Только весь процесс | **Да** (`input` / `gameplay` / `gc` / `background` / `protected`) |
| **Дружба с `ananicy-cpp`** | — | Руками | **Автоматическая** синхронизация `/etc/ananicy.d/` |

> [!TIP]
> **Очень желательно использовать вместе с `scx_lavd` (`sched_ext`)**
>
> `unfairD` спроектирован как оркестратор политик **поверх умного системного планировщика**. Когда демон сбрасывает фоновые потоки (`ThreadedTaskSch`, `.NET JIT`, `Satori GC`, шейдеры `osu!:sh0`) или всю игру в `balanced` / `power-saver` в обычный `SCHED_OTHER` (`nice`) с маской `affinity: all`, расчёт строится именно на то, что **`scx_lavd`** сам грамотно разложит эти задачи по свободным физическим ядрам (обходя занятые RT-потоками P-ядра, учитывая P/E-кластеры и избегая инверсии приоритетов на `futex`). На обычном `EEVDF`/`BORE` демон тоже работает, но с `scx_lavd` раскрывается полностью.

---

## Протестированное железо и планы адаптации

Кодовая база `unfairD` **полностью железонезависима** — номера CPU нигде не захардкожены, топология кристалла считывается динамически из `/sys` (`intel_pmu` → `cpu_capacity` → `smt_asymmetry` / `max_freq` → `homogeneous`). При этом на практике тестирование и адаптация сейчас выглядят так:

| Статус | Железо / Платформа | Стек и подробности |
| :--- | :--- | :--- |
| ✅ **Протестировано и оттюнено** | **ASUS Vivobook S 16 (`S3607VA`)**<br>Intel Core 5 210H (4 P-ядра с HT + 4 E-ядра, встройка Intel) | **CachyOS Linux**, **KDE Plasma Wayland**, нативный Wayland-клиент **`osu!lazer`**, **`scx_lavd`**, `power-profiles-daemon`, PipeWire. |
| 🧪 **В ближайших тестах** | **MSI GF76**<br>Intel Core i5-11400H + **NVIDIA RTX 3050 Mobile** (Optimus) | Тестирование и оптимизация связки **`osu!` в режиме X11 на дискретной NVIDIA** внутри **KDE Plasma Wayland на встройке Intel** (гибридная графика Optimus + XWayland, т.к. на Linux `osu!` на NVIDIA часто работает лучше в режиме X11), а также классический SMP Intel (`p_cores_phys`). |
| 🗓️ **Запланировано** | **AMD Ryzen (многочиплетные CCD и X3D V-Cache)** | Полноценная адаптация и семантические роли для L3/CCD-доменов (поверх уже работающего обнаружения `l3_domains` из `sysfs`). |
| ⚙️ **Остальные x86_64 CPU** | Любой x86_64 Linux (`sysfs` автодетект) | Запускается и работает через семантические роли (`all`, `p_cores_all`, `p_cores_phys`, `e_cores`), приветствуются полевые отчёты! |

---

## Архитектура и предохранители Real-Time

```mermaid
flowchart LR
    S["1. Сенсоры (0% поллинга)<br/>Netlink CN_IDX_PROC · D-Bus PowerProfiles<br/>Топология sysfs · Детектор композитора"]
    D["2. Контекстный диспетчер<br/>General -> Power Plans -> Overrides<br/>3-фазный барьер Live Hot-Swap"]
    W["3. Воркеры (1 PID = 1 горутина)<br/>oneshot / rolling + FORK debounce<br/>Прогрев rt_delay_ms на старте"]
    C["Машина состояний композитора<br/>kwin_wayland / Xorg (+2)<br/>Xwayland / kwin_x11 (+1) <= 45"]
    E["4. Энфорсер (per-TID сисколлы)<br/>Strict Delta-Check · RLIMIT_RTTIME Guard<br/>protected_threads -> thread_rules -> baseline"]
    U["5. Плоскость управления (Unix-сокет)<br/>CLI: watch, status, inspect, reload, override<br/>JSON API под будущий Web UI"]

    S --> D
    D --> W
    D --> C
    W --> E
    C --> E
    U <--> D
```

### Проверенные в бою предохранители
1. **Жёсткий порядок Live Hot-Swap и `SIGINT`/`SIGTERM`:** вход в RT сначала бустит композитор (`EnsureBoost`) и поднимает `RLIMIT_RTTIME`, и лишь затем переводит потоки цели в RT. Выход из RT или остановка демона сначала синхронно откатывает все RT/pinned потоки (`SCHED_OTHER` со снятием `SCHED_RESET_ON_FORK` → `setpriority` → `affinity: all`), восстанавливает переопределённые `protected_threads` по per-TID снимкам, возвращает `RLIMIT_RTTIME`, и только **после** этого откатывает композитор.
2. **Прогрев на холодном старте (`rt_delay_ms`):** держит новый RT-процесс 5 секунд в не-RT `general` (без `SCHED_RESET_ON_FORK`), чтобы PipeWire/BASS спокойно взяли нативные `FIFO 83` / `RR 2`, не ловя `EPERM` от ядра и fallback на `rtkit` (`RR 20`). Уже работающие процессы старше `rt_delay_ms` пропускают задержку при рестарте/`reload`.
3. **Защита от `RLIMIT_RTTIME` (`prlimit64` + `CAP_SYS_RESOURCE`):** поднимает `RLIMIT_RTTIME` (дефолт `"10s"`, поддерживает `0`/`"infinity"`) до входа в RT, чтобы лимит `rtkit`/PipeWire (`200ms`) не убивал процесс по `SIGKILL` (exit `137`), проверяет дельту на `resync` и восстанавливает исходный лимит после выхода из RT.
4. **Два независимых RT-варна (`1..99` разрешено, потолок композитора `< 50`):** приложениям не ставится жёсткая блокировка (ради микроквантовых задач вроде PipeWire `FF 84`), но выдаются два отдельных `WARN`: `rt_above_recommended` (`> 40` — драйверы/IRQ ядра начинаются с `FIFO 50`, а повышение номера не добавляет «мощи») и `compositor_ceiling_exceeded` (`priority + step > compositor.max_priority`). Валидатор гарантирует `step > xwayland_step` и `max_priority < 50`.
5. **Самозащита и изоляция `systemd`:** работает от бесправного пользователя `unfaird` (`ProtectSystem=strict`, `ProtectHome=yes`, `NoNewPrivileges=yes`) с 5 точечными capability (`CAP_SYS_NICE`, `CAP_SYS_RESOURCE`, `CAP_NET_ADMIN`, `CAP_SYS_PTRACE`, `CAP_DAC_READ_SEARCH`).

---

## Быстрая установка

Установка одной командой (POSIX `sh`):

```sh
curl -fsSL https://raw.githubusercontent.com/totallynotzahar/unfairD/main/install.sh | sh
```

- **Arch Linux / CachyOS** (определяется автоматически по `pacman` + `makepkg`): собирает и ставит `unfaird` как **нативный пакет `pacman`** (`PKGBUILD`), прогоняет Go-тесты при сборке, создаёт пользователя/группу `unfaird` и `/run/unfaird`, защищает `/etc/unfaird/config.hjson` через `backup=()`, обновляет шаблоны `/etc/unfaird/profiles/defaults/`, никогда не трогает `/etc/unfaird/profiles/user/`, добавляет `$USER` в группу `unfaird` и запускает `unfaird.service` (автоматически создавая `/etc/ananicy.d/99-unfaird-*.rules`, если установлен `ananicy-cpp`).
- **Другие systemd-дистрибутивы:** собирает статический бинарник `CGO_ENABLED=0` (нужен `go`), ставит юниты и дефолтные профили без перезаписи пользовательских конфигов и запускает `unfaird.service`.

<details>
<summary><b>Флаги установщика, локальная установка и чистое удаление</b></summary>

```sh
# Передать флаги при запуске через curl | sh:
curl -fsSL https://raw.githubusercontent.com/totallynotzahar/unfairD/main/install.sh | sh -s -- --no-enable

# Установка из локального клона:
git clone https://github.com/totallynotzahar/unfairD.git
cd unfairD
./install.sh

# Помощники Makefile для Arch:
make arch-install   # Собрать pacman-пакет, установить, включить сервис
make arch-pkg       # Только собрать .pkg.tar.zst в ./dist/arch/ без установки

# Полное чистое удаление (Arch / CachyOS — останавливает сервис и чистит /etc/ananicy.d/99-unfaird-*.rules):
sudo pacman -Rns unfaird
```
Поддерживаемые флаги `install.sh`: `--ref <branch|tag>`, `--method <auto|arch|systemd>`, `--pkg-only`, `--no-enable`.

</details>

---

## Повседневное использование (CLI)

После перелогина/перезагрузки (чтобы подхватилась группа `unfaird`) все IPC-команды работают **без `sudo`**. Все команды диагностики поддерживают `--json` и `--no-color`.

```bash
# Живой монитор в духе btop (выход по Ctrl+C; с --pid — живая попотоковая таблица)
unfaird watch
unfaird watch --pid "$(pgrep -x 'osu!' | head -n1)" --interval 500ms

# Разовый дашборд: план питания, буст композитора, теги, процессы и разбивка по группам потоков
unfaird status

# Детальная инспекция PID: трассировка решения и живая таблица каждого TID
unfaird inspect 1234 --threads

# Перезагрузка конфигов HJSON + синхронизация /etc/ananicy.d/ (после правок профилей)
sudo systemctl reload unfaird
unfaird reload                     # Мгновенная перезагрузка по IPC без sudo

# Временный ручной override (перекрывает все незащищённые потоки цели)
unfaird override --target osu --scheduler OTHER --nice -10 --affinity all
unfaird override --target osu --clear

# Автономные read-only команды (демон не требуется)
unfaird topology
unfaird profile list --config /etc/unfaird/config.hjson
unfaird profile show osu --config /etc/unfaird/config.hjson
unfaird dry-run --config /etc/unfaird/config.hjson --power-profile performance --threads
```

---

## Настройка конфигов (HJSON · Config v2 + Модель 2A)

```text
/etc/unfaird/
├── config.hjson              # Глобальные настройки, сенсоры, композитор, ananicy, enabled_profiles
└── profiles/
    ├── defaults/             # Шаблоны от пакета (обновляются при апгрейде — не править напрямую)
    │   ├── osu.hjson
    │   ├── csgo.hjson
    │   ├── sunshine.hjson
    │   ├── minecraft.hjson
    │   ├── moonlight.hjson
    │   └── vpn.hjson
    └── user/                 # Твои частичные оверрайды поверх defaults/ и свои профили
```

- **Наследование `"default"` и частичные оверрайды:** любое пропущенное поле (или явно указанное `"default"`) в `profiles/user/<name>.hjson` наследуется из `profiles/defaults/<name>.hjson`. Элементы `thread_rules` и `protected_threads` мёрджатся по `name` (а отключить дефолтную группу можно одной строкой `enabled: false`).
- **Graceful fallback:** опечатка или невалидное значение отдельного поля не роняет демон — поле откатывается к безопасному дефолту со структурированным `WARN` (`invalid_value_fallback`).
- **Десктоп без `power-profiles-daemon`?** Выставь `sensors: { power_profiles: { enabled: false } }` в `config.hjson` — все профили и `thread_rules` будут работать строго по своей политике `general`.

### Семантические роли ядер (`unfaird topology`)

| Роль | Значение |
| :--- | :--- |
| `all` | Все доступные логические CPU |
| `p_cores_all` | Все логические потоки производительных P-ядер (включая SMT/HT) |
| `p_cores_phys` | По одному физическому потоку на каждое P-ядро (без HT-конкуренции для RT) |
| `e_cores` | Энергоэффективные E-ядра на гибридных CPU (на однородных откатывается в `all`) |

### Встроенные профили (`configs/profiles/defaults/`)

| Профиль | Матчинг | `general` (`balanced`) | `power-saver` | `performance` / Потоки и контекст |
| :--- | :--- | :--- | :--- | :--- |
| [`osu.hjson`](configs/profiles/defaults/osu.hjson) | `^osu!$` | фон: `OTHER -5 all`<br>`input`/`gameplay`: `OTHER -20 all`<br>`gc`: `OTHER -15 all` | фон: `nice 0`<br>группы: `nice -5` | `rt_delay_ms: 5000` прогрев, затем **`input`** → `FIFO 2 p_cores_phys`, **`gameplay`** → `FIFO 1 p_cores_phys`, **`gc`** → `OTHER -15 all`, шейдеры/фон → `OTHER -5 all` |
| [`sunshine.hjson`](configs/profiles/defaults/sunshine.hjson) | `^sunshine$` | `OTHER -20`, `all` | `nice -5` | `FIFO 3`, `all`, `compositor_boost: true` (строго выше `osu! input FF 2` и `gameplay FF 1`) |
| [`minecraft.hjson`](configs/profiles/defaults/minecraft.hjson) | `^java$` + MC cmdline | `OTHER -15`, `all` | `nice -5` | Наследует `general` (без RT и пина ядер — JVM масштабируется свободно) |
| [`moonlight.hjson`](configs/profiles/defaults/moonlight.hjson) | `^moonlight(-qt)?$` | `OTHER -15`, `all` | `nice -5` | Наследует `general` (без RT и пина ядер) |
| [`vpn.hjson`](configs/profiles/defaults/vpn.hjson) | `^(sing-box\|xray)$` | `OTHER -15`, `all` | `nice -5` | `oneshot`-воркер; автоматически уступает до `OTHER -10`, пока активны `game`/`streaming` |

<details>
<summary><b>Пример 1: Частичный оверрайд <code>osu</code> в <code>/etc/unfaird/profiles/user/osu.hjson</code></b></summary>

```hjson
{
  rt_delay_ms: 3000
  thread_rules: [
    {
      name: "gameplay"
      power_plans: {
        performance: {
          affinity: "p_cores_all"   # scheduler: FIFO, priority: 1, input, gc и protected_threads наследуются
        }
      }
    }
  ]
}
```

</details>

<details>
<summary><b>Пример 2: Создание своего профиля с <code>thread_rules</code> + <code>protected_threads</code></b></summary>

Создай `/etc/unfaird/profiles/user/mygame.hjson` и добавь `"mygame"` в `enabled_profiles` внутри `/etc/unfaird/config.hjson`:

```hjson
{
  name: "mygame"
  description: "Моя динамичная игра"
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

  # Базовая политика для всех обычных/фоновых потоков процесса
  general: { scheduler: "OTHER", nice: -5, affinity: "all" }
  power_plans: { power-saver: { nice: 0 } }

  # Особые группы потоков (Модель 2A Whitelist; поддерживает match или match_any + main_thread: true)
  thread_rules: [
    {
      name: "input"
      label: "Ввод и главный цикл"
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
  # Если опустить `protected_threads`, автоматически подтянется защита нативных потоков (FIFO >= 50, RR >= 2, BATCH).
}
```

</details>

---

## Совместимость с другими демонами (`ananicy-cpp` и `gamemoded`)

- **`ananicy-cpp` — конфликт решается автоматически:** `unfaird.service` на `start` (`ExecStartPre=+-`) и `reload` (`ExecReload=+-`) запускает `unfaird ananicy sync --quiet-if-absent` и атомарно создаёт no-op файлы `/etc/ananicy.d/99-unfaird-*.rules` (с маркером `# unfaird-managed: true`) строго для активных `enabled_profiles` и композиторов. Ручные правила пользователя не трогаются никогда, а `pacman -Rns unfaird` чисто удаляет все созданные файлы.
- **`gamemoded` (`gamemoderun` / `gamemodeauto`) — рекомендуется убрать из параметров запуска игр:**
  > [!WARNING]
  > **Убери `gamemoderun` / `gamemodeauto`** из параметров запуска игр, которыми управляет `unfairD`. `gamemoded` подсовывает свои настройки планировщика и принудительно пинит ядра (`pin_cores`), что мешает `unfairD` управлять `affinity`, попотоковой изоляцией и Live Hot-Swap откатом к `all`. `unfairD` автоматически обнаруживает `libgamemodeauto.so` (через `/proc/<pid>/maps`, `LD_PRELOAD` и живых родителей-обёрток) и показывает предупреждение `gamemoded_detected` в логах демона, `watch`, `status`, `inspect`, `dry-run` и `--json`.

---

## Дорожная карта (Roadmap)

- [x] Событийное ядро (`Netlink CN_IDX_PROC`, D-Bus `power-profiles-daemon`, топология `sysfs`, 0% поллинга в простое)
- [x] Безопасный Real-Time с Live Hot-Swap, `Compositor State Machine` (`+2/+1`, предел `< 50`), защитой `RLIMIT_RTTIME` и прогревом `rt_delay_ms`
- [x] Автоматические оверрайды `ananicy-cpp`, нативный Arch/CachyOS `PKGBUILD` и однострочный `install.sh`
- [x] Config v2 (`profiles/{defaults,user}`, наследование `"default"`, graceful fallback, два независимых RT-варна)
- [x] Попотоковое разделение Модели 2A (`thread_rules` + `protected_threads`, `main_thread`/`match_any`, `osu!` `input FF 2 > gameplay FF 1`) и CLI-монитор в духе `btop` (`unfaird watch`, `inspect --threads`)
- [ ] **Поддержка AMD Ryzen (multi-CCD / X3D V-Cache):** семантические роли под CCD / L3-домены
- [ ] **Тест и оптимизация NVIDIA Optimus + X11 / XWayland** (**MSI GF76**: Intel i5-11400H + RTX 3050 Mobile, запуск `osu!` в режиме X11 на NVIDIA внутри KDE Plasma Wayland на встройке Intel) + **прокачка буста композитора и per-process детекция XWayland через `NETLINK_SOCK_DIAG`:** поле профиля `wayland: "auto" | "yes" | "no"` (отказ от буста `Xwayland` для нативных Wayland-приложений) и переключалка буста `kwin_wayland (RR 2) > Xwayland (RR 1)` даже для `SCHED_OTHER` (`nice`) игр, чтобы `Xwayland` не сидел на `nice 0` ниже игры с `nice -20`
- [ ] **Трекинг фокуса окна, fullscreen и свёрнутого состояния** через лёгкий user-мост KWin → IPC сокет + антидребезг `unfocus_delay_ms`
- [ ] **Умный гейт готовности к RT (`rt_ready_when`):** быстрый вход в RT сразу после появления нативных аудиопотоков + страховочный таймаут `rt_delay_max_ms`
- [ ] **Лесенка `input > gameplay` по `nice` в `balanced` / `power-saver`** (`-20 > -18` в `balanced`, `-10 > -5` в `power-saver`)
- [ ] **Ownership Ledger для профилей с `SCHED_RR >= 2`** без конфликта со stateless-защитой `RR >= 2`
- [ ] **Встроенный «спящий» Web UI (`embed.FS` + WebSocket/SSE)** поверх готового `--json` API и **каталог шаблонов профилей**

---

## Сборка и проверка (для разработчиков)

```bash
make verify     # go vet, тесты с -race (CGO_ENABLED=1), pure-Go тесты (CGO_ENABLED=0), статическая сборка
make smoke      # read-only проверка на живых /sys и /proc (ничего не меняет в ОС)
make arch-pkg   # сборка нативного Arch-пакета .pkg.tar.zst без установки
```
