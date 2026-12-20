package main

import (
	"cmp"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// sabDupeModes maps duplicate modes to SABnzbd's no_dupes values.
var sabDupeModes = map[string]int{"off": 0, "ignore": 1, "pause": 2, "fail": 3}

func sabError(w http.ResponseWriter, msg string) {
	writeJSON(w, http.StatusOK, map[string]any{"status": false, "error": msg})
}

func sabParam(r *http.Request, keys ...string) string {
	for _, k := range keys {
		if v := r.URL.Query().Get(k); v != "" {
			return v
		}
		if r.Form != nil {
			if v := r.Form.Get(k); v != "" {
				return v
			}
		}
		if r.MultipartForm != nil {
			if vals := r.MultipartForm.Value[k]; len(vals) > 0 && vals[0] != "" {
				return vals[0]
			}
		}
	}
	return ""
}

func (d *daemon) handleSAB(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		ct := strings.ToLower(r.Header.Get("Content-Type"))
		if strings.HasPrefix(ct, "multipart/form-data") {
			r.Body = http.MaxBytesReader(w, r.Body, maxNZBSize+(1<<20))
			if err := r.ParseMultipartForm(4 << 20); err != nil {
				sabError(w, "invalid multipart upload or NZB exceeds limit")
				return
			}
			defer func() {
				if r.MultipartForm != nil {
					_ = r.MultipartForm.RemoveAll()
				}
			}()
		} else {
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			_ = r.ParseForm()
		}
	}

	mode := strings.ToLower(strings.TrimSpace(sabParam(r, "mode")))
	output := strings.ToLower(strings.TrimSpace(sabParam(r, "output")))

	switch mode {
	case "version":
		if output == "text" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(w, sabVersion+"\n")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"version": sabVersion})
		return
	case "auth":
		writeJSON(w, http.StatusOK, map[string]any{"auth": "apikey"})
		return
	}

	_, cfg := d.snapshot()
	key := strings.TrimSpace(sabParam(r, "apikey"))
	if key == "" {
		key = extractAPIKeyHeader(r)
	}
	fullAuth := matchSecret(key, cfg.APIKey)
	nzbAuth := matchSecret(key, cfg.NZBKey)
	if !fullAuth {
		if nzbAuth && (mode == "addfile" || mode == "addurl") {
			// Permitted by add-only NZB key.
		} else if key == "" {
			// SABnzbd's wording; Prowlarr and the arrs match on it.
			sabError(w, "API Key Required")
			return
		} else {
			sabError(w, "API Key Incorrect")
			return
		}
	}

	switch mode {
	case "addfile":
		d.sabAddFile(w, r)
	case "addurl":
		d.sabAddURL(w, r)
	case "queue":
		d.sabQueue(w, r)
	case "history":
		d.sabHistory(w, r)
	case "retry":
		d.sabRetry(w, r)
	case "retry_all":
		d.sabRetryAll(w, r)
	case "get_config":
		d.sabGetConfig(w, r)
	case "rss_now":
		d.readAllFeeds()
		writeJSON(w, http.StatusOK, map[string]any{"status": true})
	case "fullstatus", "status":
		d.sabFullStatus(w, r)
	case "get_cats":
		d.sabGetCats(w, r)
	case "pause":
		_ = setGlobalPause(d.db, true, 0)
		d.wake()
		writeJSON(w, http.StatusOK, map[string]any{"status": true})
	case "resume":
		_ = setGlobalPause(d.db, false, 0)
		d.wake()
		writeJSON(w, http.StatusOK, map[string]any{"status": true})
	case "pause_pp":
		_ = setGlobalPausePP(d.db, true)
		writeJSON(w, http.StatusOK, map[string]any{"status": true})
	case "resume_pp":
		_ = setGlobalPausePP(d.db, false)
		d.wake()
		writeJSON(w, http.StatusOK, map[string]any{"status": true})
	case "warnings":
		d.sabWarnings(w, r)
	case "server_stats":
		d.sabServerStats(w, r)
	case "get_files":
		d.sabGetFiles(w, r)
	case "switch":
		d.sabSwitch(w, r)
	case "change_cat":
		d.sabChangeCat(w, r)
	case "priority":
		d.sabPriority(w, r)
	case "rename":
		d.sabRename(w, r)
	case "change_opts", "change_script":
		d.sabChangeOpts(w, r, mode)
	case "get_scripts":
		writeJSON(w, http.StatusOK, map[string]any{"scripts": []string{"None"}})
	case "config":
		d.sabConfigAction(w, r)
	default:
		sabError(w, "not implemented")
	}
}

func normalizeSABCat(raw string) string {
	c := strings.TrimSpace(raw)
	if c == "" || c == "*" || strings.EqualFold(c, "default") {
		return "default"
	}
	return strings.ToLower(c)
}

func mapSABPriorityInput(raw string, defaultPrio int) (prio int, paused bool) {
	if strings.TrimSpace(raw) == "" {
		return defaultPrio, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return defaultPrio, false
	}
	switch {
	case n == -100:
		return defaultPrio, false
	case n == -2 || n == -3:
		return defaultPrio, true
	case n <= -1:
		return -1, false
	case n >= 1:
		return 1, false
	default:
		return 0, false
	}
}

func sabPriorityLabel(p int, state string) string {
	if state == "held" {
		return "Paused"
	}
	switch {
	case p < 0:
		return "Low"
	case p > 0:
		return "High"
	default:
		return "Normal"
	}
}

func (d *daemon) sabAddFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		sabError(w, "POST required")
		return
	}
	file, hdr, err := r.FormFile("name")
	if err != nil {
		file, hdr, err = r.FormFile("nzbfile")
	}
	if err != nil {
		sabError(w, "missing NZB file")
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxNZBSize+1))
	if err != nil {
		sabError(w, "failed reading upload")
		return
	}
	if len(data) > maxNZBSize {
		sabError(w, errNZBSize.Error())
		return
	}
	cat := normalizeSABCat(sabParam(r, "cat", "category"))
	_, cfg := d.snapshot()
	prio, paused := mapSABPriorityInput(sabParam(r, "priority"), cfg.rules(cat).Priority)
	name := strings.TrimSpace(sabParam(r, "nzbname"))
	if name == "" && hdr != nil {
		name = hdr.Filename
	}
	pw := sabParam(r, "password")
	id, err := enqueueBytes(d.db, d.stateDir, name, data, cat, prio, pw, paused)
	if err != nil {
		sabError(w, err.Error())
		return
	}
	if pp, err := strconv.Atoi(sabParam(r, "pp")); err == nil && pp >= 0 && pp <= 3 {
		if _, err := setJobPP(d.db, id, pp); err != nil {
			sabError(w, err.Error())
			return
		}
	}
	d.notifyJobAdded(id)
	d.wake()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  true,
		"nzo_ids": []string{fmt.Sprintf("SABnzbd_nzo_%d", id)},
	})
}

func (d *daemon) sabAddURL(w http.ResponseWriter, r *http.Request) {
	rawURL := strings.TrimSpace(sabParam(r, "name", "url"))
	if rawURL == "" {
		sabError(w, "missing URL")
		return
	}
	_, cfg := d.snapshot()
	fetchedName, data, err := fetchNZBURL(r.Context(), rawURL, cfg.AllowPrivateURLs)
	if err != nil {
		sabError(w, err.Error())
		return
	}
	cat := normalizeSABCat(sabParam(r, "cat", "category"))
	prio, paused := mapSABPriorityInput(sabParam(r, "priority"), cfg.rules(cat).Priority)
	name := strings.TrimSpace(sabParam(r, "nzbname"))
	if name == "" {
		name = fetchedName
	}
	pw := sabParam(r, "password")
	id, err := enqueueBytes(d.db, d.stateDir, name, data, cat, prio, pw, paused)
	if err != nil {
		sabError(w, err.Error())
		return
	}
	if pp, err := strconv.Atoi(sabParam(r, "pp")); err == nil && pp >= 0 && pp <= 3 {
		if _, err := setJobPP(d.db, id, pp); err != nil {
			sabError(w, err.Error())
			return
		}
	}
	d.notifyJobAdded(id)
	d.wake()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  true,
		"nzo_ids": []string{fmt.Sprintf("SABnzbd_nzo_%d", id)},
	})
}

func parseNZOList(raw string) ([]int64, error) {
	var ids []int64
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := jobID(part)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func (d *daemon) sabQueue(w http.ResponseWriter, r *http.Request) {
	name := strings.ToLower(strings.TrimSpace(sabParam(r, "name")))
	if name != "" {
		switch name {
		case "delete", "pause", "resume":
			// value is "all" or a comma-separated nzo_id list. With "all",
			// jobs the action does not fit, such as one unpacking, are skipped.
			val := strings.TrimSpace(sabParam(r, "value"))
			all := strings.EqualFold(val, "all")
			var ids []int64
			if all {
				items, err := d.listQueue("")
				if err != nil {
					sabError(w, err.Error())
					return
				}
				for _, it := range items {
					ids = append(ids, it.ID)
				}
			} else if parsed, err := parseNZOList(val); err == nil && len(parsed) > 0 {
				ids = parsed
			} else {
				sabError(w, "invalid value")
				return
			}
			act := map[string]func(int64) error{"delete": d.discardJob, "pause": d.pauseJob, "resume": d.resumeJob}[name]
			done := []string{}
			for _, id := range ids {
				if err := act(id); err != nil {
					if all {
						continue
					}
					sabError(w, err.Error())
					return
				}
				done = append(done, fmt.Sprintf("SABnzbd_nzo_%d", id))
			}
			writeJSON(w, http.StatusOK, map[string]any{"status": true, "nzo_ids": done})
			return
		case "purge":
			items, err := d.listQueue("")
			if err != nil {
				sabError(w, err.Error())
				return
			}
			for _, it := range items {
				_ = d.discardJob(it.ID)
			}
			writeJSON(w, http.StatusOK, map[string]any{"status": true})
			return
		case "priority":
			d.sabPriority(w, r)
			return
		case "switch":
			d.sabSwitch(w, r)
			return
		case "sort":
			d.sabSort(w, r)
			return
		case "change_cat":
			d.sabChangeCat(w, r)
			return
		case "rename":
			d.sabRename(w, r)
			return
		case "change_opts", "change_script":
			d.sabChangeOpts(w, r, name)
			return
		case "change_complete_action":
			act := strings.ToLower(strings.TrimSpace(sabParam(r, "value")))
			switch act {
			case "", "none":
				act = "none"
			case "pause_all", "pause_queue":
				act = "pause_queue"
			case "notify":
				act = "notify"
			default:
				sabError(w, "unsupported complete action")
				return
			}
			if err := setEndOfQueueAction(d.db, act); err != nil {
				sabError(w, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"status": true})
			return
		default:
			sabError(w, "unknown queue action")
			return
		}
	}

	cat := sabParam(r, "category", "cat")
	allItems, err := d.listQueue("")
	if err != nil {
		sabError(w, err.Error())
		return
	}
	filtered := allItems
	if cat != "" && cat != "*" {
		filtered = nil
		for _, it := range allItems {
			if strings.EqualFold(it.Category, cat) {
				filtered = append(filtered, it)
			}
		}
	}
	if raw := sabParam(r, "nzo_ids"); raw != "" {
		ids, err := parseNZOList(raw)
		if err != nil {
			sabError(w, "invalid nzo_ids")
			return
		}
		matched := make([]queueJobView, 0, len(ids))
		for _, it := range filtered {
			if slices.Contains(ids, it.ID) {
				matched = append(matched, it)
			}
		}
		filtered = matched
	}
	if search := strings.ToLower(strings.TrimSpace(sabParam(r, "search"))); search != "" {
		matched := make([]queueJobView, 0, len(filtered))
		for _, it := range filtered {
			if strings.Contains(strings.ToLower(it.Name), search) {
				matched = append(matched, it)
			}
		}
		filtered = matched
	}
	totalAll := len(allItems)
	totalMatched := len(filtered)
	start, _ := strconv.Atoi(sabParam(r, "start"))
	limit, _ := strconv.Atoi(sabParam(r, "limit"))
	if start < 0 {
		start = 0
	}
	if start > len(filtered) {
		start = len(filtered)
	}
	paged := filtered[start:]
	if limit > 0 && limit < len(paged) {
		paged = paged[:limit]
	}

	var totalBytes, leftBytes int64
	for _, it := range filtered {
		totalBytes += it.Bytes
		leftBytes += it.RemainingBytes
	}

	paused, pauseUntil := getGlobalPause(d.db)
	snap := d.tracker.snapshot()
	_, cfg := d.snapshot()
	_, warnings, _, _, _ := d.buildDiskReport()

	slots := make([]map[string]any, 0, len(paged))
	for i, it := range paged {
		labels := []string{}
		if it.State == "held" {
			labels = append(labels, "PAUSED")
			if strings.Contains(it.Reason, "repeat-failure cap") {
				labels = append(labels, "DUPLICATE")
			}
		}
		slots = append(slots, map[string]any{
			"nzo_id":     it.NZOID,
			"filename":   cleanDisplayTitle(it.Name),
			"cat":        it.Category,
			"status":     it.SABStatus,
			"index":      start + i,
			"timeleft":   formatSABTimeLeft(it.ETASeconds),
			"mb":         fmt.Sprintf("%.2f", float64(it.Bytes)/(1024*1024)),
			"mbleft":     fmt.Sprintf("%.2f", float64(it.RemainingBytes)/(1024*1024)),
			"percentage": strconv.Itoa(it.Percentage),
			"priority":   sabPriorityLabel(it.Priority, it.State),
			"size":       formatSABSize(it.Bytes),
			"sizeleft":   formatSABSize(it.RemainingBytes),
			"eta":        "unknown",
			"avg_age":    "0d",
			"missing":    0,
			"unpackopts": strconv.Itoa(it.PP),
			"script":     "None",
			"labels":     labels,
		})
	}

	statusStr := "Idle"
	if paused {
		statusStr = "Paused"
	} else if snap.ActiveJob != 0 || len(allItems) > 0 {
		statusStr = "Downloading"
	}
	var queueETA int64
	if snap.SpeedBPS > 0 && leftBytes > 0 {
		queueETA = int64(float64(leftBytes) / snap.SpeedBPS)
	}
	disk1, total1 := d.pathDiskGB(d.downloadDirPath())
	disk2, total2 := d.pathDiskGB(d.completeDirPath())
	pauseInt := "0"
	if paused && pauseUntil > 0 {
		rem := max(int64(0), pauseUntil-time.Now().Unix())
		pauseInt = fmt.Sprintf("%d:%02d", rem/60, rem%60)
	}
	speedLimitAbs := ""
	speedLimitPct := "0"
	if eff := cfg.effectiveRateLimit(); eff > 0 {
		speedLimitAbs = strconv.FormatInt(eff, 10)
		speedLimitPct = strconv.Itoa(cfg.rateLimitPercent())
	}
	var finishAction any
	switch getEndOfQueueAction(d.db) {
	case "pause_queue":
		finishAction = "pause_all"
	case "notify":
		finishAction = "notify"
	}

	quota, left := d.sabQuota(cfg)
	writeJSON(w, http.StatusOK, map[string]any{
		"queue": map[string]any{
			"status":          statusStr,
			"paused":          paused,
			"paused_all":      paused && getGlobalPausePP(d.db),
			"finishaction":    finishAction,
			"quota":           formatSABSize(quota),
			"left_quota":      formatSABSize(left),
			"have_quota":      quota > 0,
			"my_home":         d.completeDirPath(),
			"speedlimit":      speedLimitPct,
			"speedlimit_abs":  speedLimitAbs,
			"speed":           formatSABSpeed(snap.SpeedBPS),
			"kbpersec":        fmt.Sprintf("%.2f", snap.SpeedBPS/1024.0),
			"size":            formatSABSize(totalBytes),
			"sizeleft":        formatSABSize(leftBytes),
			"mb":              fmt.Sprintf("%.2f", float64(totalBytes)/(1024*1024)),
			"mbleft":          fmt.Sprintf("%.2f", float64(leftBytes)/(1024*1024)),
			"noofslots":       totalMatched,
			"noofslots_total": totalAll,
			"start":           start,
			"limit":           limit,
			"finish":          start + len(slots),
			"timeleft":        formatSABTimeLeft(queueETA),
			"diskspace1":      fmt.Sprintf("%.2f", disk1),
			"diskspace2":      fmt.Sprintf("%.2f", disk2),
			"diskspacetotal1": fmt.Sprintf("%.2f", total1),
			"diskspacetotal2": fmt.Sprintf("%.2f", total2),
			"have_warnings":   strconv.Itoa(len(warnings)),
			"pause_int":       pauseInt,
			"version":         sabVersion,
			"categories":      d.sabCategoryNames(),
			"slots":           slots,
		},
	})
}

func (d *daemon) sabSwitch(w http.ResponseWriter, r *http.Request) {
	id, err := jobID(sabParam(r, "value"))
	if err != nil {
		sabError(w, err.Error())
		return
	}
	v2 := strings.TrimSpace(sabParam(r, "value2"))
	var targetIdx int
	if strings.HasPrefix(v2, "SABnzbd_nzo_") {
		targetID, err := jobID(v2)
		if err != nil {
			sabError(w, err.Error())
			return
		}
		items, err := d.listQueue("")
		if err != nil {
			sabError(w, err.Error())
			return
		}
		found := false
		for _, it := range items {
			if it.ID == targetID {
				targetIdx = it.Index
				found = true
				break
			}
		}
		if !found {
			sabError(w, "target job not found")
			return
		}
	} else {
		n, err := strconv.Atoi(v2)
		if err != nil {
			sabError(w, "invalid target index")
			return
		}
		targetIdx = n
	}
	idx, prio, err := reorderJob(d.db, id, targetIdx)
	if err != nil {
		sabError(w, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"result": map[string]any{"position": idx, "priority": prio},
	})
}

// sabSort orders the queue by name, size, remaining or avg_age (posting
// date), ascending unless dir=desc. Like SABnzbd, priority still groups first.
func (d *daemon) sabSort(w http.ResponseWriter, r *http.Request) {
	items, err := d.listQueue("")
	if err != nil {
		sabError(w, err.Error())
		return
	}
	var compare func(a, b queueJobView) int
	switch strings.ToLower(strings.TrimSpace(sabParam(r, "sort"))) {
	case "name":
		compare = func(a, b queueJobView) int {
			return strings.Compare(strings.ToLower(cleanDisplayTitle(a.Name)), strings.ToLower(cleanDisplayTitle(b.Name)))
		}
	case "size", "bytes":
		compare = func(a, b queueJobView) int { return cmp.Compare(a.Bytes, b.Bytes) }
	case "remaining":
		compare = func(a, b queueJobView) int { return cmp.Compare(a.RemainingBytes, b.RemainingBytes) }
	case "avg_age":
		posted, err := queuePostDates(d.db)
		if err != nil {
			sabError(w, err.Error())
			return
		}
		compare = func(a, b queueJobView) int { return cmp.Compare(posted[a.ID], posted[b.ID]) }
	default:
		sabError(w, "unknown sort field (use name, size, remaining or avg_age)")
		return
	}
	if strings.EqualFold(strings.TrimSpace(sabParam(r, "dir")), "desc") {
		asc := compare
		compare = func(a, b queueJobView) int { return asc(b, a) }
	}
	slices.SortStableFunc(items, compare)
	ids := make([]int64, len(items))
	for i, it := range items {
		ids[i] = it.ID
	}
	if err := setQueueOrder(d.db, ids); err != nil {
		sabError(w, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": true})
}

func (d *daemon) sabChangeCat(w http.ResponseWriter, r *http.Request) {
	ids, err := parseNZOList(sabParam(r, "value"))
	if err != nil || len(ids) == 0 {
		sabError(w, "invalid value")
		return
	}
	cat := normalizeSABCat(sabParam(r, "value2"))
	for _, id := range ids {
		if err := changeCategory(d.db, id, cat); err != nil {
			sabError(w, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": true})
}

func (d *daemon) sabPriority(w http.ResponseWriter, r *http.Request) {
	ids, err := parseNZOList(sabParam(r, "value"))
	if err != nil || len(ids) == 0 {
		sabError(w, "invalid value")
		return
	}
	prio, paused := mapSABPriorityInput(sabParam(r, "value2"), 0)
	for _, id := range ids {
		if paused {
			if err := d.pauseJob(id); err != nil {
				sabError(w, err.Error())
				return
			}
		} else {
			if err := setPriority(d.db, strconv.FormatInt(id, 10), strconv.Itoa(prio)); err != nil {
				sabError(w, err.Error())
				return
			}
		}
	}
	pos := 0
	if items, err := d.listQueue(""); err == nil {
		for _, it := range items {
			if it.ID == ids[0] {
				pos = it.Index
				break
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": true, "position": pos})
}

func (d *daemon) sabRename(w http.ResponseWriter, r *http.Request) {
	id, err := jobID(sabParam(r, "value"))
	if err != nil {
		sabError(w, err.Error())
		return
	}
	if err := renameJob(d.db, id, sabParam(r, "value2"), sabParam(r, "value3")); err != nil {
		sabError(w, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": true})
}

func (d *daemon) sabHistory(w http.ResponseWriter, r *http.Request) {
	name := strings.ToLower(strings.TrimSpace(sabParam(r, "name")))
	if name != "" {
		switch name {
		case "delete", "purge":
			delFiles := sabParam(r, "del_files") == "1" || strings.EqualFold(sabParam(r, "del_files"), "true")
			val := strings.TrimSpace(sabParam(r, "value"))
			scope := strings.ToLower(val)
			if name == "purge" || scope == "all" || scope == "failed" || scope == "completed" {
				failedOnly := scope == "failed" || sabParam(r, "failed_only") == "1"
				items, err := d.listHistory("", "", failedOnly, nil)
				if err != nil {
					sabError(w, err.Error())
					return
				}
				ids := []string{}
				for _, it := range items {
					if scope == "completed" && it.State == "failed" {
						continue
					}
					if err := deleteHistory(d.db, it.ID, delFiles); err == nil {
						ids = append(ids, it.NZOID)
					}
				}
				if delFiles {
					d.wakeCleanup()
				}
				writeJSON(w, http.StatusOK, map[string]any{"status": true, "nzo_ids": ids})
				return
			}
			ids, err := parseNZOList(val)
			if err != nil || len(ids) == 0 {
				sabError(w, "invalid value")
				return
			}
			outIDs := []string{}
			for _, id := range ids {
				if err := deleteHistory(d.db, id, delFiles); err != nil {
					sabError(w, err.Error())
					return
				}
				outIDs = append(outIDs, fmt.Sprintf("SABnzbd_nzo_%d", id))
			}
			if delFiles {
				d.wakeCleanup()
			}
			writeJSON(w, http.StatusOK, map[string]any{"status": true, "nzo_ids": outIDs})
			return
		default:
			sabError(w, "unknown history action")
			return
		}
	}

	cat := sabParam(r, "category", "cat")
	failedOnly := sabParam(r, "failed_only") == "1" || strings.EqualFold(sabParam(r, "failed_only"), "true")
	var idsFilter []int64
	if rawIDs := sabParam(r, "nzo_ids"); rawIDs != "" {
		var err error
		idsFilter, err = parseNZOList(rawIDs)
		if err != nil {
			sabError(w, "invalid nzo_ids")
			return
		}
	}
	all, err := d.listHistory(cat, "", failedOnly, idsFilter)
	if err != nil {
		sabError(w, err.Error())
		return
	}
	// SAB counts history changes. A digest of the listed rows serves the same
	// purpose: a client that echoes it back gets false until something changes.
	digest := fnv.New32a()
	for _, it := range all {
		fmt.Fprintln(digest, it.ID, it.State, it.CompletedAt, it.Storage, it.Reason, it.Warning, it.Cleanup, it.DisposedBytes)
	}
	update := int64(digest.Sum32())
	if since, err := strconv.ParseInt(sabParam(r, "last_history_update"), 10, 64); err == nil && since == update {
		writeJSON(w, http.StatusOK, map[string]any{"history": false})
		return
	}
	if search := strings.ToLower(strings.TrimSpace(sabParam(r, "search"))); search != "" {
		matched := make([]historyJobView, 0, len(all))
		for _, it := range all {
			if strings.Contains(strings.ToLower(it.Name), search) {
				matched = append(matched, it)
			}
		}
		all = matched
	}
	total := len(all)
	start, _ := strconv.Atoi(sabParam(r, "start"))
	limit, _ := strconv.Atoi(sabParam(r, "limit"))
	if start < 0 {
		start = 0
	}
	if start > len(all) {
		start = len(all)
	}
	paged := all[start:]
	if limit > 0 && limit < len(paged) {
		paged = paged[:limit]
	}

	slots := make([]map[string]any, 0, len(paged))
	for _, it := range paged {
		title := cleanDisplayTitle(it.Name)
		failMsg := ""
		if it.State == "failed" {
			failMsg = it.Reason
		}
		retryFlag := 0
		if it.CanRetry {
			retryFlag = 1
		}
		stages := make([]map[string]any, 0, len(it.StageLog))
		for _, st := range it.StageLog {
			stages = append(stages, map[string]any{
				"name":    st.Stage,
				"actions": []string{st.Message},
			})
		}
		slots = append(slots, map[string]any{
			"nzo_id":        it.NZOID,
			"name":          title,
			"nzb_name":      title + ".nzb",
			"category":      it.Category,
			"status":        it.SABStatus,
			"bytes":         it.Bytes,
			"size":          formatSABSize(it.Bytes),
			"download_time": it.DownloadSeconds,
			"postproc_time": it.PostprocSeconds,
			"completed":     it.CompletedAt,
			"storage":       it.Storage,
			"path":          it.Storage,
			"fail_message":  failMsg,
			"retry":         retryFlag,
			"loaded":        false,
			"action_line":   "",
			"stage_log":     stages,
		})
	}

	stats, _ := d.buildProviderStats()
	writeJSON(w, http.StatusOK, map[string]any{
		"history": map[string]any{
			"noofslots":  total,
			"ppslots":    0,
			"day_size":   formatSABSize(stats.Day),
			"week_size":  formatSABSize(stats.Week),
			"month_size": formatSABSize(stats.Month),
			"total_size": formatSABSize(stats.Total),
			"version":    sabVersion,
			"slots":      slots,

			"last_history_update": update,
		},
	})
}

// sabChangeOpts answers change_opts and change_script truthfully. NZBduck
// always repairs, unpacks and deletes (SAB pp 3) and runs no scripts.
func (d *daemon) sabChangeOpts(w http.ResponseWriter, r *http.Request, mode string) {
	ids, err := parseNZOList(sabParam(r, "value"))
	value := strings.TrimSpace(sabParam(r, "value2"))
	if err != nil || len(ids) == 0 || value == "" {
		sabError(w, "expects two parameters")
		return
	}
	if mode == "change_opts" {
		pp, err := strconv.Atoi(value)
		if err != nil || pp < 0 || pp > 3 {
			sabError(w, "pp must be 0, 1, 2 or 3")
			return
		}
		found := false
		for _, id := range ids {
			ok, err := setJobPP(d.db, id, pp)
			if err != nil {
				sabError(w, err.Error())
				return
			}
			found = found || ok
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": found})
		return
	}
	if mode == "change_script" && !strings.EqualFold(value, "none") && !strings.EqualFold(value, "default") {
		sabError(w, "NZBduck does not run post-processing scripts")
		return
	}
	items, err := d.listQueue("")
	if err != nil {
		sabError(w, err.Error())
		return
	}
	found := slices.ContainsFunc(items, func(it queueJobView) bool { return slices.Contains(ids, it.ID) })
	writeJSON(w, http.StatusOK, map[string]any{"status": found})
}

func (d *daemon) sabRetry(w http.ResponseWriter, r *http.Request) {
	val := strings.TrimSpace(sabParam(r, "value"))
	id, err := jobID(val)
	if err != nil {
		sabError(w, err.Error())
		return
	}
	pw := sabParam(r, "password")
	if err := retryWithPassword(d.db, strconv.FormatInt(id, 10), pw); err != nil {
		sabError(w, err.Error())
		return
	}
	d.wake()
	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"nzo_id": fmt.Sprintf("SABnzbd_nzo_%d", id),
	})
}

func (d *daemon) sabRetryAll(w http.ResponseWriter, r *http.Request) {
	items, err := d.listHistory("", "", true, nil)
	if err != nil {
		sabError(w, err.Error())
		return
	}
	for _, it := range items {
		if it.CanRetry {
			_ = retryWithPassword(d.db, strconv.FormatInt(it.ID, 10), "")
		}
	}
	d.wake()
	writeJSON(w, http.StatusOK, map[string]any{"status": true})
}

func (d *daemon) sabCategoryNames() []string {
	_, cfg := d.snapshot()
	seen := map[string]bool{"*": true}
	for cat := range cfg.roots {
		seen[cat] = true
	}
	for cat := range cfg.Categories {
		seen[cat] = true
	}
	out := make([]string, 0, len(seen))
	for c := range seen {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b string) int {
		if a == "*" {
			return -1
		}
		if b == "*" {
			return 1
		}
		return strings.Compare(a, b)
	})
	return out
}

func (d *daemon) sabGetCats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"categories": d.sabCategoryNames()})
}

func (d *daemon) sabGetConfig(w http.ResponseWriter, r *http.Request) {
	_, cfg := d.snapshot()
	completeDir := d.completeDirPath()
	retentionOption, retentionNumber := "all", 0
	switch {
	case cfg.HistoryRetentionDays > 0:
		retentionOption, retentionNumber = "days-archive", cfg.HistoryRetentionDays
	case cfg.HistoryRetentionCount > 0:
		retentionOption, retentionNumber = "number-archive", cfg.HistoryRetentionCount
	}

	// Always expose "*" first (mapping to default), then every bound or
	// configured category. No category directory may ever end with "*".
	catNames := []string{}
	seen := map[string]bool{}
	for cat := range cfg.roots {
		if !seen[cat] {
			seen[cat] = true
			catNames = append(catNames, cat)
		}
	}
	for cat := range cfg.Categories {
		if !seen[cat] {
			seen[cat] = true
			catNames = append(catNames, cat)
		}
	}
	slices.Sort(catNames)

	cats := []map[string]any{
		{
			"name":     "*",
			"order":    0,
			"pp":       "3",
			"script":   "None",
			"dir":      "",
			"newzbin":  "",
			"priority": 0,
		},
	}
	for i, name := range catNames {
		dir := ""
		if dest := cfg.roots[name]; dest != nil && dest.out != nil {
			dir = strings.TrimRight(dest.out.path, "*")
		}
		pol := cfg.rules(name)
		cats = append(cats, map[string]any{
			"name":     name,
			"order":    i + 1,
			"pp":       strconv.Itoa(*pol.PPMode),
			"script":   "None",
			"dir":      dir,
			"newzbin":  "",
			"priority": pol.Priority,
		})
	}

	bwMax := ""
	if cfg.RateLimit > 0 {
		bwMax = strconv.FormatInt(cfg.RateLimit, 10)
	}

	servers := make([]map[string]any, 0, len(cfg.Servers))
	for i, s := range cfg.Servers {
		host, port, _ := net.SplitHostPort(s.Address)
		portNum, _ := strconv.Atoi(port)
		password, quota := "", ""
		if s.Password != "" {
			password = "**********"
		}
		if s.QuotaBytes > 0 {
			quota = strconv.FormatInt(s.QuotaBytes, 10)
		}
		servers = append(servers, map[string]any{
			"name": s.label(i), "displayname": s.label(i), "host": host, "port": portNum,
			"username": s.Username, "password": password, "connections": s.Connections,
			"ssl": sabBool(!s.Plaintext), "ssl_verify": 3 * sabBool(!s.Plaintext), "ssl_ciphers": "",
			"enable": sabBool(s.isEnabled()), "required": 0, "optional": 0, "priority": s.priority(),
			"retention": s.Retention, "timeout": 25, "pipelining_requests": 1,
			"expire_date": s.ExpireDate, "quota": quota, "usage_at_start": 0, "notes": "",
		})
	}

	all := map[string]any{
		"misc": map[string]any{
			"complete_dir":             completeDir,
			"download_dir":             d.downloadDirPath(),
			"tv_categories":            []string{},
			"movie_categories":         []string{},
			"date_categories":          []string{},
			"enable_tv_sorting":        false,
			"enable_movie_sorting":     false,
			"enable_date_sorting":      false,
			"pre_check":                cfg.Precheck,
			"history_retention":        "0",
			"history_retention_option": retentionOption,
			"history_retention_number": retentionNumber,
			"no_dupes":                 sabDupeModes[cfg.duplicateMode()],
			"no_smart_dupes":           sabDupeModes[cfg.smartDuplicateMode()],
			"unwanted_extensions":      append([]string{}, cfg.UnwantedExtensions...),
			"bandwidth_max":            bwMax,
			"bandwidth_perc":           cfg.rateLimitPercent(),
		},
		"categories":    cats,
		"servers":       servers,
		"schedules":     sabSchedulesConfig(cfg.Schedules),
		"rss":           sabRSSConfig(cfg.RSS),
		"notifications": sabNotificationsConfig(cfg.Notifications),
		"sorters":       []any{},
	}
	// Like SAB, section and keyword narrow the reply. Unknown names give {}.
	section, keyword := sabParam(r, "section"), sabParam(r, "keyword")
	if section == "" {
		writeJSON(w, http.StatusOK, map[string]any{"config": all})
		return
	}
	data, ok := all[section]
	if v, isMap := data.(map[string]any); ok && isMap && keyword != "" {
		value, found := v[keyword]
		data, ok = map[string]any{keyword: value}, found
	}
	if v, isList := data.([]map[string]any); ok && isList && keyword != "" {
		kept := slices.DeleteFunc(slices.Clone(v), func(item map[string]any) bool { return item["name"] != keyword })
		data, ok = kept, len(kept) > 0
	}
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"config": map[string]any{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"config": map[string]any{section: data}})
}

func sabBool(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (d *daemon) sabFullStatus(w http.ResponseWriter, r *http.Request) {
	_, cfg := d.snapshot()
	paused, _ := getGlobalPause(d.db)
	snap := d.tracker.snapshot()
	_, warnings, _, _, _ := d.buildDiskReport()
	disk1, total1 := d.pathDiskGB(d.downloadDirPath())
	disk2, total2 := d.pathDiskGB(d.completeDirPath())
	completeDir := d.completeDirPath()

	sabWarns := make([]map[string]any, 0, len(warnings))
	for _, wn := range warnings {
		sabWarns = append(sabWarns, map[string]any{
			"type": wn.Level,
			"text": wn.Message,
			"time": wn.Time,
		})
	}
	live := map[string]int{}
	for _, p := range d.tracker.serverStats() {
		live[p.Name] = p.ActiveConnections
	}
	servers := make([]map[string]any, 0, len(cfg.Servers))
	for i, s := range cfg.Servers {
		servers = append(servers, map[string]any{
			"servername":       s.label(i),
			"serveractive":     s.isEnabled(),
			"serveroptional":   s.priority() > 0,
			"serverpriority":   s.priority(),
			"servertotalconn":  max(1, s.Connections),
			"serveractiveconn": live[s.label(i)],
		})
	}

	speedLimitAbs := ""
	speedLimitPct := "0"
	if eff := cfg.effectiveRateLimit(); eff > 0 {
		speedLimitAbs = strconv.FormatInt(eff, 10)
		speedLimitPct = strconv.Itoa(cfg.rateLimitPercent())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": map[string]any{
			"completedir":     completeDir,
			"complete_dir":    completeDir,
			"download_dir":    d.downloadDirPath(),
			"paused":          paused,
			"paused_all":      paused,
			"version":         sabVersion,
			"uptime":          formatUptime(snap.UptimeSeconds),
			"diskspace1":      fmt.Sprintf("%.2f", disk1),
			"diskspace2":      fmt.Sprintf("%.2f", disk2),
			"diskspacetotal1": fmt.Sprintf("%.2f", total1),
			"diskspacetotal2": fmt.Sprintf("%.2f", total2),
			"kbpersec":        fmt.Sprintf("%.2f", snap.SpeedBPS/1024.0),
			"speedlimit":      speedLimitPct,
			"speedlimit_abs":  speedLimitAbs,
			"have_warnings":   strconv.Itoa(len(warnings)),
			"warnings":        sabWarns,
			"servers":         servers,
		},
	})
}

func (d *daemon) sabWarnings(w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(sabParam(r, "name"), "clear") {
		if err := d.dismissWarnings(); err != nil {
			sabError(w, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": true})
		return
	}
	_, warnings, _, _, err := d.buildDiskReport()
	if err != nil {
		sabError(w, err.Error())
		return
	}
	out := make([]map[string]any, 0, len(warnings))
	for _, wn := range warnings {
		out = append(out, map[string]any{
			"type": wn.Level,
			"text": wn.Message,
			"time": wn.Time,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"warnings": out})
}

func (d *daemon) sabServerStats(w http.ResponseWriter, r *http.Request) {
	stats, err := d.buildProviderStats()
	if err != nil {
		sabError(w, err.Error())
		return
	}
	servers := make(map[string]any, len(stats.Servers))
	for name, s := range stats.Servers {
		servers[name] = map[string]any{
			"day":     s.Day,
			"week":    s.Week,
			"month":   s.Month,
			"total":   s.Total,
			"daily":   s.Daily,
			"missing": s.Missing,
			"errors":  s.Errors,
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"day":     stats.Day,
		"week":    stats.Week,
		"month":   stats.Month,
		"total":   stats.Total,
		"servers": servers,
	})
}

func (d *daemon) sabGetFiles(w http.ResponseWriter, r *http.Request) {
	id, err := jobID(sabParam(r, "value"))
	if err != nil {
		sabError(w, err.Error())
		return
	}
	list, err := jobFiles(d.db, id)
	if err != nil {
		sabError(w, err.Error())
		return
	}
	files := make([]map[string]any, 0, len(list))
	for _, f := range list {
		files = append(files, map[string]any{
			"nzf_id":   fmt.Sprintf("SABnzbd_nzf_%d_%d", id, f.Index),
			"filename": f.Name,
			"bytes":    f.Bytes,
			"mb":       fmt.Sprintf("%.2f", float64(f.Bytes)/(1024*1024)),
			"mbleft":   fmt.Sprintf("%.2f", float64(f.Bytes-f.Done)/(1024*1024)),
			"status":   map[bool]string{true: "finished", false: "queued"}[f.Status == "finished"],
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": files})
}

func (d *daemon) sabConfigAction(w http.ResponseWriter, r *http.Request) {
	name := strings.ToLower(strings.TrimSpace(sabParam(r, "name")))
	val := strings.TrimSpace(sabParam(r, "value"))
	switch name {
	case "set_pause":
		mins, err := strconv.Atoi(val)
		if err != nil || mins < 0 || mins > 10080 {
			sabError(w, "invalid pause minutes")
			return
		}
		if err := setGlobalPause(d.db, mins > 0, mins); err != nil {
			sabError(w, err.Error())
			return
		}
		d.wake()
		writeJSON(w, http.StatusOK, map[string]any{"status": true})
	case "speedlimit":
		if _, err := d.applySpeedLimitString(val); err != nil {
			sabError(w, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": true})
	default:
		sabError(w, "unsupported config action")
	}
}

func (d *daemon) pathDiskGB(p string) (availGB, totalGB float64) {
	if p == "" {
		return 0, 0
	}
	var st unix.Statfs_t
	if err := unix.Statfs(p, &st); err != nil || st.Frsize <= 0 {
		return 0, 0
	}
	const gb = 1024.0 * 1024.0 * 1024.0
	avail := float64(st.Bavail) * float64(st.Frsize) / gb
	total := float64(st.Blocks) * float64(st.Frsize) / gb
	if math.IsNaN(avail) || math.IsInf(avail, 0) {
		return 0, 0
	}
	return avail, total
}

func formatSABTimeLeft(secs int64) string {
	if secs < 0 {
		secs = 0
	}
	h := secs / 3600
	m := (secs % 3600) / 60
	s := secs % 60
	return fmt.Sprintf("%d:%02d:%02d", h, m, s)
}

// sabQuota totals the enabled servers' quotas and what remains of them this
// cycle, as SABnzbd's single quota figures.
func (d *daemon) sabQuota(cfg config) (quota, left int64) {
	used, err := quotaUsed(d.db, cfg, time.Now())
	if err != nil {
		return 0, 0
	}
	for i, s := range cfg.Servers {
		if s.isEnabled() && s.QuotaBytes > 0 {
			quota += s.QuotaBytes
			left += max(0, s.QuotaBytes-used[s.label(i)])
		}
	}
	return quota, left
}

func formatSABSize(bytes int64) string {
	if bytes <= 0 {
		return "0 B"
	}
	const (
		kb = 1024.0
		mb = kb * 1024.0
		gb = mb * 1024.0
		tb = gb * 1024.0
	)
	b := float64(bytes)
	switch {
	case b >= tb:
		return fmt.Sprintf("%.2f TB", b/tb)
	case b >= gb:
		return fmt.Sprintf("%.2f GB", b/gb)
	case b >= mb:
		return fmt.Sprintf("%.1f MB", b/mb)
	case b >= kb:
		return fmt.Sprintf("%.1f KB", b/kb)
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

func formatSABSpeed(bps float64) string {
	if bps <= 0 {
		return "0 "
	}
	if bps >= 1024*1024 {
		return fmt.Sprintf("%.1f M", bps/(1024*1024))
	}
	if bps >= 1024 {
		return fmt.Sprintf("%.1f K", bps/1024)
	}
	return fmt.Sprintf("%.0f B", bps)
}

func formatUptime(secs int64) string {
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	d := secs / 86400
	h := (secs % 86400) / 3600
	m := (secs % 3600) / 60
	if d > 0 {
		return fmt.Sprintf("%dd %dh %dm", d, h, m)
	}
	if h > 0 {
		return fmt.Sprintf("%dh %dm", h, m)
	}
	return fmt.Sprintf("%dm", m)
}

// sabNotificationsConfig lists notification channels without any secret.
func sabNotificationsConfig(channels []notificationConfig) []map[string]any {
	out := make([]map[string]any, 0, len(channels))
	for _, n := range channels {
		out = append(out, map[string]any{
			"name": n.Name, "type": n.Type, "enable": sabBool(n.isEnabled()),
			"events": append([]string{}, n.Events...), "categories": append([]string{}, n.Categories...),
		})
	}
	return out
}
