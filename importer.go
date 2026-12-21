package main

import (
	"database/sql"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"unicode"
)

var importerVerbs = map[string]string{"imported": "imported it", "discarded": "discarded it", "kept": "kept it"}

// handleAPIImporterReport records in a job's stage log what an importer such
// as Plex2Jellyfin did with its published files. The importer names any path
// inside the job's published folder; NZBduck only compares that path with
// the folders it published and never opens it.
func (d *daemon) handleAPIImporterReport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path    string `json:"path"`
		Outcome string `json:"outcome"`
		Message string `json:"message"`
		Source  string `json:"source"`
	}
	if err := decodeJSON(r, &req, 4096); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	verb, ok := importerVerbs[req.Outcome]
	if !ok {
		writeErr(w, http.StatusBadRequest, "outcome must be imported, discarded or kept")
		return
	}
	if !filepath.IsAbs(req.Path) {
		writeErr(w, http.StatusBadRequest, "path must be absolute")
		return
	}
	job, attempt, err := publishedJobAt(d.db, filepath.Clean(req.Path))
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "no NZBduck job was published at this path")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	note := oneLine(req.Source, 40)
	if note == "" {
		note = "Importer"
	}
	note += " " + verb
	if message := oneLine(req.Message, 300); message != "" {
		note += ": " + message
	}
	added, err := addStageEntry(d.db, attempt, importerStage, note, true)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": job, "recorded": added})
}

// publishedJobAt finds the newest completed or claimed job whose published
// file or folder is path or contains it.
func publishedJobAt(db *sql.DB, path string) (job, attempt int64, err error) {
	rows, err := db.Query(`SELECT j.id, j.attempt, ` + publishedPath + ` FROM jobs j
		JOIN publications pub ON pub.attempt=j.attempt
		LEFT JOIN roots r ON r.category=j.category AND r.staging=0
		WHERE pub.published IS NOT NULL AND j.state IN ('completed','claimed')
		ORDER BY pub.published DESC, j.id DESC`)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var published string
		if err = rows.Scan(&job, &attempt, &published); err != nil {
			return 0, 0, err
		}
		if published != "" && (path == published || strings.HasPrefix(path, published+"/")) {
			return job, attempt, nil
		}
	}
	if err = rows.Err(); err != nil {
		return 0, 0, err
	}
	return 0, 0, sql.ErrNoRows
}

// oneLine turns control characters into spaces, trims, and caps the length.
func oneLine(s string, limit int) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s))
	if runes := []rune(s); len(runes) > limit {
		s = strings.TrimSpace(string(runes[:limit])) + "…"
	}
	return s
}
