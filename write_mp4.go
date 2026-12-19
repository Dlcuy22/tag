package tag

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
)

type mp4TopBox struct {
	boxType string
	start   int64
	size    int64
	hdrLen  int64
}

type mp4Box struct {
	boxType string
	raw     []byte // Full box bytes including header
	hdrLen  int
}

func writeMP4Tags(r io.ReadSeeker, w io.Writer, tags Tags, mode WriteMode) error {
	existingTags, err := ReadTags(r)
	if err != nil && !errors.Is(err, ErrNoTagsFound) {
		return err
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return err
	}

	fileSize, err := r.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return err
	}

	topBoxes, err := readMP4TopBoxes(r, fileSize)
	if err != nil {
		return err
	}

	moovIdx := -1
	for i, b := range topBoxes {
		if b.boxType == "moov" {
			moovIdx = i
			break
		}
	}
	if moovIdx < 0 {
		return errors.New("tag: mp4 missing moov atom")
	}

	moovBox := topBoxes[moovIdx]
	if _, err := r.Seek(moovBox.start, io.SeekStart); err != nil {
		return err
	}
	moovRaw := make([]byte, moovBox.size)
	if _, err := io.ReadFull(r, moovRaw); err != nil {
		return err
	}

	merged := mergeTagsForMode(existingTags, tags, mode)
	newMoov, err := rebuildMoovBox(moovRaw, int(moovBox.hdrLen), merged, mode)
	if err != nil {
		return err
	}

	oldMoovEnd := moovBox.start + moovBox.size
	delta := int64(len(newMoov)) - moovBox.size
	if delta != 0 {
		if err := shiftMP4OffsetsInTree(newMoov[8:], oldMoovEnd, delta); err != nil {
			return err
		}
	}

	for i, b := range topBoxes {
		if i == moovIdx {
			if _, err := w.Write(newMoov); err != nil {
				return err
			}
			continue
		}
		if b.boxType == "moof" && b.start >= oldMoovEnd && delta != 0 {
			if _, err := r.Seek(b.start, io.SeekStart); err != nil {
				return err
			}
			moofRaw := make([]byte, b.size)
			if _, err := io.ReadFull(r, moofRaw); err != nil {
				return err
			}
			if err := shiftMP4OffsetsInTree(moofRaw[int(b.hdrLen):], oldMoovEnd, delta); err != nil {
				return err
			}
			if _, err := w.Write(moofRaw); err != nil {
				return err
			}
			continue
		}
		if _, err := r.Seek(b.start, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.CopyN(w, r, b.size); err != nil {
			return err
		}
	}

	return nil
}

func readMP4TopBoxes(r io.ReadSeeker, fileSize int64) ([]mp4TopBox, error) {
	var boxes []mp4TopBox
	for pos := int64(0); pos < fileSize; {
		if _, err := r.Seek(pos, io.SeekStart); err != nil {
			return nil, err
		}
		var hdr [16]byte
		if _, err := io.ReadFull(r, hdr[:8]); err != nil {
			return nil, err
		}
		size32 := binary.BigEndian.Uint32(hdr[0:4])
		boxType := string(hdr[4:8])
		hdrLen := int64(8)
		var size int64
		switch size32 {
		case 0:
			size = fileSize - pos
		case 1:
			if _, err := io.ReadFull(r, hdr[8:16]); err != nil {
				return nil, err
			}
			extSize := binary.BigEndian.Uint64(hdr[8:16])
			if extSize < 16 || extSize > math.MaxInt64 {
				return nil, fmt.Errorf("tag: invalid mp4 extended box size for %q", boxType)
			}
			size = int64(extSize)
			hdrLen = 16
		default:
			size = int64(size32)
		}
		if size < hdrLen || pos+size > fileSize {
			return nil, fmt.Errorf("tag: invalid mp4 box bounds for %q", boxType)
		}
		boxes = append(boxes, mp4TopBox{
			boxType: boxType,
			start:   pos,
			size:    size,
			hdrLen:  hdrLen,
		})
		pos += size
	}

	return boxes, nil
}

func scanMP4Boxes(buf []byte, fn func(boxType string, raw []byte, hdrLen int) error) error {
	for off := 0; off < len(buf); {
		if off+8 > len(buf) {
			return errors.New("tag: truncated mp4 box header")
		}
		size32 := binary.BigEndian.Uint32(buf[off : off+4])
		boxType := string(buf[off+4 : off+8])
		hdrLen := 8
		var size int
		switch size32 {
		case 0:
			size = len(buf) - off
		case 1:
			if off+16 > len(buf) {
				return errors.New("tag: truncated mp4 64-bit box header")
			}
			ext := binary.BigEndian.Uint64(buf[off+8 : off+16])
			if ext < 16 || ext > uint64(len(buf)-off) {
				return fmt.Errorf("tag: invalid mp4 64-bit box size for %q", boxType)
			}
			size = int(ext)
			hdrLen = 16
		default:
			size = int(size32)
		}
		if size < hdrLen || off+size > len(buf) {
			return fmt.Errorf("tag: invalid mp4 child box %q bounds", boxType)
		}
		if err := fn(boxType, buf[off:off+size], hdrLen); err != nil {
			return err
		}
		off += size
	}

	return nil
}

func parseMP4ChildBoxes(buf []byte) ([]mp4Box, error) {
	var out []mp4Box
	err := scanMP4Boxes(buf, func(boxType string, raw []byte, hdrLen int) error {
		out = append(out, mp4Box{
			boxType: boxType,
			raw:     raw,
			hdrLen:  hdrLen,
		})
		return nil
	})
	return out, err
}

func wrapMP4Box(boxType string, payload []byte) []byte {
	var out bytes.Buffer
	total := 8 + len(payload)
	if total <= math.MaxUint32 {
		out.Write(be32Bytes(uint32(total)))
		out.WriteString(boxType)
	} else {
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(16+len(payload)))
		out.Write(be32Bytes(1))
		out.WriteString(boxType)
		out.Write(ext[:])
	}
	out.Write(payload)
	return out.Bytes()
}

func rebuildMoovBox(moovRaw []byte, hdrLen int, tags Tags, mode WriteMode) ([]byte, error) {
	children, err := parseMP4ChildBoxes(moovRaw[hdrLen:])
	if err != nil {
		return nil, err
	}

	var payload bytes.Buffer
	udtaWritten := false
	for _, ch := range children {
		if ch.boxType == "udta" && !udtaWritten {
			newUdta, err := rebuildUdtaBox(ch.raw[ch.hdrLen:], tags, mode)
			if err != nil {
				return nil, err
			}
			payload.Write(newUdta)
			udtaWritten = true
			continue
		}
		payload.Write(ch.raw)
	}
	if !udtaWritten {
		newUdta, err := rebuildUdtaBox(nil, tags, mode)
		if err != nil {
			return nil, err
		}
		payload.Write(newUdta)
	}

	return wrapMP4Box("moov", payload.Bytes()), nil
}

func rebuildUdtaBox(udtaPayload []byte, tags Tags, mode WriteMode) ([]byte, error) {
	children, err := parseMP4ChildBoxes(udtaPayload)
	if err != nil {
		return nil, err
	}

	var payload bytes.Buffer
	metaWritten := false
	for _, ch := range children {
		if ch.boxType == "meta" && !metaWritten {
			newMeta, err := rebuildMetaBox(ch.raw[ch.hdrLen:], tags, mode)
			if err != nil {
				return nil, err
			}
			payload.Write(newMeta)
			metaWritten = true
			continue
		}
		payload.Write(ch.raw)
	}
	if !metaWritten {
		newMeta, err := rebuildMetaBox(nil, tags, mode)
		if err != nil {
			return nil, err
		}
		payload.Write(newMeta)
	}

	return wrapMP4Box("udta", payload.Bytes()), nil
}

func rebuildMetaBox(metaPayload []byte, tags Tags, mode WriteMode) ([]byte, error) {
	// ISO 14496-12 FullBox meta starts with 4 zero bytes (version + flags),
	// though a few legacy muxers omit them.
	versionFlags := []byte{0, 0, 0, 0}
	childBytes := metaPayload
	if len(metaPayload) >= 4 {
		if _, err := parseMP4ChildBoxes(metaPayload[4:]); err == nil {
			versionFlags = metaPayload[:4]
			childBytes = metaPayload[4:]
		}
	}

	children, err := parseMP4ChildBoxes(childBytes)
	if err != nil {
		return nil, err
	}

	var (
		hasHdlr     bool
		existingIls []mp4Box
		otherBoxes  [][]byte
	)
	for _, ch := range children {
		switch ch.boxType {
		case "hdlr":
			hasHdlr = true
			otherBoxes = append(otherBoxes, ch.raw)
		case "ilst":
			parsed, err := parseMP4ChildBoxes(ch.raw[ch.hdrLen:])
			if err != nil {
				return nil, err
			}
			existingIls = parsed
		case "free":
			if mode != WriteOverwrite {
				otherBoxes = append(otherBoxes, ch.raw)
			}
		default:
			otherBoxes = append(otherBoxes, ch.raw)
		}
	}

	var payload bytes.Buffer
	payload.Write(versionFlags)
	if !hasHdlr {
		payload.Write(defaultMP4MetaHdlr())
	}
	for _, raw := range otherBoxes {
		payload.Write(raw)
	}
	payload.Write(buildMP4IlstBox(existingIls, tags, mode))

	return wrapMP4Box("meta", payload.Bytes()), nil
}

func defaultMP4MetaHdlr() []byte {
	var p bytes.Buffer
	p.Write([]byte{0, 0, 0, 0}) // version + flags
	p.Write([]byte{0, 0, 0, 0}) // pre_defined
	p.WriteString("mdir")       // handler_type
	p.WriteString("appl")       // manufacturer
	p.Write(make([]byte, 9))    // reserved + empty C-string
	return wrapMP4Box("hdlr", p.Bytes())
}

func buildMP4IlstBox(existing []mp4Box, tags Tags, mode WriteMode) []byte {
	managed := map[string]bool{
		"\xa9nam": true, "\xa9ART": true, "\xa9alb": true, "aART": true,
		"\xa9wrt": true, "\xa9gen": true, "gnre": true, "\xa9day": true,
		"trkn": true, "disk": true, "\xa9cmt": true, "\xa9lyr": true,
		"covr": true,
	}

	var ilstPayload bytes.Buffer
	if mode != WriteOverwrite {
		for _, box := range existing {
			if managed[box.boxType] {
				continue
			}
			if box.boxType == "----" {
				if _, name := parseFreeformHeader(box.raw[box.hdrLen:]); name != "" && len(tags.Extra[name]) > 0 {
					continue
				}
			}
			if len(tags.Extra[box.boxType]) > 0 {
				continue
			}
			ilstPayload.Write(box.raw)
		}
	}

	writeTextAtom := func(atom, val string) {
		val = strings.TrimSpace(val)
		if val == "" {
			return
		}
		ilstPayload.Write(wrapMP4Box(atom, encodeMP4DataBox(1, []byte(val))))
	}

	writeTextAtom("\xa9nam", tags.Title)
	if artists := effectiveArtists(tags); len(artists) > 0 {
		var artistData bytes.Buffer
		for _, a := range artists {
			artistData.Write(encodeMP4DataBox(1, []byte(a)))
		}
		ilstPayload.Write(wrapMP4Box("\xa9ART", artistData.Bytes()))
	}
	writeTextAtom("\xa9alb", tags.Album)
	writeTextAtom("aART", tags.AlbumArtist)
	writeTextAtom("\xa9wrt", tags.Composer)
	writeTextAtom("\xa9gen", tags.Genre)
	writeTextAtom("\xa9day", effectiveDate(tags))
	if tags.Track > 0 {
		trk, tot := clampUint16(tags.Track), clampUint16(tags.TrackTotal)
		var b [8]byte
		binary.BigEndian.PutUint16(b[2:4], trk)
		binary.BigEndian.PutUint16(b[4:6], tot)
		ilstPayload.Write(wrapMP4Box("trkn", encodeMP4DataBox(0, b[:])))
	}
	if tags.Disc > 0 {
		dsc, tot := clampUint16(tags.Disc), clampUint16(tags.DiscTotal)
		var b [6]byte
		binary.BigEndian.PutUint16(b[2:4], dsc)
		binary.BigEndian.PutUint16(b[4:6], tot)
		ilstPayload.Write(wrapMP4Box("disk", encodeMP4DataBox(0, b[:])))
	}
	writeTextAtom("\xa9cmt", tags.Comment)
	writeTextAtom("\xa9lyr", tags.Lyrics)

	if pics := effectivePictures(tags); len(pics) > 0 {
		var covrData bytes.Buffer
		for _, pic := range pics {
			dataType := uint32(13) // JPEG
			if pic.MIMEType == "image/png" {
				dataType = 14
			}
			covrData.Write(encodeMP4DataBox(dataType, pic.Data))
		}
		ilstPayload.Write(wrapMP4Box("covr", covrData.Bytes()))
	}

	for key, vals := range tags.Extra {
		k := strings.TrimSpace(key)
		if k == "" || len(vals) == 0 {
			continue
		}
		var dataBuf bytes.Buffer
		for _, v := range vals {
			v = strings.TrimSpace(v)
			if v != "" {
				dataBuf.Write(encodeMP4DataBox(1, []byte(v)))
			}
		}
		if dataBuf.Len() == 0 {
			continue
		}
		if _, isKnownAtom := atoms[k]; (isKnownAtom || strings.HasPrefix(k, "\xa9")) && !managed[k] {
			ilstPayload.Write(wrapMP4Box(k, dataBuf.Bytes()))
			continue
		}
		mean := wrapMP4Box("mean", append([]byte{0, 0, 0, 0}, []byte("com.apple.iTunes")...))
		name := wrapMP4Box("name", append([]byte{0, 0, 0, 0}, []byte(k)...))
		var ff bytes.Buffer
		ff.Write(mean)
		ff.Write(name)
		ff.Write(dataBuf.Bytes())
		ilstPayload.Write(wrapMP4Box("----", ff.Bytes()))
	}

	return wrapMP4Box("ilst", ilstPayload.Bytes())
}

func encodeMP4DataBox(dataType uint32, val []byte) []byte {
	var p bytes.Buffer
	p.Write(be32Bytes(dataType))
	p.Write(be32Bytes(0)) // locale
	p.Write(val)
	return wrapMP4Box("data", p.Bytes())
}

func parseFreeformHeader(payload []byte) (mean, name string) {
	_ = scanMP4Boxes(payload, func(boxType string, raw []byte, hdrLen int) error {
		body := raw[hdrLen:]
		if len(body) <= 4 {
			return nil
		}
		switch boxType {
		case "mean":
			mean = string(body[4:])
		case "name":
			name = string(body[4:])
		}
		return nil
	})
	return mean, name
}

func clampUint16(v int) uint16 {
	if v <= 0 {
		return 0
	}
	if v > math.MaxUint16 {
		return math.MaxUint16
	}
	return uint16(v)
}

func shiftMP4OffsetsInTree(buf []byte, threshold int64, delta int64) error {
	return scanMP4Boxes(buf, func(boxType string, raw []byte, hdrLen int) error {
		payload := raw[hdrLen:]
		switch boxType {
		case "moov", "trak", "mdia", "minf", "stbl", "moof", "traf", "edts", "dinf":
			return shiftMP4OffsetsInTree(payload, threshold, delta)
		case "stco":
			if len(payload) < 8 {
				return errors.New("tag: invalid mp4 stco box")
			}
			count := int(binary.BigEndian.Uint32(payload[4:8]))
			if 8+count*4 > len(payload) {
				return errors.New("tag: truncated mp4 stco table")
			}
			for i := 0; i < count; i++ {
				off := 8 + i*4
				cur := int64(binary.BigEndian.Uint32(payload[off : off+4]))
				if cur < threshold {
					continue
				}
				next := cur + delta
				if next < 0 || next > math.MaxUint32 {
					return errors.New("tag: mp4 stco offset out of uint32 range")
				}
				binary.BigEndian.PutUint32(payload[off:off+4], uint32(next))
			}
		case "co64":
			if len(payload) < 8 {
				return errors.New("tag: invalid mp4 co64 box")
			}
			count := int(binary.BigEndian.Uint32(payload[4:8]))
			if 8+count*8 > len(payload) {
				return errors.New("tag: truncated mp4 co64 table")
			}
			for i := 0; i < count; i++ {
				off := 8 + i*8
				cur := binary.BigEndian.Uint64(payload[off : off+8])
				if cur < uint64(threshold) {
					continue
				}
				if delta < 0 && uint64(-delta) > cur {
					return errors.New("tag: mp4 co64 offset underflow")
				}
				next := uint64(int64(cur) + delta)
				binary.BigEndian.PutUint64(payload[off:off+8], next)
			}
		case "tfhd":
			// tfhd FullBox: 4B version+flags, 4B track_ID; flag 0x000001 = base-data-offset-present (8B).
			if len(payload) >= 16 && (payload[3]&0x01) != 0 {
				cur := binary.BigEndian.Uint64(payload[8:16])
				if cur >= uint64(threshold) {
					if delta < 0 && uint64(-delta) > cur {
						return errors.New("tag: mp4 tfhd offset underflow")
					}
					next := uint64(int64(cur) + delta)
					binary.BigEndian.PutUint64(payload[8:16], next)
				}
			}
		}
		return nil
	})
}
