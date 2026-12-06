# Writes the d2a-* scenarios. Steps are terse tuples so the files stay reviewable.
import base64, json, sys
out = sys.argv[1]
PNG1 = "iVBORw0KGgpkMmEtZmFrZS1wbmctMQ=="
PNG2 = "iVBORw0KGgpkMmEtZmFrZS1wbmctMg=="
WEBP = "UklGRhAAAABXRUJQVlA4IGQyYQ=="
VARS = {r: f"d2a-{r}-token" for r in ("owner", "admin", "member", "guest", "outsider")}

def step(method, path, who=None, name=None, json_body=None, text=None, multipart=None, header=None, capture=None):
    s = {"kind": "http", "method": method, "path": path}
    if name: s["name"] = name
    h = dict(header or {})
    if who: h["authorization"] = "Bearer ${%s}" % who
    if h: s["header"] = h
    if json_body is not None: s["json"] = json_body
    if text is not None: s["text"] = text
    if multipart is not None: s["multipart"] = multipart
    if capture: s["capture"] = capture
    return s

def file(name="file", filename="hello.txt", text="", binary=None, ctype="text/plain", repeat=0):
    p = {"name": name}
    if filename is not None: p["filename"] = filename
    if ctype: p["content_type"] = ctype
    if text: p["text"] = text
    if binary: p["binary"] = binary
    if repeat: p["repeat"] = repeat
    return p

def write(name, description, steps):
    scenario = {"version": 1, "name": name, "description": description, "origin": "http://127.0.0.1:8888",
                "vars": VARS, "steps": steps}
    with open(f"{out}/{name}.json", "w") as f:
        f.write(json.dumps(scenario, indent=1, ensure_ascii=False) + "\n")

T = "/api/v1/workspaces/${ws}/tasks/${task}"
A = T + "/attachments"
C = T + "/comments"

attachments = [
    step("GET", A, name="no session"),
    step("GET", "/api/v1/workspaces/nope/tasks/${task}/attachments", "owner", "bad workspace id"),
    step("GET", "/api/v1/workspaces/${ws}/tasks/nope/attachments", "owner", "bad task id"),
    step("GET", A, "outsider", "outsider"),
    step("GET", "/api/v1/workspaces/${other_ws}/tasks/${other_task}/attachments", "owner", "other workspace"),
    step("GET", A, "guest", "guest"),
    step("GET", "/api/v1/workspaces/${ws}/tasks/${private_task}/attachments", "member", "member, private project"),
    step("GET", "/api/v1/workspaces/${ws}/tasks/${private_task}/attachments", "admin", "admin, private project"),
    step("GET", A, "owner", "empty list"),
    step("GET", A + "?limit=abc", "owner", "limit not a number"),
    step("GET", A + "?limit=-1", "owner", "negative limit"),
    step("GET", A + "?limit=1&limit=2", "owner", "repeated limit"),
    step("GET", A + "?limit=", "owner", "empty limit"),
    step("GET", A + "?limit=%2B3&other=1", "owner", "plus sign and unknown parameter"),
    step("GET", A + "?cursor=zz", "owner", "cursor not hex"),
    step("GET", A + "?cursor=abc", "owner", "odd cursor"),
    step("GET", A + "?cursor=7b7d", "owner", "empty JSON cursor"),
    step("GET", "/api/v1/workspaces/nope/tasks/${task}/attachments?limit=abc", name="bad query before session"),
    step("POST", A, name="upload without session", multipart=[file(text="hi")]),
    step("POST", A, "owner", "upload JSON body", json_body={"file": "x"}),
    step("POST", A, "owner", "upload without boundary", text="x", header={"content-type": "multipart/form-data"}),
    step("POST", A, "owner", "upload text field only", multipart=[file(name="note", filename=None, text="x", ctype="")]),
    step("POST", A, "owner", "upload two files", multipart=[file(text="a"), file(text="b")]),
    step("POST", A, "owner", "file under another name", multipart=[file(name="other", text="a")]),
    step("POST", A, "owner", "truncated multipart",
         text="--diffh-boundary\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.txt\"\r\n\r\nabc",
         header={"content-type": "multipart/form-data; boundary=diffh-boundary"}),
    step("POST", A, "owner", "no parts", text="--diffh-boundary--\r\n",
         header={"content-type": "multipart/form-data; boundary=diffh-boundary"}),
    step("POST", A, "owner", "blank file name", multipart=[file(filename="   ", text="a")]),
    step("POST", A, "owner", "file name with a path", multipart=[file(filename="dir/sub\\name.txt", text="path")],
         capture={"path_att": "/id"}),
    step("POST", A, "guest", "guest upload", multipart=[file(text="a")]),
    step("POST", A, "owner", "text file", multipart=[file(text="hello attachments")], capture={"att1": "/id"}),
    step("POST", A, "member", "png by member", multipart=[file(filename="pic.png", binary=PNG1, ctype="image/png")],
         capture={"att2": "/id"}),
    step("POST", A, "owner", "same png again (shared blob)",
         multipart=[file(filename="again.png", binary=PNG1, ctype="image/png")], capture={"att3": "/id"}),
    step("POST", A + "?inline=1", "owner", "inline file", multipart=[file(filename="inline.txt", text="inline")],
         capture={"inline": "/id"}),
    step("POST", A, "owner", "svg", multipart=[file(filename="x.svg", ctype="image/svg+xml",
         text="<svg xmlns=\"http://www.w3.org/2000/svg\"><script>alert(1)</script></svg>")], capture={"svg": "/id"}),
    step("POST", A, "owner", "file without file name", multipart=[file(filename=None, text="nameless")],
         capture={"nameless": "/id"}),
    step("GET", A, "owner", "list"),
    step("GET", A + "?limit=2", "member", "first page", capture={"cursor": "/next_cursor"}),
    step("GET", A + "?limit=2&cursor=${cursor}", "member", "second page"),
    step("GET", A + "?limit=0", "owner", "limit 0 lists one"),
    step("GET", A + "?limit=1000", "owner", "limit over 100"),
    step("GET", A + "/${att1}/download", "member", "download text"),
    step("GET", A + "/${att2}/download", "owner", "download png"),
    step("GET", A + "/${inline}/download", "owner", "download inline file"),
    step("GET", A + "/${svg}/download", "owner", "svg is an attachment"),
    step("GET", A + "/${path_att}/download", "owner", "download path name"),
    step("GET", A + "/${nameless}/download", "owner", "download nameless"),
    step("GET", A + "/${att1}/download", name="download without session"),
    step("GET", A + "/${att1}/download", "guest", "guest download"),
    step("GET", A + "/nope/download", "owner", "download bad id"),
    step("GET", A + "/${other_task}/download", "owner", "download unknown id"),
    step("GET", "/api/v1/workspaces/${ws}/tasks/${private_task}/attachments/${att1}/download", "owner",
         "download through another task"),
    step("POST", C + "/attachments", "member", "attachment comment by member",
         multipart=[file(filename="c.txt", text="comment file")],
         capture={"comment": "/comment/id", "comment_att": "/attachments/0/id"}),
    step("POST", C + "/attachments", "owner", "attachment comment without file",
         multipart=[file(name="x", filename=None, text="x", ctype="")]),
    step("POST", C + "/attachments", "guest", "attachment comment by guest", multipart=[file(text="g")]),
    step("POST", "/api/v1/workspaces/${other_ws}/tasks/${other_task}/comments/attachments", "owner",
         "attachment comment in another workspace", multipart=[file(text="g")]),
    step("GET", C + "/${comment}/attachments", "owner", "owner reads member's comment attachments"),
    step("GET", C + "/nope/attachments", "owner", "bad comment id"),
    step("GET", C + "/${att1}/attachments", "owner", "unknown comment"),
    step("GET", C + "/${comment}/attachments?cursor=${cursor}", "owner", "task cursor on a comment list"),
    step("POST", C + "/${comment}/attachments", "owner", "owner adds to member's comment",
         multipart=[file(text="o")]),
    step("POST", C + "/${comment}/attachments", "admin", "admin adds to member's comment",
         multipart=[file(text="o")]),
    step("POST", C + "/${comment}/attachments", "member", "member adds to own comment",
         multipart=[file(filename="more.png", binary=PNG2, ctype="image/png")], capture={"comment_att2": "/id"}),
    step("POST", C + "/nope/attachments", "member", "upload to bad comment id", multipart=[file(text="o")]),
    step("POST", C + "/${att1}/attachments", "member", "upload to unknown comment", multipart=[file(text="o")]),
    step("GET", C + "/${comment}/attachments", "admin", "comment list"),
    step("GET", C + "/${comment}/attachments/${comment_att}/download", "owner", "download comment file"),
    step("GET", A + "/${comment_att}/download", "owner", "comment file through the task route"),
    step("GET", C + "/${comment}/attachments/${att1}/download", "owner", "task file through the comment route"),
    step("DELETE", C + "/${comment}/attachments/${comment_att}", "owner", "owner deletes member's comment file"),
    step("DELETE", C + "/${comment}/attachments/${comment_att}", "member", "member deletes own comment file"),
    step("DELETE", C + "/${comment}/attachments/${comment_att}", "member", "delete again"),
    step("DELETE", C + "/nope/attachments/${comment_att2}", "member", "delete with bad comment id"),
    step("DELETE", A + "/${att3}", name="delete without session"),
    step("DELETE", A + "/${att3}", "guest", "guest delete"),
    step("DELETE", A + "/nope", "owner", "delete bad id"),
    step("DELETE", A + "/${comment_att2}", "owner", "comment file through the task route"),
    step("DELETE", A + "/${att3}", "member", "member deletes owner's task file"),
    step("DELETE", A + "/${att2}", "owner", "last reference of the png"),
    step("GET", A, "owner", "list after deletes"),
]
write("d2a-attachments", "Hand-written (D2a): task and comment attachments: list, upload, download, delete, "
      "attachment comments, with permission, id, query and multipart errors. Base: d2a-base.sh.", attachments)

limits = [
    step("POST", A, "owner", "file over the file limit", multipart=[file(text="x", repeat=3000)]),
    step("POST", A, "owner", "request over the request limit", multipart=[file(text="x", repeat=1500),
         file(name="note", filename=None, ctype="", text="y", repeat=3000)]),
    step("POST", A, "owner", "fits", multipart=[file(text="a", repeat=1500)], capture={"fits": "/id"}),
    step("POST", A, "owner", "same bytes again: no new storage", multipart=[file(filename="b.txt", text="a", repeat=1500)]),
    step("POST", A, "owner", "over the quota", multipart=[file(text="b", repeat=1500)]),
    step("POST", C + "/attachments", "owner", "attachment comment over the quota", multipart=[file(text="c", repeat=1500)]),
    step("PUT", "/api/v1/workspaces/${ws}/projects/${project}/icon", "owner", "icon over the quota",
         multipart=[file(filename="i.png", ctype="image/png",
                        binary=base64.b64encode(b"\x89PNG\r\n\x1a\n" + b"i" * 600).decode())]),
    step("GET", "/api/v1/workspaces/${ws}/storage", "owner", "storage at the quota"),
    step("GET", A, "owner", "list"),
]
write("d2a-limits", "Hand-written (D2a): upload size limits and the storage quota. Base: d2a-base.sh BASE 2000 (2000 bytes under the quota). Run "
      "with ORBIT_UPLOAD_MAX_FILE_BYTES=2048 ORBIT_UPLOAD_MAX_REQUEST_BYTES=4096.", limits)

I = "/api/v1/workspaces/${ws}/projects/${project}/icon"
PI = "/api/v1/workspaces/${ws}/projects/${private_project}/icon"
icons = [
    step("GET", I, name="no session"),
    step("GET", "/api/v1/workspaces/nope/projects/${project}/icon", "owner", "bad workspace id"),
    step("GET", "/api/v1/workspaces/${ws}/projects/nope/icon", "owner", "bad project id"),
    step("GET", I, "owner", "no icon yet"),
    step("PUT", I, "owner", "JSON body", json_body={"file": "x"}),
    step("PUT", I, name="no session", multipart=[file(filename="i.png", binary=PNG1, ctype="image/png")]),
    step("PUT", "/api/v1/workspaces/nope/projects/${project}/icon", "owner", "bad workspace id",
         multipart=[file(filename="i.png", binary=PNG1, ctype="image/png")]),
    step("PUT", I, "member", "member is no manager", multipart=[file(filename="i.png", binary=PNG1, ctype="image/png")]),
    step("PUT", I, "guest", "guest", multipart=[file(filename="i.png", binary=PNG1, ctype="image/png")]),
    step("PUT", I, "outsider", "outsider", multipart=[file(filename="i.png", binary=PNG1, ctype="image/png")]),
    step("PUT", PI, "member", "member, private project", multipart=[file(filename="i.png", binary=PNG1, ctype="image/png")]),
    step("PUT", I, "owner", "no file field", multipart=[file(name="other", filename="i.png", binary=PNG1, ctype="image/png")]),
    step("PUT", I, "owner", "empty file", multipart=[file(filename="i.png", ctype="image/png")]),
    step("PUT", I, "owner", "not an image", multipart=[file(filename="i.png", text="hello")]),
    step("PUT", I, "owner", "truncated body",
         text="--diffh-boundary\r\nContent-Disposition: form-data; name=\"file\"\r\n\r\nabc",
         header={"content-type": "multipart/form-data; boundary=diffh-boundary"}),
    step("PUT", I, "owner", "just over 512 KiB", multipart=[file(filename="i.png", text="x", repeat=512 * 1024 + 1)]),
    step("PUT", I, "owner", "over the body limit", multipart=[file(filename="i.png", text="x", repeat=600 * 1024)]),
    step("PUT", I, "owner", "png", multipart=[file(name="note", filename=None, ctype="", text="ignored"),
         file(filename="i.png", binary=PNG1, ctype="image/png")]),
    step("GET", I, "owner", "owner reads"),
    step("GET", I, "member", "member reads"),
    step("GET", I, "guest", "guest reads"),
    step("PUT", I, "admin", "two file fields: the last wins", multipart=[
         file(filename="a.png", binary=PNG2, ctype="image/png"), file(filename="b.webp", binary=WEBP, ctype="image/webp")]),
    step("GET", I, "member", "webp"),
    step("PUT", PI, "owner", "private project", multipart=[file(filename="i.png", binary=PNG2, ctype="image/png")]),
    step("GET", PI, "member", "member cannot see the private icon"),
    step("GET", PI, "admin", "admin sees it"),
    step("DELETE", I, "member", "member removes"),
    step("DELETE", I, name="remove without session"),
    step("DELETE", "/api/v1/workspaces/${ws}/projects/nope/icon", "owner", "remove bad id"),
    step("DELETE", I, "owner", "remove"),
    step("DELETE", I, "owner", "remove again"),
    step("GET", I, "owner", "gone"),
    step("DELETE", PI, "admin", "admin removes the private icon"),
]
write("d2a-icons", "Hand-written (D2a): project icons: set, read, replace, remove, with permission, id and "
      "multipart errors. Base: d2a-base.sh.", icons)

S = "/api/v1/workspaces/${ws}/storage"
B = S + "/bucket"
def s3(**kw):
    body = {"endpoint": "https://s3.example.com", "bucket": "orbit-files", "access_key_id": "key", "secret_access_key": "secret"}
    body.update(kw)
    return {k: v for k, v in body.items() if v is not None}
storage = [
    step("POST", A, "owner", "a file", multipart=[file(filename="big.txt", text="z", repeat=4000)], capture={"big": "/id"}),
    step("POST", A, "member", "another", multipart=[file(filename="small.png", binary=PNG2, ctype="image/png")]),
    step("POST", C + "/attachments", "member", "a comment file", multipart=[file(filename="c.txt", text="cc")]),
    step("PUT", "/api/v1/workspaces/${ws}/projects/${project}/icon", "owner", "an icon",
         multipart=[file(filename="i.png", binary=PNG1, ctype="image/png")]),
    step("GET", S, name="no session"),
    step("GET", "/api/v1/workspaces/nope/storage", "owner", "bad workspace id"),
    step("GET", S, "outsider", "outsider"),
    step("GET", S, "guest", "guest"),
    step("GET", S, "member", "member: totals only"),
    step("GET", S, "owner", "owner: largest files", capture={"file1": "/largest_files/0/id", "file2": "/largest_files/1/id"}),
    step("GET", S + "?files=1", "admin", "one file"),
    step("GET", S + "?files=0&offset=1", "admin", "files 0 lists one, after one"),
    step("GET", S + "?files=1000", "admin", "files over 500"),
    step("GET", S + "?files=abc", "owner", "files not a number"),
    step("GET", S + "?other=1", "owner", "unknown parameter"),
    step("GET", S + "?offset=1&offset=2", "owner", "repeated offset"),
    step("DELETE", S + "/files/${file1}", name="delete without session"),
    step("DELETE", "/api/v1/workspaces/nope/storage/files/${file1}", "owner", "bad workspace id"),
    step("DELETE", S + "/files/nope", "owner", "bad file id"),
    step("DELETE", S + "/files/${file1}", "member", "member"),
    step("DELETE", S + "/files/${file1}", "guest", "guest"),
    step("DELETE", S + "/files/${file1}", "outsider", "outsider"),
    step("DELETE", S + "/files/${task}", "owner", "unknown file"),
    step("DELETE", S + "/files/${file1}", "admin", "admin deletes the largest file"),
    step("DELETE", S + "/files/${file1}", "admin", "again"),
    step("GET", A, "owner", "its attachment says deleted"),
    step("GET", A + "/${big}/download", "owner", "deleted file image"),
    step("GET", S, "owner", "after the delete"),
    step("GET", B, name="bucket without session"),
    step("GET", "/api/v1/workspaces/nope/storage/bucket", "owner", "bucket bad workspace id"),
    step("GET", B, "owner", "no bucket"),
    step("GET", B, "admin", "admin reads"),
    step("GET", B, "member", "member"),
    step("GET", B, "guest", "guest"),
    step("GET", B, "outsider", "outsider"),
    step("PUT", B, "owner", "not JSON", text="x"),
    step("PUT", B, "owner", "unknown field", json_body=s3(extra=1)),
    step("PUT", B, "owner", "missing bucket", json_body=s3(bucket=None)),
    step("PUT", B, name="save without session", json_body=s3()),
    step("PUT", B, "member", "member", json_body=s3()),
    step("PUT", B, "member", "member, invalid body", json_body=s3(endpoint="ftp://x")),
    step("PUT", B, "guest", "guest", json_body=s3()),
    step("PUT", B, "owner", "endpoint not http", json_body=s3(endpoint="s3.example.com")),
    step("PUT", B, "owner", "bucket too short", json_body=s3(bucket=" ab ")),
    step("PUT", B, "owner", "region too long", json_body=s3(region="r" * 65)),
    step("PUT", B, "owner", "bad prefix", json_body=s3(prefix="a/../b")),
    step("PUT", B, "owner", "prefix characters", json_body=s3(prefix="a b")),
    step("PUT", B, "owner", "no access key", json_body=s3(access_key_id="  ")),
    step("PUT", B, "owner", "no secret, none saved", json_body=s3(secret_access_key="")),
    step("PUT", B, "owner", "loopback endpoint", json_body=s3(endpoint="https://127.0.0.1:9000")),
    step("PUT", B, "owner", "http endpoint", json_body=s3(endpoint="http://s3.example.com")),
    step("PUT", B, "owner", "uppercase bucket", json_body=s3(bucket="Orbit")),
    step("PUT", B, "owner", "endpoint with a path", json_body=s3(endpoint="https://s3.example.com/x/")),
    step("PUT", B, "owner", "unreachable endpoint", json_body=s3(endpoint="https://localhost:1", prefix="/p/")),
    step("DELETE", B, name="remove without session"),
    step("DELETE", B, "member", "member removes"),
    step("DELETE", B, "guest", "guest removes"),
    step("DELETE", B, "owner", "remove without a bucket"),
]
write("d2a-storage", "Hand-written (D2a): workspace storage: totals, largest files, deleting a stored file, and the "
      "workspace bucket settings with their validation and permission errors. Base: d2a-base.sh.", storage)
