"""Webhook receiver for the Lima e2e test: prints one JSON line per notification, with whether its signature is right.

Run: python3 alert_receiver.py PORT SECRET
"""
import hashlib
import hmac
import json
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer

PORT, SECRET = int(sys.argv[1]), sys.argv[2].encode()


class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        want = "sha256=" + hmac.new(SECRET, body, hashlib.sha256).hexdigest()
        signed = hmac.compare_digest(want, self.headers.get("X-Unpack-Signature", ""))
        d = json.loads(body)
        a = d["alert"]
        print(json.dumps({"event": d["event"], "rule": a["rule"], "id": a["id"], "severity": a["severity"],
                          "service": a.get("service", ""), "machine": a.get("machine", ""), "signed": signed,
                          "text": d["text"]}), flush=True)
        self.send_response(200)
        self.end_headers()

    def log_message(self, *args):
        pass


HTTPServer(("", PORT), Handler).serve_forever()
