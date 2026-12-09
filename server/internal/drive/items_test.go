package drive_test

// drive_items.rs: folders, names, move, copy, stars, views, search, Recent, Starred and the public API.
// blob_referenced_only_by_drive_item_survives_reconcile and compress_images_skips_drive_blobs are in
// platform/files and platform/imagecompression.

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

func (f *fixture) createFolder(u tuser, driveID id.ID, parent *id.ID, name string) (int, js) {
	f.t.Helper()
	return f.do("POST", f.path("/folders"), u, map[string]any{"drive_id": driveID, "parent_id": parent, "name": name})
}

func (f *fixture) listItems(u tuser, driveID id.ID, parent *id.ID, extra string) (int, js) {
	f.t.Helper()
	query := ""
	if parent != nil {
		query = "parent_id=" + parent.String() + "&"
	}
	return f.do("GET", f.path("/drives/"+driveID.String()+"/items?"+query+extra), u, nil)
}

func (f *fixture) moveItems(u tuser, ids []id.ID, driveID id.ID, parent *id.ID) (int, js) {
	f.t.Helper()
	return f.do("POST", f.path("/items/move"), u, map[string]any{"item_ids": ids, "drive_id": driveID,
		"parent_id": parent})
}

func (f *fixture) read(u tuser, tail string) (int, js) {
	f.t.Helper()
	return f.do("GET", f.path("/"+tail), u, nil)
}

func names(body js) []string { return body.strs("name", "items") }

func hitNames(body js) []string {
	out := []string{}
	for _, hit := range body.list("items") {
		out = append(out, hit.str("item", "name"))
	}
	return out
}

func crumbs(path js) []string {
	out := []string{}
	for _, crumb := range path.list() {
		out = append(out, crumb.str("name"))
	}
	return out
}

func idOf(t *testing.T, value js) id.ID {
	t.Helper()
	parsed, err := id.Parse(value.str("id"))
	if err != nil {
		t.Fatalf("no id in %s", value)
	}
	return parsed
}

func sameStrings(t *testing.T, got, want []string, what string) {
	t.Helper()
	if got == nil {
		got = []string{}
	}
	if want == nil {
		want = []string{}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%s: got %q, want %q", what, got, want)
	}
}

func TestCreateAndListFolderChildrenSortedFoldersFirst(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		f.item(d, nil, "c.txt", false)
		f.item(d, nil, "z.txt", false)
		status, folder := f.createFolder(f.owner, d, nil, "b")
		expect(t, status, http.StatusCreated, "create: %s", folder)
		expect(t, folder.str("kind"), "folder", "kind")
		f.createFolder(f.owner, d, nil, "a")
		status, body := f.listItems(f.owner, d, nil, "")
		expect(t, status, http.StatusOK, "list: %s", body)
		sameStrings(t, names(body), []string{"a", "b", "c.txt", "z.txt"}, "names")
		_, body = f.listItems(f.owner, d, nil, "sort=name&desc=true")
		sameStrings(t, names(body), []string{"b", "a", "z.txt", "c.txt"}, "names desc")
		status, _ = f.listItems(f.owner, d, nil, "sort=bogus")
		expect(t, status, http.StatusBadRequest, "bogus sort")
	})
}

func TestUploadWithExistingNameGetsSuffix(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		_, first := f.createFolder(f.owner, d, nil, "Docs")
		_, second := f.createFolder(f.owner, d, nil, "Docs")
		expect(t, first.str("name"), "Docs", "first")
		expect(t, second.str("name"), "Docs (1)", "second")
		_, third := f.createFolder(f.owner, d, nil, "docs")
		expect(t, third.str("name"), "docs (2)", "third")
		_, other := f.createFolder(f.owner, d, nil, "Other")
		parent := idOf(t, other)
		f.createFolder(f.owner, d, &parent, "Docs")
		_, again := f.createFolder(f.owner, d, &parent, "docs")
		expect(t, again.str("name"), "docs (1)", "again")
		for _, bad := range []string{"", "  ", "a/b", ".", "..", strings.Repeat("x", 256)} {
			status, _ := f.createFolder(f.owner, d, nil, bad)
			expect(t, status, http.StatusUnprocessableEntity, "%q", bad)
		}
	})
}

func TestRenameToTakenNameIs409(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		a := f.item(d, nil, "a", true)
		f.item(d, nil, "b", true)
		path := f.path("/items/" + a.String())
		body := f.must(409, "PATCH", path, f.owner, map[string]any{"expected_version": 0, "name": "B"})
		expect(t, body.str("code"), "name_taken", "code")
		f.must(409, "PATCH", path, f.owner, map[string]any{"expected_version": 5, "name": "c"})
		body = f.must(200, "PATCH", path, f.owner, map[string]any{"expected_version": 0, "name": "A2"})
		expect(t, body.str("name"), "A2", "name")
		expect(t, body.num("version"), 1, "version")
	})
}

func TestMoveIntoDescendantIs422(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		a := f.item(d, nil, "a", true)
		b := f.item(d, &a, "b", true)
		c := f.item(d, &b, "c", true)
		for _, target := range []id.ID{a, b, c} {
			status, body := f.moveItems(f.owner, []id.ID{a}, d, &target)
			expect(t, status, http.StatusUnprocessableEntity, "move: %s", body)
			expect(t, body.str("code"), "move_into_descendant", "code")
		}
		status, body := f.moveItems(f.owner, []id.ID{c}, d, nil)
		expect(t, status, http.StatusOK, "move to root: %s", body)
		expect(t, body.isNull("items", 0, "parent_id"), true, "parent_id")
	})
}

func TestMoveRenamesOnClashAndSkipsTrashed(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		target := f.item(d, nil, "target", true)
		f.item(d, &target, "same", true)
		moving := f.item(d, nil, "Same", true)
		status, body := f.moveItems(f.owner, []id.ID{moving}, d, &target)
		expect(t, status, http.StatusOK, "move: %s", body)
		expect(t, body.str("items", 0, "name"), "Same (1)", "name")
		gone := f.item(d, nil, "gone", true)
		f.exec("UPDATE drive_items SET trashed_at = 1 WHERE id = $1", gone)
		status, _ = f.moveItems(f.owner, []id.ID{gone}, d, &target)
		expect(t, status, http.StatusNotFound, "trashed")
	})
}

func TestShareEditorCannotMoveShareRootOrOutOfDrive(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		root := f.item(d, nil, "root", true)
		inner := f.item(d, &root, "inner", true)
		leaf := f.item(d, &root, "leaf", false)
		outside := f.item(d, nil, "outside", true)
		editor := f.member("Ed", "member")
		f.share(root, editor, "editor")
		move := func(u tuser, item id.ID, parent *id.ID) int {
			status, _ := f.moveItems(u, []id.ID{item}, d, parent)
			return status
		}
		// A target the editor cannot see is a 404; a second share is visible but outside the first share root.
		expect(t, move(editor, leaf, &outside), http.StatusNotFound, "to outside")
		other := f.item(d, nil, "other", true)
		f.share(other, editor, "editor")
		expect(t, move(editor, leaf, &other), http.StatusForbidden, "to another share")
		expect(t, move(editor, root, &other), http.StatusForbidden, "the share root")
		expect(t, move(editor, inner, &root), http.StatusOK, "inside")
		expect(t, move(editor, leaf, nil), http.StatusNotFound, "to the drive root")
		expect(t, move(editor, leaf, &inner), http.StatusOK, "deeper")
		viewer := f.member("Vi", "member")
		f.share(root, viewer, "viewer")
		expect(t, move(viewer, leaf, &root), http.StatusForbidden, "viewer")
		stranger := f.member("Stranger", "member")
		expect(t, move(stranger, leaf, &root), http.StatusNotFound, "stranger")
	})
}

func TestCrossDriveMoveNeedsManagerOnSource(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		source, target := f.sharedDrive("Source", nil), f.sharedDrive("Target", nil)
		editor, manager := f.member("Ed", "member"), f.member("Man", "member")
		for _, u := range []tuser{editor, manager} {
			f.driveMember(target, u, "editor")
		}
		f.driveMember(source, editor, "editor")
		f.driveMember(source, manager, "manager")
		folder := f.item(source, nil, "folder", true)
		child := f.item(source, &folder, "child", false)
		status, _ := f.moveItems(editor, []id.ID{folder}, target, nil)
		expect(t, status, http.StatusForbidden, "editor")
		status, body := f.moveItems(manager, []id.ID{folder}, target, nil)
		expect(t, status, http.StatusOK, "manager: %s", body)
		expect(t, body.str("items", 0, "drive_id"), target.String(), "drive")
		expect(t, *f.text("SELECT drive_id FROM drive_items WHERE id = $1", child), target.String(), "child's drive")
	})
}

func TestCopyFolderCopiesSubtreeAndSharesBlobs(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		folder := f.item(d, nil, "Folder", true)
		sub := f.item(d, &folder, "sub", true)
		file := f.item(d, &sub, "a.txt", false)
		blob := id.New()
		f.exec("INSERT INTO attachment_blobs (id, workspace_id, sha256, byte_size, storage_key, created_at, "+
			"quarantine_until) VALUES ($1, $2, 'abc', 10, 'drive/test-blob', 1, 1)", blob, f.ws)
		f.exec("UPDATE drive_items SET blob_id = $1, byte_size = 10, media_type = 'text/plain' WHERE id = $2", blob, file)
		copied := f.must(201, "POST", f.path("/items/"+folder.String()+"/copy"), f.owner,
			map[string]any{"drive_id": d, "parent_id": nil})
		expect(t, copied.str("name"), "Folder (1)", "name")
		copyID := idOf(t, copied)
		if copyID == folder {
			t.Fatal("the copy has the id of the original")
		}
		_, level1 := f.listItems(f.owner, d, &copyID, "")
		sameStrings(t, names(level1), []string{"sub"}, "level 1")
		subCopy := idOf(t, level1.at("items", 0))
		if subCopy == sub {
			t.Fatal("the sub copy has the id of the original")
		}
		_, level2 := f.listItems(f.owner, d, &subCopy, "")
		sameStrings(t, names(level2), []string{"a.txt"}, "level 2")
		expect(t, level2.num("items", 0, "byte_size"), 10, "size")
		expect(t, f.count("SELECT COUNT(*) FROM drive_items WHERE name = 'a.txt' AND blob_id = $1", blob), 2, "blobs")
		// The original is untouched.
		_, original := f.listItems(f.owner, d, &folder, "")
		sameStrings(t, names(original), []string{"sub"}, "original")
		f.must(422, "POST", f.path("/items/"+folder.String()+"/copy"), f.owner,
			map[string]any{"drive_id": d, "parent_id": sub})
	})
}

func TestPathStopsAtShareRoot(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		top := f.item(d, nil, "top", true)
		shared := f.item(d, &top, "shared", true)
		leaf := f.item(d, &shared, "leaf", false)
		viewer := f.member("Vi", "member")
		f.share(shared, viewer, "viewer")
		body := f.must(200, "GET", f.path("/items/"+leaf.String()), viewer, nil)
		expect(t, body.str("role"), "viewer", "role")
		sameStrings(t, crumbs(body.at("path")), []string{"shared"}, "viewer's path")
		body = f.must(200, "GET", f.path("/items/"+leaf.String()), f.owner, nil)
		sameStrings(t, crumbs(body.at("path")), []string{"top", "shared"}, "owner's path")
		expect(t, body.str("role"), "owner", "owner's role")
		f.must(404, "GET", f.path("/items/"+top.String()), viewer, nil)
	})
}

func TestCursorPaginationReturnsAllOnce(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		for index := 0; index < 250; index++ {
			// Equal sizes and a mix of folders and files exercise the id tie-break.
			f.item(d, nil, "item-"+leftPad(index), index%5 == 0)
		}
		for _, sort := range []string{"name", "modified", "size"} {
			for _, desc := range []string{"false", "true"} {
				var seen []string
				cursor := ""
				for {
					extra := "limit=100&sort=" + sort + "&desc=" + desc
					if cursor != "" {
						extra += "&cursor=" + cursor
					}
					status, body := f.listItems(f.owner, d, nil, extra)
					expect(t, status, http.StatusOK, "%s %s: %s", sort, desc, body)
					seen = append(seen, names(body)...)
					if body.isNull("next_cursor") {
						break
					}
					cursor = body.str("next_cursor")
				}
				unique := slices.Compact(slices.Sorted(slices.Values(seen)))
				expect(t, len(seen), 250, "%s %s seen", sort, desc)
				expect(t, len(unique), 250, "%s %s unique", sort, desc)
			}
		}
	})
}

func leftPad(n int) string {
	text := strings.Repeat("0", 3) + itoa(n)
	return text[len(text)-3:]
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for ; n > 0; n /= 10 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
	}
	return string(digits)
}

func TestStarAndViewRoundTrip(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		item := f.item(d, nil, "a", false)
		url := f.path("/items/" + item.String())
		f.must(204, "PUT", url+"/star", f.owner, nil)
		f.must(204, "PUT", url+"/star", f.owner, nil)
		expect(t, f.must(200, "GET", url, f.owner, nil).at("starred").v, any(true), "starred")
		f.must(204, "POST", url+"/view", f.owner, nil)
		f.must(204, "POST", url+"/view", f.owner, nil)
		expect(t, f.count("SELECT COUNT(*) FROM drive_item_views"), 1, "views")
		f.must(204, "DELETE", url+"/star", f.owner, nil)
		expect(t, f.must(200, "GET", url, f.owner, nil).at("starred").v, any(false), "unstarred")
		other := f.member("Other", "member")
		f.must(404, "PUT", url+"/star", other, nil)
	})
}

func TestCopyOfAFilePutsTheSuffixBeforeTheExtension(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		file := f.item(d, nil, "Report.final.PDF", false)
		copied := f.must(201, "POST", f.path("/items/"+file.String()+"/copy"), f.owner,
			map[string]any{"drive_id": d, "parent_id": nil})
		expect(t, copied.str("name"), "Report.final (1).PDF", "name")
	})
}

// chain is count nested folders d1..d{count}; their ids, top first.
func (f *fixture) chain(driveID id.ID, count int) []id.ID {
	var ids []id.ID
	for index := 1; index <= count; index++ {
		var parent *id.ID
		if len(ids) > 0 {
			parent = &ids[len(ids)-1]
		}
		ids = append(ids, f.item(driveID, parent, "d"+itoa(index), true))
	}
	return ids
}

func TestCreateBeyondMaxDepthIs422(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		ids := f.chain(d, 99)
		status, deepest := f.createFolder(f.owner, d, &ids[len(ids)-1], "x")
		expect(t, status, http.StatusCreated, "x: %s", deepest)
		deepestID := idOf(t, deepest)
		status, body := f.createFolder(f.owner, d, &deepestID, "y")
		expect(t, status, http.StatusUnprocessableEntity, "y: %s", body)
		expect(t, body.str("code"), "too_deep", "code")
	})
}

func TestMoveMakingTreeTooDeepIs422(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		ids := f.chain(d, 99)
		x := f.item(d, nil, "x", true)
		y := f.item(d, &x, "y", true)
		f.item(d, &y, "z", true)
		// x has height 3: under d98 its deepest item would sit at 101.
		status, body := f.moveItems(f.owner, []id.ID{x}, d, &ids[97])
		expect(t, status, http.StatusUnprocessableEntity, "move x: %s", body)
		expect(t, body.str("code"), "too_deep", "code")
		body = f.must(422, "POST", f.path("/items/"+x.String()+"/copy"), f.owner,
			map[string]any{"drive_id": d, "parent_id": ids[97]})
		expect(t, body.str("code"), "too_deep", "copy code")
		// y has height 2: its deepest item lands at exactly 100.
		status, body = f.moveItems(f.owner, []id.ID{y}, d, &ids[97])
		expect(t, status, http.StatusOK, "move y: %s", body)
	})
}

func TestMovingTooManyItemsIs422(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		ids := make([]id.ID, 101)
		for i := range ids {
			ids[i] = id.New()
		}
		status, body := f.moveItems(f.owner, ids, d, nil)
		expect(t, status, http.StatusUnprocessableEntity, "move: %s", body)
		expect(t, body.str("code"), "too_many_items", "code")
	})
}

func TestUniqueNameFillsGapsAndIgnoresOtherPrefixes(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		for _, name := range []string{"Doc", "doc (1)", "DOC (3)", "Doc (x)", "Document", "Do_ (2)", "100%"} {
			f.item(d, nil, name, true)
		}
		_, second := f.createFolder(f.owner, d, nil, "Doc")
		expect(t, second.str("name"), "Doc (2)", "second")
		_, third := f.createFolder(f.owner, d, nil, "doc")
		expect(t, third.str("name"), "doc (4)", "third")
		// "_" and "%" in a name are not wildcards.
		_, wild := f.createFolder(f.owner, d, nil, "Do_")
		expect(t, wild.str("name"), "Do_", "wild")
		_, pct := f.createFolder(f.owner, d, nil, "100%")
		expect(t, pct.str("name"), "100% (1)", "percent")
	})
}

func TestSuffixedNameNeverExceeds255Characters(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		long := strings.Repeat("é", 255)
		status, first := f.createFolder(f.owner, d, nil, long)
		expect(t, status, http.StatusCreated, "first: %s", first)
		status, second := f.createFolder(f.owner, d, nil, long)
		expect(t, status, http.StatusCreated, "second: %s", second)
		name := second.str("name")
		expect(t, utf8.RuneCountInString(name), 255, "length")
		expect(t, strings.HasSuffix(name, " (1)"), true, "%s", name)
		_, third := f.createFolder(f.owner, d, nil, long)
		expect(t, strings.HasSuffix(third.str("name"), " (2)"), true, "third")
		expect(t, utf8.RuneCountInString(third.str("name")), 255, "third length")
	})
}

func TestControlCharactersInNamesAre422(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		for _, bad := range []string{"a\x00b", "a\nb", "tab\there", "bell\u0007", "del\u007fx", "c1\u0085x"} {
			status, _ := f.createFolder(f.owner, d, nil, bad)
			expect(t, status, http.StatusUnprocessableEntity, "%q", bad)
		}
		a := f.item(d, nil, "a", true)
		f.must(422, "PATCH", f.path("/items/"+a.String()), f.owner, map[string]any{"expected_version": 0, "name": "x\x00y"})
		status, _ := f.read(f.owner, "search?q=x%00y")
		expect(t, status, http.StatusUnprocessableEntity, "search")
	})
}

func TestDriveSearchHidesUnsharedAncestors(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		a := f.item(d, nil, "A", true)
		b := f.item(d, &a, "B", true)
		report := f.item(d, &b, "report.pdf", false)
		f.item(d, &b, "other.pdf", false)
		sharee := f.member("Sharee", "member")
		f.share(report, sharee, "viewer")
		status, body := f.read(sharee, "search?q=report")
		expect(t, status, http.StatusOK, "search: %s", body)
		sameStrings(t, hitNames(body), []string{"report.pdf"}, "hits")
		expect(t, body.at("items", 0, "path").String(), "[]", "path")
		expect(t, body.str("items", 0, "item", "role"), "viewer", "role")
		_, body = f.read(sharee, "search?q=A")
		sameStrings(t, hitNames(body), nil, "A")
		_, body = f.read(sharee, "search?q=other")
		sameStrings(t, hitNames(body), nil, "other")

		// The owner sees the whole path.
		_, body = f.read(f.owner, "search?q=REPORT")
		sameStrings(t, hitNames(body), []string{"report.pdf"}, "owner's hits")
		sameStrings(t, crumbs(body.at("items", 0, "path")), []string{"A", "B"}, "owner's path")

		// A share on a folder starts the path at that folder.
		f.share(b, sharee, "editor")
		_, body = f.read(sharee, "search?q=report")
		sameStrings(t, hitNames(body), []string{"report.pdf"}, "one row for two shares")
		expect(t, body.str("items", 0, "item", "role"), "editor", "role")
		sameStrings(t, crumbs(body.at("items", 0, "path")), []string{"B"}, "path from the share")
		// Get and search build the same path.
		_, one := f.read(sharee, "items/"+report.String())
		expect(t, one.at("path").String(), body.at("items", 0, "path").String(), "sharee's paths")
		_, one = f.read(f.owner, "items/"+report.String())
		_, hits := f.read(f.owner, "search?q=report")
		expect(t, one.at("path").String(), hits.at("items", 0, "path").String(), "owner's paths")
	})
}

func TestSearchFiltersPagesAndChecksTheWorkspace(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		team := f.sharedDrive("Team", nil)
		f.driveMember(team, f.owner, "editor")
		f.item(d, nil, "plan folder", true)
		image := f.item(d, nil, "plan.png", false)
		pdf := f.item(d, nil, "plan.pdf", false)
		text := f.item(d, nil, "plan.txt", false)
		blob := f.item(d, nil, "plan.bin", false)
		f.item(team, nil, "plan in team", false)
		for item, media := range map[id.ID]string{image: "image/png", pdf: "application/pdf", text: "text/plain",
			blob: "application/octet-stream"} {
			f.exec("UPDATE drive_items SET media_type = $1 WHERE id = $2", media, item)
		}
		for _, c := range []struct {
			kind string
			want []string
		}{
			{"folder", []string{"plan folder"}},
			{"image", []string{"plan.png"}},
			{"pdf", []string{"plan.pdf"}},
			{"text", []string{"plan.txt"}},
			{"other", []string{"plan in team", "plan.bin"}},
		} {
			status, body := f.read(f.owner, "search?q=plan&kind="+c.kind)
			expect(t, status, http.StatusOK, "%s: %s", c.kind, body)
			sameStrings(t, hitNames(body), c.want, c.kind)
		}
		status, _ := f.read(f.owner, "search?q=plan&kind=zip")
		expect(t, status, http.StatusUnprocessableEntity, "zip")
		_, body := f.read(f.owner, "search?q=plan&drive_id="+team.String())
		sameStrings(t, hitNames(body), []string{"plan in team"}, "drive filter")

		var seen []string
		cursor := ""
		for {
			status, body := f.read(f.owner, "search?q=plan&limit=2"+cursor)
			expect(t, status, http.StatusOK, "page: %s", body)
			seen = append(seen, hitNames(body)...)
			if body.isNull("next_cursor") {
				break
			}
			cursor = "&cursor=" + body.str("next_cursor")
		}
		expect(t, len(seen), 6, "seen")
		if !slices.IsSorted(seen) {
			t.Fatalf("not by name: %q", seen)
		}
		status, _ = f.read(f.owner, "search?q=plan&cursor=zz")
		expect(t, status, http.StatusUnprocessableEntity, "bad cursor")
		guest := f.member("Guesty", "guest")
		status, _ = f.read(guest, "search?q=plan")
		expect(t, status, http.StatusForbidden, "guest")
	})
}

func TestSearchEscapesLikeWildcards(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		for _, name := range []string{"100% done", "100 percent", "a_b", "axb", "back\\slash", "backslash"} {
			f.item(d, nil, name, false)
		}
		for _, c := range []struct{ q, want string }{
			{"%25", "100% done"}, {"_", "a_b"}, {"a_b", "a_b"}, {"%5C", "back\\slash"},
		} {
			status, body := f.read(f.owner, "search?q="+c.q)
			expect(t, status, http.StatusOK, "%s: %s", c.q, body)
			sameStrings(t, hitNames(body), []string{c.want}, c.q)
		}
	})
}

func TestRecentListsViewedAndUploadedNewestFirst(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		other := f.member("Other", "member")
		old := f.item(d, nil, "old.txt", false)
		viewed := f.item(d, nil, "viewed.txt", false)
		newer := f.item(d, nil, "new.txt", false)
		unseen := f.item(d, nil, "unseen.txt", false)
		for _, c := range []struct {
			item    id.ID
			created int64
			by      id.ID
		}{{old, 1000, f.owner.id}, {viewed, 500, other.id}, {newer, 2000, f.owner.id}, {unseen, 4000, other.id}} {
			f.exec("UPDATE drive_items SET created_at = $1, created_by = $2 WHERE id = $3", c.created, c.by, c.item)
		}
		f.exec("INSERT INTO drive_item_views (user_id, item_id, viewed_at) VALUES ($1, $2, 3000)", f.owner.id, viewed)
		status, body := f.read(f.owner, "recent")
		expect(t, status, http.StatusOK, "recent: %s", body)
		sameStrings(t, hitNames(body), []string{"viewed.txt", "new.txt", "old.txt"}, "recent")
		_, body = f.read(f.owner, "recent?limit=2")
		sameStrings(t, hitNames(body), []string{"viewed.txt", "new.txt"}, "limit")
		// A trashed item and an item the user lost access to drop out.
		f.exec("UPDATE drive_items SET trashed_at = 1 WHERE id = $1", newer)
		_, body = f.read(f.owner, "recent")
		sameStrings(t, hitNames(body), []string{"viewed.txt", "old.txt"}, "after trash")
		_, body = f.read(other, "recent")
		sameStrings(t, hitNames(body), nil, "other")
	})
}

func TestStarredDropsItemsAfterAccessLost(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		shared := f.item(d, nil, "shared.txt", false)
		mine := f.item(d, nil, "mine.txt", false)
		other := f.member("Other", "member")
		f.share(shared, other, "viewer")
		for _, c := range []struct {
			u    tuser
			item id.ID
		}{{other, shared}, {f.owner, mine}, {f.owner, shared}} {
			f.must(204, "PUT", f.path("/items/"+c.item.String()+"/star"), c.u, nil)
		}
		status, body := f.read(other, "starred")
		expect(t, status, http.StatusOK, "starred: %s", body)
		sameStrings(t, hitNames(body), []string{"shared.txt"}, "other's")
		_, body = f.read(f.owner, "starred")
		expect(t, len(hitNames(body)), 2, "owner's")
		f.exec("DELETE FROM drive_shares WHERE item_id = $1", shared)
		_, body = f.read(other, "starred")
		sameStrings(t, hitNames(body), nil, "after unshare")
		_, body = f.read(f.owner, "starred")
		expect(t, len(hitNames(body)), 2, "owner's after unshare")
	})
}

func TestCopyLeavesOutFilesThatAreNotReady(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		folder := f.item(d, nil, "Folder", true)
		f.item(d, &folder, "done.txt", false)
		uploading := f.item(d, &folder, "uploading.txt", false)
		failed := f.item(d, &folder, "failed.txt", false)
		f.exec("UPDATE drive_items SET status = 'processing' WHERE id = $1", uploading)
		f.exec("UPDATE drive_items SET status = 'failed' WHERE id = $1", failed)
		// A folder copy takes only the ready files: no job would ever finish a copy of a processing one.
		copied := f.must(201, "POST", f.path("/items/"+folder.String()+"/copy"), f.owner,
			map[string]any{"drive_id": d, "parent_id": nil})
		copyID := idOf(t, copied)
		_, listed := f.listItems(f.owner, d, &copyID, "")
		sameStrings(t, names(listed), []string{"done.txt"}, "copied")
		for _, item := range []id.ID{uploading, failed} {
			body := f.must(409, "POST", f.path("/items/"+item.String()+"/copy"), f.owner,
				map[string]any{"drive_id": d, "parent_id": nil})
			expect(t, body.str("code"), "item_not_ready", "code")
		}
	})
}

func TestPersonalTokenWithDriveReadListsItems(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		d := f.personalDrive(owner)
		file := f.item(d, nil, "plan.txt", false)
		f.item(d, nil, "Reports", true)
		token := f.tokenUser(owner, apitokens.DriveRead)
		body := f.must(200, "GET", f.public("/drives"), token, nil)
		expect(t, body.str("items", 0, "id"), d.String(), "drive")
		body = f.must(200, "GET", f.public("/drives/"+d.String()+"/items"), token, nil)
		sameStrings(t, names(body), []string{"Reports", "plan.txt"}, "items")
		body = f.must(200, "GET", f.public("/items/"+file.String()), token, nil)
		expect(t, body.str("item", "name"), "plan.txt", "item")
		f.must(200, "GET", f.public("/search?q=plan"), token, nil)

		// The token sees what its user sees: another member's personal drive is not there.
		member := f.member("Mia", "member")
		theirs := f.personalDrive(member)
		secret := f.item(theirs, nil, "secret.txt", false)
		f.must(404, "GET", f.public("/items/"+secret.String()), token, nil)
		f.must(404, "GET", f.public("/drives/"+theirs.String()+"/items"), token, nil)

		// A session does not open the public API, and a token does not open the session routes.
		f.must(401, "GET", f.public("/drives"), owner, nil)
		f.must(401, "GET", f.path("/drives"), token, nil)
		// A token of another scope has no Drive.
		docs := f.tokenUser(owner, apitokens.DocsRead)
		body = f.must(403, "GET", f.public("/drives"), docs, nil)
		expect(t, body.str("code"), "insufficient_scope", "code")
	})
}

func TestDriveReadTokenCannotCreateFolder403(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		d := f.personalDrive(owner)
		file := f.item(d, nil, "a.txt", false)
		read := f.tokenUser(owner, apitokens.DriveRead)
		folder := map[string]any{"drive_id": d, "parent_id": nil, "name": "New"}
		body := f.must(403, "POST", f.public("/folders"), read, folder)
		expect(t, body.str("code"), "insufficient_scope", "code")
		f.must(403, "PATCH", f.public("/items/"+file.String()), read, map[string]any{"expected_version": 0, "name": "b.txt"})
		f.must(403, "POST", f.public("/items/trash"), read, map[string]any{"item_ids": []id.ID{file}})

		// drive:write includes drive:read, and writes go through the same checks as a session.
		write := f.tokenUser(owner, apitokens.DriveWrite)
		created := f.must(201, "POST", f.public("/folders"), write, folder)
		folderID := idOf(t, created)
		f.must(200, "PATCH", f.public("/items/"+file.String()), write, map[string]any{"expected_version": 0, "name": "b.txt"})
		f.must(201, "POST", f.public("/items/"+file.String()+"/copy"), write,
			map[string]any{"drive_id": d, "parent_id": folderID})
		f.must(200, "POST", f.public("/items/trash"), write, map[string]any{"item_ids": []id.ID{file}})
		f.must(200, "POST", f.public("/items/"+file.String()+"/restore"), write, nil)
		f.must(200, "GET", f.public("/drives/"+d.String()+"/items"), write, nil)
		// Not in the public API: deleting forever and the admin routes.
		f.must(405, "DELETE", f.public("/items/"+file.String()), write, nil)
		f.must(404, "PATCH", f.public("/admin/drives/"+d.String()), write, map[string]any{})
	})
}

func TestServiceAccountCannotGetDriveScopes422(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		path := "/api/v1/workspaces/" + f.ws.String() + "/api-tokens"
		for _, scope := range []string{"drive:read", "drive:write"} {
			body := f.must(422, "POST", path, f.owner, map[string]any{"name": "Drive bot",
				"project_ids": []id.ID{f.project}, "scopes": []string{"tasks:read", scope}, "service_account": true})
			expect(t, body.str("code"), "invalid_api_token", "%s", scope)
		}
		// A personal token may hold them.
		body := f.must(201, "POST", path, f.owner, map[string]any{"name": "Drive", "scopes": []string{"drive:write"}})
		expect(t, body.at("scopes").String(), `["drive:write"]`, "scopes")
	})
}

func TestTokenOfRemovedMember404(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		admin := f.member("Ada", "admin")
		d := f.personalDrive(admin)
		item := f.item(d, nil, "mine.txt", false)
		token := f.tokenUser(admin, apitokens.DriveRead)
		url := f.public("/items/" + item.String())
		f.must(200, "GET", url, token, nil)
		f.exec("DELETE FROM memberships WHERE workspace_id = $1 AND user_id = $2", f.ws, admin.id)
		// The token authenticates only for a current member, so the removed member's token is dead (401), and the
		// item is not reachable through it. The drive stays hidden from everyone else.
		f.must(401, "GET", url, token, nil)
		f.must(404, "GET", f.path("/items/"+item.String()), f.owner, nil)
	})
}

func TestGuestTokenHasNoDriveAccess(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		admin := f.member("Gus", "admin")
		token := f.tokenUser(admin, apitokens.DriveWrite)
		url := f.public("/drives")
		f.must(200, "GET", url, token, nil)
		f.exec("UPDATE memberships SET role = 'guest' WHERE workspace_id = $1 AND user_id = $2", f.ws, admin.id)
		for _, c := range []struct {
			method, path string
			body         any
		}{
			{"GET", url, nil},
			{"GET", f.public("/drives/personal"), nil},
			{"POST", f.public("/folders"), map[string]any{"drive_id": id.New(), "name": "x"}},
		} {
			status, _ := f.do(c.method, c.path, token, c.body)
			if status != http.StatusUnauthorized && status != http.StatusNotFound {
				t.Fatalf("%s %s: %d", c.method, c.path, status)
			}
		}
	})
}
