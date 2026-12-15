"""A stand-in for the shared daemon of an old memstate release.

CI starts it and names it in config.env. The check of install.sh and
install.ps1 must start the daemon that it installed, so it must not report
the version of this one. Usage: old-daemon.py PORT
"""

import http.server, json, sys


class Old(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        body = json.dumps({"service": "memstate", "version": "0.0.1"}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


http.server.HTTPServer(("127.0.0.1", int(sys.argv[1])), Old).serve_forever()
