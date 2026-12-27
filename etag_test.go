package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRawFileETagFollowsFileOnDisk(t *testing.T) {
	srv, h, _, importsDir := setupTestServer(t, "")
	ctx := context.Background()
	p := filepath.Join(importsDir, "part", "p.stl")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(body string, mtime time.Time) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	t0 := time.Now().Add(-time.Hour)
	write("version-1", t0)
	oldSum, err := sha256File(p)
	if err != nil {
		t.Fatal(err)
	}
	id, err := srv.store.UpsertModel(ctx, UpsertModelInput{LibraryID: "imports", Name: "Part", RelPath: "part"})
	if err != nil {
		t.Fatal(err)
	}
	fid, err := srv.store.UpsertModelFile(ctx, ModelFile{
		ModelID: id, RelPath: "p.stl", Filename: "p.stl", Ext: ".stl", MimeType: "model/stl",
		Size: 9, SHA256: oldSum, IsPrintable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	get := func(etag string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/models/"+id+"/files/"+fid+"/raw", nil)
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	etag := get("").Header().Get("ETag")
	if rec := get(etag); rec.Code != http.StatusNotModified {
		t.Fatalf("unchanged file: got %d, want 304", rec.Code)
	}
	write("version-2", t0.Add(time.Minute)) // same size, no scan
	if rec := get(etag); rec.Code != http.StatusOK || rec.Body.String() != "version-2" {
		t.Fatalf("same-size edit: got %d %q", rec.Code, rec.Body.String())
	}

	write("version-three", t0.Add(2*time.Minute))
	if _, err := srv.scanner.ScanAll(ctx); err != nil {
		t.Fatal(err)
	}
	m, err := srv.store.GetModel(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := sha256File(p)
	if len(m.Files) != 1 || m.Files[0].SHA256 != want {
		t.Fatalf("scan kept a stale hash: %+v", m.Files)
	}
}
