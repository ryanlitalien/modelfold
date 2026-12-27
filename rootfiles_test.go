package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestScanReportsLooseRootFiles(t *testing.T) {
	srv, _, designsDir, _ := setupTestServer(t, "")
	for _, name := range []string{"loose.stl", "datapackage.json", ".hidden.stl"} {
		if err := os.WriteFile(filepath.Join(designsDir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := srv.scanner.ScanAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.RootFilesSkipped != 1 || rep.ModelsAdded != 0 {
		t.Fatalf("unexpected report: %+v", rep)
	}
}
