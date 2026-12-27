package main

import (
	"context"
	"testing"
)

func TestSearchPunctuationAndNonASCII(t *testing.T) {
	srv, _, _, _ := setupTestServer(t, "")
	ctx := context.Background()
	add := func(name, file string) {
		t.Helper()
		id, err := srv.store.UpsertModel(ctx, UpsertModelInput{LibraryID: "imports", Name: name, RelPath: name})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := srv.store.UpsertModelFile(ctx, ModelFile{ModelID: id, RelPath: file, Filename: file}); err != nil {
			t.Fatal(err)
		}
		if err := srv.store.RebuildFTSForModel(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	add("Holder", "holder_v0.4.stl")
	add("Lid", "大盒盖.stl")
	add("Café sign", "sign.stl")
	add("Gear 04", "gear-100%.stl")

	for q, want := range map[string]int{
		"holder":          1,
		"hold":            1,
		"0.4":             1,
		"v0.4":            1,
		"holder_v0.4":     1,
		"holder v0.4":     1,
		"holder_v0.4.stl": 1,
		"0.5":             0,
		"盒盖":              1,
		"café":            1,
		"cafe":            1,
		"gear-100":        1,
		"100%":            1,
		"%":               1,
		`"`:               0,
		`gear" OR "lid`:   0,
		"a\x00b":          0,
		"":                4,
		"   ":             4,
	} {
		res, err := srv.store.ListModels(ctx, ListFilter{Query: q})
		if err != nil {
			t.Errorf("search %q: %v", q, err)
			continue
		}
		if res.Total != want || len(res.Items) != want {
			t.Errorf("search %q: total=%d items=%d, want %d", q, res.Total, len(res.Items), want)
		}
	}
}
