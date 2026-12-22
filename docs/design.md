# anarchy: design

anarchy is a self-hosted booking page for CalDAV calendars on Radicale. An operator runs it on their own server for themself and up to 100 invited people (tenants). Guests pick a free slot in a week view, confirm by email, and the appointment lands in the tenant's calendar. This document describes its design. Status: designed, not yet implemented.

## 1. Goal and scope

A self-hosted booking page like Google Calendar's appointment schedule: a week view of free slots, a booking dialog, double opt-in by email, the appointment lands in the calendar, guests can cancel and reschedule, each booking gets its own video room (optional).

Who it is for: people who already run their own server and want to give calendar and contact services (Radicale) plus booking pages (anarchy) to their social circle. Each operator serves at most 100 invited people. Operators have nothing to do with each other: no central service, no telemetry.

Words: the **operator** runs the instance. A **tenant** is one invited person with a booking page and a Radicale account; a single user is simply one tenant. A **guest** is anyone who books.

In scope: up to 100 tenants per instance, set up by the operator on the command line; one local Radicale as the only calendar server; rescheduling; English UI with all strings in one file per language. Not in scope: public sign-up, tenant logins to anarchy, an admin web page, payments, calendars outside the operator's Radicale, a "propose a new time" flow.

Rules that hold everywhere: no tenant may read, affect or learn about another tenant; tenants are known to the operator but not to each other.

## 2. Architecture

```
Guest browser ──► https://book.example.org/<name> ──► reverse proxy (TLS)
                                                   ├─ /            static web app (read-only files)
                                                   └─ /api/<name>/* anarchy-api (unix socket /run/anarchy/api.sock)
anarchy-api   user anarchy-api, no network of its own, both listeners handed over by systemd
   holds in memory only: slots and public config per tenant, inbox entries until pulled, limits, proof-of-work state
   holds no credential for calendars or mail
anarchy-core  user anarchy-core, oneshot, started 30 s after the previous run ended (timer), never reachable from outside
   pulls inbox entries from anarchy-api, pushes public data to it (sync API, 3.9)
   /etc/anarchy/tenants/<name>.toml   settings per tenant (root-owned, core reads)
   state/tenants/<name>/              request state of this tenant only
   one master key, service passwords, mail login (credentials)
   ──► local Radicale: as svc_<user> it reads <user>/calendar and reads+writes <user>/bookings
   ──► SMTP relay (any)
anarchy-provision  small root helper, the only writer of Radicale's users file (3.17)
```

One binary `anarchy` (subcommands `api`, `core`, `check`, `rebuild` and the others of 3.16), owned by root, mode 0755, writable by no service user. The subcommand is chosen before anything else runs; `api` never loads CalDAV/SMTP code paths or credentials.

The two parts talk only through the sync API (3.9): inbox entries from api to core, public data from core to api. The same code runs on one host (the default), with anarchy-api on a second machine, or with anarchy-api in a micro-VM (3.10, 3.21).

Trust boundary: anarchy-api only turns HTTP into inbox entries and decides nothing that matters. anarchy-core treats every inbox entry as untrusted. A compromised anarchy-api can read slots and public config of every tenant and learns all tenant names, can write capped inbox entries and drop unread ones; it holds no credentials for calendars or mail and no stored guest data.

## 3. Components

### 3.1 Reverse proxy (any; Caddy example in `examples/`)

- Serves the static files and forwards `/api/*` to the unix socket. Booking pages are at `/<name>/`; for `/` see 3.16. Request body cap 16 KB; timeouts (header 10 s, body 30–60 s, idle 30 s); CSP `default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; worker-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'`; HSTS, `nosniff`, `Referrer-Policy: no-referrer`.
- Tokens never appear in URLs (3.3), so access logs hold none.
- Optional per-IP limits, off by default: with `trusted_proxy` set, anarchy-api reads the client IP from the header named in `client_ip_header`; the proxy must **overwrite** that header (the Caddy example does). Per-IP counters hold salted hashes in memory only, with a short life, never on disk (mentioned in the privacy note). Behind a TCP pass-through without PROXY protocol there are no client IPs; the threat model (8) covers both setups.

### 3.2 Static web app

- Plain HTML/JS/CSS, no build step on the server. Vendored, each with its `LICENSE` next to it, licence banners kept in minified files, version and hash recorded. **Checked on 2026-12-18 against the npm packages (read, not run):** the calendar is the vanilla package `fullcalendar` 7.2.0 (MIT; `@fullcalendar/core` 7.x only holds types now), which includes the `timegrid` and `list` views and bundles Preact (MIT) and `@full-ui/headless-calendar` 7.2.0 (MIT), plus `temporal-polyfill` (MIT); styles from its static `skeleton.css`/theme files; it creates no `<style>` elements, and its only `innerHTML` is Preact's raw-HTML path, which the app never uses (no HTML content options). The proof-of-work widget is `altcha` 3.9.0 (MIT) in its CSP build `dist/external` (styles as `altcha.css`, no `<style>` elements, no blob or `data:` workers); its algorithm worker (e.g. `dist/workers/pbkdf2.js`) is served as a file from our own origin and registered by the app. Never premium FullCalendar plugins. Licences read again from the exact archives when vendoring. No `unsafe-inline`, no `blob:`, no `data:` workers. To test in a browser first.
- Reads public settings from `GET /api/<name>/config`: title, the tenant's display name, time zone, slot length, texts, privacy note. The project name is never shown to guests unless configured.
- Footer: "Source" link with the build's version and commit (embedded at build time; AGPL-3.0 section 13), and "Licences" linking the third-party notices file.
- Week view on wide screens, list view on phones; dialog: name, email, optional note; ALTCHA; then "check your inbox; no mail after 5 minutes: try again".
- `/<name>/confirm`, `/<name>/cancel`, `/<name>/reschedule` and `/<name>/nomail`: `#t=<token>&s=<slot>` in the URL fragment (never sent to the server; the slot only for display), a button sends the matching `POST /api/<name>/…`; the reschedule page shows the slot picker first. Link scanners only load the page. The answer is always 202: "you get a mail in a few minutes".
- Guest input is never shown to other visitors. All strings in one file per language (v1: English).

### 3.3 Tokens and video rooms

- **Keys.** The master key is a credential file with a number, its **epoch** (`master.1`, `master.2`, …; on disk one file per epoch in `/etc/anarchy/credentials/master/`, named by the number and loaded as one directory, so core sees `master_1`, `master_2`, …); the highest number is the current one. Each tenant's key = `HMAC-SHA256(master of that epoch, enc("token", name))`. A link of tenant A therefore never verifies for tenant B. Every request state file stores the epoch it was made under, and its links, video room and event mark are checked with the key of **that** epoch. Rotation and retiring old epochs: 3.13.
- Token = `<request-id>.<mac>`, `mac = base64url(HMAC-SHA256(tenant key, enc(id, purpose)))`, for the reschedule purposes `enc(id, purpose, generation)`; base64url without padding, 43 characters; the request ID is a lower-case UUID v4. Purposes: `confirm`, `cancel`, `reschedule` (with the generation, 3.19), and `host-reschedule` / `host-cancel` for the links in the tenant's notice mail. One lookup by ID, one constant-time compare. Derived, so a retry sends the same link; no raw token stored.
- The "never mail me again" token stands alone (no request ID) and uses its **own key credential**, which is not derived from the master key and is not rotated with it (3.18, 3.13). The same key has four uses, each as `HMAC(key, purpose || 0x00 || input)` with a fixed, different purpose string: `nomail-token` (the link), `nomail-list` (the stored hash), `label` (tenant labels, 3.14), `addr-count` (the per-address counter, 3.18). So all four survive a master-key rotation.
- Video room (if `video_url_template` is set): `room = base32lower(HMAC-SHA256(tenant key, enc(id, "video")))` cut to 26 characters (`[a-z2-7]`, 130 bits). The finished URL is written into the request state in the same write that sets `booking` and used from then on (event, mails, re-sent mails), so a later key change does not alter booked rooms. The template must be `https` with exactly one `{room}` placeholder in the path and a host from the operator's list; otherwise anarchy-core refuses to start. The URL is never logged (request ID only).
- The master keys and the never-mail key are credentials: losing a master key kills the links and event marks made under it (not booked rooms). Back them up (README).

### 3.4 anarchy-api (public code)

Go, `anarchy api`. A long-running service that keeps all its state in memory, each part with a hard cap. On one host systemd hands it two listeners (3.9); it runs with `PrivateNetwork=yes` and has no writable path. In a micro-VM see 3.10.

All routes carry the tenant name: `/api/<name>/…`. The name must be in the tenant set pushed by core; anything else gets the same 404 as a never-used name. Before the first push after a start every route answers 503.

| Endpoint | Does |
|---|---|
| `GET /api/<name>/slots` | Slots of that tenant (start times, length); 503 "try later" if its slots are stale (3.9) or the page is paused for a reason that also stops rescheduling (3.18); under the other pause reasons the slots are served with the flag "new bookings off", so guests can still reschedule |
| `GET /api/<name>/config` | Public settings of that tenant (3.12) |
| `GET /api/<name>/challenge/<route>` | ALTCHA challenge for one POST route (`book`, `confirm`, `cancel`, `reschedule`, `nomail`), expires after 5 min; tenant and route are inside the signed challenge data, so a challenge of one page or route is refused on another; difficulty raised when that tenant's recent request rate is high. Implemented with `altcha-lib-go/v2` (PBKDF2/SHA-256): the key is made new at every start, the issue time in the signed data is on the process's monotonic clock (the library's own expiry, which reads the wall clock, is not used), and solved challenges stay in a fail-closed replay cache (a fixed share per tenant) until they expire |
| `POST /api/<name>/book` | `{id, slot, name, email, note, altcha}`; refused with 503 when the page is paused or its slots are stale. `id` = UUID from the browser (retry → 202 again). Checks: ALTCHA valid, unexpired, unused; field rules (3.7); slot in that tenant's slots; limits. Stores an inbox entry; 202 |
| `POST /api/<name>/confirm` | `{token, altcha}` (3.13); form checked (`<uuid>.<base64url>`, lengths); the request ID must be in that tenant's known-ID set; own rate counter and inbox quota; inbox entry; 202 |
| `POST /api/<name>/cancel` | as confirm, type cancel |
| `POST /api/<name>/reschedule` | `{token, slot, altcha}` (3.19); as confirm, plus the slot must be in the tenant's slots |
| `POST /api/<name>/nomail` | `{token, altcha}`: "never mail me again" (3.18); 202 |

- No logins, cookies or CORS. Secrets: `sync_key` (3.9) and its own random ALTCHA HMAC key, made new at every start. Its limits come with the sync push (3.12); it cannot read any config file.
- Limits are per tenant, global, or both (table in 3.18), all in memory. They are lost on a restart; core's own caps and mail budgets on disk are the real bounds. Per-IP counters (only with `trusted_proxy`) are salted hashes with a short life (3.1). Used ALTCHA challenges are remembered until expiry.
- Inbox entries: `{format_version, type, tenant, nonce, …}`, kept in memory until core has pulled and acknowledged them; a per-tenant backlog cap and separate quotas for book and for the other types.
- Sandbox (example unit spells out every option): `ProtectSystem=strict`, `ProtectHome`, `PrivateTmp`, `PrivateDevices`, `PrivateNetwork=yes`, `CapabilityBoundingSet=`, `NoNewPrivileges`, kernel/clock/hostname/proc protections, `RestrictNamespaces`, `RestrictSUIDSGID`, `LockPersonality`, `MemoryDenyWriteExecute`, `SystemCallFilter=@system-service ~@privileged`, `RestrictAddressFamilies=none` (passed sockets still work), no `ReadWritePaths`, `MemoryMax`, `TasksMax`. Target `systemd-analyze security` ≤ 1.5.
- Memory (design caps): per tenant about 120 KB (public data 64, backlog 40, known IDs 16 at the default quota, counters 1) plus one tenant's copy during a push; × 100 = 12 MB; known IDs are at most the state quota × 40 bytes (80 KB per tenant at the largest quota of 2,000, so at most 6.4 MB more for 100 tenants); global caches about 20 MB; total at most about 40 MB, below `GOMEMLIMIT` (256 MB).

### 3.5 anarchy-core (private part)

Go, `anarchy core`, oneshot, started by `anarchy-core.timer` 30 s after the previous run ended (`OnUnitInactiveSec=30s`, `OnBootSec=`, `AccuracySec=1s`), so runs never overlap and never queue up. File lock as backup to systemd's one-at-a-time. Time limits: 3.12. One process serves all tenants; said plainly, it holds the master keys, the never-mail key, every service password and the mail login, so a core compromise exposes every tenant's calendar and bookings (not address books: service users cannot read them).

**State.** Private state in the unit's `StateDirectory=` on its own small filesystem: `incoming/`, `tenants/<name>/requests/`, the unusable log, the "never mail me again" list. Tenant settings are in `/etc/anarchy/tenants/<name>.toml` (3.6); core cannot write them. Every request state file carries a `state_version`; core refuses a newer version and `anarchy migrate` upgrades an older one after a copy.

**A run.** Four phases in this order: pull and intake; the tenant turns (calendar work and state changes only); the push; the send phase (mails and the DNS checks for them). Deadlines and what counts as a tenant's failure are in 3.16.

**Intake (safe to run twice).**
1. On start, only list what is already in `incoming/` (pulled but not yet applied); it is applied in the tenants' turns like new entries (step 3), so it never delays the pull.
2. Pull entries from anarchy-api (3.9): check `format_version` and the tenant name (unknown → unusable log: one line `<UTC time> <kind> <hash>` per entry, kinds `unknown_format`, `unknown_tenant`, `malformed`, `damaged_copy`, never the entry's content), write an own copy to `incoming/` keyed by the SHA-256 of the entry bytes (fsync file and directory), then acknowledge by hash.
3. In that tenant's turn, apply each copy to the tenant's state; delete the copy only after the state file is written (temp + fsync + rename + directory fsync).
4. Exit when no usable entry is left.

`paused` keeps one reason per cause, each set and cleared on its own; the reasons and what still works under each are in 3.18. `anarchyctl tenant pause` / `tenant resume` set the manual one.

**Request state:** `tenants/<name>/requests/<request-id>.json` (request ID: 128 random bits from anarchy-core). States: `new → confirm_sent → confirmed → booking → booked → cancelling → cancelled`, or `expired`, `taken`, `failed`; plus `rescheduling` between `booked` and `booked` (3.19). `cancelling` can also return to `booked` (step 5). One "sent" flag per mail. Mails are at-least-once; every other step resumes from the recorded state. Requests in `booking` and `rescheduling` are resumed before any new work.

1. **Slots (per tenant, every 5 min):** read the busy calendar and the bookings collection, one report each, over a time range with server-side expand (4), ignore `TRANSP:TRANSPARENT` and `STATUS:CANCELLED`, subtract busy times + buffer from the weekly windows, apply minimum notice and horizon, and push the slots with `generated_at`. Slot ID = UTC start + length, written `2026-12-21T09:00Z/30` (start to the minute, length in minutes). **Encoding:** the pushed slots are a list of runs, each "first start (minutes from a base time), number of slots"; slots in a run follow each other by the slot length. A run costs about 12 bytes. The api serves this form and the page expands it. Written as `{"base": "<UTC start of the first slot>", "len": <minutes>, "runs": [[<minutes after base>, <count>], …]}`; Go's `Expand` in `internal/slots` is the reference, with shared test vectors in `internal/slots/testdata/vectors.json` for the page. Slots follow the wall clock of the tenant's zone: a local time skipped at a DST change gives no slot, a repeated hour is offered once; an all-day event blocks its dates from local midnight to local midnight. After `expand` every time must be UTC or a date: an `RRULE`, `RDATE`, `TZID` or floating time is taken as "not expanded". Core never cuts the list: settings whose slots could not fit are refused beforehand (3.20). Size and count caps on every read. Passive capability check: an answer that still holds an `RRULE` means "not expanded": no slots, `paused` for that tenant, alert.
   **Gone events** (safety rules in 3.13): for each `booked` or `cancelling` request whose start is in the future, one `GET <bookings>/<request-id>.ics`. Only a clean 404 counts: `booked` → `cancelled` (frees the guest's booking count), a notice to the tenant that says "the guest was not told" with the guest's name and address, no guest mail; `cancelling` → `cancelled` with the guest's cancel mail (the guest asked for it). Any error: no change. A `cancelling` request whose event still exists (200) stays `cancelling`. 200 with another time (the tenant dragged the event): stays `booked`, nobody is told; state and event then differ for good, and `rebuild` and the retention follow the state. Tenants who want to move or cancel use the links in their notice mail (3.19).
2. **New request:** intake tolerance of 10 min on the minimum notice. Dedupe: same `id` **and** same email and slot = repeat, drop. Per address (normalised: lower case, `+tag` removed): a new request replaces the open one (the old link, if used, gets one mail "this link was replaced"); at most N confirm mails per address per day and M future bookings, plus a service-wide cap (numbers in 3.20). An address on the "never mail me again" list is dropped silently. Domain check: MX/A lookup with a 3 s timeout; "no such name" skips the request, a timeout retries on the next run (at most 3 times). Confirm mail: fixed text, the slot time (built from the checked slot), the link and the "never mail me again" link; no guest-supplied text. The confirm link lifetime (3.20) starts when the confirm mail was sent; a confirm counts by the time its inbox entry was taken in.
3. **Confirm:** token checked (3.3), state `confirm_sent`, not expired. Check at confirm time only: slot inside a weekly window, start in the future, no busy overlap incl. buffer (fresh CalDAV read, plus the target slots of requests in `rescheduling`). Several open requests for one slot: the first confirmed wins. Then one state write: `booking` + video URL (3.3). Then `PUT <bookings>/<request-id>.ics` with `If-None-Match: *`. 201 → `booked`. 412 → `GET`: same `UID` → `booked`; other `UID` → `failed` + alert.
   **Resume from `booking`:** `GET` first. 200 with same `UID` → `booked`. 404 → back to `confirmed` and run the confirm check again (check and `PUT` always together). Not free → `taken` + mail "no longer available". CalDAV down: stays `confirmed` with a deadline (e.g. 2 h), then `failed` + mail + alert.
4. **Booked:** core always writes the whole event from its state: `UID` = request ID, `ORGANIZER` = the service's sender address with the tenant's display name, **stored in the request state at booking and used unchanged for every later update of that booking** (a mail app was seen to ignore updates for a `UID` whose event was created with another organizer), `ATTENDEE` = guest with `RSVP=FALSE`, UTC times, `SEQUENCE` from the state (0 at booking, 3.19), summary from a template, guest data in the description (escaped), the stored video URL and the note also in their own properties (3.12), and core's own mark (3.21). A tenant's own edits to a booking event are not kept. Mails: guest confirmation with the same event (`METHOD:REQUEST`) and the cancel and reschedule links; tenant notice with the event and the tenant's own cancel and reschedule links; Reply-To of guest mails = the sender address, unless the tenant has set a reply-to of its own. Mail format: 3.12. **Replies:** some mail apps ignore `RSVP=FALSE` and show "Yes / No / Maybe / Propose new time" (seen in Gmail), and those answers go to the `ORGANIZER` address. So every mail text says "to cancel or move, use the links below; answers through the calendar buttons are not read by the booking system", and plain replies go to the Reply-To address. **Both addresses must reach someone:** each is a mailbox that is read, or one with an automatic answer that points to the links. By default both are the sender address, so one read mailbox is enough. Such replies are never silently lost.
5. **Cancel:** only from `booked` and before the start; state `cancelling` is written first (resume from it: `GET` first, then as below). `GET` first: 404 → already gone, `cancelled`. `DELETE` with `If-Match`; on 412 read the new ETag and retry once. Mails: `METHOD:CANCEL` (same `UID`, `SEQUENCE` + 1) to the guest, notice to the tenant; after a host cancel the guest's mail says "the host cancelled".
6. **Mails** are sent in the send phase (3.16), within the budgets of 3.18. Alert on SMTP 5xx and on bounce reports where the relay offers them.
7. **Clean-up:** request state, unconfirmed requests and booking events are deleted after the times in 3.20; unusable log 30 days.

- `anarchy check` (install and upgrade, not on every run): takes anarchy-core's file lock, probes the four server features (4) with a fixed probe name in a bookings collection, a date far in the past, `TRANSP:TRANSPARENT`, cleaning up leftovers of an earlier probe first; checks the settings (3.20) and probes the live Radicale rights (3.17). The gone-events pass and `anarchy rebuild` skip the probe name.
- `anarchy rebuild --tenant`: rebuilds `booked` state from the bookings collection for lost state; it takes only events that carry core's mark (3.21).
- Network: the Radicale URL, the SMTP host:port and the sync port only (example nft table, 9). CalDAV must be `https` unless the host is loopback.
- Alerts: `OnFailure=` and similar are left to the deployment (drop-ins).

### 3.6 Configuration

- **Main config** (TOML, readable by `anarchy-core` only): `public_base_url`, `public_host`; Radicale URL and the path of its users file; SMTP host, port, TLS mode (STARTTLS or implicit; TLS always required and verified, 3.12), sender address (it is also the `ORGANIZER` of every invite) and the domain for `Message-ID`; operator defaults for every tenant setting; global limits and mail budgets; allowed video hosts; `trusted_proxy`, `client_ip_header` (optional); `source_url` (overrides the default "upstream repo at the build's commit").
- **Tenant files** `/etc/anarchy/tenants/<name>.toml`, root-owned, readable by core, written by `anarchyctl tenant set` (as root) after the binary checked them: display name, title, notice address, reply-to (optional; default: the sender address), time zone, weekly windows, slot length, buffer, minimum notice, horizon, privacy-note fields, `video_url_template`, and overrides of the operator defaults. A new tenant's file offers no slots until hours are set.
- **Credentials** via `LoadCredential=`: master keys (one file per epoch, 3.3), the never-mail key, SMTP login, `sync_key`, and one directory with the Radicale service passwords (core); `sync_key` (api).
- **Changing the sender address** breaks updates of existing bookings in guests' calendars (3.5 step 4 keeps the old organizer for them, but replies would go to the old address). `anarchy check` and core refuse a changed sender address while future bookings exist, unless the operator passes an explicit flag; the flag makes the operator confirm that the **old address stays a read mailbox (or one with an automatic answer that points to the links) until its last booking is over**, because calendar-button answers to old invites still go there. As long as bookings with an older organizer exist, `anarchy check` lists each old organizer address with the date of its last booking and repeats this reminder. A switch to another relay keeps the same sender address.
- What is configurable and what is fixed, with defaults, ranges and checks: 3.20. Core refuses to start on a broken main config.
- A build marked modified (Go's embedded VCS info) refuses to start without `source_url` (AGPL-3.0 section 13; one line in the README). A build without VCS info (tarball, `-buildvcs=false`) counts as modified: it needs `source_url`, and the footer shows the version only.
- Defaults neutral; examples use `example.org`.

### 3.7 Field rules (anarchy-api and again anarchy-core)

All fields valid UTF-8, no CR/LF or control characters (rejected). `name` ≤ 100; `email` ≤ 254, exactly one bare address (`net/mail`); `note` ≤ 500; `slot` equals a current slot ID (core: 10-min notice tolerance); `id` a UUID. Mail headers built by the library from checked values; `.ics` text escaped per RFC 5545.

### 3.8 Privacy

Stored: guest name, email, note in the request state and in the calendar event in the tenant's bookings collection (both deleted after the times in 3.20); salted per-IP hashes in memory only (only with `trusted_proxy`, short life, never written to disk); keyed hashes of addresses on the "never mail me again" list; the relay and the proxy keep their own logs (no tokens, no video URLs). Copies exist on the tenant's own devices (calendar sync) and in the operator's backups. No tracking, no guest accounts, no IP logging by anarchy. Logs, status and alerts carry counts only.

Each page shows a privacy note (a required tenant field with a built-in default text): who you book with (the tenant), who hosts the page (the operator), what is stored and for how long.

The tenant's hand-over sheet says plainly what the host can read: the tenant's whole calendar and address book as server admin, and that anarchy reads the full busy calendar, not just busy times.

There is no command to erase one guest: a guest's data leaves by itself within those times, and `anarchy cancel --address <a> --no-guest-mail` removes their future bookings.

The project does not provide or enforce legal compliance. No compliance checklist is a requirement and the install path has no legal step. The README says: "Each operator is responsible for their own instance. This project gives no legal advice." Optional templates (privacy note, terms for tenants) are in `examples/templates/`, marked as optional.

### 3.9 Hand-over: `pull`

anarchy-core connects to anarchy-api and pulls; anarchy-api never opens a connection. This is the only hand-over, on every isolation level (3.21).

**Sync API** (its own listener, never exposed through the reverse proxy):

| Call | Does |
|---|---|
| `GET /sync/inbox?max=N` | up to N entries, taken round-robin over the tenants, each with its tenant name |
| `POST /sync/ack` | `{hashes}`: anarchy-api deletes these entries |
| `PUT /sync/public` | either the small message sent on every run (tenant set, pause flags, `core_time`, each tenant's `generated_at`) or one tenant's data (slots in the compact form of 3.5, public config, api limits, known request IDs; at most about 144 KB = 64 KB public data + at most 2,000 known IDs (the largest state quota, about 80 KB), which the settings check of 3.20 guarantees), sent only when it changed and for all tenants after an api restart. Replaced atomically |
| `GET /sync/status`, `GET /sync/version` | counters per tenant and the running version (3.14, 3.13) |

- **Wire format** (implemented in `internal/syncapi`, format version `"1"`; described as OpenAPI 3.1 in `docs/sync-api.yaml`): headers `X-Sync-Counter` and `X-Sync-Time` (decimal, milliseconds for the time) and `X-Sync-MAC` = base64url(HMAC-SHA256(sync_key, enc(method, request URI, counter, time, body))) with `enc` of 3.12; the request URI must be the plain path (and query), no escapes. Answers: 401 for a bad MAC (checked first), 409 `{"error":"counter"}` for a counter not above the floor, 400/404/413 for malformed calls. An inbox entry is flat JSON of strings (`v`, `type`, `tenant`, `nonce` and the fields of its type), checked with the field rules of 3.7/3.12; `GET /sync/inbox` returns each entry as a JSON string, so core hashes exactly the bytes it got. Caps: 100 entries per pull, 18 KB per entry, 20 entries per tenant in the api, 160 KB per tenant push.
- **Authentication:** every call carries `X-Sync-Counter` (strictly increasing: `max(last + 1, current time in ms)`, kept by core on disk, so even a wiped core state continues above the api's floor) and `X-Sync-Time` (core's clock), and `HMAC-SHA256(sync_key, len-prefixed method, path incl. query string, counter, time, body)`. anarchy-api accepts a call only if the MAC is right and the counter is higher than the last one it accepted; it never compares times with its own wall clock. This also stops replays. The sync format has a version number.
- **Time in anarchy-api:** staleness (a tenant whose `generated_at` is older than 15 min gets 503 on its page; this is the one place that defines "stale") is measured on its monotonic clock since the last accepted push; "now" for display and for the minimum notice comes from the last `core_time` plus monotonic time since. Its wall clock is not trusted for anything.
- **Back-pressure:** if core has not pulled for 120 s, `POST` routes answer 503 "try again later" instead of 202; a tenant whose backlog cap is reached gets 503 on its own page only. So a request is only acknowledged while core is collecting. The pages say "no mail after 5 minutes: try again".
- **anarchy-core as a client of an untrusted server:** a dedicated HTTP client: fixed address and port from the config, no redirects, no proxy from the environment, no cookies, a total deadline per call (5 s incl. body), a byte cap enforced while reading, strict decoding (unknown fields rejected, at most `max` entries whatever the answer says). Core keeps its own caps per tenant and in total (entries per pull and per day, size of the seen-list and of the unusable log); above them it drops and alerts.
- **Entry identity:** core never uses a name chosen by anarchy-api. The key for idempotency and the `incoming/` file name is the SHA-256 of the entry bytes; seen hashes kept 2 days. Core writes its own copy, then acks by hash. A lost ack or a re-sent entry changes nothing.
- **Run frequency:** a run starts 30 s after the previous one ended: pull, turns, push, send (3.16). The longest normal run is about 65 s (send phase until second 55 plus one mail of 10 s in flight); a run that hangs is stopped at 70 s and killed 5 s later (3.12). A pull that fails is tried once more inside phase 1 (up to 5 s). With that, the 30 s pause and the start time, two pulls are at most about 112 s apart, below the 120 s of the back-pressure. Long CLI commands that hold core's lock (`rebuild`, `restore-events`, a large `keys` command) stop the pulls too: `POST` routes answer 503 while they run, so pause the pages first. A timer-started core that finds the lock held exits at once and cleanly (counted as a skipped run in the status file); it never waits for the lock, so it is not a unit failure. Slots are recomputed per tenant every 5 min and after each booking, move or cancel. An unreachable anarchy-api is not a unit failure: core counts misses, alerts once after N and once on recovery.
- After an api restart there is no public data: 503 until the next push (≤ 30 s). Entries not yet pulled are lost on a restart: normally up to 30 s of them, at worst about 2 minutes (a long core run plus the back-pressure delay).

**On one host** (isolation level 1):

| Part | Rule |
|---|---|
| `anarchy-api.socket` | Unix socket for the proxy (proxy's group, 0660), `FileDescriptorName=public`. No IP address on the public path |
| `anarchy-sync.socket` | `127.0.0.1:<port below 1024>`, `FileDescriptorName=sync`. Its `ExecStartPre=` checks that the nft rules are loaded and that `net.ipv4.ip_unprivileged_port_start` is above the port: without them the port is not even bound |
| Why TCP for sync | anarchy-core must not get `AF_UNIX` (3.12), so it cannot use a unix socket |
| `anarchy-api.service` | `Requires=`/`After=` both sockets. Runs all the time. `PrivateNetwork=yes`, `RestrictAddressFamilies=none`, no writable path. Tells the sockets apart by name and stops if one is missing. Own small connection cap and timeouts on the sync listener |
| nft (exact rules in `examples/`) | On `lo`, for the sync port: accept packets of open connections (`ct state established,related`); for new connections accept only core's user; drop the rest |
| Watchdog | 3.12; on one host it stops both socket units and the api service |
| `sync_key` | Credential of both units. The real wall is the HMAC with it and the counter; nft is the second layer |

Accepted on one host: every local process can try the sync port (the HMAC holds it); a broken reverse proxy, which may bind low ports, could play anarchy-api towards core while the socket unit is down (it would get public data and known IDs and could feed entries past the proof-of-work; core treats every entry as untrusted and its budgets hold); a firewall reload that removes the anarchy table takes all pages down until the watchdog has loaded it again. Considered and left out: signing the api's sync answers; it is one more mechanism for a small gain, since a fake api gets only public data and known IDs and core distrusts every entry anyway.

### 3.10 Running anarchy-api in a micro-VM (`examples/microvm/`)

Optional (isolation level 3, 3.21), for hosts that hold other sensitive data.

- **Guest:** a kernel image of the host's distribution (copied, not booted from `/boot` directly) and an initramfs with only the static `anarchy` binary. No disk, no shell, no package manager; the project ships the build script only, never a ready image (kernel modules have their own licences).
- **Init (`anarchy init`, PID 1):** loads the needed modules in the order the build script wrote (resolved from the kernel's `modules.dep`, unpacked; virtio core, ring, PCI or MMIO helpers, failover modules for the network driver, random-device core), configures the one interface by netlink (IPv4 only; `ip=` on the command line cannot work with a modular driver), turns off further module loading, then starts `anarchy api` as an unprivileged user with no capabilities, `no_new_privs` and a system-call filter. Kernel command line: `lockdown=confidentiality panic=-1 console=ttyS0`.
- **Walls:** the unprivileged api process must (1) break the guest kernel, then (2) KVM in the host kernel or QEMU. QEMU's sandbox covers only the QEMU path, not the host's KVM code.
- **Devices:** one virtio-net (host-only tap), virtio-rng, a serial console; nothing else (`-nodefaults`, `-no-reboot`, `-monitor none`, `-display none`, `-serial stdio`; the `microvm` machine type with virtio-mmio to be tried, else a PC machine). Guest panic or out-of-memory ends QEMU; systemd restarts it.
- **QEMU unit:** own user, `Group=kvm` as primary group (so `PrivateUsers=yes` keeps `/dev/kvm` access), `-sandbox on,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny`, systemd sandbox with `PrivateDevices=yes` + `BindPaths=/dev/kvm /dev/net/tun` + `DeviceAllow=` for both (required, no fallback; 3.12); `RestrictAddressFamilies=none` (verified in unit files on Debian 13; `systemd-run -p` rejects it), log rate limit (the guest controls the serial output).
- **Tap:** created by a separate root oneshot (safe to run twice): persistent tap **owned by the VM user**, address set, IPv6 off on it, up. QEMU attaches by name (`-netdev tap,ifname=…,script=no,downscript=no,vhost=off`), needing no capability or socket.
- **Secrets:** no ALTCHA key is delivered: anarchy-api makes a random one at start (a restart voids challenges younger than 5 min). `sync_key` comes to the QEMU unit via `LoadCredential=`; an unprivileged `ExecStartPre=` (the VM user, which may read its own credential anyway) packs it into a tiny second cpio and joins it to the unchanged base image in the unit's own `RuntimeDirectory=` (0700); `-initrd` points to the joined file. No root step writes anywhere for the VM. Nothing secret on the command line, in the base image or in a shared file.
- **Firewall (example):** match the tap by interface name in input, forward and output (covers IPv6 and spoofed sources): from the guest only replies; no forwarding; to the guest only the proxy's user (API port) and anarchy-core's user (sync port). The VM unit requires the unit that loads these rules and refuses to start without them.
- **Proxy facing a hostile backend:** response-header allowlist, no upgrades, size caps and timeouts on `/api/*` (3.12).
- To verify on the target: module list and order; modules still signed after unpacking and accepted under lockdown; netlink setup; seccomp + lockdown with the Go runtime; a second cpio appended to a compressed one is read; guest clock; QEMU with an attached tap under `RestrictAddressFamilies=none`; the `microvm` machine type.

**Option: anarchy-core in a second micro-VM.** For hosts where no booking code should run on the host kernel at all. The core VM is built the same way (host kernel copy, initramfs with the binary, no disk) plus a small fixed-size data disk for its state (`tenants/<name>/requests/`, `incoming/`, seen hashes). Its network: one tap with rules by interface name: to the api VM's sync port (routed by the host between the two taps, nothing else), to the CalDAV server, TCP to the SMTP port on public addresses and DNS to fixed resolvers (the host forwards and source-NATs only these), nothing inbound. Credentials (service passwords, SMTP, master keys, never-mail key, `sync_key`) via the same second-cpio hand-over; the state disk then holds guest data and needs its own backup decision. What remains on the host: the proxy and two sandboxed QEMU processes. Costs: forwarding and NAT on the host, a second image and unit, a data disk, more checks. Not the default.

### 3.11 Enforced by infrastructure

- **Refuse to start without the security setup:** every anarchy unit has an `ExecStartPre=` check (example in `examples/`) that the outbound rule table is loaded and, for the VM unit, that the tap rules exist; missing → the unit fails, nothing starts. The checks live outside the application code. On one host the check for the sync port sits on the sync socket unit (3.9), so the port is not even bound without the rules.
- **Resource limits by systemd, not only by the app:** `MemoryMax=`, `TasksMax=`, `CPUQuota=` (e.g. 25 % per unit), `IOWeight=` low; anarchy-core's state directory on **its own small filesystem** (example: a fixed-size ext4 image with a fixed inode count, mounted by a mount unit with `nodev,nosuid,noexec`), so a full state cannot fill the host's disk or inodes; journal rate limits per unit.
- **Security settings tested in CI:** `systemd-analyze security --offline=true --threshold=…` on every example unit fails the build above the agreed score.
- **Acceptance script** (`examples/acceptance/`): runs the isolation checks (blocked ports, hidden paths, sockets, the sync port on every isolation level, VM reachability, limits, resolver) and a synthetic booking end to end; exit code and a short report. Meant to run at go-live, after every upgrade (package-manager hook) and weekly (timer), with an alert on failure. The relay compare test of 3.12 is one of the go-live tests and is run again after every relay change.
- **Availability-only calendar access:** not possible with the shipped rights file on Radicale 3.5.3 (no busy-only right): anarchy reads full events of the busy calendar (4); it needs start and end times only.

### 3.12 Hardening details

**Reverse proxy** (3.1):
- On `/api/*` an **allowlist** of response headers: pass only the status, set `Content-Type: application/json`, `Cache-Control: no-store` and the security headers of 3.1 from the proxy itself; drop every other backend header (`Set-Cookie`, `Location`, `Refresh`, `Strict-Transport-Security`, `WWW-Authenticate`, `Access-Control-*`, `Clear-Site-Data`, `X-Accel-*`/`X-Sendfile`, `Content-Security-Policy`, …). No `Upgrade`/WebSockets, no streaming; backend response caps (header 8 KB, body 256 KB) and timeouts (connect 2 s, total 10 s).
- Proxies without a wildcard header removal (e.g. older Caddy) list every header to drop; a response-body cap may not exist in the proxy (then write that down and rely on the backend's limits); the proxy also strips the `Upgrade` and `Connection` request headers on `/api/*`.
- If the proxy also serves other sites, a proxy compromise affects them too. Prefer a dedicated, sandboxed proxy instance (own user, no shared keys, no admin API, `MemoryMax`, `TasksMax`); where one instance must serve several sites, the operator accepts that risk (threat model, 8).

**anarchy-core sandbox** (3.5; example unit spells out every option): `ProtectSystem=strict`, `ProtectHome=yes`, `PrivateTmp=yes`, `PrivateDevices=yes`, `ProtectProc=invisible`, `ProcSubset=pid`, `CapabilityBoundingSet=`, `NoNewPrivileges=yes`, `MemoryDenyWriteExecute=yes`, `RestrictNamespaces=yes`, `RestrictAddressFamilies=AF_INET AF_INET6` (no `AF_UNIX`, so no path or abstract unix sockets; pure-Go DNS with `CGO_ENABLED=0` and stdout logging need none: to test), `SystemCallFilter=@system-service ~@privileged`, `LockPersonality=yes`, `RestrictRealtime=yes`, `RestrictSUIDSGID=yes`, `PrivateIPC=yes`, `PrivateUsers=yes`, limits of 3.11.

**anarchy-core as a client:**
- CalDAV: dedicated HTTP client, no redirects, no proxy from the environment, total deadline per call (4 s for every call; never past the end of the tenant's turn, 3.16), response byte cap (e.g. 2 MB), XML parsed with Go's `encoding/xml` (no entity expansion) with a depth limit; iCalendar objects with a size and component-count cap.
- SMTP: TLS 1.2 or newer, certificate and host name verified; with STARTTLS the session fails if the server does not offer it (no plaintext fallback); implicit TLS preferred where the relay supports it; deadline per message (connect 5 s, whole exchange 10 s) and a cap on server reply size. `Message-ID` is always built with the configured domain, never with the host name (a library default put the host name there in a test, and the relay copied it into another header).
- **Mail format:** `multipart/alternative` with a `text/plain` part (UTF-8, fixed strings, no HTML) and, for invite mails, a `text/calendar; method=REQUEST` or `method=CANCEL` part. A separate `.ics` attachment is optional and off by default.
- **What the relay must do** (a relay that was tried failed all three): no tracking (no open pixel, no rewriting of links); no `List-Unsubscribe` header of its own (an unsubscribe at the relay would block every later mail from the sender to that guest, also booked and cancel mails); the MIME structure delivered as sent (it turned `text/plain` into HTML). Go-live test, repeated after every change of relay or relay settings: send each mail kind through the relay to a test mailbox, fetch the delivered message and compare it with what was sent, exactly the parts of the mail format above: no pixel, no added `List-Unsubscribe`, links unchanged, the `text/plain` part and the `text/calendar` part intact.
- The core unit has `TimeoutStartSec=70` and `TimeoutStopSec=5` (a oneshot otherwise waits for ever, and systemd's default would wait 90 s more after the stop signal before it kills), so any hang becomes a failure and fires `OnFailure=`. anarchy-core keeps its own run budget below that (60 s; split in 3.16): after it, no new work is started; the rest waits for the next run.
- DNS (MX/A check, in the send phase): bounded concurrency (e.g. 4) and a total time budget per run (e.g. 8 s); requests whose lookup did not finish are retried on a later run (at most 3 times).
- Outbound rules (9): SMTP port only to public addresses (loopback, RFC 1918, link-local, CGNAT, ULA dropped), DNS only to fixed resolvers. A compromised core can still send data out by mail or DNS queries; accepted (5).

**Booking abuse** (3.5 step 2):
- Rate-limit key per address (also the input of the never-mail list and the address counter): Unicode NFC, lower case, `+tag` removed, and for `gmail.com`/`googlemail.com` dots removed too and `googlemail.com` read as `gmail.com` (the delivery address is never changed).
- Caps: confirm mails per domain per day (e.g. 20; large providers count by the full key, not the domain); **caps per tenant** on future bookings (a share of the slots in the horizon) and on new bookings per day and per week (defaults in 3.20; there is no global booking cap); when reached, that page is `paused` with reason `bookings_cap` and the operator gets an alert.
- Bulk clean-up after an attack: the `cancel` commands of 3.16.
- ALTCHA: the replay cache is **fail-closed**: when full, `POST /api/<name>/book` answers 503, entries are never evicted before they expire; difficulty scales with the rate of both `GET /api/<name>/challenge` and `POST /api/<name>/book`.
- The SMTP account is used for anarchy only (bounces cannot hurt other mail).

**Requests and state** (3.5):
- Every inbox entry carries a random per-submission `nonce` (made by anarchy-api). The seen-hash filter then only drops transport replays of the same submission; a guest's retry is a new submission and goes to the state machine, which is idempotent.
- Timestamps from anarchy-api are never trusted; all expiries use anarchy-core's intake time.
- Cancel while CalDAV is down: state `cancelling` with a retry deadline (e.g. 2 h, and never past the slot start); at the deadline, or when the start has passed, back to `booked` (the event still exists), mail to the guest "could not cancel, please try again or reply to this mail" and an alert to the operator. The cancel link stays valid; the booking count is not freed. Accepted rare double fault: `DELETE` succeeded, core crashed before the state write, CalDAV is down until the start passes: the request returns to `booked` for a deleted, past event and the guest gets a wrong "could not cancel" mail (counts are unaffected: only future bookings count). A retry of a cancel in `cancelling` changes nothing.
- On core's state filesystem `requests/` is kept apart from the bulky parts: `incoming/`, the unusable log and the seen hashes have caps far below the filesystem size (e.g. 25 % in total), so junk cannot fill the space that booked requests need. Unusable-entry alerts are deduplicated across runs (one per kind per day).
- CLI subcommands refuse to run as root; root calls them through `anarchyctl`, which runs them as `anarchy-core` in a transient unit with the core unit's sandbox and credentials (3.13), so no root-owned files appear in its state.

**Field rules** (3.7, stricter):
- `email`: exactly a bare address: `net/mail` result with empty name, raw input equal to the parsed address, no quotes, spaces, `;`, `:`, `\`, `<`, `>`; an ASCII domain (an IDN domain is refused: it is the same mailbox as its `xn--` form, and two spellings would give two never-mail and limit keys).
- `name`, `note`: reject Unicode categories `Cc` and `Cf` (incl. BiDi overrides `U+202A`–`U+202E`, `U+2066`–`U+2069`) besides CR/LF, and `Zl`, `Zp` (line and paragraph separators break lines in mails and `.ics` files) and `Co` (private use); checked on the raw value, before NFC and the whitespace rules. In fact an allowlist (`fields.Allowed`): letters, marks, numbers, punctuation, symbols and plain spaces only; never U+FFFD, the invisible-by-default letters (Hangul fillers and similar) or the blank braille pattern. The joiners ZWNJ/ZWJ are refused too, also in Persian or Indic names (decided: such guests spell their name without them). A name needs at least one letter or digit; the encoded-word marker `=?` is refused. Implemented in `internal/request`.
- iCalendar: text values escaped per RFC 5545; parameter values (e.g. `ATTENDEE;CN=`) encoded per RFC 6868 and quoted, `"` never raw.
- The video URL and the guest's note each go into an own property (`X-ANARCHY-VIDEO-URL`, `X-ANARCHY-NOTE`), never only into the description; what `anarchy rebuild` accepts is in 3.21.

**HMAC encoding** (3.3, 3.9): `enc(…)` is the fields in the order written; every variable-length field (a string) is prefixed by its length as a 4-byte big-endian unsigned integer, a number (the generation) is 8 bytes big-endian without a length. Implemented and documented in `internal/keys`, with test vectors in `internal/keys/testdata/`. The never-mail key uses `HMAC(key, purpose || 0x00 || input)` instead (3.3); its address input is the normalised address key of "Booking abuse" above (`fields.AddressKey`), so an opt-out covers every spelling of the address.

**Configuration split** (3.4): per tenant, core pushes a public part (served by `GET /api/<name>/config`: title, texts, time zone, slot length, privacy note) and an api-only part (limits, `trusted_proxy`, `client_ip_header`; never served).

**Micro-VM** (3.10):
- Secret hand-over: no root step is involved (3.10): the VM user joins its own credential into its own `RuntimeDirectory=` (0700, removed by systemd when the unit stops). Alternative to test: QEMU `fw_cfg` (`-fw_cfg name=opt/anarchy/sync_key,file=%d/sync_key`), read by `anarchy init` from `/sys/firmware/qemu_fw_cfg/`.
- `anarchy init`: minimal; all file descriptors `CLOEXEC`; reads `sync_key`, deletes it from the initramfs and remounts the root read-only; starts `anarchy api` as a separate process with its credentials set before exec (uid, gid, no supplementary groups, no capabilities, `no_new_privs`); the api installs its seccomp filter with `SECCOMP_FILTER_FLAG_TSYNC` (all runtime threads); init reaps children and powers the VM off when the api exits (QEMU ends, systemd restarts it).
- CPU and devices: `-cpu host,-vmx,-svm` (no nested virtualisation inside the VM; also turn nested off on the host if nothing else needs it); `virtio-rng` rate-limited (`max-bytes`, `period`); `microvm` machine type preferred (fewer emulated devices).
- `PrivateDevices=yes` + `BindPaths=/dev/kvm /dev/net/tun` + `DeviceAllow=` is **required**: if it does not work on the target, the deployment is not done until it does (no `PrivateDevices=no` fallback).
- Tap link: ARP off on both ends with static neighbour entries and fixed MAC addresses (host side set on the tap, VM side `-device virtio-net…,mac=`); `anarchy init` takes the host's MAC and IPs from the kernel command line (e.g. `anarchy.host=<ip>,<mac>`; not secret); `accept_redirects=0`, `send_redirects=0`, IPv6 off on the tap; forward chain drops `iifname` **and** `oifname` of the tap; from the tap only replies to host-initiated connections, ICMP from the tap limited to the error types those connections need, with a rate limit; a raw-table rate limit on new packets from the tap (protects the host's conntrack table).
- **Firewall watchdog (every isolation level, not only the micro-VM):** a root timer (every 30 s) and a hook on firewall reloads check that the anarchy table and tap rules are present; if not, they first load the anarchy table again; if that fails they stop anarchy-api (level 1: both socket units and the api service; level 2: the same on the second machine; level 3: the VM unit) and alert ("anarchy-api stopped; start it again once the rules are back": nothing restarts it automatically). The timer is ordered after the unit that loads the rules. The check at start stays.

### 3.13 Operations and fault handling

**Clock (anarchy-core):** core units `Wants=`/`After=time-sync.target` (README: enable the wait-for-sync service). Core stores the time of its last run; if "now" is before it or more than 3 days after it, the run changes nothing, sets `paused` (reason `clock`) and alerts until `anarchy resume --accept-clock`. Clean-up never deletes in a run that saw a clock step. A host that was off for more than 3 days comes back paused for this reason: check the clock, then `anarchy resume --accept-clock` (README).

**CLI (list in 3.16):** called by root through `anarchyctl` (in `examples/`), which starts the subcommand as a transient unit with the same user, sandbox, credentials (`LoadCredential=`), mounts, resolver file and file lock as the core unit (one shared drop-in for both, so they cannot drift). The binary itself still refuses to run as root. Tested under the full sandbox.

**Confirm/cancel flood:** `POST …/confirm`, `…/cancel`, `…/reschedule` and `…/nomail` also require an ALTCHA solution (the pages have a button anyway). Core pushes the set of request IDs that may still receive a confirm or cancel (open, booked, and expired within the last day so the "link expired" mail can be sent), and pushes it **before** it sends the mail that contains the link (with the sync push, one set per tenant); anarchy-api drops tokens with unknown IDs and repeats of the same token before counting. A full quota returns 503 and raises an alert.

**Gone events, safely (per tenant):** before the pass, check that the bookings collection exists and answers. Candidates are taken from the step-1 read (requests whose event was not in it), then confirmed with one `GET` each. If more than 2 bookings are gone in one pass, change nothing, set `paused` (reason `gone_mass`) and alert; `anarchy gone --apply --tenant` accepts them, `anarchy restore-events --tenant` re-`PUT`s them from request state (after a CalDAV restore).

**Alert contract:** (the outbox is untrusted input for the sender, see below) core keeps alert state on disk (kind, first seen, last sent) and hands each **new** alert out exactly once: a file in an `alerts/` outbox (kind, time, short text; never guest data) that the deployment's alert sender delivers and deletes, plus "resolved" once on recovery. Persistent faults (CalDAV or SMTP down, anarchy-api unreachable) do not fail every run; only an unexpected error or a hang fails the unit (`OnFailure=`, deduplicated by the deployment). Alerts are not sent only by mail (SMTP may be the thing that failed).

**Alert sender (deployment component, rules for its example):** it never runs as root and treats core's outbox exactly like core treats the inbox: open the outbox directory once, `openat(O_NOFOLLOW|O_NONBLOCK)` each entry, regular files only, size cap (e.g. 1 KB), the alert kind must be one of the fixed list (3.14), and the sender builds the message text itself from kind, time and counts (never copies file content into the message); deletes with `unlinkat` on the directory handle; a per-day message cap; an entry it cannot remove is logged once and skipped, never retried in a loop. It runs as its own user (or `DynamicUser=`), the channel credential via `LoadCredential=`, write access to the outbox only, the same hidden paths as the other units, outbound only to the alert service. The path unit that starts it has a short-interval start limit, and a timer is the backup. Tests: a symlink, a FIFO, a directory, an oversize file and a swapped `alerts/` directory change nothing outside the outbox and send nothing unexpected.

**VM restart (micro-VM):** the VM unit uses `Restart=always`, `RestartSec=5`, and a start limit (e.g. 5 starts in 2 min) so a boot loop ends in a failed unit and one alert. A VM panic, VM out-of-memory and api exit all end QEMU with status 0, so `on-failure` would not restart it. An explicit stop (operator, firewall watchdog) is not restarted. Tests: VM reset, VM panic, api killed, VM out-of-memory → VM back within 30 s, 503 until the next push, then normal. The same restart policy holds for the api unit on one host.

**Upgrades:** an anarchy release upgrade (package hook or the documented operator step) restarts anarchy-api (micro-VM: builds the VM image for the current kernel, switches `current`, restarts the VM) and checks recovery; the acceptance script compares the version and commit the running api reports (`GET /sync/version`, authenticated) with the expected release. Kernel upgrades keep using the kernel hook. Request state files carry a `state_version` (3.5).

**Request bodies:** anarchy-api's own HTTP server limits every request: header read 5 s, body read 10 s, idle 30 s, header size 8 KB, body 16 KB enforced while reading (declared `Content-Length` checked early; chunked bodies are rejected with 411, 3.15). The proxy's limits are an extra layer, not the limit.

**Proxy test:** for the response-header allowlist (3.12) `validate` is not enough: test against a fake hostile backend (odd headers, a `101` answer, over HTTP/1.1 and HTTP/2). Proxies that do not apply header rules to `101` answers must turn a `101` from the backend into `502`.

**Stale slots:** defined in 3.9, per tenant; pushes of `generated_at` keep coming while CalDAV is down, so a page whose calendar cannot be read goes stale and recovers by itself.

**State details:** (a) a request in `booking` while CalDAV is down stays there until a clean `GET` decides (200 → `booked`, 404 → re-check); its deadline never moves it to `failed`, because the `PUT` may have worked. (b) `confirmed`, `booking` and `cancelling` count, like `rescheduling`, towards the per-address and per-tenant booking caps, which are checked again at confirm time. (c) Waiting `confirmed` requests are resumed in the order of their confirm intake time. (d) All counts are derived from the request files; mail budgets count the sends recorded there as taken by the relay or of unknown outcome (3.16); replaced requests stay on disk until their day is over.

**Mail failures and outcomes:** 4xx or timeout → retried by the rule of 3.16 until the request expires; 5xx → stop, mark that mail failed, alert; a 5xx on the confirm mail ends the request. One "link expired, please book again" mail per expired request whose link is used. "Try again" in the dialog makes a new `id`; a repeat of an old `id` after expiry is dropped.

**Rebuild:** what `anarchy rebuild` accepts, which mails it marks as sent and which it sends again (the links mails) is in 3.21; it prints what it restored. **`rebuild` adds and reconciles, and never moves state backwards.** It creates request state for marked events that have none. For a request that already exists it compares with the event: when the event's valid mark shows a higher `sequence` or `generation`, or another epoch, it takes the event's values (time, `sequence`, `generation`, `reschedule_count`, epoch, `ORGANIZER`) and clears `rekey` flags that no longer apply; when the state is the newer one, it leaves the request as it is. **Recovery of lost state.** With a backup of core's state (of any age): restore it, run `rebuild` for all tenants, which adds the bookings made after the backup, then `warm` if Radicale's storage was restored too, then `check`. Without a backup: `rebuild` for all tenants, then `warm`, then `check`; this path is the one the design guarantees (3.21). A request that was cancelled after the backup comes back as booked while its event is gone; the gone-event rule (3.5 step 1) then sets it to cancelled, and in the first pass right after a restore it sends no "the guest was not told" notice to the tenant, because the guest was told when the cancel happened. **Also after a restore:** mails that were sent after the backup may go out a second time (mails are at-least-once); the "never mail me again" list is not overwritten by the backup's older copy: the two are merged, so nobody who opted out since gets mail again (deliberate: an address removed with `nomail --remove` after the backup is blocked again and has to be removed again, which fails toward "don't mail"; the other way an opt-out would be ignored); the scan before a key file is removed (above) reads the events and is not affected by an old state.

**Sync counter below the api's floor** (core's clock was ahead, then corrected, and core's state was lost): anarchy-api answers with a distinct status; core alerts "restart anarchy-api" (micro-VM: the VM) instead of counting it as unreachable.

**Boot details (to verify):** `-accel kvm` explicitly (no fall-back to emulation); `anarchy init` passes module parameters itself when loading modules.

**Key rotation.** `sync_key`: change it on both sides, restart both. ALTCHA key: restart anarchy-api. Master key, by **epochs** (3.3):
- **Who writes key files.** Only a root step of `anarchyctl keys`, under core's file lock: exactly 32 random bytes, mode 0600, written as temp file + fsync + rename. The highest epoch ever used is kept in `/etc/anarchy/key-epoch`; `keys add` never goes below it, also after a restore of older credentials. Core refuses to start when a master key file has the wrong length or when more than three exist (four while the record of `replace-all` exists, below). Holes in the numbers are fine: the current epoch is the highest file present.
- `anarchyctl keys add` makes the next epoch. New requests use it. Nothing existing breaks: every request state file stores its epoch, and the event mark carries it (`<epoch>.<mac>`), so old links and old marks are still checked with their own key.
- Core accepts the current epoch and **at most two older ones**; `keys add` refuses while two older ones exist.
- `anarchyctl keys retire <epoch>` removes an old key; it refuses the current epoch. Without `--force` it also refuses while a request state file or a future booking still uses that epoch (it prints the count); they age out by the retention times (3.20).
- **`--force` re-keys instead of killing.** A request is **live** when it is in any state from `confirmed` to `cancelling` (so also `booking`, `booked`, `rescheduling`) and its slot end is in the future. Each live request of that epoch is moved to the current epoch in one state write that sets the new epoch, a `rekey` flag, hashes of its old tokens, and two mail flags: "guest links unsent" and "host links unsent" (a `confirmed` request has no links yet and gets no mail flags). Unconfirmed requests of that epoch are ended (`expired`: nobody has confirmed that address); requests that are over just lose the epoch. In the tenant's next turn core rewrites the event with the new mark and clears `rekey` (a crash resumes from the flag). **The key file is removed only when no `rekey` flag is left**: the command prints the count and is run again until it is zero (a tenant on hold delays this by up to an hour). So no event is ever left with a mark that nothing can check.
- **The links mails.** Each guest gets one mail with new links (from the guest flag); each tenant gets one mail that lists all its bookings with their new links (it clears the host flags of the bookings it lists). They are sent like every other mail, **soonest slot first**, and use **at most half of the global total per day**, so confirm, booked and cancel mails keep going; they do not count against the tenants' budgets. The command prints how many days they need and what waits. **A click on an old link** (its hash is in the state) is not dropped silently: the links mail is sent again, at most once per day and **at most 3 times per request in all**; after that the click is dropped. Re-sends never go before first sends. (After a leak the attacker can forge old tokens; this bounds what he can make us mail.) A guest on the never-mail list gets none and must reply to the tenant to cancel or move.
- **After a leak of the credential directory** (every epoch is known to the attacker): one command, `anarchyctl keys replace-all` (also in the runbook, 3.15). Its root step first writes a record `/etc/anarchy/replace-all` with the target epoch, then the new key file. It moves the live requests of **every** older epoch straight to the target epoch, so nothing is re-keyed onto a leaked key and nobody is mailed twice. **While the record exists core accepts four key files, and a second call (or a call after a crash) resumes:** it first writes the target key file if it is missing, adds no further epoch, moves only requests not yet on the target epoch and prints the count. The call that finds no `rekey` flag removes the old key files and then the record. While the record exists `keys add` and `keys retire` refuse, and `anarchyctl status` and the daily summary show "replace-all unfinished"; so a leftover record cannot make a later `replace-all` resume to an old, by then leaked, target.
- **Removing a key file never trusts the state alone.** Before a key file is removed (`retire`, `retire --force`, `replace-all`), core scans every tenant's bookings collection, reading only the mark property, and refuses while any event still carries that epoch. Runbook: after a restore of core's state, run `rebuild` before going on with `retire` or `replace-all`.
- **The never-mail key is separate and is not rotated**, so the list, the tenant labels and the address counter stay valid whatever happens to the master keys. If it leaks, someone could test whether an address is on the list or put addresses on it (`nomail --remove` undoes that), test guessed page names against the tenant labels, and test addresses against today's counter file. Changing it empties the list, changes every tenant label (open alerts must be closed by hand) and resets the counter; the operator may choose that after such a leak.
- Booked video rooms never change (the URL is stored in the state).

### 3.14 Monitoring: status file, alerts, summary, heartbeat

No metrics stack and nothing new listening. Everything rides on files the existing units already write, and on the deployment's existing alert channel.

**Status file and export layout.** Rule: **nothing a proxy serves may lie in a directory that anarchy-core or the alert sender can write.** The export directory (e.g. `/var/lib/anarchy/export`) is `root:root 0755` (created by `tmpfiles.d`; no root process touches it at run time). Inside: `status/` (owner anarchy-core, 0755) where core writes `status.json` (0644, counts only) by temp + rename; `alerts/` (owner the alert sender, group anarchy-core's primary group, mode 3770, files 0644: core creates entries, the sender reads and deletes them) for the outbox. The heartbeat file lives elsewhere (3.14 Heartbeat). No shared group, no ACL. `anarchy status` (through `anarchyctl`) prints the status file. Content (counts, times and states only; never guest names, addresses, notes, tokens, IDs that identify a guest, room names or IP addresses):

- times of the last successful run, pull, push, slot computation, CalDAV read, mail sent; the run duration;
- requests by state with the age of the oldest request per state;
- counts for today and the last 7 days: booked, cancelled, expired, taken, failed, replaced;
- mails sent / failed / retrying per kind (confirm, booked, moved, cancel, tenant notice, expired-link), and the confirm and total mail budgets used in %;
- CalDAV and SMTP: error count today, last error class (timeout, TLS, 4xx, 5xx), last latency;
- DNS (MX/A) lookups: failures and timeouts today;
- caps: per-tenant booking caps and per-domain caps hit today;
- `paused`: reasons with the time each was set;
- unusable inbox entries today; clock-step events; alerts raised and resolved today;
- disk and inode use of core's state filesystem in %;
- values reported by anarchy-api (below), the time of the last successful pull and push, the sync errors by kind (unreachable, auth, counter below floor, caps hit).

Counts are also kept per tenant. A tenant never appears by name: status file, alerts and summary use an opaque label `t-<8 hex>` (hash of the name, keyed with the never-mail key and an own purpose string, so it does not change when master keys are rotated), `anarchyctl status` maps it back, and the alert sender accepts the label only in this fixed format.

**What anarchy-api reports** (`GET /sync/status`, authenticated like every sync call): version and commit, uptime, in-memory backlog and its cap, back-pressure 503s today, ALTCHA challenges issued, solved, failed and replayed today, requests refused by field rules, body/header caps hit. These are the api's own claims: core shows them in the status file under `api_reported` and uses them for nothing else (no decision, no budget, no alert threshold is ever based on them, except the version check after upgrades, 3.13). A hostile api can make them look calm or alarming; core's own counts are the ones that matter.

**Alerts** (through the alert contract of 3.13: one message when an alert kind starts, one when it resolves, nothing in between; the thresholds are config keys with these defaults):

| Alert | Fires when | Resolves when |
|---|---|---|
| core stalled | no successful core run for 10 min (checked by the deployment's watchdog, not by core itself) | a successful run |
| anarchy-api unreachable | 5 pulls in a row fail | a pull succeeds |
| CalDAV down | 3 runs in a row with a CalDAV error | a clean CalDAV read |
| SMTP down | 3 mails in a row fail with timeout or 4xx, or any 5xx | a mail is accepted |
| mail budget | confirm or total budget at 80 %, again at 100 % | the next day |
| booking caps | a tenant's booking cap is reached (that page is `paused`) | cap no longer reached |
| stuck request | a request stays in `confirmed`, `booking`, `cancelling` or `rescheduling` longer than 30 min | it leaves that state |
| failed requests | any request ends in `failed` | (one alert per day with the count) |
| paused | any `paused` reason other than budgets and caps (`clock`, `gone_mass`, `no_expand`, `manual`, `error`, `config`, `quota`) | the reason is cleared |
| clock step | 3.13 | `anarchy resume --accept-clock` |
| disk | core's state filesystem at 80 % space or inodes | below 70 % |
| unusable entries | more than 20 unusable inbox entries in a day | the next day |
| VM restart loop (micro-VM) | the VM unit hits its start limit, or restarts more than 3 times in an hour (slow crash loops never reach the start limit) | the unit runs again / an hour without restart (deployment) |
| firewall watchdog | rules missing and not loadable again; anarchy-api stopped (3.12) | operator restart |
| certificate | the public certificate expires in less than 14 days (checked by the external probe) | renewed |
| external probe | the public page or `/api/<name>/config` of a probe tenant fails from outside (deployment) | it works again |
| tenant failing | a tenant's turns fail with a parse error, a cap or a panic, or its slots stay unrefreshed for 6 hours by the clock of 3.16 | its slots were refreshed |
| tenant on hold | a killed run named this tenant (3.16) | the hold ends |
| calendar too large | a tenant's busy calendar is above the size guideline (found by `warm`, 3.17) | below it at the next `warm` |
| unknown page names | many requests for names that do not exist (reported by anarchy-api) | the next day |
| Radicale logins | many failed logins (3.17) | the next day |
| Radicale storage | its filesystem at 80 % (3.17) | below 70 % |

Alerts carry the kind, the time and counts only. Tenant-caused alerts are capped (3.16).

**Daily summary.** Once a day (deployment timer, e.g. 07:00 local) core turns the status file into a short text with yesterday's counts, budgets, open requests by state, any paused reasons and the open alerts, and hands it to the same alert sender. A missing summary is itself a signal ("silence means broken"): see the heartbeat.

**Heartbeat and dead man's switch.** Who notices if a piece stops:
- core stops running → the deployment's watchdog (a separate timer, not core) sees an old `last successful run` in the status file → "core stalled";
- the alert sender or the message channel stops → the daily summary does not arrive; the operator treats a missing summary as an alert. External heartbeat (pull): after each delivered summary the sender overwrites, in place, a pre-created heartbeat file (one short fixed-format UTC timestamp) that sits **alone in a root-owned directory** (`root:root 0755`, file pre-created by `tmpfiles.d`, owned by the sender, 0644; no create, rename or symlink by the sender); the proxy serves exactly that path (the file's location mirrors the URL path under a root-owned document root, so no rewrite is needed; `text/plain`, `Cache-Control: no-store`, `nosniff`); the sender unit has a file-size limit (`LimitFSIZE=`, a few KB); the file is seeded with the install time, so the first check before the first summary does not alert; a second host fetches it and alerts if it is older than 26 h and accepts only the fixed format;
- the whole host is down or unreachable → the external probe (deployment).

**External probe** (deployment, from a second host): every few minutes `GET` the public page and `GET /api/<name>/config` (and `GET /api/<name>/slots` expecting 200 or a documented 503) of one tenant, certificate expiry, alert on failure and on recovery. It sends no booking requests.

**Privacy:** status file, alerts and summary carry counts, times and states only; they are never sent to the api side and never logged with guest data.

**Tests:** symlink tests for the heartbeat file and `status.json` (a symlink planted by core or the sender must never be served or followed by the proxy); every alert kind fires exactly once and resolves exactly once (synthetic faults: CalDAV down, SMTP 4xx/5xx, api killed, clock step, disk filled on a test filesystem, cap reached); the status file holds no guest data (scan with the synthetic guests' names, addresses and notes); the daily summary arrives; a hostile api reporting absurd values changes nothing but the `api_reported` block.

### 3.15 Public API baseline

One place that lists the standard defences for the public API; most are already in 3.1, 3.4, 3.7, 3.12 and 3.13, which stay the detailed source. Rules here are enforced **in anarchy-api itself**; the reverse proxy is a second layer. Target: OWASP ASVS 4.0.3 level 2 for input validation (V5), error handling and logging (V7), API and web service (V13) and HTTP security headers (V14.4).

**OWASP API Security Top 10 (2023):**

| Item | How anarchy handles it |
|---|---|
| API1 Broken Object Level Authorization | No object is fetched by a client-chosen ID: slots are public by design; confirm/cancel tokens are `<request-id>.<HMAC>` checked by anarchy-core in constant time (3.3); anarchy-api never returns request data. |
| API2 Broken Authentication | No user accounts or sessions on the public API. The only credentials are HMAC tokens (3.3, unguessable, single purpose) and the sync HMAC with counter (3.9, never reachable through the proxy). |
| API3 Broken Object Property Level Authorization | Responses are fixed structures (slots, public config, 202/4xx bodies); no client-writable property beyond the documented request fields; unknown fields rejected (strict JSON below). |
| API4 Unrestricted Resource Consumption | Body, header, URL and time limits (below, 3.13), proof-of-work (3.4), per-tenant and per-address caps and mail budgets (3.12, 3.18), back-pressure (3.9), memory/CPU/task limits of the units (3.11). |
| API5 Broken Function Level Authorization | The public API has no admin functions; administration is the CLI under `anarchyctl` on the host (3.13); the sync API is on a separate listener, never exposed through the proxy, authenticated (3.9). |
| API6 Unrestricted Access to Sensitive Business Flows | Booking flow protected by proof-of-work, double opt-in, per-address, per-domain and per-tenant caps, bulk cancel, operator alerts (3.5, 3.12, 3.13, 3.14). Residual risk named in 5. |
| API7 Server Side Request Forgery | anarchy-api makes no outbound requests at all (one host: `PrivateNetwork=yes`; micro-VM: no route). anarchy-core only calls the configured CalDAV and SMTP hosts and fixed resolvers, never a URL from a guest; the sync client refuses redirects (3.9); outbound rules by UID (9). |
| API8 Security Misconfiguration | Response headers below; no CORS; no banners; config checked at start, refuse to start when invalid (3.10, 3.11); sandboxed units with a CI-checked score (3.11). |
| API9 Improper Inventory Management | One versioned API (`/api/…`, documented in `docs/`), no debug or test endpoints in release builds (a probe subcommand exists only in test builds); the api's version is checked after upgrades (3.13). |
| API10 Unsafe Consumption of APIs | Answers from CalDAV, SMTP, DNS and anarchy-api are untrusted: deadlines, byte caps, strict decoding, XML depth limits, TLS verification (3.9, 3.12). |

**Request checks (anarchy-api):**
- Routes and methods: allowlist of the routes of 3.4 under `/api/<name>/` (`GET` `slots`, `config`, `challenge/<route>`; `POST` `book`, `confirm`, `cancel`, `reschedule`, `nomail`), with `<name>` matching the name pattern (3.16); other methods on these paths (incl. `HEAD`, `OPTIONS`, `TRACE`) → 405 with `Allow`; other paths → 404. URL ≤ 512 bytes, no query string allowed on any route (→ 400), no path tricks (`..`, `//`, encoded slashes → 400).
- Headers: total header size ≤ 8 KB, at most 64 header fields (→ 431).
- `POST`: `Content-Type` exactly `application/json` (optional `; charset=utf-8`), else 415. **`Content-Length` required; chunked transfer encoding rejected with 411**. Body ≤ 16 KB, declared length checked first, then read through a limit (→ 413).
- Strict JSON: exactly one object, no trailing data, unknown fields rejected, duplicate keys rejected (a streaming token check; Go's standard decoder alone keeps the last value), nesting depth ≤ 4, every value of the documented type (strings only where strings are expected, no numbers or booleans in their place), valid UTF-8, no NUL; per-field length limits and the field rules of 3.7/3.12 after decoding (→ 400).
- Raw request pre-check before Go's parser sees the request where possible (a wrapping listener that rejects obs-fold, bare CR/LF, NUL and over-long lines in the header block), because Go's server merges obs-fold lines itself and answers some malformed requests on its own with a short plain-text 400: that plain-text answer is the one accepted exception to "always JSON errors" (it echoes no input).
- Errors: a fixed JSON body `{ "error": "<code>" }` with a short fixed code (`bad_request`, `not_found`, `method`, `too_large`, `unsupported_type`, `length_required`, `rate_limited`, `busy`), never internal detail, stack or echo of the input. `POST …/confirm`, `…/cancel`, `…/reschedule` and `…/nomail` always answer 202 after the form check, whether the token is known or not (no oracle; the real check is in anarchy-core).
- Time and connections: read-header 5 s, read 10 s, write 10 s, idle 30 s (slowloris; the proxy's keep-alive towards anarchy-api must be shorter, e.g. 15 s, or off, else idle connections race and a `POST` can see a 502); a cap on total concurrent connections (e.g. 64); per-IP concurrent connections and rates only with `trusted_proxy` (3.1; not available behind a pass-through, where the global caps apply).
- Rate limits: per-IP (with `trusted_proxy`), per tenant and global (3.18); answers 429 with `Retry-After`; back-pressure stays 503 with `Retry-After` (3.9). The counters live in memory (3.4).

**Response hardening** (set by anarchy-api on every response and again by the proxy, 3.1/3.12):
`Strict-Transport-Security: max-age=31536000` (proxy), the CSP of 3.1, `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY` plus `frame-ancestors 'none'`, `Referrer-Policy: no-referrer`, `Permissions-Policy: camera=(), microphone=(), geolocation=(), interest-cohort=()`, `Cross-Origin-Opener-Policy: same-origin`, `Cross-Origin-Resource-Policy: same-origin`; on `/api/*` `Cache-Control: no-store`. **No CORS** (no `Access-Control-*` header at all; unchanged from 3.4). No `Server` or version banner (the proxy example removes its own `Server` header; anarchy-api sends none).

**Logging:** each rejection is logged as its kind (the error code above) and counted per kind; the counters feed the status file (3.14). Never logged: bodies, tokens, email addresses, names, notes, full IP addresses (if per-IP limits are on, the IP is kept in memory only, as a salted hash, 3.8).

**Tests and tooling:**
- Table-driven negative tests for every rule above (method, path, query, header size and count, content type, length/chunked, body size, JSON shape, duplicate keys, depth, types, UTF-8, NUL, field rules, error bodies, 202 for unknown tokens, timeouts, 429/503 with `Retry-After`).
- Go native fuzzing (`go test -fuzz`) for the JSON decoder and field validation, the iCalendar writer, the sync decoder and the inbox-entry parser; seeds from `testdata/malformed/` (oversized, deep nesting, wrong types, bad UTF-8, duplicate keys, trailing garbage, huge numbers, header floods, slow bodies).
- CI: `govulncheck`, the licence allow-list (7), and an OWASP ZAP baseline scan against a local test instance with synthetic data only (no real host, no real data).

**Paranoid profile.** Every standard defence that makes sense is applied; anything left out says why.

*Principles:* deny by default (allowlists for routes, methods, `Host`, headers, JSON fields, characters per field); fail closed on any doubt (unknown → reject, error → 5xx generic, never "accept and continue"); no input is ever reflected (not in bodies, headers, errors or logs); server-side state in anarchy-core is the only truth (the API's answers never carry request state); every endpoint is justified (the eight routes of 3.4, nothing else; no `OPTIONS`, `TRACE`, `PUT`, `DELETE`, `PATCH`, `HEAD` on `/api/*` → 405).

*HTTP layer (anarchy-api; the proxy is the second layer):*
- anarchy-api speaks **HTTP/1.1 only** on its listener (no h2c, no TLS ALPN to h2) (the proxy talks HTTP/1.1 to it anyway). HTTP/2 and its limits live at the proxy (below).
- Request smuggling: reject (400) any request with `Transfer-Encoding` at all (bodies need `Content-Length`, 3.15), with more than one or an invalid `Content-Length`, with obsolete line folding, with a bare CR or LF or NUL in a header, with a non-token header name or non-ASCII in names, with absolute-form or authority-form request targets, and `CONNECT`.
- `Host` allowlist: the configured public host only (else 421) (config key `public_host`).
- Canonicalisation before validation: strings Unicode NFC (`golang.org/x/text/unicode/norm`, BSD; justified here; the other dependency is `github.com/BurntSushi/toml`, MIT, for the TOML config of 3.6, since the standard library has no TOML parser), leading/trailing whitespace trimmed, inner runs of whitespace collapsed in `name`, email lower-cased (3.5). Confusable or mixed-script detection: left out (costly, and names are only shown to the tenant, never to other guests).
- Tokens: anarchy-api compares no secrets (it only checks the token's form, 3.15); every HMAC/token comparison in anarchy-core is constant-time; all randomness from `crypto/rand`. No oracle: unknown, expired, already-used and valid tokens all get the same status, body and (because the API decides nothing) the same timing.
- Robustness: panic recovery per request (500, generic body, counted, process keeps running); `GOMEMLIMIT` set below the unit/VM memory limit; a cap on in-flight requests (e.g. 32; 503 when full); a context deadline on every request; no unbounded goroutines.
- Rate limits: with `trusted_proxy`: per IPv4 address, per IPv6 /64 and, for bursts, per /48; always global; fail fast with 429 + `Retry-After`; no tarpitting (it would tie up our own connections).

*Responses:*
- JSON only, fixed schemas, `Content-Type: application/json; charset=utf-8`; `Cache-Control: no-store`; no `Vary` needed (no content negotiation: one representation per route); `X-Content-Type-Options: nosniff` on everything.
- No compression on `/api/*` at all (proxy: no `encode` on that route; anarchy-api never compresses) (BREACH-style length oracles).
- No cookies anywhere, no `Set-Cookie` ever.

*Browser side (static app):*
- CSP as in 3.1 plus `require-trusted-types-for 'script'; trusted-types anarchy svelte-trusted-html` (checked against the vendored packages, see 3.2): exactly two policies. `anarchy` (the app's own) only creates the script URL of the one same-origin proof-of-work worker file (a fixed path, nothing else) and is used for no HTML. `svelte-trusted-html` is the policy the ALTCHA widget's Svelte 5 runtime creates for its own compiled, static templates; it is allowed by name. FullCalendar 7 needs no policy (no HTML sinks used). If a later library version needs more, the library is replaced, not the CSP loosened. The app creates its `anarchy` policy and loads ALTCHA before any other script; tests: the widget renders, a second creation of `svelte-trusted-html` by any later script throws, the browser console shows no blocked inline style attribute for ALTCHA or FullCalendar, and the worker files get the same COEP/CORP headers as the page. No inline script or style, no nonces needed (everything is a file).
- Subresource Integrity (`integrity="sha384-…"`) on every vendored script and stylesheet, matching the hashes recorded in `web/`.
- `Cross-Origin-Opener-Policy: same-origin`, `Cross-Origin-Embedder-Policy: require-corp`, `Cross-Origin-Resource-Policy: same-origin`; `Permissions-Policy` denying every feature the page does not use (all of them); `frame-ancestors 'none'` and `X-Frame-Options: DENY`.
- No third-party requests (CSP `default-src 'self'`; fonts and images local).
- `/<name>/confirm`, `/<name>/cancel`, `/<name>/reschedule` and `/<name>/nomail`: `X-Robots-Tag: noindex, nofollow` and a matching meta tag; the whole site `noindex` by default (config).

*TLS (proxy; values in the deployment):* TLS 1.2 minimum with AEAD ciphers only, 1.3 preferred; HSTS `max-age=31536000; includeSubDomains` (preload is the operator's decision: it needs the parent domain and is hard to undo); no TLS compression; OCSP stapling where the CA still offers OCSP (some public CAs have stopped; then n/a).

*HTTP/2 at the proxy:* max concurrent streams (e.g. 100), header-list size cap (16 KB), and a fixed version of the proxy's Go HTTP/2 stack with the rapid-reset (CVE-2023-44487 class) mitigation; HTTP/3 off (3.1).

*Supply chain:* pinned Go toolchain and modules (`go.mod`, `go.sum`), stdlib first: a new dependency needs a written reason, a licence check and `govulncheck`; vendored JS with hashes and SRI; an SBOM (CycloneDX, from the Go module graph and the vendored list) attached to each release; reproducible builds (7).

*Detection and response:*
- A security event counter per rejection kind (smuggling, host, method, path, query, header, content type, length, size, JSON, field rule, rate, in-flight, panic), in the status file (3.14).
- Anomaly alert: a rejection kind more than 10 times its 7-day average in an hour, and at least 50 events → one combined alert (3.14 alert contract), resolved after about 24 h without a spike. The rejection counters are numbers reported by anarchy-api (3.14): this alert and the alert on many requests for unknown page names (3.16) are the **two exceptions** to "numbers reported by the api are never acted on"; it only alerts, it never changes behaviour, and a hostile api can at worst cause or hide these alerts.
- Kill switch: `anarchyctl tenant pause` stops new bookings on a page at once; the proxy example can also turn the whole site off.
- Incident runbook (`docs/incident.md`): pause → preserve logs and the status file → rotate keys (3.13) → inspect (state, alerts, unusable log) → fix → resume; plus "suspected compromise of anarchy-api (its host or micro-VM)": rebuild from release, rotate `sync_key`.
- `/.well-known/security.txt` (RFC 9116) served by the proxy, pointing to the project's private vulnerability reporting (contact URL from the config), with an expiry date renewed by release.

*Testing (in addition to the list above):*
- A request-smuggling test set (known CL/TE, TE/CL, CL/CL, obs-fold, bare-LF cases) against the proxy and anarchy-api together.
- ZAP baseline scan **and** ZAP API scan (from an OpenAPI description in `docs/api.yaml`) in CI against a local instance with synthetic data.
- A test that no response, header or log line ever echoes request input (random canary strings in every field and header).
- Go-live (deployment): slowloris, large-header, many-headers and HTTP/2 stream-flood and rapid-reset tests against the real proxy.

*Left out, with reasons:*
- **A WAF (e.g. OWASP CRS) in front:** not used. The API accepts eight fixed routes with strict allowlists and fixed schemas; a generic rule set adds little there, brings false positives on names and notes, and is more parsing code on the most exposed layer. Revisit only if the API grows.
- **Client certificates / mTLS on the public API:** guests are anonymous by design.
- **CAPTCHA services from third parties:** proof-of-work keeps everything on-site, no third-party requests.
- **Geo-blocking:** guests can be anywhere; IP-based decisions are not possible behind a pass-through anyway.

### 3.16 Tenants in api and core

| Part | Rule | Why |
|---|---|---|
| Tenant in the API | Path segment `/api/<name>/…`; rules in 3.4 | No tenant ID in a body that a client could swap |
| Names | `[a-z0-9-]`, 3–30 characters. `tenant add anna` makes `anna-k7q2x9` (6 random characters, always). Refused: reserved names (route and file names of the web app), names already in Radicale's users file, deleted names (kept in a list for ever) | Names cannot be guessed by trying first names; no reuse; no collisions |
| Limits in the api | Each limit per tenant, global, or both (3.18), with fixed-size memory per tenant. The proof-of-work challenge carries tenant and route in its signed data | Guests attacking one page must not cause 503 on others |
| Keys | 3.3 | A link of tenant A never verifies for B |
| State | `state/tenants/<name>/`, quota per tenant (default 150 files). Retention times in 3.20. A full quota stops new requests for that page (`quota`); booked requests can still change state | One page's junk cannot use the space of others |
| Core run | One run has a budget of 60 s (3.12) and four phases. **1. Pull and intake**, at most 10 s: entries are copied to `incoming/`; a failed pull is tried once more; what does not fit waits. **2. Tenant turns**, until second 30. **3. Push** (so the api knows new request IDs before any mail with a link goes out, 3.13). **4. Send phase**, until second 55; it is the part the budget cuts. **Turns:** tenants in a rotating order; a tenant gets a turn when its slot refresh (every 5 min) is due or when it has new entries; core reads and changes a tenant's state only in its turn. A turn does calendar work and state changes only, never mail or DNS, and has a 10 s deadline; each CalDAV call has its own cap of 4 s (3.12). These two numbers come from the load test (3.17). **Progress** means one durable step: a request changed state, or the slot data was written. A turn that runs out of time after progress resumes in the next run from the recorded state and is no error. An error in a turn (parse error, cap, panic, a CalDAV call cut at its cap, a deadline hit without progress) ends that turn only; it is tried again at the next slot refresh and counted for the daily summary. **No strikes and no automatic pause:** a tenant whose turns keep failing is not refreshed, so its page goes stale (3.9) and recovers by itself when a turn works; for that tenant core behaves as it does when CalDAV is down (3.5). **What counts against a tenant** (alert "tenant failing", one per tenant per day): parse errors, caps and panics (also a panic while one of its mails is built), and, whatever the cause, **slots that stay unrefreshed for 6 hours**. The clock starts at the tenant's first failed turn if another tenant's slots were refreshed since this tenant's previous try, and it stops only when this tenant's slots were refreshed, not on any working turn (so a shared outage of Radicale, however long, starts no clock). **Cold cache rule:** after one calendar read was cut at its cap, core starts no other calendar read in that run; the cut tenant waits for its next slot refresh and is from then on tried last in a run until a read of it works, so it cannot end the reads of the tenants after it every time; several such tenants take turns at the end. Radicale goes on filling its cache for the cut read, so a later read is fast; the rule keeps cut reads to about two at a time, so Radicale stays usable for everybody (3.17). **What never counts:** timeouts and 5xx from Radicale when other tenants fail too (the one "CalDAV down" alert, 3.14), and relay trouble | One bad event must not stop all pages; a slow Radicale or a slow relay must not be blamed on a tenant |
| Send phase | Mails and their DNS checks, after the push. Round-robin over the tenants with a rotating start, at most 5 s per tenant per run (a mail in flight is not cut by this share), links mails within their daily half (3.13; first sends before re-sends), then follow-up mails (booked, moved, cancel) before confirm mails, 10 s limit per mail (3.12). Tenants on hold are skipped. A panic while a mail is built is caught per mail and ends that mail only. **Budgets are checked here, at send time, for the tenant and globally** (3.18). Before each send core writes an attempt record to the request state. **A send counts against the budgets when the relay took the mail or the outcome is unknown** (time-out or lost connection after the body was sent); a clear refusal before that (connection error, 4xx, 5xx) is not counted. So a mail whose answer was lost is counted, and an outage of the relay does not use up the budgets. Mails are at-least-once: after such a loss the mail goes out a second time. No queue: an unsent mail keeps its flag in the state and is tried in the next run, built from the state as it is then. **A confirm mail that is still unsent 10 minutes after intake ends its request** (`expired`; the page already says "no mail after 5 minutes: try again"), so no confirm mail arrives a day late. **Where the small marks live:** core is a oneshot, so nothing survives in memory. The back-off times of mails and of the test mail, a tenant's "tried last" mark, the start of its 6-hour clock and the count and day of links re-sends are kept in core's state (per request, per tenant, or with the alert state) and written like every other state file. **Retry, the one rule:** an unsent mail is tried in every run while the relay works; while "SMTP down" is on, core sends one test mail and leaves the rest; a 5xx ends that mail as in 3.13. **Back-off:** after an unknown outcome that mail is tried again after 1, 2, 4 … at most 30 minutes, and so is the test mail (about 50 tries a day), so a relay that answers too late does not get the same mail every run. A slow relay costs at most this phase per run and raises "SMTP down" (3.14). Said plainly: with a slow relay only 4 or 5 tenants are served per run, so at 100 tenants with mails waiting a round takes longer than 10 minutes and confirm requests expire; accepted, "SMTP down" is the alert | Mail trouble is the relay's, not a tenant's; budgets hold even when answers are lost |
| Killed run | The core oneshot has a named limit: `TimeoutStartSec=70`, `TimeoutStopSec=5` (its own run budget is 60 s, 3.12). Before each tenant core writes a marker "working on <name>". It removes the marker at the end of **each turn**, on a stop signal when no turn is running, and during a turn **only if that turn is younger than its 10 s deadline**; a run stopped by the time limit, by a crash or by the OOM killer therefore leaves it. A run that finds a marker first turns it into a **hold record for that tenant** (one small file per tenant) and then goes on. The record stores the boot ID and the `CLOCK_BOOTTIME` reading; the hold ends when the same boot shows 1 hour or more elapsed, or at once when the boot ID differs. No wall clock is used, so a clock jump cannot stretch or cut the hold; after a reboot the tenant is simply tried again (worst case: one killed run per reboot). While held (`error`) core does nothing for that tenant, neither in turns nor in the send phase; its entries wait as under `clock`. One alert; no command needed | A tenant whose data hangs core must not kill every run, and must be caught |
| Caps on reads | Size and count caps per collection read. Every slot refresh does the two reports (busy calendar, bookings); there is no "ask for a change tag first" step: under load the change-tag request was slower than the report itself (3.17) | Tenant devices write the data core parses |
| Alerts | Tenant-caused alerts: at most 3 sent per tenant per day and 20 in all; the rest is counted in the daily summary. Pause and hold alerts are outside these caps, at most 2 per tenant per day. The alert count never pauses a page | Guests cannot flood the operator's phone or switch a page off |
| Names in status and alerts | Opaque label, 3.14 | `status.json` is world-readable; alerts pass a chat service |
| Privacy note | Required field per tenant with a built-in default text | Honest by default |
| `/` on the host | A neutral static page, `noindex`, no list of pages | |

CLI: `tenant add / show / set / pause / resume / export / delete / reset-password / reissue-service`, `cancel --tenant | --request | --address` (`--address` runs over all tenants and matches the normalised address; with `--no-guest-mail`), `cancel --tenant <name> --all-future --created-after <time>` (bulk clean-up), `check`, `warm [--tenant]`, `migrate`, `status`, `summary`, `resume --accept-clock`, `keys add / retire / replace-all`, `rebuild --tenant`, `restore-events --tenant`, `gone --apply --tenant`, `nomail --remove <address>`. `tenant show` warns about other calendars in the home. `tenant export` writes into a root-only directory, one file per call named by tenant and time, never overwritten; it holds guest data, so `anarchyctl status` lists exports older than 30 days for the operator to delete.

### 3.17 Radicale: accounts, rights, the helper

**Identifiers.** By default tenant name = page name = Radicale user (`anna-k7q2x9`). For a person who already has a Radicale account (`tenant add <first-name> --existing-user <user> --calendar <path>`), the tenant record holds `name`, `radicale_user`, `busy_collection` and `account_managed: no`. An operator who already uses the Radicale adds themself this way and keeps their user, contacts and calendar. One Radicale user belongs to at most one tenant. The service user is always `svc_<radicale_user>`. **No other Radicale user may start with `svc_`** (rule 1 would give a person called `svc_bob` read access to `bob/calendar`): `anarchy check` and `tenant add` refuse when the users file has a `svc_` line that is not in the tenant list.

**Collections.** Exactly two matter: the busy calendar (default `<user>/calendar`; the hand-over sheet says "only this calendar blocks slots") and `<user>/bookings` (written by anarchy, created by core as the service user). A tenant may add more (address book, other calendars); anarchy ignores them.

**Rights: one whole file, shipped, never rewritten.** Radicale's default is "owner only", and then no rights file is read at all. So the operator switches Radicale once to `type = from_file` with the file from `examples/` and restarts it once; the setup script prints these steps. The file holds the three service rules and then three rules that do what "owner only" does. **This exact file was run against Radicale 3.5.3** (section 10):

| Rule | user | collection | rights |
|---|---|---|---|
| 1 | `svc_(.+)` | `{0}/calendar` | `r` |
| 2 | `svc_(.+)` | `{0}/bookings(/.*)?` | `rw` |
| 3 | `svc_.*` | `.*` | none |
| 4 | `.+` | (empty: the root) | `R` |
| 5 | `.+` | `{user}` | `RW` |
| 6 | `.+` | `{user}/[^/]+` | `rw` |

No rights change, no Radicale restart and no sync break at `tenant add`. An operator with own rules puts them after rule 3 at their own risk; the probe below catches a rule that is too wide.

**Live probe.** The helper keeps one probe user (not `svc_`; password in a root credential). `anarchy check` and every `tenant add` test the running Radicale and refuse on failure: `auth` is `htpasswd`; the service user can read its calendar; the probe user gets 403 on the real `calendar`, `bookings` and home of one other tenant and of the operator. These read checks use only `PROPFIND` with depth 0. **Write probe:** the probe user `PUT`s one fixed probe item with `If-None-Match: *` into another tenant's `bookings` and into the operator's calendar; the only good answer is 403. Anything else fails the probe. A 2xx, and also a 412 (it means the probe user may write there **and** an old probe item exists, e.g. after a crash), is handled the same way: `GET` the ETag, `DELETE` the item as the probe user, raise an alert, refuse. If the delete fails, the alert says so and the command prints the path. The probe user is never a tenant and can never be named in `--existing-user` (refused). The probe item has a date far in the past and `TRANSP:TRANSPARENT`, like the probe of `anarchy check` (3.5), so even a wrongly written item never blocks a slot or shows on a device. **Positive control:** the probe user writes the same item into its own throw-away collection (201 expected, then deleted), so a broken probe cannot pass by getting 403 everywhere. This also replaces the special check for `--existing-user`.

**Existing user whose calendar is not `<user>/calendar`** (typically the operator's own account): the script prints two lines to add **before rule 1** (read on the real calendar path for that service user; nothing on `<user>/calendar`), with the user name escaped; one more restart. The path must lie under `<user>/` and must not be `bookings`.

**The helper (`anarchy-provision`).** Core must never write Radicale's users file. A small root program, started by `anarchyctl` in its own sandbox, does only this, under one lock file:

| Action | What it does |
|---|---|
| Users file | Replaces in place, adds or removes **only** the lines of `<radicale_user>` and `svc_<radicale_user>` of the tenant it was called for. Refuses a file with duplicate users (Radicale takes the first line). New file written by root inside the target directory (temp, fsync, rename) with **owner, group and mode copied from the old file**. Just before the rename it compares size and time stamp of the old file with what it read; if a hand edit came in between, it starts again. **Before** the rename: the temp file must parse (one `user:hash` per line, no duplicates) and Radicale's user must be able to open it. After an add or a password reset one test login; if it fails the old copy is put back and an alert raised. The old copy is root-only and deleted after the check. Hashes are bcrypt when Radicale's `htpasswd_encryption` is `autodetect` or `bcrypt`; under `plain` or `md5` the helper refuses. Radicale reads the file at every login (section 10), so no restart. With the login cache on, an old password works up to 15 s longer |
| Passwords | Generated (32 random characters), never chosen. The tenant's is printed once on the hand-over sheet; the service password goes into core's credential directory |
| First login | One CalDAV call as the new tenant to create the home and `calendar` |
| Tenant list | `/etc/anarchy/tenants.list`: name, status (`adding`, `active`, `deleting`), `radicale_user`, `account_managed`, export done; plus deleted names |

- `tenant add`: list entry `adding` → users lines → first login → service password → default config (offers no slots until hours are set) → `active`. Core then creates `bookings` and the state directory. After a crash, `tenant add <full-name> --resume` runs every step again; each step checks what exists; passwords are made again.
- `tenant delete`, order: status `deleting` **first**, so the page is off and no new booking can arrive → then the check: with future bookings and neither `--cancel-bookings` nor `--drop-bookings` it refuses and sets the tenant back to `active` → with `--cancel-bookings` core cancels the future bookings with mails that do not count against the tenant's budget; run delete again when they are sent → export (once; never overwritten) → core deletes the bookings collection and the state → service line removed → with `--remove-account` the tenant's login line is removed, with `--keep-account` it stays → name to the deleted list. The home directory is never deleted by the tool: the command prints its path for the operator.
- `account_managed: no`: `--remove-account` and `reset-password` are refused.
- A tenant in `adding` or `deleting` for more than an hour shows in `anarchyctl status` and the daily summary.

**Cold cache and `anarchyctl warm`.** Radicale keeps a cache per calendar item. With a warm cache a read is fast; with a cold one it is bound by the disk. Measured on a target host (Debian 13 with its Python 3.13.5 and its Radicale 3.5.3 package, NVMe on LVM; 100 synthetic tenants; the test ran at the lowest CPU and disk priority, so the numbers under contention are on the bad side). **Warm, one client:** a report on 1,000 events takes 0.24 to 0.30 s, on 2,000 about 0.5 s, on 5,000 1.2 to 1.3 s. **Warm, four clients at once** (Radicale works one request at a time): a report on 2,000 events 1.6 to 2.7 s, on 5,000 3.9 to 6.3 s; this is where the 4 s cap per call and the guideline of 2,000 events come from. The change-tag request on 2,000 events took 3.1 to 7.3 s under the same load, more than the report, which is why core does not use it. **Share of Radicale's time:** one pass of the two reports over 100 warm tenants takes about 49 s with the login cache on (65 s without), about a sixth of each 5-minute refresh. **Cold:** about 78 items per second: 1,000 events take 12.8 s, 2,000 take 25.6 s, 5,000 take 63.5 s, far over core's cap per call; all 100 tenants cold take 27 minutes. The cache is cold after a restore of Radicale's storage, after an upgrade of Radicale or of its vobject library (the cache key holds their versions, so every collection goes cold at once), and for a calendar that was just imported. **The storage lock is measured:** a cold read of 5,000 events blocked another tenant's `PUT` for 35.5 s. Read in the source, not measured: a cut read still fills the cache, and it keeps its connection (8 by default). Without care, a restore would make all pages stale for half an hour or more and slow CalDAV for every user.
- `anarchyctl warm [--tenant <name>]` reads the two collections of each tenant as its service user, one tenant after the other, with a long limit (15 min per collection) and without core's lock. Run it after a restore (runbook: restore → `warm` → `check`), after an upgrade of Radicale or vobject (a package hook in `examples/`; `anarchy check` says when the versions changed), and it runs inside `tenant add --existing-user`.
- In normal runs the cold cache rule of 3.16 applies: no further calendar read in a run after one was cut.
- **While `warm` runs, pages are stale** (accepted): core's calls wait behind each cold collection, are cut, and end the reads of that run; phones wait up to the read time of one collection. For all tenants that is about 30 minutes at 100 tenants on the measured host. Booking is not paused for it: stale pages answer "try later" by the normal rule and come back by themselves; `anarchyctl status` shows "warm running". Every page is fresh again within 15 minutes after `warm` ends.
- **Size of the busy calendar (guideline, not enforced):** 2,000 events. Above it a call can pass its cap whenever a phone syncs at the same time, and each cut costs the other tenants a run. `warm` counts the items it reads; `warm`, `anarchy check` and `tenant add --existing-user` print the tenants above the guideline, and a weekly `warm` timer in `examples/` raises the tenant alert "calendar too large". The hand-over sheet says: use a smaller calendar as busy calendar or delete old events.
- Option, not tried: back up Radicale's cache folders with the storage; the cache is valid by content hash, so a restore would come back warm.

**Radicale settings:** the login cache on is the supported setting (in the load test it cut a full pass over 100 tenants from about 65 s to about 49 s); `anarchy check` warns when it is off. Recommended: smaller `max_content_length` (default 100 MB); failed-login delay kept; storage on its own filesystem.

**`anarchy-radicale-watch`** (small timer, own user, no network, writes only to its own alert outbox): counts failed logins in Radicale's journal by one fixed line pattern and checks how full the storage filesystem is. Two fixed alert kinds. Said plainly: it needs the group that can read the host's journal. It does not read calendars.

### 3.18 Limits and mail budgets

| Limit | Per tenant | Global | Note |
|---|---|---|---|
| Connections to the api (3.15) | - | 64 | Before the tenant is known. A connection flood hits all pages: accepted |
| In-flight requests (3.15) | 4 | 32 | |
| Book, confirm, cancel, reschedule, nomail rates; inbox quotas | yes | yes | |
| Proof-of-work replay cache | fixed share | sum | Tenant rate checked before a challenge is stored |
| Backlog in the api | 20 entries | sum | Full backlog → 503 on that page only |
| Pull | round-robin over tenants | max per pull | |
| Core intake caps (per pull, per day, `incoming/`, seen hashes, unusable log) | yes | yes | |
| Known request IDs pushed to the api | one set per tenant | - | |
| Per-address limits (3.5 step 2; numbers in 3.20) | yes | plus one service-wide cap on confirm mails per address per day | The only counter shared between tenants: a hash keyed with the never-mail key (own purpose string) in one file, reset daily; no answer shows it |
| Per-domain confirm cap, DNS lookups | yes | DNS: 8 s per run | |
| Booking caps (3.20) | yes | - | |
| Gone-event mass check (3.13) | yes | - | Tenant notices only, so no global check is needed |
| Stale slots (3.9) | yes | - | |
| Pause reasons | `manual`, `confirm_budget`, `mail_total`, `bookings_cap`, `quota`, `no_expand`, `gone_mass`, `error`, `config` | `clock`, `mail_global_confirm`, `mail_global_total` | Cancel always works except under `clock` and `error` (entries wait). Reschedule works under `manual`, `confirm_budget`, `bookings_cap`, `quota`, `mail_global_confirm` (the api serves slots with "new bookings off"); otherwise the guest reads "cannot reschedule now, please reply to this mail" |

**Mail budgets: four numbers.**

| Budget | Default | Scope | When used up |
|---|---|---|---|
| Confirm mails per tenant per day | 4 | operator default, tenant override | New bookings off for that page (`confirm_budget`) |
| All mails per tenant per day | 12 | operator default, tenant override | New bookings and reschedule off (`mail_total`); cancel works |
| Confirm mails, all tenants, per day | 100 | operator | New bookings off everywhere |
| All mails, all tenants, per day | 280 | operator | Nothing more is sent today |
| Relay quota per day | 300 | operator (states what the relay allows) | - |

- **All four budgets are checked at send time and count the mails the relay took or may have taken** (3.16). The global numbers are hard limits; no per-tenant override can beat them.
- **Start-up check and `tenant set` refuse (not warn):** global total > relay quota; global confirm > global total; a tenant's confirm > that tenant's total; a tenant's total > one quarter of the global total; a tenant's confirm > one quarter of the global confirm. The quarter rule means no single page can stop the service alone, whatever the operator types; it applies from 4 tenants on (a single user may use the whole relay). Sums over tenants are not checked: they may exceed the global numbers by design, and the global limit wins. The relations are checked by `anarchy check`, by `tenant set` and by the command that changes the main config. At run time a broken main config stops core; a single tenant file that no longer fits (e.g. after a global number was lowered) switches only that page off (`config`).
- **Follow-up mails** (booked, moved, cancel) that hit a budget stay unsent and are tried again in a later send phase (3.16), so only the newest state goes out; a mail whose slot has passed is dropped and counted in the summary. Retried mails of yesterday go out first and count against today's budgets: wanted.
- **Said plainly:** someone with own mailboxes who uses about 24 page names fully (280 / 12) stops all mail for the day; 25 page names with 4 unconfirmed requests each stop new bookings everywhere. Random page names make collecting that many hard. A larger relay plan lifts the numbers. One relay account also means one reputation.
- **"Never mail me again"** : every confirm mail carries a link with a token that stands alone (hash of the address + MAC with its own purpose; no request ID, so it still works after the request is deleted). Page `/<name>/nomail#t=…`, button, `POST /api/<name>/nomail`. The list holds keyed hashes, is never reset, and blocks mails **to guests** only (not a tenant's own notices). Hash and MAC use the never-mail key, a credential of its own (3.3), so deleting a tenant or rotating the master key changes nothing; `anarchyctl nomail --remove <address>` takes an address off.

### 3.19 Rescheduling

**Flow**

- **Guest:** the "booked" mail carries a Reschedule link next to Cancel. `/<name>/reschedule#t=<token>&s=<slot>` opens the slot picker; pick → proof-of-work → `POST /api/<name>/reschedule {token, slot, altcha}` → always 202: "you get a mail in a few minutes; if none comes, the time may be taken: pick another". No second confirm mail: the link came through the guest's mailbox.
- **Tenant:** the tenant's notice mail carries its own two links. They use own purpose strings (`host-reschedule`, `host-cancel`): same routes, same state machine, same `generation`. So core knows who clicked: failure mails go to the tenant's notice address, the guest's mail says "the host moved / cancelled this booking", and host moves do not count towards the guest's maximum. The other limits hold for the tenant too and are on the hand-over sheet: notice for moving, 5 attempts per day, only free slots inside the own windows. anarchy does not watch the calendar: what happens when a tenant drags or deletes an event instead is in 3.5 step 1.

**Token**

| Point | Rule |
|---|---|
| Format | `<request-id>.<mac>`, `mac = HMAC(tenant key, enc(id, purpose, generation))` (3.12); purpose `reschedule` (guest) or `host-reschedule` (tenant); cancel: `cancel` or `host-cancel`, without generation |
| Single use | `generation` goes up by one on every successful move. Core checks the current and at most the 3 generations before; a used old link gets one "use your latest mail" mail per day; anything else is dropped silently |
| Cancel link | Not bound to the generation; works until the start |
| Expiry | Until `start − notice for moving`; later → one "too late" mail |
| No oracle | The api checks the form and that the ID is in this tenant's known-ID set, then 202. Its repeat filter uses token + slot. Every failure is answered by mail only, one mail per kind per request per day |

**State machine**

New state `rescheduling`, only from `booked`. State fields: `from`, `to`, `etag`, `put_attempts`, `started_at`, `actor` (guest or host; mails are built from the state, so the state must know who started the move; also kept in "the last move"). The count check of step 1 is for guest moves only. A host move that ends in a clean 404 gives the tenant the notice of 3.5 step 1 ("the guest was not told", name and address). Other fields: per request also `sequence`, `generation`, `reschedule_count`, the last move, `cancel_pending`.

```
booked ──checks ok──► rescheduling ──PUT 2xx────────────────────► booked (new slot)
 │ GET shows time = to ──► booked (new slot)
 │ GET shows time = from, after 3 PUTs or at the deadline ──► booked (old slot) + mail
 │ GET shows another time ──► booked (old slot) + mail
 │ GET gives a clean 404 ──► cancelled + mail "this booking no longer exists"
 │ no clean GET ──► stays rescheduling, alert
```

1. **Checks:** token valid; state `booked`; old start later than now + notice for moving; `reschedule_count` below the maximum; new slot ≠ old; new slot inside a window, after the minimum notice, inside the horizon.
2. **Read:** `GET` the event (keep the ETag; its time must equal the stored slot, else mail "please reply to this mail"). Fresh busy read. The new slot must be free, ignoring this booking's own event and counting the `to` of every **other** request in `rescheduling`.
3. **Write state** `rescheduling` (with `put_attempts`, `started_at`), fsync. Both slots are now blocked: the old by the event, the new because core counts `to` as busy in the pushed slots and in every free check.
4. **One atomic step:** `PUT` the same event (same `UID`; new times; new `sequence`, `generation`, `reschedule_count`; core's mark) with `If-Match`. Core always writes the whole event from its state.
5. **Result, decided by the event's time only, everywhere:** 2xx → moved. Any error (412, 403, 5xx) → count the attempt, `GET`: time = `to` → moved; time = `from` → try again, at most 3 `PUT`s, then `booked` (old slot) + mail "could not move, your original time stands"; another time → `booked` (old slot in the state) + mail "please reply to this mail" (the event is at a third time, so "your original time stands" would be wrong); clean 404 → `cancelled` + mail.
6. **Resume after a crash:** `GET` first, then as step 5. Calendar down: stay in `rescheduling`; at the deadline (2 h, never past the old start) only a clean `GET` decides; without one the request stays, also past the old start, with one mail "we could not confirm the move yet" and an alert. `rescheduling` is in the "stuck request" alert and counts towards the caps.
7. **Order:** requests in `rescheduling` are resumed before new work. A cancel that arrives during a move sets `cancel_pending` and runs when the move is decided. A reschedule during `cancelling`, a second reschedule with another slot during a move, and a repeat of the last successful move (same `to`, token one generation old) are dropped silently. After a move the tenant's slots are recomputed at once.

**`sequence`:** one number per request in the state: booked 0, each move +1, cancel +1. The event and the mail of a change carry it; a re-sent mail keeps it. Guests only ever see core's mails, so numbers a tenant's app writes into the event do not matter.

**Mails:** guest "Moved" with the event as `METHOD:REQUEST` (same `UID`, new `sequence`), new Reschedule link, Cancel link; tenant notice "moved from … to …" with the links. Fixed texts.

**Why update in place:** one atomic step, never a moment without a slot; mail apps move the entry; request ID, cancel link and video room stay. `generation`, `reschedule_count` and `sequence` are also in the event, so `rebuild` keeps the newest link working.

Not in this version: a slot that overlaps the guest's own booking ("30 minutes later"), because the page only sees the pushed slots; a "propose a new time" flow.

**Limits and abuse**

| Case | Answer |
|---|---|
| Slot hopping; pushing a booking into the future | Max moves per booking (default 2); one slot held, two only during a move |
| Late move as a hidden late cancel | Notice for moving; the new slot must respect the minimum notice |
| Forwarded mail | Bearer link like cancel; single use per generation; guest and tenant get a mail for every move |
| Flood | Proof-of-work, known-ID filter, per-tenant rate and quota; 5 attempts per request per day in core |
| Paused page | Table in 3.18 |

### 3.20 Configurable and fixed

Operator defaults are in the main config; a tenant value is set with `tenant set` and wins inside the allowed range. Core refuses to start, and `tenant set` refuses to write, when a value is out of range or breaks a relation.

| Setting | Default | Range / check | Scope |
|---|---|---|---|
| Weekly windows, time zone | none (page offers no slots) | valid times; IANA zone | tenant |
| Slot length | 30 min | 10–240 min | tenant |
| Slot length, weekly windows and horizon together | - | The worst-case encoded size of the slots (3.5: every second slot booked gives one run per two slots, about 12 bytes per run) plus the public config must fit the 64 KB cap for a tenant's public data (3.4). That allows about 10,000 slots in the horizon; e.g. 10-minute slots all day for 365 days (52,560 slots) are refused. Checked by `tenant set`, by `anarchy check`, on a change of the main config, and by core at start (a tenant file that does not fit switches only that page off, `config`) | tenant |
| Buffer | 10 min | 0–120 min | tenant |
| Minimum notice | 12 h | 0 h–30 d | tenant |
| Horizon | 21 d | 1–365 d | tenant |
| Title, display name, privacy-note fields | - | text rules (3.7), ≤ 60 characters | tenant |
| Notice address | - | one bare address | tenant |
| Reply-To of guest mails | the sender address | one bare address; must be a read mailbox | tenant |
| Sender address (= `ORGANIZER`), `Message-ID` domain | - | one bare address; a domain. A changed sender address is refused while future bookings exist, unless forced with the operator's confirmation that the old address stays read (3.6) | operator |
| Video URL template | none | https; host must be in the operator's list | operator list, tenant choice |
| Confirm link lifetime | 30 min | 10–120 min | operator |
| Max moves per booking (guest moves only) | 2 | 0–5 (0 = guests cannot reschedule; the host link still works) | operator default, tenant |
| Notice for moving | = minimum notice | 0 h–30 d | tenant |
| Confirm mails per address per day; future bookings per address | 3; 2 | 1–10; 1–20 | operator default, tenant |
| Service-wide confirm mails per address per day | 6 | ≥ the per-tenant value | operator |
| Booking caps per tenant: share of the slots in the horizon; new bookings per day; per week | 50 %; 10; 30 | 10–100 %; ≥ 1; ≥ 1 | operator default, tenant |
| Mail budgets | 4 / 12 / 100 / 280 / 300 | relations in 3.18; refuse | as in 3.18 |
| Request state kept after the slot | 30 d | 1–90 d | operator |
| Booking events kept after the slot | 30 d | 0 (= keep) or 1–365 d | operator default, tenant |
| Unconfirmed and expired requests kept | 2 d | 1–30 d | operator |
| Slot refresh; pause between two core runs | 5 min; 30 s | 1–10 min; 10–30 s (with the stop at 70 s and the kill 5 s later this keeps two pulls under the 2 min of the back-pressure) | operator |
| Api rate limits per tenant | 3.4 values | ≤ the global values | operator default, tenant |
| State quota per tenant | 150 files | 50–2,000; sum fits the filesystem | operator |
| Alert thresholds and caps | 3.14 | positive | operator |
| Paths: users file, Radicale URL, relay, sync address | - | exist / https or loopback / TLS | operator |
| Language of a page | English | a shipped language | tenant |

| Fixed | Why |
|---|---|
| API routes, methods, sizes, strict JSON, headers, no CORS, no cookies | The security checks and the negative tests are against exact values |
| Field limits (name 100, address 254, note 500) and character rules | Same; fuzz seeds depend on them |
| Double opt-in, proof-of-work | They are what stops mail abuse; "off" would be a foot-gun |
| Token, key and HMAC formats; random part in page names (no `--plain`) | Security; one code path |
| No IP logging, no tracking, no guest data in logs and alerts | The privacy promise must hold on every instance |
| Mail texts (only title and name vary) | No tenant text may go out under the service's name |
| Sandbox options, nft rules, start checks | Shipped as files; tightening is fine, loosening is unsupported |
| TLS to the relay; https to Radicale unless loopback | Security |
| Staleness 15 min, back-pressure 2 min, sync format, the run timing of 3.16 (60 s budget, phase order, call and mail limits), the size guideline for the busy calendar (2,000 events, 3.17) | Protocol invariants the tests rely on |
| One hand-over (`pull`), one calendar server (local Radicale), at most 100 tenants | Decided; the memory and size tables are made for it |

### 3.21 Isolation levels, operator install, where things live

**Isolation levels.** Same code and the same `pull` hand-over on each.

| Level | What | For whom |
|---|---|---|
| **1 (default)** | Everything on one host; anarchy-api without a network of its own (3.9) | A typical self-hoster whose server runs Radicale, a proxy and similar services |
| 2 | anarchy-api on a second machine | Operators who already have a public server in front of a home server |
| 3 | anarchy-api in a micro-VM (3.10) | Hosts that also hold very sensitive things |
| 4 | anarchy-core in a second micro-VM too (3.10) | The same, with no booking code on the host kernel |

The README says plainly: "if this server holds things worth more than your calendars, use level 2 or 3".

**For operators:** a release binary (signed tag and signed checksums), a setup script in `examples/` that prints what to add and changes no existing Radicale or proxy configuration, `anarchy check`, the acceptance script (3.11), an install guide, the tenant hand-over sheet and the incident runbook (3.15).

**Where things live; backups.**

| Thing | Where | Backup |
|---|---|---|
| Tenant config | `/etc/anarchy/tenants/<name>.toml`, root-owned | Back up |
| Tenant list, deleted names, highest key epoch, the `replace-all` record while it exists | `/etc/anarchy/tenants.list`, `/etc/anarchy/key-epoch`, `/etc/anarchy/replace-all` | Back up |
| Master keys (all epochs still in use), never-mail key | credential files | **Back up** (a lost master key kills the links and marks of its epoch; a lost never-mail key empties the list) |
| Radicale users file | Radicale's config directory | **Back up** (the only copy of the password hashes). Lost: `reset-password` and `reissue-service` per tenant |
| Rights file | static, installed once | Back up with the Radicale config |
| Service passwords, `sync_key` | credentials | Can be made again |
| Core's state (request files and the other per-tenant state files) | core's state filesystem | **Recommended, not required** (encrypted, as often as the operator's backup runs). Recovery always works without it: `rebuild --tenant` restores booked requests from the calendars (not open confirm links or counters). A backup only shortens the recovery |
| "Never mail me again" list | core's state | Back up |
| Calendars, bookings | Radicale storage | Back up |

**Core's mark on booking events.** Every booking event carries a property `<epoch>.<mac>` with mac = HMAC(tenant key of that epoch, "event" || request ID || guest address || start || end || `sequence` || `generation` || `reschedule_count` || guest name || video URL || `ORGANIZER` || guest note), length-prefixed. The note is covered as the string kept in the request state (after the field rules of 3.7, before iCalendar escaping); core writes it into its own property next to the description, and `rebuild` reads it only from there. This is the one mark format; no earlier format exists in any release. `rebuild --tenant` takes only events whose mark fits, so a tenant's login cannot forge or alter an event that `rebuild` accepts: a dragged event, a changed note and a changed organizer no longer fit and are skipped. `rebuild` reads the video URL only from its own property (`X-ANARCHY-VIDEO-URL`) and checks it against the template, and skips events whose `UID` is not a request ID, whose ID appears twice, whose file name is not the ID, or whose epoch is retired; it prints what it took. **The `ORGANIZER` is not compared with the current sender address:** any organizer that the mark proves is accepted and restored into the request state, so bookings made before a forced sender change survive a state loss. Not detectable: a saved old event that was put back unchanged; the damage stays inside that tenant. A mark lives as long as its epoch (3.13). **Mails after a rebuild:** the booked, moved and cancel mails of rebuilt requests are marked as sent, but every booking that `rebuild` added or reconciled and whose slot end is in the future gets its two links mails again (guest and tenant flags set to unsent; normal send rules, order and budgets of 3.13 and 3.16). So a state loss at any point of a key change, also before the first links mail went out, leaves no guest without working links; without a key change the mail simply repeats the links the guest already has.

## 4. CalDAV requirements

The server must support: `calendar-query` with `time-range` and server-side `expand`; `PUT` with `If-None-Match: *` and 412; `PUT` and `DELETE` with `If-Match` and ETags. `anarchy check` verifies them at install/upgrade; normal runs check `expand` passively (3.5 step 1). **Supported server: Radicale 3.5.3 or newer.** Tenant accounts, the users file, the rights file, the helper and the live probe (3.17) are made for Radicale and tested on 3.5.3. `anarchy check` refuses a version whose behaviour fails the feature checks or the probe. A newer Radicale version counts as supported only after the full rights test set of section 6 has passed in CI against it. Other CalDAV servers are not supported; a possible later option, not designed here, is an untested "bring your own accounts" mode in which the operator creates users and rights by hand and anarchy uses only the CalDAV features above. Its rights file (`examples/radicale/rights`) is described in 3.17. Radicale before 3.8.2 has no busy-only right: anarchy can read full events of the busy calendar.

## 5. Security summary

| If this is broken | The attacker gets |
|---|---|
| Static files | nothing (read-only bytes) |
| anarchy-api | slots and public config of every tenant and the list of tenant names; can write capped inbox entries that anarchy-core checks and drop unread ones; no credentials for calendars or mail and no long-term guest data, but it handles guest details and tokens in memory until core pulls them; holds `sync_key` and its own random ALTCHA key only. One host: no network of its own, it can only accept on two handed-over sockets. Micro-VM (3.10): a host-only link that can only answer, unprivileged inside the VM, behind the VM's kernel and KVM/QEMU |
| anarchy-core (runs on the host's kernel by default; a second micro-VM is an option, 3.10) | everything it holds: every tenant's service password (their busy calendar and bookings, not address books), the mail login, the master keys and the never-mail key (so it can make tokens and video-room names for all tenants), guest request state; it can ignore its own budgets; outbound limited by the host's rules to Radicale, the SMTP port on public addresses, the sync port and fixed resolvers (content can still leave by mail or DNS: accepted) |
| A tenant's Radicale login (stolen or misused) | that tenant's calendar, contacts and bookings, and it can move or delete that tenant's booking events; nothing of other tenants or of the operator while the rights file and Radicale hold; `tenant reset-password` is the answer |
| anarchy-provision (root helper) | root; it is small, takes one checked name as input and is not reachable from the network |

Remaining (accepted): a Radicale bug behind a login, or a rights mistake the tests miss, exposes the operator's and every tenant's data (one shared Radicale); a slow or blocked Radicale (big import, sync loop, login flood) makes all pages stale together until it recovers; page names can still be found (shared links, a broken api) and the public config shows a display name and time zone; someone with own mailboxes who uses enough page names can stop mail or new bookings for a day (numbers in 3.18); one relay account means one reputation; one person who solves the proof-of-work with many addresses (catch-all domains) can still use up a tenant's booking caps (alert, bulk cancel; 3.12); a shared reverse proxy (if it serves other sites; 3.12); exfiltration by mail or DNS queries from a compromised anarchy-core; shared CPU caches with other workloads on the host; kernel escape from a sandbox; bugs in own code; someone who knows a guest's address can use up its daily confirm mails or replace its open request (the guest sees the time in the mail and a "replaced" note); a video room name is a bearer secret (README: lobby or password for sensitive calls); a forwarded mail carries bearer links; JS supply chain (pinned, vendored, hashes, CSP).

## 6. Tests

- Unit: slot computation (windows, buffer, notice at request vs confirm time, intake tolerance, DST with `Europe/Berlin` and `America/New_York`, recurring and all-day events, transparent/cancelled, bookings collection counted); field rules; token and room derivation (room only `[a-z2-7]`, length 26; keys per tenant); address normalisation and limits; state machine at every crash point (between `booking` write and `PUT`; between `PUT` 201 and the state write; resume with 404 and a newly busy slot); gone events (404 vs errors vs moved); intake with unknown format version, unknown tenant, crash after the copy; `.ics` escaping; budgets and `paused`; template check; every refuse case of the settings check (3.20).
- Integration (CI): throwaway Radicale 3.5.3 with the shipped rights file: read busy, write bookings, no address book; `If-None-Match` replay; two confirmed requests for one slot give one booking; `anarchy check` passes and leaves nothing behind; `anarchy rebuild` restores state and ignores events without core's mark.
- Sync: auth (wrong key, old counter/replay, wrong clock on the api side still works), size caps, redirects refused, slow drip and huge body (deadline, byte cap), lost ack and duplicate entries (hash-keyed intake), core restart between copy and ack, api restart (503 until push, not 404), back-pressure (core not pulling → 503), api unreachable (one alert, recovery alert), a quiet tenant does not go stale.
- Cancel: crash between `DELETE` and the state write; deadline reached with CalDAV down (back to `booked`, mails).
- Micro-VM (CI with KVM if available, else on the target): the initramfs boots, modules load, interface up with its address, api runs unprivileged, both ports answer, module loading is off, the VM reaches nothing.
- Fixtures synthetic only, never an export from a real calendar.

Tenants:
- Radicale 3.5.3 in CI with the shipped rights file (the live test of section 10 as a CI test): service user of A reads only A's `calendar`, writes only A's `bookings`, gets 403 on A's address book, on B, on the operator's own collections, on missing items; tenant users cannot see each other; path tricks (`..`, `%2e%2e`, `%2f`, case) fail; the live probe refuses a Radicale on "authenticated" rights or with a too-wide rule; the write probe fails on any answer but 403 (a rule that lets the probe user write, a leftover probe item giving 412), deletes a wrongly written item, and its positive control fails when the probe itself is broken. The whole set is run against every Radicale version before it counts as supported.
- Names: a reserved name, the name of an existing Radicale user, a deleted name and an unknown `svc_` line are refused.
- Cross-tenant: token and request ID of A on B's routes; challenge of A on B; flood A until 503 while B books; A's budgets and quota full while B works; unknown name vs name before the first push (404 vs 503).
- Core: a broken event in A's calendar, B is served in the same run, A goes stale and recovers after the event is fixed; a run killed while on A puts only A on hold; Radicale stopped for 10 minutes: nobody is paused or on hold.
- Mail: every refuse case of the start-up check; global limit wins over 100 tenants at their maximum; follow-up mail retried, newest state only, dropped after the slot.
- One host: another user cannot connect to the sync port; three clean pulls leave no dropped packets; rules removed → watchdog reloads, and stops sockets and service when it cannot; socket name missing → api stops; port not bound when the sysctl is too low.
- Helper: killed after each step of add and delete, then resumed: one whole tenant or none; two runs at once wait for the lock; export never overwritten; `reset-password` works without a Radicale restart; owner and mode of the users file survive an edit; a hand edit during the helper's run is not lost; duplicate users are refused; a tenant that hangs core past the run's time limit is on hold in the next run; a run stopped inside a turn's deadline leaves no hold; the hold ends after 1 hour of the same boot and at once after a reboot; a wall-clock jump changes nothing; the probe sends only `PROPFIND`; a users file that does not parse is never renamed in; `plain` is refused.
- Fuzzing of the CalDAV read path. Load: 100 tenants with 5,000 events each; time per read, run time, api memory with every cap full.

Keys: a link, an event mark and `rebuild` still work after `keys add`; a caller cannot pick the epoch; `keys add` refuses with two older epochs; `retire` refuses the current epoch and an epoch in use; `retire --force` moves live requests to the current epoch, rewrites their marks (also after a crash in between) and sends one mail with new links; a short or empty key file and a fourth key file stop core at start; a crash during `keys add` leaves no half file; `keys add` after a restore of older credentials does not reuse a number; the never-mail list, the tenant labels and the address counter are unchanged after a rotation; `retire --force` with a tenant on hold keeps the key file until the last `rekey` flag is gone; state lost in between: `rebuild` still accepts every event; unconfirmed requests are ended, past ones get no mail; a crash after the event rewrite still sends the links mail; one tenant mail lists all its bookings; `replace-all` with three files re-keys every request once and mails once; the never-mail key's four purposes give different values; `replace-all` with three files: core runs with four while the record exists, a crash after each step and a second call resume without a new epoch and without a second mail; a `confirmed`, a `booking` and a `cancelling` request are re-keyed; guest and tenant links mails have separate flags; a click on an old link sends the links mail again once per day; links mails go soonest slot first and stop at half the daily total while a confirm mail still goes out.

Run timing: phases run in the order pull, turns, push, send; a link mail never goes out before its request ID was pushed; pull and intake stop at 10 s; a slow relay (every send takes 10 s) keeps runs under 60 s and pulls under 2 min apart, so no back-pressure 503; a slow Radicale call is cut at its cap and the turn goes on next run; rotating start and the per-tenant share in the send phase (one tenant's backlog does not starve others); tenants on hold are skipped; a panic while building one mail ends that mail only; a kill during the send phase holds nobody; a mail accepted by the relay whose answer is lost is sent twice and counted twice; tenant and global budgets hold at send time; a confirm mail unsent for 10 minutes ends the request; a run that ignores the stop signal is killed 5 s later and the next pull comes within 2 minutes; a failed pull is retried once; a relay that refuses every mail for an hour uses no budget, and one test mail per run goes out while "SMTP down" is on; a mail of 9 s is not cut by the tenant's share; a tenant whose read is cut every time fires "tenant failing" after 6 hours; a cold collection: its read is cut, no other read starts in that run, a later run succeeds; while `warm` runs on 100 cold tenants core's runs do not fail, and every page is fresh within 15 minutes after it ends; a busy calendar above the guideline is printed by `warm`, `check` and `tenant add` and raises "calendar too large"; the write probe on a leftover item (412) deletes it and alerts; the probe user is refused as a tenant; a relay that answers after 10 s gets the same mail again only after the back-off, and the test mail backs off too; Radicale down for 7 hours and back: no "tenant failing"; core started while a CLI command holds the lock exits cleanly; a large `incoming/` does not delay the pull; a tenant whose read is always cut is tried last and later tenants are still read; several such tenants take turns at the end; the 6-hour clock starts with few tenants whose refreshes fall into different runs, and a turn that only applies an entry does not reset it; the back-off, the "tried last" mark and the clock survive from run to run; `replace-all` resumed after a crash before the key file writes the key; `keys add` refuses while the record exists; a forged old token gets at most 3 links mails per request, and re-sends do not delay first sends.

Rescheduling: Tokens: wrong purpose, old generations, cancel token on the reschedule route, garbage with a known ID sends no mail. State: crash before the state write, between state write and `PUT`, after `PUT` 2xx; crash between attempts keeps count and deadline; 412 then success; three failures with 403 or 5xx; `GET` shows a third time; event gone mid-move; calendar down past the deadline and past the old start; cancel during a move; reschedule during `cancelling`; double click after success; same token with a second slot after "taken"; two guests into one slot; a guest confirming into a pending `to`; own `to` not blocking a retry. Mails: `sequence` rises, same `UID`; entry moves instead of doubling in Gmail, Outlook, Apple Mail; `Message-ID` carries the configured domain and never the host name; a changed sender address is refused while future bookings exist; after a forced change the stored `ORGANIZER` is still used for every update of the old bookings; the mail text names the links; Reply-To is the sender address by default and the tenant's when set; the `.ics` attachment is absent by default. Go-live tests: the relay compare test of 3.12 (no pixel, no added `List-Unsubscribe`, links unchanged, both parts intact), rerun after every relay change. Tenant link: move and cancel from the notice mail; a guest token never gets host treatment; a host move still works with max moves = 0. `rebuild` after two moves: newest link works; an event without core's mark is ignored. State loss and `rebuild`: after `retire --force` or `replace-all`, with the state lost before the event rewrite, after it, and before the first guest and tenant links mails: every live booking ends with working links and one links mail to guest and tenant; after a forced sender change and total state loss, `rebuild` restores the old bookings with their old `ORGANIZER`, and later updates use it; an event whose organizer a tenant login changed is skipped; an event whose note was changed is skipped, an unchanged note comes back exactly; `check` lists an old organizer while it has future bookings and stops after the last one. Slots size: settings just below the limit are accepted and their full slot list is pushed and served; settings just above are refused by `tenant set`, `check` and at core start; 10-minute slots all day for 365 days are refused; a list is never cut. Key removal: `rekey` flags set, then the state lost before the events were rewritten: `retire` and `replace-all` refuse to remove the old key file while events marked with that epoch exist; after `rebuild` and the rewrite they remove it. Restore: with a state backup that is older than one move, one `retire --force` and one cancel, `rebuild` ends at the newest state for all three (new time and counters, new epoch without a stale `rekey` flag, cancelled without a tenant notice); a request whose state is newer than its event is not moved back; only added or reconciled requests get links mails; the never-mail list after the restore holds the entries of both copies.

## 7. Repository and process

- `github.com/al-maisan/anarchy`, public from the first commit; private vulnerability reporting and secret scanning with push protection are on.
- **Top-level files:** `LICENSE` (full AGPL-3.0 text), README (status, licence, the `source_url` rule, back up the master keys and the never-mail key, video-room note, the isolation levels, and the sentence "Each operator is responsible for their own instance. This project gives no legal advice."), `SECURITY.md`, `CONTRIBUTING`, issue/PR templates (blank issues off, link "security problem? use the Security tab"), `.gitignore` (local config, credentials), the CI config below.
- **Layout:** `cmd/anarchy`, `internal/`, `web/` (static app, vendored libs with `LICENSE` files and hashes), `examples/` (systemd units with full sandbox, socket and timer units, tmpfiles, Caddy and nginx snippets, nft table, the Radicale rights file, setup script, micro-VM build script, acceptance script, optional templates, config; under MIT, own `LICENSE` in that directory), `docs/` (design, threat model, CalDAV requirements), `THIRD_PARTY_NOTICES` (name, version, URL, licence, hash for every vendored and Go dependency, incl. libraries bundled inside them; served by the app and linked in the footer; shipped with release binaries).
- **Neutrality:** no real host, domain, address, person or time zone anywhere in the repo; examples use `example.org` and documentation addresses (RFC 5737). Two written exceptions: the module path, and the maintainer's identity in author, committer and copyright lines.
- **Licence:** `AGPL-3.0-or-later`, SPDX line in every source file; outside contributions under a CLA (11.8), its text and check in place before the first outside PR.
- **Private-word gate:** a local **pre-push** hook checks every commit to be pushed: content, file names, message, author and committer name/email, trailers (`Signed-off-by`, `Co-authored-by`), branch and tag names. Word list, expected identity and signing key fingerprint live in the hook's local config outside the repo (mode 600); the hook refuses to push if they are missing. The module path is removed as an exact string before searching; the maintainer's identity is allowed only in author/committer fields and copyright lines. It also checks that author and committer equal the expected identity (or a listed bot/web identity), the signature is good and made by the expected key. The gate is a Go tool (`cmd/anarchy-gate`, not part of a release) that parses every pushed commit and tag exactly; a setup script builds and installs it as the hook; commits are made with `TZ=UTC` (git has no setting for it, so the hook refuses dates that are not `+0000`). Tested with a planted word, a wrong email and a wrong key. CI may repeat a check but prints only file and line, never the match.
- **PR, issue, release texts:** `CONTRIBUTING` and the templates forbid host names, addresses, logs or config of a real installation; deployment problems are tracked privately. A small wrapper (`scripts/gh-checked.sh`) runs the word check on text before `gh pr create` / `gh issue create` (also `edit` and `comment`).
- **CI (public repo):** GitHub-hosted runners only; no `pull_request_target`; no secrets for jobs that run PR code; `permissions: contents: read`; actions pinned by commit hash; approval required for outside contributors' workflows; no deploy jobs or environments; dummy credentials only, never print the environment. Jobs: `go vet`, tests, `shellcheck`, reproducible build (twice, compare), vendored JS hashes, Go module licence allow-list (MIT, BSD-2/3-Clause, ISC, Apache-2.0, MPL-2.0; anything else or unknown fails), secret scan, and a scheduled job that fails if private vulnerability reporting is off.
- **Build:** Go 1.27: `go.mod` with `go 1.27` and a `toolchain go1.27.x` line pinned to the latest patch release (e.g. go1.27.5), raised with each Go security release; `go.sum`, `CGO_ENABLED=0`, `-trimpath`, fixed `-ldflags`, version and commit embedded; release tags signed; release checksums.
- **Merges:** one squash commit per PR, signed by the maintainer's key (one YubiKey touch), then pushed to `main` as a fast-forward; work commits on PR branches may be unsigned. A ruleset on `main` requires signed commits and the CI checks and forbids force pushes; the pre-push gate requires a signature for `main` and tags. No GitHub web merges (they carry GitHub's signature and committer instead).
- **Security fixes:** prepared in a GitHub private advisory fork, deployed to known installations, then published. `SECURITY.md`: private vulnerability reporting; fallback without an address ("open an issue that only says 'please contact me about a security matter'"); fixes for the latest release only; one maintainer, best effort, first answer usually within 7 days; coordinated disclosure, 90 days by default; where the current signing key is published and how a key change is announced.

## 8. Threat model

Assets: the tenants' calendar data, the operator's own Radicale data, the mail relay account, the host. Attackers: anonymous web users (spam, flooding, injection) on any page; a compromised anarchy-api; mail scanners and link previews; a careless tenant; a stolen or misused tenant Radicale login; odd events written by a tenant's device; on one host, other local processes that try the sync port. Not an attacker in this design: a tenant who signs up in order to attack (tenants are invited), and a calendar server chosen by a tenant (there is none). Two setups: proxy passes client IPs (per-IP limits possible) vs TCP pass-through (proof-of-work, budgets, double opt-in only). What else runs next to the app on the host is out of scope, except for the sync port; operators should isolate it (own users, sandbox, outbound rules).

## 9. Example firewall rules (nft, own table)

`table inet anarchy` with an output chain matching the numeric UID of `anarchy-core`: allow the Radicale host and port, TCP to the SMTP port on public addresses only, DNS to the fixed resolvers, and the sync port; drop the rest for that UID. The sync-port rules for one host are in 3.9; they touch every local user, but only for that one port. With a micro-VM the tap rules of 3.10 are added. Own table, so a load error cannot remove the host's other tables; a packet must pass every table's output chain, so the host's own rules must allow this traffic too. Users get fixed UIDs and exist before the rules; `nft -c -f` before loading; removing the app removes the table first.

## 10. Verification status (as of 2026-12-19)

- Radicale 3.5.3 source (tag v3.5.3): `from_file` permissions `R r i W w D d O o`; rights file read once at start; first match wins; full-match patterns; groups of the `user` pattern usable in the `collection` pattern; collections outside the home not discovered; PUT `If-None-Match: *` → 412; REPORT `C:expand` and time ranges; the users file is read at every login; defaults `max_connections` 8, `max_content_length` 100 MB, `delay` 1 s, `cache_logins` off, `htpasswd_encryption` `autodetect`; tag v3.8.2 exists (free-busy right from there, not checked in its source).
- Run against Radicale 3.5.3 (throwaway set-up, synthetic users, about 60 requests) with the six rules of 3.17: a service user reads only its own `calendar` and reads and writes only its own `bookings` (it can create it) and gets 403 on everything else of that home, of other tenants and of the operator; a tenant gets 403 on everything of others, also on missing items and missing users; listing `/` shows only the own home; `..`, `%2e%2e`, `%2f`, upper case and user names like `svc_.+` cannot break the pattern; a users file replaced by temp + rename is picked up without a restart; an unreadable users file fails every login; of two lines for one user the first wins. Not covered: bcrypt lines, the login cache, load, a distribution's Radicale package.
- systemd man pages on Debian 13 (read, not run): a whole directory can be loaded as credentials; a socket unit's socket may be handed to a `PrivateNetwork=yes` service; several socket units may feed one service, told apart by `FileDescriptorName=`; `RestrictAddressFamilies=none` is valid and does not affect passed sockets.
- Run on a Debian 13 host with real users: an output chain on `lo` for one port with "`ct state established,related` accept; `ct state new` + `meta skuid` <user A> accept; drop" lets user A connect and get a full 8,005-byte reply, while user B and root time out. Earlier, in a user namespace: the last packets of a closed connection carry no user, which is why open connections are accepted first (3.9).
- Run on the same host: a socket unit whose `ExecStartPre=` lists an nft table (its service has `PrivateNetwork=yes`) starts and shows the host's table, so `ExecStartPre=` on the socket unit runs in the host's network namespace; with the table missing the socket unit fails to start.
- Run against Gmail (one recipient account, mails sent over SMTP through a relay): the invite (`METHOD:REQUEST`, `SEQUENCE` 0) creates the calendar entry; a move (same `UID`, `SEQUENCE` + 1, new time) moves the same entry without a duplicate; a cancel (`METHOD:CANCEL`, `SEQUENCE` + 1) removes it. Gmail ignores `RSVP=FALSE` and shows its answer buttons. Updates for a `UID` first created with another organizer were silently ignored.
- Load test of Radicale 3.5.3 on a target host (Debian 13, Python 3.13.5, the distribution's Radicale package, NVMe on LVM; 100 synthetic tenants): the read times, the cold-cache rate, the time of a full pass and the storage lock blocking another tenant's write are measured; numbers in 3.17.
- FullCalendar repo licence MIT, v7.2.0 (2026-12-17); `altcha-lib-go` MIT, local verification; `go-webdav` MIT, CalDAV client with `QueryCalendar`, `PutCalendarObject` + `IfNoneMatch`.
- Verified on a Debian 13 test host, with short-lived test units: `PrivateDevices=yes` + `BindPaths=/dev/kvm /dev/net/tun` + `DeviceAllow=` under `PrivateUsers=yes` and `Group=kvm` opens both devices; `RestrictAddressFamilies=none` in a unit file blocks `socket()` (`SystemCallFilter=~socket socketpair` too); `TemporaryFileSystem=/data:ro` and `InaccessiblePaths=-…` hide as intended and a missing `-` path does not stop the unit; a Go binary runs under anarchy-core's sandbox (it needs `HOME` set).
- Run on 2026-12-21: GitHub's `GET /repos/<owner>/<repo>/private-vulnerability-reporting` answers `{"enabled": true}` without a token for a public repository; from GitHub's shared runners an anonymous call was refused (403), so the CI check sends the job's read-only token.
- Read in the source of `altcha-lib-go/v2` v2.5.0 (2026-12-22): the signed challenge parameters include a free `data` object (tenant and route fit), there is no replay handling (anarchy keeps its own cache), and the built-in expiry compares with the wall clock (anarchy uses its own monotonic issue time instead).
- Checked as text, not run: FullCalendar 7.2.0 and ALTCHA 3.9.0 against the CSP and Trusted Types rules (3.2, 3.15).
- Not verified (test before go-live): the invite in the tenant's notice landing in the tenant's calendar; Radicale's cached failed logins (90 s, only with the login cache on) after a users-file change; outbound nft rules by numeric UID in an own table; the CSP and Trusted Types in real browsers; the sysctl check in the socket unit's `ExecStartPre=` (the nft part is verified); the shipped rights file with bcrypt and the login cache on; whether a cut read keeps its connection and still fills the cache after core hung up; that systemd's timer counts its pause from a failed run too, and what it does when the service cannot start at all; Outlook and Apple Mail (iCloud): creating, moving and removing the entry, and how they treat `RSVP=FALSE`; a relay that meets the requirements of 3.12; a deleted booking event disappearing from a tenant's phone; licences inside the exact release archives.

## 11. Project decisions

1. Licence `AGPL-3.0-or-later` (SPDX `AGPL-3.0-or-later` in every source file).
2. Name `anarchy`, repo and module path `github.com/al-maisan/anarchy` (personal account).
3. Public from the first commit.
4. Commits on `main` (one squash commit per PR) and release tags are signed by the maintainer; work commits on PR branches may be unsigned.
5. Security contact: GitHub private vulnerability reporting.
6. One video room per booking.
7. `examples/` under MIT (stated in `examples/LICENSE` and the README).
8. Outside contributions under a contributor licence agreement (CLA), described in `CONTRIBUTING`; no outside PR is merged before the CLA text and its check exist.
9. Up to 100 invited tenants per instance; tenant in the path of one host; no sign-up, no tenant login to anarchy, no admin web page, no payments.
10. One calendar server: the operator's local Radicale. A Radicale account is a condition for a tenant; tenant logins on that one Radicale are accepted.
11. One hand-over: `pull`. On one host the sync runs over a loopback TCP port; the api's counters are not kept across a restart.
12. Every page name gets a random part, the operator's own page too; there is no `--plain`.
13. Guests can reschedule; no "propose a new time" flow. Tenants move and cancel through the links in their notice mail; anarchy does not watch calendars for dragged or deleted events.
14. Core writes booking events from its state; a tenant's own notes on them are not kept. `ORGANIZER` is the service's sender address. Booking events are deleted 30 days after the slot by default.
15. Mail budgets are four numbers with refuse checks; no pool or reserve. A service-wide "never mail me again" list exists.
16. No strikes and no automatic pause for failing tenants: a page goes stale and recovers by itself; only a killed run puts a tenant on hold, for one hour.
17. The Radicale rights file is one shipped file of six rules, installed once; `tenant add` never changes it.
18. `tenant delete` requires `--remove-account` or `--keep-account`; the tool never deletes a home directory.
19. The project neither provides nor enforces legal compliance; privacy by default is the safeguard; legal templates are optional extras.
20. No command erases one guest: a guest's data leaves by itself within the retention times; future bookings go with `cancel --address <a> --no-guest-mail`.
21. Tenants may use their page for work.
22. Level 1 (one host) is the default for operators; tenants are told plainly what the host can read.
23. Master keys have epochs; each request and each event mark is checked with the key of its own epoch; at most two old epochs are kept; old epochs are retired by command, and a forced retire re-keys live requests (3.13).
24. The "never mail me again" list has its own key, which is not rotated with the master key (3.13).
25. A core run is pull, turns, push, send, inside 60 s (pull 10 s, turns until second 30, send until second 55), started 30 s after the previous run ended; slot refresh every 5 min, stale after 15 min; mails are sent only in the send phase. One cap of 4 s for every CalDAV call; a turn deadline of 10 s; a size guideline of 2,000 events for the busy calendar, warned and alerted but not enforced; the login cache is the supported Radicale setting and `anarchy check` warns when it is off; every slot refresh does its two reports, with no change-tag step (3.12, 3.16, 3.17).
26. Supported calendar server: Radicale 3.5.3 or newer; a newer version only after the rights tests passed against it; other CalDAV servers not now (section 4).
