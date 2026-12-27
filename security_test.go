package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSourceURLMustBeHTTP(t *testing.T) {
	_, h, _, _ := setupTestServer(t, "")
	id := createTestModel(t, h)
	for raw, want := range map[string]int{
		"https://www.printables.com/model/1": http.StatusOK,
		"":                                   http.StatusOK,
		"javascript:alert(1)":                http.StatusBadRequest,
		"JaVaScRiPt:alert(1)":                http.StatusBadRequest,
		"data:text/html,x":                   http.StatusBadRequest,
		"//example.com":                      http.StatusBadRequest,
	} {
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/models/"+id, strings.NewReader(`{"source_url":"`+raw+`"}`))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("source_url %q: got %d, want %d", raw, rec.Code, want)
		}
	}
}

func createTestModel(t *testing.T, h http.Handler) string {
	t.Helper()
	body := "--X\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.stl\"\r\n\r\nx\r\n--X--\r\n"
	req := httptest.NewRequest(http.MethodPost, "/api/v1/models", strings.NewReader(body))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=X")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusCreated || loc == "" {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	return loc[strings.LastIndex(loc, "/")+1:]
}
