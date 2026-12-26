package main

import (
	"bytes"
	"cmp"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/text/encoding/htmlindex"
)

// ponytail: keep one bounded document in memory. Stream larger NZBs if needed.
const maxNZBSize = 32 << 20

var errNZBSize = fmt.Errorf("NZB exceeds %d MiB", maxNZBSize>>20)

type nzb struct {
	XMLName xml.Name `xml:"nzb"`
	Meta    []struct {
		Type  string `xml:"type,attr"`
		Value string `xml:",chardata"`
	} `xml:"head>meta"`
	Files []struct {
		Subject string `xml:"subject,attr"`
		// Date is the Unix posting time, which server retention compares. A
		// malformed one is ignored rather than refusing the NZB.
		Date     string    `xml:"date,attr"`
		Segments []segment `xml:"segments>segment"`
	} `xml:"file"`

	Bytes    int64 `xml:"-"`
	Articles int   `xml:"-"`
}

type segment struct {
	Number int    `xml:"number,attr"`
	Bytes  int64  `xml:"bytes,attr"`
	ID     string `xml:",chardata"`
	// Date copies the file's posting time onto each article.
	Date int64 `xml:"-"`
}

// nzbCharset decodes the encoding an NZB declares. EasyNews and some indexers
// send ISO-8859-1, and SABnzbd takes any encoding its XML parser knows.
func nzbCharset(label string, r io.Reader) (io.Reader, error) {
	enc, err := htmlindex.Get(label)
	if err != nil {
		return nil, err
	}
	return enc.NewDecoder().Reader(r), nil
}

// Decode exactly one document. xml.Unmarshal accepts trailing documents.
func parseNZB(data []byte) (*nzb, error) {
	if len(data) > maxNZBSize {
		return nil, errNZBSize
	}
	d := xml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	d.CharsetReader = nzbCharset
	var n nzb
	for {
		token, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, errors.New("malformed NZB XML")
		}
		switch t := token.(type) {
		case xml.StartElement:
			if n.XMLName.Local != "" || d.DecodeElement(&n, &t) != nil {
				return nil, errors.New("expected one valid NZB document")
			}
		case xml.CharData:
			if len(bytes.TrimSpace(t)) != 0 {
				return nil, errors.New("unexpected text outside NZB")
			}
		}
	}
	if len(n.Files) == 0 {
		return nil, errors.New("NZB contains no files")
	}
	if len(n.Files) > maxEntries {
		return nil, errors.New("NZB file count exceeds limit")
	}
	for i, f := range n.Files {
		if len(f.Segments) == 0 {
			return nil, fmt.Errorf("file %d has no segments", i+1)
		}
		slices.SortFunc(f.Segments, func(a, b segment) int { return cmp.Compare(a.Number, b.Number) })
		date, err := strconv.ParseInt(strings.TrimSpace(f.Date), 10, 64)
		if err != nil || date < 0 {
			date = 0
		}
		for j := range f.Segments {
			s := &f.Segments[j]
			if s.Number != j+1 {
				return nil, fmt.Errorf("file %d has missing or duplicate segment numbers", i+1)
			}
			if s.Bytes <= 0 || s.Bytes > math.MaxInt64-n.Bytes {
				return nil, fmt.Errorf("file %d segment %d has invalid size", i+1, s.Number)
			}
			s.ID = strings.TrimSpace(s.ID)
			if !validArticleID(s.ID) {
				return nil, fmt.Errorf("file %d segment %d has invalid article ID", i+1, s.Number)
			}
			s.Date = date
			n.Bytes += s.Bytes
			n.Articles++
		}
	}
	return &n, nil
}

// NNTP message IDs are printable ASCII, at most 250 bytes including < >.
// NZBs store the contents without the brackets.
func validArticleID(id string) bool {
	if len(id) == 0 || len(id) > 248 {
		return false
	}
	for i := range len(id) {
		if id[i] < '!' || id[i] > '~' || id[i] == '<' || id[i] == '>' {
			return false
		}
	}
	return true
}
