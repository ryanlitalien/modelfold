package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

type Server struct {
	cfg     Config
	store   *Store
	storage Storage
	scanner *Scanner
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": msg})
}

func (s *Server) bearerValid(r *http.Request) bool {
	if len(s.cfg.APITokens) == 0 {
		return true
	}
	const prefix = "Bearer "
	hdr := r.Header.Get("Authorization")
	if len(hdr) <= len(prefix) || !strings.EqualFold(hdr[:len(prefix)], prefix) {
		return false
	}
	got := []byte(strings.TrimSpace(hdr[len(prefix):]))
	for tok := range s.cfg.APITokens {
		if subtle.ConstantTimeCompare(got, []byte(tok)) == 1 {
			return true
		}
	}
	return false
}

func (s *Server) requireWriteAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.bearerValid(r) {
			writeError(w, http.StatusUnauthorized, "missing or invalid Bearer token")
			return
		}
		next(w, r)
	}
}

func (s *Server) requireReadAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.RequireReadAuth && !s.bearerValid(r) {
			writeError(w, http.StatusUnauthorized, "missing or invalid Bearer token")
			return
		}
		next(w, r)
	}
}

// setContentHeaders sets safe HTTP headers for raw asset delivery (nosniff + sandbox CSP for active types).
func setContentHeaders(w http.ResponseWriter, contentType, name string) {
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	mt, _, _ := mime.ParseMediaType(contentType)
	switch {
	case mt == "text/html", mt == "image/svg+xml", mt == "application/xhtml+xml",
		strings.HasSuffix(mt, "/xml"), strings.HasSuffix(mt, "+xml"):
		w.Header().Set("Content-Security-Policy", "sandbox")
	}
	if name != "" {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": path.Base(name)}))
	}
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	st, err := s.store.Stats(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"service":     "modelfold",
		"libraries":   st.Libraries,
		"models":      st.Models,
		"files":       st.Files,
		"total_bytes": st.TotalBytes,
		"heap_bytes":  ms.HeapAlloc,
		"auth_writes": len(s.cfg.APITokens) > 0,
	})
}

func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	st, err := s.store.Stats(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	fmt.Fprintf(w, "# HELP modelfold_up 1 if modelfold is healthy.\n# TYPE modelfold_up gauge\nmodelfold_up 1\n")
	fmt.Fprintf(w, "# HELP modelfold_models_total Active 3D models in catalog.\n# TYPE modelfold_models_total gauge\nmodelfold_models_total %d\n", st.Models)
	fmt.Fprintf(w, "# HELP modelfold_files_total Indexed files across all active models.\n# TYPE modelfold_files_total gauge\nmodelfold_files_total %d\n", st.Files)
	fmt.Fprintf(w, "# HELP modelfold_bytes_total Total size in bytes of indexed model files.\n# TYPE modelfold_bytes_total gauge\nmodelfold_bytes_total %d\n", st.TotalBytes)
	fmt.Fprintf(w, "# HELP modelfold_heap_bytes Current Go heap allocation in bytes.\n# TYPE modelfold_heap_bytes gauge\nmodelfold_heap_bytes %d\n", ms.HeapAlloc)
}

func (s *Server) listLibraries(w http.ResponseWriter, r *http.Request) {
	libs, err := s.store.ListLibraries(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"libraries": libs})
}

func (s *Server) listTags(w http.ResponseWriter, r *http.Request) {
	tags, err := s.store.ListTags(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tags": tags})
}

func (s *Server) listModels(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit == 0 {
		limit, _ = strconv.Atoi(q.Get("per_page"))
	}
	res, err := s.store.ListModels(r.Context(), ListFilter{
		Query:     q.Get("q"),
		Tag:       q.Get("tag"),
		LibraryID: q.Get("library"),
		Page:      page,
		Limit:     limit,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) getModel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	m, err := s.store.GetModel(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "model not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) rawFile(w http.ResponseWriter, r *http.Request) {
	mid := r.PathValue("id")
	fid := r.PathValue("fid")
	f, lib, modelRel, err := s.store.GetModelFile(r.Context(), mid, fid)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "file not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	absPath, err := s.storage.ResolvePath(lib.RootPath, filepath.Join(modelRel, f.RelPath))
	if err != nil {
		writeError(w, http.StatusForbidden, "invalid file path")
		return
	}
	fp, err := os.Open(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			writeError(w, http.StatusNotFound, "file missing on disk")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer fp.Close()
	info, err := fp.Stat()
	if err != nil || info.IsDir() {
		writeError(w, http.StatusNotFound, "file unavailable")
		return
	}
	// Built from the file on disk, not the stored hash, so an edit is visible before the next scan.
	w.Header().Set("ETag", fmt.Sprintf(`"%x-%x"`, info.ModTime().UnixNano(), info.Size()))
	w.Header().Set("Cache-Control", "private, max-age=300")
	setContentHeaders(w, f.MimeType, f.Filename)
	http.ServeContent(w, r, f.Filename, info.ModTime(), fp)
}

func parseTagsValues(vals []string) []string {
	var out []string
	for _, v := range vals {
		for _, part := range strings.Split(v, ",") {
			if t := strings.TrimSpace(part); t != "" {
				out = append(out, t)
			}
		}
	}
	return cleanTags(out)
}

func defaultModelName(filename string) string {
	base := filepath.Base(filename)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	return humanizeFolderName(stem)
}

func (s *Server) createModel(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxUploadBytes)
	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "expected multipart/form-data upload: "+err.Error())
		return
	}

	var (
		name      string
		notes     string
		sourceURL string
		license   string
		libID     string
		tagVals   []string
	)

	// Stage uploaded files into a temp dir first so we know name/library before finalizing on ZFS.
	tmpDir, err := os.MkdirTemp("", "modelfold-upload-*")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer os.RemoveAll(tmpDir)

	type stagedFile struct {
		origName string
		tmpPath  string
		size     int64
	}
	var staged []stagedFile
	var totalBytes int64

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, "multipart read error: "+err.Error())
			return
		}
		field := part.FormName()
		fname := part.FileName()
		if fname == "" {
			data, _ := io.ReadAll(io.LimitReader(part, 64*1024))
			_ = part.Close()
			val := strings.TrimSpace(string(data))
			switch field {
			case "name":
				name = val
			case "notes", "description":
				notes = val
			case "source_url":
				sourceURL = val
			case "license":
				license = val
			case "library", "library_id":
				libID = val
			case "tags", "keywords", "tag":
				tagVals = append(tagVals, val)
			}
			continue
		}

		cleanFn := sanitizeFilename(fname)
		tf, err := os.CreateTemp(tmpDir, "up-*")
		if err != nil {
			_ = part.Close()
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		rem := s.cfg.MaxUploadBytes - totalBytes
		if rem < 0 {
			rem = 0
		}
		n, copyErr := io.Copy(tf, io.LimitReader(part, rem+1))
		_ = part.Close()
		_ = tf.Close()
		if copyErr != nil {
			writeError(w, http.StatusBadRequest, "file upload error: "+copyErr.Error())
			return
		}
		totalBytes += n
		if totalBytes > s.cfg.MaxUploadBytes {
			writeError(w, http.StatusRequestEntityTooLarge, "upload exceeds maximum size")
			return
		}
		staged = append(staged, stagedFile{origName: cleanFn, tmpPath: tf.Name(), size: n})
	}

	if !validSourceURL(sourceURL) {
		writeError(w, http.StatusBadRequest, "source_url must start with http:// or https://")
		return
	}
	if len(staged) == 0 {
		writeError(w, http.StatusBadRequest, "no files uploaded")
		return
	}

	var lib Library
	if libID != "" {
		lib, err = s.store.GetLibrary(r.Context(), libID)
	} else {
		lib, err = s.store.DefaultLibrary(r.Context())
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "target library not found")
		return
	}
	if lib.ReadOnly {
		writeError(w, http.StatusForbidden, "target library is read-only")
		return
	}

	for _, sf := range staged {
		if msg := unsupportedUpload(sf.origName); msg != "" {
			writeError(w, http.StatusUnsupportedMediaType, msg)
			return
		}
	}

	if name == "" {
		name = defaultModelName(staged[0].origName)
	}
	modelID := newID()
	relDir := fmt.Sprintf("%s-%s", slugify(name), modelID[:6])

	var written []WrittenFile
	cleanupDir := true
	defer func() {
		if cleanupDir {
			_ = s.storage.RemoveDir(lib.RootPath, relDir)
		}
	}()

	for _, sf := range staged {
		ext := strings.ToLower(filepath.Ext(sf.origName))
		if ext == ".zip" {
			extracted, zerr := s.storage.ExtractZip(lib.RootPath, relDir, sf.tmpPath, s.cfg.MaxUploadBytes)
			if zerr != nil {
				writeError(w, http.StatusBadRequest, "invalid zip archive: "+zerr.Error())
				return
			}
			written = append(written, catalogable(extracted)...)
			continue
		}
		if isIgnoredFile(sf.origName) {
			continue
		}
		f, oerr := os.Open(sf.tmpPath)
		if oerr != nil {
			writeError(w, http.StatusInternalServerError, oerr.Error())
			return
		}
		wf, werr := s.storage.WriteFile(lib.RootPath, relDir, sf.origName, f, s.cfg.MaxUploadBytes)
		_ = f.Close()
		if werr != nil {
			writeError(w, http.StatusInternalServerError, werr.Error())
			return
		}
		written = append(written, wf)
	}

	if len(written) == 0 {
		writeError(w, http.StatusBadRequest, "no valid model files found in upload")
		return
	}

	// Pull Thingiverse URL & notes from README.txt if not explicitly supplied.
	for _, wf := range written {
		low := strings.ToLower(filepath.Base(wf.RelPath))
		if low == "readme.txt" || low == "readme.md" {
			u, n := parseReadmeMetadata(wf.AbsPath)
			if sourceURL == "" {
				sourceURL = u
			}
			if notes == "" {
				notes = n
			}
			break
		}
	}

	_, err = s.store.UpsertModel(r.Context(), UpsertModelInput{
		ID:        modelID,
		LibraryID: lib.ID,
		Name:      name,
		RelPath:   relDir,
		Notes:     notes,
		SourceURL: sourceURL,
		License:   license,
		Tags:      parseTagsValues(tagVals),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	for _, wf := range written {
		ext, mt, isPr, isIm := classifyFile(wf.RelPath)
		_, err := s.store.UpsertModelFile(r.Context(), ModelFile{
			ModelID:     modelID,
			RelPath:     wf.RelPath,
			Filename:    filepath.Base(wf.RelPath),
			Ext:         ext,
			MimeType:    mt,
			Size:        wf.Size,
			SHA256:      wf.SHA256,
			UpAxis:      "+z",
			IsPrintable: isPr,
			IsImage:     isIm,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	_ = s.store.RebuildFTSForModel(r.Context(), modelID)
	cleanupDir = false

	m, err := s.store.GetModel(r.Context(), modelID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Location", "/api/v1/models/"+m.ID)
	writeJSON(w, http.StatusCreated, m)
}

// unsupportedUpload returns an error message if the scanner would never catalog this file.
// Files that are ignored on purpose (.DS_Store, raw G-code) are not an error; they are skipped.
func unsupportedUpload(filename string) string {
	if strings.EqualFold(filepath.Ext(filename), ".zip") || isIgnoredFile(filename) || isCatalogableFile(filename) {
		return ""
	}
	return fmt.Sprintf("unsupported file type: %s", filename)
}

// catalogable drops files the scanner would not index. They stay on disk, as unpacked.
func catalogable(files []WrittenFile) []WrittenFile {
	out := make([]WrittenFile, 0, len(files))
	for _, wf := range files {
		if isCatalogableFile(wf.RelPath) {
			out = append(out, wf)
		}
	}
	return out
}

// extractUploadedZip stages an uploaded zip in a temp file and unpacks it into a model folder.
func (s *Server) extractUploadedZip(lib Library, relDir string, r io.Reader) ([]WrittenFile, error) {
	tf, err := os.CreateTemp("", "modelfold-upload-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tf.Name())
	_, err = io.Copy(tf, r)
	if cerr := tf.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	return s.storage.ExtractZip(lib.RootPath, relDir, tf.Name(), s.cfg.MaxUploadBytes)
}

func (s *Server) addModelFiles(w http.ResponseWriter, r *http.Request) {
	mid := r.PathValue("id")
	m, err := s.store.GetModel(r.Context(), mid)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "model not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	lib, err := s.store.GetLibrary(r.Context(), m.LibraryID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if lib.ReadOnly {
		writeError(w, http.StatusForbidden, "model belongs to a read-only library")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxUploadBytes)
	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "expected multipart/form-data")
		return
	}
	added := 0
	// Runs on early returns too, so files stored before a rejected one are searchable.
	defer func() {
		if added > 0 {
			_ = s.store.RebuildFTSForModel(r.Context(), m.ID)
		}
	}()
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		fname := part.FileName()
		if fname == "" || isIgnoredFile(fname) {
			_ = part.Close()
			continue
		}
		if msg := unsupportedUpload(fname); msg != "" {
			_ = part.Close()
			writeError(w, http.StatusUnsupportedMediaType, msg)
			return
		}
		var written []WrittenFile
		if strings.EqualFold(filepath.Ext(fname), ".zip") {
			extracted, zerr := s.extractUploadedZip(lib, m.RelPath, part)
			_ = part.Close()
			if zerr != nil {
				writeError(w, http.StatusBadRequest, "invalid zip archive: "+zerr.Error())
				return
			}
			written = catalogable(extracted)
		} else {
			wf, werr := s.storage.WriteFile(lib.RootPath, m.RelPath, fname, part, s.cfg.MaxUploadBytes)
			_ = part.Close()
			if werr != nil {
				writeError(w, http.StatusInternalServerError, werr.Error())
				return
			}
			written = []WrittenFile{wf}
		}
		for _, wf := range written {
			ext, mt, isPr, isIm := classifyFile(wf.RelPath)
			if _, err := s.store.UpsertModelFile(r.Context(), ModelFile{
				ModelID:     m.ID,
				RelPath:     wf.RelPath,
				Filename:    filepath.Base(wf.RelPath),
				Ext:         ext,
				MimeType:    mt,
				Size:        wf.Size,
				SHA256:      wf.SHA256,
				UpAxis:      "+z",
				IsPrintable: isPr,
				IsImage:     isIm,
			}); err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			added++
		}
	}
	if added == 0 {
		writeError(w, http.StatusBadRequest, "no valid files uploaded")
		return
	}
	updated, err := s.store.GetModel(r.Context(), m.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) patchModel(w http.ResponseWriter, r *http.Request) {
	mid := r.PathValue("id")
	var req struct {
		Name          *string  `json:"name"`
		Notes         *string  `json:"notes"`
		SourceURL     *string  `json:"source_url"`
		License       *string  `json:"license"`
		PreviewFileID *string  `json:"preview_file_id"`
		Tags          []string `json:"tags"`
		Keywords      []string `json:"keywords"`
	}
	// Decode into raw map too so we know whether tags/keywords was explicitly passed (even as []).
	body, err := io.ReadAll(io.LimitReader(r.Body, 256*1024))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	raw := map[string]json.RawMessage{}
	_ = json.Unmarshal(body, &raw)

	in := UpdateModelInput{
		Name:          req.Name,
		Notes:         req.Notes,
		SourceURL:     req.SourceURL,
		License:       req.License,
		PreviewFileID: req.PreviewFileID,
	}
	if _, hasTags := raw["tags"]; hasTags {
		t := req.Tags
		if t == nil {
			t = []string{}
		}
		in.Tags = &t
	} else if _, hasKW := raw["keywords"]; hasKW {
		t := req.Keywords
		if t == nil {
			t = []string{}
		}
		in.Tags = &t
	}

	m, err := s.store.UpdateModel(r.Context(), mid, in)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "model not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) deleteModel(w http.ResponseWriter, r *http.Request) {
	mid := r.PathValue("id")
	purge := r.URL.Query().Get("purge") == "1" || r.URL.Query().Get("purge") == "true"

	m, err := s.store.GetModel(r.Context(), mid)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "model not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if purge {
		lib, err := s.store.GetLibrary(r.Context(), m.LibraryID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if lib.ReadOnly {
			writeError(w, http.StatusForbidden, "cannot purge files from a read-only library")
			return
		}
		if err := s.storage.RemoveDir(lib.RootPath, m.RelPath); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to remove model files: "+err.Error())
			return
		}
	}

	if err := s.store.DeleteModel(r.Context(), mid, purge); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": mid, "purged": purge})
}

func (s *Server) scanNow(w http.ResponseWriter, r *http.Request) {
	rep, err := s.scanner.ScanAll(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "scan": rep})
}
