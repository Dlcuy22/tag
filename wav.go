package tag

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
)

type riffChunk struct {
	id        string
	dataStart int64
	size      int64
}

type wavInfoEntry struct {
	id  string
	val string
}

type metadataWAV struct {
	id3  Metadata
	info map[string][]string
	raw  map[string]any
}

// ReadWAVTags reads ID3v2 ("id3 " / "ID3 ") and RIFF LIST/INFO metadata from a WAV stream.
func ReadWAVTags(r io.ReadSeeker) (Metadata, error) {
	chunks, err := scanWAVChunks(r)
	if err != nil {
		return nil, err
	}

	var (
		id3Meta Metadata
		info    = make(map[string][]string)
		raw     = make(map[string]any)
		found   bool
	)

	for _, ch := range chunks {
		switch {
		case strings.EqualFold(ch.id, "id3 ") && id3Meta == nil:
			if ch.size <= 0 {
				continue
			}
			buf := make([]byte, ch.size)
			if _, err := r.Seek(ch.dataStart, io.SeekStart); err != nil {
				return nil, err
			}
			if _, err := io.ReadFull(r, buf); err != nil {
				return nil, err
			}
			m, err := ReadID3v2Tags(bytes.NewReader(buf))
			if err == nil {
				id3Meta = m
				found = true
				for k, v := range m.Raw() {
					raw[k] = v
				}
			}
		case ch.id == "LIST" && ch.size >= 4:
			buf := make([]byte, ch.size)
			if _, err := r.Seek(ch.dataStart, io.SeekStart); err != nil {
				return nil, err
			}
			if _, err := io.ReadFull(r, buf); err != nil {
				return nil, err
			}
			if string(buf[:4]) != "INFO" {
				continue
			}
			entries := parseWAVInfoList(buf[4:])
			if len(entries) > 0 {
				found = true
			}
			for _, e := range entries {
				info[e.id] = append(info[e.id], e.val)
				if _, exists := raw[e.id]; !exists {
					raw[e.id] = e.val
				}
			}
		}
	}

	if !found {
		return nil, ErrNoTagsFound
	}

	return &metadataWAV{
		id3:  id3Meta,
		info: info,
		raw:  raw,
	}, nil
}

func writeWAVTags(r io.ReadSeeker, w io.Writer, tags Tags, mode WriteMode) error {
	existingTags, err := ReadTags(r)
	if err != nil && !errors.Is(err, ErrNoTagsFound) {
		return err
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return err
	}

	chunks, err := scanWAVChunks(r)
	if err != nil {
		return err
	}

	var (
		keepChunks  []riffChunk
		existingVer byte
		rawFrames   []id3RawFrame
		infoEntries []wavInfoEntry
	)

	for _, ch := range chunks {
		switch {
		case strings.EqualFold(ch.id, "id3 "):
			if len(rawFrames) == 0 && ch.size >= 10 {
				buf := make([]byte, ch.size)
				if _, err := r.Seek(ch.dataStart, io.SeekStart); err != nil {
					return err
				}
				if _, err := io.ReadFull(r, buf); err != nil {
					return err
				}
				existingVer, rawFrames = parseRawID3v2(buf)
			}
		case ch.id == "LIST" && ch.size >= 4:
			var listType [4]byte
			if _, err := r.Seek(ch.dataStart, io.SeekStart); err != nil {
				return err
			}
			if _, err := io.ReadFull(r, listType[:]); err != nil {
				return err
			}
			if string(listType[:]) == "INFO" {
				buf := make([]byte, ch.size-4)
				if _, err := io.ReadFull(r, buf); err != nil {
					return err
				}
				infoEntries = append(infoEntries, parseWAVInfoList(buf)...)
				continue
			}
			keepChunks = append(keepChunks, ch)
		default:
			keepChunks = append(keepChunks, ch)
		}
	}

	merged := mergeTagsForMode(existingTags, tags, mode)
	targetVer := byte(3)
	if existingVer == 4 {
		targetVer = 4
	} else if existingVer != 3 {
		rawFrames = nil
	}

	listPayload := buildWAVInfoChunk(infoEntries, merged, mode)
	id3Payload := buildID3v2Tag(rawFrames, targetVer, merged, mode)
	if mode == WriteOverwrite && isEmptyTags(merged) {
		id3Payload = nil
	}

	riffPayloadSize := int64(4) // "WAVE"
	for _, ch := range keepChunks {
		riffPayloadSize += 8 + ch.size + (ch.size & 1)
	}
	if len(listPayload) > 0 {
		sz := int64(len(listPayload))
		riffPayloadSize += 8 + sz + (sz & 1)
	}
	if len(id3Payload) > 0 {
		sz := int64(len(id3Payload))
		riffPayloadSize += 8 + sz + (sz & 1)
	}
	if riffPayloadSize > math.MaxUint32 {
		return errors.New("tag: WAV file exceeds 4 GiB RIFF limit")
	}

	var hdr [12]byte
	copy(hdr[0:4], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(riffPayloadSize))
	copy(hdr[8:12], "WAVE")
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}

	for _, ch := range keepChunks {
		if err := writeRIFFHeader(w, ch.id, uint32(ch.size)); err != nil {
			return err
		}
		if _, err := r.Seek(ch.dataStart, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.CopyN(w, r, ch.size); err != nil {
			return err
		}
		if (ch.size & 1) != 0 {
			if _, err := w.Write([]byte{0}); err != nil {
				return err
			}
		}
	}

	if len(listPayload) > 0 {
		if err := writeRIFFChunk(w, "LIST", listPayload); err != nil {
			return err
		}
	}
	if len(id3Payload) > 0 {
		if err := writeRIFFChunk(w, "id3 ", id3Payload); err != nil {
			return err
		}
	}

	return nil
}

func scanWAVChunks(r io.ReadSeeker) ([]riffChunk, error) {
	fileSize, err := r.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, err
	}
	if fileSize < 12 {
		return nil, errors.New("tag: truncated WAV header")
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}

	var hdr [12]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	if string(hdr[0:4]) != "RIFF" || string(hdr[8:12]) != "WAVE" {
		return nil, errors.New("tag: invalid WAV RIFF header")
	}

	riffSize := int64(binary.LittleEndian.Uint32(hdr[4:8]))
	limit := fileSize
	if 8+riffSize > 12 && 8+riffSize < limit {
		limit = 8 + riffSize
	}

	var chunks []riffChunk
	for pos := int64(12); pos+8 <= limit; {
		if _, err := r.Seek(pos, io.SeekStart); err != nil {
			return nil, err
		}
		var ch [8]byte
		if _, err := io.ReadFull(r, ch[:]); err != nil {
			return nil, err
		}
		id := string(ch[0:4])
		sz := int64(binary.LittleEndian.Uint32(ch[4:8]))
		dataStart := pos + 8
		if dataStart+sz > fileSize {
			return nil, errors.New("tag: truncated WAV RIFF chunk")
		}
		chunks = append(chunks, riffChunk{
			id:        id,
			dataStart: dataStart,
			size:      sz,
		})
		pos = dataStart + sz + (sz & 1)
	}

	return chunks, nil
}

func parseWAVInfoList(b []byte) []wavInfoEntry {
	var out []wavInfoEntry
	for off := 0; off+8 <= len(b); {
		id := string(b[off : off+4])
		sz := int(binary.LittleEndian.Uint32(b[off+4 : off+8]))
		if sz < 0 || off+8+sz > len(b) {
			break
		}
		val := strings.TrimRight(string(b[off+8:off+8+sz]), "\x00 ")
		if val != "" {
			out = append(out, wavInfoEntry{id: id, val: val})
		}
		off += 8 + sz + (sz & 1)
	}
	return out
}

func buildWAVInfoChunk(existing []wavInfoEntry, tags Tags, mode WriteMode) []byte {
	managed := map[string]bool{
		"INAM": true, "IART": true, "IPRD": true, "ICRD": true,
		"IGNR": true, "ICMT": true, "ITRK": true, "TRCK": true,
	}

	var sub bytes.Buffer
	writeEntry := func(id, val string) {
		val = strings.TrimSpace(val)
		if len(id) != 4 || val == "" {
			return
		}
		raw := append([]byte(val), 0)
		_ = writeRIFFChunk(&sub, id, raw)
	}

	if mode != WriteOverwrite {
		for _, e := range existing {
			if managed[e.id] {
				continue
			}
			if len(tags.Extra[e.id]) > 0 {
				continue
			}
			writeEntry(e.id, e.val)
		}
	}

	writeEntry("INAM", tags.Title)
	if artists := effectiveArtists(tags); len(artists) > 0 {
		writeEntry("IART", strings.Join(artists, "; "))
	}
	writeEntry("IPRD", tags.Album)
	writeEntry("ICRD", effectiveDate(tags))
	writeEntry("IGNR", tags.Genre)
	writeEntry("ICMT", tags.Comment)
	if trk := formatXofN(tags.Track, tags.TrackTotal); trk != "" {
		writeEntry("ITRK", trk)
	}

	if sub.Len() == 0 {
		return nil
	}
	out := make([]byte, 4+sub.Len())
	copy(out[:4], "INFO")
	copy(out[4:], sub.Bytes())
	return out
}

func writeRIFFHeader(w io.Writer, id string, size uint32) error {
	var ch [8]byte
	copy(ch[0:4], id)
	binary.LittleEndian.PutUint32(ch[4:8], size)
	_, err := w.Write(ch[:])
	return err
}

func writeRIFFChunk(w io.Writer, id string, data []byte) error {
	if err := writeRIFFHeader(w, id, uint32(len(data))); err != nil {
		return err
	}
	if _, err := w.Write(data); err != nil {
		return err
	}
	if len(data)&1 != 0 {
		if _, err := w.Write([]byte{0}); err != nil {
			return err
		}
	}
	return nil
}

func isEmptyTags(t Tags) bool {
	return strings.TrimSpace(t.Title) == "" &&
		len(effectiveArtists(t)) == 0 &&
		strings.TrimSpace(t.Album) == "" &&
		strings.TrimSpace(t.AlbumArtist) == "" &&
		strings.TrimSpace(t.Composer) == "" &&
		strings.TrimSpace(t.Genre) == "" &&
		effectiveDate(t) == "" &&
		t.Year == 0 &&
		t.Track == 0 &&
		t.Disc == 0 &&
		strings.TrimSpace(t.Comment) == "" &&
		strings.TrimSpace(t.Lyrics) == "" &&
		len(effectivePictures(t)) == 0 &&
		len(t.Extra) == 0
}

func (m *metadataWAV) Format() Format     { return RIFF }
func (m *metadataWAV) FileType() FileType { return WAV }

func (m *metadataWAV) infoFirst(keys ...string) string {
	for _, k := range keys {
		if vals := m.info[k]; len(vals) > 0 && vals[0] != "" {
			return vals[0]
		}
	}
	return ""
}

func (m *metadataWAV) Title() string {
	if m.id3 != nil {
		if v := m.id3.Title(); v != "" {
			return v
		}
	}
	return m.infoFirst("INAM")
}

func (m *metadataWAV) Album() string {
	if m.id3 != nil {
		if v := m.id3.Album(); v != "" {
			return v
		}
	}
	return m.infoFirst("IPRD")
}

func (m *metadataWAV) Artist() string {
	if m.id3 != nil {
		if v := m.id3.Artist(); v != "" {
			return v
		}
	}
	if arts := m.Artists(); len(arts) > 0 {
		return arts[0]
	}
	return ""
}

func (m *metadataWAV) Artists() []string {
	if ext, ok := m.id3.(ExtendedMetadata); ok {
		if arts := ext.Artists(); len(arts) > 0 {
			return arts
		}
	}
	if m.id3 != nil {
		if v := strings.TrimSpace(m.id3.Artist()); v != "" {
			return []string{v}
		}
	}
	if v := m.infoFirst("IART"); v != "" {
		var out []string
		for _, part := range strings.Split(v, ";") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
		return out
	}
	return nil
}

func (m *metadataWAV) AlbumArtist() string {
	if m.id3 != nil {
		return m.id3.AlbumArtist()
	}
	return ""
}

func (m *metadataWAV) Composer() string {
	if m.id3 != nil {
		return m.id3.Composer()
	}
	return ""
}

func (m *metadataWAV) Date() string {
	if ext, ok := m.id3.(ExtendedMetadata); ok {
		if d := ext.Date(); d != "" {
			return d
		}
	}
	if m.id3 != nil && m.id3.Year() > 0 {
		return strconv.Itoa(m.id3.Year())
	}
	return m.infoFirst("ICRD")
}

func (m *metadataWAV) Year() int {
	if m.id3 != nil && m.id3.Year() > 0 {
		return m.id3.Year()
	}
	d := m.infoFirst("ICRD")
	if len(d) >= 4 {
		if y, err := strconv.Atoi(d[:4]); err == nil && y > 0 {
			return y
		}
	}
	return 0
}

func (m *metadataWAV) Genre() string {
	if m.id3 != nil {
		if v := m.id3.Genre(); v != "" {
			return v
		}
	}
	return m.infoFirst("IGNR")
}

func (m *metadataWAV) Track() (int, int) {
	if m.id3 != nil {
		n, tot := m.id3.Track()
		if n != 0 || tot != 0 {
			return n, tot
		}
	}
	return parseXofNPair(m.infoFirst("ITRK", "TRCK"))
}

func (m *metadataWAV) Disc() (int, int) {
	if m.id3 != nil {
		return m.id3.Disc()
	}
	return 0, 0
}

func (m *metadataWAV) Picture() *Picture {
	if m.id3 != nil {
		return m.id3.Picture()
	}
	return nil
}

func (m *metadataWAV) Pictures() []*Picture {
	if ext, ok := m.id3.(ExtendedMetadata); ok {
		if pics := ext.Pictures(); len(pics) > 0 {
			return pics
		}
	}
	if p := m.Picture(); p != nil {
		return []*Picture{p}
	}
	return nil
}

func (m *metadataWAV) Lyrics() string {
	if m.id3 != nil {
		return m.id3.Lyrics()
	}
	return ""
}

func (m *metadataWAV) Comment() string {
	if m.id3 != nil {
		if v := m.id3.Comment(); v != "" {
			return v
		}
	}
	return m.infoFirst("ICMT")
}

func (m *metadataWAV) Raw() map[string]any {
	return m.raw
}

func (m *metadataWAV) Values(key string) []string {
	if ext, ok := m.id3.(ExtendedMetadata); ok {
		if vals := ext.Values(key); len(vals) > 0 {
			return vals
		}
	}
	if vals := m.info[key]; len(vals) > 0 {
		return append([]string(nil), vals...)
	}
	if vals := m.info[strings.ToUpper(key)]; len(vals) > 0 {
		return append([]string(nil), vals...)
	}
	return nil
}

func parseXofNPair(s string) (int, int) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, 0
	}
	if a, b, ok := strings.Cut(s, "/"); ok {
		x, _ := strconv.Atoi(strings.TrimSpace(a))
		n, _ := strconv.Atoi(strings.TrimSpace(b))
		return x, n
	}
	x, _ := strconv.Atoi(s)
	return x, 0
}
