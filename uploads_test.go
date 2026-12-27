package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

type uploadFile struct {
	name string
	body []byte
}

func postFiles(t *testing.T, h http.Handler, url string, files ...uploadFile) (int, Model, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, f := range files {
		fw, err := mw.CreateFormFile("file", f.name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write(f.body)
	}
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, url, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var m Model
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return rec.Code, m, rec.Body.String()
}

func relPaths(m Model) string {
	var out []string
	for _, f := range m.Files {
		out = append(out, f.RelPath)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

func TestZipUploadsDoNotOverwriteEachOther(t *testing.T) {
	_, h, _, importsDir := setupTestServer(t, "")
	code, m, body := postFiles(t, h, "/api/v1/models",
		uploadFile{"a.zip", makeTestZip(t, map[string]string{"part.stl": "AAAA", "sub/x.stl": "A"})},
		uploadFile{"b.zip", makeTestZip(t, map[string]string{"part.stl": "BBBB", "sub/x.stl": "B"})})
	if code != http.StatusCreated {
		t.Fatalf("got %d: %s", code, body)
	}
	if got, want := relPaths(m), "part-2.stl,part.stl,sub/x-2.stl,sub/x.stl"; got != want {
		t.Fatalf("files = %s, want %s", got, want)
	}
	for name, want := range map[string]string{"part.stl": "AAAA", "part-2.stl": "BBBB", "sub/x-2.stl": "B"} {
		got, err := os.ReadFile(filepath.Join(importsDir, m.RelPath, name))
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q (%v), want %q", name, got, err, want)
		}
	}
}

func TestAttachZipIsUnpackedAndSurvivesScan(t *testing.T) {
	srv, h, _, importsDir := setupTestServer(t, "")
	_, m, _ := postFiles(t, h, "/api/v1/models", uploadFile{"part.stl", []byte("one")})
	url := "/api/v1/models/" + m.ID + "/files"
	code, m, body := postFiles(t, h, url,
		uploadFile{"more.zip", makeTestZip(t, map[string]string{"part.stl": "two", "lid.stl": "lid", "page.html": "x"})})
	if code != http.StatusOK {
		t.Fatalf("got %d: %s", code, body)
	}
	const want = "lid.stl,part-2.stl,part.stl"
	if got := relPaths(m); got != want {
		t.Fatalf("files = %s, want %s", got, want)
	}
	if _, err := srv.scanner.ScanAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m, _ = srv.store.GetModel(context.Background(), m.ID); relPaths(m) != want {
		t.Fatalf("after scan files = %s, want %s", relPaths(m), want)
	}

	// A zip that fails part way leaves the model folder as it was.
	good := makeTestZip(t, map[string]string{"one.stl": "1"})
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.CreateHeader(&zip.FileHeader{Name: "first.stl", Method: zip.Store})
	_, _ = w.Write([]byte("first"))
	w, _ = zw.CreateHeader(&zip.FileHeader{Name: "second.stl", Method: zip.Store})
	_, _ = w.Write([]byte("SECONDBODY"))
	_ = zw.Close()
	bad := bytes.Replace(buf.Bytes(), []byte("SECONDBODY"), []byte("CORRUPTED!"), 1)
	if code, _, _ := postFiles(t, h, url, uploadFile{"bad.zip", bad}); code != http.StatusBadRequest {
		t.Fatalf("corrupt zip: got %d", code)
	}
	for _, name := range []string{"first.stl", "second.stl"} {
		if _, err := os.Stat(filepath.Join(importsDir, m.RelPath, name)); !os.IsNotExist(err) {
			t.Fatalf("%s left behind by a failed zip", name)
		}
	}
	if code, _, _ := postFiles(t, h, url, uploadFile{"good.zip", good}); code != http.StatusOK {
		t.Fatalf("good zip after bad one: got %d", code)
	}
}

func TestUploadTypesMatchScanner(t *testing.T) {
	srv, h, _, importsDir := setupTestServer(t, "")
	code, _, body := postFiles(t, h, "/api/v1/models", uploadFile{"a.stl", []byte("x")}, uploadFile{"notes.xyz", []byte("x")})
	if code != http.StatusUnsupportedMediaType || !strings.Contains(body, "notes.xyz") {
		t.Fatalf("got %d: %s", code, body)
	}
	if ents, _ := os.ReadDir(importsDir); len(ents) != 0 {
		t.Fatalf("rejected upload left files behind: %v", ents)
	}
	code, m, body := postFiles(t, h, "/api/v1/models", uploadFile{"x.iges", []byte("x")}, uploadFile{"y.dae", []byte("y")})
	if code != http.StatusCreated {
		t.Fatalf("got %d: %s", code, body)
	}
	if _, err := srv.scanner.ScanAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m, _ = srv.store.GetModel(context.Background(), m.ID); relPaths(m) != "x.iges,y.dae" {
		t.Fatalf("after scan files = %s", relPaths(m))
	}
}
