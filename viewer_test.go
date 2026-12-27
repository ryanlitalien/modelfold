package main

import (
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// Every script the page and the 3D viewer load must be served by Modelfold itself.
func TestViewerAssetsServed(t *testing.T) {
	_, h, _, _ := setupTestServer(t, "")
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec
	}
	page := get("/models/abc123?file=def456")
	if page.Code != 200 || !strings.Contains(page.Body.String(), `id="detail-modal"`) {
		t.Fatalf("model link did not serve the page: %d", page.Code)
	}
	m := regexp.MustCompile(`"three": "([^"]+)", "three/addons/": "([^"]+)"`).FindStringSubmatch(page.Body.String())
	if m == nil {
		t.Fatal("no import map in page")
	}
	js := get("/viewer.js")
	if js.Code != 200 {
		t.Fatalf("viewer.js: %d", js.Code)
	}
	paths := []string{m[1]}
	for _, a := range regexp.MustCompile(`from "three/addons/([^"]+)"`).FindAllStringSubmatch(js.Body.String(), -1) {
		paths = append(paths, m[2]+a[1])
	}
	occt := regexp.MustCompile(`const OCCT = "([^"]+)"`).FindStringSubmatch(js.Body.String())
	if occt == nil || len(paths) < 6 {
		t.Fatalf("unexpected imports in viewer.js: %v", paths)
	}
	paths = append(paths, occt[1]+"occt-import-js-worker.js", occt[1]+"occt-import-js.js", occt[1]+"occt-import-js.wasm")
	for _, p := range paths {
		rec := get(p)
		if rec.Code != 200 || rec.Body.Len() == 0 {
			t.Errorf("%s: status %d", p, rec.Code)
		}
		if !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
			t.Errorf("%s: not cacheable", p)
		}
	}
}
