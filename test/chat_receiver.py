"""Stands in for Discord, Teams and Telegram in the Lima e2e test. It checks each body has the shape that service
needs, answers as it would, and prints one JSON line per notification: its kind, headline and whether it was valid.

Discord posts to /api/webhooks/..., Teams to /teams..., and Telegram to /bot<token>/sendMessage. Telegram's chat -1
is refused with its "chat not found" error.

Run: python3 chat_receiver.py PORT
"""
import html
import json
import re
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer

PORT = int(sys.argv[1])


def discord(d):
    e = d["embeds"][0]
    ok = isinstance(e["color"], int) and d["allowed_mentions"] == {"parse": []} and len(e["title"]) <= 256
    ok = ok and all(set(f) == {"name", "value", "inline"} for f in e["fields"])
    return e["title"], ok


def teams(d):
    a = d["attachments"][0]
    card = a["content"]
    ok = d["type"] == "message" and a["contentType"] == "application/vnd.microsoft.card.adaptive"
    ok = ok and card["type"] == "AdaptiveCard" and card["body"][1]["type"] == "FactSet"
    return card["body"][0]["text"], ok


def telegram(d):
    first = d["text"].split("\n")[0]
    ok = d["parse_mode"] == "HTML" and first.startswith("<b>") and first.endswith("</b>") and len(d["text"]) <= 4096
    return html.unescape(first[3:-4]), ok


class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        status, answer = 204, b""
        try:
            d = json.loads(body)
            if self.path.startswith("/api/webhooks/"):
                kind, (headline, ok) = "discord", discord(d)
            elif self.path.startswith("/teams"):
                kind, (headline, ok) = "teams", teams(d)
                status = 202
            elif re.fullmatch(r"/bot[0-9]+:[A-Za-z0-9_-]+/sendMessage", self.path):
                if d["chat_id"] == "-1":
                    self.answer(400, b'{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}')
                    return
                kind, (headline, ok) = "telegram", telegram(d)
                status, answer = 200, b'{"ok":true,"result":{"message_id":1}}'
            else:
                self.answer(404, b"not found")
                return
        except (KeyError, IndexError, TypeError, ValueError) as err:
            kind, headline, ok = self.path, repr(err), False
        print(json.dumps({"kind": kind, "valid": ok, "text": headline}), flush=True)
        self.answer(status, answer)

    def answer(self, status, body):
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


HTTPServer(("", PORT), Handler).serve_forever()
