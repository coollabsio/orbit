#!/usr/bin/env python3
"""Writes d1b-providers.json: sign in with a provider (auth_routes/providers.rs) through OpenID Connect: start,
the callback, the exchange, the password link, connect and confirm from a session, the native redirect, connected
accounts, and every rejection.

Base: the dev seed (--snapshot data/orbit.sqlite, or --pg-template of a dev seed). Both servers need the fake
identity provider of d1b-fake-oidc.py and these variables in the shell:

    python3 d1b-fake-oidc.py 24209 &
    ORBIT_OIDC_ISSUER=http://127.0.0.1:24209 ORBIT_OIDC_CLIENT_ID=orbit-test ORBIT_OIDC_CLIENT_SECRET=fake+secret \\
      ORBIT_OIDC_DISPLAY_NAME=Fake /tmp/diffh replay ... d1b-providers.json

The authorization code names the person at the fake provider: `newbie` is newbie@example.com, verified; `u-` makes
the email unverified, `bad` makes the token request fail. Google and GitHub talk only to the real providers, so
their flows end at the start step (not configured).

    python3 d1b-providers-scenario.py DIR     # writes DIR/d1b-providers.json
"""
import json
import os
import sys

ORIGIN = "http://127.0.0.1:8888"
BROWSER = {"origin": ORIGIN}
# RFC 7636 appendix B.
VERIFIER = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
CHALLENGE = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
START = "/api/v1/auth/providers/oidc/start"

steps = []
flows = 0


def http(method, path, header=None, body=None, text=None, capture=None, name=None):
    step = {"kind": "http", "method": method, "path": path}
    if name:
        step["name"] = name
    if header is not None:
        step["header"] = dict(header)
    if body is not None:
        step["json"] = body
    if text is not None:
        step["text"] = text
    if capture:
        step["capture"] = capture
    steps.append(step)


def flow(code, intent="sign_in", redirect="web", return_to=None, password=None, callback_query=None, native=False):
    """Start, then the callback; returns the handoff variable."""
    global flows
    flows += 1
    body = {"intent": intent, "code_challenge": CHALLENGE, "redirect": redirect}
    if return_to is not None:
        body["return_to"] = return_to
    if password is not None:
        body["password"] = password
    state, handoff = f"state{flows}", f"handoff{flows}"
    http("POST", START, header=BROWSER, body=body, name=f"start {intent} for {code}",
         capture={state: "/authorize_url|after:state=|before:&"})
    query = callback_query if callback_query is not None else f"code={code}&state=${{{state}}}"
    http("GET", f"/api/v1/auth/providers/oidc/callback?{query}", name=f"callback for {code}",
         capture={handoff: "header:location|after:handoff=|before:&"})
    return handoff


def exchange(handoff, verifier=VERIFIER, header=BROWSER, name=None, capture=None):
    http("POST", "/api/v1/auth/providers/exchange", header=header,
         body={"handoff": f"${{{handoff}}}", "code_verifier": verifier}, name=name, capture=capture)


# Signed out.
http("GET", "/api/v1/auth/options", name="options list the configured provider")
http("GET", "/api/v1/auth/connected-accounts", name="connected accounts need a session")
http("DELETE", "/api/v1/auth/connected-accounts/oidc", header=BROWSER, name="disconnect needs a session")
http("DELETE", "/api/v1/auth/connected-accounts/nope", header=BROWSER)
good = {"intent": "sign_in", "code_challenge": CHALLENGE, "redirect": "web"}
for provider in ["google", "github", "nope", "OIDC"]:
    http("POST", f"/api/v1/auth/providers/{provider}/start", header=BROWSER, body=good,
         name=f"start {provider}: not configured")
http("POST", "/api/v1/auth/providers/nope/start", header=BROWSER, text="{", name="bad body before the provider")
http("POST", START, header={"origin": ORIGIN, "content-type": "text/plain"}, text=json.dumps(good),
     name="start without JSON content type")
for text in ["", "{}", "[]", '{"intent":"sign_in"}', '{"intent":"log_in","code_challenge":"x","redirect":"web"}',
             '{"intent":null,"code_challenge":"x","redirect":"web"}',
             '{"intent":"sign_in","code_challenge":"x","redirect":"web","extra":1}',
             '{"intent":"sign_in","code_challenge":"x","redirect":"web","return_to":5}']:
    http("POST", START, header={"origin": ORIGIN, "content-type": "application/json"}, text=text)
for bad in [{"code_challenge": "short"}, {"code_challenge": CHALLENGE[:-1] + "+"},
            {"redirect": "https://evil.example/cb"}, {"redirect": "orbit://auth/callback/"},
            {"return_to": "https://evil.example"}, {"return_to": "//evil.example"}, {"return_to": "/a\\b"},
            {"return_to": "/a\nb"}, {"return_to": "relative"}, {"return_to": "/" + "x" * 2048},
            {"intent": "connect"}, {"intent": "confirm"}, {"code_challenge": "short", "intent": "connect"}]:
    http("POST", START, header=BROWSER, body={**good, **bad}, name="start refused: " + json.dumps(bad)[:60])
http("GET", "/api/v1/auth/providers/oidc/start", name="start is POST only")
http("POST", "/api/v1/auth/providers/oidc/callback", name="callback is GET only")
http("GET", "/api/v1/auth/providers/exchange", name="exchange is POST only")

# The callback without a flow, or with a bad one.
for query in ["", "code=x", "state=unknown&code=x", "state=" + "a" * 257, "state=a&state=b", "code=a&code=b&state=x",
              "error=x&error=y", "state=x&extra=1&extra=2", "state=%zz&code=%"]:
    http("GET", f"/api/v1/auth/providers/oidc/callback?{query}", name=f"callback ?{query[:40]}")
http("GET", "/api/v1/auth/providers/nope/callback?state=x", name="callback of an unknown provider")

# A new account, then its connected accounts, then a refused disconnect (its only way in).
newbie = flow("newbie", return_to="/oauth/authorize?client_id=x&scope=a b")
exchange(newbie, verifier="wrong-verifier-" + "x" * 30, name="exchange with another verifier")
exchange(newbie, name="the handoff is gone after a wrong verifier")
newbie = flow("newbie")
exchange(newbie, name="sign up through the provider")
exchange(newbie, name="a handoff is single use")
http("GET", "/api/v1/auth/me", name="signed in as the new account")
http("GET", "/api/v1/auth/connected-accounts", name="the new account's connected account")
http("DELETE", "/api/v1/auth/connected-accounts/oidc", header=BROWSER, name="the only sign-in method stays")
http("DELETE", "/api/v1/auth/connected-accounts/google", header=BROWSER, name="disconnect a provider that is not connected")
http("POST", "/api/v1/auth/logout", header=BROWSER)
newbie = flow("newbie")
exchange(newbie, name="the identity signs in again")
http("POST", "/api/v1/auth/logout", header=BROWSER)

# Refusals at the exchange.
exchange(flow("whoever", callback_query="error=access_denied&state=${state%d}" % (flows + 1)), name="denied at the provider")
exchange(flow("bad"), name="token request failed")
exchange(flow("tokerr"), name="token answer with an error")
exchange(flow("nosub"), name="userinfo without sub")
exchange(flow("u-stranger"), name="unverified email for a new account")
exchange(flow("member"), name="the account never confirmed its email")
exchange(flow("s-test"), name="a string email_verified links to the existing account",
         capture={"password_token": "/password_token"})
http("POST", "/api/v1/auth/providers/exchange", header={"origin": ORIGIN, "content-type": "application/json"},
     text='{"handoff":"x"}', name="exchange body without code_verifier")
http("POST", "/api/v1/auth/providers/exchange", header=BROWSER,
     body={"handoff": "unknown", "code_verifier": VERIFIER}, name="unknown handoff")

# The password link.
http("POST", "/api/v1/auth/providers/link", header={"origin": ORIGIN, "content-type": "application/json"},
     text='{"password_token":"x"}', name="link body without password")
http("POST", "/api/v1/auth/providers/link", header=BROWSER, body={"password_token": "unknown", "password": "x"},
     name="unknown password token")
http("POST", "/api/v1/auth/providers/link", header=BROWSER,
     body={"password_token": "${password_token}", "password": "wrong password"}, name="link with a wrong password")
http("POST", "/api/v1/auth/providers/link", header=BROWSER,
     body={"password_token": "${password_token}", "password": "${password}"}, name="link with the password")
http("POST", "/api/v1/auth/providers/link", header=BROWSER,
     body={"password_token": "${password_token}", "password": "${password}"}, name="the password token is used up")
http("GET", "/api/v1/auth/connected-accounts", name="the linked identity")
http("POST", "/api/v1/auth/logout", header=BROWSER)
exchange(flow("test"), name="another subject with the linked email: identity conflict")
exchange(flow("s-test"), name="the linked identity signs in directly")

# Connect and confirm from the session of the account that has a password.
http("POST", START, header=BROWSER, body={**good, "intent": "connect"}, name="connect without the password")
http("POST", START, header=BROWSER, body={**good, "intent": "connect", "password": "wrong password"},
     name="connect with a wrong password")
exchange(flow("s-test", intent="confirm", return_to="/settings", callback_query="error=x&state=${state%d}" % (flows + 1)),
         name="confirm needs no password; cancelled at the provider")
exchange(flow("s-test", intent="confirm"), name="confirm with the connected identity")
exchange(flow("other", intent="confirm"), name="confirm with another identity")
exchange(flow("other", intent="connect", password="${password}"), name="connect while one is connected")
handoff = flow("other", intent="connect", password="${password}")
http("POST", "/api/v1/auth/logout", header=BROWSER)
http("POST", "/api/v1/auth/login", header=BROWSER, body={"email": "${email}", "password": "${password}"})
exchange(handoff, name="connect finished in another session")
http("DELETE", "/api/v1/auth/connected-accounts/oidc", header=BROWSER, name="disconnect the identity of an account with a password")
http("DELETE", "/api/v1/auth/connected-accounts/oidc", header=BROWSER, name="disconnect it again")
exchange(flow("newbie", intent="connect", password="${password}"), name="connect an identity of another account")
exchange(flow("other", intent="connect", password="${password}"), name="connect a new identity")
exchange(flow("other", intent="connect", password="${password}"), name="connect it again")
http("GET", "/api/v1/auth/connected-accounts", name="connected after connect")
http("POST", "/api/v1/auth/logout", header=BROWSER)
handoff = flow("other", intent="sign_in")
exchange(handoff, header={"content-type": "application/json"}, name="sign in without an Origin",
         capture={"token1": "/session_token"})

# Native: the app's redirect, and the token in the body without an Origin.
handoff = flow("other", redirect="orbit://auth/callback", return_to="/inbox")
exchange(handoff, header={}, name="native exchange gets a session token", capture={"token2": "/session_token"})
http("POST", START, header=BROWSER, body={**good, "redirect": "orbit://auth/callback?x=1"},
     name="a native redirect with a query is refused")

# Connect intent without a fresh sign-in, for an account without a password (newbie).
newbie = flow("newbie")
exchange(newbie, name="sign in as the provider-only account")
exchange(flow("other", intent="connect", callback_query="error=x&state=${state%d}" % (flows + 1)),
         name="connect: the fresh sign-in counts; cancelled at the provider")
http("GET", "/api/v1/auth/connected-accounts")

scenario = {"version": 1, "name": "d1b-providers",
            "description": "Hand-written: sign in with OpenID Connect against a fake provider (auth_routes/providers.rs): start, callback, exchange, link, connect, confirm, native and every rejection. Base: dev seed.",
            "origin": ORIGIN,
            "vars": {"email": "test@example.com", "password": "password"},
            "steps": steps}
out = sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__))
with open(os.path.join(out, "d1b-providers.json"), "w") as f:
    json.dump(scenario, f, indent=1)
    f.write("\n")
print(len(steps), "steps")
