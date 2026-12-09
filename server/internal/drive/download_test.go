package drive_test

// Downloads with Range and If-Range, the inline rules, and the folder ZIP (drive_download.rs).

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

func (f *fixture) downloadPath(itemID id.ID, query string) string {
	return f.path("/items/" + itemID.String() + "/download" + query)
}

func (f *fixture) zipPath(itemID id.ID) string { return f.path("/items/" + itemID.String() + "/zip") }

// get sends a GET as u (none when u is nil) with the header pairs.
func (f *fixture) get(u *tuser, path string, headers ...string) reply {
	f.t.Helper()
	return f.send("GET", path, u, headers, nil)
}

func pattern(length int) []byte {
	data := make([]byte, length)
	for i := range data {
		data[i] = byte(i % 251)
	}
	return data
}

func (f *fixture) views(itemID id.ID) int64 {
	return f.count("SELECT COUNT(*) FROM drive_item_views WHERE item_id = $1", itemID)
}

type zipEntry struct{ name, content string }

// zipEntries is the entries of a ZIP, sorted by name.
func zipEntries(t *testing.T, data []byte) []zipEntry {
	t.Helper()
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("zip: %v", err)
	}
	var entries []zipEntry
	for _, file := range archive.File {
		reader, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(reader)
		reader.Close()
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, zipEntry{file.Name, string(content)})
	}
	slices.SortFunc(entries, func(a, b zipEntry) int { return strings.Compare(a.name, b.name) })
	return entries
}

func zipNames(t *testing.T, data []byte) []string {
	var names []string
	for _, entry := range zipEntries(t, data) {
		names = append(names, entry.name)
	}
	return names
}

func rangeCases(t *testing.T, f *fixture) {
	owner := f.owner
	driveID := f.personalDrive(owner)
	data := pattern(100)
	itemID := f.readyFile(owner, driveID, nil, "data.bin", data)
	path := f.downloadPath(itemID, "")
	ask := func(value string) reply { return f.get(&owner, path, "Range", value) }

	full := f.get(&owner, path)
	expect(t, full.status, http.StatusOK, "full")
	expect(t, bytes.Equal(full.raw, data), true, "full bytes")
	expect(t, full.h("Accept-Ranges"), "bytes", "Accept-Ranges")
	expect(t, full.h("Content-Length"), "100", "Content-Length")
	etag := full.h("ETag")
	expect(t, strings.HasPrefix(etag, `"`) && strings.HasSuffix(etag, `"`) && len(etag) > 2, true, "ETag %s", etag)

	partial := func(value string, from, to int, contentRange string) {
		t.Helper()
		r := ask(value)
		expect(t, r.status, http.StatusPartialContent, "%s", value)
		expect(t, bytes.Equal(r.raw, data[from:to]), true, "%s bytes", value)
		expect(t, r.h("Content-Range"), contentRange, "%s Content-Range", value)
	}
	partial("bytes=0-9", 0, 10, "bytes 0-9/100")
	expect(t, ask("bytes=0-9").h("Content-Length"), "10", "Content-Length")
	partial("bytes=10-", 10, 100, "bytes 10-99/100")
	partial("bytes=-5", 95, 100, "bytes 95-99/100")
	partial("bytes=-500", 0, 100, "bytes 0-99/100")
	partial("bytes=90-999", 90, 100, "bytes 90-99/100")

	for _, value := range []string{"bytes=100-", "bytes=500-600", "bytes=50-10", "bytes=-0"} {
		r := ask(value)
		expect(t, r.status, http.StatusRequestedRangeNotSatisfiable, "%s", value)
		expect(t, r.h("Content-Range"), "bytes */100", "%s Content-Range", value)
	}
	// Several ranges, other units and malformed values are served whole.
	for _, value := range []string{"bytes=0-4,10-14", "items=0-4", "bytes=abc", "bytes=-", "bytes=1-2-3"} {
		r := ask(value)
		expect(t, r.status, http.StatusOK, "%s", value)
		expect(t, bytes.Equal(r.raw, data), true, "%s bytes", value)
	}
	// If-Range: a matching validator keeps the range; a stale one sends the whole file.
	expect(t, f.get(&owner, path, "Range", "bytes=0-9", "If-Range", etag).status, http.StatusPartialContent,
		"matching If-Range")
	stale := f.get(&owner, path, "Range", "bytes=0-9", "If-Range", `"other"`)
	expect(t, stale.status, http.StatusOK, "stale If-Range")
	expect(t, bytes.Equal(stale.raw, data), true, "stale bytes")
}

func TestRangeRequestsOnLocalAndS3(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		rangeCases(t, f)
	})
	eachBackend(t, func(t *testing.T, f *fixture) {
		f.useFakeS3()
		rangeCases(t, f)
	})
}

func TestDownloadRequiresAccess404(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		itemID := f.readyFile(f.owner, driveID, nil, "private.bin", []byte("secret"))
		path := f.downloadPath(itemID, "")
		other := f.member("Other", "member")
		expect(t, f.get(&other, path).status, http.StatusNotFound, "other")
		expect(t, f.get(nil, path).status, http.StatusUnauthorized, "anonymous")
		f.share(itemID, other, "viewer")
		allowed := f.get(&other, path)
		expect(t, allowed.status, http.StatusOK, "shared")
		expect(t, string(allowed.raw), "secret", "bytes")
	})
}

func TestHTMLIsNeverInline(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		page := f.readyFile(f.owner, driveID, nil, "page.html", []byte("<script>1</script>"))
		for _, mediaType := range []string{"text/plain, text/html", "video/mp4,text/html", "TEXT/HTML", "text/html",
			"image/svg+xml", "application/xml", "application/octet-stream"} {
			f.exec("UPDATE drive_items SET media_type = $1 WHERE id = $2", mediaType, page)
			r := f.get(&f.owner, f.downloadPath(page, "?inline=1"))
			expect(t, r.status, http.StatusOK, "%s", mediaType)
			expect(t, strings.HasPrefix(r.h("Content-Disposition"), "attachment;"), true, "%s: %s", mediaType,
				r.h("Content-Disposition"))
			expect(t, strings.Contains(r.h("Content-Type"), ","), false, "%s Content-Type", mediaType)
			expect(t, r.h("X-Content-Type-Options"), "nosniff", "%s nosniff", mediaType)
			expect(t, strings.Contains(r.h("Content-Security-Policy"), "sandbox"), true, "%s CSP", mediaType)
		}

		// A real image is inline on request, and an attachment by default.
		picture := f.readyFile(f.owner, driveID, nil, "photo é.png", []byte("\x89PNG\r\n\x1a\nxx"))
		f.exec("UPDATE drive_items SET media_type = 'image/png' WHERE id = $1", picture)
		inline := f.get(&f.owner, f.downloadPath(picture, "?inline=1"))
		expect(t, inline.h("Content-Type"), "image/png", "Content-Type")
		disposition := inline.h("Content-Disposition")
		expect(t, strings.HasPrefix(disposition, "inline;"), true, "%s", disposition)
		expect(t, strings.Contains(disposition, "filename*=UTF-8''photo%20%C3%A9.png"), true, "%s", disposition)
		expect(t, strings.HasPrefix(f.get(&f.owner, f.downloadPath(picture, "")).h("Content-Disposition"),
			"attachment;"), true, "default disposition")
	})
}

func TestUnfinishedAndFolderItemsDoNotDownload(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		itemID := f.readyFile(f.owner, driveID, nil, "late.bin", []byte("bytes"))
		f.exec("UPDATE drive_items SET status = 'processing' WHERE id = $1", itemID)
		processing := f.get(&f.owner, f.downloadPath(itemID, ""))
		expect(t, processing.status, http.StatusConflict, "processing")
		expect(t, processing.body().str("code"), "item_not_ready", "code")

		folder := f.item(driveID, nil, "Folder", true)
		expect(t, f.get(&f.owner, f.downloadPath(folder, "")).status, http.StatusUnprocessableEntity, "folder")
		expect(t, f.get(&f.owner, f.zipPath(itemID)).status, http.StatusUnprocessableEntity, "ZIP of a file")
	})
}

func TestDownloadRecordsAViewOnlyForWholeReads(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		itemID := f.readyFile(f.owner, driveID, nil, "seen.bin", pattern(50))
		path := f.downloadPath(itemID, "")
		f.get(&f.owner, path, "Range", "bytes=10-20")
		expect(t, f.views(itemID), int64(0), "after a range")
		f.get(&f.owner, path, "Range", "bytes=0-")
		expect(t, f.views(itemID), int64(1), "after bytes=0-")
	})
}

func TestZipSkipsItemsWithoutAccess(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		bob := f.member("Bob", "member")
		// Bob reaches the folder through his role on a shared drive; the owner is its manager.
		driveID := f.sharedDrive("Reports drive", nil)
		f.driveMember(driveID, owner, "manager")
		f.driveMember(driveID, bob, "viewer")
		folder := f.item(driveID, nil, "Reports", true)
		f.readyFile(owner, driveID, &folder, "a.txt", []byte("alpha"))
		nested := f.item(driveID, &folder, "nested", true)
		f.readyFile(owner, driveID, &nested, "b.txt", []byte("beta"))
		trashed := f.readyFile(owner, driveID, &folder, "gone.txt", []byte("gone"))
		f.exec("UPDATE drive_items SET trashed_at = 1 WHERE id = $1", trashed)
		// A sub-folder that came from a shared drive where Bob has a role stays visible.
		other := f.sharedDrive("Team", nil)
		f.driveMember(other, owner, "manager")
		f.driveMember(other, bob, "viewer")
		moved := f.item(other, &folder, "moved", true)
		f.readyFile(owner, other, &moved, "c.txt", []byte("gamma"))
		// One that sits in a drive Bob has no role in (and no share) is left out, with everything below it.
		hiddenDrive := f.sharedDrive("Hidden", nil)
		f.driveMember(hiddenDrive, owner, "manager")
		hidden := f.item(hiddenDrive, &folder, "hidden", true)
		f.readyFile(owner, hiddenDrive, &hidden, "secret.txt", []byte("nope"))

		r := f.get(&bob, f.zipPath(folder))
		expect(t, r.status, http.StatusOK, "status")
		expect(t, r.h("Content-Type"), "application/zip", "Content-Type")
		expect(t, strings.Contains(r.h("Content-Disposition"), "Reports.zip"), true, "Content-Disposition")
		want := []zipEntry{{"a.txt", "alpha"}, {"moved/", ""}, {"moved/c.txt", "gamma"}, {"nested/", ""},
			{"nested/b.txt", "beta"}}
		expect(t, slices.Equal(zipEntries(t, r.raw), want), true, "entries %v", zipEntries(t, r.raw))

		// The trashed file is absent for the owner too.
		all := zipNames(t, f.get(&owner, f.zipPath(folder)).raw)
		expect(t, slices.Contains(all, "a.txt"), true, "a.txt")
		expect(t, slices.ContainsFunc(all, func(name string) bool { return strings.Contains(name, "gone") }), false,
			"gone")

		eve := f.member("Eve", "member")
		expect(t, f.get(&eve, f.zipPath(folder)).status, http.StatusNotFound, "Eve")
	})
}

func TestZipOverLimitIs413(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		folder := f.item(driveID, nil, "Big", true)
		f.readyFile(f.owner, driveID, &folder, "one.bin", bytes.Repeat([]byte{1}, 8))
		f.readyFile(f.owner, driveID, &folder, "two.bin", bytes.Repeat([]byte{2}, 8))
		expect(t, f.get(&f.owner, f.zipPath(folder)).status, http.StatusOK, "fits")
		f.setInstance("drive_max_file_bytes", 10)
		r := f.get(&f.owner, f.zipPath(folder))
		expect(t, r.status, http.StatusRequestEntityTooLarge, "too large")
		expect(t, r.body().str("code"), "zip_too_large", "code")
	})
}

func TestZipOfASharedFolderHasPathsRelativeToIt(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		bob := f.member("Bob", "member")
		driveID := f.personalDrive(f.owner)
		top := f.item(driveID, nil, "Top", true)
		shared := f.item(driveID, &top, "Shared", true)
		f.share(shared, bob, "viewer")
		f.readyFile(f.owner, driveID, &shared, "a.txt", []byte("alpha"))
		f.readyFile(f.owner, driveID, &top, "outside.txt", []byte("x"))
		r := f.get(&bob, f.zipPath(shared))
		expect(t, r.status, http.StatusOK, "status")
		expect(t, strings.Join(zipNames(t, r.raw), ","), "a.txt", "names")
		expect(t, f.get(&bob, f.zipPath(top)).status, http.StatusNotFound, "outside")
	})
}

func TestPlainGetRecordsAViewAndHeadDoesNot(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		itemID := f.readyFile(f.owner, driveID, nil, "v.bin", pattern(20))
		path := f.downloadPath(itemID, "")
		head := f.send("HEAD", path, &f.owner, nil, nil)
		expect(t, head.status, http.StatusOK, "HEAD")
		expect(t, head.h("Content-Length"), "20", "Content-Length")
		expect(t, strings.HasSuffix(head.h("Last-Modified"), "GMT"), true, "Last-Modified %s", head.h("Last-Modified"))
		expect(t, len(head.raw), 0, "HEAD body")
		expect(t, f.views(itemID), int64(0), "views after HEAD")
		f.get(&f.owner, path)
		expect(t, f.views(itemID), int64(1), "views after GET")
	})
}

func TestGuestGets403AndTrashedItemDownloadsForTheOwner(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		guest := f.member("Guest", "guest")
		driveID := f.personalDrive(f.owner)
		folder := f.item(driveID, nil, "Folder", true)
		itemID := f.readyFile(f.owner, driveID, &folder, "t.bin", []byte("trash"))
		for _, path := range []string{f.downloadPath(itemID, ""), f.zipPath(folder)} {
			expect(t, f.get(&guest, path).status, http.StatusForbidden, "%s", path)
		}
		f.exec("UPDATE drive_items SET trashed_at = 1 WHERE id = $1", itemID)
		r := f.get(&f.owner, f.downloadPath(itemID, ""))
		expect(t, r.status, http.StatusOK, "trashed")
		expect(t, string(r.raw), "trash", "bytes")
	})
}

func TestZipNamesGetTheirSuffixBeforeTheExtension(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		folder := f.item(driveID, nil, "Dupes", true)
		// Names that differ only by case.
		f.readyFile(f.owner, driveID, &folder, "a_b.txt", []byte("1"))
		f.readyFile(f.owner, driveID, &folder, "A_B.txt", []byte("2"))
		names := zipNames(t, f.get(&f.owner, f.zipPath(folder)).raw)
		expect(t, len(names), 2, "names %v", names)
		expect(t, slices.ContainsFunc(names, func(name string) bool { return strings.HasSuffix(name, " (1).txt") }),
			true, "names %v", names)
	})
}

func TestTokenDownloadRangeWorks(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		driveID := f.personalDrive(owner)
		data := pattern(100)
		itemID := f.readyFile(owner, driveID, nil, "data.bin", data)
		path := f.public("/items/" + itemID.String() + "/download")
		token := f.tokenUser(owner, apitokens.DriveRead)

		full := f.get(&token, path)
		expect(t, full.status, http.StatusOK, "full")
		expect(t, bytes.Equal(full.raw, data), true, "full bytes")
		part := f.get(&token, path, "Range", "bytes=10-19")
		expect(t, part.status, http.StatusPartialContent, "part")
		expect(t, bytes.Equal(part.raw, data[10:20]), true, "part bytes")
		expect(t, part.h("Content-Range"), "bytes 10-19/100", "Content-Range")
		expect(t, f.get(&token, path, "Range", "bytes=500-").status, http.StatusRequestedRangeNotSatisfiable,
			"beyond")

		// The ZIP of a folder works with the token, too.
		folder := f.item(driveID, nil, "Folder", true)
		expect(t, f.get(&token, f.public("/items/"+folder.String()+"/zip")).status, http.StatusOK, "ZIP")
		// No token, no bytes; a session is not a token here.
		expect(t, f.get(nil, path).status, http.StatusUnauthorized, "anonymous")
		expect(t, f.get(&owner, path).status, http.StatusUnauthorized, "session")
	})
}
