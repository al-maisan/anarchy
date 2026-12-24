# web

The static web app (design 3.2): plain HTML/JS/CSS, no build step on the
server. `make web` puts what is installed under `/usr/share/anarchy/web`
into `bin/web/`: the two pages and `_/`, with the build's version and
commit in `_/build.json` (the footer's "Source" link).

| Path (Caddy example) | File |
|---|---|
| `/<name>/`, `/<name>/reschedule` | `book.html`: week view (list view on phones), booking dialog; on `reschedule` the slot picker for the link's token |
| `/<name>/confirm`, `/cancel`, `/nomail` | `link.html`: one button that sends the `POST` |
| `/_/…` | `_/`: the app's own files and `_/vendor/` |
| anything else | 404 |

`_` cannot be a tenant name, so no page name hides a file.

- `_/tt.js` runs first and creates the one Trusted Types policy `anarchy`:
  it makes only the URL of the proof-of-work worker
  (`_/vendor/altcha-3.9.0/pbkdf2.js`). ALTCHA creates its own
  `svelte-trusted-html`. The CSP allows exactly these two.
- `_/strings.js` holds every text (English); the app puts texts and data
  only into `textContent`.
- `_/app.js` reads `GET /api/<name>/config` and `…/slots`. The public
  config it uses: `title`, `display_name`, `time_zone` (IANA name; UTC if
  unknown), `privacy_host` (who hosts the page; a default text if empty),
  `keep_days` (how long bookings are kept after the meeting: the days until
  the request state and the booking event are deleted; 0 = not said, also
  when the tenant keeps its events).
- Link pages take the token from the URL fragment (`#t=<token>&s=<slot>`);
  loading a page sends no request with the token, only the button does.
- The ALTCHA widget is made by the app after `$altcha.defaults` turns its
  footer off: the footer writes HTML from a plain string, which Trusted
  Types refuse (found in the browser test).

## Vendored files

`_/vendor/<package>-<version>/` holds files copied unchanged from the npm
archives; `vendor.json` records for each package the archive URL, its
sha512 (`integrity` of the npm registry), and each file's path in the
archive and sha384 (the `integrity` attribute in the pages).
`_/licences.txt` holds every licence text, also of the libraries bundled
inside them (Preact, `@full-ui/headless-calendar`, `temporal-polyfill`,
Svelte).

To check or change a package, by hand (nothing of it is run):

1. `curl -sSfO https://registry.npmjs.org/<name>/-/<name>-<version>.tgz` into
   an empty directory, compare `sha512-$(openssl dgst -sha512 -binary
   <file> | base64 -w0)` with `dist.integrity` from
   `https://registry.npmjs.org/<name>/<version>`.
2. `tar -xzf` it, read the files, copy them to `_/vendor/`, update
   `vendor.json`, the `integrity` attributes and `_/licences.txt`.
3. `go test ./web/` fails on any changed, missing or unrecorded file, on a
   wrong `integrity`, and on a licence text missing from `_/licences.txt`.

## Tests

`go test ./web/` checks the vendored files and the pages: no inline script
or style, no event-handler or `style` attribute, every script and
stylesheet a file of the app with the recorded hash, scripts deferred with
`tt.js` first, and no HTML sink in the app's own scripts.

`make test-web` runs `TestBrowser`: headless Chrome loads the pages behind
a server with the Caddy example's headers (CSP with Trusted Types,
COEP/COOP/CORP), against a real anarchy-api. It books a slot (with the real
proof of work), confirms and reschedules by link, checks that the token
goes out only in the button's `POST`, that no further Trusted Types
policy can be made, the reschedule page's text on a 503 (design 3.18), the
week and the list view, and that the browser console stays empty. With the
real anarchy-core behind the api (`move_test.go`; calendar and relay in
memory) it books, confirms and moves a booking by the links of the mails:
the event keeps its `UID` and video room, a double click and a repeat
after success are dropped, a link with a known ID and a wrong MAC gets 202
and no mail, a host move works with max moves = 0 while the guest's link
is refused, and no token reaches core's log. It is skipped without Chrome;
CI runs it.
