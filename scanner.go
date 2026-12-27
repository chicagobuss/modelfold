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

const missingDeletePrefix = "missing:"

// ScanReport summarizes a library scan run.
type ScanReport struct {
	LibrariesScanned int `json:"libraries_scanned"`
	ModelsAdded      int `json:"models_added"`
	ModelsUpdated    int `json:"models_updated"`
	ModelsRemoved    int `json:"models_removed"`
	ModelsRestored   int `json:"models_restored"`
	FilesAdded       int `json:"files_added"`
	FilesRemoved     int `json:"files_removed"`
	RootFilesSkipped int `json:"root_files_skipped"`
}

// Scanner walks configured library folders in-place to pick up newly added or synced files.
type Scanner struct {
	store   *Store
	storage Storage
	mu      sync.Mutex
}

func NewScanner(store *Store, storage Storage) *Scanner {
	return &Scanner{store: store, storage: storage}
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
		rep.ModelsAdded += r.ModelsAdded
		rep.ModelsUpdated += r.ModelsUpdated
		rep.ModelsRemoved += r.ModelsRemoved
		rep.ModelsRestored += r.ModelsRestored
		rep.FilesAdded += r.FilesAdded
		rep.FilesRemoved += r.FilesRemoved
		rep.RootFilesSkipped += r.RootFilesSkipped
	}
	return rep, nil
}

func (sc *Scanner) scanLibraryLocked(ctx context.Context, lib Library) (ScanReport, error) {
	var rep ScanReport
	st, err := os.Stat(lib.RootPath)
	if err != nil || !st.IsDir() {
		return rep, nil
	}

	// Report any catalogable files placed directly in the library root (models must live in subfolders).
	rootEmpty := true
	if rootEnts, rerr := os.ReadDir(lib.RootPath); rerr == nil {
		rootEmpty = len(rootEnts) == 0
		var rootFiles []string
		for _, e := range rootEnts {
			if !e.IsDir() && isCatalogableFile(e.Name()) {
				rootFiles = append(rootFiles, e.Name())
			}
		}
		if len(rootFiles) > 0 {
			rep.RootFilesSkipped = len(rootFiles)
			preview := rootFiles
			if len(preview) > 5 {
				preview = preview[:5]
			}
			log.Printf("scanner: library %q has %d file(s) directly in root (move into a subfolder to catalog): %s",
				lib.ID, len(rootFiles), strings.Join(preview, ", "))
		}
	}

	// Load all known models (distinguishing user soft-deletes from missing-on-disk folders).
	rows, err := sc.store.db.QueryContext(ctx, `SELECT id, rel_path, deleted_at FROM models WHERE library_id = ?`, lib.ID)
	if err != nil {
		return rep, err
	}
	type knownModel struct {
		id        string
		relPath   string
		deleted   bool
		missing   bool
	}
	knownByRel := map[string]knownModel{}
	var activeModels []knownModel
	var missingModels []knownModel
	for rows.Next() {
		var km knownModel
		var del *string
		if err := rows.Scan(&km.id, &km.relPath, &del); err != nil {
			_ = rows.Close()
			return rep, err
		}
		km.relPath = filepath.ToSlash(filepath.Clean(km.relPath))
		if del != nil {
			km.deleted = true
			km.missing = strings.HasPrefix(*del, missingDeletePrefix)
		}
		knownByRel[km.relPath] = km
		if !km.deleted {
			activeModels = append(activeModels, km)
		} else if km.missing {
			missingModels = append(missingModels, km)
		}
	}
	_ = rows.Close()

	// 1a. Restore models previously hidden because their folder was missing if the folder returned.
	for _, km := range missingModels {
		dirAbs, rerr := sc.storage.ResolvePath(lib.RootPath, km.relPath)
		if rerr != nil {
			continue
		}
		if dst, serr := os.Stat(dirAbs); serr == nil && dst.IsDir() {
			if _, uerr := sc.store.db.ExecContext(ctx, `UPDATE models SET deleted_at = NULL, updated_at = ? WHERE id = ?`, nowISO(), km.id); uerr == nil {
				added, removed, _, _ := sc.syncModelDir(ctx, lib, km.id, km.relPath)
				_ = sc.store.RebuildFTSForModel(ctx, km.id)
				rep.ModelsRestored++
				rep.FilesAdded += added
				rep.FilesRemoved += removed
			}
		}
	}

	// 1b. Refresh files inside every active model directory; hide models whose folder disappeared.
	for _, km := range activeModels {
		dirAbs, rerr := sc.storage.ResolvePath(lib.RootPath, km.relPath)
		if rerr == nil {
			if _, serr := os.Stat(dirAbs); os.IsNotExist(serr) {
				// An empty root usually means the share is not mounted, so keep the catalog.
				if rootEmpty {
					continue
				}
				if _, derr := sc.store.db.ExecContext(ctx, `UPDATE models SET deleted_at = ?, updated_at = ? WHERE id = ?`, missingDeletePrefix+nowISO(), nowISO(), km.id); derr == nil {
					_, _ = sc.store.db.ExecContext(ctx, `DELETE FROM models_fts WHERE model_id = ?`, km.id)
					rep.ModelsRemoved++
				}
				continue
			}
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
			_, uerr := sc.store.UpsertModelFile(ctx, ModelFile{
				ID:          cur.ID,
				ModelID:     modelID,
				RelPath:     relSlash,
				Filename:    d.Name(),
				Ext:         ext,
				MimeType:    mt,
				Size:        info.Size(),
				SHA256:      "",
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
