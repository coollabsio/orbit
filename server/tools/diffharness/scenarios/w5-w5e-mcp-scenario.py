#!/usr/bin/env python3
"""Writes w5-w5e-mcp.json: MCP tool calls that d8b-mcp-tools leaves thin: lists that hold data (labels, project
members, task trash, chat, notifications, recent docs), pagination, and odd argument values (multi-byte text at the
length limits, big numbers, padded and upper-case ids, wrong JSON types).

    python3 w5-w5e-mcp-scenario.py [DIR]    # writes DIR/w5-w5e-mcp.json

Base: d8b-mcp-prep.sh or w5-w5e-prep.sh (sqlite or pg); pass the --var values it prints. API tokens are orb_d8b_<key>.
"""
import json
import os
import sys

STEPS = []
SC = "/result/structuredContent"
D = "01a23dc1-0000-7000-8000-00000000dead"
P = "${project}"


def call(name, tool, args=None, token="full", capture=None, raw=None):
    params = '{"name":%s' % json.dumps(tool)
    if raw is not None:
        params += ',"arguments":' + raw
    elif args is not None:
        params += ',"arguments":' + json.dumps(args, separators=(",", ":"), ensure_ascii=False)
    params += "}"
    step = {"kind": "http", "name": name, "method": "POST", "path": "/mcp",
            "header": {"authorization": f"Bearer orb_d8b_{token}",
                       "accept": "application/json, text/event-stream", "content-type": "application/json"},
            "text": '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":%s}' % params}
    if capture:
        step["capture"] = capture
    STEPS.append(step)


def num(args, **numbers):
    """Encode args, then put numbers (given as text, for ${var} values) in place of the strings."""
    text = json.dumps(args, separators=(",", ":"), ensure_ascii=False)
    for key, value in numbers.items():
        text = text.replace('"@%s"' % key, value)
    return text


call("statuses", "list_task_statuses", {"project_id": P}, capture={"st": SC + "/items/0/id", "st2": SC + "/items/1/id"})
call("members", "list_members", {}, capture={"me": SC + "/items/0/user_id"})
call("get_me", "get_me", {})
call("get_me as svc", "get_me", {}, token="svc")
call("get_me as member", "get_me", {}, token="memberfull")
call("get_me as seedmember", "get_me", {}, token="seedmember")

# Labels with data.
for i, name in enumerate(["alpha", "Beta", "gamma", "Delta", "épsilon", "日本語", "x" * 100]):
    call("create_label %d" % i, "create_label", {"project_id": P, "name": name, "color": "#%02X%02X%02X" % (i * 30, 255 - i * 20, 100)},
         capture={"lab%d" % i: SC + "/id", "labv%d" % i: SC + "/version"})
call("list_labels", "list_labels", {"project_id": P})
call("list_labels limit 3", "list_labels", {"project_id": P, "limit": 3}, capture={"lc": SC + "/next_cursor"})
call("list_labels page 2", "list_labels", {"project_id": P, "limit": 3, "cursor": "${lc}"}, capture={"lc2": SC + "/next_cursor"})
call("list_labels page 3", "list_labels", {"project_id": P, "limit": 3, "cursor": "${lc2}"})
call("list_labels as read", "list_labels", {"project_id": P}, token="read")
call("list_labels other project", "list_labels", {"project_id": "${other_project}"}, token="read")
call("create_label case duplicate", "create_label", {"project_id": P, "name": "ALPHA"})
call("create_label unicode duplicate", "create_label", {"project_id": P, "name": "ÉPSILON"})
call("create_label padded", "create_label", {"project_id": P, "name": "  padded  "})
call("update_label rename to padded dup", "update_label", raw=num({"project_id": P, "label_id": "${lab1}", "expected_version": "@v", "name": " alpha "}, v="${labv1}"))
call("delete_label ok", "delete_label", raw=num({"project_id": P, "label_id": "${lab2}", "expected_version": "@v"}, v="${labv2}"))
call("list_labels after delete", "list_labels", {"project_id": P, "limit": 100})

# Project members with data.
call("add_project_member", "add_project_member", {"project_id": P, "user_id": "${member_user}"})
call("list_project_members", "list_project_members", {"project_id": P})
call("list_project_members as member", "list_project_members", {"project_id": P}, token="memberfull")
call("add_project_member twice", "add_project_member", {"project_id": P, "user_id": "${member_user}"})
call("add_project_member self", "add_project_member", {"project_id": P, "user_id": "${me}"})
call("add_project_member as member", "add_project_member", {"project_id": P, "user_id": "${me}"}, token="memberfull")
call("remove_project_member", "remove_project_member", {"project_id": P, "user_id": "${member_user}"})
call("list_project_members after", "list_project_members", {"project_id": P})

# Tasks: odd values.
base = {"project_id": P, "status_id": "${st}"}
for name, title in [("cjk 100", "漢" * 100), ("cjk 255", "漢" * 255), ("cjk 256", "漢" * 256), ("ascii 255", "a" * 255), ("ascii 256", "a" * 256),
                    ("emoji 100", "😀" * 100), ("emoji 200", "😀" * 200), ("padded", "   padded title   "), ("newline", "a\nb"),
                    ("tab", "a\tb"), ("nul", "a\u0000b"), ("rtl", "‮evil"), ("only spaces", "   "), ("combining", "é" * 50)]:
    call("create_task title " + name, "create_task", dict(base, title=title), capture={"t_" + name.replace(" ", "_"): SC + "/id"})
call("create_task description 49999", "create_task", dict(base, title="Long", description="d" * 49999), capture={"long": SC + "/id"})
call("create_task description 50000", "create_task", dict(base, title="Edge", description="d" * 50000))
call("create_task description 50001", "create_task", dict(base, title="Edge", description="d" * 50001))
call("create_task description cjk 16666", "create_task", dict(base, title="Edge", description="漢" * 16666))
call("create_task description cjk 16667", "create_task", dict(base, title="Edge", description="漢" * 16667))
call("create_task description emoji 12500", "create_task", dict(base, title="Edge", description="😀" * 12500))
call("create_task description emoji 12501", "create_task", dict(base, title="Edge", description="😀" * 12501))
call("create_task description 2 byte", "create_task", dict(base, title="Edge", description="é" * 25000))
call("create_task description 2 byte over", "create_task", dict(base, title="Edge", description="é" * 25001))
call("create_task title 500 cjk", "create_task", dict(base, title="漢" * 500))
call("create_task title 501 cjk", "create_task", dict(base, title="漢" * 501))
call("create_task title 500 emoji", "create_task", dict(base, title="😀" * 500))
call("create_task title 501 emoji", "create_task", dict(base, title="😀" * 501))
call("create_task title 500 combining", "create_task", dict(base, title="e\u0301" * 250))
call("get_task long", "get_task", {"task_id": "${long}"})
call("create_task estimate 0", "create_task", dict(base, title="e0", estimate=0))
call("create_task estimate -1", "create_task", dict(base, title="e-1", estimate=-1))
call("create_task estimate float", "create_task", raw=num(dict(base, title="ef", estimate="@e"), e="2.5"))
call("create_task estimate 1e2", "create_task", raw=num(dict(base, title="ef", estimate="@e"), e="1e2"))
call("create_task estimate big", "create_task", raw=num(dict(base, title="eb", estimate="@e"), e="9223372036854775807"))
call("create_task estimate huge", "create_task", raw=num(dict(base, title="eb", estimate="@e"), e="9223372036854775808"))
call("create_task estimate string", "create_task", dict(base, title="es", estimate="3"))
call("create_task estimate bool", "create_task", dict(base, title="eb", estimate=True))
call("create_task title number", "create_task", dict(base, title=5))
call("create_task title null", "create_task", dict(base, title=None))
call("create_task title array", "create_task", dict(base, title=["x"]))
call("create_task priority upper", "create_task", dict(base, title="p", priority="HIGH"))
call("create_task priority none", "create_task", dict(base, title="p", priority="none"))
call("create_task priority null", "create_task", dict(base, title="p", priority=None))
call("create_task duplicate key", "create_task", raw='{"project_id":"%s","status_id":"${st}","title":"a","title":"b"}' % P)
call("create_task project id padded", "create_task", dict(base, title="pad", project_id=" ${project} "))
call("create_task due far future", "create_task", dict(base, title="due", due_at="9999-12-31"))
call("create_task due year 0", "create_task", dict(base, title="due", due_at="0000-01-01"))
call("create_task due 1969", "create_task", dict(base, title="due", due_at="1969-12-31"))
call("create_task due offset", "create_task", dict(base, title="due", due_at="2027-01-05T23:30:00+05:30"))
call("create_task due fractional", "create_task", dict(base, title="due", due_at="2027-01-05T10:00:00.123456Z"))
call("create_task due leap", "create_task", dict(base, title="due", due_at="2028-02-29"))
call("create_task due not leap", "create_task", dict(base, title="due", due_at="2027-02-29"))
call("create_task due number", "create_task", dict(base, title="due", due_at=1700000000))
call("list_tasks all", "list_tasks", {"project_id": P, "limit": 100})
call("list_tasks query unicode", "list_tasks", {"query": "漢"})
call("list_tasks query percent", "list_tasks", {"query": "100%"})
call("list_tasks query underscore", "list_tasks", {"query": "a_b"})
call("list_tasks query quote", "list_tasks", {"query": "it's \"x\""})
call("list_tasks query backslash", "list_tasks", {"query": "a\\b"})
call("list_tasks query operators", "list_tasks", {"query": "a AND b OR NOT c*"})
call("list_tasks query padded", "list_tasks", {"query": "  padded  "})
call("list_tasks query long", "list_tasks", {"query": "q" * 300})
call("list_tasks limit float", "list_tasks", raw='{"limit":2.0}')
call("list_tasks limit string", "list_tasks", {"limit": "2"})
call("list_tasks limit huge", "list_tasks", raw='{"limit":99999999999999999999}')
call("list_tasks limit null", "list_tasks", {"limit": None})
call("list_tasks project padded", "list_tasks", {"project_id": " ${project}"})
call("get_task padded id", "get_task", {"task_id": " ${t_cjk_100} "})
call("get_task lower identifier", "get_task", {"task_id": "${t_cjk_100}"})
call("update_task version huge", "update_task", raw='{"task_id":"${long}","expected_version":9223372036854775808}')
call("update_task version max", "update_task", raw='{"task_id":"${long}","expected_version":9223372036854775807}')
call("update_task version string", "update_task", {"task_id": "${long}", "expected_version": "1"})
call("update_task version null", "update_task", {"task_id": "${long}", "expected_version": None})
call("update_task version exp", "update_task", raw='{"task_id":"${long}","expected_version":1e0,"title":"viaexp"}')
call("update_task version float int", "update_task", raw='{"task_id":"${long}","expected_version":1.0,"title":"viafloat"}')
call("update_task empty title", "update_task", raw='{"task_id":"${long}","expected_version":1,"title":""}')
call("update_task nothing", "update_task", raw='{"task_id":"${long}","expected_version":1}')

# Task trash with data.
call("get long version", "get_task", {"task_id": "${long}"}, capture={"lv": SC + "/version"})
call("get a version", "get_task", {"task_id": "${t_cjk_100}"}, capture={"av": SC + "/version"})
call("get b version", "get_task", {"task_id": "${t_ascii_255}"}, capture={"bv": SC + "/version"})
call("delete_task a", "delete_task", raw=num({"task_id": "${t_cjk_100}", "expected_version": "@v"}, v="${av}"))
call("delete_task b", "delete_task", raw=num({"task_id": "${t_ascii_255}", "expected_version": "@v"}, v="${bv}"))
call("delete_task c", "delete_task", raw=num({"task_id": "${long}", "expected_version": "@v"}, v="${lv}"))
call("list_task_trash", "list_task_trash", {}, capture={"tc": SC + "/next_cursor"})
call("list_task_trash limit 1", "list_task_trash", {"limit": 1}, capture={"tc1": SC + "/next_cursor"})
call("list_task_trash page 2", "list_task_trash", {"limit": 1, "cursor": "${tc1}"})
call("list_task_trash as read", "list_task_trash", {}, token="read")
call("get_trashed_task a", "get_trashed_task", {"task_id": "${t_cjk_100}"}, capture={"tcv": SC + "/version"})
call("get_trashed_task as docs", "get_trashed_task", {"task_id": "${t_cjk_100}"}, token="docs")
call("restore_task a", "restore_task", raw=num({"task_id": "${t_cjk_100}", "expected_version": "@v"}, v="${tcv}"))
call("restore_task a again", "restore_task", raw=num({"task_id": "${t_cjk_100}", "expected_version": "@v"}, v="${tcv}"))
call("list_task_trash after restore", "list_task_trash", {})
call("empty_task_trash", "empty_task_trash", {})
call("list_task_trash after empty", "list_task_trash", {})

# Notifications for another user.
call("create_task assigned to member", "create_task", dict(base, title="For the member", assignee_ids=["${member_user}"]), capture={"mt": SC + "/id", "mtv": SC + "/version"})
call("create_comment mention", "create_comment", {"task_id": "${mt}", "body": "hello @mcpmember"})
call("list_notifications as member", "list_notifications", {}, token="memberfull", capture={"n1": SC + "/items/0/id", "nc": SC + "/next_cursor"})
call("list_notifications limit 1", "list_notifications", {"limit": 1}, token="memberfull", capture={"nc1": SC + "/next_cursor"})
call("list_notifications page 2", "list_notifications", {"limit": 1, "cursor": "${nc1}"}, token="memberfull")
call("list_notifications unread", "list_notifications", {"unread": True}, token="memberfull")
call("mark_notification_read", "mark_notification_read", {"notification_id": "${n1}"}, token="memberfull")
call("mark_notification_read again", "mark_notification_read", {"notification_id": "${n1}"}, token="memberfull")
call("mark_notification_read of someone else", "mark_notification_read", {"notification_id": "${n1}"})
call("list_notifications unread after", "list_notifications", {"unread": True}, token="memberfull")
call("mark_all_notifications_read", "mark_all_notifications_read", {}, token="memberfull")
call("list_notifications unread end", "list_notifications", {"unread": True}, token="memberfull")
call("list_notifications as owner", "list_notifications", {})

# Chat with data.
call("list_conversations with args", "list_conversations", {"limit": 1})
call("list_conversations", "list_conversations", {}, capture={"c1": SC + "/items/0/id", "c2": SC + "/items/1/id"})
call("list_messages c1", "list_messages", {"conversation_id": "${c1}", "limit": 3}, capture={"m1": SC + "/items/0/id", "mb": SC + "/before", "ma": SC + "/after"})
call("list_messages c1 older", "list_messages", {"conversation_id": "${c1}", "limit": 3, "before": "${mb}"})
call("list_messages c1 older from a message", "list_messages", {"conversation_id": "${c1}", "limit": 3, "before": "${m1}"})
call("list_messages bad before", "list_messages", {"conversation_id": "${c1}", "before": "x"})
call("list_messages c2", "list_messages", {"conversation_id": "${c2}"})
call("list_messages all", "list_messages", {"conversation_id": "${c1}", "limit": 200})
call("get_thread m1", "get_thread", {"message_id": "${m1}"})
call("get_thread limit", "get_thread", {"message_id": "${m1}", "limit": 1})
call("get_thread missing", "get_thread", {"message_id": D})
call("get_thread bad id", "get_thread", {"message_id": "x"})
for q in ["the", "release", "RELEASE", "rel*", "\"the release\"", "é", "漢", "%", "_", "a AND b", "-the", "in:", "from:me", "has:file"]:
    call("search_messages " + q, "search_messages", {"query": q})
call("search_messages paged", "search_messages", {"query": "the"}, capture={"sc": SC + "/cursor"})
call("search_messages bad cursor", "search_messages", {"query": "the", "cursor": "x"})
call("search_messages page 2", "search_messages", {"query": "the", "cursor": "${sc}"})
call("search_messages conversation", "search_messages", {"query": "the", "conversation_id": "${c1}"})
call("search_messages author", "search_messages", {"query": "the", "author_id": "${me}"})
call("search_messages with chat scope only", "search_messages", {"query": "the"}, token="seedmember")
call("search_messages as read", "search_messages", {"query": "the"}, token="read")

# Docs recency.
call("create_doc for recents", "create_doc", {"title": "Recent one", "markdown": "body"}, capture={"rd": SC + "/id"})
call("get_doc for recents", "get_doc", {"page_id": "${rd}"})
call("list_recent_docs", "list_recent_docs", {})
call("list_recent_docs limit", "list_recent_docs", {"limit": 1})
call("add_favorite_doc", "add_favorite_doc", {"page_id": "${rd}"})
call("list_favorite_docs", "list_favorite_docs", {})
call("list_docs padded", "list_docs", {"limit": 100})
call("search_docs unicode", "search_docs", {"query": "Recent"})
call("search_docs upper", "search_docs", {"query": "RECENT"})
call("search_docs percent", "search_docs", {"query": "%"})

# Time entries with data.
call("log_time a", "log_time", {"task_id": "${mt}", "minutes": 15, "note": "漢字 😀"}, capture={"te": SC + "/id", "tev": SC + "/version"})
call("log_time b", "log_time", {"task_id": "${mt}", "minutes": 1440, "worked_on": "2027-01-02", "billable": True})
call("list_time_entries", "list_time_entries", {"task_id": "${mt}"})
call("log_time note long", "log_time", {"task_id": "${mt}", "minutes": 1, "note": "n" * 2000})
call("log_time minutes float", "log_time", raw=num({"task_id": "${mt}", "minutes": "@m"}, m="1.5"))
call("log_time minutes string", "log_time", {"task_id": "${mt}", "minutes": "5"})
call("update_time_entry", "update_time_entry", raw=num({"entry_id": "${te}", "expected_version": "@v", "minutes": "@m"}, v="${tev}", m="20"))
call("delete_time_entry", "delete_time_entry", {"entry_id": "${te}"})
call("list_time_entries after", "list_time_entries", {"task_id": "${mt}"})

out = os.path.join(sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__)), "w5-w5e-mcp.json")
with open(out, "w") as f:
    json.dump({"version": 1, "name": "w5-w5e-mcp",
               "description": "MCP tool calls on data-rich lists, pagination and odd argument values. Written by w5-w5e-mcp-scenario.py.",
               "origin": "http://127.0.0.1:8888", "vars": {"member_user": "01a23dc1-0000-7000-8000-0000000d8ca2"}, "steps": STEPS}, f, indent=1)
    f.write("\n")
print(out, len(STEPS), "steps")
