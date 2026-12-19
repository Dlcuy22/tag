package tag

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"strconv"
	"strings"
)

// OggPage holds one framed Ogg stream page.
type OggPage struct {
	Flags   byte
	Granule uint64
	Serial  uint32
	Lacing  []byte
	Body    []byte
}

// ReadOggPages reads all Ogg pages sequentially from r.
func ReadOggPages(r io.Reader) ([]OggPage, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	var pages []OggPage
	for off := 0; off < len(raw); {
		if off+27 > len(raw) || string(raw[off:off+4]) != "OggS" {
			return nil, errors.New("tag: invalid ogg stream")
		}
		segs := int(raw[off+26])
		if off+27+segs > len(raw) {
			return nil, errors.New("tag: truncated ogg lacing table")
		}
		lacing := append([]byte(nil), raw[off+27:off+27+segs]...)
		bodyLen := 0
		for _, s := range lacing {
			bodyLen += int(s)
		}
		bodyStart := off + 27 + segs
		if bodyStart+bodyLen > len(raw) {
			return nil, errors.New("tag: truncated ogg page body")
		}
		pages = append(pages, OggPage{
			Flags:   raw[off+5],
			Granule: binary.LittleEndian.Uint64(raw[off+6 : off+14]),
			Serial:  binary.LittleEndian.Uint32(raw[off+14 : off+18]),
			Lacing:  lacing,
			Body:    append([]byte(nil), raw[bodyStart:bodyStart+bodyLen]...),
		})
		off = bodyStart + bodyLen
	}

	return pages, nil
}

// OggCRC updates an Ogg CRC-32 checksum over data using the RFC 3533 polynomial.
func OggCRC(crc uint32, data []byte) uint32 {
	return oggCRCUpdate(crc, oggCRC32Poly04c11db7, data)
}

// OggWriter writes CRC-checksummed Ogg pages with monotonic sequence numbers.
type OggWriter struct {
	w   io.Writer
	seq uint32
}

// NewOggWriter returns an OggWriter writing framed pages to w.
func NewOggWriter(w io.Writer) *OggWriter {
	return &OggWriter{w: w}
}

// WritePage writes one Ogg page using the given header fields, segment table, and body.
func (ow *OggWriter) WritePage(flags byte, granule uint64, serial uint32, lacing, body []byte) error {
	var hdr [27]byte
	copy(hdr[:4], "OggS")
	hdr[5] = flags
	binary.LittleEndian.PutUint64(hdr[6:14], granule)
	binary.LittleEndian.PutUint32(hdr[14:18], serial)
	binary.LittleEndian.PutUint32(hdr[18:22], ow.seq)
	hdr[26] = byte(len(lacing))
	ow.seq++

	crc := OggCRC(0, hdr[:])
	crc = OggCRC(crc, lacing)
	crc = OggCRC(crc, body)
	binary.LittleEndian.PutUint32(hdr[22:26], crc)

	if _, err := ow.w.Write(hdr[:]); err != nil {
		return err
	}
	if len(lacing) > 0 {
		if _, err := ow.w.Write(lacing); err != nil {
			return err
		}
	}
	if len(body) > 0 {
		_, err := ow.w.Write(body)
		return err
	}

	return nil
}

// WritePacket laces packet across one or more Ogg pages (handling packets > 64 KiB)
// and sets endFlags on the final page carrying the packet.
func (ow *OggWriter) WritePacket(startFlags, endFlags byte, granule, prevGranule uint64, serial uint32, packet []byte) error {
	var segs []byte
	rem := len(packet)
	for rem >= 255 {
		segs = append(segs, 255)
		rem -= 255
	}
	segs = append(segs, byte(rem))

	off := 0
	segAt := 0
	cont := false
	for segAt < len(segs) {
		nSeg := min(255, len(segs)-segAt)
		chunkSegs := segs[segAt : segAt+nSeg]
		chunkLen := 0
		for _, s := range chunkSegs {
			chunkLen += int(s)
		}
		isFinalChunk := segAt+nSeg >= len(segs)
		flags := startFlags
		if cont {
			flags &^= 0x02
			flags |= 0x01
		}
		g := prevGranule
		if isFinalChunk {
			flags |= endFlags
			g = granule
		} else {
			g = ^uint64(0)
		}
		if err := ow.WritePage(flags, g, serial, chunkSegs, packet[off:off+chunkLen]); err != nil {
			return err
		}
		off += chunkLen
		segAt += nSeg
		cont = true
	}

	return nil
}

// VorbisCommentPair represents one raw Vorbis comment NAME=VALUE entry.
type VorbisCommentPair struct {
	Key   string
	Value string
}

// EncodeFLACPicture encodes p into a binary FLAC METADATA_BLOCK_PICTURE payload.
func EncodeFLACPicture(p *Picture) []byte {
	if p == nil || len(p.Data) == 0 {
		return nil
	}
	pic := normalizedPicture(p)
	picType := uint32(3) // Front cover.
	for code, name := range pictureTypes {
		if name == pic.Type {
			picType = uint32(code)
			break
		}
	}

	var buf bytes.Buffer
	writeStr := func(s string) {
		buf.Write(be32Bytes(uint32(len(s))))
		buf.WriteString(s)
	}
	buf.Write(be32Bytes(picType))
	writeStr(pic.MIMEType)
	writeStr(pic.Description)
	buf.Write(make([]byte, 16))
	buf.Write(be32Bytes(uint32(len(pic.Data))))
	buf.Write(pic.Data)

	return buf.Bytes()
}

// ParseRawVorbisComments extracts the vendor string and all NAME=VALUE entries
// from a raw Vorbis comment block (after any header prefix).
func ParseRawVorbisComments(r io.Reader) (string, []VorbisCommentPair, error) {
	vendorLen, err := readUint32LittleEndian(r)
	if err != nil {
		return "", nil, err
	}
	vendor, err := readString(r, uint(vendorLen))
	if err != nil {
		return "", nil, err
	}
	count, err := readUint32LittleEndian(r)
	if err != nil {
		return "", nil, err
	}
	pairs := make([]VorbisCommentPair, 0, count)
	for i := uint32(0); i < count; i++ {
		l, err := readUint32LittleEndian(r)
		if err != nil {
			return "", nil, err
		}
		s, err := readString(r, uint(l))
		if err != nil {
			return "", nil, err
		}
		k, v, err := parseComment(s)
		if err != nil {
			continue
		}
		pairs = append(pairs, VorbisCommentPair{Key: k, Value: v})
	}

	return vendor, pairs, nil
}

// EncodeVorbisCommentPacket encodes prefix + vendor + comments into a Vorbis/Opus
// comment payload, preserving unrelated existing entries per mode.
func EncodeVorbisCommentPacket(prefix []byte, vendor string, existing []VorbisCommentPair, tags Tags, mode WriteMode, includePictures bool) []byte {
	if vendor == "" {
		vendor = "dlcuy22/tag"
	}

	managedKeys := map[string]bool{
		"title": true, "artist": true, "album": true, "albumartist": true,
		"composer": true, "genre": true, "date": true, "year": true,
		"tracknumber": true, "tracktotal": true, "discnumber": true, "disctotal": true,
		"comment": true, "lyrics": true, "metadata_block_picture": true,
	}

	var pairs []string
	addPair := func(k, v string) {
		v = strings.TrimSpace(v)
		if v != "" {
			pairs = append(pairs, k+"="+v)
		}
	}

	if mode != WriteOverwrite {
		for _, p := range existing {
			lk := strings.ToLower(p.Key)
			if managedKeys[lk] {
				continue
			}
			if len(tags.Extra[lk]) > 0 {
				continue
			}
			if len(tags.Extra[p.Key]) > 0 {
				continue
			}
			pairs = append(pairs, p.Key+"="+p.Value)
		}
	}

	addPair("TITLE", tags.Title)
	for _, a := range effectiveArtists(tags) {
		addPair("ARTIST", a)
	}
	addPair("ALBUM", tags.Album)
	addPair("ALBUMARTIST", tags.AlbumArtist)
	addPair("COMPOSER", tags.Composer)
	addPair("GENRE", tags.Genre)
	addPair("DATE", effectiveDate(tags))
	if tags.Track > 0 {
		addPair("TRACKNUMBER", strconv.Itoa(tags.Track))
	}
	if tags.TrackTotal > 0 {
		addPair("TRACKTOTAL", strconv.Itoa(tags.TrackTotal))
	}
	if tags.Disc > 0 {
		addPair("DISCNUMBER", strconv.Itoa(tags.Disc))
	}
	if tags.DiscTotal > 0 {
		addPair("DISCTOTAL", strconv.Itoa(tags.DiscTotal))
	}
	addPair("COMMENT", tags.Comment)
	addPair("LYRICS", tags.Lyrics)
	for k, vals := range tags.Extra {
		upper := strings.ToUpper(strings.TrimSpace(k))
		if upper == "" {
			continue
		}
		for _, v := range vals {
			addPair(upper, v)
		}
	}
	if includePictures {
		for _, pic := range effectivePictures(tags) {
			if raw := EncodeFLACPicture(pic); len(raw) > 0 {
				pairs = append(pairs, "METADATA_BLOCK_PICTURE="+base64.StdEncoding.EncodeToString(raw))
			}
		}
	}

	var out bytes.Buffer
	out.Write(prefix)
	out.Write(binary.LittleEndian.AppendUint32(nil, uint32(len(vendor))))
	out.WriteString(vendor)
	out.Write(binary.LittleEndian.AppendUint32(nil, uint32(len(pairs))))
	for _, c := range pairs {
		out.Write(binary.LittleEndian.AppendUint32(nil, uint32(len(c))))
		out.WriteString(c)
	}

	return out.Bytes()
}
