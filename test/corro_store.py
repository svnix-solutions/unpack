#!/usr/bin/env python3
"""Reads or writes a raw record of the cluster store through the local Corrosion API, as root on a machine.

  corro_store.py get KEY          prints the stored value as it is, or exits 1 if there's none
  corro_store.py put KEY VALUE    stores VALUE as it is, bypassing the daemon (to test migrations)

KEY is the full key, with its namespace, such as alerts:channel/hook.
"""
import base64
import binascii
import json
import sys
import urllib.request

API = "http://127.0.0.1:51002"


def token():
    with open("/var/lib/unpack/machine.json") as f:
        return json.load(f)["CorrosionAPIToken"]


def call(path, body):
    req = urllib.request.Request(API + path, data=json.dumps(body).encode(), method="POST", headers={
        "Content-Type": "application/json", "Accept": "application/json",
        "Authorization": "Bearer " + token()})
    with urllib.request.urlopen(req, timeout=10) as resp:
        return resp.read().decode()


def get(key):
    out = call("/v1/queries", {"query": "SELECT value FROM cluster WHERE key = ?", "params": [key]})
    for line in out.splitlines():
        msg = json.loads(line)
        if "row" in msg:
            value = msg["row"][1][0]
            # Corrosion returns blobs base64-encoded.
            try:
                value = base64.b64decode(value, validate=True).decode()
            except (binascii.Error, UnicodeDecodeError):
                pass
            print(value)
            return 0
        if "error" in msg:
            print(msg["error"], file=sys.stderr)
            return 2
    return 1


def put(key, value):
    call("/v1/transactions", [{
        "query": "INSERT OR REPLACE INTO cluster (key, value, updated_at) VALUES (?, CAST(? AS BLOB), "
                 "datetime('now', 'subsec'))",
        "params": [key, value]}])
    return 0


if __name__ == "__main__":
    if len(sys.argv) == 3 and sys.argv[1] == "get":
        sys.exit(get(sys.argv[2]))
    if len(sys.argv) == 4 and sys.argv[1] == "put":
        sys.exit(put(sys.argv[2], sys.argv[3]))
    print(__doc__, file=sys.stderr)
    sys.exit(2)
