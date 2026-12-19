// Copyright 2015, David Howden
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package tag

import (
	"strconv"
	"strings"
	"time"
)

type frameNames map[string][2]string

func (f frameNames) Name(s string, fm Format) string {
	l, ok := f[s]
	if !ok {
		return ""
	}

	switch fm {
	case ID3v2_2:
		return l[0]
	case ID3v2_3:
		return l[1]
	case ID3v2_4:
		if s == "year" {
			return "TDRC"
		}
		return l[1]
	}
	return ""
}

var frames = frameNames(map[string][2]string{
	"title":        {"TT2", "TIT2"},
	"artist":       {"TP1", "TPE1"},
	"album":        {"TAL", "TALB"},
	"album_artist": {"TP2", "TPE2"},
	"composer":     {"TCM", "TCOM"},
	"year":         {"TYE", "TYER"},
	"track":        {"TRK", "TRCK"},
	"disc":         {"TPA", "TPOS"},
	"genre":        {"TCO", "TCON"},
	"picture":      {"PIC", "APIC"},
	"lyrics":       {"", "USLT"},
	"comment":      {"COM", "COMM"},
})

// metadataID3v2 is the implementation of Metadata used for ID3v2 tags.
type metadataID3v2 struct {
	header *id3v2Header
	frames map[string]interface{}
}

func (m metadataID3v2) getString(k string) string {
	v, ok := m.frames[k]
	if !ok {
		return ""
	}
	return v.(string)
}

func (m metadataID3v2) Format() Format              { return m.header.Version }
func (m metadataID3v2) FileType() FileType          { return MP3 }
func (m metadataID3v2) Raw() map[string]interface{} { return m.frames }

func (m metadataID3v2) Title() string {
	return m.getString(frames.Name("title", m.Format()))
}

func (m metadataID3v2) Artist() string {
	if arts := m.Artists(); len(arts) > 0 {
		return arts[0]
	}
	return m.getString(frames.Name("artist", m.Format()))
}

func (m metadataID3v2) Album() string {
	return m.getString(frames.Name("album", m.Format()))
}

func (m metadataID3v2) AlbumArtist() string {
	return m.getString(frames.Name("album_artist", m.Format()))
}

func (m metadataID3v2) Composer() string {
	return m.getString(frames.Name("composer", m.Format()))
}

func (m metadataID3v2) Genre() string {
	return id3v2genre(m.getString(frames.Name("genre", m.Format())))
}

func (m metadataID3v2) Year() int {
	stringYear := m.getString(frames.Name("year", m.Format()))

	if year, err := strconv.Atoi(stringYear); err == nil {
		return year
	}

	date, err := time.Parse(time.DateOnly, stringYear)
	if err != nil {
		return 0
	}

	return date.Year()
}

func parseXofN(s string) (x, n int) {
	xn := strings.Split(s, "/")
	if len(xn) != 2 {
		x, _ = strconv.Atoi(s)
		return x, 0
	}
	x, _ = strconv.Atoi(strings.TrimSpace(xn[0]))
	n, _ = strconv.Atoi(strings.TrimSpace(xn[1]))
	return x, n
}

func (m metadataID3v2) Track() (int, int) {
	return parseXofN(m.getString(frames.Name("track", m.Format())))
}

func (m metadataID3v2) Disc() (int, int) {
	return parseXofN(m.getString(frames.Name("disc", m.Format())))
}

func (m metadataID3v2) Lyrics() string {
	t, ok := m.frames[frames.Name("lyrics", m.Format())]
	if !ok {
		return ""
	}
	return t.(*Comm).Text
}

func (m metadataID3v2) Comment() string {
	t, ok := m.frames[frames.Name("comment", m.Format())]
	if !ok {
		return ""
	}
	// id3v23 has Text, id3v24 has Description
	if t.(*Comm).Description == "" {
		return trimString(t.(*Comm).Text)
	}
	return trimString(t.(*Comm).Description)
}

func (m metadataID3v2) Picture() *Picture {
	v, ok := m.frames[frames.Name("picture", m.Format())]
	if !ok {
		return nil
	}
	return v.(*Picture)
}

func (m metadataID3v2) Date() string {
	y := strings.TrimSpace(m.getString(frames.Name("year", m.Format())))
	if m.Format() == ID3v2_3 && len(y) == 4 {
		if tdat := strings.TrimSpace(m.getString("TDAT")); len(tdat) == 4 {
			// ID3v2.3 TDAT encodes day and month as DDMM.
			dd, mm := tdat[:2], tdat[2:4]
			if dd >= "01" && dd <= "31" && mm >= "01" && mm <= "12" {
				return y + "-" + mm + "-" + dd
			}
		}
	}
	return y
}

func (m metadataID3v2) Artists() []string {
	key := frames.Name("artist", m.Format())
	if key == "" {
		return nil
	}
	return m.Values(key)
}

func (m metadataID3v2) Pictures() []*Picture {
	key := frames.Name("picture", m.Format())
	if key == "" {
		return nil
	}
	var out []*Picture
	if p, ok := m.frames[key].(*Picture); ok && p != nil {
		out = append(out, p)
	}
	for i := 0; ; i++ {
		raw, ok := m.frames[key+"_"+strconv.Itoa(i)]
		if !ok {
			break
		}
		if p, ok := raw.(*Picture); ok && p != nil {
			out = append(out, p)
		}
	}
	return out
}

func (m metadataID3v2) Values(key string) []string {
	var out []string
	appendParts := func(v interface{}) {
		switch x := v.(type) {
		case string:
			for _, part := range strings.Split(x, "\x00") {
				if part != "" {
					out = append(out, part)
				}
			}
		case *Comm:
			if x != nil && x.Text != "" {
				out = append(out, x.Text)
			}
		}
	}
	if v, ok := m.frames[key]; ok {
		appendParts(v)
	}
	for i := 0; ; i++ {
		v, ok := m.frames[key+"_"+strconv.Itoa(i)]
		if !ok {
			break
		}
		appendParts(v)
	}
	if len(out) == 0 {
		// Search TXXX / TXX frames matching key case-insensitively.
		for _, base := range []string{"TXXX", "TXX"} {
			if c, ok := m.frames[base].(*Comm); ok && c != nil && strings.EqualFold(c.Description, key) {
				appendParts(c.Text)
			}
			for i := 0; ; i++ {
				v, ok := m.frames[base+"_"+strconv.Itoa(i)]
				if !ok {
					break
				}
				if c, ok := v.(*Comm); ok && c != nil && strings.EqualFold(c.Description, key) {
					appendParts(c.Text)
				}
			}
		}
	}
	if len(out) == 0 && strings.EqualFold(key, "ISRC") {
		if v, ok := m.frames["TSRC"]; ok {
			appendParts(v)
		}
	}
	return out
}
