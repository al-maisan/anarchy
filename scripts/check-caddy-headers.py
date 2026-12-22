# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Tests the response-header allowlist of examples/caddy/Caddyfile (design
# 3.12): a fake backend sends hostile headers; on /api/* only the proxy's
# own headers may come through. The example is turned into a local test
# config (plain HTTP on 127.0.0.1, no admin, the backend on TCP).
# Usage: python3 -I check-caddy-headers.py <caddy binary> <Caddyfile>
import http.client
import http.server
import os
import subprocess
import sys
import tempfile
import threading
import time

caddy, example = sys.argv[1], sys.argv[2]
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
           "cross-origin-resource-policy"}


class Backend(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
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
    if "127.0.0.1:%d" % BACK not in conf or "admin off" not in conf:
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
        finally:
            proc.terminate()
            proc.wait(timeout=10)
    bad = []
    got = {k.lower(): v for k, v in r.getheaders()}
    for k in got:
        if k not in ALLOWED:
            bad.append("passes backend or extra header %s" % k)
    if got.get("content-type") != "application/json; charset=utf-8":
        bad.append("content-type is %r" % got.get("content-type"))
    if got.get("cache-control") != "no-store":
        bad.append("cache-control is %r" % got.get("cache-control"))
    if not got.get("strict-transport-security", "").startswith("max-age=31536000"):
        bad.append("HSTS is the backend's")
    if not got.get("content-security-policy", "").startswith("default-src 'self'"):
        bad.append("CSP is the backend's")
    if bad:
        sys.exit("check-caddy-headers: " + "; ".join(bad))
    print("check-caddy-headers: ok")


main()
