package main

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func setupTestServer(t *testing.T, apiToken string) (*Server, http.Handler, string, string) {
	t.Helper()
	tmp := t.TempDir()
	designsDir := filepath.Join(tmp, "designs")
	importsDir := filepath.Join(tmp, "model-imports")
	if err := os.MkdirAll(designsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(importsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := openStore(filepath.Join(tmp, "modelfold.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	libs := []LibrarySpec{
		{ID: "designs", Name: "My designs", RootPath: designsDir, IsDefault: false, ReadOnly: true},
		{ID: "imports", Name: "Imports", RootPath: importsDir, IsDefault: true, ReadOnly: false},
	}
	if err := store.SyncLibraries(context.Background(), libs); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		APITokens:      map[string]struct{}{},
		MaxUploadBytes: 32 << 20,
		StorageType:    "local",
	}
	if apiToken != "" {
		cfg.APITokens[apiToken] = struct{}{}
	}
	storage := NewLocalStorage()
	scanner := NewScanner(store, storage)
	srv := &Server{cfg: cfg, store: store, storage: storage, scanner: scanner}
	return srv, newHTTPHandler(srv), designsDir, importsDir
}

func makeTestZip(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestPathTraversalRejected(t *testing.T) {
	tmp := t.TempDir()
	st := NewLocalStorage()
	// Normal paths resolve cleanly inside tmp.
	got, err := st.ResolvePath(tmp, "sub/file.stl")
	if err != nil {
		t.Fatalf("expected valid path, got %v", err)
	}
	if !strings.HasPrefix(got, tmp) {
		t.Fatalf("path %q outside root %q", got, tmp)
	}
	// Symlink escaping root must be rejected.
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(tmp, "escape")
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ResolvePath(tmp, "escape/secret.txt"); err == nil {
		t.Fatalf("expected symlink escape to be rejected")
	}
}

func TestUploadZipSearchPatchRawAndAuth(t *testing.T) {
	const tok = "secret-test-token"
	_, h, _, _ := setupTestServer(t, tok)

	// 1. Unauthenticated POST must fail with 401.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/models", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	// 2. Upload a zip with a wrapper folder + Thingiverse README + STL + PNG + sneaky __MACOSX + out/ gcode.
	zipBytes := makeTestZip(t, map[string]string{
		"bundle/part-a.stl":           "solid a\nendsolid a\n",
		"bundle/preview.png":          "\x89PNG\r\n\x1a\nfake",
		"bundle/README.txt":           "Clip by maker on Thingiverse: https://www.thingiverse.com/thing:123456\nGreat clip!",
		"bundle/__MACOSX/._part-a.stl": "junk",
		"bundle/out/part-a.gcode":     "; ignore me",
	})

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("name", "Bag Clip Test")
	_ = mw.WriteField("tags", "thingiverse, kitchen, clip")
	fw, _ := mw.CreateFormFile("file", "bundle.zip")
	_, _ = fw.Write(zipBytes)
	_ = mw.Close()

	req = httptest.NewRequest(http.MethodPost, "/api/v1/models", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var created Model
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Name != "Bag Clip Test" {
		t.Fatalf("name=%q", created.Name)
	}
	if created.PrintableCount != 1 || created.FileCount != 3 {
		t.Fatalf("expected 1 printable / 3 total files, got %d / %d (%+v)", created.PrintableCount, created.FileCount, created.Files)
	}
	if created.SourceURL != "https://www.thingiverse.com/thing:123456" {
		t.Fatalf("expected Thingiverse URL extracted, got %q", created.SourceURL)
	}
	if created.PreviewImage == "" {
		t.Fatalf("expected preview image auto-selected")
	}

	// 3. FTS5 search matches by tag & filename.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/models?q=kitchen", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("search status %d", rec.Code)
	}
	var list ListResult
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if list.Total != 1 || list.Items[0].ID != created.ID {
		t.Fatalf("expected 1 search hit, got %+v", list)
	}

	// 4. Raw download returns exact STL bytes with nosniff.
	req = httptest.NewRequest(http.MethodGet, created.FirstPrintable.RawURL, nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("raw status %d", rec.Code)
	}
	if rec.Body.String() != "solid a\nendsolid a\n" {
		t.Fatalf("unexpected raw body %q", rec.Body.String())
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff header")
	}

	// 5. PATCH updates name & tags and re-indexes FTS.
	patchBody := `{"name":"Super Clip V2","keywords":["petg","kitchen"]}`
	req = httptest.NewRequest(http.MethodPatch, "/api/v1/models/"+created.ID, strings.NewReader(patchBody))
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status %d: %s", rec.Code, rec.Body.String())
	}
	var patched Model
	_ = json.Unmarshal(rec.Body.Bytes(), &patched)
	if patched.Name != "Super Clip V2" || len(patched.Tags) != 2 {
		t.Fatalf("unexpected patched model: %+v", patched)
	}

	// 6. Health & Metrics endpoints respond cleanly.
	for _, ep := range []string{"/healthz", "/metrics"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ep, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s returned %d", ep, rec.Code)
		}
	}
}

func TestScannerIgnoresOutAndDatapackage(t *testing.T) {
	srv, _, designsDir, _ := setupTestServer(t, "")
	ctx := context.Background()

	// Create a nested design folder with an ignored out/ G-code directory and datapackage.json.
	d := filepath.Join(designsDir, "lego-compatible", "calibration", "brick-2x2")
	_ = os.MkdirAll(filepath.Join(d, "out"), 0o755)
	_ = os.WriteFile(filepath.Join(d, "brick-2x2.stl"), []byte("solid b\nendsolid b\n"), 0o644)
	_ = os.WriteFile(filepath.Join(d, "brick-2x2.scad"), []byte("cube(10);"), 0o644)
	_ = os.WriteFile(filepath.Join(d, "datapackage.json"), []byte("{}"), 0o644)
	_ = os.WriteFile(filepath.Join(d, "out", "brick-2x2.gcode"), []byte("G28"), 0o644)

	rep, err := srv.scanner.ScanAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ModelsAdded != 1 {
		t.Fatalf("expected 1 model added, got %+v", rep)
	}
	res, err := srv.store.ListModels(ctx, ListFilter{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Items) != 1 {
		t.Fatalf("expected 1 model, got %d", len(res.Items))
	}
	m := res.Items[0]
	if m.Name != "Brick 2x2" || m.PrintableCount != 1 || m.FileCount != 2 {
		t.Fatalf("unexpected scanned model: %+v", m)
	}
}

func TestImportFromManyfoldReadOnly(t *testing.T) {
	srv, _, designsDir, importsDir := setupTestServer(t, "")
	ctx := context.Background()

	// Populate real files on disk.
	p1 := filepath.Join(designsDir, "bracket")
	_ = os.MkdirAll(p1, 0o755)
	_ = os.WriteFile(filepath.Join(p1, "bracket.stl"), []byte("solid m\nendsolid m\n"), 0o644)
	_ = os.WriteFile(filepath.Join(p1, "datapackage.json"), []byte("{}"), 0o644)

	p2 := filepath.Join(importsDir, "custom", "camera-mount#27")
	_ = os.MkdirAll(p2, 0o755)
	_ = os.WriteFile(filepath.Join(p2, "mount.stl"), []byte("solid o\nendsolid o\n"), 0o644)
	_ = os.WriteFile(filepath.Join(p2, "preview.png"), []byte("\x89PNG\r\n\x1a\n"), 0o644)

	// Build a minimal Manyfold-schema SQLite DB.
	mfPath := filepath.Join(t.TempDir(), "manyfold.sqlite3")
	mfDB, err := sql.Open("sqlite", mfPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = mfDB.Exec(`
CREATE TABLE libraries (id INTEGER PRIMARY KEY, name TEXT, path TEXT);
CREATE TABLE models (id INTEGER PRIMARY KEY, public_id TEXT, library_id INTEGER, name TEXT, path TEXT, preview_file_id INTEGER, notes TEXT, caption TEXT, license TEXT, created_at TEXT, updated_at TEXT);
CREATE TABLE model_files (id INTEGER PRIMARY KEY, public_id TEXT, model_id INTEGER, filename TEXT, size INTEGER, y_up INTEGER, created_at TEXT);
CREATE TABLE tags (id INTEGER PRIMARY KEY, name TEXT);
CREATE TABLE taggings (id INTEGER PRIMARY KEY, tag_id INTEGER, taggable_id INTEGER, taggable_type TEXT);
CREATE TABLE links (id INTEGER PRIMARY KEY, linkable_id INTEGER, linkable_type TEXT, url TEXT);

INSERT INTO libraries VALUES (1, 'My designs', '/libraries/designs');
INSERT INTO libraries VALUES (2, 'Imports', '/libraries/model-imports');

INSERT INTO models VALUES (8, 'm11111111111', 1, 'Bracket', 'bracket', NULL, '', '', '', '2026-01-05 10:00:00', '2026-01-05 10:00:00');
INSERT INTO models VALUES (27, 'm22222222222', 2, 'Camera Mount', 'custom/camera-mount#27', 99, 'PETG mount', '', 'CC-BY', '2026-01-19 15:00:00', '2026-01-19 15:00:00');

INSERT INTO model_files VALUES (22, 'f11111111111', 8, 'bracket.stl', 10, 0, '2026-01-05 10:00:00');
INSERT INTO model_files VALUES (23, 'f22222222222', 8, 'datapackage.json', 2, 0, '2026-01-05 10:00:00');
INSERT INTO model_files VALUES (98, 'f33333333333', 27, 'mount.stl', 10, 0, '2026-01-19 15:00:00');
INSERT INTO model_files VALUES (99, 'f44444444444', 27, 'preview.png', 8, 0, '2026-01-19 15:00:00');

INSERT INTO tags VALUES (1, '!new'), (2, 'petg'), (3, 'custom');
INSERT INTO taggings VALUES (1, 1, 8, 'Model'), (2, 2, 27, 'Model'), (3, 3, 27, 'Model');
`)
	if err != nil {
		t.Fatal(err)
	}
	_ = mfDB.Close()

	pathMap := map[string]LibrarySpec{
		"/libraries/designs":       {ID: "designs", Name: "My designs", RootPath: designsDir, ReadOnly: true},
		"/libraries/model-imports": {ID: "imports", Name: "Imports", RootPath: importsDir, IsDefault: true},
	}
	rep, err := ImportFromManyfold(ctx, srv.store, srv.storage, mfPath, pathMap)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Models != 2 || rep.Files != 3 || rep.Skipped != 1 {
		t.Fatalf("unexpected import report: %+v", rep)
	}

	m, err := srv.store.GetModel(ctx, "m22222222222")
	if err != nil {
		t.Fatal(err)
	}
	if m.PreviewFileID != "f44444444444" || len(m.Tags) != 2 || m.Notes != "PETG mount" {
		t.Fatalf("unexpected imported model: %+v", m)
	}
	// Verify !new was stripped from Bracket.
	m1, err := srv.store.GetModel(ctx, "m11111111111")
	if err != nil {
		t.Fatal(err)
	}
	if len(m1.Tags) != 0 {
		t.Fatalf("expected !new stripped, got %v", m1.Tags)
	}
}

func TestSourceURLValidation(t *testing.T) {
	_, h, _, _ := setupTestServer(t, "")

	for _, bad := range []string{"javascript:alert(1)", "JAVASCRIPT:void(0)", "data:text/html,<script>", "file:///etc/passwd", "not-a-url"} {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("name", "Unsafe URL Test")
		_ = mw.WriteField("source_url", bad)
		fw, _ := mw.CreateFormFile("file", "part.stl")
		_, _ = io.WriteString(fw, "solid a\nendsolid a\n")
		_ = mw.Close()

		req := httptest.NewRequest(http.MethodPost, "/api/v1/models", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for source_url=%q on POST, got %d: %s", bad, rec.Code, rec.Body.String())
		}
	}

	// Valid https URL succeeds, then PATCH with javascript: must be rejected.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("name", "Good URL")
	_ = mw.WriteField("source_url", "https://example.com/thing/42")
	fw, _ := mw.CreateFormFile("file", "part.stl")
	_, _ = io.WriteString(fw, "solid a\nendsolid a\n")
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/models", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for valid https URL, got %d: %s", rec.Code, rec.Body.String())
	}
	var created Model
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	preq := httptest.NewRequest(http.MethodPatch, "/api/v1/models/"+created.ID, strings.NewReader(`{"source_url":"javascript:alert(1)"}`))
	prec := httptest.NewRecorder()
	h.ServeHTTP(prec, preq)
	if prec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for javascript: on PATCH, got %d: %s", prec.Code, prec.Body.String())
	}
}

func TestWebUINoInlineOnclickAndSafeHelpers(t *testing.T) {
	data, err := webFS.ReadFile("web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(data)
	if strings.Contains(strings.ToLower(html), "onclick=") {
		t.Fatalf("web/index.html must not contain inline onclick= attributes")
	}
	for _, needle := range []string{"safeHTTPURL", "btn-more", "1073741824", `data-tag=`, `data-lib=`} {
		if !strings.Contains(html, needle) {
			t.Fatalf("web/index.html missing expected %q", needle)
		}
	}
}

func TestSearchDotsAndUnicode(t *testing.T) {
	srv, _, designsDir, _ := setupTestServer(t, "")
	ctx := context.Background()

	mk := func(folder, fname string) {
		d := filepath.Join(designsDir, folder)
		_ = os.MkdirAll(d, 0o755)
		_ = os.WriteFile(filepath.Join(d, fname), []byte("solid x\nendsolid x\n"), 0o644)
	}
	mk("holder-v04", "holder_v0.4.stl")
	mk("cafe-tray", "café_tray.stl")
	mk("cjk-model", "支架模型.stl")

	if _, err := srv.scanner.ScanAll(ctx); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		query   string
		wantRel string
	}{
		{"0.4", "holder-v04"},
		{"v0.4", "holder-v04"},
		{"holder_v0.4", "holder-v04"},
		{"café", "cafe-tray"},
		{"cafe", "cafe-tray"},
		{"支架模型", "cjk-model"},
		{"模型", "cjk-model"},
	} {
		res, err := srv.store.ListModels(ctx, ListFilter{Query: tc.query, Limit: 50})
		if err != nil {
			t.Fatalf("query %q error: %v", tc.query, err)
		}
		if res.Total != 1 || res.Items[0].RelPath != tc.wantRel {
			t.Fatalf("query %q: expected 1 hit (%s), got total=%d items=%+v", tc.query, tc.wantRel, res.Total, res.Items)
		}
	}
}

func TestScannerMissingFolderHideRestoreAndRootFiles(t *testing.T) {
	srv, _, designsDir, _ := setupTestServer(t, "")
	ctx := context.Background()

	// Loose file directly in library root should be counted & skipped.
	_ = os.WriteFile(filepath.Join(designsDir, "loose.stl"), []byte("solid l\nendsolid l\n"), 0o644)

	mDir := filepath.Join(designsDir, "gear-box")
	_ = os.MkdirAll(mDir, 0o755)
	_ = os.WriteFile(filepath.Join(mDir, "gear.stl"), []byte("solid g\nendsolid g\n"), 0o644)

	rep, err := srv.scanner.ScanAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ModelsAdded != 1 || rep.RootFilesSkipped != 1 {
		t.Fatalf("unexpected initial scan report: %+v", rep)
	}

	// Remove folder on disk -> rescan hides model and removes from FTS.
	_ = os.RemoveAll(mDir)
	rep, err = srv.scanner.ScanAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ModelsRemoved != 1 {
		t.Fatalf("expected ModelsRemoved=1, got %+v", rep)
	}
	lst, _ := srv.store.ListModels(ctx, ListFilter{Query: "gear", Limit: 50})
	if lst.Total != 0 {
		t.Fatalf("expected 0 hits after folder deleted, got %d", lst.Total)
	}

	// Restore folder on disk -> rescan restores the model cleanly.
	_ = os.MkdirAll(mDir, 0o755)
	_ = os.WriteFile(filepath.Join(mDir, "gear.stl"), []byte("solid g2\nendsolid g2\n"), 0o644)
	rep, err = srv.scanner.ScanAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ModelsRestored != 1 {
		t.Fatalf("expected ModelsRestored=1, got %+v", rep)
	}
	lst, _ = srv.store.ListModels(ctx, ListFilter{Query: "gear", Limit: 50})
	if lst.Total != 1 {
		t.Fatalf("expected restored model in search, got %d", lst.Total)
	}
}

func TestLiveETagUpdatesOnDiskEdit(t *testing.T) {
	srv, h, _, importsDir := setupTestServer(t, "")
	ctx := context.Background()

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("name", "Editable Part")
	fw, _ := mw.CreateFormFile("file", "part.stl")
	_, _ = io.WriteString(fw, "solid v1\nendsolid v1\n")
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/models", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload failed: %d", rec.Code)
	}
	var created Model
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	rawURL := created.FirstPrintable.RawURL

	// First GET captures ETag.
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, rawURL, nil))
	etag1 := rec1.Header().Get("ETag")
	if etag1 == "" {
		t.Fatalf("missing ETag on raw download")
	}

	// Replace file on disk with different content & newer mtime, then rescan.
	diskPath := filepath.Join(importsDir, created.RelPath, created.FirstPrintable.RelPath)
	newContent := "solid version_two_longer_payload\nendsolid version_two_longer_payload\n"
	if err := os.WriteFile(diskPath, []byte(newContent), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(diskPath, future, future)
	if _, err := srv.scanner.ScanAll(ctx); err != nil {
		t.Fatal(err)
	}

	// Request with old ETag must return 200 OK with updated content and a new ETag (NOT stale 304).
	req2 := httptest.NewRequest(http.MethodGet, rawURL, nil)
	req2.Header.Set("If-None-Match", etag1)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 after disk edit, got %d", rec2.Code)
	}
	if rec2.Body.String() != newContent {
		t.Fatalf("expected updated body, got %q", rec2.Body.String())
	}
	if rec2.Header().Get("ETag") == etag1 {
		t.Fatalf("expected ETag to change after disk edit")
	}
}

func TestMultiZipCollisionAttachZipAndUnsupportedTypes(t *testing.T) {
	srv, h, _, _ := setupTestServer(t, "")
	ctx := context.Background()

	// 1. Two zips in one upload containing colliding "part.stl" must preserve BOTH files.
	z1 := makeTestZip(t, map[string]string{"part.stl": "solid A\nendsolid A\n"})
	z2 := makeTestZip(t, map[string]string{"part.stl": "solid B\nendsolid B\n"})
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("name", "Multi Zip")
	w1, _ := mw.CreateFormFile("file", "a.zip")
	_, _ = w1.Write(z1)
	w2, _ := mw.CreateFormFile("file", "b.zip")
	_, _ = w2.Write(z2)
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/models", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("multi-zip upload failed: %d %s", rec.Code, rec.Body.String())
	}
	var created Model
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if created.FileCount != 2 {
		t.Fatalf("expected both colliding zip files kept (2), got %d (%+v)", created.FileCount, created.Files)
	}

	// 2. Attach a zip to the existing model -> must unpack and survive rescan.
	z3 := makeTestZip(t, map[string]string{"extra.stl": "solid C\nendsolid C\n", "model.iges": "IGES DATA"})
	var body2 bytes.Buffer
	mw2 := multipart.NewWriter(&body2)
	w3, _ := mw2.CreateFormFile("file", "c.zip")
	_, _ = w3.Write(z3)
	_ = mw2.Close()

	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/models/"+created.ID+"/files", &body2)
	req2.Header.Set("Content-Type", mw2.FormDataContentType())
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("attach zip failed: %d %s", rec2.Code, rec2.Body.String())
	}
	if _, err := srv.scanner.ScanAll(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := srv.store.GetModel(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.FileCount != 4 {
		t.Fatalf("expected 4 files surviving rescan (2 + extra.stl + model.iges), got %d (%+v)", after.FileCount, after.Files)
	}

	// 3. Unsupported file type upload is rejected consistently instead of vanishing on rescan.
	var body3 bytes.Buffer
	mw3 := multipart.NewWriter(&body3)
	_ = mw3.WriteField("name", "Bad Ext")
	w4, _ := mw3.CreateFormFile("file", "payload.xyz")
	_, _ = io.WriteString(w4, "unsupported")
	_ = mw3.Close()

	req3 := httptest.NewRequest(http.MethodPost, "/api/v1/models", &body3)
	req3.Header.Set("Content-Type", mw3.FormDataContentType())
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsupported file extension, got %d: %s", rec3.Code, rec3.Body.String())
	}
}

func TestTruncateUTF8Readme(t *testing.T) {
	// Put a 3-byte UTF-8 rune ("中") straddling byte 4000.
	raw := strings.Repeat("a", 3999) + "中文说明" + strings.Repeat("b", 100)
	p := filepath.Join(t.TempDir(), "README.txt")
	if err := os.WriteFile(p, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	_, notes := parseReadmeMetadata(p)
	if !utf8.ValidString(notes) {
		t.Fatalf("truncated README contains invalid UTF-8")
	}
	if !strings.HasSuffix(notes, "…") {
		t.Fatalf("expected ellipsis on truncated README")
	}
}
