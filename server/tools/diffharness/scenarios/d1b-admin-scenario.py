#!/usr/bin/env python3
"""Writes d1b-admin.json: the instance admin routes (settings, users, alerts, update, backups) with their errors.

Base and replay: see d1b-admin-prep.sh.  Usage: d1b-admin-scenario.py [DIR]
"""
import json
import os
import sys

steps = []
BAD_ID = "not-an-id"
UNKNOWN_ID = "01a23dc1-0000-7000-8000-00000000dead"


def http(name, method, path, token=None, body=None, text=None, header=None, capture=None):
    step = {"kind": "http", "name": name, "method": method, "path": path}
    headers = dict(header or {})
    if token:
        headers["authorization"] = "Bearer ${tok_%s}" % token
    if headers:
        step["header"] = headers
    if body is not None:
        step["json"] = body
    if text is not None:
        step["text"] = text
        headers.setdefault("content-type", "application/json")
        step["header"] = headers
    if capture:
        step["capture"] = capture
    steps.append(step)


def guarded(name, method, path, body=None):
    """No session (401) and a member who is no admin (403)."""
    http(f"{name}: no session", method, path, body=body)
    http(f"{name}: no admin", method, path, "mem", body=body)


A = "/api/v1/admin"

# ---- settings ----
guarded("settings", "GET", f"{A}/settings")
http("settings by an admin", "GET", f"{A}/settings", "adm")
http("settings by root", "GET", f"{A}/settings", "root")

R = f"{A}/settings/registration"
http("registration: bad body before the session", "PUT", R, body={"open": "yes"})
http("registration: unknown field", "PUT", R, "root", body={"open": True, "x": 1})
http("registration: not JSON", "PUT", R, "root", text="open")
guarded("registration", "PUT", R, {"open": False})
http("registration closed", "PUT", R, "root", body={"open": False})
http("registration open (mail server saved)", "PUT", R, "root", body={"open": True})

O = f"{A}/settings/oidc-provision"
http("oidc provision without a provider", "PUT", O, "root", body={"on": True})
http("oidc provision off", "PUT", O, "root", body={"on": False})
guarded("oidc provision", "PUT", O, {"on": False})
http("oidc provision: missing field", "PUT", O, "root", body={})

C = f"{A}/settings/custom-pages"
http("custom pages: unknown mode", "PUT", C, "root", body={"mode": "some"})
http("custom pages: http origin", "PUT", C, "root", body={"mode": "listed", "origins": ["http://grafana.example.com"]})
http("custom pages: a path", "PUT", C, "root", body={"mode": "listed", "origins": ["https://a.example.com/x"]})
http("custom pages: Orbit's own origin", "PUT", C, "root", body={"mode": "listed", "origins": ["${origin}"]})
http("custom pages: quote in entry", "PUT", C, "root", body={"mode": "listed", "origins": ['https://a"b.example.com']})
http("custom pages listed", "PUT", C, "root",
     body={"mode": "listed", "origins": [" https://Grafana.example.com/ ", "https://grafana.example.com:443", "",
                                         "https://b.example.com:8443"]})
http("custom pages off keeps origins", "PUT", C, "root", body={"mode": "off"})
guarded("custom pages", "PUT", C, {"mode": "any"})
http("custom pages any", "PUT", C, "root", body={"mode": "any", "origins": []})

# ---- mail server ----
S = f"{A}/settings/smtp"
smtp = {"host": "127.0.0.1", "port": 11025, "security": "none", "username": None, "from_address": "orbit@orbit.test",
        "from_name": None}
http("smtp: empty host", "PUT", S, "root", body={**smtp, "host": "  "})
http("smtp: host with a space", "PUT", S, "root", body={**smtp, "host": "mail example"})
http("smtp: port 0", "PUT", S, "root", body={**smtp, "port": 0})
http("smtp: port over 65535", "PUT", S, "root", body={**smtp, "port": 70000})
http("smtp: unknown security", "PUT", S, "root", body={**smtp, "security": "ssl"})
http("smtp: bad from address", "PUT", S, "root", body={**smtp, "from_address": "Orbit <orbit@orbit.test>"})
http("smtp: long from name", "PUT", S, "root", body={**smtp, "from_name": "é" * 121})
http("smtp: missing host", "PUT", S, "root", body={k: v for k, v in smtp.items() if k != "host"})
guarded("smtp save", "PUT", S, smtp)
http("smtp saved, password kept", "PUT", S, "root",
     body={**smtp, "username": "  ", "from_name": "  Orbit Dev  ", "from_address": " orbit@orbit.test "})
http("test email", "POST", f"{S}/test", "root")
guarded("test email", "POST", f"{S}/test")
http("smtp with a password", "PUT", S, "root", body={**smtp, "username": "user", "password": "secret"})
http("settings show password_set", "GET", f"{A}/settings", "root")
http("smtp password cleared", "PUT", S, "root", body={**smtp, "password": ""})
guarded("smtp remove", "DELETE", S)
http("smtp removed (registration closes)", "DELETE", S, "root")
http("test email without a mail server", "POST", f"{S}/test", "root")
http("registration open without a mail server", "PUT", R, "root", body={"open": True})
http("smtp removed again", "DELETE", S, "root")
http("smtp restored", "PUT", S, "root", body=smtp)

# ---- S3 ----
B = f"{A}/settings/s3"
s3 = {"endpoint": "http://127.0.0.1:1", "region": None, "bucket": "orbit-files", "prefix": "orbit",
      "access_key_id": "key", "secret_access_key": "secret"}
http("s3: endpoint without scheme", "PUT", B, "root", body={**s3, "endpoint": "s3.example.com"})
http("s3: short bucket", "PUT", B, "root", body={**s3, "bucket": "ab"})
http("s3: long region", "PUT", B, "root", body={**s3, "region": "r" * 65})
http("s3: bad prefix", "PUT", B, "root", body={**s3, "prefix": "a/../b"})
http("s3: no access key", "PUT", B, "root", body={**s3, "access_key_id": " "})
http("s3: no secret and none saved", "PUT", B, "root", body={**s3, "secret_access_key": ""})
http("s3: unknown field", "PUT", B, "root", body={**s3, "acl": "private"})
http("s3: missing bucket", "PUT", B, "root", body={k: v for k, v in s3.items() if k != "bucket"})
guarded("s3 save", "PUT", B, s3)
http("s3: bucket unreachable", "PUT", B, "root", body={**s3, "path_style": True})
guarded("s3 remove", "DELETE", B)
http("s3 removed when none saved", "DELETE", B, "root")

# ---- sign-in providers ----
P = f"{A}/settings/sign-in-providers"
http("provider: no session (fixed instance)", "PUT", f"{P}/google", body={"client_id": "x"})
http("provider: no admin (fixed instance)", "PUT", f"{P}/google", "mem", body={"client_id": "x"})
http("provider: bad body", "PUT", f"{P}/google", "root", body={"client_id": 1})
http("provider: unknown provider", "PUT", f"{P}/gitlab", "root", body={"client_id": "x"})
http("provider: empty client id", "PUT", f"{P}/google", "root", body={"client_id": "  ", "client_secret": "s"})
http("provider: issuer for google", "PUT", f"{P}/google", "root",
     body={"client_id": "g", "client_secret": "s", "issuer": "https://id.example.com"})
http("provider: first save without a secret", "PUT", f"{P}/google", "root", body={"client_id": "g"})
http("provider: long secret", "PUT", f"{P}/github", "root", body={"client_id": "g", "client_secret": "s" * 513})
http("provider google saved", "PUT", f"{P}/google", "root", body={"client_id": " google-client ", "client_secret": "s1"})
http("provider google secret kept", "PUT", f"{P}/google", "root", body={"client_id": "google-client-2", "client_secret": " "})
http("provider: oidc without issuer", "PUT", f"{P}/oidc", "root", body={"client_id": "o", "client_secret": "s"})
http("provider: oidc issuer with query", "PUT", f"{P}/oidc", "root",
     body={"client_id": "o", "client_secret": "s", "issuer": "https://id.example.com?x=1"})
http("provider: oidc long name", "PUT", f"{P}/oidc", "root",
     body={"client_id": "o", "client_secret": "s", "issuer": "https://id.example.com", "display_name": "n" * 51})
http("provider oidc saved", "PUT", f"{P}/oidc", "root",
     body={"client_id": "o", "client_secret": "s", "issuer": " https://ID.Example.com/realms/orbit/ ", "display_name": " "})
http("oidc provision on", "PUT", O, "root", body={"on": True})
http("provider oidc renamed", "PUT", f"{P}/oidc", "root",
     body={"client_id": "o", "issuer": "https://id.example.com:443", "display_name": "Acme SSO"})
http("provider remove: unknown", "DELETE", f"{P}/gitlab", "root")
http("provider remove: no session", "DELETE", f"{P}/oidc")
http("provider remove github (none saved)", "DELETE", f"{P}/github", "root")
http("provider remove oidc", "DELETE", f"{P}/oidc", "root")
http("oidc provision off again", "PUT", O, "root", body={"on": False})
http("provider remove google", "DELETE", f"{P}/google", "root")

# ---- storage options ----
T = f"{A}/settings/storage"
opts = {"attachments_in_s3": False, "backups_in_s3": False, "backup_schedule": "daily"}
http("storage: unknown schedule", "PUT", T, "root", body={**opts, "backup_schedule": "weekly"})
http("storage: attachments in S3 without a bucket", "PUT", T, "root", body={**opts, "attachments_in_s3": True})
http("storage: backups in S3 without a bucket", "PUT", T, "root", body={**opts, "backups_in_s3": True})
http("storage: keep 0 days", "PUT", T, "root", body={**opts, "s3_keep_deleted_days": 0})
http("storage: keep 366 days", "PUT", T, "root", body={**opts, "s3_keep_deleted_days": 366})
guarded("storage", "PUT", T, opts)
http("storage daily, keep 30 days", "PUT", T, "root", body={**opts, "s3_keep_deleted_days": 30})
http("storage off", "PUT", T, "root", body={**opts, "backup_schedule": "off"})

# ---- limits ----
L = f"{A}/settings/limits"
http("limits: 0 image fetches", "PUT", L, "root", body={"max_owned_workspaces": None, "workspace_storage_quota_bytes": None, "image_proxy_fetches": 0})
http("limits: 257 image fetches", "PUT", L, "root", body={"max_owned_workspaces": None, "workspace_storage_quota_bytes": None, "image_proxy_fetches": 257})
http("limits: chat 99", "PUT", L, "root", body={"max_owned_workspaces": None, "workspace_storage_quota_bytes": None, "chat_message_max_chars": 99})
http("limits: too many workspaces", "PUT", L, "root", body={"max_owned_workspaces": 1000001, "workspace_storage_quota_bytes": None})
http("limits: quota over 63 bits", "PUT", L, "root", body={"max_owned_workspaces": 1, "workspace_storage_quota_bytes": 9223372036854775808})
http("limits: negative", "PUT", L, "root", body={"max_owned_workspaces": -1, "workspace_storage_quota_bytes": None})
guarded("limits", "PUT", L, {"max_owned_workspaces": None, "workspace_storage_quota_bytes": None})
http("limits saved", "PUT", L, "root", body={"max_owned_workspaces": 5, "workspace_storage_quota_bytes": 1048576,
                                             "image_proxy_fetches": 16, "chat_message_max_chars": 5000})
http("limits omitted fields kept, 0 is unlimited", "PUT", L, "root",
     body={"max_owned_workspaces": 0, "workspace_storage_quota_bytes": 0})
http("limits back", "PUT", L, "root", body={"max_owned_workspaces": None, "workspace_storage_quota_bytes": None,
                                            "image_proxy_fetches": 32, "chat_message_max_chars": 10000})

# ---- job limits ----
J = f"{A}/jobs/limits"
guarded("job limits", "GET", J)
http("job limits", "GET", J, "root")
http("job limits: unknown kind", "PUT", J, "root", body={"kinds": [{"kind": "mail.send", "concurrency": 1, "workspace_concurrency": 1}]})
http("job limits: 0", "PUT", J, "root", body={"kinds": [{"kind": "notion.import", "concurrency": 0, "workspace_concurrency": None}]})
http("job limits: 101", "PUT", J, "root", body={"kinds": [{"kind": "notion.import", "concurrency": 2, "workspace_concurrency": 101}]})
http("job limits: missing kind", "PUT", J, "root", body={"kinds": [{"concurrency": 2}]})
http("job limits: null kinds", "PUT", J, "root", body={"kinds": None})
http("job limits: unknown nested field", "PUT", J, "root", body={"kinds": [{"kind": "notion.import", "max": 1}]})
guarded("job limits save", "PUT", J, {"kinds": []})
http("job limits saved", "PUT", J, "root", body={"kinds": [
    {"kind": "notion.import", "concurrency": 5},
    {"kind": "workspace.export", "concurrency": None, "workspace_concurrency": 3}]})
http("job limits back to defaults", "PUT", J, "root", body={"kinds": [
    {"kind": "notion.import", "concurrency": 2, "workspace_concurrency": 1}]})
http("job limits empty save", "PUT", J, "root", body={"kinds": []})

# ---- users ----
U = f"{A}/users"
guarded("users", "GET", U)
http("users: bad cursor after the admin check", "GET", f"{U}?cursor=x", "mem")
http("users", "GET", U, "root")
http("users: search", "GET", f"{U}?q=%20ONE%20B%20", "root")
http("users: search with a wildcard", "GET", f"{U}?q=1b%25", "root")
http("users: first page", "GET", f"{U}?limit=2", "root", capture={"next": "/next_cursor"})
http("users: next page", "GET", f"{U}?limit=2&cursor=${{next}}", "root")
http("users: limit 0 is 1", "GET", f"{U}?limit=0", "root")
http("users: bad cursor", "GET", f"{U}?cursor=x", "root")
http("users: negative limit", "GET", f"{U}?limit=-1", "root")
http("users: unknown query", "GET", f"{U}?sort=x", "root")
http("users: q twice", "GET", f"{U}?q=a&q=b", "root")
guarded("user summary", "GET", f"{U}/summary")
http("user summary", "GET", f"{U}/summary", "root")
guarded("update", "GET", f"{A}/update")
http("update (check off)", "GET", f"{A}/update", "root")

# ---- alerts ----
guarded("alerts", "GET", f"{A}/alerts")
http("alerts", "GET", f"{A}/alerts", "root")
http("dismiss: no session", "POST", f"{A}/alerts/backup_failed/dismiss")
http("dismiss: no admin", "POST", f"{A}/alerts/backup_failed/dismiss", "mem")
http("dismiss: unknown kind", "POST", f"{A}/alerts/disk_full/dismiss", "root")
http("dismiss: resolved one", "POST", f"{A}/alerts/certificate_expiring/dismiss", "root")
http("dismiss dns_record_left", "POST", f"{A}/alerts/dns_record_left/dismiss", "adm")
http("dismiss dns_record_left again", "POST", f"{A}/alerts/dns_record_left/dismiss", "root")
http("alerts after dismiss", "GET", f"{A}/alerts", "root")

# ---- suspension ----
def susp(name, token, user, suspended=True, body=None):
    http(name, "POST", f"{U}/{user}/suspension", token, body=body if body is not None else {"suspended": suspended})


susp("suspend: bad body first", None, "${tgt_id}", body={"suspended": 1})
susp("suspend: no session", None, "${tgt_id}")
susp("suspend: bad id", "root", BAD_ID)
susp("suspend: no admin (audited)", "mem", "${tgt_id}")
susp("suspend: unknown user", "root", UNKNOWN_ID)
susp("suspend: the root account", "adm", "${root_id}")
susp("suspend: another admin by an admin", "adm", "${adm2_id}")
susp("suspend: a deleted account", "root", "${del_id}")
susp("suspend tgt2", "adm", "${tgt2_id}")
susp("suspend tgt2 again", "root", "${tgt2_id}")
susp("reinstate tgt2", "root", "${tgt2_id}", False)

# ---- instance admins ----
def admin(name, token, user, on=True, body=None):
    http(name, "PUT", f"{U}/{user}/admin", token, body=body if body is not None else {"admin": on})


admin("admin: bad body", "root", "${tgt_id}", body={})
admin("admin: no session", None, "${tgt_id}")
admin("admin: bad id", "root", BAD_ID)
admin("admin: by an admin", "adm", "${tgt_id}")
admin("admin: by a member", "mem", "${tgt_id}")
admin("admin: the root account", "root", "${root_id}", False)
admin("admin: unknown user", "root", UNKNOWN_ID)
admin("admin: a suspended account", "root", "${sus_id}")
admin("revoke a suspended account (allowed)", "root", "${sus_id}", False)
admin("grant tgt2", "root", "${tgt2_id}")
susp("suspend the new admin by an admin", "adm", "${tgt2_id}")
admin("revoke tgt2", "root", "${tgt2_id}", False)

# ---- recovery links ----
def recovery(name, token, user, capture=None):
    http(name, "POST", f"{U}/{user}/recovery-link", token, capture=capture)


recovery("recovery: no session", None, "${tgt_id}")
recovery("recovery: bad id", "root", BAD_ID)
recovery("recovery: no admin", "mem", "${tgt_id}")
recovery("recovery: own account", "root", "${root_id}")
recovery("recovery: the root account", "adm", "${root_id}")
recovery("recovery: another admin by an admin", "adm", "${adm2_id}")
recovery("recovery: suspended", "root", "${sus_id}")
recovery("recovery: deleted", "root", "${del_id}")
recovery("recovery: unknown user", "root", UNKNOWN_ID)
recovery("recovery link of tgt", "adm", "${tgt_id}", capture={"rtok": "/url|after:token="})

# ---- two-factor reset ----
def reset(name, token, user):
    http(name, "POST", f"{U}/{user}/two-factor/reset", token)


reset("2fa reset: no session", None, "${tfa_id}")
reset("2fa reset: no admin", "mem", "${tfa_id}")
reset("2fa reset: own account", "adm", "${adm_id}")
reset("2fa reset: the root account", "adm", "${root_id}")
reset("2fa reset: unknown user", "root", UNKNOWN_ID)
reset("2fa reset of tfa", "adm", "${tfa_id}")
reset("2fa reset of tfa again (nothing on)", "root", "${tfa_id}")
http("users show two_factor off", "GET", f"{U}?q=tfa", "root")

# ---- email ----
def email(name, token, user, address=None, body=None):
    http(name, "PUT", f"{U}/{user}/email", token, body=body if body is not None else {"email": address})


email("email: missing field", "root", "${tgt_id}", body={})
email("email: no session", None, "${tgt_id}", "x@example.com")
email("email: bad id", "root", BAD_ID, "x@example.com")
email("email: invalid address", "root", "${tgt_id}", "not an address")
email("email: no admin", "mem", "${tgt_id}", "x@example.com")
email("email: same address", "root", "${tgt_id}", " TGT1B@example.com ")
email("email: taken", "root", "${tgt_id}", "member@example.com")
email("email: the root account", "adm", "${root_id}", "x@example.com")
email("email: a deleted account", "root", "${del_id}", "x@example.com")
email("email: unknown user", "root", UNKNOWN_ID, "x@example.com")
email("email of tgt (ends its recovery link)", "adm", "${tgt_id}", " tgt-new1b@example.com ")
email("own email of adm (keeps this session)", "adm", "${adm_id}", "adm-new1b@example.com")
http("adm still signed in", "GET", f"{A}/alerts", "adm")
http("users after the email changes", "GET", f"{U}?q=new1b", "root")

# ---- backups ----
K = f"{A}/backups"
guarded("backups", "GET", K)
http("backups (none)", "GET", K, "root")
guarded("backup create", "POST", K)
http("backup created", "POST", K, "root", capture={"backup": "/id"})
http("backups (one)", "GET", K, "root")
guarded("backup download", "GET", f"{K}/${{backup}}/download")
http("backup download: unknown", "GET", f"{K}/{UNKNOWN_ID}/download", "root")
http("backup download: not an id", "GET", f"{K}/{BAD_ID}/download", "root")
http("backup download", "GET", f"{K}/${{backup}}/download", "root")
guarded("backup delete", "DELETE", f"{K}/${{backup}}")
http("backup delete: unknown", "DELETE", f"{K}/{UNKNOWN_ID}", "root")
http("backup delete: not an id", "DELETE", f"{K}/{BAD_ID}", "root")
http("backup deleted", "DELETE", f"{K}/${{backup}}", "root")
http("backup deleted again", "DELETE", f"{K}/${{backup}}", "root")
http("backups (none again)", "GET", K, "root")

# ---- image compression: last, it runs in the background ----
guarded("compress", "POST", f"{A}/attachments/compress")
http("compress started", "POST", f"{A}/attachments/compress", "root")

scenario = {"version": 1, "name": "d1b-admin", "origin": "http://127.0.0.1:8888", "vars": {}, "steps": steps}
out = os.path.join(sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__)), "d1b-admin.json")
with open(out, "w") as f:
    json.dump(scenario, f, indent=1, ensure_ascii=False)
    f.write("\n")
print(f"{out}: {len(steps)} steps")
