#!/usr/bin/env python3
"""Writes d1b-passkeys.json: the passkey routes (auth_routes/passkeys.rs) up to the authenticator: the ceremony
options, and every rejection of a ceremony that cannot finish (a signature needs the random challenge, so the
successful ceremonies are proved in a browser and in the Go tests instead).

Base: the dev seed (--snapshot data/orbit.sqlite, or --pg-template of a dev seed). The origin is localhost, since
WebAuthn refuses an IP address.

    python3 d1b-passkeys-scenario.py DIR     # writes DIR/d1b-passkeys.json
"""
import json
import os
import sys

ORIGIN = "http://localhost:8888"
BROWSER = {"origin": ORIGIN}
CHALLENGE = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
MISSING = "01a23dc1-0000-7000-8000-0000000c0ffe"

steps = []


def http(method, path, header=BROWSER, body=None, text=None, capture=None, name=None):
    step = {"kind": "http", "method": method, "path": path}
    if name:
        step["name"] = name
    if header is not None:
        step["header"] = dict(header)
    if body is not None:
        step["json"] = body
    if text is not None:
        step["text"] = text
        step["header"] = {**step.get("header", {}), "content-type": "application/json"}
    if capture:
        step["capture"] = capture
    steps.append(step)


FAKE = {"id": "AAAA", "rawId": "AAAA", "type": "public-key", "response": {"clientDataJSON": "e30",
                                                                         "attestationObject": "oA"}}
FAKE_GET = {"id": "AAAA", "rawId": "AAAA", "type": "public-key",
            "response": {"clientDataJSON": "e30", "authenticatorData": "AA", "signature": "AA", "userHandle": "AA"}}

# Signed out.
http("GET", "/api/v1/auth/passkeys", name="list needs a session")
http("POST", "/api/v1/auth/passkeys/register/start", body={"password": "x"}, name="register start needs a session")
http("POST", "/api/v1/auth/passkeys/register/finish", body={"challenge_token": "x", "name": "a", "credential": FAKE})
http("DELETE", f"/api/v1/auth/passkeys/{MISSING}", name="delete needs a session")
http("POST", "/api/v1/auth/passkey/login/start", name="login start", capture={"login1": "/challenge_token",
                                                                          "c1": "/options/publicKey/challenge"})
http("POST", "/api/v1/auth/passkey/login/start", header={}, name="login start without an Origin")
http("POST", "/api/v1/auth/passkey/login/start", capture={"login2": "/challenge_token", "c2": "/options/publicKey/challenge"})
for text in ["", "{}", '{"challenge_token":"x"}', '{"challenge_token":"x","credential":{},"extra":1}']:
    http("POST", "/api/v1/auth/passkey/login/finish", text=text)
http("POST", "/api/v1/auth/passkey/login/finish", body={"challenge_token": "unknown", "credential": FAKE_GET},
     name="login finish with an unknown challenge")
http("POST", "/api/v1/auth/passkey/login/finish", body={"challenge_token": "${login1}", "credential": {"x": 1}},
     name="login finish with a credential that does not parse")
http("POST", "/api/v1/auth/passkey/login/finish", body={"challenge_token": "${login1}", "credential": FAKE_GET},
     name="the challenge is used up")
http("POST", "/api/v1/auth/passkey/login/finish", body={"challenge_token": "${login2}", "credential": FAKE_GET},
     name="login finish with a bad signature")

# The app's sign-in.
for text in ["", "{}", '{"code_challenge":"x"}']:
    http("POST", "/api/v1/auth/passkey/app/start", text=text)
for body in [{"code_challenge": "short", "redirect": "orbit://auth/callback"},
             {"code_challenge": CHALLENGE, "redirect": "https://evil.example/cb"},
             {"code_challenge": CHALLENGE, "redirect": "orbit://auth/callback/"}]:
    http("POST", "/api/v1/auth/passkey/app/start", body=body, name="app start refused: " + body["redirect"])
http("POST", "/api/v1/auth/passkey/app/start", header={}, body={"code_challenge": CHALLENGE, "redirect": "orbit://auth/callback"},
     name="app start", capture={"flow": "/authorize_url|after:#flow="})
http("POST", "/api/v1/auth/passkey/login/start", capture={"login3": "/challenge_token", "c3": "/options/publicKey/challenge"})
http("POST", "/api/v1/auth/passkey/app/finish", body={"flow": "${flow}", "challenge_token": "${login3}",
                                                      "credential": FAKE_GET}, name="app finish with a bad passkey")
http("POST", "/api/v1/auth/passkey/app/finish", body={"flow": "${flow}", "challenge_token": "unknown",
                                                      "credential": FAKE_GET}, name="app finish with an unknown challenge")
for text in ["", '{"flow":"x"}']:
    http("POST", "/api/v1/auth/passkey/app/finish", text=text)
http("POST", "/api/v1/auth/providers/exchange", body={"handoff": "${flow}", "code_verifier": "x"},
     name="an app flow is not a handoff")

# Signed in.
http("POST", "/api/v1/auth/login", body={"email": "${email}", "password": "${password}"})
http("GET", "/api/v1/auth/passkeys", name="no passkeys yet")
for text in ["", "[]", '{"password":5}', '{"password":"x","extra":1}']:
    http("POST", "/api/v1/auth/passkeys/register/start", text=text)
http("POST", "/api/v1/auth/passkeys/register/start", body={}, name="register start without the password")
http("POST", "/api/v1/auth/passkeys/register/start", body={"password": "wrong password"}, name="wrong password")
http("POST", "/api/v1/auth/passkeys/register/start", body={"password": "${password}"}, name="register start",
     capture={"reg1": "/challenge_token", "rc1": "/options/publicKey/challenge"})
http("POST", "/api/v1/auth/passkeys/register/start", body={"password": "${password}"}, name="register start again",
     capture={"reg2": "/challenge_token", "rc2": "/options/publicKey/challenge"})
for text in ["", "{}", '{"challenge_token":"x","name":"a"}', '{"challenge_token":"x","credential":{}}',
             '{"challenge_token":"x","name":"a","credential":{},"extra":1}']:
    http("POST", "/api/v1/auth/passkeys/register/finish", text=text)
for name in ["", " ", "x" * 101]:
    http("POST", "/api/v1/auth/passkeys/register/finish", body={"challenge_token": "${reg1}", "name": name,
                                                                "credential": FAKE}, name=f"name {name[:5]!r}")
http("POST", "/api/v1/auth/passkeys/register/finish", body={"challenge_token": "unknown", "name": "Laptop",
                                                            "credential": FAKE}, name="unknown registration")
http("POST", "/api/v1/auth/passkeys/register/finish", body={"challenge_token": "${reg1}", "name": "Laptop",
                                                            "credential": FAKE}, name="a credential that does not verify")
http("POST", "/api/v1/auth/passkeys/register/finish", body={"challenge_token": "${reg1}", "name": "Laptop",
                                                            "credential": FAKE}, name="the registration is used up")
http("POST", "/api/v1/auth/passkeys/register/finish", body={"challenge_token": "${reg2}", "name": "Laptop",
                                                            "credential": {"id": 1}}, name="a credential that does not parse")
for path in [MISSING, "nope"]:
    http("DELETE", f"/api/v1/auth/passkeys/{path}", name=f"delete {path}")
http("GET", "/api/v1/auth/passkeys/x", name="passkey GET is not a route")

scenario = {"version": 1, "name": "d1b-passkeys",
            "description": "Hand-written: the passkey routes (auth_routes/passkeys.rs) up to the authenticator, with every rejection. Base: dev seed, localhost origin.",
            "origin": ORIGIN,
            "vars": {"email": "test@example.com", "password": "password"},
            "steps": steps}
out = sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__))
with open(os.path.join(out, "d1b-passkeys.json"), "w") as f:
    json.dump(scenario, f, indent=1)
    f.write("\n")
print(len(steps), "steps")
