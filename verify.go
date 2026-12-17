package main

import (
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func (p *processing) digest(f payload) ([16]byte, error) {
	h := md5.New() // PAR2 FileDesc specifies MD5.
	_, err := io.CopyN(h, checkedReader{p.ctx, io.NewSectionReader(f.file, 0, f.size)}, f.size)
	return [16]byte(h.Sum(nil)), err
}

func (p *processing) verify() error {
	var indexes []payload
	for _, f := range p.inputs {
		if strings.HasSuffix(strings.ToLower(f.name), ".par2") && !volumeName.MatchString(f.name) {
			indexes = append(indexes, f)
		}
	}
	if len(indexes) == 0 {
		for _, f := range p.inputs {
			if volumeName.MatchString(f.name) {
				return errors.New("missing PAR2 index, verification unresolved")
			}
		}
		return nil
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
	var mounted []payload
	var extras []string
	var keep []payload

	// Match intact obfuscated inputs by size and whole-file digest. Damaged
	// members are read-only extra sources, never in-place repair targets.
	for i, f := range p.inputs {
		if strings.HasSuffix(strings.ToLower(f.name), ".par2") {
			mounted = append(mounted, f)
			keep = append(keep, f)
			continue
		}
		matched := ""
		if sizes[f.size] {
			sum, err := p.digest(f)
			if err != nil {
				return err
			}
			for _, name := range byHash[sum] {
				if expected[name].size == f.size {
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
	args := append([]string{"v", "-q", "-q", "-m128", "-t2", "-B/work", "--", index.name}, extras...)
	tool := findTool("par2cmdline-turbo", "par2", "par2cmdline")
	_, code, err := p.tool(tool, args, mounted, "", io.Discard, 0)
	if err != nil {
		return err
	}
	if code == 2 {
		return failure{"PAR2 repair impossible: not enough usable recovery blocks"}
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
		return failure{"PAR2 repair impossible: not enough usable recovery blocks"}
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
