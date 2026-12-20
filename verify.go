package main

import (
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

func digestFile(ctx context.Context, f payload, buf []byte) ([16]byte, error) {
	h := md5.New() // PAR2 FileDesc specifies MD5.
	n, err := io.CopyBuffer(h, checkedReader{ctx, io.NewSectionReader(f.file, 0, f.size)}, buf)
	if err == nil && n != f.size {
		err = io.ErrUnexpectedEOF
	}
	return [16]byte(h.Sum(nil)), err
}

func (p *processing) digest(f payload) ([16]byte, error) {
	return digestFile(p.ctx, f, make([]byte, 128<<10))
}

func hasPAR2Magic(f *os.File, size int64) bool {
	if size < 64 || f == nil {
		return false
	}
	var magic [8]byte
	_, err := f.ReadAt(magic[:], 0)
	return err == nil && string(magic[:]) == "PAR2\x00PKT"
}

func isPAR2Content(f payload) ([16]byte, bool) {
	var id [16]byte
	if f.size < 64 || f.file == nil {
		return id, false
	}
	var header [64]byte
	if _, err := f.file.ReadAt(header[:], 0); err != nil || string(header[:8]) != "PAR2\x00PKT" {
		return id, false
	}
	return [16]byte(header[32:48]), true
}

// digestPayloads hashes non-PAR2 inputs whose sizes match a PAR2 set, reusing
// cached digests only when the verified file identity is identical.
func digestPayloads(ctx context.Context, files []payload, sizes map[int64]bool, cached map[string][16]byte) ([][16]byte, error) {
	sums := make([][16]byte, len(files))
	var todo []int
	for i, f := range files {
		if f.parity || strings.HasSuffix(strings.ToLower(f.name), ".par2") || !sizes[f.size] {
			continue
		}
		if cached != nil && f.identity != "" {
			if sum, ok := cached[f.identity]; ok {
				sums[i] = sum
				continue
			}
		}
		todo = append(todo, i)
	}
	if len(todo) == 0 {
		return sums, nil
	}
	workers := min(4, max(1, runtime.GOMAXPROCS(0)), len(todo))
	if workers == 1 {
		buf := make([]byte, 128<<10)
		for _, i := range todo {
			var err error
			if sums[i], err = digestFile(ctx, files[i], buf); err != nil {
				return nil, err
			}
		}
		return sums, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan int, len(todo))
	for _, i := range todo {
		jobs <- i
	}
	close(jobs)
	var firstErr error
	var errOnce sync.Once
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			buf := make([]byte, 128<<10)
			for i := range jobs {
				sum, err := digestFile(ctx, files[i], buf)
				if err != nil {
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					return
				}
				sums[i] = sum
			}
		})
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return sums, nil
}

func (p *processing) digestAll(sizes map[int64]bool) ([][16]byte, error) {
	return digestPayloads(p.ctx, p.inputs, sizes, p.digests)
}

// deferParity marks clearly-named PAR2 recovery volumes to skip until payload
// files prove whether repair is needed. Never defers when keeping parity,
// without a destination, without a separate PAR2 index, or when a volume is
// already on disk from a prior run.
func deferParity(n *nzb, parts []*part, keepParity, hasDest bool) []bool {
	if !hasDest || keepParity {
		return nil
	}
	seqIdx, seqVol := seqVolumeGroups(n)
	hasIndex := len(seqIdx) > 0
	if !hasIndex {
		for i, f := range n.Files {
			name := subjectName(f.Subject)
			if strings.HasSuffix(strings.ToLower(name), ".par2") && !volumeName.MatchString(name) && !seqVol[i] {
				hasIndex = true
				break
			}
		}
	}
	if !hasIndex {
		return nil
	}
	deferred := make([]bool, len(n.Files))
	count := 0
	for i, f := range n.Files {
		if parts[i].complete || parts[i].file != nil {
			continue
		}
		if volumeName.MatchString(subjectName(f.Subject)) || seqVol[i] {
			deferred[i] = true
			count++
		}
	}
	if count == 0 {
		return nil
	}
	return deferred
}

// parityUnneeded reports whether every downloaded PAR2 index parses cleanly
// and every file it describes matches a completed downloaded file by size and
// full-file MD5. Any uncertainty returns false so recovery volumes are fetched.
func (j download) parityUnneeded(ctx context.Context, dir *os.File, parts []*part) (bool, error) {
	if dir == nil {
		return false, nil
	}
	at := time.Now()
	defer func() {
		if j.timing != nil {
			j.timing.parityCheck += time.Since(at)
		}
	}()
	var indexes []*part
	indexIdx := map[int]bool{}
	for _, p := range parts {
		if p.file != nil && !p.complete {
			return false, nil
		}
		if !p.complete {
			continue
		}
		if strings.HasSuffix(strings.ToLower(p.name), ".par2") && !volumeName.MatchString(p.name) {
			indexes = append(indexes, p)
			indexIdx[p.idx] = true
			continue
		}
		if obfuscatedYEnc.MatchString(p.name) && p.size >= 64 && p.size <= maxArticle {
			f, err := openChild(dir, partName(p.idx), unix.O_RDONLY, 0)
			if err != nil {
				return false, err
			}
			isPar2 := hasPAR2Magic(f, p.size)
			f.Close()
			if isPar2 {
				indexes = append(indexes, p)
				indexIdx[p.idx] = true
			}
		}
	}
	if len(indexes) == 0 {
		return false, nil
	}
	type set struct {
		expected map[string]par2File
		byHash   map[[16]byte][]string
	}
	sets := make([]set, 0, len(indexes))
	sizes := map[int64]bool{}
	for _, idx := range indexes {
		if !validName(idx.name) || idx.size > maxArticle {
			return false, nil
		}
		f, err := openChild(dir, partName(idx.idx), unix.O_RDONLY, 0)
		if err != nil {
			return false, err
		}
		actual, _, err := fileIdentity(f)
		if err == nil && actual != idx.identity {
			err = errors.New("downloaded file changed before parity check")
		}
		data := make([]byte, idx.size)
		if err == nil {
			_, err = f.ReadAt(data, 0)
		}
		f.Close()
		if err != nil {
			return false, err
		}
		_, descs, _, err := parsePAR2(data)
		if err != nil || len(descs) > maxEntries {
			return false, nil
		}
		s := set{expected: make(map[string]par2File, len(descs)), byHash: make(map[[16]byte][]string, len(descs))}
		for _, desc := range descs {
			if !validName(desc.name) || desc.name == "inputs" || strings.HasSuffix(strings.ToLower(desc.name), ".par2") {
				return false, nil
			}
			if _, ok := s.expected[desc.name]; ok {
				return false, nil
			}
			s.expected[desc.name] = desc
			s.byHash[desc.digest] = append(s.byHash[desc.digest], desc.name)
			sizes[desc.size] = true
		}
		sets = append(sets, s)
	}
	var candidates []payload
	defer func() {
		for _, c := range candidates {
			c.file.Close()
		}
	}()
	for _, p := range parts {
		if !p.complete || indexIdx[p.idx] || strings.HasSuffix(strings.ToLower(p.name), ".par2") || !sizes[p.size] {
			continue
		}
		if !validName(p.name) {
			return false, nil
		}
		f, err := openChild(dir, partName(p.idx), unix.O_RDONLY, 0)
		if err != nil {
			return false, err
		}
		actual, _, err := fileIdentity(f)
		if err != nil || actual != p.identity {
			f.Close()
			if err != nil {
				return false, err
			}
			return false, errors.New("downloaded file changed before parity check")
		}
		candidates = append(candidates, payload{name: p.name, identity: actual, file: f, size: p.size})
	}
	sums, err := digestPayloads(ctx, candidates, sizes, j.digests)
	if err != nil {
		return false, err
	}
	if j.digests != nil {
		for i, c := range candidates {
			j.digests[c.identity] = sums[i]
		}
	}
	for _, s := range sets {
		for i, c := range candidates {
			matched := ""
			for _, name := range s.byHash[sums[i]] {
				if desc, ok := s.expected[name]; ok && desc.size == c.size {
					matched = name
					if name == c.name {
						break
					}
				}
			}
			if matched != "" {
				delete(s.expected, matched)
			}
		}
		if len(s.expected) != 0 {
			return false, nil
		}
	}
	return true, nil
}

func (p *processing) verify() error {
	var indexes []payload
	for _, f := range p.inputs {
		if strings.HasSuffix(strings.ToLower(f.name), ".par2") && !isPAR2VolumeName(f.name) && !f.partial && f.size <= maxArticle {
			indexes = append(indexes, f)
		}
	}
	if len(indexes) == 0 {
		// Posters may obfuscate each volume independently, or the primary
		// index may be damaged while an intact volume carries the metadata.
		// Use the packet set ID to select one index, then run par2.
		var set [16]byte
		var index payload
		for _, f := range p.inputs {
			vol := isPAR2VolumeName(f.name) || strings.HasSuffix(strings.ToLower(f.name), ".par2")
			id, par2 := isPAR2Content(f)
			if !vol && !par2 {
				continue
			}
			if !par2 {
				if f.partial {
					continue
				}
				return failure{"missing PAR2 index, verification unresolved"}
			}
			if index.file != nil && id != set {
				return errors.New("multiple PAR2 sets without indexes, verification unresolved")
			}
			if index.file == nil || index.partial || !f.partial && f.size < index.size {
				index, set = f, id
			}
		}
		if index.file == nil {
			return nil
		}
		if index.partial {
			return failure{"PAR2 repair impossible: missing intact PAR2 index"}
		}
		return p.verifySet(index)
	}
	for _, index := range indexes {
		if err := p.verifySet(index); err != nil {
			return err
		}
	}
	return nil
}

func (p *processing) verifySet(index payload) error {
	if index.size > maxArticle {
		return errors.New("PAR2 index exceeds 16 MiB")
	}
	data := make([]byte, index.size)
	if _, err := index.file.ReadAt(data, 0); err != nil {
		return err
	}
	_, descs, _, err := parsePAR2(data)
	if err != nil {
		return errors.New("invalid PAR2 index, coverage unresolved")
	}
	if len(descs) > maxEntries {
		return failure{"PAR2 file count limit exceeded"}
	}
	expected := map[string]par2File{}
	byHash := map[[16]byte][]string{}
	sizes := map[int64]bool{}
	for _, desc := range descs {
		if !validName(desc.name) || desc.name == "inputs" || strings.HasSuffix(strings.ToLower(desc.name), ".par2") {
			return failure{"unsafe PAR2 filename"}
		}
		if _, ok := expected[desc.name]; ok {
			return failure{"duplicate PAR2 filename"}
		}
		expected[desc.name] = desc
		byHash[desc.digest] = append(byHash[desc.digest], desc.name)
		sizes[desc.size] = true
	}
	indexSet, _ := isPAR2Content(index)
	for i := range p.inputs {
		if !p.inputs[i].parity {
			if strings.HasSuffix(strings.ToLower(p.inputs[i].name), ".par2") {
				p.inputs[i].parity = true
			} else if _, ok := isPAR2Content(p.inputs[i]); ok {
				p.inputs[i].parity = true
			}
		}
	}
	var mounted []payload
	var extras []string
	var keep []payload

	// Match intact obfuscated inputs by size and whole-file digest. Damaged
	// members are read-only extra sources, never in-place repair targets.
	sums, err := p.digestAll(sizes)
	if err != nil {
		return err
	}
	keptParity := map[string]bool{}
	mountedParity := map[string]bool{}
	indexName := index.name
	for i, f := range p.inputs {
		if f.parity {
			kept := f
			if !strings.HasSuffix(strings.ToLower(kept.name), ".par2") || keptParity[kept.name] {
				kept.name = fmt.Sprintf("par2-%08d.par2", i)
			}
			keptParity[kept.name] = true
			keep = append(keep, kept)
			if !strings.HasSuffix(strings.ToLower(f.name), ".par2") || mountedParity[f.name] {
				mountName := fmt.Sprintf("inputs/par2-%08d.par2", i)
				if f.identity == index.identity && f.name == index.name {
					indexName = mountName
				} else if id, ok := isPAR2Content(f); ok && id == indexSet {
					extras = append(extras, mountName)
				} else {
					continue
				}
				f.name = mountName
			}
			mountedParity[f.name] = true
			mounted = append(mounted, f)
			continue
		}
		matched := ""
		if sizes[f.size] {
			for _, name := range byHash[sums[i]] {
				if desc, ok := expected[name]; ok && desc.size == f.size {
					matched = name
					if name == f.name {
						break
					}
				}
			}
		}
		if matched != "" {
			f.partial = false
			f.name = matched
			delete(expected, matched)
			mounted = append(mounted, f)
			keep = append(keep, f)
			continue
		}
		if _, ok := expected[f.name]; !ok {
			keep = append(keep, f)
		}
		f.name = fmt.Sprintf("inputs/%08d", i)
		extras = append(extras, f.name)
		mounted = append(mounted, f)
	}
	args := append([]string{"v", "-q", "-q", "-m128", "-t2", "-B/work", "--", indexName}, extras...)
	tool := findTool("par2cmdline-turbo", "par2", "par2cmdline")
	_, code, err := p.tool(tool, args, mounted, "", io.Discard, 0)
	if err != nil {
		return err
	}
	if code == 2 {
		return failure{"PAR2 repair impossible: more is missing or damaged than the release's recovery blocks can rebuild"}
	}
	if code != 0 && code != 1 {
		return fmt.Errorf("PAR2 verification error %d", code)
	}
	if len(expected) == 0 {
		if code != 0 {
			return errors.New("PAR2 verification disagrees with file checksums")
		}
		p.inputs = keep
		return nil
	}
	var scratch int64
	for _, desc := range expected {
		scratch = capped(scratch, p.round(desc.size))
	}
	if scratch > maxExpanded-p.expanded {
		return failure{"repair expansion limit exceeded"}
	}
	// The private repair filesystem consumes memory until the parent
	// closes its descriptor. Leave at least half the available RAM free.
	info, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return err
	}
	_, line, _ := strings.Cut(string(info), "MemAvailable:")
	var kib int64
	if _, err = fmt.Sscan(line, &kib); err != nil || (scratch+(1<<20))/512 > kib {
		return errors.New("waiting for memory for private PAR2 repair")
	}
	p.remaining = scratch
	p.copyBytes = scratch
	if err = p.budget("repairing", scratch, scratch); err != nil {
		return err
	}
	args[0] = "r"
	dir, code, err := p.tool(tool, args, mounted, "", nil, scratch+1<<20)
	if err != nil {
		return err
	}
	if code == 2 {
		return failure{"PAR2 repair impossible: more is missing or damaged than the release's recovery blocks can rebuild"}
	}
	if code != 0 {
		return fmt.Errorf("PAR2 repair error %d", code)
	}
	defer dir.Close()
	for _, desc := range expected {
		src, err := openChild(dir, desc.name, unix.O_RDONLY, 0)
		if err != nil {
			return err
		}
		f, err := p.store(desc.name, desc.size, "repairing", func(dst *os.File) error {
			info, err := src.Stat()
			if err != nil || !info.Mode().IsRegular() || info.Size() != desc.size {
				return errors.New("unexpected PAR2 repair output")
			}
			_, err = io.CopyN(dst, checkedReader{p.ctx, src}, desc.size)
			return err
		})
		src.Close()
		if err != nil {
			return err
		}
		sum, err := p.digest(f)
		if err != nil || sum != desc.digest {
			return failure{"PAR2 repair checksum mismatch"}
		}
		keep = append(keep, f)
	}
	p.copyBytes = 0
	p.inputs = keep
	return nil
}
