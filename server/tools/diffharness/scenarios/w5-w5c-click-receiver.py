#!/usr/bin/env python3
"""Stand-in for a chat integration (w5-w5c-chat.json). It takes a button click (POST, JSON or `payload=` form), answers
200 and then posts one reply to the click's `response_url`, as a real integration does.

    w5-w5c-click-receiver.py PORT
"""
import json
import os
import sys
import threading
import urllib.error
import urllib.parse
import urllib.request
from http.server import BaseHTTPRequestHandler, HTTPServer


def replay_servers():
    """The `--listen` addresses of the servers a replay runs (their database is in a /tmp/diffh-* work folder)."""
    found = []
    for pid in os.listdir("/proc"):
        try:
            with open("/proc/%s/cmdline" % pid, "rb") as f:
                args = f.read().decode(errors="replace").split("\0")
        except OSError:
            continue
        if "serve" in args and "--listen" in args and any("/diffh-" in arg for arg in args):
            found.append(args[args.index("--listen") + 1])
    return found


def reply(url):
    """The public origin of a replay is fixed (the dev server's), so the receiver sends the reply to every replay
    server: only the one that made the response token takes it; the others answer 404."""
    path = urllib.parse.urlsplit(url).path
    for listen in replay_servers():
        request = urllib.request.Request(
            "http://%s%s" % (listen, path), data=json.dumps({"text": "click received"}).encode(),
            headers={"content-type": "application/json"}, method="POST")
        try:
            urllib.request.urlopen(request, timeout=5).read()
        except urllib.error.HTTPError:
            pass
        except Exception as error:
            print("reply failed:", error, file=sys.stderr)


class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        raw = self.rfile.read(int(self.headers.get("content-length", 0)))
        text = raw.decode()
        if text.startswith("payload="):
            text = urllib.parse.parse_qs(text)["payload"][0]
        payload = json.loads(text)
        self.send_response(200)
        self.send_header("content-length", "0")
        self.end_headers()
        threading.Timer(0.2, reply, [payload["response_url"]]).start()

    def log_message(self, *args):
        pass


HTTPServer(("127.0.0.1", int(sys.argv[1])), Handler).serve_forever()
