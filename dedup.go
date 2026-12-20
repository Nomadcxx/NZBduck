package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
)

// contentHash identifies an NZB by its article IDs, so the same upload
// matches under any job name or indexer formatting.
func contentHash(n *nzb) string {
	var ids []string
	for _, f := range n.Files {
		for _, s := range f.Segments {
			ids = append(ids, s.ID)
		}
	}
	slices.Sort(ids)
	h := sha256.New()
	for _, id := range ids {
		h.Write([]byte(id))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// findDuplicate returns an earlier job that queues or recently finished the
// same release: identical articles, or the same media key (an episode or a
// movie in any quality). Failed and discarded jobs never count, so a release
// may come back after them. It returns 0 when there is none.
func findDuplicate(db queryer, self int64, name, hash string, window int64) (int64, error) {
	finished := "1"
	if window > 0 {
		finished = fmt.Sprintf("j.added_at>unixepoch()-%d", window)
	}
	rows, err := db.Query(`SELECT j.id, j.name, j.nzb_hash FROM jobs j
		WHERE j.id!=? AND j.state NOT IN ('failed','discarding','discarded')
		AND (j.state NOT IN ('completed','claimed') OR `+finished+`) ORDER BY j.id`, self)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	key := mediaKey(name)
	for rows.Next() {
		var id int64
		var other, otherHash string
		if err = rows.Scan(&id, &other, &otherHash); err != nil {
			return 0, err
		}
		if otherHash == hash || mediaKey(other) == key {
			return id, nil
		}
	}
	return 0, rows.Err()
}
