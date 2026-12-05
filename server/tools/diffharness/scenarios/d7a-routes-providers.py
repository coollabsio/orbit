#!/usr/bin/env python3
"""Writes d7a-routes-providers.json (D7a S4a): send routes of the instance and of a workspace with their host rules,
the instance default route, mail providers, a send route made from a provider, and the listener certificate's
routes on their paths that end before the CA, Cloudflare or DNS.

Base: /tmp/d7a/base.sqlite with --var owner (instance admin and workspace owner), member (plain member), ws.
Every SMTP host is an IP literal, so no host is resolved; the route test only checks (delivery is skipped)."""
import json
import os

OWNER = {"authorization": "Bearer ${owner}"}
MEMBER = {"authorization": "Bearer ${member}"}
WS = "/api/v1/workspaces/${ws}/mail"
ADMIN = "/api/v1/admin/mail"
steps = []


def step(name, method, path, header=None, body=None, capture=None):
    s = {"kind": "http", "name": name, "method": method, "path": path}
    if header:
        s["header"] = dict(header)
    if body is not None:
        s["json"] = body
    if capture:
        s["capture"] = capture
    steps.append(s)


def smtp(host, security, login=True):
    body = {"kind": "smtp", "name": "Relay " + host, "settings": {"host": host, "security": security}}
    if login:
        body["secrets"] = {"username": "relay-user", "password": "relay-password"}
    return body


# Instance send routes.
step("admin routes without session", "GET", ADMIN + "/send-routes")
step("admin routes as member", "GET", ADMIN + "/send-routes", MEMBER)
step("admin routes", "GET", ADMIN + "/send-routes", OWNER)
step("admin route bad kind", "POST", ADMIN + "/send-routes", OWNER, {"kind": "carrier-pigeon", "name": "X"})
step("admin route unknown field", "POST", ADMIN + "/send-routes", OWNER, {"kind": "smtp", "name": "X", "other": 1})
step("admin route as member", "POST", ADMIN + "/send-routes", MEMBER, smtp("203.0.113.9", "tls"))
step("admin route empty name", "POST", ADMIN + "/send-routes", OWNER, {**smtp("203.0.113.9", "tls"), "name": " "})
step("admin route without host", "POST", ADMIN + "/send-routes", OWNER, {"kind": "smtp", "name": "No host"})
step("admin route username without password", "POST", ADMIN + "/send-routes", OWNER,
     {**smtp("203.0.113.9", "tls"), "secrets": {"username": "u"}})
step("admin route secret of another kind", "POST", ADMIN + "/send-routes", OWNER,
     {**smtp("203.0.113.9", "tls"), "secrets": {"api_key": "k"}})
step("admin smtp tls", "POST", ADMIN + "/send-routes", OWNER, smtp("203.0.113.9", "tls"),
     {"admin_smtp": "/id"})
step("admin plain smtp to a private host", "POST", ADMIN + "/send-routes", OWNER,
     smtp("10.0.0.5", "none", login=False), {"admin_plain": "/id"})
step("admin plain smtp to a public host", "POST", ADMIN + "/send-routes", OWNER, smtp("203.0.113.9", "none"))
step("admin plain smtp to link local", "POST", ADMIN + "/send-routes", OWNER, smtp("169.254.169.254", "none"))
step("admin postshiba plain", "POST", ADMIN + "/send-routes", OWNER,
     {"kind": "postshiba", "name": "PS", "settings": {"host": "10.0.0.5", "security": "none"},
      "secrets": {"smtp_username": "u", "smtp_password": "p", "webhook_secret": "w"}})
step("admin direct without host name", "POST", ADMIN + "/send-routes", OWNER, {"kind": "direct", "name": "Direct"})
step("admin resend", "POST", ADMIN + "/send-routes", OWNER,
     {"kind": "resend", "name": "Resend", "secrets": {"api_key": "re_key", "webhook_secret": "whsec_1"}},
     {"admin_resend": "/id"})
step("admin resend without api key", "POST", ADMIN + "/send-routes", OWNER,
     {"kind": "resend", "name": "Resend", "secrets": {"webhook_secret": "w"}})
step("admin mailgun eu with base url", "POST", ADMIN + "/send-routes", OWNER,
     {"kind": "mailgun", "name": "Mailgun", "secrets": {"api_key": "k", "webhook_signing_key": "s"},
      "settings": {"region": "eu", "base_url": "https://203.0.113.10/v3/"}})
step("admin mailgun bad base url", "POST", ADMIN + "/send-routes", OWNER,
     {"kind": "mailgun", "name": "Mailgun", "secrets": {"api_key": "k", "webhook_signing_key": "s"},
      "settings": {"base_url": "ftp://x"}})
step("admin ses bad region", "POST", ADMIN + "/send-routes", OWNER,
     {"kind": "ses", "name": "SES", "secrets": {"access_key_id": "a", "secret_access_key": "b"},
      "settings": {"region": "x@169.254.169.254/?"}})
step("admin ses", "POST", ADMIN + "/send-routes", OWNER,
     {"kind": "ses", "name": "SES", "secrets": {"access_key_id": "a", "secret_access_key": "b"},
      "settings": {"region": "EU-west-1", "topic_arn": "arn:aws-us-gov:sns:us-gov-west-1:1:t"}})
step("admin cloudflare bad account", "POST", ADMIN + "/send-routes", OWNER,
     {"kind": "cloudflare", "name": "CF", "secrets": {"api_token": "t", "event_secret": "e"},
      "settings": {"account_id": "../../x"}})
step("admin cloudflare", "POST", ADMIN + "/send-routes", OWNER,
     {"kind": "cloudflare", "name": "CF", "secrets": {"api_token": "t", "event_secret": "e"},
      "settings": {"account_id": "0A" * 16}})
step("admin routes after create", "GET", ADMIN + "/send-routes", OWNER)

step("admin patch bad id", "PATCH", ADMIN + "/send-routes/nope", OWNER, {"name": "X"})
step("admin patch unknown id", "PATCH", ADMIN + "/send-routes/01a23dc1-0000-7000-8000-000000000000", OWNER,
     {"name": "X"})
step("admin patch as member", "PATCH", ADMIN + "/send-routes/${admin_smtp}", MEMBER, {"name": "X"})
step("admin patch name and port", "PATCH", ADMIN + "/send-routes/${admin_smtp}", OWNER,
     {"name": " Renamed relay ", "settings": {"host": "203.0.113.9", "port": 2525, "security": "starttls"}})
step("admin patch one secret", "PATCH", ADMIN + "/send-routes/${admin_resend}", OWNER,
     {"secrets": {"webhook_secret": "whsec_2"}})
step("admin patch wrong secret name", "PATCH", ADMIN + "/send-routes/${admin_resend}", OWNER,
     {"secrets": {"username": "u"}})
step("admin patch clear login", "PATCH", ADMIN + "/send-routes/${admin_smtp}", OWNER, {"clear_login": True})
step("admin patch clear resend login", "PATCH", ADMIN + "/send-routes/${admin_resend}", OWNER,
     {"clear_login": True})
step("admin patch plain to public", "PATCH", ADMIN + "/send-routes/${admin_plain}", OWNER,
     {"settings": {"host": "203.0.113.9", "security": "none"}})

step("admin test bad address", "POST", ADMIN + "/send-routes/${admin_smtp}/test", OWNER, {"to": "not an address"})
step("admin test as member", "POST", ADMIN + "/send-routes/${admin_smtp}/test", MEMBER, {"to": "me@example.net"})
step("admin test smtp", "POST", ADMIN + "/send-routes/${admin_smtp}/test", OWNER, {"to": " me@example.net "})
step("admin test plain", "POST", ADMIN + "/send-routes/${admin_plain}/test", OWNER, {"to": "me@example.net"})

# The instance default.
step("send default as member", "PUT", ADMIN + "/send-default", MEMBER, {"route_id": None})
step("send default bad id", "PUT", ADMIN + "/send-default", OWNER, {"route_id": "nope"})
step("send default unknown route", "PUT", ADMIN + "/send-default", OWNER,
     {"route_id": "01a23dc1-0000-7000-8000-000000000000"})
step("send default", "PUT", ADMIN + "/send-default", OWNER, {"route_id": "${admin_smtp}"})
step("delete default route", "DELETE", ADMIN + "/send-routes/${admin_smtp}", OWNER)
step("delete as member", "DELETE", ADMIN + "/send-routes/${admin_plain}", MEMBER)
step("delete plain route", "DELETE", ADMIN + "/send-routes/${admin_plain}", OWNER)
step("delete again", "DELETE", ADMIN + "/send-routes/${admin_plain}", OWNER)

# Workspace send routes.
step("ws routes without session", "GET", WS + "/send-routes")
step("ws routes as member", "GET", WS + "/send-routes", MEMBER)
step("ws routes", "GET", WS + "/send-routes", OWNER)
step("ws routes bad workspace", "GET", "/api/v1/workspaces/nope/mail/send-routes", OWNER)
step("ws route as member", "POST", WS + "/send-routes", MEMBER, smtp("203.0.113.9", "starttls"))
step("ws plain smtp", "POST", WS + "/send-routes", OWNER, smtp("10.0.0.5", "none"))
for host in ["10.0.0.5", "127.0.0.1", "169.254.169.254", "::1", "[::1]", "fd00::1", "::ffff:10.0.0.5", "0.0.0.0"]:
    step("ws route to " + host, "POST", WS + "/send-routes", OWNER, smtp(host, "starttls"))
step("ws route bad host", "POST", WS + "/send-routes", OWNER, smtp("not a host", "starttls"))
step("ws mailgun base url", "POST", WS + "/send-routes", OWNER,
     {"kind": "mailgun", "name": "MG", "secrets": {"api_key": "k", "webhook_signing_key": "s"},
      "settings": {"base_url": "https://203.0.113.10"}})
step("ws direct", "POST", WS + "/send-routes", OWNER, {"kind": "direct", "name": "Direct"})
step("ws smtp", "POST", WS + "/send-routes", OWNER, smtp("203.0.113.9", "starttls"), {"ws_smtp": "/id"})
step("ws routes after create", "GET", WS + "/send-routes", OWNER)
step("ws patch as member", "PATCH", WS + "/send-routes/${ws_smtp}", MEMBER, {"name": "X"})
step("ws patch to a private host", "PATCH", WS + "/send-routes/${ws_smtp}", OWNER,
     {"settings": {"host": "10.0.0.5"}})
step("ws patch an instance route", "PATCH", WS + "/send-routes/${admin_resend}", OWNER, {"name": "X"})
step("ws patch name", "PATCH", WS + "/send-routes/${ws_smtp}", OWNER, {"name": "Own relay"})
step("ws test", "POST", WS + "/send-routes/${ws_smtp}/test", OWNER, {"to": "me@example.net"})
step("ws test as member", "POST", WS + "/send-routes/${ws_smtp}/test", MEMBER, {"to": "me@example.net"})
step("ws default an own route", "PUT", ADMIN + "/send-default", OWNER, {"route_id": "${ws_smtp}"})
step("ws delete as member", "DELETE", WS + "/send-routes/${ws_smtp}", MEMBER)
step("ws delete instance route", "DELETE", WS + "/send-routes/${admin_resend}", OWNER)
step("ws delete", "DELETE", WS + "/send-routes/${ws_smtp}", OWNER)

# Providers.
step("admin providers without session", "GET", ADMIN + "/providers")
step("admin providers as member", "GET", ADMIN + "/providers", MEMBER)
step("admin providers", "GET", ADMIN + "/providers", OWNER)
step("admin provider bad kind", "POST", ADMIN + "/providers", OWNER, {"kind": "ftp", "name": "X"})
step("admin provider empty name", "POST", ADMIN + "/providers", OWNER, {"kind": "resend", "name": ""})
step("admin provider resend", "POST", ADMIN + "/providers", OWNER,
     {"kind": "resend", "name": "Resend in", "secrets": {"api_key": "re_in", "webhook_secret": "wh_in"}},
     {"admin_provider": "/id"})
step("admin provider secrets of another kind", "POST", ADMIN + "/providers", OWNER,
     {"kind": "resend", "name": "X", "secrets": {"signing_key": "s"}})
step("admin provider ses", "POST", ADMIN + "/providers", OWNER,
     {"kind": "ses", "name": "SES in", "secrets": {"access_key_id": "a", "secret_access_key": "b"},
      "settings": {"region": "us-east-1", "bucket": "mail-in", "prefix": "in/", "topic_arn": "arn:aws:sns:us-east-1:1:t"}},
     {"admin_ses": "/id"})
step("admin provider ses gov topic", "POST", ADMIN + "/providers", OWNER,
     {"kind": "ses", "name": "SES gov", "secrets": {"access_key_id": "a", "secret_access_key": "b"},
      "settings": {"region": "us-gov-west-1", "bucket": "b", "topic_arn": "arn:aws-us-gov:sns:us-gov-west-1:1:t"}})
step("admin provider cloudflare", "POST", ADMIN + "/providers", OWNER, {"kind": "cloudflare", "name": "CF in"},
     {"cf_provider": "/id", "cf_secret": "/generated_secrets/signing_secret"})
step("admin providers after create", "GET", ADMIN + "/providers", OWNER)
step("admin provider patch", "PATCH", ADMIN + "/providers/${admin_provider}", OWNER,
     {"name": " Resend renamed ", "settings": {"mx_hosts": ["MX.Example.test", "mx.example.test"]}})
step("admin provider patch as member", "PATCH", ADMIN + "/providers/${admin_provider}", MEMBER, {"name": "X"})
step("admin provider patch bad id", "PATCH", ADMIN + "/providers/nope", OWNER, {"name": "X"})

# A send route from a provider.
step("provider route as member", "POST", ADMIN + "/providers/${admin_provider}/send-route", MEMBER, {})
step("provider route unknown", "POST", ADMIN + "/providers/01a23dc1-0000-7000-8000-000000000000/send-route",
     OWNER, {})
step("provider route", "POST", ADMIN + "/providers/${admin_provider}/send-route", OWNER,
     {"secrets": {"webhook_secret": "wh_events"}}, {"provider_route": "/id"})
step("provider route ses", "POST", ADMIN + "/providers/${admin_ses}/send-route", OWNER, {"name": "SES out"})
step("ws provider route of an instance provider", "POST", WS + "/providers/${admin_provider}/send-route", OWNER, {})
step("delete provider with a send route", "DELETE", ADMIN + "/providers/${admin_provider}", OWNER)

# Workspace providers.
step("ws providers without session", "GET", WS + "/providers")
step("ws providers as member", "GET", WS + "/providers", MEMBER)
step("ws provider", "POST", WS + "/providers", OWNER,
     {"kind": "mailgun", "name": "Own Mailgun", "secrets": {"signing_key": "s"},
      "settings": {"region": "eu"}}, {"ws_provider": "/id"})
step("ws providers", "GET", WS + "/providers", OWNER)
step("ws provider patch an instance provider", "PATCH", WS + "/providers/${admin_provider}", OWNER, {"name": "X"})
step("ws provider route without api key", "POST", WS + "/providers/${ws_provider}/send-route", OWNER, {})
step("ws provider route", "POST", WS + "/providers/${ws_provider}/send-route", OWNER,
     {"name": "Own out", "secrets": {"api_key": "k"}},
     {"ws_provider_route": "/id"})
step("ws provider delete with a send route", "DELETE", WS + "/providers/${ws_provider}", OWNER)
step("ws provider route delete", "DELETE", WS + "/send-routes/${ws_provider_route}", OWNER)
step("ws provider delete as member", "DELETE", WS + "/providers/${ws_provider}", MEMBER)
step("ws provider delete", "DELETE", WS + "/providers/${ws_provider}", OWNER)

# The listener certificate (no host name in the base: start ends before the CA).
step("certificate without session", "GET", ADMIN + "/certificate")
step("certificate as member", "GET", ADMIN + "/certificate", MEMBER)
step("certificate", "GET", ADMIN + "/certificate", OWNER)
step("certificate start bad method", "POST", ADMIN + "/certificate", OWNER, {"method": "tls-alpn"})
step("certificate start as member", "POST", ADMIN + "/certificate", MEMBER, {"method": "http"})
step("certificate start without host name", "POST", ADMIN + "/certificate", OWNER, {"method": "http"})
step("certificate verify without order", "POST", ADMIN + "/certificate/verify", OWNER)
step("certificate cancel", "DELETE", ADMIN + "/certificate/order", OWNER)
step("dns provider bad body", "PUT", ADMIN + "/certificate/dns-provider", OWNER, {"provider": "route53"})
step("dns provider as member", "PUT", ADMIN + "/certificate/dns-provider", MEMBER,
     {"provider": "cloudflare", "zone_id": "z", "api_token": "t"})
step("dns provider without host name", "PUT", ADMIN + "/certificate/dns-provider", OWNER,
     {"provider": "cloudflare", "zone_id": "0" * 32, "api_token": "t"})
step("dns provider clear", "DELETE", ADMIN + "/certificate/dns-provider", OWNER)
step("hostname as member", "PUT", ADMIN + "/hostname", MEMBER, {"hostname": "mx.example.test"})
step("hostname invalid", "PUT", ADMIN + "/hostname", OWNER, {"hostname": "not a host!"})
step("hostname", "PUT", ADMIN + "/hostname", OWNER, {"hostname": " MX.Example.test "})
step("dns provider bad zone", "PUT", ADMIN + "/certificate/dns-provider", OWNER,
     {"provider": "cloudflare", "zone_id": "../x", "api_token": "t"})
step("dns provider bad token", "PUT", ADMIN + "/certificate/dns-provider", OWNER,
     {"provider": "cloudflare", "zone_id": "0" * 32, "api_token": " "})
step("admin direct with host name", "POST", ADMIN + "/send-routes", OWNER, {"kind": "direct", "name": "Direct"},
     {"direct": "/id"})
step("admin test direct", "POST", ADMIN + "/send-routes/${direct}/test", OWNER, {"to": "me@example.net"})
step("certificate verify without order, with host name", "POST", ADMIN + "/certificate/verify", OWNER)
step("certificate cancel with host name", "DELETE", ADMIN + "/certificate/order", OWNER)
step("certificate with host name", "GET", ADMIN + "/certificate", OWNER)
step("hostname cleared", "PUT", ADMIN + "/hostname", OWNER, {"hostname": None})
step("admin test direct without host name", "POST", ADMIN + "/send-routes/${direct}/test", OWNER,
     {"to": "me@example.net"})
step("acme challenge unknown token", "GET", "/.well-known/acme-challenge/token-a")
step("admin routes at the end", "GET", ADMIN + "/send-routes", OWNER)

doc = (__doc__ or "").strip().replace("\n", " ")
scenario = {"version": 1, "name": "d7a-routes-providers", "description": doc, "origin": "http://127.0.0.1:8888",
            "vars": {}, "steps": steps}
out = os.path.join(os.path.dirname(os.path.abspath(__file__)), "d7a-routes-providers.json")
with open(out, "w") as f:
    json.dump(scenario, f, indent=1)
    f.write("\n")
print(out, len(steps), "steps")
