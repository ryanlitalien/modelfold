package main

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

var (
	printableExts = map[string]bool{
		".stl": true,
		".3mf": true,
		".obj": true,
	}
	imageExts = map[string]bool{
		".png":  true,
		".jpg":  true,
		".jpeg": true,
		".webp": true,
		".gif":  true,
	}
	sourceExts = map[string]bool{
		".scad":  true,
		".step":  true,
		".stp":   true,
		".iges":  true,
		".igs":   true,
		".dae":   true,
		".f3d":   true,
		".fcstd": true,
		".blend": true,
		".svg":   true,
		".dxf":   true,
		".py":    true,
		".md":    true,
		".txt":   true,
		".pdf":   true,
		".json":  true,
	}
	ignoredNames = map[string]bool{
		"datapackage.json": true,
		".ds_store":        true,
		"thumbs.db":        true,
	}
	ignoredDirs = map[string]bool{
		"out":       true,
		"__macosx":  true,
		".git":      true,
		".svn":      true,
		"@eadir":    true,
		"gcode":     true,
		"gcodes":    true,
	}
	slugCleanRe = regexp.MustCompile(`[^a-z0-9]+`)
	tvURLRe     = regexp.MustCompile(`https?://(?:www\.)?thingiverse\.com/thing:\d+`)
)

// Storage abstracts model file persistence (default: LocalStorage in-place on ZFS).
type Storage interface {
	ResolvePath(rootPath, relPath string) (string, error)
	WriteFile(rootPath, relDir, filename string, r io.Reader, maxBytes int64) (WrittenFile, error)
	ExtractZip(rootPath, relDir, zipPath string, maxTotalBytes int64) ([]WrittenFile, error)
	RemoveDir(rootPath, relDir string) error
}

// WrittenFile describes one saved file relative to its model folder.
type WrittenFile struct {
	RelPath string // relative to model folder (e.g. "part.stl" or "files/part.stl")
	AbsPath string
	Size    int64
	SHA256  string
}

// LocalStorage stores files directly in library directories on local/ZFS storage.
type LocalStorage struct{}

func NewLocalStorage() *LocalStorage { return &LocalStorage{} }

// ResolvePath safely joins rootPath and relPath, blocking traversal outside rootPath.
func (s *LocalStorage) ResolvePath(rootPath, relPath string) (string, error) {
	if rootPath == "" {
		return "", errors.New("empty library root")
	}
	absRoot, err := filepath.Abs(rootPath)
	if err != nil {
		return "", err
	}
	if realRoot, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = realRoot
	}
	cleanRel := filepath.Clean("/" + filepath.FromSlash(relPath))
	cleanRel = strings.TrimPrefix(cleanRel, string(filepath.Separator))
	target := filepath.Join(absRoot, cleanRel)

	// If target exists, verify symlink resolution also stays inside absRoot.
	if realTarget, err := filepath.EvalSymlinks(target); err == nil {
		target = realTarget
	}
	rel, err := filepath.Rel(absRoot, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes library root")
	}
	return target, nil
}

// sanitizeFilename strips directory traversal and unsafe control characters while keeping normal names.
func sanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	base := path.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == "/" {
		return "file.bin"
	}
	var b strings.Builder
	for _, r := range base {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' {
			b.WriteByte('_')
		} else {
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" || out == "." || out == ".." {
		return "file.bin"
	}
	return out
}

func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = slugCleanRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 48 {
		s = strings.TrimRight(s[:48], "-")
	}
	if s == "" {
		return "model"
	}
	return s
}

func isIgnoredFile(filename string) bool {
	base := strings.ToLower(filepath.Base(filename))
	if base == "" || strings.HasPrefix(base, ".") || strings.HasPrefix(base, "._") {
		return true
	}
	if ignoredNames[base] {
		return true
	}
	// Ignore raw G-code files in catalog views (printer gcodes live under printer/gcode-archive).
	ext := strings.ToLower(filepath.Ext(base))
	return ext == ".gcode" || ext == ".gco" || ext == ".bgcode"
}

func isIgnoredDir(dirName string) bool {
	low := strings.ToLower(dirName)
	if low == "" || strings.HasPrefix(low, ".") {
		return true
	}
	return ignoredDirs[low]
}

func classifyFile(filename string) (ext, mimeType string, isPrintable, isImage bool) {
	ext = strings.ToLower(filepath.Ext(filename))
	isPrintable = printableExts[ext]
	isImage = imageExts[ext]
	switch ext {
	case ".stl":
		mimeType = "model/stl"
	case ".3mf":
		mimeType = "model/3mf"
	case ".obj":
		mimeType = "model/obj"
	case ".step", ".stp":
		mimeType = "model/step"
	case ".scad":
		mimeType = "application/x-openscad"
	case ".png":
		mimeType = "image/png"
	case ".jpg", ".jpeg":
		mimeType = "image/jpeg"
	case ".webp":
		mimeType = "image/webp"
	case ".gif":
		mimeType = "image/gif"
	case ".md":
		mimeType = "text/markdown"
	case ".txt":
		mimeType = "text/plain"
	case ".pdf":
		mimeType = "application/pdf"
	case ".json":
		mimeType = "application/json"
	default:
		if mt := mime.TypeByExtension(ext); mt != "" {
			mimeType = mt
		} else {
			mimeType = "application/octet-stream"
		}
	}
	return
}

func isCatalogableFile(filename string) bool {
	if isIgnoredFile(filename) {
		return false
	}
	ext := strings.ToLower(filepath.Ext(filename))
	return printableExts[ext] || imageExts[ext] || sourceExts[ext]
}

// availablePath returns p, or p with a "-2", "-3"... suffix if something already exists there.
func availablePath(p string) (string, error) {
	ext := filepath.Ext(p)
	stem := strings.TrimSuffix(p, ext)
	cand := p
	for i := 2; i <= 1000; i++ {
		if _, err := os.Lstat(cand); os.IsNotExist(err) {
			return cand, nil
		} else if err != nil {
			return "", err
		}
		cand = fmt.Sprintf("%s-%d%s", stem, i, ext)
	}
	return "", fmt.Errorf("too many files named %q", filepath.Base(p))
}

// WriteFile streams r into rootPath/relDir/filename safely via a temp file + rename.
func (s *LocalStorage) WriteFile(rootPath, relDir, filename string, r io.Reader, maxBytes int64) (WrittenFile, error) {
	dirAbs, err := s.ResolvePath(rootPath, relDir)
	if err != nil {
		return WrittenFile{}, err
	}
	if err := os.MkdirAll(dirAbs, 0o755); err != nil {
		return WrittenFile{}, err
	}
	cleanName := sanitizeFilename(filename)
	destAbs := filepath.Join(dirAbs, cleanName)
	// Avoid clobbering an existing file by disambiguating if needed.
	destAbs, err = availablePath(destAbs)
	if err != nil {
		return WrittenFile{}, err
	}
	cleanName = filepath.Base(destAbs)

	tmp, err := os.CreateTemp(dirAbs, ".modelfold-tmp-*")
	if err != nil {
		return WrittenFile{}, err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()

	h := sha256.New()
	limited := io.LimitReader(r, maxBytes+1)
	n, err := io.Copy(io.MultiWriter(tmp, h), limited)
	if err != nil {
		return WrittenFile{}, err
	}
	if n > maxBytes {
		return WrittenFile{}, fmt.Errorf("file exceeds max size of %d bytes", maxBytes)
	}
	if err := tmp.Chmod(0o644); err != nil {
		return WrittenFile{}, err
	}
	if err := tmp.Close(); err != nil {
		return WrittenFile{}, err
	}
	if err := os.Rename(tmpName, destAbs); err != nil {
		return WrittenFile{}, err
	}
	cleanup = false

	return WrittenFile{
		RelPath: cleanName,
		AbsPath: destAbs,
		Size:    n,
		SHA256:  hex.EncodeToString(h.Sum(nil)),
	}, nil
}

// ExtractZip safely unpacks a .zip archive into rootPath/relDir with zip-slip and size guards.
// Existing files are never overwritten, and on error every file it created is removed again.
func (s *LocalStorage) ExtractZip(rootPath, relDir, zipPath string, maxTotalBytes int64) (written []WrittenFile, err error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, err
	}
	defer zr.Close()

	dirAbs, err := s.ResolvePath(rootPath, relDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dirAbs, 0o755); err != nil {
		return nil, err
	}

	// Collect valid relative paths first to detect if all files share a single top-level wrapper folder.
	type entry struct {
		zf    *zip.File
		parts []string
	}
	var entries []entry
	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() {
			continue
		}
		clean := path.Clean("/" + strings.ReplaceAll(zf.Name, "\\", "/"))
		clean = strings.TrimPrefix(clean, "/")
		if clean == "" || clean == "." {
			continue
		}
		parts := strings.Split(clean, "/")
		skip := false
		for i, seg := range parts {
			if seg == "" || seg == "." || seg == ".." {
				skip = true
				break
			}
			if i < len(parts)-1 && isIgnoredDir(seg) {
				skip = true
				break
			}
		}
		if skip || isIgnoredFile(parts[len(parts)-1]) {
			continue
		}
		entries = append(entries, entry{zf: zf, parts: parts})
	}

	// Strip common single top-level directory wrapper if every file shares it (very common in Thingiverse/Printables zips).
	if len(entries) > 0 && len(entries[0].parts) > 1 {
		common := entries[0].parts[0]
		allShare := true
		for _, e := range entries[1:] {
			if len(e.parts) <= 1 || e.parts[0] != common {
				allShare = false
				break
			}
		}
		if allShare {
			for i := range entries {
				entries[i].parts = entries[i].parts[1:]
			}
		}
	}

	var created []string
	defer func() {
		if err != nil {
			for _, p := range created {
				_ = os.Remove(p)
			}
			written = nil
		}
	}()
	var totalBytes int64
	const maxFiles = 250
	for _, e := range entries {
		if len(written) >= maxFiles {
			return nil, fmt.Errorf("archive exceeds max file count (%d)", maxFiles)
		}
		// Sanitize every path component.
		safeParts := make([]string, len(e.parts))
		for i, p := range e.parts {
			safeParts[i] = sanitizeFilename(p)
		}
		rel := path.Join(safeParts...)
		destAbs, err := s.ResolvePath(dirAbs, rel)
		if err != nil {
			return nil, fmt.Errorf("zip path rejected: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(destAbs), 0o755); err != nil {
			return nil, err
		}

		if destAbs, err = availablePath(destAbs); err != nil {
			return nil, err
		}
		rel = path.Join(path.Dir(rel), filepath.Base(destAbs))

		rc, err := e.zf.Open()
		if err != nil {
			return nil, err
		}
		outF, err := os.OpenFile(destAbs, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644)
		if err != nil {
			_ = rc.Close()
			return nil, err
		}
		created = append(created, destAbs)
		h := sha256.New()
		rem := maxTotalBytes - totalBytes
		if rem < 0 {
			rem = 0
		}
		n, copyErr := io.Copy(io.MultiWriter(outF, h), io.LimitReader(rc, rem+1))
		_ = rc.Close()
		closeErr := outF.Close()
		if copyErr != nil {
			return nil, copyErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		totalBytes += n
		if totalBytes > maxTotalBytes {
			return nil, fmt.Errorf("extracted archive exceeds size limit (%d bytes)", maxTotalBytes)
		}
		written = append(written, WrittenFile{
			RelPath: filepath.ToSlash(rel),
			AbsPath: destAbs,
			Size:    n,
			SHA256:  hex.EncodeToString(h.Sum(nil)),
		})
	}
	return written, nil
}

// RemoveDir removes a model folder strictly inside rootPath (never removes rootPath itself).
func (s *LocalStorage) RemoveDir(rootPath, relDir string) error {
	if strings.TrimSpace(relDir) == "" || relDir == "." || relDir == "/" {
		return errors.New("refusing to remove library root")
	}
	target, err := s.ResolvePath(rootPath, relDir)
	if err != nil {
		return err
	}
	absRoot, _ := filepath.Abs(rootPath)
	if realRoot, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = realRoot
	}
	if target == absRoot {
		return errors.New("refusing to remove library root")
	}
	return os.RemoveAll(target)
}

// parseReadmeMetadata extracts a Thingiverse URL and clean notes summary from a README.txt/md file.
func parseReadmeMetadata(filePath string) (sourceURL, notes string) {
	data, err := os.ReadFile(filePath)
	if err != nil || len(data) == 0 {
		return "", ""
	}
	if len(data) > 64*1024 {
		data = data[:64*1024]
	}
	text := strings.TrimSpace(string(data))
	if m := tvURLRe.FindString(text); m != "" {
		sourceURL = m
	}
	// Trim long READMEs to a tidy summary block.
	if len(text) > 4000 {
		cut := 4000
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut-- // do not split a multi-byte character
		}
		text = text[:cut] + "…"
	}
	return sourceURL, text
}

func sha256File(filePath string) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
