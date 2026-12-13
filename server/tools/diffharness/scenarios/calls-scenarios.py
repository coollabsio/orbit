#!/usr/bin/env python3
"""Writes the hand-written calls scenarios: Admin → Calls and the ICE test, peer-to-peer calls (join, leave, flags,
heartbeat, signals, decline, rings and the ring decline token), Relay calls on the SFU, and VoIP phones with the
calls notification preference.

Base: calls-prep.sh (sqlite or pg) with the exports of `calls-prep.sh env` and the wrappers of `calls-prep.sh bins`;
its vars are the workspace, the channels, the DM, the user ids and the tokens. calls-voip.json also needs the exports
of `d6-push-prep.sh env` (APNs configured). Replay with `--config scenarios/calls-config.json --env-port 0`.

    python3 calls-scenarios.py DIR     # writes DIR/calls-*.json

The SFU of each side answers with its own ICE credentials, fingerprint and port: the harness compares a session
description by its type and mids. No step rings a phone or a browser: the users who are rung have no devices.
"""
import json
import os
import sys

OWNER = {"authorization": "Bearer ${tok_owner}"}
MEMBER = {"authorization": "Bearer ${tok_member}"}
CAROL = {"authorization": "Bearer ${tok_carol}"}
OUTSIDER = {"authorization": "Bearer ${tok_outsider}"}
BAD_TOKEN = {"authorization": "Bearer calls-not-a-session"}
ORIGIN = "http://127.0.0.1:8888"
NOBODY = {"origin": ORIGIN}
MISSING = "01a23dc1-0000-7000-8000-0000000c0ffe"
ADMIN = "/api/v1/admin/settings/calls"
ICE_TEST = "/api/v1/admin/calls/ice-test"
WS = "/api/v1/workspaces/${ws}"
CALLS = WS + "/chat/calls"
PREFS = "/api/v1/notification-preferences"
VOIP = "/api/v1/push/voip"
EXTERNAL_TURN = {"turn_mode": "external", "turn_urls": ["turn:turn.example.test:3478?transport=udp"],
                 "turn_secret": "calls-diffh-turn-secret-0123456789"}
PREFS_ON = {"direct_messages": True, "chat_mentions": True, "thread_replies": True, "channel_messages": True,
            "task_assigned": True, "mentions": True}
# A WebRTC offer (Pion: Opus audio and VP8/H264 video, mids 0 and 1), without candidates.
OFFER = os.path.join(os.path.dirname(os.path.abspath(__file__)), "calls-offer.json")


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
        self.steps.append({"kind": "http", "method": method, "path": path, "header": dict(header), "text": "{}"})

    def ws(self, kind, conn, **fields):
        self.steps.append({"kind": kind, "conn": conn, **fields})

    def recv(self, conn, count=1):
        for _ in range(count):
            self.ws("ws_recv", conn)

    def enable(self, **changes):
        """Calls on with an external TURN URL, so both sides hand out the same ICE servers."""
        body = {"enabled": True, **EXTERNAL_TURN}
        body.update(changes)
        self.http("PUT", ADMIN, body=body)

    def join(self, conversation, device, header=OWNER, prefix=None, **body):
        capture = {prefix + "_call": "/result/call/id", prefix + "_p": "/result/participant_id"} if prefix else None
        self.http("POST", WS + "/chat/conversations/" + conversation + "/call", header=header,
                  body={"device_id": device, **body}, capture=capture)

    def write(self, directory):
        scenario = {"version": 1, "name": self.name, "description": self.description, "origin": ORIGIN,
                    "steps": self.steps}
        with open(os.path.join(directory, self.name + ".json"), "w") as out:
            json.dump(scenario, out, indent=1, ensure_ascii=False)
            out.write("\n")


def admin():
    s = Scenario("calls-admin", "Hand-written: Admin → Calls settings, every validation and role, and the ICE test")
    s.no_session("GET", ADMIN)
    s.no_session("PUT", ADMIN, body={"enabled": True})
    s.http("GET", ADMIN, header=MEMBER)
    s.http("PUT", ADMIN, header=MEMBER, body={"enabled": True})
    s.http("GET", ICE_TEST, header=MEMBER)
    s.http("GET", ADMIN)
    s.bad_bodies("PUT", ADMIN)
    for body in ({"p2p_limit": 0}, {"p2p_limit": 1}, {"p2p_limit": 2}, {"p2p_limit": 9}, {"p2p_limit": 300},
                 {"max_people": 0}, {"max_people": 3}, {"max_people": 51}, {"max_people": 300},
                 {"route": "mesh"}, {"route": None}, {"enabled": "yes"}, {"turn_mode": "proxy"},
                 {"turn_mode": "external"}, {"turn_mode": "external", "turn_urls": []},
                 {"turn_mode": "external", "turn_urls": ["http://turn.example.test"]},
                 {"turn_mode": "external", "turn_urls": ["turn:turn.example.test"], "turn_secret": ""},
                 {"turn_urls": ["stun:stun.example.test:3478", "turns:turn.example.test:5349?transport=tcp"]},
                 {"turn_secret": "short"}, {"camera_max_kbps": 0}, {"camera_max_kbps": 99},
                 {"camera_max_kbps": 100000}, {"screen_max_height": 333}, {"screen_max_height": 1440},
                 {"screen_max_fps": 0}, {"screen_max_fps": 61}, {"screen_max_fps": 15}, {"p2p_limit": -1}):
        s.http("PUT", ADMIN, body=body)
        s.http("GET", ADMIN)
    s.http("PUT", ADMIN, body={"enabled": True, "p2p_limit": 6, "max_people": 12, "route": "relay",
                               "camera_max_kbps": 1500, "screen_max_height": 1080, "screen_max_fps": 30})
    s.http("GET", ADMIN)
    # The built-in TURN server of each side, on 127.0.0.1 (ORBIT_CALLS_TURN_ALLOW_PRIVATE).
    s.http("PUT", ADMIN, body={"turn_mode": "builtin"})
    s.http("GET", ICE_TEST)
    s.http("PUT", ADMIN, body={"turn_mode": "off"})
    s.http("GET", ICE_TEST)
    s.http("GET", ADMIN)
    s.enable()
    s.http("GET", ADMIN)
    s.http("PUT", ADMIN, body={"enabled": False})
    s.http("GET", ADMIN)
    return s


def p2p():
    s = Scenario("calls-p2p", "Hand-written: peer-to-peer calls: join, rejoin, leave, flags, heartbeat, signals, "
                              "decline, rings and the ring decline token, with every error and role")
    general = "${general}"
    # Calls off: nothing starts.
    s.http("PUT", ADMIN, body={"enabled": False})
    s.join(general, "owner-tab")
    s.http("GET", CALLS)
    s.enable(p2p_limit=3)

    s.no_session("POST", WS + "/chat/conversations/" + general + "/call", body={"device_id": "x"})
    s.no_session("GET", CALLS)
    s.bad_bodies("POST", WS + "/chat/conversations/" + general + "/call")
    for body in ({}, {"device_id": ""}, {"device_id": "d" * 65}, {"device_id": 7}, {"device_id": "a", "video": "on"},
                 {"device_id": "a", "call_id": "nope"}, {"device_id": "a", "call_id": MISSING}):
        s.http("POST", WS + "/chat/conversations/" + general + "/call", body=body)
    s.join(MISSING, "owner-tab")
    s.join("nope", "owner-tab")
    s.join(general, "outsider-tab", header=OUTSIDER)
    s.http("POST", "/api/v1/workspaces/" + MISSING + "/chat/conversations/" + general + "/call",
           body={"device_id": "a"})
    # A private channel's call is hidden from those who are not in it.
    s.join("${leadership}", "owner-tab", prefix="lead")
    s.http("GET", CALLS, header=CAROL)
    s.join("${leadership}", "carol-tab", header=CAROL)
    s.http("POST", CALLS + "/${lead_call}/leave", header=CAROL, body={"participant_id": "${lead_p}"})
    s.http("POST", CALLS + "/${lead_call}/leave", body={"participant_id": "${lead_p}"})

    # A channel call: the owner starts it with the camera on, the member and carol join; carol fills the P2P limit.
    s.join(general, "owner-tab", prefix="a", video=True)
    s.join(general, "member-tab", header=MEMBER, prefix="b")
    s.http("GET", CALLS)
    s.http("GET", CALLS, header=OUTSIDER)
    s.join(general, "carol-tab", header=CAROL, prefix="c")
    s.http("GET", CALLS, header=CAROL)

    # Flags.
    flags = CALLS + "/${a_call}/participants/${a_p}"
    s.no_session("PATCH", flags, body={"muted": True})
    s.bad_bodies("PATCH", flags)
    for body in ({"muted": True}, {"deafened": True, "muted": False}, {"camera": False}, {"screen": True},
                 {}, {"muted": None}, {"muted": "yes"}):
        s.http("PATCH", flags, body=body)
    s.http("PATCH", flags, header=MEMBER, body={"muted": True})
    s.http("PATCH", CALLS + "/${a_call}/participants/" + MISSING, body={"muted": True})
    s.http("PATCH", CALLS + "/" + MISSING + "/participants/${a_p}", body={"muted": True})
    s.http("PATCH", CALLS + "/${a_call}/participants/nope", body={"muted": True})

    # Heartbeat.
    beat = CALLS + "/${a_call}/participants/${a_p}/heartbeat"
    s.no_session("POST", beat)
    s.http("POST", beat)
    s.http("POST", beat, header=MEMBER)
    s.http("POST", CALLS + "/${a_call}/participants/" + MISSING + "/heartbeat")
    s.http("POST", CALLS + "/" + MISSING + "/participants/${a_p}/heartbeat")

    # Signals between the owner's and the member's devices.
    signals = CALLS + "/${a_call}/signals"
    offer = json.dumps({"type": "offer", "sdp": "v=0\r\no=- 1 1 IN IP4 0.0.0.0\r\ns=-\r\nt=0 0\r\na=mid:0\r\n"})
    candidate = json.dumps({"candidate": "candidate:1 1 udp 2130706431 192.0.2.1 50000 typ host",
                            "sdpMid": "0", "sdpMLineIndex": 0})
    s.no_session("POST", signals, body={"from": "${a_p}", "to": "${b_p}", "kind": "description", "payload": offer})
    s.bad_bodies("POST", signals)
    s.http("POST", signals, body={"from": "${a_p}", "to": "${b_p}", "kind": "description", "payload": offer})
    s.http("POST", signals, body={"from": "${a_p}", "to": "${b_p}", "kind": "candidate", "payload": candidate})
    s.http("POST", signals, header=MEMBER,
           body={"from": "${b_p}", "to": "${a_p}", "kind": "description",
                 "payload": json.dumps({"type": "answer", "sdp": "v=0\r\na=mid:0\r\n"})})
    for body in ({"from": "${a_p}", "to": "${b_p}", "kind": "hello", "payload": "{}"},
                 {"from": "${a_p}", "to": "${a_p}", "kind": "candidate", "payload": candidate},
                 {"from": "${b_p}", "to": "${a_p}", "kind": "candidate", "payload": candidate},
                 {"from": "${a_p}", "to": MISSING, "kind": "candidate", "payload": candidate},
                 {"from": MISSING, "to": "${b_p}", "kind": "candidate", "payload": candidate},
                 {"from": "${a_p}", "to": "${b_p}", "kind": "candidate", "payload": "x" * 70000},
                 {"from": "${a_p}", "to": "${b_p}", "kind": "candidate"},
                 {"from": "nope", "to": "${b_p}", "kind": "candidate", "payload": candidate}):
        s.http("POST", signals, body=body)
    s.http("POST", signals, header=OUTSIDER,
           body={"from": "${a_p}", "to": "${b_p}", "kind": "candidate", "payload": candidate})
    s.no_session("GET", signals + "?participant_id=${b_p}")
    s.http("GET", signals + "?participant_id=${b_p}", header=MEMBER, capture={"first_signal": "/0/id"})
    s.http("GET", signals + "?participant_id=${b_p}&after=${first_signal}", header=MEMBER)
    s.http("GET", signals + "?participant_id=${a_p}")
    s.http("GET", signals + "?participant_id=${b_p}")
    s.http("GET", signals, header=MEMBER)
    s.http("GET", signals + "?participant_id=nope", header=MEMBER)
    s.http("GET", signals + "?participant_id=${b_p}&after=nope", header=MEMBER)
    s.http("GET", CALLS + "/" + MISSING + "/signals?participant_id=${b_p}", header=MEMBER)

    # A second device of the member replaces the first; the same device joins again as a new participant.
    s.join(general, "member-phone", header=MEMBER, prefix="b2")
    s.http("GET", CALLS)
    s.http("POST", CALLS + "/${a_call}/participants/${b_p}/heartbeat", header=MEMBER)
    s.join(general, "member-phone", header=MEMBER, prefix="b3")
    # A dropped device comes back only to its open call.
    s.join(general, "member-phone", header=MEMBER, call_id="${a_call}")
    s.join(general, "member-other", header=MEMBER, call_id=MISSING)

    # Leave.
    leave = CALLS + "/${a_call}/leave"
    s.no_session("POST", leave, body={"participant_id": "${c_p}"})
    s.bad_bodies("POST", leave, header=CAROL)
    s.http("POST", leave, header=CAROL, body={"participant_id": "nope"})
    s.http("POST", leave, header=CAROL, body={"participant_id": "${a_p}"})
    s.http("POST", leave, header=CAROL, body={"participant_id": "${c_p}"})
    s.http("POST", leave, header=CAROL, body={"participant_id": "${c_p}"})
    s.http("POST", CALLS + "/" + MISSING + "/leave", body={"participant_id": "${a_p}"})
    s.http("POST", leave, header=MEMBER, body={"participant_id": "${b3_p}"})
    s.http("GET", CALLS)
    s.http("POST", leave, body={"participant_id": "${a_p}"})
    s.http("GET", CALLS)
    s.http("GET", WS + "/chat/conversations/" + general + "/messages?limit=3")
    s.join(general, "owner-tab", call_id="${a_call}")

    # A DM call rings the member, who declines it; the 1:1 call ends as missed.
    dm = "${dm}"
    s.join(dm, "owner-tab", prefix="d")
    s.http("GET", CALLS, header=MEMBER)
    decline = CALLS + "/${d_call}/decline"
    s.no_session("POST", decline)
    s.http("POST", CALLS + "/" + MISSING + "/decline", header=MEMBER)
    s.http("POST", decline, header=CAROL)
    s.http("POST", decline, header=MEMBER)
    s.http("POST", decline, header=MEMBER)
    s.http("GET", CALLS)
    s.http("GET", WS + "/chat/conversations/" + dm + "/messages?limit=3")

    # The ring decline token of an Android ring: every refusal (each side's token is made under its own call id).
    ring = "/api/v1/call-rings/{}/decline"
    s.join(dm, "owner-tab", prefix="r")
    s.bad_bodies("POST", ring.format("${r_call}"), header=NOBODY)
    for path, body in ((ring.format("${r_call}"), {"user_id": "${member_id}", "token": "not-the-token"}),
                       (ring.format("${r_call}"), {"user_id": "${member_id}", "token": ""}),
                       (ring.format("${r_call}"), {"user_id": "nope", "token": "x"}),
                       (ring.format("${r_call}"), {"user_id": "${member_id}"}),
                       (ring.format(MISSING), {"user_id": "${member_id}", "token": "x"}),
                       (ring.format("nope"), {"user_id": "${member_id}", "token": "x"})):
        s.http("POST", path, header=None, body=body)
        s.http("POST", path, header=NOBODY, body=body)
    s.http("GET", CALLS, header=MEMBER)
    # The member answers: the ring stops.
    s.join(dm, "member-tab", header=MEMBER, prefix="ra")
    s.http("GET", CALLS)
    s.http("POST", CALLS + "/${r_call}/decline", header=MEMBER)
    s.http("POST", CALLS + "/${r_call}/leave", header=MEMBER, body={"participant_id": "${ra_p}"})
    s.http("POST", CALLS + "/${r_call}/leave", body={"participant_id": "${r_p}"})

    # With calls turned off in the member's preferences, a DM call still opens; nothing rings.
    s.http("PUT", PREFS, header=MEMBER, body={**PREFS_ON, "calls": False})
    s.join(dm, "owner-tab", prefix="q")
    s.http("GET", CALLS, header=MEMBER)
    s.http("POST", CALLS + "/${q_call}/leave", body={"participant_id": "${q_p}"})
    s.http("GET", CALLS)
    return s


def sfu():
    s = Scenario("calls-sfu", "Hand-written: Relay calls on the SFU: start, the SFU's answer, candidates, every "
                              "error, the move past the P2P limit, and leave")
    with open(OFFER) as f:
        offer = json.dumps(json.load(f))
    general = "${general}"
    s.http("GET", ADMIN)
    # A peer-to-peer call refuses SFU signals.
    s.enable(route="p2p", p2p_limit=2, max_people=4)
    s.join(general, "owner-tab", prefix="p")
    s.http("POST", CALLS + "/${p_call}/sfu", body={"from": "${p_p}", "kind": "description", "payload": offer})
    # Past the P2P limit the call moves to the SFU.
    s.join(general, "member-tab", header=MEMBER, prefix="pm")
    s.join(general, "carol-tab", header=CAROL, prefix="pc")
    s.http("GET", CALLS)
    s.http("POST", CALLS + "/${p_call}/sfu", header=CAROL,
           body={"from": "${pc_p}", "kind": "description", "payload": offer})
    s.http("GET", CALLS)
    for who, p in ((CAROL, "pc"), (MEMBER, "pm"), (OWNER, "p")):
        s.http("POST", CALLS + "/${p_call}/leave", header=who, body={"participant_id": "${" + p + "_p}"})

    # Relay: every call starts on the SFU. The devices read the SFU's messages on their live sockets, as the apps do
    # (each side's SFU answers in its own time; replay with --frame-wait 5s).
    s.enable(route="relay", p2p_limit=4, max_people=3)
    s.http("GET", ADMIN)
    # A new socket gets hello and resync; a call's start sends its chat row and the call.
    s.ws("ws_open", "owner", path=WS + "/live", header=dict(OWNER, origin=ORIGIN))
    s.recv("owner", 2)
    s.join(general, "owner-tab", prefix="a")
    s.recv("owner", 2)
    sfu = CALLS + "/${a_call}/sfu"
    s.no_session("POST", sfu, body={"from": "${a_p}", "kind": "description", "payload": offer})
    s.bad_bodies("POST", sfu)
    s.http("POST", sfu, body={"from": "${a_p}", "kind": "description", "payload": offer})
    s.recv("owner")  # the SFU's answer
    s.http("GET", CALLS)
    s.http("POST", CALLS + "/${a_call}/participants/${a_p}/heartbeat")
    s.http("GET", CALLS + "/${a_call}/signals?participant_id=${a_p}")
    candidate = json.dumps({"candidate": "candidate:1 1 udp 2130706431 192.0.2.1 50000 typ host",
                            "sdpMid": "0", "sdpMLineIndex": 0})
    s.http("POST", sfu, body={"from": "${a_p}", "kind": "candidate", "payload": candidate})
    for body in ({"from": "${a_p}", "kind": "hello", "payload": "{}"},
                 {"from": "${a_p}", "kind": "description", "payload": "x" * 600000},
                 {"from": "${a_p}", "kind": "description"},
                 {"from": MISSING, "kind": "candidate", "payload": candidate},
                 {"from": "nope", "kind": "candidate", "payload": candidate}):
        s.http("POST", sfu, body=body)
    s.http("POST", CALLS + "/" + MISSING + "/sfu", body={"from": "${a_p}", "kind": "candidate", "payload": candidate})
    s.http("POST", sfu, header=OUTSIDER, body={"from": "${a_p}", "kind": "candidate", "payload": candidate})
    # The member comes online and joins, then offers and gets its answer. No device connects (no ICE), so the SFU
    # offers nobody the others' tracks: a device's tracks reach the others once its connection is up.
    s.ws("ws_open", "member", path=WS + "/live", header=dict(MEMBER, origin=ORIGIN))
    s.recv("member", 2)
    s.recv("owner")  # the member's presence
    s.join(general, "member-tab", header=MEMBER, prefix="b")
    s.recv("owner")
    s.recv("member")
    s.http("POST", sfu, header=MEMBER, body={"from": "${a_p}", "kind": "candidate", "payload": candidate})
    s.http("POST", sfu, header=MEMBER, body={"from": "${b_p}", "kind": "description", "payload": offer})
    s.recv("member")
    s.http("GET", CALLS + "/${a_call}/signals?participant_id=${b_p}", header=MEMBER)
    # Carol fills the call (max_people 3); the owner's phone replaces the owner's tab.
    s.join(general, "carol-tab", header=CAROL, prefix="c")
    s.recv("owner")
    s.recv("member")
    s.http("GET", CALLS, header=CAROL)
    s.join(general, "outsider-tab", header=OUTSIDER)
    s.join(general, "owner-phone", header=OWNER, prefix="a2")
    s.recv("owner", 2)  # the call, and call.replaced for the tab
    s.recv("member")
    s.http("GET", CALLS)
    s.http("POST", sfu, body={"from": "${a_p}", "kind": "description", "payload": offer})
    # The phone offers; the member turns its camera and share on (flags only: the SFU follows the SDP).
    s.http("POST", sfu, body={"from": "${a2_p}", "kind": "description", "payload": offer})
    s.recv("owner")
    s.http("PATCH", CALLS + "/${a_call}/participants/${b_p}", header=MEMBER, body={"screen": True, "camera": True})
    s.recv("owner")
    s.recv("member")
    s.http("GET", CALLS + "/${a_call}/signals?participant_id=${a2_p}")
    for who, p in ((CAROL, "c"), (MEMBER, "b"), (OWNER, "a2")):
        s.http("POST", CALLS + "/${a_call}/leave", header=who, body={"participant_id": "${" + p + "_p}"})
    s.http("POST", sfu, body={"from": "${a2_p}", "kind": "description", "payload": offer})
    s.http("GET", CALLS)
    s.ws("ws_close", "owner")
    s.ws("ws_close", "member")
    return s


def voip():
    s = Scenario("calls-voip", "Hand-written: VoIP phones (iPhone CallKit) and the calls notification preference, "
                               "with every error")
    s.no_session("POST", VOIP, body={"token": "AB" * 32, "environment": "production", "label": "iPhone"})
    s.bad_bodies("POST", VOIP)
    for body in ({"token": "AB" * 32, "environment": "production", "label": "iPhone · iOS 26.1"},
                 {"token": "AB" * 32, "environment": "sandbox", "label": "iPhone again"},
                 {"token": "cd" * 32, "environment": "sandbox", "label": "Other iPhone"},
                 {"token": "zz", "environment": "production", "label": "iPhone"},
                 {"token": "AB" * 32, "environment": "testflight", "label": "iPhone"},
                 {"token": "AB" * 32, "environment": "production"},
                 {"token": "AB" * 32, "environment": "production", "label": "x" * 300},
                 {"token": "", "environment": "production", "label": "iPhone"}):
        s.http("POST", VOIP, body=body)
    s.http("POST", VOIP, header=MEMBER, body={"token": "AB" * 32, "environment": "production", "label": "Moved"},
           capture={"voip": "/id"})
    s.http("GET", "/api/v1/push/apns")
    s.http("GET", "/api/v1/push/apns", header=MEMBER)
    s.no_session("DELETE", VOIP + "/${voip}")
    s.http("DELETE", VOIP + "/${voip}")
    s.http("DELETE", VOIP + "/nope", header=MEMBER)
    s.http("DELETE", VOIP + "/" + MISSING, header=MEMBER)
    s.http("DELETE", VOIP + "/${voip}", header=MEMBER)
    s.http("DELETE", VOIP + "/${voip}", header=MEMBER)
    s.http("GET", "/api/v1/push/apns", header=MEMBER)

    s.no_session("GET", PREFS)
    s.http("GET", PREFS)
    s.http("PUT", PREFS, body={**PREFS_ON, "calls": False})
    s.http("GET", PREFS)
    s.http("PUT", PREFS, body=PREFS_ON)
    s.http("GET", PREFS)
    s.http("PUT", PREFS, body={**PREFS_ON, "calls": None})
    s.http("PUT", PREFS, body={**PREFS_ON, "calls": "no"})
    s.http("PUT", PREFS, body={**PREFS_ON, "calls": True})
    s.http("GET", PREFS)
    return s


def main():
    directory = sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__))
    for scenario in (admin(), p2p(), sfu(), voip()):
        scenario.write(directory)
        print(scenario.name, len(scenario.steps), "steps")


if __name__ == "__main__":
    main()
