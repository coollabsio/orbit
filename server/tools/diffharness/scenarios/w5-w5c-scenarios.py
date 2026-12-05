#!/usr/bin/env python3
"""Writes the w5-w5c-*.json scenarios: success cases (2xx) of routes that no other scenario answers with 2xx.
Base: w5-w5c-prep.sh (dev seed, sessions with tokens ${tok_owner}, ${tok_member}, ${tok_admin}, ...).
Usage: w5-w5c-scenarios.py [DIR]"""
import json, os, sys

out = sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__))
W = "/api/v1/workspaces/${ws}"


class Scn:
    def __init__(self, name):
        self.name, self.steps = name, []

    def h(self, method, path, who="owner", body=None, cap=None, name=None, hdr=None, **kw):
        s = {"kind": "http", "method": method, "path": path}
        if name:
            s["name"] = name
        header = dict(hdr or {})
        if who:
            header["authorization"] = "Bearer ${tok_%s}" % who
        if header:
            s["header"] = header
        if body is not None:
            s["json"] = body
        if cap:
            s["capture"] = cap
        s.update(kw)
        self.steps.append(s)

    def save(self):
        with open(os.path.join(out, "w5-w5c-%s.json" % self.name), "w") as f:
            json.dump({"version": 1, "name": "w5-w5c-" + self.name, "origin": "http://127.0.0.1:8888", "vars": {}, "steps": self.steps}, f, indent=1)
            f.write("\n")


def mail():
    s = Scn("mail")
    s.h("GET", W + "/mail/domains", cap={"dom": "/0/id"}, name="domains list")
    s.h("POST", W + "/mail/domains", body={"name": "w5c-new.test"}, cap={"nd": "/id"}, name="domain create")
    s.h("GET", W + "/mail/domains/${nd}", name="domain get new")
    s.h("POST", W + "/mail/domains/${nd}/check", name="domain check")
    s.h("POST", W + "/mail/domains/${dom}/dkim/rotate", name="dkim rotate verified domain")
    s.h("DELETE", W + "/mail/domains/${nd}", name="domain delete")
    s.h("GET", W + "/mail/domains/${nd}", name="domain gone")
    # workspace mail provider: create, rename, delete
    s.h("POST", W + "/mail/providers", body={"kind": "mailgun", "name": "W5c Mailgun", "secrets": {"signing_key": "s"}, "settings": {"region": "eu"}}, cap={"prov": "/id"}, name="provider create")
    s.h("PATCH", W + "/mail/providers/${prov}", body={"name": " W5c renamed ", "settings": {"region": "us"}}, name="provider patch")
    s.h("GET", W + "/mail/providers", name="providers list")
    s.h("DELETE", W + "/mail/providers/${prov}", name="provider delete")
    # a Postmark route takes events with the provider's Basic credentials
    s.h("POST", W + "/mail/providers", body={"kind": "postmark", "name": "W5c Postmark"}, cap={"pm": "/id", "pm_creds": "/setup/webhook_url|after:http://|before:@|base64"}, name="postmark provider")
    s.h("POST", W + "/mail/providers/${pm}/send-route", body={"secrets": {"server_token": "tok"}}, cap={"pm_route": "/id"}, name="postmark send route")
    s.h("POST", "/api/v1/mail/events/postmark/${pm_route}", who=None, hdr={"authorization": "Basic ${pm_creds}"},
        body={"RecordType": "Bounce", "Type": "HardBounce", "MessageID": "w5c-unknown", "Email": "someone@w5c-nowhere.test"}, name="postmark event")
    # admin: a one-time test address
    s.h("POST", "/api/v1/admin/mail/test-address", body={"domain_id": "${dom}"}, cap={"tid": "/id"}, name="test address")
    s.h("GET", "/api/v1/admin/mail/test-address/${tid}", name="test address result")
    # failed receipt retry
    s.h("GET", W + "/mail/receipts?status=failed", cap={"rcpt": "/receipts/0/id"}, name="failed receipts")
    s.h("POST", W + "/mail/receipts/${rcpt}/retry", name="receipt retry")
    s.h("POST", W + "/mail/receipts/${rcpt}/retry", name="receipt retry again (409)")
    # bounced recipient retry
    s.h("POST", W + "/mail/outbound/${outbound}/recipients/${recipient}/retry", name="recipient retry")
    s.h("POST", W + "/mail/outbound/${outbound}/recipients/${recipient}/retry", name="recipient retry again (409)")
    # file link: public download, revoke, download again
    s.h("GET", "/mail/f/${link_token}", who=None, name="file link download")
    s.h("POST", W + "/mail/threads/${thread}/messages/${message}/file-links/${link}/revoke", name="file link revoke")
    s.h("POST", W + "/mail/threads/${thread}/messages/${message}/file-links/${link}/revoke", name="file link revoke twice")
    s.h("GET", "/mail/f/${link_token}", who=None, name="file link after revoke")
    # message view, parts
    s.h("GET", "/api/public/v1/workspaces/${ws}/mail/attachments/${attachment}", who="pub", name="public attachment download")
    s.save()


JSON = {"content-type": "application/json"}
PUB = "/api/public/v1/workspaces/${ws}"


def docs():
    s = Scn("docs")
    s.h("GET", PUB + "/docs/${page}", who="pub", cap={"pv": "/version"}, name="public doc get")
    s.h("GET", PUB + "/docs/${page}/versions", who="pub", name="public versions")
    s.h("POST", PUB + "/docs/${page}/versions/${page_version}/restore", who="pub", hdr=JSON, text='{"expected_version": ${pv}}', name="public version restore")
    s.h("GET", PUB + "/docs/${page}", who="pub", name="public doc after restore")
    s.h("GET", W + "/pages/${page}/versions", name="versions after restore")
    s.save()


def exports():
    s = Scn("export")
    s.steps.append({"kind": "ws_open", "conn": "wait", "path": W + "/live", "header": {"authorization": "Bearer ${tok_owner}", "origin": "http://127.0.0.1:8888"}})
    s.h("POST", "/api/public/v1/exports", who="export", body={"mode": "full"}, cap={"ex": "/id"}, name="export create")
    s.steps.append({"kind": "ws_recv", "conn": "wait"})
    s.steps.append({"kind": "ws_recv", "conn": "wait"})
    s.h("GET", "/api/public/v1/exports/${ex}", who="export", name="export status")
    s.h("POST", "/api/public/v1/exports", who="personal", body={"mode": "personal"}, cap={"ex2": "/id"}, name="personal export create")
    s.steps.append({"kind": "ws_recv", "conn": "wait"})
    s.steps.append({"kind": "ws_close", "conn": "wait"})
    s.h("GET", "/api/public/v1/exports/${ex2}", who="personal", name="personal export status")
    s.save()


def chat():
    """A button click: the receiver (w5-w5c-click-receiver.py, port ${click_port}) answers it and posts to the response_url."""
    s = Scn("chat")
    C = W + "/chat/conversations"
    s.h("POST", C, body={"name": "w5c-click", "kind": "private", "member_ids": []}, cap={"hc": "/result/id"}, name="channel")
    s.h("POST", C + "/${hc}/webhooks", body={"name": "Click bot"}, cap={"wh": "/webhook/id", "whpath": "/url|after:/hooks/chat/"}, name="webhook")
    s.h("PUT", C + "/${hc}/webhooks/${wh}/interactivity", body={"request_url": "http://127.0.0.1:${click_port}/click"}, name="interactivity")
    s.h("POST", "/api/v1/hooks/chat/${whpath}", who=None, body={"text": "Deploy?", "blocks": [{"type": "actions", "block_id": "b1", "elements": [
        {"type": "button", "text": {"type": "plain_text", "text": "Go"}, "action_id": "go", "value": "v1", "style": "primary"}]}]}, name="bot message with a button")
    s.h("GET", C + "/${hc}/messages?limit=1", cap={"bm": "/items/0/id"}, name="the message")
    s.steps.append({"kind": "ws_open", "conn": "wait", "path": W + "/live", "header": {"authorization": "Bearer ${tok_owner}", "origin": "http://127.0.0.1:8888"}})
    s.h("POST", W + "/chat/messages/${bm}/actions", body={"block_id": "b1", "action_id": "go"}, name="click")
    s.steps.append({"kind": "ws_recv", "conn": "wait"})
    s.steps.append({"kind": "ws_close", "conn": "wait"})
    s.h("GET", C + "/${hc}/messages?limit=5", name="messages after the click")
    s.h("GET", C + "/${hc}/webhooks/${wh}/deliveries", name="deliveries")
    # the image proxy: a real public image (needs the internet)
    s.h("GET", "/api/v1/image?u=https%3A%2F%2Fwww.gstatic.com%2Fimages%2Fbranding%2Fproduct%2F1x%2Fgoogleg_32dp.png", name="image proxy")
    s.save()


ORIGIN = {"origin": "${origin}"}
A = "/api/v1/auth"


def auth():
    """Account steps that need a user the dev seed has not: each signs in (cookie session) with the dev password."""
    s = Scn("auth")

    def login(name, **kw):
        s.h("POST", A + "/login", who=None, hdr=ORIGIN, body={"email": "w5c-%s@example.com" % name, "password": "password"}, name="sign in " + name, **kw)

    login("pw")
    s.h("POST", A + "/password", who=None, hdr=ORIGIN, body={"current_password": "password", "new_password": "a-long-new-password-1"}, name="change password")
    s.h("POST", A + "/login", who=None, hdr=ORIGIN, body={"email": "w5c-pw@example.com", "password": "a-long-new-password-1"}, name="sign in with the new password")
    login("em")
    s.h("POST", A + "/me/email", who=None, hdr=ORIGIN, body={"email": "w5c-em-new@example.com", "password": "password"}, name="email change request")
    s.h("POST", A + "/email-change/confirm", who=None, hdr=ORIGIN, body={"token": "${email_token}"}, name="email change confirm")
    s.h("POST", A + "/recovery/complete", who=None, hdr=ORIGIN, body={"token": "${recovery_token}", "password": "a-recovered-password-1"}, name="recovery complete")
    s.h("POST", A + "/login", who=None, hdr=ORIGIN, body={"email": "w5c-rec@example.com", "password": "a-recovered-password-1"}, name="sign in after recovery")
    s.h("POST", A + "/register/complete", who=None, hdr=ORIGIN, body={"token": "${register_token}", "display_name": "W5c New", "password": "a-new-account-password-1"}, name="registration complete")
    s.h("GET", A + "/me", who=None, name="new account")
    # two-factor sign-in with a recovery code, new codes, then off
    login("tfa", cap={"tft": "/two_factor_token"})
    s.h("POST", A + "/login/two-factor", who=None, hdr=ORIGIN, body={"two_factor_token": "${tft}", "code": "${code_1}"}, name="second factor with a recovery code")
    s.h("POST", A + "/two-factor/recovery-codes", who=None, hdr=ORIGIN, body={"password": "password"}, name="new recovery codes")
    s.h("POST", A + "/two-factor/disable", who=None, hdr=ORIGIN, body={"password": "password"}, name="two-factor off")
    s.h("GET", A + "/two-factor", who=None, name="two-factor state")
    # the first code of an authenticator setup (${totp_code} is the code of the seeded secret, from the prep's vars)
    login("totp")
    s.h("POST", A + "/two-factor/totp/enable", who=None, hdr=ORIGIN, body={"code": "${totp_code}"}, name="authenticator on")
    s.h("GET", A + "/two-factor", who=None, name="two-factor state after enable")
    # a collab ticket, then the account is deleted
    login("del")
    s.h("POST", A + "/socket-ticket", who=None, hdr=ORIGIN, body={"kind": "page", "id": "${page}"}, name="socket ticket")
    s.h("DELETE", A + "/me", who=None, hdr=ORIGIN, body={"email": "w5c-del@example.com", "password": "password"}, name="delete account")
    s.h("GET", A + "/me", who=None, name="after delete")
    s.save()


def imports():
    """Start of a scanned import of each source. The token is one no source accepts, so each run fails on the source's 401."""
    s = Scn("imports")
    p = "01a23dc1-0000-7000-8000-00000000"
    runs = [("notion", "5da1", {"selection": {"all": True}, "destination": {"private": True}}),
            ("linear", "5da2", {"team_ids": ["t-eng"]}),
            ("asana", "5da3", {"project_gids": ["200"]}),
            ("trello", "5da4", {"board_ids": ["b1b1b1b1b1b1b1b1b1b1b1b1"]})]
    s.steps.append({"kind": "ws_open", "conn": "wait", "path": W + "/live", "header": {"authorization": "Bearer ${tok_owner}", "origin": "http://127.0.0.1:8888"}})
    for source, suffix, body in runs:
        s.h("GET", W + "/imports/%s/%s%s" % (source, p, suffix), name=source + " before start")
        s.h("POST", W + "/imports/%s/%s%s/start" % (source, p, suffix), body=body, name=source + " start")
    for _ in range(4):
        s.steps.append({"kind": "ws_recv", "conn": "wait"})
    s.steps.append({"kind": "ws_close", "conn": "wait"})
    for source, suffix, body in runs:
        s.h("GET", W + "/imports/%s/%s%s" % (source, p, suffix), name=source + " after the run")
    s.save()


def admin():
    """The instance S3 settings, with the stand-in of w5-w5c-s3-stub.py (port ${s3_port}) as the storage."""
    s = Scn("admin")
    s.h("PUT", "/api/v1/admin/settings/s3", body={"endpoint": "http://127.0.0.1:${s3_port}", "region": None, "bucket": "orbit-files", "prefix": "orbit",
        "access_key_id": "key", "secret_access_key": "secret", "path_style": True}, name="s3 settings")
    s.h("GET", "/api/v1/admin/settings", name="settings after")
    s.h("DELETE", "/api/v1/admin/settings/s3", name="s3 settings delete")
    s.save()


mail()
docs()
exports()
chat()
auth()
imports()
admin()
