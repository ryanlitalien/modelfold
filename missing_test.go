package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestScannerHidesAndRestoresMissingFolders(t *testing.T) {
	srv, _, designsDir, _ := setupTestServer(t, "")
	ctx := context.Background()
	for _, d := range []string{"keep", "gone", "userdeleted"} {
		if err := os.MkdirAll(filepath.Join(designsDir, d), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(designsDir, d, "a.stl"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	scan := func() ScanReport {
		t.Helper()
		rep, err := srv.scanner.ScanAll(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	total := func(q string) int {
		t.Helper()
		res, err := srv.store.ListModels(ctx, ListFilter{Query: q})
		if err != nil {
			t.Fatal(err)
		}
		return res.Total
	}
	scan()
	id, _, err := srv.store.FindModelByPath(ctx, "designs", "gone")
	if err != nil || id == "" {
		t.Fatalf("model not found: %v", err)
	}
	if err := srv.store.SetModelTags(ctx, id, []string{"mytag"}); err != nil {
		t.Fatal(err)
	}
	delID, _, _ := srv.store.FindModelByPath(ctx, "designs", "userdeleted")
	if err := srv.store.DeleteModel(ctx, delID, false); err != nil {
		t.Fatal(err)
	}

	// Folder removed: hidden from the list and from search, and reported once.
	away := filepath.Join(t.TempDir(), "gone")
	if err := os.Rename(filepath.Join(designsDir, "gone"), away); err != nil {
		t.Fatal(err)
	}
	if rep := scan(); rep.ModelsMissing != 1 {
		t.Fatalf("want 1 missing, got %+v", rep)
	}
	if rep := scan(); rep.ModelsMissing != 0 {
		t.Fatalf("reported twice: %+v", rep)
	}
	if n := total(""); n != 1 {
		t.Fatalf("want 1 model listed, got %d", n)
	}
	if n := total("gone"); n != 0 {
		t.Fatalf("missing model still searchable")
	}

	// Folder back: same model, tags kept. A model the user deleted stays deleted.
	if err := os.Rename(away, filepath.Join(designsDir, "gone")); err != nil {
		t.Fatal(err)
	}
	if rep := scan(); rep.ModelsRestored != 1 || rep.ModelsAdded != 0 {
		t.Fatalf("want 1 restored, got %+v", rep)
	}
	m, err := srv.store.GetModel(ctx, id)
	if err != nil || len(m.Tags) != 1 || len(m.Files) != 1 {
		t.Fatalf("restored model incomplete: %+v err=%v", m, err)
	}
	if n := total(""); n != 2 {
		t.Fatalf("want 2 models listed, got %d", n)
	}

	// Empty root (share not mounted): the catalog is left alone.
	mounted := designsDir + ".real"
	if err := os.Rename(designsDir, mounted); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(designsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if rep := scan(); rep.ModelsMissing != 0 || total("") != 2 {
		t.Fatalf("empty root changed the catalog: %+v", rep)
	}
}
