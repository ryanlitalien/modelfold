package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("not found")

// Library represents a registered model library root.
type Library struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	RootPath   string `json:"root_path"`
	IsDefault  bool   `json:"is_default"`
	ReadOnly   bool   `json:"read_only"`
	ModelCount int    `json:"model_count"`
}

// ModelFile represents one file belonging to a model.
type ModelFile struct {
	ID          string `json:"id"`
	ModelID     string `json:"model_id"`
	RelPath     string `json:"rel_path"`
	Filename    string `json:"filename"`
	Ext         string `json:"ext"`
	MimeType    string `json:"mime_type"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256,omitempty"`
	UpAxis      string `json:"up"`
	IsPrintable bool   `json:"printable"`
	IsImage     bool   `json:"is_image"`
	RawURL      string `json:"raw_url"`
	CreatedAt   string `json:"created_at"`
}

// Model represents a 3D model entry with all metadata and files.
type Model struct {
	ID             string      `json:"id"`
	LibraryID      string      `json:"library_id"`
	LibraryName    string      `json:"library_name,omitempty"`
	Name           string      `json:"name"`
	RelPath        string      `json:"rel_path"`
	Notes          string      `json:"notes"`
	SourceURL      string      `json:"source_url"`
	License        string      `json:"license"`
	PreviewFileID  string      `json:"preview_file_id"`
	PreviewImage   string      `json:"preview_image"`
	Tags           []string    `json:"tags"`
	Files          []ModelFile `json:"files"`
	PrintableCount int         `json:"printable_count"`
	FileCount      int         `json:"file_count"`
	FirstPrintable *ModelFile  `json:"first_printable,omitempty"`
	SourceExts     []string    `json:"source_exts"`
	CreatedAt      string      `json:"created_at"`
	UpdatedAt      string      `json:"updated_at"`
}

// TagCount represents a tag and how many active models use it.
type TagCount struct {
	Tag   string `json:"tag"`
	Count int    `json:"count"`
}

// Stats holds aggregate catalog counters for /healthz and /metrics.
type Stats struct {
	Libraries  int   `json:"libraries"`
	Models     int   `json:"models"`
	Files      int   `json:"files"`
	TotalBytes int64 `json:"total_bytes"`
}

// Store wraps the SQLite database.
type Store struct {
	db *sql.DB
}

func openStore(dbPath string) (*Store, error) {
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
	}
	dsn := dbPath
	if dbPath != ":memory:" {
		dsn = fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)", dbPath)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// SQLite handles concurrent readers cleanly in WAL mode, and a single writer avoids SQLITE_BUSY.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if dbPath == ":memory:" {
		for _, p := range []string{"PRAGMA foreign_keys = ON", "PRAGMA busy_timeout = 5000"} {
			if _, err := db.Exec(p); err != nil {
				_ = db.Close()
				return nil, err
			}
		}
	}

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	schema := `
CREATE TABLE IF NOT EXISTS libraries (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	root_path TEXT NOT NULL UNIQUE,
	is_default INTEGER NOT NULL DEFAULT 0,
	read_only INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS models (
	id TEXT PRIMARY KEY,
	library_id TEXT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	rel_path TEXT NOT NULL,
	notes TEXT NOT NULL DEFAULT '',
	source_url TEXT NOT NULL DEFAULT '',
	license TEXT NOT NULL DEFAULT '',
	preview_file_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	deleted_at TEXT,
	UNIQUE(library_id, rel_path)
);

CREATE INDEX IF NOT EXISTS idx_models_updated ON models(updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_models_library ON models(library_id);

CREATE TABLE IF NOT EXISTS model_files (
	id TEXT PRIMARY KEY,
	model_id TEXT NOT NULL REFERENCES models(id) ON DELETE CASCADE,
	rel_path TEXT NOT NULL,
	filename TEXT NOT NULL,
	ext TEXT NOT NULL DEFAULT '',
	mime_type TEXT NOT NULL DEFAULT 'application/octet-stream',
	size INTEGER NOT NULL DEFAULT 0,
	sha256 TEXT NOT NULL DEFAULT '',
	up_axis TEXT NOT NULL DEFAULT '+z',
	is_printable INTEGER NOT NULL DEFAULT 0,
	is_image INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	UNIQUE(model_id, rel_path)
);

CREATE INDEX IF NOT EXISTS idx_files_model ON model_files(model_id);

CREATE TABLE IF NOT EXISTS model_tags (
	model_id TEXT NOT NULL REFERENCES models(id) ON DELETE CASCADE,
	tag TEXT NOT NULL,
	PRIMARY KEY (model_id, tag)
);

CREATE INDEX IF NOT EXISTS idx_tags_tag ON model_tags(tag);

CREATE VIRTUAL TABLE IF NOT EXISTS models_fts USING fts5(
	model_id UNINDEXED,
	name,
	notes,
	tags,
	filenames,
	tokenize='unicode61'
);
`
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}
	// missing = 1 marks a model hidden by the scanner because its folder is gone, as opposed to one
	// the user deleted. The scanner restores it, tags and notes included, if the folder comes back.
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('models') WHERE name = 'missing'`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		if _, err := s.db.Exec(`ALTER TABLE models ADD COLUMN missing INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	return nil
}

// SetModelMissing hides a model whose folder is gone, or restores one whose folder came back.
func (s *Store) SetModelMissing(ctx context.Context, id string, missing bool) error {
	q := `UPDATE models SET missing = 0, deleted_at = NULL WHERE id = ? AND missing = 1`
	args := []any{id}
	if missing {
		q = `UPDATE models SET missing = 1, deleted_at = ? WHERE id = ? AND deleted_at IS NULL`
		args = []any{nowISO(), id}
	}
	if _, err := s.db.ExecContext(ctx, q, args...); err != nil {
		return err
	}
	return s.RebuildFTSForModel(ctx, id)
}

func nowISO() string { return time.Now().UTC().Format(time.RFC3339) }

// SyncLibraries upserts configured libraries into the DB.
func (s *Store) SyncLibraries(ctx context.Context, specs []LibrarySpec) error {
	now := nowISO()
	for _, sp := range specs {
		def := 0
		if sp.IsDefault {
			def = 1
		}
		ro := 0
		if sp.ReadOnly {
			ro = 1
		}
		_, err := s.db.ExecContext(ctx, `
INSERT INTO libraries (id, name, root_path, is_default, read_only, created_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	name = excluded.name,
	root_path = excluded.root_path,
	is_default = excluded.is_default,
	read_only = excluded.read_only`,
			sp.ID, sp.Name, sp.RootPath, def, ro, now)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ListLibraries(ctx context.Context) ([]Library, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT l.id, l.name, l.root_path, l.is_default, l.read_only,
	(SELECT COUNT(*) FROM models m WHERE m.library_id = l.id AND m.deleted_at IS NULL)
FROM libraries l
ORDER BY l.is_default DESC, l.id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Library
	for rows.Next() {
		var l Library
		var def, ro int
		if err := rows.Scan(&l.ID, &l.Name, &l.RootPath, &def, &ro, &l.ModelCount); err != nil {
			return nil, err
		}
		l.IsDefault = def != 0
		l.ReadOnly = ro != 0
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *Store) GetLibrary(ctx context.Context, id string) (Library, error) {
	var l Library
	var def, ro int
	err := s.db.QueryRowContext(ctx, `
SELECT id, name, root_path, is_default, read_only FROM libraries WHERE id = ?`, id).
		Scan(&l.ID, &l.Name, &l.RootPath, &def, &ro)
	if errors.Is(err, sql.ErrNoRows) {
		return Library{}, ErrNotFound
	}
	if err != nil {
		return Library{}, err
	}
	l.IsDefault = def != 0
	l.ReadOnly = ro != 0
	return l, nil
}

func (s *Store) DefaultLibrary(ctx context.Context) (Library, error) {
	var l Library
	var def, ro int
	err := s.db.QueryRowContext(ctx, `
SELECT id, name, root_path, is_default, read_only FROM libraries
ORDER BY is_default DESC, read_only ASC, id ASC LIMIT 1`).
		Scan(&l.ID, &l.Name, &l.RootPath, &def, &ro)
	if errors.Is(err, sql.ErrNoRows) {
		return Library{}, ErrNotFound
	}
	if err != nil {
		return Library{}, err
	}
	l.IsDefault = def != 0
	l.ReadOnly = ro != 0
	return l, nil
}

// RebuildFTSForModel updates the FTS5 index row for a single model.
func (s *Store) RebuildFTSForModel(ctx context.Context, modelID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM models_fts WHERE model_id = ?`, modelID); err != nil {
		return err
	}
	var name, notes string
	var deleted sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT name, notes, deleted_at FROM models WHERE id = ?`, modelID).
		Scan(&name, &notes, &deleted)
	if errors.Is(err, sql.ErrNoRows) || deleted.Valid {
		return nil
	}
	if err != nil {
		return err
	}
	tags, err := s.modelTags(ctx, modelID)
	if err != nil {
		return err
	}
	files, err := s.modelFiles(ctx, modelID)
	if err != nil {
		return err
	}
	fnames := make([]string, 0, len(files))
	for _, f := range files {
		fnames = append(fnames, f.Filename)
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO models_fts (model_id, name, notes, tags, filenames) VALUES (?, ?, ?, ?, ?)`,
		modelID, name, notes, strings.Join(tags, " "), strings.Join(fnames, " "))
	return err
}

// RebuildAllFTS rebuilds the entire FTS5 search index.
func (s *Store) RebuildAllFTS(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM models_fts`); err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM models WHERE deleted_at IS NULL`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	_ = rows.Close()
	for _, id := range ids {
		if err := s.RebuildFTSForModel(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) modelTags(ctx context.Context, modelID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT tag FROM model_tags WHERE model_id = ? ORDER BY lower(tag), tag`, modelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tags := []string{}
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		tags = append(tags, t)
	}
	return tags, rows.Err()
}

func fileSortRank(f ModelFile) (int, int, string) {
	if f.IsPrintable {
		r := 3
		switch f.Ext {
		case ".3mf":
			r = 0
		case ".stl":
			r = 1
		case ".obj":
			r = 2
		}
		return 0, r, strings.ToLower(f.Filename)
	}
	if f.IsImage {
		return 1, 0, strings.ToLower(f.Filename)
	}
	return 2, 0, strings.ToLower(f.Filename)
}

func (s *Store) modelFiles(ctx context.Context, modelID string) ([]ModelFile, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, model_id, rel_path, filename, ext, mime_type, size, sha256, up_axis, is_printable, is_image, created_at
FROM model_files WHERE model_id = ?`, modelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := []ModelFile{}
	for rows.Next() {
		var f ModelFile
		var pr, im int
		if err := rows.Scan(&f.ID, &f.ModelID, &f.RelPath, &f.Filename, &f.Ext, &f.MimeType, &f.Size, &f.SHA256, &f.UpAxis, &pr, &im, &f.CreatedAt); err != nil {
			return nil, err
		}
		f.IsPrintable = pr != 0
		f.IsImage = im != 0
		f.RawURL = fmt.Sprintf("/api/v1/models/%s/files/%s/raw", f.ModelID, f.ID)
		files = append(files, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool {
		a0, a1, a2 := fileSortRank(files[i])
		b0, b1, b2 := fileSortRank(files[j])
		if a0 != b0 {
			return a0 < b0
		}
		if a1 != b1 {
			return a1 < b1
		}
		return a2 < b2
	})
	return files, nil
}

func (s *Store) hydrateModel(ctx context.Context, m *Model) error {
	tags, err := s.modelTags(ctx, m.ID)
	if err != nil {
		return err
	}
	files, err := s.modelFiles(ctx, m.ID)
	if err != nil {
		return err
	}
	m.Tags = tags
	m.Files = files
	m.FileCount = len(files)
	m.SourceExts = []string{}
	seenExt := map[string]bool{}
	var firstImg *ModelFile
	var previewImg *ModelFile
	for i := range files {
		f := &files[i]
		if f.IsPrintable {
			m.PrintableCount++
			if m.FirstPrintable == nil {
				cp := *f
				m.FirstPrintable = &cp
			}
		} else if f.IsImage {
			if firstImg == nil {
				firstImg = f
			}
			if f.ID == m.PreviewFileID {
				previewImg = f
			}
		} else if f.Ext != "" && !seenExt[f.Ext] {
			seenExt[f.Ext] = true
			m.SourceExts = append(m.SourceExts, f.Ext)
		}
	}
	if previewImg == nil {
		previewImg = firstImg
	}
	if previewImg != nil {
		m.PreviewImage = previewImg.RawURL
		if m.PreviewFileID == "" {
			m.PreviewFileID = previewImg.ID
		}
	}
	return nil
}

func (s *Store) GetModel(ctx context.Context, id string) (Model, error) {
	var m Model
	err := s.db.QueryRowContext(ctx, `
SELECT m.id, m.library_id, l.name, m.name, m.rel_path, m.notes, m.source_url, m.license, m.preview_file_id, m.created_at, m.updated_at
FROM models m
JOIN libraries l ON l.id = m.library_id
WHERE m.id = ? AND m.deleted_at IS NULL`, id).
		Scan(&m.ID, &m.LibraryID, &m.LibraryName, &m.Name, &m.RelPath, &m.Notes, &m.SourceURL, &m.License, &m.PreviewFileID, &m.CreatedAt, &m.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Model{}, ErrNotFound
	}
	if err != nil {
		return Model{}, err
	}
	if err := s.hydrateModel(ctx, &m); err != nil {
		return Model{}, err
	}
	return m, nil
}

func (s *Store) GetModelFile(ctx context.Context, modelID, fileID string) (ModelFile, Library, string, error) {
	var f ModelFile
	var l Library
	var modelRel string
	var pr, im, def, ro int
	err := s.db.QueryRowContext(ctx, `
SELECT f.id, f.model_id, f.rel_path, f.filename, f.ext, f.mime_type, f.size, f.sha256, f.up_axis, f.is_printable, f.is_image, f.created_at,
       l.id, l.name, l.root_path, l.is_default, l.read_only, m.rel_path
FROM model_files f
JOIN models m ON m.id = f.model_id
JOIN libraries l ON l.id = m.library_id
WHERE f.model_id = ? AND f.id = ? AND m.deleted_at IS NULL`, modelID, fileID).
		Scan(&f.ID, &f.ModelID, &f.RelPath, &f.Filename, &f.Ext, &f.MimeType, &f.Size, &f.SHA256, &f.UpAxis, &pr, &im, &f.CreatedAt,
			&l.ID, &l.Name, &l.RootPath, &def, &ro, &modelRel)
	if errors.Is(err, sql.ErrNoRows) {
		return ModelFile{}, Library{}, "", ErrNotFound
	}
	if err != nil {
		return ModelFile{}, Library{}, "", err
	}
	f.IsPrintable = pr != 0
	f.IsImage = im != 0
	f.RawURL = fmt.Sprintf("/api/v1/models/%s/files/%s/raw", f.ModelID, f.ID)
	l.IsDefault = def != 0
	l.ReadOnly = ro != 0
	return f, l, modelRel, nil
}

// searchTokenCond builds a SQL condition that matches one whitespace-separated search word.
//
// The word goes to FTS5 as a quoted prefix phrase, so the index tokenizer splits it exactly as it
// split the stored text ("v0.4" becomes the adjacent tokens "v0" and "4"). Words with punctuation
// or non-ASCII characters are also matched as plain substrings, because they can start in the
// middle of a token ("0.4" inside "v0.4", or part of an unspaced Chinese name).
func searchTokenCond(tok string) (string, []any) {
	hasWord, needSubstr := false, false
	for _, r := range tok {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			hasWord = true
		}
		if r > unicode.MaxASCII || !(unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' || r == '-') {
			needSubstr = true
		}
	}
	var selects []string
	var args []any
	if hasWord {
		selects = append(selects, `SELECT model_id FROM models_fts WHERE models_fts MATCH ?`)
		args = append(args, `"`+strings.ReplaceAll(tok, `"`, `""`)+`"*`)
	}
	if needSubstr || !hasWord {
		like := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(tok) + "%"
		selects = append(selects, `SELECT model_id FROM models_fts
WHERE name LIKE ? ESCAPE '\' OR notes LIKE ? ESCAPE '\' OR tags LIKE ? ESCAPE '\' OR filenames LIKE ? ESCAPE '\'`)
		args = append(args, like, like, like, like)
	}
	return "m.id IN (" + strings.Join(selects, " UNION ") + ")", args
}

// searchTokens splits a search string into words and drops control characters.
func searchTokens(q string) []string {
	return strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, q))
}

type ListFilter struct {
	Query     string
	Tag       string
	LibraryID string
	Page      int
	Limit     int
}

type ListResult struct {
	Items   []Model `json:"items"`
	Total   int     `json:"total"`
	Page    int     `json:"page"`
	Limit   int     `json:"limit"`
	HasMore bool    `json:"has_more"`
}

func (s *Store) ListModels(ctx context.Context, flt ListFilter) (ListResult, error) {
	if flt.Page < 1 {
		flt.Page = 1
	}
	if flt.Limit < 1 {
		flt.Limit = 50
	}
	if flt.Limit > 200 {
		flt.Limit = 200
	}

	where := []string{"m.deleted_at IS NULL"}
	args := []any{}
	joins := []string{"JOIN libraries l ON l.id = m.library_id"}

	if flt.LibraryID != "" {
		where = append(where, "m.library_id = ?")
		args = append(args, flt.LibraryID)
	}
	if flt.Tag != "" {
		joins = append(joins, "JOIN model_tags mt ON mt.model_id = m.id")
		where = append(where, "lower(mt.tag) = lower(?)")
		args = append(args, strings.TrimSpace(flt.Tag))
	}
	for _, tok := range searchTokens(flt.Query) {
		cond, condArgs := searchTokenCond(tok)
		where = append(where, cond)
		args = append(args, condArgs...)
	}

	joinSQL := strings.Join(joins, " ")
	whereSQL := strings.Join(where, " AND ")

	var total int
	countSQL := fmt.Sprintf("SELECT COUNT(DISTINCT m.id) FROM models m %s WHERE %s", joinSQL, whereSQL)
	if err := s.db.QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
		return ListResult{}, err
	}

	offset := (flt.Page - 1) * flt.Limit
	querySQL := fmt.Sprintf(`
SELECT DISTINCT m.id, m.library_id, l.name, m.name, m.rel_path, m.notes, m.source_url, m.license, m.preview_file_id, m.created_at, m.updated_at
FROM models m %s
WHERE %s
ORDER BY m.created_at DESC, m.id DESC
LIMIT ? OFFSET ?`, joinSQL, whereSQL)

	qArgs := append(append([]any{}, args...), flt.Limit, offset)
	rows, err := s.db.QueryContext(ctx, querySQL, qArgs...)
	if err != nil {
		return ListResult{}, err
	}
	var models []Model
	for rows.Next() {
		var m Model
		if err := rows.Scan(&m.ID, &m.LibraryID, &m.LibraryName, &m.Name, &m.RelPath, &m.Notes, &m.SourceURL, &m.License, &m.PreviewFileID, &m.CreatedAt, &m.UpdatedAt); err != nil {
			_ = rows.Close()
			return ListResult{}, err
		}
		models = append(models, m)
	}
	if err := rows.Close(); err != nil {
		return ListResult{}, err
	}
	if models == nil {
		models = []Model{}
	}
	for i := range models {
		if err := s.hydrateModel(ctx, &models[i]); err != nil {
			return ListResult{}, err
		}
	}
	return ListResult{
		Items:   models,
		Total:   total,
		Page:    flt.Page,
		Limit:   flt.Limit,
		HasMore: offset+len(models) < total,
	}, nil
}

type UpsertModelInput struct {
	ID            string
	LibraryID     string
	Name          string
	RelPath       string
	Notes         string
	SourceURL     string
	License       string
	PreviewFileID string
	CreatedAt     string
	UpdatedAt     string
	Tags          []string
}

func cleanTags(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, raw := range in {
		t := strings.TrimSpace(raw)
		if t == "" || strings.HasPrefix(t, "!") {
			continue
		}
		k := strings.ToLower(t)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, t)
	}
	return out
}

func (s *Store) UpsertModel(ctx context.Context, in UpsertModelInput) (string, error) {
	if in.ID == "" {
		in.ID = newID()
	}
	now := nowISO()
	if in.CreatedAt == "" {
		in.CreatedAt = now
	}
	if in.UpdatedAt == "" {
		in.UpdatedAt = now
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO models (id, library_id, name, rel_path, notes, source_url, license, preview_file_id, created_at, updated_at, deleted_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)
ON CONFLICT(id) DO UPDATE SET
	library_id = excluded.library_id,
	name = excluded.name,
	rel_path = excluded.rel_path,
	notes = excluded.notes,
	source_url = excluded.source_url,
	license = excluded.license,
	preview_file_id = CASE WHEN excluded.preview_file_id != '' THEN excluded.preview_file_id ELSE models.preview_file_id END,
	updated_at = excluded.updated_at,
	deleted_at = NULL,
	missing = 0`,
		in.ID, in.LibraryID, in.Name, in.RelPath, in.Notes, in.SourceURL, in.License, in.PreviewFileID, in.CreatedAt, in.UpdatedAt)
	if err != nil {
		return "", err
	}
	if in.Tags != nil {
		if err := s.SetModelTags(ctx, in.ID, in.Tags); err != nil {
			return "", err
		}
	}
	if err := s.RebuildFTSForModel(ctx, in.ID); err != nil {
		return "", err
	}
	return in.ID, nil
}

func (s *Store) SetModelTags(ctx context.Context, modelID string, tags []string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM model_tags WHERE model_id = ?`, modelID); err != nil {
		return err
	}
	for _, t := range cleanTags(tags) {
		if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO model_tags (model_id, tag) VALUES (?, ?)`, modelID, t); err != nil {
			return err
		}
	}
	return nil
}

// validSourceURL allows an empty value or an absolute http(s) URL, so links cannot carry script.
func validSourceURL(raw string) bool {
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

type UpdateModelInput struct {
	Name          *string
	Notes         *string
	SourceURL     *string
	License       *string
	PreviewFileID *string
	Tags          *[]string
}

func (s *Store) UpdateModel(ctx context.Context, id string, in UpdateModelInput) (Model, error) {
	cur, err := s.GetModel(ctx, id)
	if err != nil {
		return Model{}, err
	}
	name := cur.Name
	if in.Name != nil {
		clean := strings.TrimSpace(*in.Name)
		if clean == "" {
			return Model{}, errors.New("name cannot be empty")
		}
		name = clean
	}
	notes := cur.Notes
	if in.Notes != nil {
		notes = strings.TrimSpace(*in.Notes)
	}
	srcURL := cur.SourceURL
	if in.SourceURL != nil {
		srcURL = strings.TrimSpace(*in.SourceURL)
		if !validSourceURL(srcURL) {
			return Model{}, errors.New("source_url must start with http:// or https://")
		}
	}
	lic := cur.License
	if in.License != nil {
		lic = strings.TrimSpace(*in.License)
	}
	prev := cur.PreviewFileID
	if in.PreviewFileID != nil {
		prev = strings.TrimSpace(*in.PreviewFileID)
	}
	_, err = s.db.ExecContext(ctx, `
UPDATE models SET name=?, notes=?, source_url=?, license=?, preview_file_id=?, updated_at=? WHERE id=?`,
		name, notes, srcURL, lic, prev, nowISO(), id)
	if err != nil {
		return Model{}, err
	}
	if in.Tags != nil {
		if err := s.SetModelTags(ctx, id, *in.Tags); err != nil {
			return Model{}, err
		}
	}
	if err := s.RebuildFTSForModel(ctx, id); err != nil {
		return Model{}, err
	}
	return s.GetModel(ctx, id)
}

func (s *Store) UpsertModelFile(ctx context.Context, f ModelFile) (string, error) {
	if f.ID == "" {
		// Reuse existing file ID for (model_id, rel_path) if already indexed.
		var existing string
		if err := s.db.QueryRowContext(ctx, `SELECT id FROM model_files WHERE model_id = ? AND rel_path = ?`, f.ModelID, f.RelPath).Scan(&existing); err == nil && existing != "" {
			f.ID = existing
		} else {
			f.ID = newID()
		}
	}
	if f.CreatedAt == "" {
		f.CreatedAt = nowISO()
	}
	if f.UpAxis == "" {
		f.UpAxis = "+z"
	}
	pr := 0
	if f.IsPrintable {
		pr = 1
	}
	im := 0
	if f.IsImage {
		im = 1
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO model_files (id, model_id, rel_path, filename, ext, mime_type, size, sha256, up_axis, is_printable, is_image, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(model_id, rel_path) DO UPDATE SET
	filename = excluded.filename,
	ext = excluded.ext,
	mime_type = excluded.mime_type,
	size = excluded.size,
	sha256 = CASE WHEN excluded.sha256 != '' THEN excluded.sha256 ELSE model_files.sha256 END,
	up_axis = excluded.up_axis,
	is_printable = excluded.is_printable,
	is_image = excluded.is_image`,
		f.ID, f.ModelID, f.RelPath, f.Filename, f.Ext, f.MimeType, f.Size, f.SHA256, f.UpAxis, pr, im, f.CreatedAt)
	if err != nil {
		return "", err
	}
	var actualID string
	_ = s.db.QueryRowContext(ctx, `SELECT id FROM model_files WHERE model_id = ? AND rel_path = ?`, f.ModelID, f.RelPath).Scan(&actualID)
	if actualID == "" {
		actualID = f.ID
	}
	return actualID, nil
}

func (s *Store) DeleteModelFileByRelPath(ctx context.Context, modelID, relPath string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM model_files WHERE model_id = ? AND rel_path = ?`, modelID, relPath)
	return err
}

func (s *Store) DeleteModel(ctx context.Context, id string, hard bool) error {
	if hard {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM models_fts WHERE model_id = ?`, id); err != nil {
			return err
		}
		res, err := s.db.ExecContext(ctx, `DELETE FROM models WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	}
	res, err := s.db.ExecContext(ctx, `UPDATE models SET deleted_at = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL`, nowISO(), nowISO(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	_, _ = s.db.ExecContext(ctx, `DELETE FROM models_fts WHERE model_id = ?`, id)
	return nil
}

func (s *Store) FindModelByPath(ctx context.Context, libraryID, relPath string) (string, bool, error) {
	var id string
	var del sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT id, deleted_at FROM models WHERE library_id = ? AND rel_path = ?`, libraryID, relPath).
		Scan(&id, &del)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return id, del.Valid, nil
}

func (s *Store) ListTags(ctx context.Context) ([]TagCount, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT mt.tag, COUNT(*) AS cnt
FROM model_tags mt
JOIN models m ON m.id = mt.model_id
WHERE m.deleted_at IS NULL
GROUP BY lower(mt.tag)
ORDER BY cnt DESC, lower(mt.tag) ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TagCount{}
	for rows.Next() {
		var tc TagCount
		if err := rows.Scan(&tc.Tag, &tc.Count); err != nil {
			return nil, err
		}
		out = append(out, tc)
	}
	return out, rows.Err()
}

func (s *Store) Stats(ctx context.Context) (Stats, error) {
	var st Stats
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM libraries`).Scan(&st.Libraries)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM models WHERE deleted_at IS NULL`).Scan(&st.Models)
	_ = s.db.QueryRowContext(ctx, `
SELECT COUNT(*), COALESCE(SUM(f.size), 0)
FROM model_files f
JOIN models m ON m.id = f.model_id
WHERE m.deleted_at IS NULL`).Scan(&st.Files, &st.TotalBytes)
	return st, nil
}
