package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var archiveName = regexp.MustCompile(`(?i)\.(rar|r\d\d|7z|zip|tar|gz|bz2|xz|7z\.\d{3}|zip\.\d{3})$`)
var continuation = regexp.MustCompile(`(?i)\.(?:part(\d+)\.rar|r\d\d|(?:7z|zip)\.(\d{3}))$`)

type member struct {
	name      string
	size      int64
	encrypted bool
}

func members(list string, rar bool) ([]member, error) {
	var result []member
	var split bool
	var total int64
	count := 0
	for _, record := range strings.Split(strings.ReplaceAll(list, "\r\n", "\n"), "\n\n") {
		if rar && !strings.HasPrefix(strings.TrimSpace(record), "Name: ") {
			continue
		}
		fields := map[string]string{}
		for _, line := range strings.Split(record, "\n") {
			if line == "" || strings.HasPrefix(line, "Enter password") {
				continue
			}
			sep := " = "
			if rar {
				sep = ": "
				line = strings.TrimLeft(line, " ")
			}
			k, v, ok := strings.Cut(line, sep)
			if !ok {
				return nil, failure{"malformed archive listing"}
			}
			if _, dup := fields[k]; dup {
				return nil, failure{"ambiguous archive listing"}
			}
			fields[k] = v
		}
		name := fields["Path"]
		folder := fields["Folder"] == "+" || strings.HasPrefix(fields["Attributes"], "D")
		if rar {
			name = fields["Name"]
			if name == "" {
				continue
			}
			// RAR5 quick-open and recovery records describe the archive, not output files.
			if fields["Type"] == "Service" && (name == "QO" || name == "RR") {
				continue
			}
			folder = fields["Type"] == "Directory"
			if !folder && fields["Type"] != "File" {
				return nil, failure{"archive links or special files forbidden"}
			}
		}
		if len(fields) == 0 {
			continue
		}
		count++
		if count > maxEntries {
			return nil, failure{"archive file count limit exceeded"}
		}
		name = strings.ReplaceAll(name, "\\", "/")
		name = strings.TrimSuffix(name, "/")
		components := strings.Split(name, "/")
		if len(components) > 32 {
			return nil, failure{"archive path nesting limit exceeded"}
		}
		for _, component := range components {
			if !validName(component) || strings.ContainsAny(component, "*?") {
				return nil, failure{"unsafe archive path"}
			}
		}
		if fields["Symbolic Link"] != "" || fields["Hard Link"] != "" || fields["Alternate Stream"] == "+" || fields["Anti"] == "+" {
			return nil, failure{"archive links or special files forbidden"}
		}
		for _, attr := range strings.Fields(fields["Attributes"]) {
			if (len(attr) >= 10 && attr[0] != '-' && attr[0] != 'd') || (len(attr) < 10 && strings.ContainsRune(attr, 'L')) {
				return nil, failure{"archive links or special files forbidden"}
			}
		}
		for _, attr := range strings.Fields(fields["Mode"]) {
			if len(attr) >= 10 && attr[0] != '-' && attr[0] != 'd' {
				return nil, failure{"archive links or special files forbidden"}
			}
		}
		if folder {
			continue
		}
		size, err := strconv.ParseInt(fields["Size"], 10, 64)
		if err != nil || size < 0 {
			return nil, failure{"archive expansion limit exceeded"}
		}
		if rar {
			// With -v, each volume repeats the full size of a split file.
			ratio := fields["Ratio"]
			continuation := ratio == "<->" || ratio == "<--"
			if continuation != split {
				return nil, failure{"incomplete RAR volume sequence"}
			}
			split = ratio == "-->" || ratio == "<->"
			if continuation {
				prev := result[len(result)-1]
				if prev.name != name || prev.size != size {
					return nil, failure{"inconsistent RAR volume metadata"}
				}
				continue
			}
		}
		if size > maxExpanded-total {
			return nil, failure{"archive expansion limit exceeded"}
		}
		total += size
		result = append(result, member{name, size, fields["Encrypted"] == "+" || strings.Contains(strings.ToLower(fields["Flags"]), "encrypted")})
	}
	if split {
		return nil, failure{"incomplete RAR volume sequence"}
	}
	if len(result) == 0 {
		return nil, failure{"empty archive"}
	}
	return result, nil
}

// unlock tries each saved password with check and keeps the first it accepts.
func (p *processing) unlock(check func(pw string) (bool, error)) (bool, error) {
	return p.unlockFrom(p.passwords, check)
}

func (p *processing) unlockFrom(candidates []string, check func(pw string) (bool, error)) (bool, error) {
	for _, pw := range candidates {
		ok, err := check(pw)
		if err != nil || ok {
			if ok {
				p.password = pw
			}
			return ok, err
		}
	}
	return false, nil
}

func (p *processing) unpack(files []payload, depth int) ([]payload, error) {
	seen := map[string]bool{}
	for _, f := range files {
		if seen[f.name] {
			return nil, failure{"duplicate input filename"}
		}
		seen[f.name] = true
	}
	result := append([]payload(nil), files...)
	for _, archive := range files {
		if !archiveName.MatchString(archive.name) {
			continue
		}
		if m := continuation.FindStringSubmatch(archive.name); m != nil && strings.TrimLeft(m[1]+m[2], "0") != "1" {
			continue
		}
		if depth >= maxDepth {
			return nil, failure{"nested archive limit exceeded"}
		}
		rar := strings.EqualFold(path.Ext(archive.name), ".rar")
		tool := findTool("unrar")
		if !rar || tool == "" {
			rar = false
			tool = findTool("7zz", "7z", "7za")
		}
		input := p.password + "\n"
		list := []string{"l", "-slt", "-ba", "-bd", "--", archive.name}
		extract := []string{"x", "-so", "-spd", "-bd", "-y", "--", archive.name}
		if rar {
			list = []string{"lt", "-v", "-cfg-", "-c-", "-@-", archive.name}
			extract = []string{"p", "-inul", "-cfg-", "-@-", archive.name}
		}
		var buf bytes.Buffer
		// The tool runner reports a refused password as errPassword.
		listing := func(input string) (int, error) {
			buf.Reset()
			if p.extract != nil {
				defer func(at time.Time) { p.extract.list += time.Since(at) }(time.Now())
			}
			_, code, err := p.tool(tool, list, files, input, &limitedOutput{w: &buf, left: 8 << 20}, 0)
			if errors.Is(err, errPassword) {
				return 11, nil
			}
			return code, err
		}
		code, err := listing(input)
		if err != nil {
			return nil, err
		}
		if code != 0 && (code == 11 || strings.Contains(strings.ToLower(buf.String()), "password")) {
			// Encrypted headers: a saved password that lists the archive opens it.
			ok, err := p.unlock(func(pw string) (bool, error) {
				code, err := listing(pw + "\n")
				return code == 0, err
			})
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, errPassword
			}
			input, code = p.password+"\n", 0
		}
		if code != 0 {
			return nil, failure{"archive listing failed, damaged or unsupported archive"}
		}
		entries, err := members(buf.String(), rar)
		if err != nil {
			return nil, err
		}
		var total int64
		if len(entries) > maxEntries-p.count {
			return nil, failure{"archive file count limit exceeded"}
		}
		var locked *member
		for i, entry := range entries {
			if entry.encrypted && (locked == nil || entry.size < locked.size) {
				locked = &entries[i]
			}
			total = capped(total, p.round(entry.size))
		}
		if locked != nil && len(p.passwords) > 0 {
			// Encrypted contents: test the smallest member with each password.
			test := []string{"t", "-bd", "-y", "--", archive.name, locked.name}
			if rar {
				test = []string{"t", "-inul", "-cfg-", "-@-", archive.name, locked.name}
			}
			candidates := p.passwords
			if p.password != "" {
				candidates = append([]string{p.password}, candidates...)
			}
			ok, err := p.unlockFrom(candidates, func(pw string) (bool, error) {
				_, code, err := p.tool(tool, test, files, pw+"\n", io.Discard, 0)
				if errors.Is(err, errPassword) {
					return false, nil
				}
				return code == 0, err
			})
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, errPassword
			}
			input = p.password + "\n"
		} else if locked != nil && p.password == "" {
			return nil, errPassword
		}
		if total > maxExpanded-p.expanded {
			return nil, failure{"archive expansion limit exceeded"}
		}
		p.remaining = total
		p.copyBytes = capped(p.copyBytes, total)
		if err = p.budget("extracting", total, p.copyBytes); err != nil {
			return nil, err
		}
		var children []payload
		for _, entry := range entries {
			// Flatten validated member paths. classify refuses basename collisions.
			child, err := p.store(path.Base(entry.name), entry.size, "extracting", func(dst *os.File) error {
				stream := &limitedOutput{w: dst, left: entry.size, timing: p.extract}
				_, code, err := p.tool(tool, append(extract, entry.name), files, input, stream, 0)
				if err != nil {
					return err
				}
				if code == 11 || code != 0 && entry.encrypted {
					return errPassword
				}
				if code != 0 || stream.left != 0 {
					return failure{"archive extraction failed or member size mismatch"}
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
			children = append(children, child)
		}
		nested, err := p.unpack(children, depth+1)
		if err != nil {
			return nil, err
		}
		result = append(result, nested...)
	}
	return result, nil
}
