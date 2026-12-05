#!/usr/bin/env python3
"""Writes d7a-admin-limits.json (D7a S4b): the Admin mail page, send tiers and policies, resume, the workspace
send policy, suppressions, failed receipts, recipient retry and the provider webhooks' error paths.

Base: /tmp/d7a/base.sqlite with --var owner (instance admin and workspace owner), member (plain member), ws.
No test address is made on success (its local part is random), no PTR lookup runs (no mail host name in the base),
and the webhooks are only called on paths that end before a provider or a signature check."""
import json
import os

OWNER = {"authorization": "Bearer ${owner}"}
MEMBER = {"authorization": "Bearer ${member}"}
steps = []


def step(name, method, path, header=None, body=None, raw=None, content_type=None):
    s = {"kind": "http", "name": name, "method": method, "path": path}
    h = dict(header or {})
    if content_type:
        h["content-type"] = content_type
    if h:
        s["header"] = h
    if body is not None:
        s["json"] = body
    if raw is not None:
        s["text"] = raw
    steps.append(s)


limits = {"per_user_hour": 2, "per_user_day": 5, "per_ws_hour": 10, "per_ws_day": 50, "max_recipients": 3}
new = {"per_user_hour": 30, "per_user_day": 100, "per_ws_hour": 60, "per_ws_day": 200, "max_recipients": 50}
standard = {"per_user_hour": 500, "per_user_day": 2000, "per_ws_hour": 2000, "per_ws_day": 10000,
            "max_recipients": 100}

# Admin mail page and switches.
step("admin mail without session", "GET", "/api/v1/admin/mail")
step("admin mail as member", "GET", "/api/v1/admin/mail", MEMBER)
step("admin mail", "GET", "/api/v1/admin/mail", OWNER)
step("admin mail put bad body", "PUT", "/api/v1/admin/mail", OWNER, {"mail_enabled": "yes"})
step("admin mail put unknown field", "PUT", "/api/v1/admin/mail", OWNER, {"other": True})
step("admin mail put as member", "PUT", "/api/v1/admin/mail", MEMBER, {"mail_enabled": True})
step("admin mail put nothing", "PUT", "/api/v1/admin/mail", OWNER, {})
step("admin mail providers off", "PUT", "/api/v1/admin/mail", OWNER, {"workspace_providers_enabled": False})
step("admin mail both on", "PUT", "/api/v1/admin/mail", OWNER,
     {"mail_enabled": True, "workspace_providers_enabled": True})
step("admin mail null switch", "PUT", "/api/v1/admin/mail", OWNER, {"mail_enabled": None})

# Test addresses (error paths only: a new address is random).
step("test address without session", "POST", "/api/v1/admin/mail/test-address", body={"domain_id": "${domain}"})
step("test address as member", "POST", "/api/v1/admin/mail/test-address", MEMBER, {"domain_id": "${domain}"})
step("test address bad domain id", "POST", "/api/v1/admin/mail/test-address", OWNER, {"domain_id": "nope"})
step("test address unknown domain", "POST", "/api/v1/admin/mail/test-address", OWNER, {"domain_id": "${unknown}"})
step("test address missing field", "POST", "/api/v1/admin/mail/test-address", OWNER, {})
step("test result unknown", "GET", "/api/v1/admin/mail/test-address/${unknown}", OWNER)
step("test result bad id", "GET", "/api/v1/admin/mail/test-address/nope", OWNER)
step("test result as member", "GET", "/api/v1/admin/mail/test-address/${unknown}", MEMBER)

# Send tiers.
step("tiers without session", "GET", "/api/v1/admin/mail/send-tiers")
step("tiers as member", "GET", "/api/v1/admin/mail/send-tiers", MEMBER)
step("tiers", "GET", "/api/v1/admin/mail/send-tiers", OWNER)
step("tiers put zero", "PUT", "/api/v1/admin/mail/send-tiers", OWNER, {"new": dict(new, per_user_hour=0),
                                                                       "standard": standard})
step("tiers put missing number", "PUT", "/api/v1/admin/mail/send-tiers", OWNER,
     {"new": {k: v for k, v in new.items() if k != "max_recipients"}, "standard": standard})
step("tiers put unknown number", "PUT", "/api/v1/admin/mail/send-tiers", OWNER,
     {"new": dict(new, extra=1), "standard": standard})
step("tiers put missing tier", "PUT", "/api/v1/admin/mail/send-tiers", OWNER, {"new": new})
step("tiers put as member", "PUT", "/api/v1/admin/mail/send-tiers", MEMBER, {"new": new, "standard": standard})
step("tiers put", "PUT", "/api/v1/admin/mail/send-tiers", OWNER, {"new": dict(new, per_user_hour=40),
                                                                  "standard": standard})
step("tiers after put", "GET", "/api/v1/admin/mail/send-tiers", OWNER)

# Send policies.
step("policies without session", "GET", "/api/v1/admin/mail/send-policies")
step("policies as member", "GET", "/api/v1/admin/mail/send-policies", MEMBER)
step("policies", "GET", "/api/v1/admin/mail/send-policies", OWNER)
step("policy", "GET", "/api/v1/admin/mail/send-policies/${ws}", OWNER)
step("policy unknown workspace", "GET", "/api/v1/admin/mail/send-policies/${unknown}", OWNER)
step("policy bad id", "GET", "/api/v1/admin/mail/send-policies/nope", OWNER)
step("policy as member", "GET", "/api/v1/admin/mail/send-policies/${ws}", MEMBER)
step("policy put bad tier", "PUT", "/api/v1/admin/mail/send-policies/${ws}", OWNER, {"tier": "huge"})
step("policy put missing tier", "PUT", "/api/v1/admin/mail/send-policies/${ws}", OWNER, {})
step("policy put custom without limits", "PUT", "/api/v1/admin/mail/send-policies/${ws}", OWNER, {"tier": "custom"})
step("policy put custom with a zero", "PUT", "/api/v1/admin/mail/send-policies/${ws}", OWNER,
     {"tier": "custom", "custom_limits": dict(limits, per_ws_day=0)})
step("policy put custom missing number", "PUT", "/api/v1/admin/mail/send-policies/${ws}", OWNER,
     {"tier": "custom", "custom_limits": {"per_user_hour": 1}})
step("policy put as member", "PUT", "/api/v1/admin/mail/send-policies/${ws}", MEMBER, {"tier": "standard"})
step("policy put unknown workspace", "PUT", "/api/v1/admin/mail/send-policies/${unknown}", OWNER, {"tier": "new"})
step("policy put bad body before auth", "PUT", "/api/v1/admin/mail/send-policies/${ws}", body={"tier": 1})
step("policy put custom", "PUT", "/api/v1/admin/mail/send-policies/${ws}", OWNER,
     {"tier": "custom", "custom_limits": limits})
step("policy put standard drops limits", "PUT", "/api/v1/admin/mail/send-policies/${ws}", OWNER,
     {"tier": "standard", "custom_limits": limits})
step("resume as member", "POST", "/api/v1/admin/mail/send-policies/${ws}/resume", MEMBER)
step("resume unknown workspace", "POST", "/api/v1/admin/mail/send-policies/${unknown}/resume", OWNER)
step("resume bad id", "POST", "/api/v1/admin/mail/send-policies/nope/resume", OWNER)
step("resume", "POST", "/api/v1/admin/mail/send-policies/${ws}/resume", OWNER)
step("workspace policy without session", "GET", "/api/v1/workspaces/${ws}/mail/send-policy")
step("workspace policy", "GET", "/api/v1/workspaces/${ws}/mail/send-policy", OWNER)
step("workspace policy as member", "GET", "/api/v1/workspaces/${ws}/mail/send-policy", MEMBER)
step("workspace policy unknown workspace", "GET", "/api/v1/workspaces/${unknown}/mail/send-policy", OWNER)
step("policies after changes", "GET", "/api/v1/admin/mail/send-policies", OWNER)

# Suppressions.
base = "/api/v1/workspaces/${ws}/mail/suppressions"
step("suppressions without session", "GET", base)
step("suppressions as member", "GET", base, MEMBER)
step("suppressions empty", "GET", base, OWNER)
step("suppression add bad body", "POST", base, OWNER, {"address": 5})
step("suppression add unknown field", "POST", base, OWNER, {"address": "a@b.test", "note": "x"})
step("suppression add invalid address", "POST", base, OWNER, {"address": "not an address"})
step("suppression add as member", "POST", base, MEMBER, {"address": "a@b.test"})
step("suppression add", "POST", base, OWNER, {"address": " Someone@Example.COM ", "detail": "  asked us  "})
step("suppression add again", "POST", base, OWNER, {"address": "someone@example.com"})
step("suppression add second", "POST", base, OWNER, {"address": "other_1@example.com", "detail": "   "})
step("suppressions list", "GET", base, OWNER)
step("suppressions query", "GET", base + "?q=OTHER", OWNER)
step("suppressions query literal underscore", "GET", base + "?q=r_1", OWNER)
step("suppressions bad cursor", "GET", base + "?cursor=nope", OWNER)
step("suppressions cursor past end", "GET", base + "?cursor=0:a", OWNER)
step("suppressions unknown parameter", "GET", base + "?page=2", OWNER)
step("suppressions unknown workspace", "GET", "/api/v1/workspaces/${unknown}/mail/suppressions", OWNER)
step("suppression delete as member", "DELETE", base + "/someone@example.com", MEMBER)
step("suppression delete any case", "DELETE", base + "/SOMEONE@example.com", OWNER)
step("suppression delete again", "DELETE", base + "/someone@example.com", OWNER)
step("suppression delete without session", "DELETE", base + "/other_1@example.com")
step("suppressions after delete", "GET", base, OWNER)

# Failed receipts and recipient retry.
receipts = "/api/v1/workspaces/${ws}/mail/receipts"
step("receipts without session", "GET", receipts)
step("receipts as member", "GET", receipts, MEMBER)
step("receipts", "GET", receipts, OWNER)
step("receipt retry unknown", "POST", receipts + "/${unknown}/retry", OWNER)
step("receipt retry bad id", "POST", receipts + "/nope/retry", OWNER)
step("receipt retry as member", "POST", receipts + "/${unknown}/retry", MEMBER)
retry = "/api/v1/workspaces/${ws}/mail/outbound/${unknown}/recipients/${unknown}/retry"
step("recipient retry without session", "POST", retry)
step("recipient retry unknown", "POST", retry, OWNER)
step("recipient retry as member", "POST", retry, MEMBER)
step("recipient retry bad outbound id", "POST",
     "/api/v1/workspaces/${ws}/mail/outbound/nope/recipients/${unknown}/retry", OWNER)
step("recipient retry bad recipient id", "POST",
     "/api/v1/workspaces/${ws}/mail/outbound/${unknown}/recipients/nope/retry", OWNER)

# Provider webhooks: the paths before a provider is reached.
event = '{"event-data":{}}'
step("events unknown kind", "POST", "/api/v1/mail/events/bogus/${route}", raw=event,
     content_type="application/json")
step("events kind without events", "POST", "/api/v1/mail/events/smtp/${route}", raw=event,
     content_type="application/json")
step("events bad route id", "POST", "/api/v1/mail/events/mailgun/nope", raw=event, content_type="application/json")
step("events unknown route", "POST", "/api/v1/mail/events/mailgun/${unknown}", raw=event,
     content_type="application/json")
step("events route of another kind", "POST", "/api/v1/mail/events/mailgun/${route}", raw=event,
     content_type="application/json")
step("events with a session", "POST", "/api/v1/mail/events/resend/${route}", OWNER, raw=event,
     content_type="application/json")
step("inbound unknown kind", "POST", "/api/v1/mail/inbound/bogus/${unknown}", raw="{}",
     content_type="application/json")
step("inbound bad provider id", "POST", "/api/v1/mail/inbound/cloudflare/nope", raw="{}",
     content_type="application/json")
step("inbound unknown provider", "POST", "/api/v1/mail/inbound/postmark/${unknown}", raw="{}",
     content_type="application/json")
step("inbound mime unknown provider", "POST", "/api/v1/mail/inbound/mailgun/${unknown}/mime", raw="a=b",
     content_type="application/x-www-form-urlencoded")

scenario = {
    "version": 1,
    "name": "d7a-admin-limits",
    "description": __doc__.strip().replace("\n", " "),
    "origin": "http://127.0.0.1:8888",
    "vars": {
        "domain": "01a23dc1-aaef-726b-b2b8-220e82f36293",
        "route": "01a23dc1-aaf5-7477-a1a9-695937a6611f",
        "unknown": "01a23dc1-0000-7000-8000-000000000000",
    },
    "steps": steps,
}
out = os.path.join(os.path.dirname(os.path.abspath(__file__)), "d7a-admin-limits.json")
with open(out, "w") as f:
    json.dump(scenario, f, indent=1)
    f.write("\n")
print(f"{out}: {len(steps)} steps")
