#!/usr/bin/env python3
"""Writes the D5 (docs databases) hand scenarios d5-*.json next to this file.

Base: d5-prep.sh (sqlite or pg) prints the --var flags: ws, tok_owner/member/guest/outsider, m_owner/m_member/m_guest (user ids), db_a and db_b (empty
databases as POST /pages kind=database makes them), db_private (the owner's private database), host (a plain
page). Replay: diffh replay --snapshot /tmp/d5/base.sqlite $(cat /tmp/d5/base.vars) d5-<area>.json
"""
import json
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
DB = "/api/v1/workspaces/${ws}/databases"


class Scenario:
    def __init__(self, name):
        self.name = name
        self.steps = []

    def http(self, method, path, body=None, tok="owner", capture=None, raw=None, header=None):
        step = {"kind": "http", "method": method, "path": path, "header": {}}
        if tok:
            step["header"]["authorization"] = "Bearer ${tok_%s}" % tok
        if header:
            step["header"].update(header)
        if body is not None:
            step["json"] = body
        if raw is not None:
            step["text"] = raw
            step["header"].setdefault("content-type", "application/json")
        if capture:
            step["capture"] = capture
        self.steps.append(step)
        return self

    def get(self, db, query="", **kw):
        return self.http("GET", f"{DB}/{db}{query}", **kw)

    def post(self, db, sub, body=None, **kw):
        return self.http("POST", f"{DB}/{db}{sub}", body, **kw)

    def patch(self, db, sub, body=None, **kw):
        return self.http("PATCH", f"{DB}/{db}{sub}", body, **kw)

    def delete(self, db, sub, **kw):
        return self.http("DELETE", f"{DB}/{db}{sub}", **kw)

    def prop(self, db, name, ptype, config=None, var=None, **extra):
        body = {"name": name, "type": ptype, **extra}
        if config is not None:
            body["config"] = config
        return self.post(db, "/properties", body, capture={var: "/id"} if var else None)

    def write(self):
        path = os.path.join(HERE, f"d5-{self.name}.json")
        doc = {"version": 1, "name": f"d5-{self.name}", "origin": "http://127.0.0.1:8888", "vars": {},
               "steps": self.steps}
        with open(path, "w") as out:
            json.dump(doc, out, indent=1, ensure_ascii=False)
            out.write("\n")
        print(f"{path}: {len(self.steps)} steps", file=sys.stderr)


A, B = "${db_a}", "${db_b}"
NOPE = "01a23e23-0000-7000-8000-000000000000"


def options(*names):
    colors = ["red", "green", "blue", "yellow", "purple"]
    return {"options": [{"name": n, "color": colors[i % len(colors)]} for i, n in enumerate(names)]}


def schema():
    s = Scenario("schema")
    s.get(A, capture={"title": "/properties/0/id", "tags": "/properties/1/id", "view": "/views/0/id"})
    # Access and path errors.
    s.get(A, tok=None)
    s.get(NOPE)
    s.get("not-an-id")
    s.http("GET", f"/api/v1/workspaces/not-a-ws/databases/{A}")
    s.get(A, tok="outsider")
    s.get(A, tok="guest")
    s.get(A, tok="member")
    s.get("${db_private}", tok="member")
    s.get("${db_private}")
    s.get("${host}")
    s.get(A, "?tz=Europe/Budapest")
    s.get(A, "?tz=bad%20zone")
    s.get(A, "?tz=")
    s.get(A, "?link=not-an-id")
    s.get(A, f"?link={NOPE}")
    s.get(A, "?unknown=1")
    # Properties of every stored type.
    s.prop(A, "Notes", "text", var="p_text")
    s.prop(A, "Points", "number", {"format": "number_with_commas"}, var="p_number")
    s.prop(A, "Price", "number", {"format": "currency", "currency": "EUR"}, var="p_price")
    s.prop(A, "Stage", "select", options("Idea", "Doing", "Done"), var="p_select")
    s.prop(A, "Labels", "multi_select", options("Red", "Green", "Blue"), var="p_multi")
    s.prop(A, "Progress", "status", var="p_status")
    s.prop(A, "Due", "date", {"date_format": "iso", "time_format": "12h"}, var="p_date")
    s.prop(A, "Owner", "person", var="p_person")
    s.prop(A, "Ok", "checkbox", var="p_check")
    s.prop(A, "Site", "url", var="p_url")
    s.prop(A, "Mail", "email", var="p_email")
    s.prop(A, "Phone", "phone", var="p_phone")
    s.prop(A, "Attachments", "files", var="p_files")
    s.prop(A, "Key", "unique_id", {"prefix": "TSK"}, var="p_unique")
    s.prop(A, "Key 2", "unique_id")
    s.prop(A, "Created", "created_time", var="p_ctime")
    s.prop(A, "Creator", "created_by", var="p_cby")
    s.prop(A, "Edited", "last_edited_time")
    s.prop(A, "Editor", "last_edited_by")
    s.prop(A, "Project", "relation", {"database_id": B, "two_way": True}, var="p_rel")
    s.prop(A, "One project", "relation", {"database_id": B, "limit": "one"}, var="p_rel1")
    s.prop(A, "Self", "relation", {"database_id": A}, var="p_self")
    s.prop(A, "First", "text", position=0)
    s.prop(A, "Far", "text", position=999)
    s.get(A)
    s.get(B)
    # Property errors.
    s.post(A, "/properties", {"type": "text"})
    s.post(A, "/properties", {"name": "   ", "type": "text"})
    s.post(A, "/properties", {"name": "x" * 201, "type": "text"})
    s.post(A, "/properties", {"name": "T", "type": "title"})
    s.post(A, "/properties", {"name": "T"})
    s.post(A, "/properties", {"name": "T", "type": "nope"})
    s.post(A, "/properties", {"name": "T", "type": "text", "extra": 1})
    s.post(A, "/properties", {"name": "T", "type": "text", "position": -1})
    s.post(A, "/properties", {"name": "T", "type": "select", "config": {"options": 5}})
    s.post(A, "/properties", {"name": "T", "type": "select", "config": {"options": [{"name": ""}]}})
    s.post(A, "/properties", {"name": "T", "type": "select", "config": {"options": [{"name": "a", "color": "teal"}]}})
    s.post(A, "/properties", {"name": "T", "type": "status", "config": {"options": [{"name": "a", "group": "x"}]}})
    s.post(A, "/properties", {"name": "T", "type": "number", "config": {"format": "currency"}})
    s.post(A, "/properties", {"name": "T", "type": "number", "config": {"format": "currency", "currency": "eur"}})
    s.post(A, "/properties", {"name": "T", "type": "date", "config": {"date_format": "long"}})
    s.post(A, "/properties", {"name": "T", "type": "relation", "config": {"database_id": NOPE}})
    s.post(A, "/properties", {"name": "T", "type": "relation", "config": {}})
    s.post(A, "/properties", {"name": "T", "type": "relation", "config": {"database_id": "${host}"}})
    s.post(A, "/properties", {"name": "T", "type": "unique_id", "config": {"prefix": "TOOLONGPREFIX"}})
    s.post(A, "/properties", {"name": "T", "type": "text", "config": None})
    s.post(A, "/properties", {"name": "T", "type": "text", "config": {"x": 1}})
    s.post(A, "/properties", {"duplicate_of": "${p_select}", "type": "text"})
    s.post(A, "/properties", {"duplicate_of": "bad"})
    s.post(A, "/properties", {"duplicate_of": NOPE})
    s.post(A, "/properties", {"duplicate_of": "${title}"})
    s.post(A, "/properties", {"duplicate_of": "${p_unique}"})
    s.post(A, "/properties", {"name": "T", "type": "text"}, tok=None)
    s.post(A, "/properties", {"name": "T", "type": "text"}, tok="outsider")
    s.post(A, "/properties", raw="{not json")
    s.post(A, "/properties", raw="null")
    s.post(NOPE, "/properties", {"name": "T", "type": "text"})
    # Duplicates.
    s.post(A, "/properties", {"duplicate_of": "${p_select}"}, capture={"p_select2": "/id"})
    s.post(A, "/properties", {"duplicate_of": "${p_rel}", "name": "Rel copy"})
    s.post(A, "/properties", {"duplicate_of": "${p_status}", "name": "  Copied  "})
    # Updates.
    s.patch(A, "/properties/${p_text}", {"name": "Notes!"})
    s.patch(A, "/properties/${p_text}", {"position": 1})
    s.patch(A, "/properties/${p_text}", {"position": -1})
    s.patch(A, "/properties/${p_text}", {"name": ""})
    s.patch(A, "/properties/${p_text}", {"type": "number", "dry_run": True})
    s.patch(A, "/properties/${p_text}", {"type": "number", "config": {}})
    s.patch(A, "/properties/${p_text}", {"type": "title"})
    s.patch(A, "/properties/${title}", {"type": "text"})
    s.patch(A, "/properties/${title}", {"name": "Task"})
    s.patch(A, "/properties/${p_select}", {"config": options("Idea", "Doing")})
    s.patch(A, "/properties/${p_select}", {"config": {"options": "x"}})
    s.patch(A, "/properties/${p_number}", {"config": {"format": "percent"}})
    s.patch(A, "/properties/${p_unique}", {"config": {"prefix": "T"}})
    s.patch(A, "/properties/${p_rel}", {"config": {"database_id": B, "two_way": False}})
    s.patch(A, "/properties/${p_rel}", {"config": {"database_id": B, "two_way": True}})
    s.patch(A, "/properties/" + NOPE, {"name": "x"})
    s.patch(A, "/properties/bad", {"name": "x"})
    s.patch(A, "/properties/${p_text}", {"dry_run": None})
    s.patch(A, "/properties/${p_text}", {"unknown": 1})
    s.get(A)
    s.get(B)
    # Views of every type.
    s.post(A, "/views", {"name": "Board", "type": "board", "config": {
        "columns": [], "sorts": [], "filter": {"op": "and", "children": []}, "group_by": "${p_select}"}},
        capture={"v_board": "/id"})
    s.post(A, "/views", {"name": "Calendar", "type": "calendar"}, capture={"v_cal": "/id"})
    s.post(A, "/views", {"name": "Gallery", "type": "gallery"}, capture={"v_gallery": "/id"})
    s.post(A, "/views", {"name": "Timeline", "type": "timeline"}, capture={"v_timeline": "/id"})
    s.post(A, "/views", {"name": "List", "type": "list"}, capture={"v_list": "/id"})
    s.post(A, "/views", {"name": "Form", "type": "form"}, capture={"v_form": "/id"})
    s.post(A, "/views", {"name": "Copy", "type": "table", "duplicate_of": "${view}"})
    s.post(A, "/views", {"name": "Filtered", "type": "table", "config": {
        "columns": [{"property_id": "${title}", "width": 300, "hidden": False}],
        "sorts": [{"property_id": "${p_number}", "direction": "desc"}, {"property_id": "${title}", "direction": "asc"}],
        "filter": {"op": "or", "children": [
            {"property_id": "${p_number}", "operator": ">", "value": 3},
            {"property_id": "${p_check}", "operator": "is", "value": True},
            {"op": "and", "children": [
                {"property_id": "${p_text}", "operator": "contains", "value": "x"},
                {"property_id": "${p_date}", "operator": "before", "value": "today"}]}]},
        "wrap_cells": True, "calculations": {"${p_number}": "sum"}}}, capture={"v_filtered": "/id"})
    s.post(A, "/views", {"name": "Bad", "type": "table", "config": {"columns": 5}})
    s.post(A, "/views", {"name": "Bad", "type": "table", "config": {
        "columns": [], "sorts": [{"property_id": "${p_files}", "direction": "asc"}],
        "filter": {"op": "and", "children": []}}})
    s.post(A, "/views", {"name": "Bad", "type": "table", "config": {
        "columns": [], "sorts": [], "filter": {"op": "and", "children": [
            {"property_id": "${p_number}", "operator": "contains", "value": "x"}]}}})
    s.post(A, "/views", {"name": "Bad", "type": "nope"})
    s.post(A, "/views", {"name": "", "type": "table"})
    s.post(A, "/views", {"name": "Dup", "type": "table", "duplicate_of": "bad"})
    s.post(A, "/views", {"name": "Dup", "type": "table", "duplicate_of": NOPE})
    s.post(A, "/views", {"name": "Board", "type": "board", "config": {
        "columns": [], "sorts": [], "filter": {"op": "and", "children": []}, "group_by": "${p_text}"}})
    s.patch(A, "/views/${v_board}", {"name": "Kanban", "position": 0})
    s.patch(A, "/views/${v_filtered}", {"config": {
        "columns": [], "sorts": [], "filter": {"op": "and", "children": [
            {"property_id": "${p_multi}", "operator": "contains", "value": ["me"]}]}}})
    s.patch(A, "/views/${v_cal}", {"config": {"columns": [], "sorts": [], "filter": {"op": "and", "children": []},
                                             "date_property_id": "${p_date}", "calendar_mode": "week"}})
    s.patch(A, "/views/${v_gallery}", {"config": {"columns": [], "sorts": [], "filter": {"op": "and", "children": []},
                                                 "card_size": "large", "card_preview": {"files": "${p_files}"}}})
    s.patch(A, "/views/${v_timeline}", {"config": {"columns": [], "sorts": [], "filter": {"op": "and", "children": []},
                                                  "start_property_id": "${p_date}", "zoom": "week"}})
    s.patch(A, "/views/${v_list}", {"config": {"bad": 1}})
    s.patch(A, "/views/${v_list}", {"position": -2})
    s.patch(A, "/views/" + NOPE, {"name": "x"})
    s.patch(A, "/views/bad", {"name": "x"})
    s.patch(A, "/views/${v_list}?link_id=bad", {"name": "x"})
    s.delete(A, "/views/${v_list}")
    s.delete(A, "/views/${v_list}")
    s.delete(A, "/views/bad")
    s.get(B, capture={"b_view": "/views/0/id"})
    s.delete(B, "/views/${b_view}")
    # Linked views.
    s.post(A, "/links", {"host_page_id": "${host}"}, capture={"link": "/link/id"})
    s.post(A, "/links", {"host_page_id": "${host}", "from_view_id": "${v_board}"}, capture={"link2": "/link/id"})
    s.post(A, "/links", {"host_page_id": "bad"})
    s.post(A, "/links", {"host_page_id": NOPE})
    s.post(A, "/links", {"host_page_id": "${host}", "from_view_id": NOPE})
    s.post(A, "/links", {"host_page_id": "${host}", "from_view_id": "bad"})
    s.post(A, "/links", {})
    s.get(A, "?link=${link}")
    s.post(A, "/views", {"name": "Link table", "type": "table", "link_id": "${link}"}, capture={"lv": "/id"})
    s.post(A, "/views", {"name": "Link x", "type": "table", "link_id": NOPE})
    s.patch(A, "/views/${lv}?link_id=${link}", {"name": "Linked!"})
    s.patch(A, "/views/${lv}", {"name": "Own?"})
    s.delete(A, "/views/${lv}?link_id=${link}")
    s.get(A, "?link=${link}", capture={"lv0": "/views/0/id"})
    s.delete(A, "/views/${lv0}?link_id=${link}")
    s.delete(A, "/links/${link2}")
    s.delete(A, "/links/${link2}")
    s.delete(A, "/links/bad")
    # Deletes.
    s.delete(A, "/properties/${p_select}")
    s.delete(A, "/properties/${p_rel}")
    s.delete(A, "/properties/${title}")
    s.delete(A, "/properties/" + NOPE)
    s.delete(A, "/properties/bad")
    s.delete(A, "/properties/${p_text}", tok=None)
    s.get(A)
    s.get(B)
    s.get(A, "?link=${link}")
    return s


def rows():
    s = Scenario("rows")
    s.get(A, capture={"title": "/properties/0/id", "tags": "/properties/1/id"})
    s.prop(A, "Notes", "text", var="p_text")
    s.prop(A, "Points", "number", var="p_number")
    s.prop(A, "Stage", "select", options("Idea", "Doing", "Done"), var="p_select")
    s.get(A, capture={"o_idea": "/properties/4/config/options/0/id", "o_doing": "/properties/4/config/options/1/id"})
    s.prop(A, "Labels", "multi_select", options("Red", "Green"), var="p_multi")
    s.get(A, capture={"o_red": "/properties/5/config/options/0/id", "o_green": "/properties/5/config/options/1/id"})
    s.prop(A, "Progress", "status", var="p_status")
    s.prop(A, "Due", "date", var="p_date")
    s.prop(A, "Owner", "person", var="p_person")
    s.prop(A, "Ok", "checkbox", var="p_check")
    s.prop(A, "Site", "url", var="p_url")
    s.prop(A, "Mail", "email", var="p_email")
    s.prop(A, "Phone", "phone", var="p_phone")
    s.prop(A, "Files", "files", var="p_files")
    s.prop(A, "Key", "unique_id", {"prefix": "T"}, var="p_unique")
    s.prop(A, "Project", "relation", {"database_id": B, "two_way": True}, var="p_rel")
    s.prop(A, "Created", "created_time")
    s.post(B, "/rows", {"title": "Apollo"}, capture={"b1": "/id"})
    s.post(B, "/rows", {"title": "Gemini"}, capture={"b2": "/id"})
    # Rows with every value type.
    s.post(A, "/rows", {"title": "First", "icon": "🚀", "values": {
        "${p_text}": "hello", "${p_number}": 3, "${p_select}": "${o_idea}", "${p_multi}": ["${o_red}", "${o_green}"],
        "${p_date}": {"start": "2026-11-10", "end": "2026-11-12"}, "${p_check}": True,
        "${p_url}": "https://example.com/a?b=c", "${p_email}": "a@example.com", "${p_phone}": "+36 1 234 5678",
        "${p_rel}": ["${b1}", "${b2}"]}}, capture={"r1": "/id"})
    s.post(A, "/rows", {"title": "Second", "values": {"${p_number}": 2.5, "${p_date}": {"start": "2026-11-10T08:30:00Z"},
                                                    "${p_person}": ["${m_owner}"]}}, capture={"r2": "/id"})
    s.post(A, "/rows", {"title": "Top", "after_row_id": None}, capture={"r3": "/id"})
    s.post(A, "/rows", {"title": "After first", "after_row_id": "${r1}"}, capture={"r4": "/id"})
    s.post(A, "/rows", {}, capture={"r5": "/id"})
    s.post(A, "/rows", {"values": {"${p_number}": 1e16, "${p_text}": ""}})
    s.post(A, "/rows", {"values": {"${p_number}": -0.000001}})
    s.post(A, "/rows", {"values": {"${p_number}": 12345678901234567890}})
    # Row errors.
    s.post(A, "/rows", {"after_row_id": "bad"})
    s.post(A, "/rows", {"after_row_id": NOPE})
    s.post(A, "/rows", {"values": {"bad": 1}})
    s.post(A, "/rows", {"values": {NOPE: 1}})
    s.post(A, "/rows", {"values": {"${p_number}": "x"}})
    s.post(A, "/rows", {"values": {"${p_select}": "no-such-option"}})
    s.post(A, "/rows", {"values": {"${p_multi}": ["${o_red}", "${o_red}"]}})
    s.post(A, "/rows", {"values": {"${p_date}": {"start": "2026-13-01"}}})
    s.post(A, "/rows", {"values": {"${p_date}": {"start": "2026-11-12", "end": "2026-11-10"}}})
    s.post(A, "/rows", {"values": {"${p_person}": ["${m_guest}"]}})
    s.post(A, "/rows", {"values": {"${p_person}": [NOPE]}})
    s.post(A, "/rows", {"values": {"${p_url}": "javascript:alert(1)"}})
    s.post(A, "/rows", {"values": {"${p_email}": "not-an-email"}})
    s.post(A, "/rows", {"values": {"${p_unique}": 5}})
    s.post(A, "/rows", {"values": {"${p_rel}": [NOPE]}})
    s.post(A, "/rows", {"values": {"${p_check}": False}})
    s.post(A, "/rows", {"values": {"${p_files}": [{"file_id": NOPE, "name": "x"}]}})
    s.post(A, "/rows", {"values": {"${title}": "x"}})
    s.post(A, "/rows", {"title": "x" * 501})
    s.post(A, "/rows", {"icon": "x" * 65})
    s.post(A, "/rows", {"title": None})
    s.post(A, "/rows", {"values": None})
    s.post(A, "/rows", {"template_id": "bad"})
    s.post(A, "/rows", {"template_id": NOPE})
    s.post(A, "/rows", {"unknown": 1})
    s.post(A, "/rows", {}, tok=None)
    s.post(A, "/rows", {}, tok="outsider")
    s.post(A, "/rows", {}, tok="member")
    s.post(A, "/rows", {}, tok="guest")
    s.post("${db_private}", "/rows", {"title": "mine"})
    s.post("${db_private}", "/rows", {"title": "not yours"}, tok="member")
    # Values.
    s.patch(A, "/rows/${r1}/values", {"${p_text}": "changed", "${p_number}": None, "${p_check}": None})
    s.patch(A, "/rows/${r2}/values", {"${p_status}": "x"})
    s.patch(A, "/rows/${r2}/values", {"${p_rel}": None})
    s.patch(A, "/rows/${r2}/values", {"${p_rel}": ["${b2}"]})
    s.patch(B, "/rows/${b2}/values", {})
    s.patch(A, "/rows/${r2}/values", {"bad": 1})
    s.patch(A, "/rows/${r2}/values", {})
    s.patch(A, "/rows/" + NOPE + "/values", {"${p_text}": "x"})
    s.patch(A, "/rows/bad/values", {"${p_text}": "x"})
    s.http("PATCH", f"{DB}/{A}/rows/${{r2}}/values", raw="[1]")
    s.http("PATCH", f"{DB}/{A}/rows/${{r2}}/values", raw="null")
    s.patch(A, "/rows/${r2}/values", {"${p_text}": "x"}, tok="member")
    # Moves.
    s.post(A, "/rows/${r1}/move", {"after_row_id": None})
    s.post(A, "/rows/${r3}/move", {"after_row_id": "${r2}", "values": {"${p_select}": "${o_doing}"}})
    s.post(A, "/rows/${r3}/move", {"after_row_id": "${r3}"})
    s.post(A, "/rows/${r3}/move", {"after_row_id": NOPE})
    s.post(A, "/rows/${r3}/move", {"after_row_id": "bad"})
    s.post(A, "/rows/${r3}/move", {})
    s.post(A, "/rows/${r3}/move", {"after_row_id": None, "values": {"${p_number}": "x"}})
    s.post(A, "/rows/" + NOPE + "/move", {"after_row_id": None})
    s.get(A)
    s.get(B)
    # Trash.
    s.post(A, "/rows/trash", {"row_ids": ["${r4}", "${r5}", NOPE]})
    s.post(A, "/rows/trash", {"row_ids": ["${r4}"]})
    s.post(A, "/rows/trash", {"row_ids": []})
    s.post(A, "/rows/trash", {"row_ids": ["bad"]})
    s.post(A, "/rows/trash", {})
    s.post(A, "/rows/trash", {"row_ids": ["${r4}"]}, tok=None)
    s.patch(A, "/rows/${r4}/values", {"${p_text}": "x"})
    s.get(A)
    s.get(A, "?tz=America/New_York")
    s.get(B)
    return s


def templates():
    s = Scenario("templates")
    s.get(A, capture={"title": "/properties/0/id", "view": "/views/0/id"})
    s.prop(A, "Owner", "person", var="p_person")
    s.prop(A, "Due", "date", var="p_date")
    s.prop(A, "Notes", "text", var="p_text")
    s.prop(A, "Key", "unique_id", var="p_unique")
    s.prop(A, "Project", "relation", {"database_id": B}, var="p_rel")
    s.post(B, "/rows", {"title": "Apollo"}, capture={"b1": "/id"})
    s.post(A, "/rows", {"title": "Source", "icon": "📄", "values": {"${p_text}": "from row", "${p_rel}": ["${b1}"]}},
           capture={"src": "/id"})
    s.post(A, "/templates", {"name": "Empty"}, capture={"t1": "/id"})
    s.post(A, "/templates", {"name": "From row", "from_row_id": "${src}"}, capture={"t2": "/id"})
    s.post(A, "/templates", {"name": "Bad", "from_row_id": "bad"})
    s.post(A, "/templates", {"name": "Bad", "from_row_id": NOPE})
    s.post(A, "/templates", {"name": ""})
    s.post(A, "/templates", {"name": "x" * 201})
    s.post(A, "/templates", {})
    s.post(A, "/templates", {"name": "x"}, tok=None)
    s.post(NOPE, "/templates", {"name": "x"})
    # Template values with placeholders.
    s.patch(A, "/rows/${t1}/values", {"${p_person}": ["me", "${m_owner}"], "${p_date}": "today", "${p_text}": "tpl"})
    s.patch(A, "/rows/${t2}/values", {"${p_date}": {"start": "today", "end": None}})
    s.patch(A, "/rows/${t2}/values", {"${p_date}": {"start": "today", "extra": 1}})
    s.post(A, "/templates", {"name": "Copy of t1", "from_row_id": "${t1}"}, capture={"t3": "/id"})
    s.get(A)
    # Rows from templates.
    s.post(A, "/rows", {"template_id": "${t1}", "today": "2026-11-10"})
    s.post(A, "/rows", {"template_id": "${t2}", "title": "Mine", "values": {"${p_text}": "own"}})
    s.post(A, "/rows", {"template_id": "${t1}", "today": "2026-11-10T10:00:00Z"})
    s.post(A, "/rows", {"template_id": "${t1}", "today": "bad"})
    s.post(A, "/rows", {"template_id": "${src}"})
    # Default template of a view.
    s.patch(A, "/views/${view}", {"config": {"columns": [], "sorts": [], "filter": {"op": "and", "children": []},
                                             "default_template_id": "${t1}"}})
    s.patch(A, "/views/${view}", {"config": {"columns": [], "sorts": [], "filter": {"op": "and", "children": []},
                                             "default_template_id": NOPE}})
    s.patch(A, "/views/${view}", {"config": {"columns": [], "sorts": [], "filter": {"op": "and", "children": []},
                                             "default_template_id": "${t3}"}})
    # Updates and deletes.
    s.patch(A, "/templates/${t3}", {"name": "Renamed", "position": 0})
    s.patch(A, "/templates/${t3}", {"position": 99})
    s.patch(A, "/templates/${t3}", {"position": -1})
    s.patch(A, "/templates/${t3}", {"name": " "})
    s.patch(A, "/templates/" + NOPE, {"name": "x"})
    s.patch(A, "/templates/bad", {"name": "x"})
    s.patch(A, "/templates/${src}", {"name": "x"})
    s.delete(A, "/templates/${t3}")
    s.delete(A, "/templates/${t3}")
    s.delete(A, "/templates/bad")
    s.get(A)
    s.delete(A, "/properties/${p_person}")
    s.get(A)
    return s


FORMULA_PREVIEWS = [
    "1 + 2 * 3", "2 ^ 3 ^ 2", "-2 ^ 2", "10 % 3", "7 / 2", "1 / 0", "0.1 + 0.2", "1e16 * 10", "pi()", "e()",
    "round(pi(), 3)", "round(1234.5678, -2)", "sqrt(2)", "sign(-3)", "abs(-0)", "ceil(1.2)", "floor(-1.2)",
    "min(3, [1, 2], 5)", "max([])", "sum([])", "mean([1, 2, 4])", "median([5, 1, 3, 2])", "toNumber(\" 42 \")",
    "toNumber(\"0x10\")", "toNumber(true)", "toNumber(\"1e400\")",
    "\"a\" + \"b\"", "upper(\"straße\")", "lower(\"ÀÉ\")", "trim(\"  x  \")", "length(\"héllo\")",
    "substring(\"hello\", 1, 3)", "substring(\"hello\", -2)", "replace(\"aaa\", \"a\", \"b\")",
    "replaceAll(\"aaa\", \"a\", \"bb\")", "repeat(\"ab\", 3)", "repeat(\"x\", 10001)", "split(\"a,b,,c\", \",\")",
    "split(\"héllo\")", "join([1, 2, 3], \"-\")", "format(1.5)", "format([true, false])", "contains(\"abc\", \"\")",
    "link(\"x\", \"https://example.com\")", "empty(\"\")", "empty(0)", "empty([])", "equal(1, 1)", "1 == 1 and 2 != 3",
    "not true or false", "!(1 < 2)", "\"b\" > \"a\"", "if(1 > 2, \"yes\", \"no\")", "1 > 2 ? 1 : 2",
    "ifs(false, 1, true, 2, 3)", "ifs(false, 1)", "let(x, 3, x * x)", "lets(a, 1, b, 2, a + b)",
    "[1, 2, 3].map(current * index)", "[1, 2, 3].filter(current > 1)", "[1, 2, 3].find(current > 5)",
    "[1, 2, 3].findIndex(current == 2)", "[1, 2, 3].some(current > 2)", "[1, 2, 3].every(current > 0)",
    "at([1, 2, 3], -1)", "at([1, 2, 3], 5)", "first([])", "last([\"a\", \"b\"])", "slice([1, 2, 3, 4], 1, -1)",
    "concat([1], [2, 3])", "sort([3, 1, 2])", "sort([\"b\", \"a\"])", "reverse([1, 2])", "unique([1, 1, 2])",
    "includes([1, 2], 2)", "flat([[1, 2], [3]])", "id()", "parseDate(\"2026-01-31\")",
    "parseDate(\"2026-01-31T14:30\")", "parseDate(\"2026-01-31T14:30:15.5+02:00\")", "parseDate(\"nope\")",
    "dateAdd(parseDate(\"2024-01-31\"), 1, \"months\")", "dateAdd(parseDate(\"2024-02-29\"), 1, \"years\")",
    "dateAdd(parseDate(\"2026-03-29T00:30\"), 2, \"hours\")", "dateSubtract(parseDate(\"2026-01-01\"), 1, \"quarters\")",
    "dateAdd(parseDate(\"2026-01-01\"), 1e8, \"days\")", "dateAdd(parseDate(\"2026-01-01\"), 1, \"fortnights\")",
    "dateBetween(parseDate(\"2026-03-31\"), parseDate(\"2026-01-31\"), \"months\")",
    "dateBetween(parseDate(\"2026-01-01\"), parseDate(\"2026-03-01T12:00\"), \"days\")",
    "dateBetween(parseDate(\"2026-01-01\"), parseDate(\"2025-01-02\"), \"years\")",
    "dateBetween(parseDate(\"2026-01-01T10:00\"), parseDate(\"2026-01-01\"), \"minutes\")",
    "dateRange(parseDate(\"2026-02-01\"), parseDate(\"2026-01-01\"))",
    "dateRange(parseDate(\"2026-02-01\"), parseDate(\"2026-01-01T10:00\"))",
    "dateStart(dateRange(parseDate(\"2026-02-01\"), parseDate(\"2026-01-01\")))",
    "dateEnd(parseDate(\"2026-01-01\"))",
    "formatDate(parseDate(\"2026-03-08T15:04\"), \"dddd, MMMM D YYYY h:mm A [at] HH [YY]\")",
    "year(parseDate(\"2026-03-08\")) * 10000 + month(parseDate(\"2026-03-08\")) * 100 + date(parseDate(\"2026-03-08\"))",
    "day(parseDate(\"2026-03-08\"))", "week(parseDate(\"2026-01-01\"))", "hour(parseDate(\"2026-01-01T23:15Z\"))",
    "timestamp(parseDate(\"2026-01-01\"))", "fromTimestamp(0)", "fromTimestamp(1e20)", "toNumber(parseDate(\"1970-01-02\"))",
    "today() == today()",
    # Errors.
    "", "1 +", "(1", "\"open", "\"bad \\q\"", "1 + \"a\"", "[1, \"a\"]", "nope(1)", "x", "current",
    "prop(\"Missing\")", "prop(\"01a23e23-0000-7000-8000-000000000000\")", "prop(Points)", "if(1, 2, 3)",
    "substring(1)", "sum(\"a\")", "sort([[1]])", "1 < true", "dateAdd(today(), 1, \"eons\")", "lets(a, 1, 2, 3)",
    "#", "1 2", "a.b", "[1,2].map()", "€ + 1", "\"é\" + 1", "99999999999999999999999999999999999999999" + "9" * 300,
]


def formulas():
    s = Scenario("formulas")
    s.get(A, capture={"title": "/properties/0/id", "tags": "/properties/1/id"})
    s.prop(B, "Score", "number", var="b_score")
    s.prop(B, "Won", "checkbox", var="b_won")
    s.prop(B, "When", "date", var="b_when")
    s.prop(B, "Who", "person", var="b_who")
    s.post(B, "/rows", {"title": "Apollo", "values": {"${b_score}": 5, "${b_won}": True,
                                                    "${b_when}": {"start": "2026-01-05"}, "${b_who}": ["${m_owner}"]}},
           capture={"b1": "/id"})
    s.post(B, "/rows", {"title": "Gemini", "values": {"${b_score}": 2.5,
                                                    "${b_when}": {"start": "2026-02-01T10:00:00Z", "end": "2026-02-03T10:00:00Z"}}},
           capture={"b2": "/id"})
    s.post(B, "/rows", {"title": "", "values": {"${b_score}": -1}}, capture={"b3": "/id"})
    s.prop(A, "Points", "number", var="p_number")
    s.prop(A, "Notes", "text", var="p_text")
    s.prop(A, "Due", "date", var="p_date")
    s.prop(A, "Ok", "checkbox", var="p_check")
    s.prop(A, "Stage", "select", options("Idea", "Doing"), var="p_select")
    s.get(A, capture={"o_idea": "/properties/6/config/options/0/id"})
    s.prop(A, "Owner", "person", var="p_person")
    s.prop(A, "Progress", "status", var="p_status")
    s.prop(A, "Key", "unique_id", var="p_unique")
    s.prop(A, "Project", "relation", {"database_id": B}, var="p_rel")
    funcs = ["show_original", "show_unique", "count_all", "count_values", "count_unique", "count_empty",
             "count_not_empty", "percent_empty", "percent_not_empty", "sum", "average", "median", "min", "max", "range",
             "checked", "unchecked", "percent_checked", "percent_unchecked"]
    for f in funcs:
        target = "${b_won}" if "checked" in f else "${b_score}"
        s.prop(A, f"R {f}", "rollup", {"relation_property_id": "${p_rel}", "target_property_id": target, "function": f},
               var=f"r_{f}")
    for f in ["earliest_date", "latest_date", "date_range", "show_original", "count_values"]:
        s.prop(A, f"D {f}", "rollup", {"relation_property_id": "${p_rel}", "target_property_id": "${b_when}", "function": f})
    s.prop(A, "Names", "rollup", {"relation_property_id": "${p_rel}", "target_property_id": "${b_who}",
                                  "function": "show_original"})
    s.prop(A, "Titles", "rollup", {"relation_property_id": "${p_rel}", "target_property_id": "${title}",
                                   "function": "show_unique"})
    # Rollup config errors.
    s.prop(A, "Bad", "rollup", {"relation_property_id": "${p_text}", "target_property_id": "${b_score}", "function": "sum"})
    s.prop(A, "Bad", "rollup", {"relation_property_id": "${p_rel}", "target_property_id": NOPE, "function": "sum"})
    s.prop(A, "Bad", "rollup", {"relation_property_id": "${p_rel}", "target_property_id": "${b_won}", "function": "sum"})
    s.prop(A, "Bad", "rollup", {"relation_property_id": "${p_rel}", "target_property_id": "${b_score}", "function": "nope"})
    s.prop(A, "Bad", "rollup", {"relation_property_id": "${p_rel}"})
    # Rows.
    s.post(A, "/rows", {"title": "Alpha", "values": {"${p_number}": 4, "${p_text}": "  Hello World ", "${p_check}": True,
                                                   "${p_date}": {"start": "2026-11-10"}, "${p_select}": "${o_idea}",
                                                   "${p_person}": ["${m_owner}", "${m_member}"],
                                                   "${p_rel}": ["${b1}", "${b2}", "${b3}"]}}, capture={"r1": "/id"})
    s.post(A, "/rows", {"title": "Beta", "values": {"${p_number}": 0, "${p_date}": {"start": "2026-03-28T23:30:00Z"},
                                                  "${p_rel}": ["${b2}"]}}, capture={"r2": "/id"})
    s.post(A, "/rows", {"title": "Gamma"}, capture={"r3": "/id"})
    # Formula properties.
    exprs = {
        "F total": 'prop("Points") * 2 + 1',
        "F label": 'prop("Name") + ": " + format(prop("Points"))',
        "F upper": 'upper(trim(prop("Notes")))',
        "F due": 'dateAdd(prop("Due"), 1, "weeks")',
        "F stage": 'prop("Stage") + "/" + prop("Progress")',
        "F people": 'prop("Owner").name().join(", ")',
        "F emails": 'email(prop("Owner"))',
        "F pages": 'prop("Project")',
        "F titles": 'prop("Project").map(current.id()).length()',
        "F rollup": 'prop("R sum") * 2',
        "F list": 'prop("R show_original")',
        "F key": 'prop("Key") + 1',
        "F empty": '',
        "F bool": 'prop("Ok") and prop("Points") > 1',
        "F date part": 'formatDate(prop("Due"), "YYYY-MM-DD HH:mm")',
        "F chain": 'prop("F total") + prop("F rollup")',
        "F by id": 'prop("${p_number}") / 4',
        "F div": 'prop("Points") / prop("Points")',
    }
    for name, expr in exprs.items():
        s.prop(A, name, "formula", {"expression": expr}, var="f_" + name.split()[1])
    # Formula errors on save.
    s.prop(A, "F bad", "formula", {"expression": 'prop("Points") +'})
    s.prop(A, "F bad", "formula", {"expression": 'prop("Nope")'})
    s.prop(A, "F bad", "formula", {"expression": 'prop("Files")'})
    s.prop(A, "F bad", "formula", {"expression": 1})
    s.prop(A, "F bad", "formula", {"expression": "1", "result_type": "list<nope>"})
    s.prop(A, "F bad", "formula", {"expression": "1", "extra": True})
    s.prop(A, "F bad", "formula", {"expression": '"é" + 1'})
    s.prop(A, "F bad", "formula")
    s.get(A)
    s.get(A, "?tz=Europe/Budapest")
    s.get(A, "?tz=Pacific/Kiritimati")
    s.get(A, "?tz=Mars/Olympus")
    s.get(A, "?tz=bad%20zone")
    # Update a formula, then a cycle, then retype through a type change and a deletion.
    s.patch(A, "/properties/${f_total}", {"config": {"expression": 'prop("Points") * 3'}})
    s.patch(A, "/properties/${f_total}", {"config": {"expression": 'prop("F chain")'}})
    s.patch(A, "/properties/${f_total}", {"config": {"expression": 'prop("F total")'}})
    s.patch(A, "/properties/${f_total}", {"name": "F total renamed"})
    s.patch(A, "/properties/${p_number}", {"type": "text", "dry_run": True})
    s.patch(A, "/properties/${p_number}", {"type": "text"})
    s.get(A)
    s.delete(A, "/properties/${p_text}")
    s.get(A)
    s.patch(A, "/properties/${f_upper}", {"type": "number"})
    s.patch(A, "/properties/${p_check}", {"type": "formula"})
    s.get(A)
    # Preview.
    for expr in FORMULA_PREVIEWS:
        s.post(A, "/formula/preview", {"expression": expr})
    for tz in ["Europe/Budapest", "America/New_York", "Asia/Kolkata", "Mars/Olympus"]:
        s.post(A, f"/formula/preview?tz={tz}", {"expression": 'formatDate(prop("Due"), "YYYY-MM-DD HH:mm dddd")'})
        s.post(A, f"/formula/preview?tz={tz}", {"expression": 'hour(parseDate("2026-01-01T12:00")) + day(prop("Due"))'})
        s.post(A, f"/formula/preview?tz={tz}", {"expression": 'dateBetween(prop("Due"), parseDate("2026-01-01"), "hours")'})
    s.post(A, "/formula/preview", {"expression": 'prop("F rollup")', "property_id": "${f_total}"})
    s.post(A, "/formula/preview", {"expression": 'prop("F total renamed")', "property_id": "${f_total}"})
    s.post(A, "/formula/preview", {"expression": "1", "property_id": NOPE})
    s.post(A, "/formula/preview", {"expression": "1", "property_id": "nope"})
    s.post(A, "/formula/preview?tz=a%20b", {"expression": "1"})
    s.post(A, "/formula/preview?nope=1", {"expression": "1"})
    s.post(A, "/formula/preview", {"expression": 1})
    s.post(A, "/formula/preview", {})
    s.post(A, "/formula/preview", {"expression": "1", "extra": 1})
    s.post(NOPE, "/formula/preview", {"expression": "1"})
    s.post(A, "/formula/preview", {"expression": "1"}, tok="guest")
    s.post(A, "/formula/preview", {"expression": "1"}, tok=None)
    s.post("${db_private}", "/formula/preview", {"expression": "1"}, tok="member")
    # Rollup over a rollup, and its depth limit.
    s.prop(B, "Back", "relation", {"database_id": A}, var="b_back")
    s.patch(B, "/rows/${b1}/values", {"${b_back}": ["${r1}"]})
    s.prop(B, "Back sum", "rollup", {"relation_property_id": "${b_back}", "target_property_id": "${r_sum}",
                                     "function": "sum"}, var="b_backsum")
    s.prop(A, "Deep", "rollup", {"relation_property_id": "${p_rel}", "target_property_id": "${b_backsum}",
                                 "function": "sum"})
    s.get(B)
    s.get(A)
    s.delete(A, "/properties/${p_rel}")
    s.get(A)
    return s


def actions():
    s = Scenario("actions")
    s.get(A, capture={"title": "/properties/0/id", "tags": "/properties/1/id", "view": "/views/0/id"})
    s.get(B, capture={"b_title": "/properties/0/id"})
    s.prop(A, "Points", "number", var="p_number")
    s.prop(A, "Owner", "person", var="p_person")
    s.prop(A, "Due", "date", var="p_date")
    s.prop(A, "Done", "checkbox", var="p_check")
    s.prop(A, "Notes", "text", var="p_text")
    s.prop(A, "Files", "files", var="p_files")
    s.prop(A, "Key", "unique_id", var="p_unique")
    s.prop(B, "Source", "relation", {"database_id": A}, var="b_rel")
    s.prop(B, "When", "date", var="b_when")
    s.post(A, "/rows", {"title": "Pressed", "values": {"${p_number}": 1}}, capture={"r1": "/id"})
    # Buttons.
    s.prop(A, "Finish", "button", {"label": "  Finish  ", "confirm": "  Sure?  ", "actions": [
        {"type": "set_values", "values": {"${p_check}": True, "${p_person}": ["me", "${m_member}", "me"],
                                          "${p_date}": "today", "${p_number}": 2.50, "01a23e23-0000-7000-8000-000000000000": 1}},
        {"type": "add_row", "database_id": B, "values": {"${b_title}": "  Follow up  ", "${b_rel}": "this_row",
                                                          "${b_when}": {"start": "today", "end": None}}},
        {"type": "open_url", "url": "https://example.com/done"}]}, var="btn")
    s.prop(A, "Stamp", "button", {"actions": [{"type": "set_values", "values": {"${p_date}": "now"}}]}, var="btn_now")
    s.prop(A, "Plain", "button", var="btn_plain")
    s.prop(A, "Bad value", "button", {"actions": [{"type": "set_values", "values": {"${p_number}": "x"}}]}, var="btn_bad")
    s.prop(A, "Bad add", "button", {"actions": [{"type": "set_values", "values": {"${p_check}": True}},
                                               {"type": "add_row", "database_id": B, "values": {"${b_when}": "x"}}]},
           var="btn_badadd")
    s.prop(A, "Other db", "button", {"actions": [{"type": "add_row", "database_id": "${db_private}"}]}, var="btn_private")
    s.prop(A, "Self", "button", {"actions": [{"type": "add_row", "database_id": A, "values": {"${title}": 5}}]},
           var="btn_self")
    # Button config errors.
    for config in [{"actions": [{"type": "open_url", "url": "ftp://x"}]},
                   {"actions": [{"type": "open_url", "url": "https://a.example"}, {"type": "open_url", "url": "https://b.example"}]},
                   {"actions": [{"type": "set_values"}]}, {"actions": [{"type": "nope"}]},
                   {"actions": [{"type": "set_values", "values": {"not-an-id": 1}}]},
                   {"actions": [{"type": "set_values", "values": {}, "extra": 1}]},
                   {"actions": [{"type": "add_row", "values": {}}]},
                   {"actions": [{"type": "open_url"}] * 6}, {"label": "x" * 201}, {"confirm": "x" * 501},
                   {"confirm": "   "}, {"label": None}, {"actions": None}, {"actions": [None]}, {"extra": 1}, [], "x"]:
        s.prop(A, "Bad", "button", config)
    s.get(A)
    # Presses.
    s.post(A, "/rows/${r1}/press/${btn}", {"today": "2026-11-20"})
    s.post(A, "/rows/${r1}/press/${btn}", {})
    s.post(A, "/rows/${r1}/press/${btn_plain}", {})
    s.post(A, "/rows/${r1}/press/${btn_bad}", {})
    s.post(A, "/rows/${r1}/press/${btn_badadd}", {})
    s.post(A, "/rows/${r1}/press/${btn_private}", {}, tok="member")
    s.post(A, "/rows/${r1}/press/${btn_self}", {})
    s.post(A, "/rows/${r1}/press/${btn}", {"today": "2026-11-20T10:00:00Z"})
    s.post(A, "/rows/${r1}/press/${btn}", {"today": "nope"})
    s.post(A, "/rows/${r1}/press/${btn}", {"extra": 1})
    s.post(A, "/rows/${r1}/press/${btn}", None)
    s.post(A, "/rows/${r1}/press/${p_number}", {})
    s.post(A, "/rows/${r1}/press/" + NOPE, {})
    s.post(A, "/rows/" + NOPE + "/press/${btn}", {})
    s.post(A, "/rows/bad/press/${btn}", {})
    s.post(A, "/rows/${r1}/press/bad", {})
    s.post(A, "/rows/${r1}/press/${btn_plain}", {}, tok="guest")
    s.get(B)
    s.get(A)
    # A deleted property is skipped.
    s.delete(A, "/properties/${p_check}")
    s.post(A, "/rows/${r1}/press/${btn}", {"today": "2026-11-21"})
    # Forms.
    s.post(A, "/views", {"name": "Intake", "type": "form"}, capture={"form": "/id"})
    s.patch(A, "/views/${form}", {"config": {"form": {
        "title": "Intake", "description": "Tell us", "submit_label": "Send", "confirmation": "Thanks",
        "questions": [{"property_id": "${title}", "required": True, "label": "Name"},
                      {"property_id": "${p_number}", "description": "How many"},
                      {"property_id": "${p_person}", "required": False},
                      {"property_id": "${p_date}"}, {"property_id": "${p_unique}"}, {"property_id": "${p_files}"},
                      {"property_id": "${title}"}, {"property_id": NOPE}]}}})
    s.post(A, "/forms/${form}/submit", {"answers": {"${title}": "  From the form  ", "${p_number}": 7,
                                                     "${p_person}": ["${m_member}"], "${p_date}": None}})
    s.post(A, "/forms/${form}/submit", {"answers": {"${title}": "Member answer"}}, tok="member")
    s.post(A, "/forms/${form}/submit", {"answers": {"${title}": "Guest answer"}}, tok="guest")
    s.post(A, "/forms/${form}/submit", {"answers": {}})
    s.post(A, "/forms/${form}/submit", {"answers": {"${title}": "   "}})
    s.post(A, "/forms/${form}/submit", {"answers": {"${title}": 5}})
    s.post(A, "/forms/${form}/submit", {"answers": {"${title}": "x" * 501}})
    s.post(A, "/forms/${form}/submit", {"answers": {"${title}": "ok", "${p_number}": "seven"}})
    s.post(A, "/forms/${form}/submit", {"answers": {"${title}": "ok", "${p_text}": "not asked"}})
    s.post(A, "/forms/${form}/submit", {"answers": {"${title}": "ok", "not-an-id": 1}})
    s.post(A, "/forms/${form}/submit", {"answers": {"${title}": "ok", "${p_person}": ["${m_guest}"]}})
    s.post(A, "/forms/${form}/submit", {"answers": None})
    s.post(A, "/forms/${form}/submit", {})
    s.post(A, "/forms/${form}/submit", {"answers": {}, "extra": 1})
    s.post(A, "/forms/${view}/submit", {"answers": {}})
    s.post(A, "/forms/" + NOPE + "/submit", {"answers": {}})
    s.post(A, "/forms/bad/submit", {"answers": {}})
    s.patch(A, "/views/${form}", {"config": {"form": {"access": "closed", "questions": []}}})
    s.post(A, "/forms/${form}/submit", {"answers": {}})
    s.patch(A, "/views/${form}", {"config": {"form": {"access": "members"}}})
    for _ in range(28):
        s.post(A, "/forms/${form}/submit", {"answers": {}})
    s.post(A, "/forms/${form}/submit", {"answers": {}})
    s.get(A)
    return s


def imports():
    s = Scenario("import")
    imp = "/api/v1/workspaces/${ws}/databases/import"
    s.get(A, capture={"title": "/properties/0/id", "tags": "/properties/1/id"})
    s.prop(A, "Points", "number", var="p_number")
    s.prop(A, "Owner", "person", var="p_person")
    s.prop(A, "Due", "date", var="p_date")
    s.prop(A, "Done", "checkbox", var="p_check")
    s.prop(A, "Stage", "status", var="p_status")
    s.prop(A, "Pick", "select", options("Low", "High"), var="p_select")
    s.prop(A, "Site", "url", var="p_url")
    s.prop(A, "Mail", "email", var="p_email")
    s.prop(A, "Key", "unique_id", var="p_unique")
    s.prop(A, "Calc", "formula", {"expression": "prop(\"Points\") * 2"}, var="p_formula")
    rows = [["Alpha", "1,5", "Owner", "2026-11-20", "yes", "Doing", "low", "example.com", "a@b.c", "x", "red, Blue"],
            ["Beta", "abc", "member@orbit.test", "nope", "no", "Done", "MEDIUM", "not a url", "bad", "", ""],
            ["  ", "", "", "", "", "", "", "", "", "", "red"],
            ["Gamma", "1e3", "nobody", "2026-11-20 10:30", "true", "", "High", "https://x.test", "", "", " ,x,,y "],
            ["Delta"], ["x" * 600, "-2", "", "11/20/2026", "1", "", "", "", "", "", ""]]
    columns = [{"name": "Name", "target": {"property_id": "${title}"}},
               {"name": "Points", "target": {"property_id": "${p_number}"}},
               {"name": "Owner", "target": {"property_id": "${p_person}"}},
               {"name": "Due", "target": {"property_id": "${p_date}"}},
               {"name": "Done", "target": {"property_id": "${p_check}"}},
               {"name": "Stage", "target": {"property_id": "${p_status}"}},
               {"name": "Pick", "target": {"property_id": "${p_select}"}},
               {"name": "Site", "target": {"property_id": "${p_url}"}},
               {"name": "Mail", "target": {"property_id": "${p_email}"}},
               {"name": "Skip me", "target": "skip"},
               {"name": "Labels", "target": {"property_id": "${tags}"}}]
    s.post(A, "/import", {"columns": columns, "rows": rows, "dry_run": True})
    s.post(A, "/import", {"columns": columns, "rows": rows})
    s.post(A, "/import", {"columns": columns + [{"name": "Fresh", "target": {"new": "number"}}], "rows": rows})
    s.post(A, "/import", {"columns": [{"name": "K", "target": {"property_id": "${p_unique}"}}], "rows": [["1"]]})
    s.post(A, "/import", {"columns": [{"name": "F", "target": {"property_id": "${p_formula}"}}], "rows": [["1"]]})
    s.post(A, "/import", {"columns": [{"name": "N", "target": {"property_id": NOPE}}], "rows": [["1"]]})
    s.post(A, "/import", {"columns": [{"name": "N", "target": {"property_id": "bad"}}], "rows": [["1"]]})
    s.post(A, "/import", {"columns": [{"name": "N", "target": {"new": "bogus"}}], "rows": [["1"]]})
    s.post(A, "/import", {"columns": [{"name": "N", "target": "nope"}], "rows": [["1"]]})
    s.post(A, "/import", {"columns": [{"name": "N", "target": {"new": "text", "x": 1}}], "rows": [["1"]]})
    s.post(A, "/import", {"columns": [{"target": "skip"}], "rows": []})
    s.post(A, "/import", {"columns": [{"name": "N", "target": "skip", "z": 1}], "rows": []})
    s.post(A, "/import", {"columns": [{"name": "x" * 900, "target": "skip"}], "rows": []})
    s.post(A, "/import", {"columns": [{"name": "c", "target": "skip"}] * 101, "rows": []})
    s.post(A, "/import", {"columns": [{"name": "a", "target": {"property_id": "${title}"}},
                                      {"name": "b", "target": {"property_id": "${title}"}}], "rows": [["1", "2"]]})
    s.post(A, "/import", {"columns": [{"name": "a", "target": "skip"}], "rows": [["1", "2"]]})
    s.post(A, "/import", {"columns": [{"name": "a", "target": "skip"}], "rows": [[None]]})
    s.post(A, "/import", {"columns": [{"name": "a", "target": "skip"}], "rows": [None]})
    s.post(A, "/import", {"columns": [{"name": "a", "target": "skip"}], "rows": [[1]]})
    s.post(A, "/import", {"columns": [{"name": "a", "target": "skip"}], "rows": None})
    s.post(A, "/import", {"columns": [], "rows": [], "extra": 1})
    s.post(A, "/import", {"columns": [], "rows": []})
    s.post(A, "/import", {"columns": [{"name": "a", "target": {"property_id": "${title}"}}], "rows": [["m"]]},
           tok="member")
    s.post(A, "/import", {"columns": [{"name": "a", "target": {"property_id": "${title}"}}], "rows": [["g"]]},
           tok="guest")
    s.post(A, "/import", {"columns": [], "rows": []}, tok="outsider")
    s.post(A, "/import", {"columns": [], "rows": []}, tok=None)
    s.post(NOPE, "/import", {"columns": [], "rows": []})
    s.post("bad", "/import", {"columns": [], "rows": []})
    s.post("${db_private}", "/import", {"columns": [], "rows": []}, tok="member")
    s.get(A)
    # A new database from a CSV.
    cols = [{"name": "Name", "target": "skip"}, {"name": "Points", "target": {"new": "number"}},
            {"name": "Owner", "target": {"new": "person"}}, {"name": "Due", "target": {"new": "date"}},
            {"name": "Done", "target": {"new": "checkbox"}}, {"name": "Stage", "target": {"new": "status"}},
            {"name": "Pick", "target": {"new": "select"}}, {"name": "Site", "target": {"new": "url"}},
            {"name": "Mail", "target": {"new": "email"}}, {"name": "Skip me", "target": "skip"},
            {"name": "Labels", "target": {"new": "multi_select"}}]
    s.http("POST", imp, {"title": "From CSV", "title_column": 0, "columns": cols, "rows": rows, "dry_run": True})
    s.http("POST", imp, {"title": "  From CSV  ", "parent_id": "${host}", "position": 0, "title_column": 0,
                         "columns": cols, "rows": rows}, capture={"csv_db": "/database/id"})
    s.get("${csv_db}")
    s.http("POST", imp, {"title_column": 1, "columns": cols, "rows": rows, "private": True},
           capture={"csv_db2": "/database/id"})
    s.get("${csv_db2}")
    s.http("POST", imp, {"title_column": 0, "columns": [{"name": "Only", "target": "skip"}], "rows": []},
           tok="member")
    s.http("POST", imp, {"title_column": 0, "columns": [{"name": "Only", "target": "skip"}], "rows": []},
           tok="guest")
    s.http("POST", imp, {"title_column": 0, "columns": [{"name": "Only", "target": "skip"}], "rows": []},
           tok="outsider")
    s.http("POST", imp, {"title_column": 0, "columns": [{"name": "Only", "target": "skip"}], "rows": []}, tok=None)
    s.http("POST", "/api/v1/workspaces/bad/databases/import",
           {"title_column": 0, "columns": [{"name": "Only", "target": "skip"}], "rows": []})
    s.http("POST", "/api/v1/workspaces/" + NOPE + "/databases/import",
           {"title_column": 0, "columns": [{"name": "Only", "target": "skip"}], "rows": []})
    base = {"title_column": 0, "columns": [{"name": "Only", "target": "skip"}], "rows": [["r"]]}
    for extra in [{"title_column": 1}, {"title_column": -1}, {"title_column": 1.5}, {"title_column": None},
                  {"parent_id": "bad"}, {"parent_id": NOPE}, {"parent_id": A}, {"teamspace_id": "bad"},
                  {"teamspace_id": NOPE}, {"parent_id": "${host}", "teamspace_id": NOPE},
                  {"parent_id": "${host}", "private": True}, {"title": "x" * 501}, {"title": None},
                  {"position": -1}, {"position": 99}, {"private": False}, {"extra": 1},
                  {"columns": [{"name": "a", "target": {"property_id": "${title}"}}]},
                  {"columns": [{"name": "a", "target": {"property_id": "bad"}}]},
                  {"columns": [{"name": "x" * 900, "target": "skip"}]},
                  {"columns": [{"name": "c", "target": "skip"}] * 101},
                  {"columns": [{"name": "a", "target": "skip"}, {"name": "b", "target": {"new": "title"}}],
                   "rows": [["1", "2"]]},
                  {"columns": [{"name": "a", "target": "skip"}, {"name": "b", "target": {"new": "formula"}}]},
                  {"columns": [{"name": "a", "target": "skip"}, {"name": "b", "target": {"new": "rollup"}}]},
                  {"columns": [{"name": "a", "target": "skip"}, {"name": "b", "target": {"new": "relation"}}]},
                  {"columns": [{"name": "a", "target": "skip"}, {"name": "b", "target": {"new": "unique_id"}}]},
                  {"columns": [{"name": "a", "target": "skip"}, {"name": "b", "target": {"new": "button"}}]},
                  {"columns": [{"name": "a", "target": "skip"}, {"name": "b", "target": {"new": "created_time"}}]},
                  {"columns": [{"name": "a", "target": "skip"}, {"name": "a", "target": {"new": "text"}}]},
                  {"columns": [{"name": "a", "target": "skip"}, {"name": " ", "target": {"new": "text"}}]},
                  {"rows": [["1", "2"]]}, {"columns": []}]:
        s.http("POST", imp, {**base, **extra})
    s.http("POST", imp, {**base, "dry_run": True}, tok="guest")
    s.http("GET", "/api/v1/workspaces/${ws}/pages")
    return s


SCENARIOS = {"schema": schema, "rows": rows, "templates": templates, "formulas": formulas, "actions": actions, "import": imports}

if __name__ == "__main__":
    for name in sys.argv[1:] or SCENARIOS:
        SCENARIOS[name]().write()
