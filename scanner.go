package main

import (
	"context"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode"
)

// ScanReport summarizes a library scan run.
type ScanReport struct {
	LibrariesScanned int `json:"libraries_scanned"`
	RootFilesSkipped int `json:"root_files_skipped"`
	ModelsAdded      int `json:"models_added"`
	ModelsUpdated    int `json:"models_updated"`
	FilesAdded       int `json:"files_added"`
	FilesRemoved     int `json:"files_removed"`
	ModelsMissing    int `json:"models_missing"`
	ModelsRestored   int `json:"models_restored"`
}

// Scanner walks configured library folders in-place to pick up newly added or synced files.
type Scanner struct {
	store   *Store
	storage Storage
	mu      sync.Mutex

	rootFiles map[string]int // library ID -> loose root files last reported in the log
}

func NewScanner(store *Store, storage Storage) *Scanner {
	return &Scanner{store: store, storage: storage, rootFiles: map[string]int{}}
}

func humanizeFolderName(relPath string) string {
	base := filepath.Base(relPath)
	// Strip trailing Manyfold "#123" suffix if present.
	if idx := strings.LastIndex(base, "#"); idx > 0 {
		allDigits := true
		for _, r := range base[idx+1:] {
			if !unicode.IsDigit(r) {
				allDigits = false
				break
			}
		}
		if allDigits {
			base = base[:idx]
		}
	}
	words := strings.FieldsFunc(base, func(r rune) bool {
		return r == '-' || r == '_' || r == ' '
	})
	for i, w := range words {
		if len(w) > 0 {
			rs := []rune(w)
			rs[0] = unicode.ToUpper(rs[0])
			words[i] = string(rs)
		}
	}
	if len(words) == 0 {
		return "Untitled"
	}
	return strings.Join(words, " ")
}

func (sc *Scanner) ScanAll(ctx context.Context) (ScanReport, error) {
	sc.mu.Lock()
	defer sc.mu.Unlock()

	libs, err := sc.store.ListLibraries(ctx)
	if err != nil {
		return ScanReport{}, err
	}
	var rep ScanReport
	for _, lib := range libs {
		r, err := sc.scanLibraryLocked(ctx, lib)
		if err != nil {
			return rep, err
		}
		rep.LibrariesScanned++
		rep.RootFilesSkipped += r.RootFilesSkipped
		rep.ModelsAdded += r.ModelsAdded
		rep.ModelsUpdated += r.ModelsUpdated
		rep.FilesAdded += r.FilesAdded
		rep.FilesRemoved += r.FilesRemoved
		rep.ModelsMissing += r.ModelsMissing
		rep.ModelsRestored += r.ModelsRestored
	}
	return rep, nil
}

func (sc *Scanner) scanLibraryLocked(ctx context.Context, lib Library) (ScanReport, error) {
	var rep ScanReport
	st, err := os.Stat(lib.RootPath)
	if err != nil || !st.IsDir() {
		return rep, nil
	}

	// Load all known models (including soft-deleted ones so we don't resurrect deleted items).
	rows, err := sc.store.db.QueryContext(ctx, `SELECT id, rel_path, deleted_at, missing FROM models WHERE library_id = ?`, lib.ID)
	if err != nil {
		return rep, err
	}
	type knownModel struct {
		id      string
		relPath string
		deleted bool
		missing bool
	}
	knownByRel := map[string]knownModel{}
	var activeModels []knownModel
	for rows.Next() {
		var km knownModel
		var del *string
		if err := rows.Scan(&km.id, &km.relPath, &del, &km.missing); err != nil {
			_ = rows.Close()
			return rep, err
		}
		km.relPath = filepath.ToSlash(filepath.Clean(km.relPath))
		km.deleted = del != nil
		knownByRel[km.relPath] = km
		if !km.deleted || km.missing {
			activeModels = append(activeModels, km)
		}
	}
	_ = rows.Close()

	// 1. Refresh files inside every existing active model directory.
	// An empty root usually means a network share is not mounted, so nothing is marked missing then.
	rootHasEntries := false
	if ents, rerr := os.ReadDir(lib.RootPath); rerr == nil {
		rootHasEntries = len(ents) > 0
	}
	for _, km := range activeModels {
		_, serr := os.Stat(filepath.Join(lib.RootPath, filepath.FromSlash(km.relPath)))
		switch {
		case serr == nil && km.missing:
			if err := sc.store.SetModelMissing(ctx, km.id, false); err != nil {
				return rep, err
			}
			rep.ModelsRestored++
		case os.IsNotExist(serr):
			if !km.missing && rootHasEntries {
				if err := sc.store.SetModelMissing(ctx, km.id, true); err != nil {
					return rep, err
				}
				rep.ModelsMissing++
			}
			continue
		case serr != nil:
			continue // unreadable, not gone: leave the catalog as it is
		}
		added, removed, changed, err := sc.syncModelDir(ctx, lib, km.id, km.relPath)
		if err != nil {
			return rep, err
		}
		rep.FilesAdded += added
		rep.FilesRemoved += removed
		if changed {
			rep.ModelsUpdated++
		}
	}

	// 2. Discover new model directories not already inside any known model directory.
	var newDirs []string
	err = filepath.WalkDir(lib.RootPath, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		if p == lib.RootPath {
			return nil
		}
		if isIgnoredDir(d.Name()) {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(lib.RootPath, p)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(filepath.Clean(rel))
		if _, exists := knownByRel[relSlash]; exists {
			return filepath.SkipDir
		}
		// Check if this directory directly contains at least one catalogable file.
		ents, err := os.ReadDir(p)
		if err != nil {
			return nil
		}
		hasFile := false
		for _, e := range ents {
			if !e.IsDir() && isCatalogableFile(e.Name()) {
				hasFile = true
				break
			}
		}
		if hasFile {
			newDirs = append(newDirs, relSlash)
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		return rep, err
	}

	// Every model is a folder, so files directly in the library root are not cataloged. Say so once.
	if ents, rerr := os.ReadDir(lib.RootPath); rerr == nil {
		for _, e := range ents {
			if !e.IsDir() && isCatalogableFile(e.Name()) {
				rep.RootFilesSkipped++
			}
		}
		if n := rep.RootFilesSkipped; n != sc.rootFiles[lib.ID] {
			sc.rootFiles[lib.ID] = n
			if n > 0 {
				log.Printf("library %q: %d file(s) directly in %s are not cataloged; put each model in its own folder", lib.ID, n, lib.RootPath)
			}
		}
	}

	sort.Strings(newDirs)
	for _, relSlash := range newDirs {
		id, err := sc.store.UpsertModel(ctx, UpsertModelInput{
			LibraryID: lib.ID,
			Name:      humanizeFolderName(relSlash),
			RelPath:   relSlash,
		})
		if err != nil {
			return rep, err
		}
		added, _, _, err := sc.syncModelDir(ctx, lib, id, relSlash)
		if err != nil {
			return rep, err
		}
		rep.ModelsAdded++
		rep.FilesAdded += added
	}
	return rep, nil
}

// syncModelDir reconciles files on disk inside one model directory against model_files.
func (sc *Scanner) syncModelDir(ctx context.Context, lib Library, modelID, modelRel string) (added, removed int, changed bool, err error) {
	dirAbs, err := sc.storage.ResolvePath(lib.RootPath, modelRel)
	if err != nil {
		return 0, 0, false, nil
	}
	if st, serr := os.Stat(dirAbs); serr != nil || !st.IsDir() {
		return 0, 0, false, nil
	}

	existingFiles, err := sc.store.modelFiles(ctx, modelID)
	if err != nil {
		return 0, 0, false, err
	}
	existingByRel := map[string]ModelFile{}
	for _, f := range existingFiles {
		existingByRel[f.RelPath] = f
	}

	seenOnDisk := map[string]bool{}
	var readmePath string

	_ = filepath.WalkDir(dirAbs, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			if p != dirAbs && isIgnoredDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !isCatalogableFile(d.Name()) {
			return nil
		}
		rel, rerr := filepath.Rel(dirAbs, p)
		if rerr != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		seenOnDisk[relSlash] = true

		lowBase := strings.ToLower(d.Name())
		if readmePath == "" && (lowBase == "readme.txt" || lowBase == "readme.md") {
			readmePath = p
		}

		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		ext, mt, isPr, isIm := classifyFile(d.Name())
		if cur, ok := existingByRel[relSlash]; ok {
			if cur.Size == info.Size() && cur.MimeType == mt && cur.IsPrintable == isPr && cur.IsImage == isIm {
				return nil
			}
			sum := cur.SHA256
			if sum != "" && cur.Size != info.Size() {
				// The content changed on disk, so the hash stored at upload no longer describes it.
				if sum, ierr = sha256File(p); ierr != nil {
					return nil
				}
			}
			_, uerr := sc.store.UpsertModelFile(ctx, ModelFile{
				ID:          cur.ID,
				ModelID:     modelID,
				RelPath:     relSlash,
				Filename:    d.Name(),
				Ext:         ext,
				MimeType:    mt,
				Size:        info.Size(),
				SHA256:      sum,
				UpAxis:      cur.UpAxis,
				IsPrintable: isPr,
				IsImage:     isIm,
			})
			if uerr == nil {
				changed = true
			}
			return nil
		}

		_, uerr := sc.store.UpsertModelFile(ctx, ModelFile{
			ModelID:     modelID,
			RelPath:     relSlash,
			Filename:    d.Name(),
			Ext:         ext,
			MimeType:    mt,
			Size:        info.Size(),
			UpAxis:      "+z",
			IsPrintable: isPr,
			IsImage:     isIm,
		})
		if uerr == nil {
			added++
			changed = true
		}
		return nil
	})

	for relSlash := range existingByRel {
		if !seenOnDisk[relSlash] {
			if derr := sc.store.DeleteModelFileByRelPath(ctx, modelID, relSlash); derr == nil {
				removed++
				changed = true
			}
		}
	}

	// Populate source_url / notes from README.txt if still blank.
	if readmePath != "" {
		var curNotes, curURL string
		_ = sc.store.db.QueryRowContext(ctx, `SELECT notes, source_url FROM models WHERE id = ?`, modelID).Scan(&curNotes, &curURL)
		if curNotes == "" || curURL == "" {
			srcURL, notes := parseReadmeMetadata(readmePath)
			newNotes := curNotes
			if newNotes == "" {
				newNotes = notes
			}
			newURL := curURL
			if newURL == "" {
				newURL = srcURL
			}
			if newNotes != curNotes || newURL != curURL {
				_, _ = sc.store.db.ExecContext(ctx, `UPDATE models SET notes=?, source_url=?, updated_at=? WHERE id=?`, newNotes, newURL, nowISO(), modelID)
				changed = true
			}
		}
	}

	if changed {
		_ = sc.store.RebuildFTSForModel(ctx, modelID)
	}
	return added, removed, changed, nil
}
