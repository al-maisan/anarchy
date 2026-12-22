# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Tests the response-header allowlist of examples/caddy/Caddyfile (design
# 3.12): a fake backend sends hostile headers; on /api/* only the proxy's
# own headers may come through, plus Retry-After on 429/503 and Allow on 405. It also checks the routes of the web app:
# the two pages on their paths, files under /_/, 404 for everything else.
# The example is turned into a local test config (plain HTTP on 127.0.0.1,
# no admin, the backend on TCP, the repo's web/ as the root).
# Usage: python3 -I check-caddy-headers.py <caddy binary> <Caddyfile> <web dir>
import http.client
import http.server
import os
import subprocess
import sys
import tempfile
import threading
import time

caddy, example, webdir = sys.argv[1], sys.argv[2], os.path.abspath(sys.argv[3])
FRONT, BACK = 18080, 18081

HOSTILE = [("Set-Cookie", "a=b"), ("Location", "https://evil.example.org/"), ("Server", "evil/1"),
           ("Access-Control-Allow-Origin", "*"), ("Access-Control-Allow-Credentials", "true"),
           ("Refresh", "0"), ("WWW-Authenticate", "Basic"), ("X-Accel-Redirect", "/etc/passwd"),
           ("Strict-Transport-Security", "max-age=1"), ("Content-Security-Policy", "default-src *"),
           ("Content-Type", "text/html"), ("Cache-Control", "public"), ("X-Odd-Header", "1"),
           ("Link", "<https://evil.example.org/>; rel=preload"), ("Clear-Site-Data", "*")]

ALLOWED = {"cache-control", "content-type", "content-length", "date", "strict-transport-security",
           "content-security-policy", "x-content-type-options", "x-frame-options", "referrer-policy",
           "permissions-policy", "cross-origin-opener-policy", "cross-origin-embedder-policy",
           "cross-origin-resource-policy", "x-robots-tag"}

# path → (status, text the body must hold)
ROUTES = [("/anna-k7q2x9/", 200, 'id="calendar"'), ("/anna-k7q2x9/reschedule", 200, 'id="calendar"'),
          ("/anna-k7q2x9/confirm", 200, 'id="slot"'), ("/anna-k7q2x9/cancel", 200, 'id="slot"'),
          ("/anna-k7q2x9/nomail", 200, 'id="slot"'), ("/_/app.js", 200, "use strict"),
          ("/_/vendor/altcha-3.9.0/pbkdf2.js", 200, "use strict"), ("/_/licences.txt", 200, "MIT")] + [
    (p, 404, "") for p in ["/", "/book.html", "/link.html", "/README.md", "/vendor.json", "/web_test.go",
                           "/_/", "/_/vendor/", "/_/nope.js", "/_/vendor/altcha-3.9.0", "/anna-k7q2x9", "/anna-k7q2x9/x", "/AB/", "/ab/",
                           "/anna-k7q2x9/confirm/", "/_/../README.md", "/_/%2e%2e/README.md", "/anna-k7q2x9/book.html"]]


# Backend path → status. Every answer also carries Retry-After and Allow:
# only 429/503 may pass the first, only 405 the second.
STATUS = {"/api/anna-k7q2x9/config": 200, "/api/anna-k7q2x9/wait": 429, "/api/anna-k7q2x9/busy": 503,
          "/api/anna-k7q2x9/method": 405, "/api/anna-k7q2x9/bad": 400}
PASSES = {200: None, 429: "retry-after", 503: "retry-after", 405: "allow", 400: None}


class Backend(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(STATUS.get(self.path, 404))
        self.send_header("Retry-After", "7")
        self.send_header("Allow", "GET")
        for k, v in HOSTILE:
            self.send_header(k, v)
        self.send_header("Content-Length", "2")
        self.end_headers()
        self.wfile.write(b"{}")

    def log_message(self, *args):
        pass


def main():
    conf = open(example).read()
    conf = conf.replace("{\n\tservers {", "{\n\tadmin off\n\tauto_https off\n\tservers {", 1)
    conf = conf.replace("book.example.org {", "http://127.0.0.1:%d {" % FRONT, 1)
    conf = conf.replace("unix//run/anarchy/api.sock", "127.0.0.1:%d" % BACK, 1)
    conf = conf.replace("root * /usr/share/anarchy/web", "root * " + webdir)
    if "127.0.0.1:%d" % BACK not in conf or "admin off" not in conf or "/usr/share/anarchy" in conf:
        sys.exit("check-caddy-headers: could not adapt the example (did its layout change?)")
    srv = http.server.HTTPServer(("127.0.0.1", BACK), Backend)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    with tempfile.TemporaryDirectory() as d:
        path = os.path.join(d, "Caddyfile")
        open(path, "w").write(conf)
        proc = subprocess.Popen([caddy, "run", "--config", path, "--adapter", "caddyfile"],
                                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            for _ in range(50):
                try:
                    c = http.client.HTTPConnection("127.0.0.1", FRONT, timeout=2)
                    c.request("GET", "/api/anna-k7q2x9/config")
                    r = c.getresponse()
                    r.read()
                    break
                except OSError:
                    time.sleep(0.1)
            else:
                sys.exit("check-caddy-headers: caddy did not answer")
            answers = {}
            for path, status in STATUS.items():
                c = http.client.HTTPConnection("127.0.0.1", FRONT, timeout=2)
                c.request("GET", path)
                ra = c.getresponse()
                ra.read()
                h = {k.lower(): v for k, v in ra.getheaders()}
                h["status"] = ra.status
                answers[path] = (status, h)
            routes = []
            for path, status, text in ROUTES:
                c = http.client.HTTPConnection("127.0.0.1", FRONT, timeout=2)
                c.request("GET", path)
                rr = c.getresponse()
                body = rr.read().decode("utf-8", "replace")
                if rr.status != status or text not in body:
                    routes.append("%s: %d, want %d" % (path, rr.status, status))
                cc = "no-cache" if status == 200 and not path.startswith("/_/vendor/") else None
                if status == 200 and rr.getheader("Cache-Control") != cc:
                    routes.append("%s: cache-control %r, want %r" % (path, rr.getheader("Cache-Control"), cc))
                if rr.getheader("X-Robots-Tag") != "noindex, nofollow" or rr.getheader("Cross-Origin-Embedder-Policy") != "require-corp":
                    routes.append("%s: site headers missing" % path)
        finally:
            proc.terminate()
            proc.wait(timeout=10)
    bad = []
    for path, (status, got) in answers.items():
        want = PASSES[status]
        if got["status"] != status:
            bad.append("%s: status %d, want %d" % (path, got["status"], status))
        for k in got:
            if k != "status" and k not in ALLOWED and k != want:
                bad.append("%s: passes backend or extra header %s" % (path, k))
        if want and got.get(want) != {"retry-after": "7", "allow": "GET"}[want]:
            bad.append("%s: %s is %r" % (path, want, got.get(want)))
        if got.get("content-type") != "application/json; charset=utf-8":
            bad.append("%s: content-type is %r" % (path, got.get("content-type")))
        if got.get("cache-control") != "no-store":
            bad.append("%s: cache-control is %r" % (path, got.get("cache-control")))
        if not got.get("strict-transport-security", "").startswith("max-age=31536000"):
            bad.append("%s: HSTS is the backend's" % path)
        if not got.get("content-security-policy", "").startswith("default-src 'self'"):
            bad.append("%s: CSP is the backend's" % path)
    bad += routes
    if bad:
        sys.exit("check-caddy-headers: " + "; ".join(bad))
    print("check-caddy-headers: ok")


main()
