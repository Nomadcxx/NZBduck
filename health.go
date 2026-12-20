package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/javi11/nntppool/v5"
)

var (
	errCoverage   = errors.New("article unavailable, repair coverage unknown")
	volumeName    = regexp.MustCompile(`(?i)\.vol\d+\+(\d+)\.par2$`)
	seqVolumeName = regexp.MustCompile(`(?i)\.vol-\d+\.par2$`)
)

func isPAR2VolumeName(name string) bool {
	return volumeName.MatchString(name) || seqVolumeName.MatchString(name)
}

func segmentsBytes(segs []segment) int64 {
	var total int64
	for _, s := range segs {
		total = capped(total, s.Bytes)
	}
	return total
}

// seqVolumeGroups identifies indexers' sequential .vol-NN.par2 naming when a
// base prefix has no plain .par2 index and at least two .vol-NN.par2 files.
// The smallest file in each group is treated as the candidate PAR2 index and
// the rest as recovery volumes.
func seqVolumeGroups(n *nzb) (indexes, volumes map[int]bool) {
	plainBases := map[string]bool{}
	type entry struct {
		idx   int
		segs  int
		bytes int64
	}
	groups := map[string][]entry{}
	for i, f := range n.Files {
		name := subjectName(f.Subject)
		lower := strings.ToLower(name)
		if !strings.HasSuffix(lower, ".par2") || volumeName.MatchString(name) {
			continue
		}
		if loc := seqVolumeName.FindStringIndex(lower); loc != nil {
			base := lower[:loc[0]]
			groups[base] = append(groups[base], entry{i, len(f.Segments), segmentsBytes(f.Segments)})
		} else {
			plainBases[lower[:len(lower)-len(".par2")]] = true
		}
	}
	if len(groups) == 0 {
		return nil, nil
	}
	indexes = map[int]bool{}
	volumes = map[int]bool{}
	for base, list := range groups {
		if plainBases[base] {
			for _, e := range list {
				volumes[e.idx] = true
			}
			continue
		}
		if len(list) < 2 {
			continue
		}
		best := list[0]
		maxSegs, maxBytes := list[0].segs, list[0].bytes
		for _, e := range list[1:] {
			if e.segs > maxSegs {
				maxSegs = e.segs
			}
			if e.bytes > maxBytes {
				maxBytes = e.bytes
			}
			if e.segs < best.segs || (e.segs == best.segs && (e.bytes < best.bytes || (e.bytes == best.bytes && e.idx < best.idx))) {
				best = e
			}
		}
		if best.segs >= maxSegs && best.bytes >= maxBytes {
			continue
		}
		indexes[best.idx] = true
		for _, e := range list {
			if e.idx != best.idx {
				volumes[e.idx] = true
			}
		}
	}
	return indexes, volumes
}

// subjectName returns the quoted file name that posters put in subjects.
func subjectName(subject string) string {
	_, rest, ok := strings.Cut(subject, `"`)
	name, _, closed := strings.Cut(rest, `"`)
	if !ok || !closed {
		return ""
	}
	return name
}

type par2File struct {
	digest [16]byte
	name   string
	size   int64
}

// parsePAR2 reads the slice size and the recovery set's files from an index
// file, and counts the recovery slices it carries for any set. Any damaged or
// unexpected packet makes the whole index unusable.
func parsePAR2(data []byte) (int64, []par2File, int64, error) {
	type desc struct {
		digest [16]byte
		set    [16]byte
		name   string
		size   uint64
	}
	descs := map[[16]byte]desc{}
	var set [16]byte
	var slice uint64
	var ids [][16]byte
	var recovery int64
	var mainPacket []byte
	for len(data) > 0 {
		if len(data) < 64 || string(data[:8]) != "PAR2\x00PKT" {
			return 0, nil, 0, errors.New("not a PAR2 packet")
		}
		n := binary.LittleEndian.Uint64(data[8:])
		if n < 64 || n%4 != 0 || n > uint64(len(data)) {
			return 0, nil, 0, errors.New("bad PAR2 packet length")
		}
		p := data[:n]
		data = data[n:]
		if md5.Sum(p[32:]) != [16]byte(p[16:32]) {
			return 0, nil, 0, errors.New("PAR2 packet checksum mismatch")
		}
		body := p[64:]
		switch string(p[48:64]) {
		case "PAR 2.0\x00Main\x00\x00\x00\x00":
			// Recovery volumes repeat identical metadata between slices.
			if bytes.Equal(mainPacket, p) {
				continue
			}
			if mainPacket != nil || len(body) < 12 || md5.Sum(body) != [16]byte(p[32:48]) {
				return 0, nil, 0, errors.New("bad PAR2 main packet")
			}
			mainPacket, set, slice = p, [16]byte(p[32:48]), binary.LittleEndian.Uint64(body)
			count := binary.LittleEndian.Uint32(body[8:])
			if uint64(len(body)-12) < 16*uint64(count) {
				return 0, nil, 0, errors.New("bad PAR2 main packet")
			}
			for i := range uint64(count) {
				ids = append(ids, [16]byte(body[12+16*i:]))
			}
		case "PAR 2.0\x00FileDesc":
			if len(body) < 56 {
				return 0, nil, 0, errors.New("bad PAR2 file description")
			}
			d := desc{[16]byte(body[16:32]), [16]byte(p[32:48]), string(bytes.TrimRight(body[56:], "\x00")), binary.LittleEndian.Uint64(body[48:])}
			id := [16]byte(body)
			if prev, ok := descs[id]; ok && prev != d {
				return 0, nil, 0, errors.New("conflicting PAR2 file descriptions")
			}
			descs[id] = d
		case "PAR 2.0\x00RecvSlic":
			recovery++
		}
	}
	if mainPacket == nil || slice == 0 || slice%4 != 0 || slice > math.MaxInt64/2 || len(ids) == 0 {
		return 0, nil, 0, errors.New("PAR2 index lacks a usable main packet")
	}
	files := make([]par2File, 0, len(ids))
	for _, id := range ids {
		d, ok := descs[id]
		if !ok || d.set != set || d.name == "" || d.size == 0 || d.size > math.MaxInt64 {
			return 0, nil, 0, errors.New("PAR2 index lacks a file description")
		}
		files = append(files, par2File{d.digest, d.name, int64(d.size)})
	}
	return int64(slice), files, recovery, nil
}

// health explains the pre-check's missing articles. It returns a failure
// when a PAR2 set provably cannot repair its files, and otherwise an error
// that holds the job: unknown coverage proves nothing.
//
// Damage counts the distinct slices that missing parts overlap. One fetched
// article per damaged file gives its part size, which must agree with the
// PAR2 length and the NZB's part count. Recovery is an upper bound. Every
// file that might be a volume of the set counts, damaged or not, as the
// larger of the blocks its name claims and the slices its NZB bytes could
// hold. NZB byte counts cover the decoded data, as yEnc article sizes do.
func health(ctx context.Context, c *nntppool.Client, n *nzb, missing map[string]bool) error {
	names := make([]string, len(n.Files))
	byName := map[string]int{}
	for i, f := range n.Files {
		names[i] = subjectName(f.Subject)
		if _, dup := byName[names[i]]; dup {
			byName[names[i]] = -1
		} else {
			byName[names[i]] = i
		}
	}
	type set struct {
		base  string
		slice int64
		files []par2File
	}
	// A file that parses as an index counts toward recovery only by the
	// recovery slices it carries. Any other file might be a volume.
	var sets []set
	var carried int64
	index := map[int]bool{}
	_, seqVol := seqVolumeGroups(n)
	for i, name := range names {
		if !strings.HasSuffix(strings.ToLower(name), ".par2") || volumeName.MatchString(name) || seqVol[i] {
			continue
		}
		data, err := fetchFile(ctx, c, n.Files[i].Segments, missing)
		if err != nil {
			continue
		}
		if slice, files, recovery, err := parsePAR2(data); err == nil {
			base := name[:len(name)-len(".par2")]
			if loc := seqVolumeName.FindStringIndex(name); loc != nil {
				base = name[:loc[0]]
			}
			sets = append(sets, set{base, slice, files})
			index[i], carried = true, capped(carried, recovery)
		}
	}
	source, bases := map[string]bool{}, map[string]bool{}
	for _, s := range sets {
		bases[s.base] = true
		for _, f := range s.files {
			source[f.name] = true
		}
	}

	// explained marks damaged files that a set with known coverage owns.
	explained := map[int]bool{}
	var damage, recovery int64
	for _, s := range sets {
		r := carried
		for i, f := range n.Files {
			if source[names[i]] || index[i] {
				continue
			}
			base, claimed := volume(names[i])
			if base != "" && base != s.base && bases[base] {
				continue // Another set's volume.
			}
			var size int64
			for _, seg := range f.Segments {
				size += seg.Bytes
			}
			r = capped(r, max(claimed, size/(s.slice+68)))
		}
		// A set file the NZB lacks by name could only add damage. If it
		// hides under another name, that file already counts as recovery.
		var d int64
		known := true
		members := map[string]bool{}
		for _, f := range s.files {
			members[f.name] = true
			i, ok := byName[f.name]
			if !ok || i < 0 {
				continue
			}
			lost, ok := damaged(ctx, c, n.Files[i].Segments, f.size, s.slice, missing)
			if !ok {
				known = false
				break
			}
			if d += lost; d > r {
				return failure{fmt.Sprintf("PAR2 repair impossible: %d damaged blocks, but the release has at most %d recovery blocks", d, r)}
			}
		}
		if !known {
			continue
		}
		damage, recovery = capped(damage, d), capped(recovery, r)
		for i, name := range names {
			if base, _ := volume(name); members[name] || base == s.base {
				explained[i] = true
			}
		}
	}
	for i, f := range n.Files {
		if index[i] || explained[i] {
			continue
		}
		for _, seg := range f.Segments {
			if missing[seg.ID] {
				return errCoverage
			}
		}
	}
	return repairCandidate{damage, recovery}
}

// shortfall decides from the NZB alone when PAR2 cannot rebuild what is
// missing. Every missing payload byte needs a recovery byte, and recovery can
// only come from articles of other files not known to be missing. Payload
// means archives and videos other than samples. A file whose name hides what
// it is counts as possible recovery, never as payload.
type shortfall struct {
	articles                map[string]shortfallArticle // not yet known missing
	lost, recovery          int64
	missing, damaged, total int
}

type shortfallArticle struct {
	bytes   int64
	payload bool
}

func newShortfall(n *nzb) *shortfall {
	s := &shortfall{articles: map[string]shortfallArticle{}}
	for _, f := range n.Files {
		name := subjectName(f.Subject)
		payload := archiveName.MatchString(name) || video.MatchString(name) && !sampleName.MatchString(name)
		for _, seg := range f.Segments {
			s.articles[seg.ID] = shortfallArticle{seg.Bytes, payload}
			if !payload {
				s.recovery = capped(s.recovery, seg.Bytes)
			}
		}
	}
	s.total = len(s.articles)
	return s
}

// lose records one article as lost: missing from every provider, or served
// too damaged to use.
func (s *shortfall) lose(id string, damaged bool) error {
	if s != nil && damaged {
		if _, ok := s.articles[id]; ok {
			s.damaged++
		}
	}
	return s.add(id)
}

// add records articles every provider lacks. It fails the job as soon as
// the release provably cannot be completed.
func (s *shortfall) add(ids ...string) error {
	if s == nil {
		return nil
	}
	for _, id := range ids {
		a, ok := s.articles[id]
		if !ok {
			continue
		}
		delete(s.articles, id)
		s.missing++
		if a.payload {
			s.lost = capped(s.lost, a.bytes)
		} else {
			s.recovery -= a.bytes
		}
	}
	if s.missing > 0 && s.missing == s.total && s.damaged == 0 {
		return failure{fmt.Sprintf("Every article was missing from your provider (%d of %d); the release has probably been removed.", s.missing, s.total)}
	}
	// NZB sizes include yEnc overhead, which differs slightly between files.
	if s.lost > s.recovery+s.recovery/50 {
		lost, recovery := formatBytesHuman(s.lost), formatBytesHuman(max(0, s.recovery))
		if s.damaged > 0 {
			return failure{fmt.Sprintf("Too much is missing to repair: %d of %d articles are gone from your provider or arrived damaged (%d damaged). The lost %s is more than the %s of PAR2 recovery data left in the release could rebuild.",
				s.missing, s.total, s.damaged, lost, recovery)}
		}
		return failure{fmt.Sprintf("Too much is missing to repair: %d of %d articles are gone from your provider. The missing %s is more than the %s of PAR2 recovery data left in the release could rebuild, so it has probably been removed.",
			s.missing, s.total, lost, recovery)}
	}
	return nil
}

type repairCandidate struct{ damage, recovery int64 }

func (r repairCandidate) Error() string {
	return fmt.Sprintf("article unavailable, PAR2 may repair %d damaged blocks with up to %d recovery blocks", r.damage, r.recovery)
}

// volume splits a recovery volume's name into its set's base name and the
// blocks the name claims. It returns an empty base for other names.
func volume(name string) (string, int64) {
	if m := volumeName.FindStringSubmatch(name); m != nil {
		claimed, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			claimed = math.MaxInt64
		}
		return name[:len(name)-len(m[0])], claimed
	}
	if loc := seqVolumeName.FindStringIndex(name); loc != nil {
		return name[:loc[0]], 0
	}
	return "", 0
}

// capped adds without overflow.
func capped(a, b int64) int64 {
	if b > math.MaxInt64-a {
		return math.MaxInt64
	}
	return a + b
}

// damaged counts the slices of a file of size bytes that its missing parts
// overlap. It reports false when the part layout cannot be confirmed.
func damaged(ctx context.Context, c *nntppool.Client, segments []segment, size, slice int64, missing map[string]bool) (int64, bool) {
	// Prefer the first present part. It is the last only if nothing else is.
	var lost []int64
	pick := -1
	for i, s := range segments {
		if missing[s.ID] {
			lost = append(lost, int64(s.Number))
		} else if pick < 0 {
			pick = i
		}
	}
	count := int64(len(segments))
	if len(lost) == 0 {
		return 0, true
	}
	if pick < 0 {
		return (size-1)/slice + 1, true
	}
	if size > count*maxArticle {
		return 0, false
	}
	m, _, err := article(ctx, c, segments[pick], nil, nil)
	if err != nil || m.FileSize != size {
		return 0, false
	}
	// Posters use one part size for all but the last part.
	part, k := m.PartSize, int64(segments[pick].Number)
	if k == count {
		if m.PartBegin%(count-1) != 0 || m.PartBegin+m.PartSize != size {
			return 0, false
		}
		part = m.PartBegin / (count - 1)
	} else if m.PartBegin != (k-1)*part {
		return 0, false
	}
	if part <= 0 || (size-1)/part+1 != count {
		return 0, false
	}
	var slices, next int64
	for _, k := range lost {
		first, last := max((k-1)*part/slice, next), (min(k*part, size)-1)/slice
		if first <= last {
			slices, next = slices+last-first+1, last+1
		}
	}
	return slices, true
}

// fetchFile downloads a small file whose articles all exist.
func fetchFile(ctx context.Context, c *nntppool.Client, segments []segment, missing map[string]bool) ([]byte, error) {
	var data []byte
	var size int64
	for _, s := range segments {
		if missing[s.ID] {
			return nil, errCoverage
		}
		m, part, err := article(ctx, c, s, nil, nil)
		if err != nil {
			return nil, err
		}
		if m.FileSize > maxArticle || size != 0 && m.FileSize != size || m.PartBegin != int64(len(data)) || m.PartSize > m.FileSize-m.PartBegin {
			return nil, errCoverage
		}
		size = m.FileSize
		data = append(data, part...)
	}
	if int64(len(data)) != size {
		return nil, errCoverage
	}
	return data, nil
}
