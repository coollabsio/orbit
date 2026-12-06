#!/usr/bin/env python3
"""MCP transport cases (POST /mcp at the HTTP and JSON-RPC level), for the Go port of rmcp's streamable HTTP server.

  d8b-mcp-transport.py write DIR             # writes DIR/d8b-mcp-transport.json (the diffharness scenario)
  d8b-mcp-transport.py probe PORT_A PORT_B   # sends every case to two running servers and compares them

`probe` also sends the cases that a scenario cannot express (`probe_only`): another Host, a header given twice, a
header that is not ASCII, bodies at and over the 1.5 MiB limit. Both servers must run on the d8b-mcp base
(d8b-mcp-prep.sh) with `--origin http://127.0.0.1:PORT`. The API tokens are orb_d8b_<key>.
"""
import base64
import http.client
import json
import re
import sys

PV = "io.modelcontextprotocol/protocolVersion"
CAPS = "io.modelcontextprotocol/clientCapabilities"
NEW = "2026-07-28"
KNOWN = ["2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25", NEW]
ACCEPT = "application/json, text/event-stream"
LIMIT = 1536 * 1024


def meta(version=NEW, caps=True):
    m = {}
    if version is not None:
        m[PV] = version
    if caps:
        m[CAPS] = {}
    return m


def rpc(method, params=None, id=1, **extra):
    msg = {"jsonrpc": "2.0", "id": id, "method": method}
    if params is not None:
        msg["params"] = params
    msg.update(extra)
    return json.dumps(msg, separators=(",", ":"))


def note(method, params=None):
    msg = {"jsonrpc": "2.0", "method": method}
    if params is not None:
        msg["params"] = params
    return json.dumps(msg, separators=(",", ":"))


def init_params(version, **over):
    p = {"protocolVersion": version, "capabilities": {}, "clientInfo": {"name": "probe", "version": "1.0"}}
    p.update(over)
    return p


def new_headers(method, name=None, version=NEW):
    h = [("MCP-Protocol-Version", version), ("Mcp-Method", method)]
    if name is not None:
        h.append(("Mcp-Name", name))
    return h


CASES = []


def case(name, body=None, headers=(), method="POST", token="full", accept=ACCEPT, content_type="application/json",
         probe_only=False):
    """headers: extra (name, value) pairs; a value of None removes a default header."""
    h = []
    if token is not None:
        h.append(("Authorization", f"Bearer orb_d8b_{token}"))
    if accept is not None:
        h.append(("Accept", accept))
    if content_type is not None and method == "POST":
        h.append(("Content-Type", content_type))
    h.extend(headers)
    CASES.append({"name": name, "method": method, "headers": h, "body": body, "probe_only": probe_only})


PING = rpc("ping")

# HTTP method, credential, host and origin.
for m in ["GET", "DELETE", "PUT", "PATCH", "OPTIONS"]:
    case(f"{m} is not served", None, method=m)
case("GET without a credential", None, method="GET", token=None)
case("POST without a credential", PING, token=None)
case("expired token", PING, token="expired")
case("unknown token", PING, token="nope")
case("GET with an invalid Origin", None, method="GET", headers=[("Origin", "garbage")])
case("GET with Origin null", None, method="GET", headers=[("Origin", "null")])
case("GET with the public origin", None, method="GET", headers=[("Origin", "${origin}")])
case("GET with another origin", None, method="GET", headers=[("Origin", "http://evil.example")])
case("GET with another scheme", None, method="GET", headers=[("Origin", "https://127.0.0.1")])
case("GET with an empty Origin", None, method="GET", headers=[("Origin", " ")])
case("GET with an origin path", None, method="GET", headers=[("Origin", "${origin}/x?y#z")])
case("POST with the public origin", PING, headers=[("Origin", "${origin}")])
case("POST with another origin", PING, headers=[("Origin", "http://evil.example")])
case("POST with Origin null", PING, headers=[("Origin", "null")])

# Accept and Content-Type.
case("no Accept", PING, accept=None)
case("Accept JSON only", PING, accept="application/json")
case("Accept event stream only", PING, accept="text/event-stream")
case("Accept any", PING, accept="*/*")
case("Accept substrings", PING, accept="xapplication/jsonx;text/event-streamy")
case("Accept reversed", PING, accept="text/event-stream,application/json")
case("no Content-Type", PING, content_type=None)
case("Content-Type text", PING, content_type="text/plain")
case("Content-Type with charset", PING, content_type="application/json; charset=utf-8")
case("Content-Type prefix", PING, content_type="application/jsonseq")
case("Content-Type upper case", PING, content_type="Application/json")
case("Accept checked before Content-Type", PING, accept="text/html", content_type="text/plain")

# Bodies that are not JSON-RPC messages.
for name, body in [
    ("empty body", ""), ("whitespace body", " \n "), ("truncated object", '{"jsonrpc":"2.0","id":1'),
    ("truncated string", '{"jsonrpc":"2.0","id":"ab'), ("bad literal", '{"jsonrpc":"2.0","id":tru}'),
    ("missing colon", '{"jsonrpc" "2.0"}'), ("trailing comma", '{"jsonrpc":"2.0","id":1,}'),
    ("non-string key", '{1:2}'), ("bad escape", '{"a":"\\x"}'), ("number out of range", '{"a":1e400}'),
    ("multi-line error", '{\n  "jsonrpc": "2.0",\n  "id": 1,\n  "method": \n}'),
    ("trailing characters", PING + " x"), ("two messages", PING + PING), ("trailing whitespace", PING + " \n"),
    ("empty batch", "[]"), ("batch", "[" + PING + "]"), ("string", '"ping"'), ("number", "1"), ("null", "null"),
    ("empty object", "{}"), ("missing jsonrpc", '{"id":1,"method":"ping"}'),
    ("jsonrpc 1.0", '{"jsonrpc":"1.0","id":1,"method":"ping"}'), ("jsonrpc number", '{"jsonrpc":2,"id":1,"method":"ping"}'),
    ("method number", '{"jsonrpc":"2.0","id":1,"method":5}'), ("params array", rpc("ping", [])),
    ("params string", rpc("ping", "x")), ("_meta array", rpc("ping", {"_meta": []})),
    ("notification params array", '{"jsonrpc":"2.0","method":"x","params":[]}'),
    ("duplicate method", '{"jsonrpc":"2.0","id":1,"method":"ping","method":"ping"}'),
    ("duplicate _meta", '{"jsonrpc":"2.0","id":1,"method":"ping","params":{"_meta":{},"_meta":{}}}'),
    ("duplicate jsonrpc", '{"jsonrpc":"2.0","jsonrpc":"2.0","id":1,"method":"ping"}'),
    ("response as array", '["2.0",1,{}]'), ("short array", '["2.0",1]'), ("long array", '["2.0",1,{},4]'),
    ("error as array", '["2.0",null,{"code":1,"message":"m"}]'),
    ("error with bad code", '{"jsonrpc":"2.0","id":null,"error":{"code":1.5,"message":"m"}}'),
    ("error with i64 code", '{"jsonrpc":"2.0","error":{"code":4294967296,"message":"m"}}'),
]:
    case(name, body)

# Request ids: what is a request, a notification or nothing.
for name, raw in [("null id", "null"), ("-0 id", "-0"), ("float id", "1.0"), ("exponent id", "1e2"), ("bool id", "true"),
                  ("object id", "{}"), ("i64 max id", "9223372036854775807"), ("i64 min id", "-9223372036854775808"),
                  ("too big id", "9223372036854775808"), ("negative id", "-7"), ("string id", '"a\\"/\\u00e9\\u2028\\t"'),
                  ("empty string id", '""')]:
    case(name, '{"jsonrpc":"2.0","id":%s,"method":"ping"}' % raw)
case("duplicate id is a notification", '{"jsonrpc":"2.0","id":1,"id":2,"method":"ping"}')
case("escaped method", '{"jsonrpc":"2.0","id":1,"method":"pi\\u006eg"}')
case("custom method with control characters", rpc("a\u0001\u001fb\u007f\u2028"))

# initialize.
for v in KNOWN + ["1999-01-01", "2099-01-01", "garbage", ""]:
    case(f"initialize {v or 'empty version'}", rpc("initialize", init_params(v)))
for v in ["2025-06-18", NEW]:
    case(f"initialize {v} with a matching header", rpc("initialize", init_params(v)),
         headers=[("MCP-Protocol-Version", v)])
case("initialize with a header mismatch", rpc("initialize", init_params("2025-06-18")),
     headers=[("MCP-Protocol-Version", "2025-03-26")])
case("initialize with an unknown header", rpc("initialize", init_params("2025-06-18")),
     headers=[("MCP-Protocol-Version", "1999-01-01")])
case("initialize 2026 with Mcp-Method", rpc("initialize", init_params(NEW)),
     headers=new_headers("initialize"))
case("initialize 2026 with a wrong Mcp-Method", rpc("initialize", init_params(NEW)),
     headers=new_headers("tools/list"))
case("initialize with _meta version", rpc("initialize", dict(init_params("2025-06-18"), _meta=meta("2025-06-18"))))
case("initialize with _meta 2026", rpc("initialize", dict(init_params(NEW), _meta=meta())),
     headers=[("MCP-Protocol-Version", NEW)])
for name, params in [
    ("no params", None), ("null params", "null"), ("no capabilities", {"protocolVersion": "2025-06-18", "clientInfo": {"name": "a", "version": "1"}}),
    ("no clientInfo version", init_params("2025-06-18", clientInfo={"name": "a"})),
    ("numeric version", init_params(5)), ("bad roots", init_params("2025-06-18", capabilities={"roots": {"listChanged": 1}})),
    ("full capabilities", init_params("2025-06-18", capabilities={"experimental": {"x": {}}, "roots": {"listChanged": True},
                                                                   "sampling": {}, "elicitation": {"form": {}, "url": {}}},
                                       clientInfo={"name": "a", "version": "1", "title": "t", "websiteUrl": "u",
                                                   "icons": [{"src": "s", "sizes": ["1x1"], "theme": "dark"}]})),
    ("bad icon theme", init_params("2025-06-18", clientInfo={"name": "a", "version": "1", "icons": [{"src": "s", "theme": "x"}]})),
    ("experimental not objects", init_params("2025-06-18", capabilities={"experimental": {"x": 1}})),
    ("extra fields", init_params("2025-06-18", extra=1, capabilities={"other": 1})),
]:
    if params == "null":
        case(f"initialize {name}", '{"jsonrpc":"2.0","id":1,"method":"initialize","params":null}')
    else:
        case(f"initialize {name}", rpc("initialize", params))

# Legacy requests (no per-request version).
for method, params in [("ping", None), ("ping", {"_meta": {}}), ("tools/list", None), ("tools/list", {"cursor": 5}),
                       ("resources/list", None), ("resources/templates/list", {"cursor": "c"}), ("prompts/list", None),
                       ("completion/complete", {"ref": {"type": "ref/prompt", "name": "x"}, "argument": {"name": "a", "value": "b"}}),
                       ("completion/complete", {"ref": {"type": "ref/resource", "uri": "u"}, "argument": {"name": "a", "value": "b"},
                                                "context": {"arguments": {"k": "v"}}}),
                       ("completion/complete", {"ref": {"type": "ref/other"}, "argument": {"name": "a", "value": "b"}}),
                       ("completion/complete", {"ref": {"type": "ref/prompt", "name": "x"}}),
                       ("logging/setLevel", {"level": "info"}), ("prompts/get", {"name": "p"}), ("resources/read", {"uri": "u"}),
                       ("resources/subscribe", {"uri": "u"}), ("resources/unsubscribe", {"uri": "u"}),
                       ("subscriptions/listen", {"notifications": {}}), ("tasks/get", {"taskId": "t"}),
                       ("tasks/cancel", {"taskId": "t"}), ("server/discover", None), ("server/discover", {}),
                       ("get_me", None), ("notifications/initialized", None), ("unknown/method", {"a": 1})]:
    case(f"legacy {method} {json.dumps(params)}", rpc(method, params))
for v in KNOWN:
    case(f"ping with header {v}", PING, headers=[("MCP-Protocol-Version", v)])
case("ping with an unsupported header", PING, headers=[("MCP-Protocol-Version", "1999-01-01")])
case("ping with an empty header", PING, headers=[("MCP-Protocol-Version", "")])
case("tools/list with header 2025-11-25", rpc("tools/list"), headers=[("MCP-Protocol-Version", "2025-11-25")])

# tools/list for each token.
for token in ["read", "docs", "svc", "import", "memberfull"]:
    case(f"tools/list as {token}", rpc("tools/list"), token=token)
    case(f"tools/list 2026 as {token}", rpc("tools/list", {"_meta": meta()}), token=token, headers=new_headers("tools/list"))

# Per-request (2026-07-28) requests.
for method, params in [("tools/list", {}), ("tools/list", {"cursor": "c"}), ("ping", {}), ("resources/list", {}),
                       ("resources/templates/list", {}), ("prompts/list", {}),
                       ("completion/complete", {"ref": {"type": "ref/prompt", "name": "x"}, "argument": {"name": "a", "value": "b"}}),
                       ("logging/setLevel", {"level": "info"}), ("subscriptions/listen", {"notifications": {}}),
                       ("resources/subscribe", {"uri": "u"}), ("unknown/method", {}), ("server/discover", {})]:
    p = dict(params, _meta=meta())
    name = None
    if method in ("resources/subscribe",):
        name = params["uri"]
    case(f"2026 {method} {json.dumps(params)}", rpc(method, p), headers=new_headers(method, name))
case("2026 ping with meta 2025-06-18", rpc("ping", {"_meta": meta("2025-06-18")}), headers=new_headers("ping", version="2025-06-18"))
case("2026 tools/list with meta 2025-06-18 no caps", rpc("tools/list", {"_meta": meta("2025-06-18", caps=False)}),
     headers=[("MCP-Protocol-Version", "2025-06-18")])
case("2026 tools/list without caps", rpc("tools/list", {"_meta": meta(caps=False)}), headers=new_headers("tools/list"))
case("2026 tools/list with bad caps", rpc("tools/list", {"_meta": {PV: NEW, CAPS: {"roots": 1}}}), headers=new_headers("tools/list"))
case("2026 tools/list with numeric version", rpc("tools/list", {"_meta": {PV: 5, CAPS: {}}}), headers=new_headers("tools/list"))
case("2026 tools/list without _meta", rpc("tools/list"), headers=new_headers("tools/list"))
case("2026 tools/list without Mcp-Method", rpc("tools/list", {"_meta": meta()}), headers=[("MCP-Protocol-Version", NEW)])
case("2026 tools/list with a wrong Mcp-Method", rpc("tools/list", {"_meta": meta()}), headers=new_headers("ping"))
case("2026 tools/list without the header", rpc("tools/list", {"_meta": meta()}))
case("2026 tools/list with a header mismatch", rpc("tools/list", {"_meta": meta()}),
     headers=new_headers("tools/list", version="2025-11-25"))
case("2026 tools/list with an unknown version", rpc("tools/list", {"_meta": meta("2099-01-01")}),
     headers=new_headers("tools/list", version="2099-01-01"))
case("2026 tools/list with an unknown old version", rpc("tools/list", {"_meta": meta("2020-01-01")}),
     headers=[("MCP-Protocol-Version", "2020-01-01")])
case("unknown header with meta", PING, headers=[("MCP-Protocol-Version", "2099-01-01")])

# server/discover.
case("discover", rpc("server/discover", {"_meta": meta()}), headers=new_headers("server/discover"))
case("discover legacy meta", rpc("server/discover", {"_meta": meta("2025-06-18")}), headers=[("MCP-Protocol-Version", "2025-06-18")])
case("discover without _meta", rpc("server/discover", {}))
case("discover without caps", rpc("server/discover", {"_meta": meta(caps=False)}), headers=new_headers("server/discover"))
case("discover with caps only", rpc("server/discover", {"_meta": meta(None)}))
case("discover unsupported version", rpc("server/discover", {"_meta": meta("2099-01-01")}),
     headers=new_headers("server/discover", version="2099-01-01"))
case("discover without the header", rpc("server/discover", {"_meta": meta()}))
case("discover with header 2026 only", rpc("server/discover", {}), headers=new_headers("server/discover"))
case("discover null params", '{"jsonrpc":"2.0","id":1,"method":"server/discover","params":null}')

# tools/call errors that need no tool, and get_me.
case("tools/call without params", rpc("tools/call"))
case("tools/call with a numeric name", rpc("tools/call", {"name": 5}))
case("tools/call with array arguments", rpc("tools/call", {"name": "get_me", "arguments": []}))
case("tools/call unknown tool", rpc("tools/call", {"name": "nope"}))
case("tools/call unknown tool with arguments", rpc("tools/call", {"name": "nope", "arguments": {"a": 1}}))
case("2026 tools/call unknown tool", rpc("tools/call", {"name": "nope", "_meta": meta()}), headers=new_headers("tools/call", "nope"))
case("2026 tools/call without Mcp-Name", rpc("tools/call", {"name": "nope", "_meta": meta()}), headers=new_headers("tools/call"))
case("2026 tools/call with a wrong Mcp-Name", rpc("tools/call", {"name": "nope", "_meta": meta()}),
     headers=new_headers("tools/call", "other"))
case("2026 tools/call with a base64 Mcp-Name", rpc("tools/call", {"name": "nope", "_meta": meta()}),
     headers=new_headers("tools/call", "=?base64?bm9wZQ==?="))
case("2026 tools/call with a wrong base64 Mcp-Name", rpc("tools/call", {"name": "nope", "_meta": meta()}),
     headers=new_headers("tools/call", "=?base64?b3RoZXI=?="))
case("2026 tools/call with invalid base64", rpc("tools/call", {"name": "nope", "_meta": meta()}),
     headers=new_headers("tools/call", "=?base64?###?="))
case("2026 tools/call with non-UTF-8 base64", rpc("tools/call", {"name": "nope", "_meta": meta()}),
     headers=new_headers("tools/call", "=?base64?/w==?="))
case("2026 tools/call without params", rpc("tools/call", {"_meta": meta()}), headers=new_headers("tools/call"))
case("2026 resources/read Mcp-Name", rpc("resources/read", {"uri": "x://y", "_meta": meta()}),
     headers=new_headers("resources/read", "x://y"))
case("2026 resources/read without Mcp-Name", rpc("resources/read", {"uri": "x://y", "_meta": meta()}),
     headers=new_headers("resources/read"))
case("2026 prompts/get wrong Mcp-Name", rpc("prompts/get", {"name": "a", "_meta": meta()}), headers=new_headers("prompts/get", "b"))
case("2026 tasks/get Mcp-Name", rpc("tasks/get", {"taskId": "t", "_meta": meta()}), headers=new_headers("tasks/get", "t"))
case("get_me", rpc("tools/call", {"name": "get_me"}))
case("get_me with arguments", rpc("tools/call", {"name": "get_me", "arguments": {}}))
case("get_me as read", rpc("tools/call", {"name": "get_me"}), token="read")
case("2026 get_me", rpc("tools/call", {"name": "get_me", "_meta": meta()}), headers=new_headers("tools/call", "get_me"))

# Notifications, responses and errors from the client.
for name, body in [("initialized", note("notifications/initialized")), ("cancelled", note("notifications/cancelled", {"requestId": 1})),
                   ("progress", note("notifications/progress", {"progressToken": 1, "progress": 1})),
                   ("custom notification", note("x/y", {"a": 1})), ("null id notification", '{"jsonrpc":"2.0","id":null,"method":"x"}'),
                   ("response", '{"jsonrpc":"2.0","id":1,"result":{}}'), ("null result", '{"jsonrpc":"2.0","id":1,"result":null}'),
                   ("error", '{"jsonrpc":"2.0","id":1,"error":{"code":1,"message":"x"}}'),
                   ("error without id", '{"jsonrpc":"2.0","error":{"code":-32600,"message":"x","data":[1]}}')]:
    case(f"client {name}", body)
case("notification with header 2026 without Mcp-Method", note("notifications/initialized"), headers=[("MCP-Protocol-Version", NEW)])
case("notification with header 2026", note("notifications/initialized"), headers=new_headers("notifications/initialized"))
case("notification with an unknown header", note("notifications/initialized"), headers=[("MCP-Protocol-Version", "1999-01-01")])
case("notification tools/call without Mcp-Name", note("tools/call", {"name": "x"}), headers=new_headers("tools/call"))
case("response with header 2026", '{"jsonrpc":"2.0","id":1,"result":{}}', headers=[("MCP-Protocol-Version", NEW)])
case("response with an unknown header", '{"jsonrpc":"2.0","id":1,"result":{}}', headers=[("MCP-Protocol-Version", "1999-01-01")])

# Edges of serde's matching.
for name, body in [
    ("tools/call with a numeric requestState", rpc("tools/call", {"name": "nope", "requestState": 1})),
    ("tools/call with array inputResponses", rpc("tools/call", {"name": "nope", "inputResponses": []})),
    ("tools/call with null arguments", rpc("tools/call", {"name": "nope", "arguments": None})),
    ("initialize with a _meta string", rpc("initialize", dict(init_params("2025-06-18"), _meta="x"))),
    ("initialize with null capabilities", rpc("initialize", init_params("2025-06-18", capabilities=None))),
    ("initialize with null options", rpc("initialize", init_params("2025-06-18", capabilities={"experimental": None, "roots": None},
                                                                   clientInfo={"name": "a", "version": "1", "icons": None}))),
    ("initialize with array clientInfo", rpc("initialize", init_params("2025-06-18", clientInfo=["n", None, "v", None, None, None]))),
    ("initialize with a short array clientInfo", rpc("initialize", init_params("2025-06-18", clientInfo=["n", None, "v"]))),
    ("initialize with array capabilities", rpc("initialize", init_params("2025-06-18", capabilities=[None, None, None, None, None]))),
    ("initialize with duplicate clientInfo", '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",'
                                             '"capabilities":{},"clientInfo":{"name":"a","version":"1"},"clientInfo":{"name":"a","version":"1"}}}'),
    ("initialize with a duplicate unknown key", '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",'
                                                '"capabilities":{},"clientInfo":{"name":"a","version":"1"},"x":1,"x":2}}'),
    ("error as array with array data", '["2.0",null,[1,"m",null]]'),
    ("ping with null _meta", rpc("ping", {"_meta": None})),
    ("request with result", '{"jsonrpc":"2.0","id":1,"method":"ping","result":{}}'),
    ("error with a bool id", '{"jsonrpc":"2.0","id":true,"error":{"code":1,"message":"x"}}'),
    ("response with a bool id and a method", '{"jsonrpc":"2.0","id":true,"method":"x","result":{}}'),
    ("surrogate pair id", '{"jsonrpc":"2.0","id":"\\ud83d\\ude00","method":"ping"}'),
    ("escaped slash method", '{"jsonrpc":"2.0","id":1,"method":"a\\/b"}'),
    ("whitespace around", ' \n\t{"jsonrpc":"2.0","id":1,"method":"ping"}\r\n'),
]:
    case(name, body)
case("2026 notification with _meta", note("x", {"_meta": meta()}), headers=new_headers("x"))
case("2026 unknown old meta version", rpc("tools/list", {"_meta": meta("2025-01-01")}), headers=[("MCP-Protocol-Version", "2025-01-01")])
case("2026 discover with bad caps", rpc("server/discover", {"_meta": {PV: NEW, CAPS: {"experimental": {"x": 1}}}}),
     headers=new_headers("server/discover"))
case("2026 discover with array caps", rpc("server/discover", {"_meta": {PV: NEW, CAPS: [None, None, None, None, None]}}),
     headers=new_headers("server/discover"))
case("2026 tools/call with null arguments", rpc("tools/call", {"name": "nope", "arguments": None, "_meta": meta()}),
     headers=new_headers("tools/call", "nope"))
case("2026 completion with a bad ref", rpc("completion/complete", {"ref": {"type": "x"}, "_meta": meta()}),
     headers=new_headers("completion/complete"))

# Cases a scenario cannot express.
P = dict(probe_only=True)
for host in ["evil.example", "127.0.0.1", "127.0.0.1:1", "LOCALHOST:${port}", "127.0.0.1:${port}x", "127.0.0.1:099999",
             "127.0.0.1:", "a@127.0.0.1:${port}", "127.0.0.1:0${port}", "127.0.0.1:+${port}", "127.0.0.1:${port}:1",
             "127.0.0.1%41:${port}", "[::1]:${port}", "127.0.0.1.:${port}"]:
    case(f"Host {host}", PING, headers=[("Host", host)], **P)
case("GET with another Host", None, method="GET", headers=[("Host", "evil.example")], **P)
case("two Accept values", PING, accept=None, headers=[("Accept", "application/json"), ("Accept", "text/event-stream")], **P)
case("two Content-Type values", PING, content_type=None, headers=[("Content-Type", "text/plain"), ("Content-Type", "application/json")], **P)
case("Content-Type then text", PING, headers=[("Content-Type", "text/plain")], **P)
case("two version headers", PING, headers=[("MCP-Protocol-Version", "2025-06-18"), ("MCP-Protocol-Version", "1999-01-01")], **P)
case("non-ASCII version header", PING, headers=[("MCP-Protocol-Version", "2025-06-18\xe9")], **P)
case("non-ASCII Accept", PING, accept="application/json, text/event-stream\xe9", **P)
case("initialize with a non-ASCII header", rpc("initialize", init_params("2025-06-18")),
     headers=[("MCP-Protocol-Version", "2025-06-18\xe9")], **P)
case("initialize with two Mcp-Method", rpc("initialize", init_params(NEW)),
     headers=new_headers("initialize") + [("Mcp-Method", "initialize")], **P)
case("initialize with a non-ASCII Mcp-Method", rpc("initialize", init_params(NEW)),
     headers=[("MCP-Protocol-Version", NEW), ("Mcp-Method", "init\xe9")], **P)
case("2026 tools/list with two Mcp-Method", rpc("tools/list", {"_meta": meta()}),
     headers=new_headers("tools/list") + [("Mcp-Method", "tools/list")], **P)
case("2026 tools/list with a non-ASCII Mcp-Method", rpc("tools/list", {"_meta": meta()}),
     headers=[("MCP-Protocol-Version", NEW), ("Mcp-Method", "tools/list\xe9")], **P)
case("2026 tools/call with two Mcp-Name", rpc("tools/call", {"name": "nope", "_meta": meta()}),
     headers=new_headers("tools/call", "nope") + [("Mcp-Name", "nope")], **P)
case("two Origin values", None, method="GET", headers=[("Origin", "${origin}"), ("Origin", "garbage")], **P)
case("non-ASCII Origin", None, method="GET", headers=[("Origin", "http://\xe9")], **P)
case("invalid UTF-8 body", b'{"jsonrpc":"2.0","id":1,"method":"\xff"}', **P)
pad_head, pad_tail = '{"jsonrpc":"2.0","id":1,"method":"ping","params":{"pad":"', '"}}'
for size in [LIMIT, LIMIT + 1, 3 * 1024 * 1024]:
    case(f"body of {size} bytes", pad_head + "x" * (size - len(pad_head) - len(pad_tail)) + pad_tail, **P)


def body_bytes(body):
    if body is None:
        return b""
    return body if isinstance(body, bytes) else body.encode("utf-8")


def write(directory):
    steps = []
    for c in CASES:
        if c["probe_only"]:
            continue
        step = {"kind": "http", "name": c["name"], "method": c["method"], "path": "/mcp"}
        header = {}
        for k, v in c["headers"]:
            assert k.lower() not in {x.lower() for x in header}, c["name"]
            header[k.lower()] = v
        step["header"] = header
        if c["body"] is not None:
            raw = body_bytes(c["body"])
            try:
                step["text"] = raw.decode("utf-8")
            except UnicodeDecodeError:
                step["binary"] = base64.b64encode(raw).decode()
        steps.append(step)
    scenario = {"version": 1, "name": "d8b-mcp-transport",
                "description": "MCP streamable HTTP transport: methods, host and origin, content negotiation, JSON-RPC "
                               "parsing, initialize, versions, per-request (2026-07-28) flows, headers. Written by "
                               "d8b-mcp-transport.py.",
                "origin": "http://127.0.0.1:8888", "steps": steps}
    path = f"{directory}/d8b-mcp-transport.json"
    with open(path, "w") as f:
        json.dump(scenario, f, indent=1, ensure_ascii=False)
        f.write("\n")
    print(f"{path}: {len(steps)} steps")


def send(port, c):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=30)
    conn.putrequest(c["method"], "/mcp", skip_host=True, skip_accept_encoding=True)
    origin = f"http://127.0.0.1:{port}"
    headers = [(k, v.replace("${origin}", origin).replace("${port}", str(port))) for k, v in c["headers"]]
    if not any(k.lower() == "host" for k, _ in headers):
        headers.insert(0, ("Host", f"127.0.0.1:{port}"))
    body = body_bytes(c["body"])
    for k, v in headers:
        conn.putheader(k, v.encode("latin-1"))
    if c["body"] is not None or c["method"] == "POST":
        conn.putheader("Content-Length", str(len(body)))
    try:
        conn.endheaders(body)
    except (BrokenPipeError, ConnectionResetError):
        pass  # the server answered before it read the whole body
    r = conn.getresponse()
    data = r.read()
    conn.close()
    keep = {k.lower(): v for k, v in r.getheaders() if k.lower() in ("content-type", "allow", "www-authenticate")}
    text = data.decode("utf-8", "replace")
    text = re.sub(r'"request_id":"[^"]*"', '"request_id":"<id>"', text).replace(origin, "<origin>")
    keep = {k: v.replace(origin, "<origin>") for k, v in keep.items()}
    return r.status, keep, text


def probe(port_a, port_b):
    differ = 0
    for c in CASES:
        a, b = send(port_a, c), send(port_b, c)
        if a != b:
            differ += 1
            print(f"== {c['name']}\n   A: {a[0]} {a[1]} {a[2][:400]}\n   B: {b[0]} {b[1]} {b[2][:400]}")
    print(f"{len(CASES)} cases, {differ} differ")
    return 1 if differ else 0


if __name__ == "__main__":
    if len(sys.argv) == 3 and sys.argv[1] == "write":
        write(sys.argv[2])
    elif len(sys.argv) == 4 and sys.argv[1] == "probe":
        sys.exit(probe(int(sys.argv[2]), int(sys.argv[3])))
    else:
        sys.exit(__doc__)
