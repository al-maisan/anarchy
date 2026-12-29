# anarchy: design walk-through

<img src="logo/anarchy-logo.svg" alt="anarchy logo" width="120">

A self-hosted booking page for CalDAV calendars on Radicale, for one operator and up to 100 invited people: how it is designed.

**Contents**

1. [What anarchy is and its scope](#what-anarchy-is-and-its-scope)
2. [Glossary](#glossary)
3. [The big picture](#the-big-picture)
4. [Tenants and isolation](#tenants-and-isolation)
5. [One hand-over: pull, on every isolation level](#one-hand-over-pull-on-every-isolation-level)
6. [A booking end to end](#a-booking-end-to-end)
7. [Tokens: links that carry their own proof](#tokens-links-that-carry-their-own-proof)
8. [The request state machine](#the-request-state-machine)
9. [Rescheduling](#rescheduling)
10. [A core run and its timing](#a-core-run-and-its-timing)
11. [Crash recovery: GET first, then act](#crash-recovery-get-first-then-act)
12. [Lost state: the event mark and rebuild](#lost-state-the-event-mark-and-rebuild)
13. [The trust boundary: assume anarchy-api is broken](#the-trust-boundary-assume-anarchy-api-is-broken)
14. [Sync: core pulls, every call signed](#sync-core-pulls-every-call-signed)
15. [Radicale: six rights rules and a live probe](#radicale-six-rights-rules-and-a-live-probe)
16. [The micro-VM: one binary behind two walls](#the-micro-vm-one-binary-behind-two-walls)
17. [Keys: master-key epochs and a never-mail key](#keys-master-key-epochs-and-a-never-mail-key)
18. [Privacy: who holds what guest data](#privacy-who-holds-what-guest-data)
19. [Limits and abuse defences](#limits-and-abuse-defences)
20. [Mail: four budgets and strict rules](#mail-four-budgets-and-strict-rules)
21. [Public API defences: deny by default, fail closed](#public-api-defences-deny-by-default-fail-closed)
22. [Monitoring without a metrics stack](#monitoring-without-a-metrics-stack)
23. [Alerts: one message when it starts, one when it ends](#alerts-one-message-when-it-starts-one-when-it-ends)
24. [Open source and licence](#open-source-and-licence)
25. [Effort and status](#effort-and-status)
26. [Takeaways](#takeaways)

---

## What anarchy is and its scope

A booking page like Google Calendar's appointment schedule, but self-hosted.

- Guests see a **week view** of free slots (a list view on phones), book one, and **confirm by email** (double opt-in).
- The appointment lands in the tenant's calendar on the operator's local **Radicale**.
- Guests can **cancel and reschedule**. Each booking can get its own **video room** (optional).
- One operator serves **up to 100 invited people**. No central service, no telemetry.
- Status: **partly implemented** (the README says what works today).

| In scope | Not in scope |
|---|---|
| Up to 100 tenants, set up by the operator on the command line | Public sign-up, tenant logins to anarchy |
| One local Radicale as the only calendar server | An admin web page, payments |
| Rescheduling | Calendars outside the operator's Radicale |
| English UI, all strings in one file per language | A "propose a new time" flow |

**One rule everywhere:** no tenant may read, affect or learn about another tenant.

<details><summary>Notes</summary>

Design sections [1](design.md#1-goal-and-scope) and [11](design.md#11-project-decisions). It is for people who already run their own server and want to give calendar and booking pages to their social circle. Operators have nothing to do with each other. Administration is the CLI `anarchyctl` on the host; there is no admin web page.

</details>

---

## Glossary

| Word | Meaning |
|---|---|
| Operator, tenant, guest | Runs the instance; one invited person with a booking page and a Radicale account; anyone who books |
| Page name | `/<name>/`: a name plus 6 random characters, e.g. `anna-k7q2x9` |
| CalDAV | A protocol to read and write calendars over HTTP |
| Radicale | The one CalDAV server (3.5.3; a newer version only after the rights tests pass against it in CI); every tenant has an account |
| anarchy-api | The public part: turns HTTP into inbox entries |
| anarchy-core | The private part: state, keys, calendar work, mail |
| `pull` | Core connects to anarchy-api and fetches entries; the api never connects out |
| Epoch | The number of a master key (`master.1`, `master.2`, …) |
| Event mark | An HMAC on a booking event that proves core wrote it |
| `rebuild` / `warm` | Rebuild request state from marked events / read each tenant's busy calendar and bookings once to fill Radicale's cache |
| HMAC | A keyed hash: proves a message came from a key holder |
| ALTCHA | A proof-of-work widget: the browser solves a small puzzle |
| Micro-VM, KVM, QEMU | A tiny VM with one program; the kernel's VM support; the program that runs the VM |
| nft | The Linux firewall; rules can match the sending user |
| ETag, `If-Match` | A version tag of a resource; "change only this version" |

<details><summary>Notes</summary>

We come back to each word later. `anarchyctl` is the root wrapper that runs CLI subcommands with the core unit's sandbox. The reverse proxy can be any; the project ships a Caddy example.

</details>

---

## The big picture

```mermaid
flowchart LR
  G["Guest browser"] -->|HTTPS| P["Reverse proxy, TLS"]
  subgraph edge["Public edge"]
    P -->|"/"| W["Static web app, read-only files"]
    P -->|"/api/name/..."| A["anarchy-api: HTTP to inbox entries"]
  end
  subgraph trusted["Trusted, never reachable from outside"]
    C["anarchy-core: state, keys, decisions"]
    H["anarchy-provision: root helper"]
  end
  C -->|"pull entries, push public data"| A
  C -->|"CalDAV as svc_user"| R["Local Radicale"]
  C -->|SMTP| M["SMTP relay"]
  H -->|"only writer"| U["Radicale users file"]
```

- One binary `anarchy`, with subcommands `api`, `core`, `check`, `rebuild` and more.
- **anarchy-api** has no network of its own and holds no credentials for calendars or mail.
- **anarchy-core** is a oneshot job, one process for all tenants; it holds every secret, except the api's ALTCHA key and the helper's probe password.

<details><summary>Notes</summary>

Design section [2](design.md#2-architecture). The subcommand is chosen before anything else runs; `api` never loads CalDAV or SMTP code or credentials. Core reaches Radicale as one service user per tenant, `svc_<user>`: it reads `<user>/calendar` and reads and writes `<user>/bookings`. Said plainly: a core compromise exposes every tenant's calendar and bookings (not address books).

</details>

---

## Tenants and isolation

| Each tenant has | Why |
|---|---|
| Own page `/<name>/`: `[a-z0-9-]`, 3–30 characters, always plus 6 random characters | Names cannot be guessed by trying first names |
| Own key: `HMAC-SHA256(master key of the epoch, "token" ‖ name)` | A link of tenant A never works for tenant B |
| Own state directory `state/tenants/<name>/` with a quota (150 files) | One page's junk cannot fill another's space |
| Own limits and mail budgets, plus global caps | Guests attacking one page must not cause 503 on others |
| An opaque label `t-<8 hex>` in status and alerts | Nobody learns the names of others |

- Refused names: reserved names, names already in Radicale's users file, deleted names (kept for ever, never reused).
- An unknown name gets the **same 404** as a never-used name.
- An error in one tenant's turn ends **only that turn**; it is tried again at the next slot refresh. The page goes stale only if the turns keep failing, and recovers by itself. A killed run puts that tenant on hold for 1 hour.

<details><summary>Notes</summary>

Design [3.16](design.md#316-tenants-in-api-and-core) and [3.17](design.md#317-radicale-accounts-rights-the-helper). `tenant add`: list entry `adding`, users-file lines by the helper, first login, service password, default config with no hours (so no slots), then `active`. `tenant delete` sets `deleting` first so the page is off; with future bookings it needs `--cancel-bookings` or `--drop-bookings`. The tool never deletes a home directory.

</details>

---

## One hand-over: pull, on every isolation level

```mermaid
flowchart LR
  C["anarchy-core"] -->|"connects and pulls"| A["anarchy-api"]
  A -.->|"answers only"| C
```

| Level | Where anarchy-api runs | For whom |
|---|---|---|
| 1 (default) | Same host, no network of its own | A typical self-hoster |
| 2 | On a second machine | Operators with a public server in front |
| 3 | In a micro-VM on the host | Hosts that also hold very sensitive things |
| 4 | Micro-VM, and core in a second micro-VM | No booking code on the host kernel |

- Same binary, same sync API, same messages on every level.
- api to core: inbox entries. Core to api: slots, public config, pause flags, known request IDs.
- README: "if this server holds things worth more than your calendars, use level 2 or 3".

<details><summary>Notes</summary>

Design [3.9](design.md#39-hand-over-pull) and [3.21](design.md#321-isolation-levels-operator-install-where-things-live). On level 1 systemd hands anarchy-api two sockets: a unix socket for the proxy and a loopback TCP port below 1024 for sync. Core gets no `AF_UNIX`, so it cannot use a unix socket. nft lets only core's user open new connections to that port; the HMAC with the counter is the real wall.

</details>

---

## A booking end to end

```mermaid
sequenceDiagram
  participant G as Guest
  participant A as anarchy-api
  participant C as anarchy-core
  participant R as Radicale
  participant M as SMTP relay
  G->>A: GET slots of the page
  G->>A: POST book with name, email, note and ALTCHA
  A-->>G: 202 received, not booked
  C->>A: pull the inbox entry
  C->>A: push the known request IDs
  C->>M: confirm mail with link, in the send phase
  M-->>G: confirm mail
  G->>A: button press sends POST confirm with ALTCHA
  A-->>G: 202
  C->>A: pull the entry
  C->>R: fresh busy read, then PUT the event
  R-->>C: 201 Created
  C->>M: invite to the guest, notice to the tenant
```

- **202 means "received", not "booked".** The mail proves the outcome.
- The page says: "check your inbox; no mail after 5 minutes: try again".

<details><summary>Notes</summary>

Design [3.2](design.md#32-static-web-app) and [3.5](design.md#35-anarchy-core-private-part). The browser makes a UUID per request, so a retry is recognised. Core checks the email domain (MX/A lookup) before the confirm mail. The confirm link is valid 30 minutes from when the mail was sent; a confirm mail still unsent 10 minutes after intake ends the request. The invite carries cancel and reschedule links; the tenant's notice has the tenant's own links.

</details>

---

## Tokens: links that carry their own proof

Token = `<request-id>.<mac>`

- `request-id`: 128 random bits, made by core.
- `mac = base64url(HMAC-SHA256(tenant key, len(id) ‖ id ‖ purpose))`
- Purposes: `confirm`, `cancel`, `reschedule` (with the generation), `host-reschedule`, `host-cancel`.

| Property | How |
|---|---|
| Cheap to check | One lookup by ID, one constant-time compare |
| Nothing secret stored | Derived, so a retry sends the same link |
| Kept out of logs | Sent as `#t=…` in the URL fragment, which never reaches the server |
| Safe from link scanners | Opening the page does nothing; a button press sends the `POST` |

- **Video room:** purpose `video`, 26 characters `[a-z2-7]` (130 bits). The URL is saved when the booking is made, so a key change never moves a room.
- **Never-mail link:** no request ID, its own key, not rotated with the master key.

<details><summary>Notes</summary>

Design [3.3](design.md#33-tokens-and-video-rooms). A confirm token cannot be used to cancel, because the purpose is inside the MAC. The video template must be `https` with exactly one `{room}` placeholder and a host from the operator's list. A room name is a bearer secret: use a lobby or password for sensitive calls (README). Master keys and the never-mail key are credentials: back them up.

</details>

---

## The request state machine

```mermaid
stateDiagram-v2
  [*] --> s_new
  state "new" as s_new
  s_new --> confirm_sent: confirm mail sent
  s_new --> expired: confirm mail unsent after 10 min
  confirm_sent --> confirmed: valid link used
  confirm_sent --> expired: link not used in time
  confirmed --> booking: slot free, room URL saved
  confirmed --> taken: slot no longer free
  confirmed --> failed: CalDAV down past the deadline
  booking --> booked: PUT 201, or 412 with the same UID
  booking --> confirmed: resume, GET gives 404
  booking --> failed: 412 with another UID
  booked --> cancelling: cancel
  booked --> rescheduling: move checks ok
  rescheduling --> booked: move decided
  rescheduling --> cancelled: clean 404 during a move
  cancelling --> cancelled: DELETE ok, or 404
  cancelling --> booked: cancel deadline passed
  booked --> cancelled: event gone, clean 404
```

- The state file is written **before** each outside step. Mails are at-least-once, one "sent" flag each.
- Requests in `booking` and `rescheduling` are resumed before any new work.

<details><summary>Notes</summary>

Design [3.5](design.md#35-anarchy-core-private-part) and [3.13](design.md#313-operations-and-fault-handling). Each request is one JSON file under `tenants/<name>/requests/`. A request in `booking` never times out to `failed`, because the `PUT` may have worked. `cancelling` returns to `booked` when CalDAV is down until the deadline (2 h, never past the start); the guest gets "could not cancel, please try again". A booked event that the tenant deleted (clean 404) moves to `cancelled` with only a tenant notice.

</details>

---

## Rescheduling

```mermaid
flowchart LR
  B["booked"] -->|"checks ok, state written"| RS["rescheduling"]
  RS -->|"PUT 2xx, or GET shows the new time"| BN["booked, new slot"]
  RS -->|"GET shows the old time, after 3 PUTs or at the deadline"| BO["booked, old slot, mail"]
  RS -->|"GET shows a third time"| BT["booked, old slot in state, mail"]
  RS -->|"GET gives a clean 404"| CX["cancelled, mail"]
  RS -->|"no clean GET"| RS
```

- **Guest:** Reschedule link in the booked mail. At most 2 moves per booking (default), not later than the notice for moving. No second confirm mail.
- **Tenant:** own links in the notice mail (`host-reschedule`, `host-cancel`). Host moves do not count toward the guest's limit.
- The **event's time** decides the result, everywhere. Both slots stay blocked during a move.
- `generation` +1 per move, so old links stop working. `sequence` +1, so mail apps move the entry (seen in Gmail).

<details><summary>Notes</summary>

Design [3.19](design.md#319-rescheduling). The move is one `PUT` of the same event (same `UID`) with `If-Match`. Only the current generation works; up to 3 older ones are recognised, and a used old link gets one "use your latest mail" mail per day. A cancel during a move waits (`cancel_pending`). Dragging an event in the calendar tells nobody: tenants use their links.

</details>

---

## A core run and its timing

The timer starts the next run **30 s after the previous one ended**, so runs never overlap.

| Phase | Time | What |
|---|---|---|
| 1. Pull and intake | 0–10 s | Copy entries to `incoming/`; a failed pull is tried once more |
| 2. Tenant turns | until 30 s | Calendar work and state changes only; 10 s per turn, 4 s per CalDAV call |
| 3. Push | after the turns | The api learns new request IDs before any mail with a link |
| 4. Send phase | until 55 s | Mails and DNS checks; round-robin, 5 s per tenant, 10 s per mail |
| Stop | 60 s budget | No new work; the unit is stopped at 70 s and killed 5 s later |

- Two pulls are at most about **112 s** apart, under the **120 s** back-pressure limit.
- Measured on a test host (Radicale 3.5.3, 100 tenants): a warm report on 2,000 events takes about 0.5 s (1.6–2.7 s with 4 clients); cold, 25.6 s. Hence the guideline of **2,000 events** per busy calendar.

<details><summary>Notes</summary>

Design [3.12](design.md#312-hardening-details), [3.16](design.md#316-tenants-in-api-and-core), [3.17](design.md#317-radicale-accounts-rights-the-helper), [decision 25](design.md#11-project-decisions). Cold cache rule: after one calendar read was cut at its cap, no other calendar read starts in that run. The change-tag request was dropped: under load it was slower than the report itself. All 100 tenants cold take about 27 minutes, so run `warm` after a restore. The login cache is the supported Radicale setting.

</details>

---

## Crash recovery: GET first, then act

Core can crash between any two steps. On restart it never guesses: it reads the calendar first.

| Resume from | GET answer | Next step |
|---|---|---|
| `booking` | 200, same `UID` | `booked` |
| `booking` | 404 | back to `confirmed`; check the slot and `PUT` again, always together |
| `booking` | CalDAV down | stay until a clean `GET` decides |
| `cancelling` | 404 | already gone: `cancelled` |
| `cancelling` | event exists | `DELETE` with `If-Match` (412: new ETag, retry once) |
| `cancelling` | CalDAV down | retry until the deadline, then `booked` + mail + alert |

**Intake is safe to run twice:** pull an entry, write an own copy to `incoming/` named by its SHA-256 (fsync), then ack by hash. Apply it in the tenant's turn. Delete the copy only after the state file is written (temp + fsync + rename).

<details><summary>Notes</summary>

Design [3.5](design.md#35-anarchy-core-private-part) steps 3 and 5, [3.13](design.md#313-operations-and-fault-handling). The first `PUT` uses `If-None-Match: *`, so a second `PUT` can never make a duplicate: the server answers 412 and core compares the `UID`, which is the request ID. Seen hashes are kept 2 days, so a lost ack or a re-sent entry changes nothing.

</details>

---

## Lost state: the event mark and rebuild

Every booking event carries a mark `<epoch>.<mac>`: an HMAC with the tenant key of that epoch over request ID, guest address, start, end, `sequence`, `generation`, `reschedule_count`, guest name, video URL, `ORGANIZER` and guest note.

- An event that was dragged, or whose note or organizer was changed, no longer fits: `rebuild` skips it.
- **`rebuild` adds and reconciles, and never moves state backwards.**

| Case | `rebuild` does |
|---|---|
| Marked event, no state | Creates the state |
| Event is newer (`sequence`, `generation`, epoch) | Takes the event's values |
| State is newer | Leaves it as it is |

**Restore order:** put the state backup back (any age) → `rebuild` all tenants → `warm` (if Radicale was restored too) → `check`. Without a backup: `rebuild` → `warm` → `check`; this always gets the booked requests back. Open requests, counters and the never-mail list need the backup.

<details><summary>Notes</summary>

Design [3.13](design.md#313-operations-and-fault-handling) and [3.21](design.md#321-isolation-levels-operator-install-where-things-live). Every future booking that `rebuild` added or reconciled gets its links mails again. A booking cancelled after the backup comes back as booked; the gone-event rule then sets it to cancelled, without a tenant notice. The never-mail list is merged with the backup's copy, never overwritten. After a state restore, run `rebuild` before `keys retire` or `replace-all`.

</details>

---

## The trust boundary: assume anarchy-api is broken

anarchy-api only turns HTTP into inbox entries and **decides nothing that matters**. anarchy-core treats every inbox entry as untrusted.

| If this is broken | The attacker gets |
|---|---|
| Static files | Nothing (read-only bytes) |
| anarchy-api | Slots and public config of every tenant, all tenant names; can write capped inbox entries and drop unread ones. No calendar or mail credentials (it holds `sync_key` and its own ALTCHA key); guest details only in memory until core pulls them |
| anarchy-core | Everything it holds: service passwords, mail login, master keys, never-mail key, guest state. Outbound limited to Radicale, SMTP, sync and fixed resolvers |
| A tenant's Radicale login | That tenant's calendar, contacts and bookings; nothing of others while the rights hold |
| anarchy-provision | Root; so it is small, takes one checked name and is not reachable from the network |

<details><summary>Notes</summary>

Design sections [2](design.md#2-architecture) and [5](design.md#5-security-summary). The api never opens a connection; core is the client. Content can still leave a broken core by mail or DNS queries: accepted. `tenant reset-password` is the answer to a stolen tenant login.

</details>

---

## Sync: core pulls, every call signed

| Call | Does |
|---|---|
| `GET /sync/inbox?max=N` | Up to N entries, round-robin over the tenants |
| `POST /sync/ack` | The api deletes these entries (by hash) |
| `PUT /sync/public` | The small message of every run, or one tenant's data (≤ about 80 KB) |
| `GET /sync/status`, `GET /sync/version` | Counters per tenant, running version |

- **HMAC on every call** with `sync_key` over method, path, counter, time and body.
- **Counter, not clock:** `X-Sync-Counter` only goes up, so replays fail. The api trusts its wall clock for nothing.
- **Entry identity:** the SHA-256 of the entry bytes; core never uses a name the api chose.
- **Careful client:** fixed address, no redirects, 5 s deadline, byte cap, strict decoding.
- **Back-pressure:** no pull for 120 s → `POST` routes answer 503.

<details><summary>Notes</summary>

Design [3.9](design.md#39-hand-over-pull) and [3.12](design.md#312-hardening-details). The sync listener is never exposed through the reverse proxy. A random per-submission nonce means a guest's real retry still reaches the idempotent state machine. After an api restart, entries not yet pulled are lost: normally up to 30 s of them, at worst about 2 minutes.

</details>

---

## Radicale: six rights rules and a live probe

| # | user | collection | rights | Meaning |
|---|---|---|---|---|
| 1 | `svc_(.+)` | `{0}/calendar` | `r` | Service user reads the busy calendar |
| 2 | `svc_(.+)` | `{0}/bookings(/.*)?` | `rw` | … and reads and writes its bookings |
| 3 | `svc_.*` | `.*` | none | Service users get nothing else |
| 4 | `.+` | (the root) | `R` | Everyone may list the root |
| 5 | `.+` | `{user}` | `RW` | Own home |
| 6 | `.+` | `{user}/[^/]+` | `rw` | Own collections |

- One shipped file, installed once (`type = from_file`). `tenant add` never changes it.
- **Live probe** (`anarchy check`, every `tenant add`): the service user can read its calendar; a probe user gets 403 on others' calendar, bookings and home; a write into others' bookings must give 403; a write into its own collection must work.
- **anarchy-provision** is the only writer of Radicale's users file.

<details><summary>Notes</summary>

Design [3.17](design.md#317-radicale-accounts-rights-the-helper). This exact file was run against Radicale 3.5.3. No other Radicale user may start with `svc_`. If a write probe gets 2xx or 412 (the item was written), the item is deleted, an alert is raised and the command refuses; any other wrong answer fails the probe. The positive control makes sure a broken probe cannot pass by getting 403 everywhere. Radicale before 3.8.2 has no busy-only right, so anarchy reads full events of the busy calendar.

</details>

---

## The micro-VM: one binary behind two walls

```mermaid
flowchart TB
  API["anarchy api: unprivileged, no capabilities, seccomp"] --> GK["Guest kernel, lockdown=confidentiality"]
  GK -->|"path a"| KVM["Bug in KVM, inside the host kernel"]
  GK -->|"path b"| Q["QEMU escape: sandboxed, own user"]
  KVM --> HOST["Host"]
  Q --> HOST
```

- **Inside:** a copy of the host distribution's kernel and an initramfs with only the static `anarchy` binary. No disk, no shell, no package manager.
- **Devices:** one virtio-net (host-only tap), virtio-rng, a serial console.
- **Secrets:** only `sync_key`, in a small second cpio (to verify on the target); the ALTCHA key is random at each start.
- **Tap:** rules match it by interface name; from the guest only replies; no forwarding.

<details><summary>Notes</summary>

Design [3.10](design.md#310-running-anarchy-api-in-a-micro-vm-examplesmicrovm) and [3.12](design.md#312-hardening-details). `anarchy init` is PID 1: it loads modules, sets up the interface by netlink, turns off module loading, then starts the api (module list, netlink set-up, seccomp with lockdown and the `microvm` machine type: to verify on the target). QEMU's sandbox covers only the QEMU path, not the host's KVM code. When the api exits, init powers off the VM and systemd restarts it. The project ships only the build script, never a ready image. If the rules vanish, a firewall watchdog first loads them again; only if that fails it stops the VM, and nothing restarts it automatically.

</details>

---

## Keys: master-key epochs and a never-mail key

```mermaid
flowchart LR
  K1["master.1, old"] --> K2["master.2, old"] --> K3["master.3, current"]
```

- Each request stores its **epoch**. Its links, room and event mark are checked with that epoch's key.
- Core accepts the current key and **at most two older ones**.

| Command | What it does |
|---|---|
| `keys add` | Makes the next epoch; nothing old breaks. Refused while two older epochs exist |
| `keys retire <epoch>` | Removes an old key once nothing uses it. `--force` re-keys live requests and mails new links |
| `keys replace-all` | After a leak: moves every live request to one new epoch. Safe to run again after a crash |

**The never-mail key is separate and not rotated with the master key.** Changing it after a leak empties the list. It covers the never-mail link and list, tenant labels and the per-address counter.

<details><summary>Notes</summary>

Design [3.3](design.md#33-tokens-and-video-rooms) and [3.13](design.md#313-operations-and-fault-handling). Only a root step of `anarchyctl keys` writes key files: 32 random bytes, mode 0600, temp + fsync + rename. A key file is removed only when no `rekey` flag is left and a scan of the bookings collections finds no event of that epoch. Links mails go soonest slot first and use at most half of the daily global mail total.

</details>

---

## Privacy: who holds what guest data

| Where | What | How long |
|---|---|---|
| anarchy-api | Guest details and tokens, in memory | Until core pulls them |
| anarchy-core | Name, email, note in the request state | 30 days after the slot |
| Booking event | In the tenant's bookings collection | 30 days after the slot (default) |
| Unconfirmed and expired requests | Request state | 2 days |
| Per-IP counters | Salted hashes, memory only, only with `trusted_proxy` | Short life, never on disk |
| Never-mail list | Keyed hashes of addresses | Never reset |
| Tenant export files | Guest data, in a root-only directory | Until the operator deletes them; `status` lists those older than 30 days |
| Status, alerts, summary | Counts only; tenants as labels | – |

- No tracking, no guest accounts, no IP logging by anarchy.
- Field rules: name ≤ 100, email ≤ 254 (one bare address), note ≤ 500; UTF-8, no CR/LF or control characters.
- Each page shows a privacy note. The tenant's hand-over sheet says plainly what the host can read.

<details><summary>Notes</summary>

Design [3.7](design.md#37-field-rules-anarchy-api-and-again-anarchy-core), [3.8](design.md#38-privacy), [3.20](design.md#320-configurable-and-fixed). Copies also exist on the tenant's devices and in the operator's backups. There is no command to erase one guest: data leaves by itself, and `cancel --address <a> --no-guest-mail` removes future bookings. The project gives no legal advice; each operator is responsible for their own instance.

</details>

---

## Limits and abuse defences

| Defence | Rule |
|---|---|
| Proof-of-work | ALTCHA on every `POST`; the challenge is bound to page and route (to verify); replay cache fail-closed (full → 503) |
| Per address | Lower case, `+tag` removed (Gmail dots too); 3 confirm mails a day and 2 future bookings per page; 6 a day service-wide |
| Per tenant | Booking caps: 50 % of the slots, 10 a day, 30 a week → that page paused + alert; 150 state files |
| Per api | Backlog 20 entries per tenant; in-flight requests 4 per tenant, 32 global; 64 connections |
| Back-pressure | No pull for 120 s → 503 "try again later" |
| Clean-up | `cancel --tenant <name> --all-future --created-after <time>`; `tenant pause` as a kill switch |

- api limits live in memory and are lost on a restart; core's caps and mail budgets on disk are the real bounds.

<details><summary>Notes</summary>

Design [3.4](design.md#34-anarchy-api-public-code), [3.12](design.md#312-hardening-details), [3.18](design.md#318-limits-and-mail-budgets), [3.20](design.md#320-configurable-and-fixed). Core pushes the request IDs that may still get a confirm or cancel, so the api drops tokens with unknown IDs before counting them. Pause reasons are kept one per cause; cancel works under all but `clock` and `error`.

</details>

---

## Mail: four budgets and strict rules

| Budget per day | Default | When used up |
|---|---|---|
| Confirm mails, one tenant | 4 | New bookings off on that page |
| All mails, one tenant | 12 | New bookings and moves off; cancel works |
| Confirm mails, all tenants | 100 | New bookings off everywhere |
| All mails, all tenants | 280 | Nothing more is sent today |

- Counted **at send time**: mails the relay took, or may have taken. A tenant's numbers ≤ ¼ of the global ones (from 4 tenants on).
- **Format:** `multipart/alternative`, `text/plain` (no HTML) plus `text/calendar` for invites; `.ics` attachment off.
- **The relay must:** add no tracking pixel, rewrite no links, add no own `List-Unsubscribe`, keep the MIME structure.
- `ORGANIZER` = the sender address, stored per booking and never changed for it. `Message-ID` always uses the configured domain.

<details><summary>Notes</summary>

Design [3.12](design.md#312-hardening-details), [3.16](design.md#316-tenants-in-api-and-core), [3.18](design.md#318-limits-and-mail-budgets). The relay quota defaults to 300. A relay that was tried failed all three relay rules; a go-live test compares sent and delivered mails part by part. Gmail ignores `RSVP=FALSE`, so mail texts point to the links, and the `ORGANIZER` and Reply-To addresses must reach someone.

</details>

---

## Public API defences: deny by default, fail closed

Mapped to the OWASP API Security Top 10 (2023); target OWASP ASVS 4.0.3 level 2 for V5, V7, V13 and V14.4.

| Defence | Rule |
|---|---|
| Eight routes per page | `GET` slots, config, challenge; `POST` book, confirm, cancel, reschedule, nomail; else 405 or 404 |
| Strict input | URL ≤ 512 bytes, no query string; headers ≤ 8 KB; body ≤ 16 KB; strict JSON, no unknown or duplicate keys |
| No accounts | Only HMAC tokens and the signed sync API |
| No oracles | Token routes answer 202 for every well-formed token (400 for a bad form, 503 under back-pressure); input is never echoed |
| Strict headers | HSTS, `no-store`, `nosniff`; no CORS, no cookies, no `Server` banner |
| Locked-down browser app | CSP `'self'`, Trusted Types, Subresource Integrity, no third-party requests |
| No outbound calls from the api | Core calls only configured hosts (no SSRF) |

- Left out on purpose: a WAF, mTLS, third-party CAPTCHA, geo-blocking.

<details><summary>Notes</summary>

Design [3.15](design.md#315-public-api-baseline). The rules are enforced in anarchy-api itself; the proxy is a second layer. Chunked bodies get 411; any `Transfer-Encoding` is rejected. Duplicate JSON keys need a streaming check because Go's decoder keeps the last value. If a library ever needs a looser CSP, the library is replaced.

</details>

---

## Monitoring without a metrics stack

```mermaid
flowchart LR
  C["anarchy-core"] --> S["status.json, counts only"]
  C --> OUT["alerts outbox"]
  C --> D["daily summary"]
  D --> OUT
  OUT --> AS["alert sender: own user, outbox is untrusted"]
  AS --> CH["alert channel of the deployment"]
  AS --> HB["heartbeat file, served by the proxy"]
  WD["watchdog timer"] -->|"reads"| S
  WD --> CH
  P2["second host"] -->|"fetches"| HB
  P2 -->|"probes page and api"| PG["public page"]
```

- Nothing new listens. Everything rides on files the units already write.
- Nothing the proxy serves lies in a directory that core or the alert sender can write.
- **Silence means broken:** a missing daily summary is itself the alarm.

<details><summary>Notes</summary>

Design [3.13](design.md#313-operations-and-fault-handling) and [3.14](design.md#314-monitoring-status-file-alerts-summary-heartbeat). The watchdog raises "core stalled" when the last successful run is older than 10 minutes. The second host alerts when the heartbeat is older than 26 h. The alert sender opens outbox files with `O_NOFOLLOW`, accepts only fixed alert kinds and builds the message text itself.

</details>

---

## Alerts: one message when it starts, one when it ends

| Alert | Fires when | Resolves when |
|---|---|---|
| core stalled | No successful core run for 10 min | A successful run |
| anarchy-api unreachable | 5 pulls in a row fail | A pull succeeds |
| CalDAV down | 3 runs in a row with a CalDAV error | A clean CalDAV read |
| SMTP down | 3 sends in a row fail (no answer, or the session refused: no connection, TLS, 4xx before `RCPT TO`), or a 5xx to the session itself (not to `MAIL FROM`); a refusal of one mail changes nothing | A mail is accepted |
| mail budget | Confirm or total budget at 80 %, again at 100 % | The next day |
| stuck request | In `confirmed`, `booking`, `cancelling` or `rescheduling` over 30 min | It leaves that state |
| tenant failing | Turns fail with a parse error, a cap or a panic, or slots stay unrefreshed for 6 h | Its slots were refreshed |
| tenant on hold | A killed run named this tenant | The hold ends |

- Kind, time and counts only; never guest data. Tenant alerts: at most 3 per tenant per day, 20 in all.
- Numbers reported by the api are claims: shown under `api_reported`, never used for decisions.

<details><summary>Notes</summary>

A selection from the table in design [3.14](design.md#314-monitoring-status-file-alerts-summary-heartbeat). Also: booking caps, failed requests, paused, clock step, disk, unusable entries, VM restart loop, firewall watchdog, certificate, external probe, calendar too large, unknown page names, Radicale logins, Radicale storage. Exceptions to "api numbers are never used": the version check after upgrades and two anomaly alerts, which never change behaviour.

</details>

---

## Open source and licence

- Repo and module path `github.com/al-maisan/anarchy`, **public from the first commit**; private vulnerability reporting and secret scanning on.
- Licence **AGPL-3.0-or-later**, an SPDX line in every source file; `examples/` under MIT.
- A "Source" link in the page footer with version and commit (AGPL-3.0 section 13). A modified build needs `source_url`.
- Outside contributions under a CLA; no outside PR is merged before its text and check exist.
- **Neutral by rule:** no real host, domain, address, person or time zone; examples use `example.org`. Two written exceptions: the module path and the maintainer's identity.
- **Pre-push word check:** a local hook checks content, file names, messages, authors, trailers and branch names against a private word list.
- **Build:** Go 1.27 with a pinned toolchain, `CGO_ENABLED=0`, `-trimpath`, reproducible; signed tags and checksums.

<details><summary>Notes</summary>

Design sections [7](design.md#7-repository-and-process) and [11](design.md#11-project-decisions). CI uses GitHub-hosted runners only, actions pinned by hash, no secrets for jobs that run PR code, a licence allow-list (MIT, BSD, ISC, Apache-2.0, MPL-2.0) and a reproducible build done twice and compared.

</details>

---

## Effort and status

- Status: **partly implemented** (the README says what works today). The public design gives no time estimate.
- Already checked: Radicale 3.5.3 source and the six-rule rights file in a throwaway set-up; systemd options on a Debian 13 host; invite, move and cancel in Gmail; a Radicale load test with 100 tenants.
- Still to verify before go-live:
  - invites, moves and cancels in Outlook and Apple Mail (iCloud);
  - a relay that meets the mail rules;
  - CSP and Trusted Types in real browsers;
  - outbound nft rules by user in an own table;
  - ALTCHA replay handling, and tenant and route inside its signed challenge;
  - licences inside the exact release archives.

<details><summary>Notes</summary>

Design section [10](design.md#10-verification-status-as-of-2026-12-25), "Verification status". The full "not verified" list is longer; these are the items a new developer is most likely to work on first.

</details>

---

## Takeaways

1. **The public part decides nothing.** anarchy-api only turns HTTP into capped inbox entries.
2. **Every tenant is walled off:** own page name, key, state and limits; nobody learns of others.
3. **Core pulls, in a 60 s budget:** pull, turns, push, send.
4. **State first; rebuild never goes back:** GET on resume, marked events recover lost state.
5. **Many walls, not one:** isolation levels, sandboxes, nft by user, rights probe.

Read next in the [design](design.md): [§2](design.md#2-architecture) architecture, [§3.5](design.md#35-anarchy-core-private-part) core, [§3.9](design.md#39-hand-over-pull) pull, [§3.13](design.md#313-operations-and-fault-handling) keys and rebuild, [§3.16](design.md#316-tenants-in-api-and-core) tenants, [§3.17](design.md#317-radicale-accounts-rights-the-helper) Radicale, [§3.19](design.md#319-rescheduling) rescheduling, [§3.21](design.md#321-isolation-levels-operator-install-where-things-live) isolation levels.

<details><summary>Notes</summary>

Five things to remember. The design is the only source for this deck; where this deck and the design differ, the design wins.

</details>
