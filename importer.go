package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ImportReport describes what import-manyfold migrated.
type ImportReport struct {
	Libraries int
	Models    int
	Files     int
	Skipped   int
}

func runImportManyfold(args []string) {
	fs := flag.NewFlagSet("import-manyfold", flag.ExitOnError)
	manyfoldDB := fs.String("manyfold-db", "./manyfold.sqlite3", "path to Manyfold SQLite database (opened read-only)")
	dbPath := fs.String("db", envStr("DB_PATH", "./modelfold.db"), "destination modelfold SQLite database")
	designsPath := fs.String("designs", "/data/models/designs", "host path for Manyfold's /libraries/designs")
	importsPath := fs.String("imports", "/data/models/imports", "host path for Manyfold's /libraries/model-imports")
	if err := fs.Parse(args); err != nil {
		log.Fatalf("import-manyfold: %v", err)
	}

	store, err := openStore(*dbPath)
	if err != nil {
		log.Fatalf("open destination db: %v", err)
	}
	defer store.Close()

	pathMap := map[string]LibrarySpec{
		"/libraries/designs": {
			ID:        "designs",
			Name:      "My designs",
			RootPath:  filepath.Clean(*designsPath),
			IsDefault: false,
			ReadOnly:  true,
		},
		"/libraries/model-imports": {
			ID:        "imports",
			Name:      "Imports",
			RootPath:  filepath.Clean(*importsPath),
			IsDefault: true,
			ReadOnly:  false,
		},
	}

	rep, err := ImportFromManyfold(context.Background(), store, NewLocalStorage(), *manyfoldDB, pathMap)
	if err != nil {
		log.Fatalf("import-manyfold failed: %v", err)
	}
	fmt.Printf("import-manyfold complete: libraries=%d models=%d files=%d skipped_files=%d\n",
		rep.Libraries, rep.Models, rep.Files, rep.Skipped)
}

func parseManyfoldTime(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nowISO()
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
	}
	for _, l := range layouts {
		if t, err := time.Parse(l, raw); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return nowISO()
}

// ImportFromManyfold reads Manyfold's SQLite DB strictly read-only and populates modelfold's Store,
// preserving every model/file public_id, tags, notes, preview selection, and in-place ZFS paths.
func ImportFromManyfold(ctx context.Context, dst *Store, storage Storage, manyfoldDBPath string, pathMap map[string]LibrarySpec) (ImportReport, error) {
	var rep ImportReport
	dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(5000)", manyfoldDBPath)
	src, err := sql.Open("sqlite", dsn)
	if err != nil {
		return rep, fmt.Errorf("open manyfold db read-only: %w", err)
	}
	defer src.Close()

	// 1. Read Manyfold libraries and map them to host paths.
	libRows, err := src.QueryContext(ctx, `SELECT id, name, path FROM libraries ORDER BY id`)
	if err != nil {
		return rep, fmt.Errorf("query manyfold libraries: %w", err)
	}
	libIDMap := map[int64]LibrarySpec{}
	var specs []LibrarySpec
	for libRows.Next() {
		var lid int64
		var name, mpath string
		if err := libRows.Scan(&lid, &name, &mpath); err != nil {
			_ = libRows.Close()
			return rep, err
		}
		mpath = filepath.ToSlash(strings.TrimRight(strings.TrimSpace(mpath), "/"))
		spec, ok := pathMap[mpath]
		if !ok {
			spec = LibrarySpec{
				ID:       slugify(name),
				Name:     name,
				RootPath: mpath,
			}
		} else if name != "" && spec.Name == "" {
			spec.Name = name
		}
		libIDMap[lid] = spec
		specs = append(specs, spec)
	}
	_ = libRows.Close()

	if err := dst.SyncLibraries(ctx, specs); err != nil {
		return rep, fmt.Errorf("sync libraries: %w", err)
	}
	rep.Libraries = len(specs)

	// 2. Load tags keyed by integer models.id.
	tagsByModel := map[int64][]string{}
	tagRows, err := src.QueryContext(ctx, `
SELECT tg.taggable_id, t.name
FROM taggings tg
JOIN tags t ON t.id = tg.tag_id
WHERE tg.taggable_type = 'Model'
ORDER BY tg.id`)
	if err == nil {
		for tagRows.Next() {
			var mid int64
			var tag string
			if err := tagRows.Scan(&mid, &tag); err == nil {
				tagsByModel[mid] = append(tagsByModel[mid], tag)
			}
		}
		_ = tagRows.Close()
	}

	// 3. Load first external link per model (if any).
	linkByModel := map[int64]string{}
	linkRows, err := src.QueryContext(ctx, `
SELECT linkable_id, url FROM links WHERE linkable_type = 'Model' ORDER BY id`)
	if err == nil {
		for linkRows.Next() {
			var mid int64
			var u string
			if err := linkRows.Scan(&mid, &u); err == nil && u != "" {
				if _, exists := linkByModel[mid]; !exists {
					linkByModel[mid] = u
				}
			}
		}
		_ = linkRows.Close()
	}

	// 4. Load model_files grouped by integer model_id, plus int_id -> public_id map for preview_file_id.
	type mfFile struct {
		intID    int64
		publicID string
		filename string
		size     int64
		yUp      bool
		created  string
	}
	filesByModel := map[int64][]mfFile{}
	filePublicByInt := map[int64]string{}
	fRows, err := src.QueryContext(ctx, `
SELECT id, COALESCE(public_id, ''), model_id, filename, COALESCE(size, 0), COALESCE(y_up, 0), COALESCE(created_at, '')
FROM model_files ORDER BY id`)
	if err != nil {
		return rep, fmt.Errorf("query manyfold model_files: %w", err)
	}
	for fRows.Next() {
		var f mfFile
		var mid int64
		var yup int
		if err := fRows.Scan(&f.intID, &f.publicID, &mid, &f.filename, &f.size, &yup, &f.created); err != nil {
			_ = fRows.Close()
			return rep, err
		}
		f.yUp = yup != 0
		if f.publicID == "" {
			f.publicID = newID()
		}
		filesByModel[mid] = append(filesByModel[mid], f)
		filePublicByInt[f.intID] = f.publicID
	}
	_ = fRows.Close()

	// 5. Read models and upsert into modelfold.
	mRows, err := src.QueryContext(ctx, `
SELECT id, COALESCE(public_id, ''), library_id, name, path,
       COALESCE(preview_file_id, 0), COALESCE(notes, ''), COALESCE(caption, ''),
       COALESCE(license, ''), COALESCE(created_at, ''), COALESCE(updated_at, '')
FROM models ORDER BY id`)
	if err != nil {
		return rep, fmt.Errorf("query manyfold models: %w", err)
	}
	type mfModel struct {
		intID         int64
		publicID      string
		libraryID     int64
		name          string
		relPath       string
		previewIntID  int64
		notes         string
		caption       string
		license       string
		createdAt     string
		updatedAt     string
	}
	var models []mfModel
	for mRows.Next() {
		var m mfModel
		if err := mRows.Scan(&m.intID, &m.publicID, &m.libraryID, &m.name, &m.relPath,
			&m.previewIntID, &m.notes, &m.caption, &m.license, &m.createdAt, &m.updatedAt); err != nil {
			_ = mRows.Close()
			return rep, err
		}
		models = append(models, m)
	}
	_ = mRows.Close()

	for _, m := range models {
		lib, ok := libIDMap[m.libraryID]
		if !ok {
			continue
		}
		pubID := strings.TrimSpace(m.publicID)
		if pubID == "" {
			pubID = newID()
		}
		relPath := filepath.ToSlash(strings.TrimLeft(strings.TrimSpace(m.relPath), "/"))
		notes := strings.TrimSpace(m.notes)
		if notes == "" {
			notes = strings.TrimSpace(m.caption)
		}
		srcURL, _ := validateSourceURL(linkByModel[m.intID])
		previewPub := ""
		if m.previewIntID > 0 {
			previewPub = filePublicByInt[m.previewIntID]
		}

		// Extract Thingiverse URL / notes from README.txt if present on disk.
		if dirAbs, rerr := storage.ResolvePath(lib.RootPath, relPath); rerr == nil {
			for _, cand := range []string{"README.txt", "readme.txt", "README.md", "readme.md"} {
				rp := filepath.Join(dirAbs, cand)
				if _, serr := os.Stat(rp); serr == nil {
					u, n := parseReadmeMetadata(rp)
					if srcURL == "" {
						srcURL = u
					}
					if notes == "" {
						notes = n
					}
					break
				}
			}
		}

		_, err := dst.UpsertModel(ctx, UpsertModelInput{
			ID:            pubID,
			LibraryID:     lib.ID,
			Name:          m.name,
			RelPath:       relPath,
			Notes:         notes,
			SourceURL:     srcURL,
			License:       m.license,
			PreviewFileID: previewPub,
			CreatedAt:     parseManyfoldTime(m.createdAt),
			UpdatedAt:     parseManyfoldTime(m.updatedAt),
			Tags:          tagsByModel[m.intID],
		})
		if err != nil {
			return rep, fmt.Errorf("upsert model %s (%s): %w", pubID, m.name, err)
		}
		rep.Models++

		for _, f := range filesByModel[m.intID] {
			relFile := filepath.ToSlash(strings.TrimLeft(strings.TrimSpace(f.filename), "/"))
			if isIgnoredFile(relFile) {
				rep.Skipped++
				continue
			}
			// Verify the file exists on disk and get its live size.
			size := f.size
			if absFile, rerr := storage.ResolvePath(lib.RootPath, filepath.Join(relPath, relFile)); rerr == nil {
				if st, serr := os.Stat(absFile); serr == nil && !st.IsDir() {
					size = st.Size()
				} else {
					rep.Skipped++
					continue
				}
			}
			ext, mt, isPr, isIm := classifyFile(relFile)
			upAxis := "+z"
			if f.yUp {
				upAxis = "+y"
			}
			_, err := dst.UpsertModelFile(ctx, ModelFile{
				ID:          f.publicID,
				ModelID:     pubID,
				RelPath:     relFile,
				Filename:    filepath.Base(relFile),
				Ext:         ext,
				MimeType:    mt,
				Size:        size,
				UpAxis:      upAxis,
				IsPrintable: isPr,
				IsImage:     isIm,
				CreatedAt:   parseManyfoldTime(f.created),
			})
			if err != nil {
				return rep, fmt.Errorf("upsert file %s/%s: %w", pubID, relFile, err)
			}
			rep.Files++
		}
	}

	if err := dst.RebuildAllFTS(ctx); err != nil {
		return rep, fmt.Errorf("rebuild fts: %w", err)
	}
	return rep, nil
}
