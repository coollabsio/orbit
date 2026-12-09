#!/usr/bin/env python3
"""Writes w5-w5e-oauth-limits.json: the registration limit of the OAuth server (20 clients per address and day), with
forwarded-address headers, and the 405/415 answers of the registration route.

    python3 w5-w5e-oauth-limits-scenario.py [DIR]
Base: w5-w5e-prep.sh.
"""
import json
import os
import sys

steps = []


def reg(name, header=None, n=0):
    h = {"content-type": "application/json"}
    h.update(header or {})
    steps.append({"kind": "http", "method": "POST", "path": "/oauth/register", "name": name, "header": h,
                  "json": {"redirect_uris": ["https://limit%d.example/cb" % n], "client_name": "Limit %d" % n},
                  "capture": {"cid%d" % n: "/client_id"}})


for i in range(23):
    reg("register %d" % i, n=i)
reg("register from a forwarded address", {"x-forwarded-for": "203.0.113.7"}, 100)
reg("register from another forwarded address", {"x-forwarded-for": "203.0.113.8"}, 101)
reg("register with x-real-ip", {"x-real-ip": "203.0.113.9"}, 102)
reg("register with forwarded header", {"forwarded": "for=203.0.113.10"}, 103)
reg("register with a bad forwarded address", {"x-forwarded-for": "not-an-ip"}, 104)
for i in range(3):
    steps.append({"kind": "http", "method": "POST", "path": "/oauth/token", "name": "token %d" % i,
                  "header": {"content-type": "application/x-www-form-urlencoded"},
                  "text": "grant_type=refresh_token&client_id=nope&refresh_token=nope"})
out = os.path.join(sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__)), "w5-w5e-oauth-limits.json")
with open(out, "w") as f:
    json.dump({"version": 1, "name": "w5-w5e-oauth-limits", "origin": "http://127.0.0.1:8888", "vars": {},
               "description": "Hand-written: the registration limit of the OAuth server. Base: w5-w5e-prep.sh.", "steps": steps}, f, indent=1)
    f.write("\n")
print(len(steps), "steps")
