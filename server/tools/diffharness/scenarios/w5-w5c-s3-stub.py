#!/usr/bin/env python3
"""A stand-in for S3 for w5-w5c-admin.json: stores objects in memory, answers every request without checking the
signature. Path style only (`/bucket/key`).

    w5-w5c-s3-stub.py PORT [-v]
"""
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlsplit

objects = {}
lock = threading.Lock()
verbose = "-v" in sys.argv


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def reply(self, status, body=b"", headers=None):
        self.send_response(status)
        for k, v in (headers or {}).items():
            self.send_header(k, v)
        self.send_header("content-length", str(len(body)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)

    def handle_any(self):
        path = urlsplit(self.path)
        length = int(self.headers.get("content-length", 0) or 0)
        body = self.rfile.read(length) if length else b""
        if verbose:
            print(self.command, self.path, file=sys.stderr)
        key = path.path
        with lock:
            if self.command == "PUT":
                objects[key] = body
                return self.reply(200, b"", {"etag": '"w5c"'})
            if self.command in ("GET", "HEAD"):
                if key in objects:
                    return self.reply(200, objects[key], {"etag": '"w5c"', "content-type": "application/octet-stream"})
                if key.count("/") <= 1:  # the bucket: an empty listing
                    xml = b'<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>'
                    return self.reply(200, xml, {"content-type": "application/xml"})
                return self.reply(404, b'<Error><Code>NoSuchKey</Code></Error>', {"content-type": "application/xml"})
            if self.command == "DELETE":
                objects.pop(key, None)
                return self.reply(204)
        self.reply(405)

    do_GET = do_PUT = do_HEAD = do_DELETE = do_POST = handle_any

    def log_message(self, *args):
        pass


ThreadingHTTPServer(("127.0.0.1", int(sys.argv[1])), Handler).serve_forever()
