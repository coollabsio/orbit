#!/usr/bin/env python3
"""A fake OpenID Connect provider for the d1b-providers scenario and the live check.

    python3 fake_oidc.py PORT

The authorization code is the subject and names the person: `alice` signs in as sub `alice`, email alice@example.com, verified.
Prefixes change the answer: `u-` unverified email, `s-` email_verified as the string "true", `n-` no email,
`bad` a 400 from the token endpoint, `tokerr` a 200 with `error`, `nosub` a userinfo without sub.
GET /authorize redirects straight back to redirect_uri with code=alice (or ?login_hint=<code>).
"""
import base64
import json
import sys
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT = int(sys.argv[1])
ISSUER = f"http://127.0.0.1:{PORT}"


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def answer(self, status, body, headers=None):
        data = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("content-type", "application/json")
        for k, v in (headers or {}).items():
            self.send_header(k, v)
        self.send_header("content-length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        url = urllib.parse.urlsplit(self.path)
        query = dict(urllib.parse.parse_qsl(url.query))
        if url.path == "/.well-known/openid-configuration":
            return self.answer(200, {"issuer": ISSUER, "authorization_endpoint": ISSUER + "/authorize",
                                     "token_endpoint": ISSUER + "/token", "userinfo_endpoint": ISSUER + "/userinfo"})
        if url.path == "/authorize":
            code = query.get("login_hint", "alice")
            target = query["redirect_uri"] + "?" + urllib.parse.urlencode({"code": code, "state": query["state"]})
            self.send_response(302)
            self.send_header("location", target)
            self.end_headers()
            return
        if url.path == "/userinfo":
            code = self.headers.get("authorization", "").removeprefix("Bearer ")
            if code == "nosub":
                return self.answer(200, {"email": "x@example.com"})
            name = code[2:] if code[:2] in ("u-", "s-", "n-") else code
            info = {"sub": code, "name": name.capitalize(), "preferred_username": name}
            if not code.startswith("n-"):
                info["email"] = f"{name.upper() if code.startswith('s-') else name}@example.com"
                info["email_verified"] = "true" if code.startswith("s-") else not code.startswith("u-")
            return self.answer(200, info)
        self.answer(404, {"error": "not_found"})

    def do_POST(self):
        length = int(self.headers.get("content-length", 0))
        form = dict(urllib.parse.parse_qsl(self.rfile.read(length).decode()))
        if self.path != "/token":
            return self.answer(404, {"error": "not_found"})
        basic = self.headers.get("authorization", "")
        client = base64.b64decode(basic.removeprefix("Basic ")).decode() if basic.startswith("Basic ") else ""
        if client != "orbit-test:fake%2Bsecret" or not form.get("code_verifier"):
            return self.answer(401, {"error": "invalid_client"})
        code = form.get("code", "")
        if code == "bad":
            return self.answer(400, {"error": "invalid_grant"})
        if code == "tokerr":
            return self.answer(200, {"error": "invalid_grant"})
        self.answer(200, {"access_token": code, "token_type": "Bearer"})


ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
