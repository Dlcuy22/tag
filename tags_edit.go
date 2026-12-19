package tag

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// WriteMode controls how Tags combine with existing metadata in an audio file.
type WriteMode uint8

const (
	// WriteMerge preserves existing fields and fills only missing metadata or artwork.
	WriteMerge WriteMode = iota
	// WriteReplace overwrites supplied fields while preserving unrelated custom frames/atoms.
	WriteReplace
	// WriteOverwrite replaces container metadata blocks strictly with the supplied Tags.
	WriteOverwrite
)

// WriteOptions configures metadata writing behavior.
type WriteOptions struct {
	Mode WriteMode
}

// Tags holds editable metadata fields and embedded artwork for audio containers.
type Tags struct {
	Title       string
	Artist      string
	Artists     []string
	Album       string
	AlbumArtist string
	Composer    string
	Genre       string
	Year        int
	Date        string
	Track       int
	TrackTotal  int
	Disc        int
	DiscTotal   int
	Comment     string
	Lyrics      string
	Picture     *Picture
	Pictures    []*Picture
	Extra       map[string][]string
}

// TagsFromMetadata converts any Metadata implementation into an editable Tags value.
func TagsFromMetadata(m Metadata) Tags {
	if m == nil {
		return Tags{}
	}
	trk, trkTotal := m.Track()
	disc, discTotal := m.Disc()
	out := Tags{
		Title:       m.Title(),
		Artist:      m.Artist(),
		Album:       m.Album(),
		AlbumArtist: m.AlbumArtist(),
		Composer:    m.Composer(),
		Genre:       m.Genre(),
		Year:        m.Year(),
		Track:       trk,
		TrackTotal:  trkTotal,
		Disc:        disc,
		DiscTotal:   discTotal,
		Comment:     m.Comment(),
		Lyrics:      m.Lyrics(),
		Picture:     m.Picture(),
	}
	if ext, ok := m.(ExtendedMetadata); ok {
		out.Date = ext.Date()
		out.Artists = ext.Artists()
		out.Pictures = ext.Pictures()
		if len(out.Artists) > 0 && out.Artist == "" {
			out.Artist = out.Artists[0]
		}
		if len(out.Pictures) > 0 && out.Picture == nil {
			out.Picture = out.Pictures[0]
		}
	}
	if out.Artist != "" && len(out.Artists) == 0 {
		out.Artists = []string{out.Artist}
	}
	if out.Picture != nil && len(out.Pictures) == 0 {
		out.Pictures = []*Picture{out.Picture}
	}
	if out.Date == "" && out.Year > 0 {
		out.Date = strconv.Itoa(out.Year)
	}

	return out
}

// ReadTags reads container metadata from r into a Tags struct.
func ReadTags(r io.ReadSeeker) (Tags, error) {
	m, err := ReadFrom(r)
	if err != nil {
		return Tags{}, err
	}

	return TagsFromMetadata(m), nil
}

// ReadFileTags opens path and parses its embedded tags and artwork.
func ReadFileTags(path string) (Tags, error) {
	f, err := os.Open(path)
	if err != nil {
		return Tags{}, err
	}
	defer f.Close()

	return ReadTags(f)
}

// Write copies the audio stream from r to w while updating embedded metadata.
func Write(r io.ReadSeeker, w io.Writer, tags Tags, opts ...WriteOptions) error {
	if r == nil || w == nil {
		return errors.New("tag: nil reader or writer")
	}
	mode := WriteMerge
	if len(opts) > 0 {
		mode = opts[0].Mode
	}

	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return err
	}
	var hdr [12]byte
	n, err := io.ReadFull(r, hdr[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return err
	}
	if _, serr := r.Seek(0, io.SeekStart); serr != nil {
		return serr
	}

	b := hdr[:n]
	switch {
	case len(b) >= 4 && string(b[:4]) == "fLaC":
		return writeFLACTags(r, w, tags, mode)
	case len(b) >= 4 && string(b[:4]) == "OggS":
		return writeOggTags(r, w, tags, mode)
	case len(b) >= 8 && string(b[4:8]) == "ftyp":
		return writeMP4Tags(r, w, tags, mode)
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WAVE":
		return writeWAVTags(r, w, tags, mode)
	case len(b) >= 3 && string(b[:3]) == "ID3":
		return writeMP3Tags(r, w, tags, mode)
	case looksLikeMP3Sync(b):
		return writeMP3Tags(r, w, tags, mode)
	default:
		return errors.New("tag: unsupported format for writing")
	}
}

// WriteFile updates embedded tags from srcPath into dstPath atomically.
func WriteFile(srcPath, dstPath string, tags Tags, opts ...WriteOptions) error {
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()

	dir := filepath.Dir(dstPath)
	tmp, err := os.CreateTemp(dir, ".tag-write-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := tmpName
	defer func() {
		if cleanup != "" {
			_ = os.Remove(cleanup)
		}
	}()

	if err := Write(in, tmp, tags, opts...); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = in.Close()
	if err := os.Rename(tmpName, dstPath); err != nil {
		return err
	}
	cleanup = ""

	return nil
}

func looksLikeMP3Sync(b []byte) bool {
	return len(b) >= 2 && b[0] == 0xFF && (b[1]&0xE0) == 0xE0
}

func effectiveArtists(t Tags) []string {
	var out []string
	seen := make(map[string]struct{})
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	add(t.Artist)
	for _, a := range t.Artists {
		add(a)
	}

	return out
}

func effectivePictures(t Tags) []*Picture {
	var out []*Picture
	if t.Picture != nil && len(t.Picture.Data) > 0 {
		out = append(out, normalizedPicture(t.Picture))
	}
	for _, p := range t.Pictures {
		if p == nil || len(p.Data) == 0 {
			continue
		}
		if t.Picture != nil && p == t.Picture {
			continue
		}
		out = append(out, normalizedPicture(p))
	}

	return out
}

func normalizedPicture(p *Picture) *Picture {
	cp := *p
	cp.MIMEType = normalizeImageMIME(cp.Data, cp.MIMEType)
	if cp.Ext == "" {
		if cp.MIMEType == "image/png" {
			cp.Ext = "png"
		} else {
			cp.Ext = "jpg"
		}
	}
	if cp.Type == "" {
		cp.Type = "Cover (front)"
	}

	return &cp
}

func normalizeImageMIME(data []byte, mime string) string {
	m := strings.ToLower(strings.TrimSpace(mime))
	if m == "image/png" || m == "image/jpeg" {
		return m
	}
	if http.DetectContentType(data) == "image/png" {
		return "image/png"
	}

	return "image/jpeg"
}

func effectiveDate(t Tags) string {
	if s := strings.TrimSpace(t.Date); s != "" {
		return s
	}
	if t.Year > 0 {
		return strconv.Itoa(t.Year)
	}

	return ""
}

func effectiveYear(t Tags) int {
	if t.Year > 0 {
		return t.Year
	}
	if len(t.Date) >= 4 {
		if y, err := strconv.Atoi(t.Date[:4]); err == nil && y > 0 {
			return y
		}
	}

	return 0
}

func mergeTagsForMode(existing, incoming Tags, mode WriteMode) Tags {
	switch mode {
	case WriteOverwrite:
		return incoming
	case WriteReplace:
		out := existing
		if v := strings.TrimSpace(incoming.Title); v != "" {
			out.Title = v
		}
		if artists := effectiveArtists(incoming); len(artists) > 0 {
			out.Artist = artists[0]
			out.Artists = artists
		}
		if v := strings.TrimSpace(incoming.Album); v != "" {
			out.Album = v
		}
		if v := strings.TrimSpace(incoming.AlbumArtist); v != "" {
			out.AlbumArtist = v
		}
		if v := strings.TrimSpace(incoming.Composer); v != "" {
			out.Composer = v
		}
		if v := strings.TrimSpace(incoming.Genre); v != "" {
			out.Genre = v
		}
		if d := effectiveDate(incoming); d != "" {
			out.Date = d
			out.Year = effectiveYear(incoming)
		}
		if incoming.Track > 0 {
			out.Track = incoming.Track
			if incoming.TrackTotal > 0 {
				out.TrackTotal = incoming.TrackTotal
			}
		} else if incoming.TrackTotal > 0 {
			out.TrackTotal = incoming.TrackTotal
		}
		if incoming.Disc > 0 {
			out.Disc = incoming.Disc
			if incoming.DiscTotal > 0 {
				out.DiscTotal = incoming.DiscTotal
			}
		} else if incoming.DiscTotal > 0 {
			out.DiscTotal = incoming.DiscTotal
		}
		if v := strings.TrimSpace(incoming.Comment); v != "" {
			out.Comment = v
		}
		if v := strings.TrimSpace(incoming.Lyrics); v != "" {
			out.Lyrics = v
		}
		if pics := effectivePictures(incoming); len(pics) > 0 {
			out.Picture = pics[0]
			out.Pictures = pics
		}
		for k, vals := range incoming.Extra {
			if out.Extra == nil {
				out.Extra = make(map[string][]string)
			}
			out.Extra[k] = append([]string(nil), vals...)
		}
		return out
	default: // WriteMerge
		out := existing
		if out.Title == "" {
			out.Title = strings.TrimSpace(incoming.Title)
		}
		if len(effectiveArtists(out)) == 0 {
			if artists := effectiveArtists(incoming); len(artists) > 0 {
				out.Artist = artists[0]
				out.Artists = artists
			}
		}
		if out.Album == "" {
			out.Album = strings.TrimSpace(incoming.Album)
		}
		if out.AlbumArtist == "" {
			out.AlbumArtist = strings.TrimSpace(incoming.AlbumArtist)
		}
		if out.Composer == "" {
			out.Composer = strings.TrimSpace(incoming.Composer)
		}
		if out.Genre == "" {
			out.Genre = strings.TrimSpace(incoming.Genre)
		}
		if effectiveDate(out) == "" {
			out.Date = effectiveDate(incoming)
			out.Year = effectiveYear(incoming)
		}
		if out.Track == 0 && incoming.Track > 0 {
			out.Track = incoming.Track
		}
		if out.TrackTotal == 0 && incoming.TrackTotal > 0 {
			out.TrackTotal = incoming.TrackTotal
		}
		if out.Disc == 0 && incoming.Disc > 0 {
			out.Disc = incoming.Disc
		}
		if out.DiscTotal == 0 && incoming.DiscTotal > 0 {
			out.DiscTotal = incoming.DiscTotal
		}
		if out.Comment == "" {
			out.Comment = strings.TrimSpace(incoming.Comment)
		}
		if out.Lyrics == "" {
			out.Lyrics = strings.TrimSpace(incoming.Lyrics)
		}
		if len(effectivePictures(out)) == 0 {
			if pics := effectivePictures(incoming); len(pics) > 0 {
				out.Picture = pics[0]
				out.Pictures = pics
			}
		}
		for k, vals := range incoming.Extra {
			if out.Extra == nil {
				out.Extra = make(map[string][]string)
			}
			if len(out.Extra[k]) == 0 {
				out.Extra[k] = append([]string(nil), vals...)
			}
		}
		return out
	}
}

func formatXofN(x, n int) string {
	if x <= 0 {
		return ""
	}
	if n > 0 {
		return fmt.Sprintf("%d/%d", x, n)
	}

	return strconv.Itoa(x)
}

func be16Bytes(v uint16) []byte {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], v)
	return b[:]
}

func be32Bytes(v uint32) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return b[:]
}

var _ = bytes.Compare
