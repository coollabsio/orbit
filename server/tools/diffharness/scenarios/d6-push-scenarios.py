#!/usr/bin/env python3
"""Writes the hand-written D6 push scenarios: the push key, browser subscriptions, APNs and FCM phones, the test
push and the notification preferences.

Base: d6-push-prep.sh (sqlite or pg); its vars are member_id and the tokens. d6-push.json needs the exports of
`d6-push-prep.sh env` (APNs and FCM configured); d6-push-off.json runs without them.

    python3 d6-push-scenarios.py DIR     # writes DIR/d6-push.json and DIR/d6-push-off.json

No step makes a server reach a real push service: the test push runs only while the user has no browser or phone.
"""
import json
import os
import sys

OWNER = {"authorization": "Bearer ${tok_owner}"}
MEMBER = {"authorization": "Bearer ${tok_member}"}
BAD_TOKEN = {"authorization": "Bearer d6push-not-a-session"}
ORIGIN = "http://127.0.0.1:8888"
# No session: a browser request with an Origin, so a write gets past the platform's origin check to the route.
NOBODY = {"origin": ORIGIN}
MISSING = "01a23dc1-0000-7000-8000-0000000c0ffe"
PUSH = "/api/v1/push"
PREFS = "/api/v1/notification-preferences"
# The RFC 8291 example subscription keys.
P256DH = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
AUTH = "BTBZMqHH6r4Tts7J_aSIgg"
FCM_ENDPOINT = "https://fcm.googleapis.com/fcm/send/d6push-a"
MOZ_ENDPOINT = "https://updates.push.services.mozilla.com/wpush/v2/d6push-b"
APNS_GOOD = "AB" * 32
APNS_OTHER = "cd" * 32
FCM_GOOD = "cX9d6push:APA91b" + "Z-_9" * 36
FCM_OTHER = "d6push-other:APA91b" + "a" * 140


class Scenario:
    def __init__(self, name, description):
        self.name, self.description, self.steps = name, description, []

    def http(self, method, path, header=OWNER, body=None, capture=None, text=None):
        step = {"kind": "http", "method": method, "path": path}
        if header is not None:
            step["header"] = dict(header)
        if body is not None:
            step["json"] = body
        if text is not None:
            step["text"] = text
            step.setdefault("header", {})["content-type"] = "application/json"
        if capture:
            step["capture"] = capture
        self.steps.append(step)

    def no_session(self, method, path, body=None):
        self.http(method, path, header=NOBODY, body=body)
        self.http(method, path, header=None, body=body)
        self.http(method, path, header=BAD_TOKEN, body=body)

    def bad_bodies(self, method, path, header=OWNER):
        self.http(method, path, header=header, text="{")
        self.http(method, path, header=header, text="[]")
        self.http(method, path, header=header, text="null")
        self.http(method, path, header=header, body={"unknown_field": 1})
        # A body without a JSON content type.
        self.steps.append({"kind": "http", "method": method, "path": path, "header": dict(header), "text": "{}"})

    def write(self, directory):
        scenario = {"version": 1, "name": self.name, "description": self.description, "origin": ORIGIN,
                    "steps": self.steps}
        with open(os.path.join(directory, self.name + ".json"), "w") as out:
            json.dump(scenario, out, indent=1, ensure_ascii=False)
            out.write("\n")


def subscription(endpoint=FCM_ENDPOINT, **changes):
    body = {"endpoint": endpoint, "p256dh": P256DH, "auth": AUTH, "label": "Firefox on Linux"}
    body.update(changes)
    return {k: v for k, v in body.items() if v is not None}


def push():
    s = Scenario("d6-push", "Hand-written: push key, browser subscriptions, APNs and FCM phones, test push and "
                            "notification preferences, with every error. Base: d6-push-prep.sh; env: d6-push-prep.sh env.")
    # The key.
    s.no_session("GET", PUSH + "/key")
    s.http("GET", PUSH + "/key")
    s.http("GET", PUSH + "/key", header=MEMBER)
    # The test push of a user without a browser or phone.
    s.no_session("POST", PUSH + "/test")
    s.http("POST", PUSH + "/test")

    # Browser subscriptions: errors first.
    s.no_session("GET", PUSH + "/subscriptions")
    s.http("GET", PUSH + "/subscriptions")
    s.bad_bodies("POST", PUSH + "/subscriptions")
    s.http("POST", PUSH + "/subscriptions", header=NOBODY, text="{")
    s.no_session("POST", PUSH + "/subscriptions", body=subscription())
    for body in (subscription(label=None), subscription(endpoint=None), subscription(auth=None),
                 subscription(p256dh=None), subscription(label=5), subscription(endpoint=None, label=None),
                 dict(subscription(), extra=True), subscription(label=None) | {"label": None}):
        s.http("POST", PUSH + "/subscriptions", body=body)
    for endpoint in ("https://attacker.example/hook", "http://127.0.0.1:8080/api/v1/admin",
                     "http://fcm.googleapis.com/fcm/send/x", "https://fcm.googleapis.com:8443/fcm/send/x",
                     "https://fcm.googleapis.com.evil.example/x", "https://evilpush.apple.com/x",
                     "https://evil.mozaws.net/x", "not a url", "",
                     "https://fcm.googleapis.com/" + "x" * 2030):
        s.http("POST", PUSH + "/subscriptions", body=subscription(endpoint))
    for keys in ({"p256dh": P256DH[:-2]}, {"p256dh": P256DH + "AA"}, {"p256dh": "not base64!"},
                 {"p256dh": P256DH.replace("-", "+")}, {"auth": AUTH[:-1]}, {"auth": AUTH + "AAAA"},
                 {"auth": ""}, {"p256dh": ""}):
        s.http("POST", PUSH + "/subscriptions", body=subscription(**keys))
    # Allowed: padded keys, an upper-case host and the default port.
    s.http("POST", PUSH + "/subscriptions",
           body=subscription("https://FCM.googleapis.com:443/fcm/send/d6push-c", p256dh=P256DH, auth=AUTH + "=="),
           capture={"sub_c": "/id"})
    s.http("POST", PUSH + "/subscriptions", body=subscription(), capture={"sub_a": "/id"})
    # The same browser again: the same row, a new label (trimmed, at most 120 characters).
    s.http("POST", PUSH + "/subscriptions", body=subscription(label="  " + "Ü" * 130 + "  "))
    s.http("POST", PUSH + "/subscriptions", body=subscription(MOZ_ENDPOINT, label=" Firefox "), capture={"sub_b": "/id"})
    s.http("GET", PUSH + "/subscriptions")
    s.http("GET", PUSH + "/subscriptions", header=MEMBER)
    # Somebody else cannot remove one; a missing or bad id is no error; then its owner removes it.
    s.http("DELETE", PUSH + "/subscriptions/${sub_a}", header=MEMBER)
    s.http("GET", PUSH + "/subscriptions")
    s.no_session("DELETE", PUSH + "/subscriptions/${sub_a}")
    s.http("DELETE", PUSH + "/subscriptions/" + MISSING)
    s.http("DELETE", PUSH + "/subscriptions/nope")
    s.http("DELETE", PUSH + "/subscriptions/")
    s.http("DELETE", PUSH + "/subscriptions/${sub_a}")
    s.http("DELETE", PUSH + "/subscriptions/${sub_c}")
    s.http("GET", PUSH + "/subscriptions")
    # The member's browser takes over the endpoint the owner subscribed with.
    s.http("POST", PUSH + "/subscriptions", header=MEMBER, body=subscription(MOZ_ENDPOINT, label="Member's"))
    s.http("GET", PUSH + "/subscriptions")
    s.http("GET", PUSH + "/subscriptions", header=MEMBER)
    s.http("PUT", PUSH + "/subscriptions")
    s.http("PATCH", PUSH + "/subscriptions/${sub_b}")

    # APNs phones.
    apns = PUSH + "/apns"
    s.no_session("GET", apns)
    s.http("GET", apns)
    s.bad_bodies("POST", apns)
    s.no_session("POST", apns, body={"token": APNS_GOOD, "environment": "production", "label": "iPhone"})
    for body in ({"token": APNS_GOOD, "environment": "staging", "label": "x"},
                 {"token": APNS_GOOD, "environment": "Production", "label": "x"},
                 {"token": APNS_GOOD, "label": "x"}, {"environment": "sandbox", "label": "x"},
                 {"token": APNS_GOOD, "environment": "sandbox"},
                 {"token": APNS_GOOD, "environment": None, "label": "x"},
                 {"token": APNS_GOOD, "environment": "sandbox", "label": "x", "user_id": "${member_id}"}):
        s.http("POST", apns, body=body)
    for token in ("abc", "zz" * 32, "a" * 63, "ab" * 101, "", "a" * 14, " " + "ef" * 8 + " "):
        s.http("POST", apns, body={"token": token, "environment": "production", "label": "x"})
    s.http("POST", apns, body={"token": " " + APNS_GOOD + " ", "environment": "sandbox", "label": " iPhone · iOS 26.1 "},
           capture={"apns_a": "/id"})
    s.http("POST", apns, body={"token": APNS_GOOD.lower(), "environment": "production", "label": "x" * 130})
    s.http("POST", apns, body={"token": APNS_OTHER, "environment": "production", "label": "iPad"},
           capture={"apns_b": "/id"})
    s.http("GET", apns)
    s.http("GET", apns, header=MEMBER)
    s.http("DELETE", apns + "/${apns_a}", header=MEMBER)
    s.no_session("DELETE", apns + "/${apns_a}")
    s.http("DELETE", apns + "/nope")
    s.http("GET", apns)
    s.http("DELETE", apns + "/${apns_a}")
    s.http("POST", apns, header=MEMBER, body={"token": APNS_OTHER, "environment": "sandbox", "label": "Member iPad"})
    s.http("GET", apns)
    s.http("GET", apns, header=MEMBER)

    # FCM phones.
    fcm = PUSH + "/fcm"
    s.no_session("GET", fcm)
    s.http("GET", fcm)
    s.bad_bodies("POST", fcm)
    s.no_session("POST", fcm, body={"token": FCM_GOOD, "label": "Pixel"})
    for body in ({"token": FCM_GOOD}, {"label": "x"}, {"token": FCM_GOOD, "label": "x", "user_id": "${member_id}"},
                 {"token": None, "label": "x"}, {"token": 5, "label": "x"}):
        s.http("POST", fcm, body=body)
    for token in ("short", "a" * 40 + "/../x", "a" * 1025, "a" * 40 + " x", "", "a" * 31):
        s.http("POST", fcm, body={"token": token, "label": "x"})
    s.http("POST", fcm, body={"token": "\n" + FCM_GOOD + " ", "label": " Pixel 9 · Android 16 "}, capture={"fcm_a": "/id"})
    s.http("POST", fcm, body={"token": FCM_GOOD, "label": "renamed"})
    s.http("POST", fcm, body={"token": FCM_OTHER, "label": "Tablet"}, capture={"fcm_b": "/id"})
    s.http("POST", fcm, body={"token": "a" * 32, "label": "shortest"}, capture={"fcm_c": "/id"})
    s.http("GET", fcm)
    s.http("GET", fcm, header=MEMBER)
    s.http("DELETE", fcm + "/${fcm_a}", header=MEMBER)
    s.no_session("DELETE", fcm + "/${fcm_a}")
    s.http("DELETE", fcm + "/" + MISSING)
    s.http("GET", fcm)
    s.http("DELETE", fcm + "/${fcm_a}")
    s.http("DELETE", fcm + "/${fcm_c}")
    s.http("POST", fcm, header=MEMBER, body={"token": FCM_OTHER, "label": "Member tablet"})
    s.http("GET", fcm)
    s.http("GET", fcm, header=MEMBER)
    # The owner has no browser or phone left: the test push reaches nothing.
    s.http("POST", PUSH + "/test")

    # Notification preferences.
    s.no_session("GET", PREFS)
    s.http("GET", PREFS)
    s.bad_bodies("PUT", PREFS)
    all_on = {"direct_messages": True, "chat_mentions": True, "thread_replies": True, "channel_messages": True,
              "task_assigned": True, "mentions": True}
    s.no_session("PUT", PREFS, body=all_on)
    s.http("PUT", PREFS, header=NOBODY, text="{")
    for change in ({"direct_messages": None}, {"github": None}, {"mentions": 1}, {"mentions": "true"},
                   {"extra": True}):
        body = dict(all_on)
        body.update(change)
        s.http("PUT", PREFS, body=body)
    missing = dict(all_on)
    del missing["mentions"]
    s.http("PUT", PREFS, body=missing)
    # An app from before GitHub notices sends no github: it stays on.
    s.http("PUT", PREFS, body=dict(all_on, direct_messages=False, thread_replies=False))
    s.http("GET", PREFS)
    s.http("PUT", PREFS, body=dict(all_on, github=False, mentions=False))
    s.http("GET", PREFS)
    s.http("GET", PREFS, header=MEMBER)
    s.http("PUT", PREFS, header=MEMBER, body=dict(all_on, github=True))
    s.http("GET", PREFS, header=MEMBER)
    s.http("POST", PREFS)
    return s


def push_off():
    s = Scenario("d6-push-off", "Hand-written: APNs and FCM registration on a server without their keys. "
                                "Base: d6-push-prep.sh; no ORBIT_APNS_* or ORBIT_FCM_* variables.")
    for path, good, bad in ((PUSH + "/apns", {"token": APNS_GOOD, "environment": "production", "label": "x"},
                             {"token": "abc", "environment": "production", "label": "x"}),
                            (PUSH + "/fcm", {"token": FCM_GOOD, "label": "x"}, {"token": "short", "label": "x"})):
        s.http("POST", path, body=good)
        s.http("POST", path, body=bad)
        s.http("POST", path, text="{")
        s.no_session("POST", path, body=good)
        s.http("GET", path)
        s.http("DELETE", path + "/" + MISSING)
    s.http("POST", PUSH + "/test")
    return s


if __name__ == "__main__":
    directory = sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__))
    for scenario in (push(), push_off()):
        scenario.write(directory)
