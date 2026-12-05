#!/usr/bin/env python3
"""Writes the hand-written D6 scenarios: chat conversations, messages, read state and the live socket.

Base: d6-prep.sh (sqlite or pg); its vars include ws, member_id, epoch, seq0 and the tokens. Each scenario makes the
channels it writes to, so the scenarios replay on any copy of the base.

    python3 d6-scenarios.py DIR     # writes DIR/d6-chat-conversations.json, d6-chat-messages.json,
                                    # d6-chat-state.json, d6-chat-live.json
"""
import json
import os
import sys

OWNER = {"authorization": "Bearer ${tok_owner}"}
MEMBER = {"authorization": "Bearer ${tok_member}"}
ADMIN = {"authorization": "Bearer ${tok_admin}"}
GUEST = {"authorization": "Bearer ${tok_guest}"}
OUTSIDER = {"authorization": "Bearer ${tok_outsider}"}
ADMIN_ID = "01a23dc1-0000-7000-8000-00000000d6a1"
GUEST_ID = "01a23dc1-0000-7000-8000-00000000d6a2"
OUTSIDER_ID = "01a23dc1-0000-7000-8000-00000000d6a3"
MISSING = "01a23dc1-0000-7000-8000-0000000c0ffe"  # a UUIDv7 no row has
UPPER = "01A23DC1-0000-7000-8000-0000000C0FFE"  # not canonical
V4 = "6f1c0c56-3b8f-4b8e-9a43-0a6e2b0b6b2e"  # not a UUIDv7
WS = "/api/v1/workspaces/${ws}"
CHAT = WS + "/chat"
ORIGIN = "http://127.0.0.1:8888"
# No session: a browser request with an Origin, so a write gets past the platform's origin check to the route.
NOBODY = {"origin": ORIGIN}


class Scenario:
    def __init__(self, name, description):
        self.name, self.description, self.steps, self.nonce = name, description, [], 0

    def http(self, method, path, header=OWNER, body=None, capture=None, text=None, name=None):
        step = {"kind": "http", "method": method, "path": path}
        if name:
            step["name"] = name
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

    def roles(self, method, path, body=None, who=(MEMBER, ADMIN, GUEST, OUTSIDER, None)):
        for header in who:
            self.http(method, path, header=NOBODY if header is None else header, body=body)

    def bad_ids(self, method, rest, body=None, header=OWNER):
        """The route with a bad, a missing and a non-canonical workspace id, without a session (with and without an
        Origin), and for an outsider."""
        for workspace in ("nope", MISSING, UPPER, V4):
            self.http(method, "/api/v1/workspaces/" + workspace + "/chat" + rest, header=header, body=body)
        self.http(method, CHAT + rest, header=NOBODY, body=body)
        self.http(method, CHAT + rest, header=None, body=body)
        self.http(method, CHAT + rest, header=OUTSIDER, body=body)

    def bad_bodies(self, method, path, header=OWNER):
        self.http(method, path, header=header, text="{")
        self.http(method, path, header=header, text="[]")
        self.http(method, path, header=header, text="null")
        self.http(method, path, header=header, body={"unknown_field": 1})
        # A body without a JSON content type.
        self.steps.append({"kind": "http", "method": method, "path": path, "header": dict(header), "text": "{}"})

    def send(self, conversation, body, header=OWNER, capture=None, **extra):
        self.nonce += 1
        request = {"body": body, "nonce": "d6-%d" % self.nonce}
        request.update(extra)
        self.http("POST", CHAT + "/conversations/${%s}/messages" % conversation, header=header, body=request,
                  capture=capture)

    def ws(self, kind, conn, **fields):
        step = {"kind": kind, "conn": conn}
        step.update(fields)
        self.steps.append(step)

    def write(self, directory):
        scenario = {"version": 1, "name": self.name, "description": self.description, "origin": ORIGIN,
                    "steps": self.steps}
        with open(os.path.join(directory, self.name + ".json"), "w") as out:
            json.dump(scenario, out, indent=1, ensure_ascii=False)
            out.write("\n")


def conversations():
    s = Scenario("d6-chat-conversations",
                 "Hand-written: chat channels, DMs, members and categories, with every error and role. "
                 "Base: d6-prep.sh.")
    s.roles("GET", CHAT + "/conversations", who=(OWNER, MEMBER, ADMIN, GUEST, OUTSIDER, None))
    s.bad_ids("GET", "/conversations")
    s.http("GET", CHAT + "/conversations", capture={"general": "/0/id"})
    # Create: errors first.
    s.bad_bodies("POST", CHAT + "/conversations")
    s.bad_ids("POST", "/conversations", body={"name": "x", "kind": "public"})
    for body in ({"kind": "public"}, {"name": "x"}, {"name": "x", "kind": "dm"}, {"name": "x", "kind": "secret"},
                 {"name": "", "kind": "public"}, {"name": "   ", "kind": "public"}, {"name": "x" * 81, "kind": "public"},
                 {"name": "x", "kind": "public", "topic": "t" * 251}, {"name": "general", "kind": "public"},
                 {"name": "x", "kind": "public", "category_id": "nope"},
                 {"name": "x", "kind": "public", "category_id": MISSING},
                 {"name": "x", "kind": "private", "member_ids": ["nope"]},
                 {"name": "x", "kind": "private", "member_ids": [OUTSIDER_ID]},
                 {"name": "x", "kind": "private", "member_ids": [None]},
                 {"name": "x", "kind": "public", "member_ids": [GUEST_ID]},
                 {"name": "x", "kind": "public", "member_ids": "nope"},
                 {"name": 5, "kind": "public"}):
        s.http("POST", CHAT + "/conversations", body=body)
    s.http("POST", CHAT + "/conversations", header=GUEST, body={"name": "by-guest", "kind": "private"})
    # Create: a public and a private channel; names are cleaned.
    s.http("POST", CHAT + "/conversations", body={"name": "  D6 Public Ünïcode  ", "kind": "public", "topic": " a topic "},
           capture={"pub": "/result/id"})
    s.http("POST", CHAT + "/conversations", header=MEMBER,
           body={"name": "d6-private", "kind": "private", "member_ids": [ADMIN_ID, GUEST_ID, "${member_id}"]},
           capture={"priv": "/result/id"})
    s.http("POST", CHAT + "/conversations", body={"name": "d6 public ünïcode", "kind": "public"})
    s.roles("GET", CHAT + "/conversations", who=(OWNER, MEMBER, ADMIN, GUEST))
    # Update.
    pub = CHAT + "/conversations/${pub}"
    priv = CHAT + "/conversations/${priv}"
    s.bad_bodies("PATCH", pub)
    s.bad_ids("PATCH", "/conversations/${pub}", body={"topic": "x"})
    for path in (CHAT + "/conversations/nope", CHAT + "/conversations/" + MISSING, CHAT + "/conversations/" + UPPER):
        s.http("PATCH", path, body={"topic": "x"})
    s.http("PATCH", pub, body={"name": "d6-renamed", "topic": "new topic"})
    s.http("PATCH", pub, body={"name": "general"})
    s.http("PATCH", pub, body={"kind": "dm"})
    s.http("PATCH", pub, body={"topic": None})
    s.http("PATCH", pub, body={"category_id": None})
    s.http("PATCH", pub, body={"category_id": "nope"})
    s.http("PATCH", pub, body={"category_id": MISSING})
    s.http("PATCH", pub, header=MEMBER, body={"topic": "member topic"})
    s.http("PATCH", pub, header=GUEST, body={"topic": "guest topic"})
    s.http("PATCH", priv, body={"topic": "owner on private"})
    s.http("PATCH", priv, header=MEMBER, body={"topic": "creator topic"})
    s.http("PATCH", priv, header=MEMBER, body={"kind": "public"})
    s.http("PATCH", CHAT + "/conversations/${general}", body={"kind": "private"})
    s.http("PATCH", CHAT + "/conversations/${general}", body={"name": "general-renamed"})
    # Join and leave.
    for action in ("join", "leave", "archive"):
        s.bad_ids("POST", "/conversations/${pub}/" + action)
        s.http("POST", CHAT + "/conversations/nope/" + action)
        s.http("POST", CHAT + "/conversations/" + MISSING + "/" + action)
    s.roles("POST", pub + "/join", who=(OWNER, MEMBER, GUEST))
    s.http("POST", priv + "/join")
    s.http("POST", pub + "/leave", header=MEMBER)
    s.http("POST", CHAT + "/conversations/${general}/leave", header=MEMBER)
    s.http("POST", priv + "/leave", header=GUEST)
    s.http("POST", priv + "/leave", header=GUEST)
    s.http("POST", priv + "/join", header=GUEST)
    # Members.
    s.bad_bodies("POST", priv + "/members", header=MEMBER)
    s.bad_ids("POST", "/conversations/${priv}/members", body={"user_ids": [GUEST_ID]})
    for body in ({"user_ids": []}, {"user_ids": ["nope"]}, {"user_ids": [OUTSIDER_ID]}, {"user_ids": [MISSING]},
                 {"user_ids": [GUEST_ID]}, {"user_ids": [GUEST_ID, GUEST_ID]}, {}):
        s.http("POST", priv + "/members", header=MEMBER, body=body)
    s.http("POST", priv + "/members", header=ADMIN, body={"user_ids": [GUEST_ID]})
    s.http("POST", pub + "/members", body={"user_ids": ["${member_id}"]})
    s.http("POST", pub + "/members", body={"user_ids": [GUEST_ID]})
    s.http("DELETE", priv + "/members/" + GUEST_ID, header=GUEST)
    s.http("DELETE", priv + "/members/" + GUEST_ID, header=MEMBER)
    s.http("DELETE", priv + "/members/" + GUEST_ID, header=MEMBER)
    s.http("DELETE", priv + "/members/nope", header=MEMBER)
    s.http("DELETE", priv + "/members/" + MISSING, header=MEMBER)
    s.http("DELETE", priv + "/members/${member_id}", header=ADMIN)
    s.http("DELETE", pub + "/members/${member_id}")
    s.http("DELETE", CHAT + "/conversations/nope/members/" + GUEST_ID)
    s.bad_ids("DELETE", "/conversations/${priv}/members/" + GUEST_ID)
    # DMs.
    s.bad_bodies("POST", CHAT + "/dms")
    s.bad_ids("POST", "/dms", body={"user_ids": ["${member_id}"]})
    for body in ({"user_ids": []}, {"user_ids": ["nope"]}, {"user_ids": [OUTSIDER_ID]}, {"user_ids": [MISSING]},
                 {"user_ids": ["${member_id}"]}, {"user_ids": ["${member_id}", ADMIN_ID]},
                 {"user_ids": [ADMIN_ID, "${member_id}", ADMIN_ID]}, {"user_ids": [GUEST_ID]}):
        s.http("POST", CHAT + "/dms", body=body)
    s.http("POST", CHAT + "/dms", header=GUEST, body={"user_ids": ["${member_id}"]})
    s.http("POST", CHAT + "/dms", header=GUEST, body={"user_ids": [ADMIN_ID]})
    s.http("POST", CHAT + "/dms", header=GUEST, body={"user_ids": []})
    s.http("POST", CHAT + "/dms", header=MEMBER, body={"user_ids": []}, capture={"notes": "/result/id"})
    s.http("POST", CHAT + "/conversations/${notes}/leave", header=MEMBER)
    s.http("PATCH", CHAT + "/conversations/${notes}", header=MEMBER, body={"topic": "x"})
    s.http("POST", CHAT + "/conversations/${notes}/archive", header=MEMBER)
    s.http("POST", CHAT + "/conversations/${notes}/members", header=MEMBER, body={"user_ids": [ADMIN_ID]})
    # Categories.
    s.roles("GET", CHAT + "/categories", who=(OWNER, MEMBER, GUEST, OUTSIDER, None))
    s.bad_ids("GET", "/categories")
    s.bad_bodies("POST", CHAT + "/categories")
    s.bad_ids("POST", "/categories", body={"name": "x"})
    for body in ({"name": ""}, {"name": "  "}, {"name": "c" * 81}, {"name": None}, {}):
        s.http("POST", CHAT + "/categories", body=body)
    s.http("POST", CHAT + "/categories", header=MEMBER, body={"name": "member category"})
    s.http("POST", CHAT + "/categories", header=GUEST, body={"name": "guest category"})
    s.http("POST", CHAT + "/categories", body={"name": " Projects "}, capture={"cat1": "/result/id"})
    s.http("POST", CHAT + "/categories", header=ADMIN, body={"name": "Teams"}, capture={"cat2": "/result/id"})
    s.http("POST", CHAT + "/categories", body={"name": "projects"})
    cat1 = CHAT + "/categories/${cat1}"
    s.bad_bodies("PATCH", cat1)
    s.bad_ids("PATCH", "/categories/${cat1}", body={"name": "x"})
    s.http("PATCH", cat1, body={"name": "Teams"})
    s.http("PATCH", cat1, body={"name": "Work"})
    s.http("PATCH", cat1, header=MEMBER, body={"name": "Nope"})
    s.http("PATCH", CHAT + "/categories/nope", body={"name": "x"})
    s.http("PATCH", CHAT + "/categories/" + MISSING, body={"name": "x"})
    # Move and place.
    s.bad_bodies("POST", CHAT + "/move")
    s.bad_ids("POST", "/move", body={"category_id": "${cat1}", "before_id": None})
    for body in ({"category_id": "${cat2}", "before_id": "${cat1}"}, {"category_id": "${cat2}", "before_id": None},
                 {"category_id": "${cat2}"}, {"category_id": "${cat2}", "before_id": "${cat2}"},
                 {"category_id": "nope", "before_id": None}, {"category_id": MISSING, "before_id": None},
                 {"category_id": "${cat1}", "before_id": MISSING}):
        s.http("POST", CHAT + "/move", body=body)
    s.http("POST", CHAT + "/move", header=MEMBER, body={"category_id": "${cat1}", "before_id": None})
    s.http("GET", CHAT + "/categories")
    s.bad_bodies("POST", pub + "/place")
    s.bad_ids("POST", "/conversations/${pub}/place", body={"category_id": None, "before_id": None})
    for body in ({"category_id": "${cat1}", "before_id": None}, {"category_id": "${cat1}"},
                 {"category_id": None, "before_id": "${general}"}, {"category_id": "${cat2}", "before_id": "${general}"},
                 {"category_id": "nope"}, {"category_id": MISSING}, {"category_id": "${cat1}", "before_id": "${pub}"}):
        s.http("POST", pub + "/place", body=body)
    s.http("POST", priv + "/place", body={"category_id": "${cat2}"})
    s.http("POST", priv + "/place", header=MEMBER, body={"category_id": "${cat2}"})
    s.http("POST", CHAT + "/conversations/${notes}/place", header=MEMBER, body={"category_id": None})
    s.http("POST", CHAT + "/conversations/nope/place", body={"category_id": None})
    s.http("PATCH", priv, header=MEMBER, body={"category_id": "${cat1}"})
    s.http("GET", CHAT + "/conversations")
    s.http("DELETE", cat1, header=MEMBER)
    s.http("DELETE", CHAT + "/categories/nope")
    s.http("DELETE", CHAT + "/categories/" + MISSING)
    s.bad_ids("DELETE", "/categories/${cat1}")
    s.http("DELETE", cat1)
    s.http("DELETE", cat1)
    s.http("GET", CHAT + "/conversations")
    # Archive last: an archived channel refuses writes.
    s.http("POST", pub + "/archive", header=MEMBER)
    s.http("POST", pub + "/archive", header=GUEST)
    s.http("POST", CHAT + "/conversations/${general}/archive")
    s.http("POST", pub + "/archive")
    s.http("POST", pub + "/archive")
    s.http("POST", pub + "/join", header=MEMBER)
    s.http("PATCH", pub, body={"topic": "after archive"})
    s.http("POST", pub + "/members", body={"user_ids": ["${member_id}"]})
    s.http("POST", CHAT + "/conversations", body={"name": "d6-renamed", "kind": "public"})
    s.roles("GET", CHAT + "/conversations", who=(OWNER, MEMBER, GUEST))
    return s


def messages():
    s = Scenario("d6-chat-messages",
                 "Hand-written: chat messages, threads, reactions, pins, forwards and search, with every error and "
                 "role. Base: d6-prep.sh.")
    s.http("POST", CHAT + "/conversations", body={"name": "d6-messages", "kind": "public"}, capture={"pub": "/result/id"})
    s.http("POST", CHAT + "/conversations", body={"name": "d6-secret", "kind": "private", "member_ids": [GUEST_ID]},
           capture={"priv": "/result/id"})
    s.http("POST", CHAT + "/dms", body={"user_ids": ["${member_id}"]}, capture={"dm": "/result/id"})
    pub_messages = CHAT + "/conversations/${pub}/messages"
    # Send: errors.
    s.bad_bodies("POST", pub_messages)
    s.bad_ids("POST", "/conversations/${pub}/messages", body={"body": "x", "nonce": "bad-ids"})
    for body in ({"body": "x"}, {"nonce": "n"}, {"body": "", "nonce": "empty"}, {"body": "  \n ", "nonce": "blank"},
                 {"body": "x", "nonce": ""}, {"body": "x", "nonce": "n" * 65},
                 {"body": "x" * 40001, "nonce": "long"},
                 {"body": "x", "nonce": "tr", "thread_root_id": "nope"},
                 {"body": "x", "nonce": "tr2", "thread_root_id": MISSING},
                 {"body": "x", "nonce": "rt", "reply_to_id": "nope"},
                 {"body": "x", "nonce": "rt2", "reply_to_id": MISSING},
                 {"body": "x", "nonce": "f", "file_ids": ["nope"]},
                 {"body": "x", "nonce": "f2", "file_ids": [MISSING]},
                 {"body": "x", "nonce": "f3", "file_ids": [None]},
                 {"body": "x", "nonce": "st", "sticker_id": "nope"},
                 {"body": "x", "nonce": "st2", "sticker_id": MISSING},
                 {"body": "x", "nonce": "aic", "also_in_channel": True},
                 {"body": 5, "nonce": "num"}):
        s.http("POST", pub_messages, body=body)
    for conversation in ("nope", MISSING, UPPER):
        s.http("POST", CHAT + "/conversations/" + conversation + "/messages", body={"body": "x", "nonce": "c"})
    s.send("priv", "member cannot", header=MEMBER)
    s.send("dm", "admin cannot", header=ADMIN)
    s.send("pub", "guest cannot", header=GUEST)
    # Send: messages, a repeated nonce, mentions, a thread, a quote.
    s.send("pub", "  \n\nFirst **message**\n\n  ", capture={"m1": "/result/id"})
    s.http("POST", pub_messages, body={"body": "repeat", "nonce": "d6-%d" % s.nonce})
    s.send("pub", "hello @[Member](user:${member_id}) and @channel", capture={"m2": "/result/id"})
    s.send("pub", "@here anyone?", header=MEMBER, capture={"m3": "/result/id"})
    s.send("pub", "a reply", header=MEMBER, thread_root_id="${m1}", capture={"r1": "/result/id"})
    s.send("pub", "reply also in channel", thread_root_id="${m1}", also_in_channel=True, capture={"r2": "/result/id"})
    s.send("pub", "reply to reply", thread_root_id="${r1}")
    s.send("pub", "quoting", reply_to_id="${m2}", capture={"q1": "/result/id"})
    s.send("pub", "quoting in thread", thread_root_id="${m1}", reply_to_id="${r1}")
    s.send("priv", "secret", capture={"p1": "/result/id"})
    s.send("pub", "quote from another conversation", reply_to_id="${p1}")
    s.send("dm", "a dm", capture={"d1": "/result/id"})
    s.send("dm", "dm answer", header=MEMBER)
    s.send("priv", "guest writes", header=GUEST)
    for i in range(6):
        s.send("pub", "filler %d" % i, header=MEMBER if i % 2 else OWNER)
    # List: cursors and errors.
    s.roles("GET", pub_messages, who=(OWNER, MEMBER, ADMIN, GUEST, OUTSIDER, None))
    s.roles("GET", CHAT + "/conversations/${priv}/messages", who=(OWNER, MEMBER, GUEST))
    s.bad_ids("GET", "/conversations/${pub}/messages")
    for query in ("?limit=3", "?limit=1", "?limit=0", "?limit=101", "?limit=-1", "?limit=x", "?before=${m3}&limit=2",
                  "?after=${m1}&limit=2", "?around=${m3}&limit=3", "?around=${m3}", "?before=${m3}&after=${m1}",
                  "?before=nope", "?after=" + MISSING, "?around=" + MISSING, "?before=${r1}", "?unknown=1",
                  "?limit=1&limit=2", "?before="):
        s.http("GET", pub_messages + query)
    for conversation in ("nope", MISSING):
        s.http("GET", CHAT + "/conversations/" + conversation + "/messages")
    # Threads.
    thread = CHAT + "/threads/${m1}"
    s.roles("GET", thread, who=(OWNER, MEMBER, GUEST, OUTSIDER, None))
    s.bad_ids("GET", "/threads/${m1}")
    for query in ("?limit=1", "?after=${r1}", "?before=${r2}&limit=1", "?around=${r2}&limit=2", "?before=x",
                  "?before=${r1}&around=${r1}"):
        s.http("GET", thread + query)
    for root in ("nope", MISSING, "${r1}", "${p1}"):
        s.http("GET", CHAT + "/threads/" + root)
    s.http("GET", CHAT + "/threads/${p1}", header=MEMBER)
    s.roles("GET", CHAT + "/conversations/${pub}/threads", who=(OWNER, MEMBER, GUEST, None))
    s.http("GET", CHAT + "/conversations/nope/threads")
    s.http("GET", CHAT + "/conversations/" + MISSING + "/threads")
    s.roles("GET", CHAT + "/threads", who=(OWNER, MEMBER, ADMIN, GUEST, OUTSIDER, None))
    s.roles("GET", CHAT + "/unread-threads", who=(OWNER, MEMBER, ADMIN, GUEST, OUTSIDER, None))
    s.bad_ids("GET", "/threads")
    s.bad_ids("GET", "/unread-threads")
    # Edit.
    m1 = CHAT + "/messages/${m1}"
    s.bad_bodies("PATCH", m1)
    s.bad_ids("PATCH", "/messages/${m1}", body={"body": "x"})
    for body in ({"body": ""}, {"body": "x" * 40001}, {}, {"body": None}):
        s.http("PATCH", m1, body=body)
    s.http("PATCH", m1, body={"body": "  edited **first**  \n"})
    s.http("PATCH", m1, header=MEMBER, body={"body": "not mine"})
    s.http("PATCH", m1, header=ADMIN, body={"body": "admin edits"})
    s.http("PATCH", CHAT + "/messages/${m3}", header=MEMBER, body={"body": "@[Owner](user:${member_id}) edited"})
    for message in ("nope", MISSING, "${p1}"):
        s.http("PATCH", CHAT + "/messages/" + message, header=MEMBER, body={"body": "x"})
    # Reactions.
    for emoji in ("%F0%9F%91%8D", "%F0%9F%8E%89", ":custom:", "a", "x" * 65, "%20"):
        s.http("PUT", m1 + "/reactions/" + emoji)
    s.http("PUT", m1 + "/reactions/%F0%9F%91%8D")
    s.http("PUT", m1 + "/reactions/%F0%9F%91%8D", header=MEMBER)
    s.http("PUT", m1 + "/reactions/%F0%9F%91%8D", header=GUEST)
    s.http("PUT", m1 + "/reactions/%F0%9F%91%8D", header=NOBODY)
    s.http("PUT", CHAT + "/messages/${p1}/reactions/%F0%9F%91%8D", header=MEMBER)
    s.http("PUT", CHAT + "/messages/${p1}/reactions/%F0%9F%91%8D", header=GUEST)
    s.http("PUT", CHAT + "/messages/nope/reactions/x")
    s.http("PUT", CHAT + "/messages/" + MISSING + "/reactions/x")
    s.bad_ids("PUT", "/messages/${m1}/reactions/x")
    s.http("DELETE", m1 + "/reactions/%F0%9F%8E%89")
    s.http("DELETE", m1 + "/reactions/%F0%9F%8E%89")
    s.http("DELETE", m1 + "/reactions/never")
    s.http("DELETE", m1 + "/reactions/%F0%9F%91%8D", header=MEMBER)
    s.http("DELETE", CHAT + "/messages/nope/reactions/x")
    s.bad_ids("DELETE", "/messages/${m1}/reactions/x")
    # Pins.
    s.bad_bodies("PUT", m1 + "/pin")
    s.bad_ids("PUT", "/messages/${m1}/pin", body={"pinned": True})
    for body in ({}, {"pinned": None}, {"pinned": "yes"}):
        s.http("PUT", m1 + "/pin", body=body)
    s.http("PUT", m1 + "/pin", body={"pinned": True})
    s.http("PUT", m1 + "/pin", body={"pinned": True})
    s.http("PUT", CHAT + "/messages/${m2}/pin", header=MEMBER, body={"pinned": True})
    s.http("PUT", CHAT + "/messages/${r1}/pin", body={"pinned": True})
    s.http("PUT", CHAT + "/messages/${p1}/pin", header=GUEST, body={"pinned": True})
    s.http("PUT", CHAT + "/messages/nope/pin", body={"pinned": True})
    s.roles("GET", CHAT + "/conversations/${pub}/pins", who=(OWNER, MEMBER, GUEST, None))
    s.http("GET", CHAT + "/conversations/nope/pins")
    s.http("PUT", m1 + "/pin", header=MEMBER, body={"pinned": False})
    s.http("PUT", CHAT + "/messages/${m2}/pin", body={"pinned": False})
    s.http("GET", CHAT + "/conversations/${pub}/pins")
    # Forward.
    s.bad_bodies("POST", m1 + "/forward")
    s.bad_ids("POST", "/messages/${m1}/forward", body={"conversation_id": "${dm}", "nonce": "fw"})
    for body in ({"conversation_id": "${dm}"}, {"nonce": "fw"}, {"conversation_id": "nope", "nonce": "fw"},
                 {"conversation_id": MISSING, "nonce": "fw"}, {"conversation_id": "${dm}", "nonce": ""},
                 {"conversation_id": "${priv}", "nonce": "fw-priv"}):
        s.http("POST", CHAT + "/messages/${m2}/forward", header=MEMBER, body=body)
    s.http("POST", CHAT + "/messages/${m2}/forward", header=MEMBER, body={"conversation_id": "${dm}", "nonce": "fw1"},
           capture={"f1": "/result/id"})
    s.http("POST", CHAT + "/messages/${m2}/forward", header=MEMBER, body={"conversation_id": "${dm}", "nonce": "fw1"})
    s.http("POST", CHAT + "/messages/${f1}/forward", body={"conversation_id": "${pub}", "nonce": "fw2"})
    s.http("POST", CHAT + "/messages/${p1}/forward", header=MEMBER, body={"conversation_id": "${dm}", "nonce": "fw3"})
    s.http("POST", CHAT + "/messages/${p1}/forward", body={"conversation_id": "${priv}", "nonce": "fw4"})
    s.http("POST", CHAT + "/messages/${r1}/forward", body={"conversation_id": "${dm}", "nonce": "fw5"})
    s.http("POST", CHAT + "/messages/nope/forward", body={"conversation_id": "${dm}", "nonce": "fw6"})
    # Search.
    for query in ("?query=message", "?query=filler", "?query=fil", "?query=secret", "?query=", "",
                  "?query=filler&conversation_id=${pub}", "?query=filler&author_id=${member_id}",
                  "?query=filler&has_file=true", "?query=filler&conversation_id=nope", "?query=x&author_id=nope",
                  "?query=x&cursor=nope", "?query=filler&cursor=" + MISSING, "?query=%22quoted%20words%22",
                  "?query=a*%20OR%20b", "?query=%C3%BCn%C3%AFcode", "?query=x&unknown=1", "?has_file=maybe",
                  "?conversation_id=${pub}"):
        s.http("GET", CHAT + "/search" + query)
    for header in (MEMBER, GUEST, OUTSIDER, None):
        s.http("GET", CHAT + "/search?query=secret", header=header)
    s.bad_ids("GET", "/search?query=x")
    # Delete.
    s.http("DELETE", m1, header=MEMBER)
    s.http("DELETE", CHAT + "/messages/${r2}", header=GUEST)
    s.http("DELETE", CHAT + "/messages/${r2}")
    s.http("DELETE", m1)
    s.http("DELETE", m1)
    s.http("DELETE", CHAT + "/messages/${m3}", header=ADMIN)
    s.http("DELETE", CHAT + "/messages/${d1}", header=MEMBER)
    s.http("DELETE", CHAT + "/messages/${p1}")
    s.http("DELETE", CHAT + "/messages/nope")
    s.http("DELETE", CHAT + "/messages/" + MISSING)
    s.bad_ids("DELETE", "/messages/${m2}")
    s.http("GET", pub_messages)
    s.http("GET", thread)
    s.http("GET", CHAT + "/conversations/${pub}/threads")
    s.http("GET", CHAT + "/conversations/${pub}/pins")
    s.http("GET", CHAT + "/search?query=quoting")
    # Archived channel.
    s.http("POST", CHAT + "/conversations/${pub}/archive")
    s.send("pub", "after archive")
    s.http("PUT", CHAT + "/messages/${m2}/reactions/x")
    s.http("PATCH", CHAT + "/messages/${m2}", body={"body": "edit after archive"})
    s.http("PUT", CHAT + "/messages/${m2}/pin", body={"pinned": True})
    s.http("DELETE", CHAT + "/messages/${m2}")
    s.http("GET", pub_messages)
    return s


def state():
    s = Scenario("d6-chat-state",
                 "Hand-written: chat read state, notify levels, favorites, follows, read-all and restore. "
                 "Base: d6-prep.sh.")
    s.http("POST", CHAT + "/conversations", body={"name": "d6-state", "kind": "public"}, capture={"pub": "/result/id"})
    s.http("POST", CHAT + "/conversations", header=MEMBER, body={"name": "d6-state-private", "kind": "private"},
           capture={"priv": "/result/id"})
    s.send("pub", "one", capture={"m1": "/result/id"})
    s.send("pub", "two @[Member](user:${member_id})", capture={"m2": "/result/id"})
    s.send("pub", "@channel three", capture={"m3": "/result/id"})
    s.send("pub", "reply", header=MEMBER, thread_root_id="${m1}", capture={"r1": "/result/id"})
    s.send("pub", "reply two", thread_root_id="${m1}", capture={"r2": "/result/id"})
    s.send("pub", "reply @[Member](user:${member_id})", thread_root_id="${m1}", capture={"r3": "/result/id"})
    s.send("pub", "unfollowed root", capture={"m4": "/result/id"})
    s.send("pub", "reply to the unfollowed root", header=ADMIN, thread_root_id="${m4}")
    s.send("priv", "private", header=MEMBER, capture={"p1": "/result/id"})
    s.roles("GET", CHAT + "/states", who=(OWNER, MEMBER, ADMIN, GUEST, OUTSIDER, None))
    s.bad_ids("GET", "/states")
    s.roles("GET", CHAT + "/threads", who=(OWNER, MEMBER))
    s.roles("GET", CHAT + "/unread-threads", who=(OWNER, MEMBER, ADMIN))
    # State updates.
    path = CHAT + "/conversations/${pub}/state"
    s.bad_bodies("PATCH", path, header=MEMBER)
    s.bad_ids("PATCH", "/conversations/${pub}/state", body={"favorite": True})
    for body in ({"notify": "loud"}, {"notify": None}, {"favorite": None}, {"favorite": "yes"}, {},
                 {"notify": "all"}, {"notify": "muted", "favorite": True}, {"notify": "mentions", "favorite": False}):
        s.http("PATCH", path, header=MEMBER, body=body)
    s.http("PATCH", CHAT + "/conversations/${priv}/state", header=OWNER, body={"favorite": True})
    s.http("PATCH", CHAT + "/conversations/nope/state", body={"favorite": True})
    s.http("PATCH", CHAT + "/conversations/" + MISSING + "/state", body={"favorite": True})
    s.http("PATCH", path, header=GUEST, body={"favorite": True})
    s.http("GET", CHAT + "/states", header=MEMBER)
    # Read and unread.
    s.bad_ids("POST", "/conversations/${pub}/read")
    s.http("POST", CHAT + "/conversations/${pub}/read", header=MEMBER)
    s.http("POST", CHAT + "/conversations/${pub}/read", header=MEMBER)
    s.http("POST", CHAT + "/conversations/${priv}/read")
    s.http("POST", CHAT + "/conversations/nope/read")
    s.http("POST", CHAT + "/conversations/" + MISSING + "/read")
    s.bad_ids("POST", "/messages/${m2}/unread")
    s.http("POST", CHAT + "/messages/${m2}/unread", header=MEMBER)
    s.http("POST", CHAT + "/messages/${m1}/unread", header=MEMBER)
    s.http("POST", CHAT + "/messages/${r2}/unread", header=MEMBER)
    s.http("POST", CHAT + "/messages/${r1}/unread", header=ADMIN)
    s.http("POST", CHAT + "/messages/${p1}/unread")
    s.http("POST", CHAT + "/messages/nope/unread")
    s.http("POST", CHAT + "/messages/" + MISSING + "/unread")
    s.http("GET", CHAT + "/states", header=MEMBER)
    s.http("GET", CHAT + "/unread-threads", header=MEMBER)
    s.http("GET", CHAT + "/unread-threads", header=ADMIN)
    # Threads: read and follow.
    s.bad_ids("POST", "/threads/${m1}/read")
    s.http("POST", CHAT + "/threads/${m1}/read", header=MEMBER)
    s.http("POST", CHAT + "/threads/${m4}/read", header=MEMBER)
    s.http("POST", CHAT + "/threads/${m2}/read", header=MEMBER)
    s.http("POST", CHAT + "/threads/${r1}/read", header=MEMBER)
    s.http("POST", CHAT + "/threads/${p1}/read")
    s.http("POST", CHAT + "/threads/nope/read")
    s.http("POST", CHAT + "/threads/" + MISSING + "/read")
    follow = CHAT + "/threads/${m4}/follow"
    s.bad_bodies("PUT", follow, header=MEMBER)
    s.bad_ids("PUT", "/threads/${m4}/follow", body={"following": True})
    for body in ({}, {"following": None}, {"following": 1}):
        s.http("PUT", follow, header=MEMBER, body=body)
    s.http("PUT", follow, header=MEMBER, body={"following": True})
    s.http("PUT", follow, header=MEMBER, body={"following": True})
    s.http("PUT", CHAT + "/threads/${m1}/follow", header=MEMBER, body={"following": False})
    s.http("PUT", CHAT + "/threads/${m2}/follow", header=MEMBER, body={"following": True})
    s.http("PUT", CHAT + "/threads/${r1}/follow", header=MEMBER, body={"following": True})
    s.http("PUT", CHAT + "/threads/${p1}/follow", body={"following": True})
    s.http("PUT", CHAT + "/threads/nope/follow", body={"following": True})
    s.send("pub", "new reply after follow", header=ADMIN, thread_root_id="${m4}")
    s.send("pub", "new reply after unfollow", header=ADMIN, thread_root_id="${m1}")
    s.roles("GET", CHAT + "/threads", who=(OWNER, MEMBER, ADMIN))
    s.roles("GET", CHAT + "/unread-threads", who=(OWNER, MEMBER, ADMIN))
    # Read all and restore.
    s.bad_ids("POST", "/read-all")
    s.http("POST", CHAT + "/messages/${m1}/unread", header=MEMBER)
    s.http("POST", CHAT + "/read-all", header=MEMBER)
    s.http("POST", CHAT + "/read-all", header=MEMBER)
    s.http("POST", CHAT + "/read-all", header=GUEST)
    s.http("GET", CHAT + "/states", header=MEMBER)
    restore = CHAT + "/read-restore"
    s.bad_bodies("POST", restore, header=MEMBER)
    s.bad_ids("POST", "/read-restore", body={"states": [], "threads": []})
    for body in ({"states": [], "threads": []}, {"states": []}, {"threads": []}, {},
                 {"states": [{"conversation_id": None, "last_read_message_id": None}], "threads": []},
                 {"states": [{"last_read_message_id": None}], "threads": []},
                 {"states": [{"conversation_id": "nope", "last_read_message_id": None}], "threads": []},
                 {"states": [{"conversation_id": "${pub}", "last_read_message_id": "nope"}], "threads": []},
                 {"states": [], "threads": [{"root_id": None, "last_read_reply_id": None}]},
                 {"states": [], "threads": [{"root_id": "nope", "last_read_reply_id": None}]},
                 {"states": [], "threads": [{"root_id": "${m1}", "last_read_reply_id": "nope"}]},
                 {"states": [{"conversation_id": MISSING, "last_read_message_id": None}], "threads": []},
                 {"states": [{"conversation_id": "${pub}", "last_read_message_id": MISSING}], "threads": []},
                 {"states": [{"conversation_id": "${pub}"}], "threads": []},
                 {"states": [{"conversation_id": "${pub}", "last_read_message_id": "${m1}", "x": 1}], "threads": []}):
        s.http("POST", restore, header=MEMBER, body=body)
    s.http("POST", restore, header=MEMBER,
           body={"states": [{"conversation_id": "${pub}", "last_read_message_id": "${m1}"},
                            {"conversation_id": "${priv}", "last_read_message_id": None}],
                 "threads": [{"root_id": "${m4}", "last_read_reply_id": None},
                             {"root_id": "${m1}", "last_read_reply_id": "${r1}"}]})
    s.http("POST", restore, header=OWNER,
           body={"states": [{"conversation_id": "${priv}", "last_read_message_id": None}], "threads": []})
    s.roles("GET", CHAT + "/states", who=(OWNER, MEMBER))
    s.roles("GET", CHAT + "/unread-threads", who=(OWNER, MEMBER))
    s.roles("GET", CHAT + "/threads", who=(OWNER, MEMBER))
    s.http("GET", CHAT + "/conversations", header=MEMBER)
    return s


def live():
    s = Scenario("d6-chat-live",
                 "Hand-written: the live socket: handshake errors, hello, replay or resync, events and their "
                 "recipients, typing, activity and bad frames. Base: d6-prep.sh.")
    live_path = WS + "/live"
    # Handshake errors: HTTP answers before the upgrade.
    for path in ("/api/v1/workspaces/nope/live", "/api/v1/workspaces/" + UPPER + "/live",
                 "/api/v1/workspaces/" + V4 + "/live", "/api/v1/workspaces/0123/live",
                 "/api/v1/workspaces/{" + MISSING + "}/live",
                 live_path + "?after=x", live_path + "?after=1&after=2", live_path + "?after=-1",
                 live_path + "?after=", live_path + "?after=99999999999999999999999",
                 live_path + "?epoch=a&epoch=b"):
        s.http("GET", path)
    s.http("GET", live_path)
    s.http("GET", live_path, header=None)
    # Handshake refusals: an upgrade, then a close.
    s.ws("ws_open", "anon", path=live_path, header={"origin": ORIGIN})
    s.ws("ws_recv", "anon")
    s.ws("ws_close", "anon")
    s.ws("ws_open", "outsider", path=live_path, header=dict(OUTSIDER, origin=ORIGIN))
    s.ws("ws_recv", "outsider")
    s.ws("ws_close", "outsider")
    s.ws("ws_open", "other", path="/api/v1/workspaces/" + MISSING + "/live", header=dict(OWNER, origin=ORIGIN))
    s.ws("ws_recv", "other")
    s.ws("ws_close", "other")
    # Sockets: the owner without a resume, the member with a wrong epoch, the guest resuming from the base.
    s.ws("ws_open", "owner", path=live_path, header=dict(OWNER, origin=ORIGIN))
    s.ws("ws_recv", "owner")
    s.ws("ws_recv", "owner")
    s.ws("ws_open", "member", path=live_path + "?epoch=other&after=${seq0}", header=dict(MEMBER, origin=ORIGIN))
    s.ws("ws_recv", "member")
    s.ws("ws_recv", "member")
    s.ws("ws_open", "guest", path=live_path + "?epoch=${epoch}&after=${seq0}", header=dict(GUEST, origin=ORIGIN))
    s.ws("ws_recv", "guest")
    # Events: a public channel (everyone but the guest), a private one with the guest, a thread.
    s.http("POST", CHAT + "/conversations", body={"name": "d6-live", "kind": "public"}, capture={"pub": "/result/id"})
    for conn in ("owner", "owner", "member", "member"):
        s.ws("ws_recv", conn)
    s.http("POST", CHAT + "/conversations", header=MEMBER,
           body={"name": "d6-live-guest", "kind": "private", "member_ids": [GUEST_ID]}, capture={"priv": "/result/id"})
    for conn in ("member", "member", "guest", "guest"):
        s.ws("ws_recv", conn)
    s.send("pub", "a live message", capture={"m1": "/result/id"})
    for conn in ("owner", "owner", "member", "member"):
        s.ws("ws_recv", conn)
    s.send("priv", "to the guest", header=MEMBER)
    for conn in ("member", "member", "guest", "guest"):
        s.ws("ws_recv", conn)
    # The root's author replies: a reply by someone else would also send the root's author a push "notify"
    # frame, which is the push service's (not ported to Go yet).
    s.send("pub", "a reply", thread_root_id="${m1}")
    for conn in ("owner", "owner", "owner", "member", "member", "member"):
        s.ws("ws_recv", conn)
    s.http("PUT", CHAT + "/messages/${m1}/reactions/%F0%9F%91%8D", header=MEMBER)
    for conn in ("owner", "member"):
        s.ws("ws_recv", conn)
    # Typing and activity.
    s.ws("ws_send", "member", json={"type": "typing", "conversation_id": "${pub}"})
    s.ws("ws_recv", "owner")
    s.ws("ws_recv", "member")
    s.ws("ws_send", "member", json={"type": "typing", "conversation_id": "${pub}", "thread_root_id": "${m1}"})
    s.ws("ws_recv", "owner")
    s.ws("ws_recv", "member")
    s.ws("ws_send", "guest", json={"type": "typing", "conversation_id": "${priv}"})
    s.ws("ws_recv", "member")
    s.ws("ws_recv", "guest")
    s.ws("ws_send", "guest", json={"type": "typing", "conversation_id": "${pub}"})
    s.ws("ws_send", "owner", json={"type": "activity", "idle": True})
    s.ws("ws_recv", "owner")
    s.ws("ws_recv", "member")
    s.ws("ws_send", "owner", json={"type": "activity", "idle": False, "away": True})
    s.ws("ws_recv", "owner")
    s.ws("ws_recv", "member")
    # A reconnect that resumes after the base gets every event since, filtered for its user.
    s.ws("ws_open", "member2", path=live_path + "?epoch=${epoch}&after=${seq0}", header=dict(MEMBER, origin=ORIGIN))
    for _ in range(10):
        s.ws("ws_recv", "member2")
    s.ws("ws_close", "member2")
    # A resume past the newest event is a resync.
    s.ws("ws_open", "member3", path=live_path + "?epoch=${epoch}&after=999999", header=dict(MEMBER, origin=ORIGIN))
    s.ws("ws_recv", "member3")
    s.ws("ws_recv", "member3")
    s.ws("ws_close", "member3")
    # Bad frames close the socket with 4400.
    for conn, frame in (("bad1", {"type": "typing"}), ("bad2", {"type": "other"}),
                        ("bad3", {"type": "activity", "idle": True, "extra": 1}),
                        ("bad4", {"type": "typing", "conversation_id": "nope"}),
                        ("bad5", {"type": "activity", "idle": None})):
        s.ws("ws_open", conn, path=live_path + "?epoch=${epoch}&after=999999", header=dict(ADMIN, origin=ORIGIN))
        s.ws("ws_recv", conn)
        s.ws("ws_recv", conn)
        s.ws("ws_send", conn, json=frame)
        s.ws("ws_recv", conn)
        s.ws("ws_close", conn)
    s.ws("ws_open", "bad6", path=live_path, header=dict(ADMIN, origin=ORIGIN))
    s.ws("ws_recv", "bad6")
    s.ws("ws_recv", "bad6")
    s.ws("ws_send", "bad6", text="not json")
    s.ws("ws_recv", "bad6")
    s.ws("ws_close", "bad6")
    for conn in ("owner", "member", "guest"):
        s.ws("ws_close", conn)
    return s


def main():
    directory = sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__))
    for scenario in (conversations(), messages(), state(), live()):
        scenario.write(directory)


if __name__ == "__main__":
    main()
