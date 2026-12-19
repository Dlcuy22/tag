package tag

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode/utf16"
)

type id3RawFrame struct {
	id    string
	flags [2]byte
	data  []byte
}

func writeMP3Tags(r io.ReadSeeker, w io.Writer, tags Tags, mode WriteMode) error {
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

	var (
		audioStart  int64
		existingVer byte
		rawFrames   []id3RawFrame
	)

	var hdr [10]byte
	if fileSize >= 10 {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return err
		}
		if string(hdr[:3]) == "ID3" {
			tagSize := decodeSyncsafeUint32(hdr[6:10])
			audioStart = 10 + int64(tagSize)
			if hdr[3] == 4 && (hdr[5]&0x10) != 0 {
				audioStart += 10 // ID3v2.4 footer
			}
			if audioStart > fileSize {
				audioStart = fileSize
			}
			if tagSize > 0 {
				body := make([]byte, min(int64(tagSize), fileSize-10))
				if _, err := io.ReadFull(r, body); err != nil {
					return err
				}
				fullTag := make([]byte, 0, 10+len(body))
				fullTag = append(fullTag, hdr[:]...)
				fullTag = append(fullTag, body...)
				existingVer, rawFrames = parseRawID3v2(fullTag)
			}
		}
	}

	audioEnd := fileSize
	// In WriteOverwrite mode, strip any trailing legacy ID3v1 128-byte block.
	if mode == WriteOverwrite && audioEnd-audioStart >= 128 {
		if _, err := r.Seek(audioEnd-128, io.SeekStart); err == nil {
			var id3v1Magic [3]byte
			if _, rerr := io.ReadFull(r, id3v1Magic[:]); rerr == nil && string(id3v1Magic[:]) == "TAG" {
				audioEnd -= 128
			}
		}
	}

	targetVer := byte(3)
	if existingVer == 4 {
		targetVer = 4
	} else if existingVer != 3 {
		// ID3v2.2 frames are 3-byte IDs; do not copy raw frames into v2.3.
		rawFrames = nil
	}

	merged := mergeTagsForMode(existingTags, tags, mode)
	id3Bytes := buildID3v2Tag(rawFrames, targetVer, merged, mode)
	if _, err := w.Write(id3Bytes); err != nil {
		return err
	}

	if _, err := r.Seek(audioStart, io.SeekStart); err != nil {
		return err
	}
	if audioEnd > audioStart {
		if _, err := io.CopyN(w, r, audioEnd-audioStart); err != nil {
			return err
		}
	}

	return nil
}

func decodeSyncsafeUint32(b []byte) uint32 {
	return uint32(b[0]&0x7f)<<21 |
		uint32(b[1]&0x7f)<<14 |
		uint32(b[2]&0x7f)<<7 |
		uint32(b[3]&0x7f)
}

func encodeSyncsafeUint32(v uint32) []byte {
	return []byte{
		byte((v >> 21) & 0x7f),
		byte((v >> 14) & 0x7f),
		byte((v >> 7) & 0x7f),
		byte(v & 0x7f),
	}
}

func parseRawID3v2(raw []byte) (byte, []id3RawFrame) {
	if len(raw) < 10 || string(raw[:3]) != "ID3" {
		return 0, nil
	}
	ver := raw[3]
	if ver != 3 && ver != 4 {
		return ver, nil
	}
	flags := raw[5]
	tagSize := int(decodeSyncsafeUint32(raw[6:10]))
	if 10+tagSize > len(raw) {
		tagSize = len(raw) - 10
	}
	body := raw[10 : 10+tagSize]
	if (flags & 0x80) != 0 {
		body = removeID3Unsync(body)
	}
	if (flags & 0x40) != 0 {
		if ver == 3 && len(body) >= 4 {
			extSize := int(binary.BigEndian.Uint32(body[:4])) + 4
			if extSize <= len(body) {
				body = body[extSize:]
			} else {
				return ver, nil
			}
		} else if ver == 4 && len(body) >= 4 {
			extSize := int(decodeSyncsafeUint32(body[:4]))
			if extSize >= 4 && extSize <= len(body) {
				body = body[extSize:]
			} else {
				return ver, nil
			}
		}
	}

	var frames []id3RawFrame
	for off := 0; off+10 <= len(body); {
		if body[off] == 0 {
			break
		}
		id := string(body[off : off+4])
		if !isValidID3FrameID(id) {
			break
		}
		var frameSize int
		if ver == 4 {
			frameSize = int(decodeSyncsafeUint32(body[off+4 : off+8]))
		} else {
			frameSize = int(binary.BigEndian.Uint32(body[off+4 : off+8]))
		}
		if frameSize < 0 || off+10+frameSize > len(body) {
			break
		}
		var frameFlags [2]byte
		copy(frameFlags[:], body[off+8:off+10])
		frames = append(frames, id3RawFrame{
			id:    id,
			flags: frameFlags,
			data:  append([]byte(nil), body[off+10:off+10+frameSize]...),
		})
		off += 10 + frameSize
	}

	return ver, frames
}

func removeID3Unsync(b []byte) []byte {
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		out = append(out, b[i])
		if b[i] == 0xFF && i+1 < len(b) && b[i+1] == 0x00 {
			i++
		}
	}
	return out
}

func isValidID3FrameID(id string) bool {
	if len(id) != 4 {
		return false
	}
	for i := 0; i < 4; i++ {
		c := id[i]
		if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func buildID3v2Tag(existing []id3RawFrame, ver byte, tags Tags, mode WriteMode) []byte {
	if ver != 4 {
		ver = 3
	}

	managedIDs := map[string]bool{
		"TIT2": true, "TPE1": true, "TALB": true, "TPE2": true,
		"TCOM": true, "TCON": true, "TYER": true, "TDAT": true,
		"TDRC": true, "TRCK": true, "TPOS": true, "USLT": true,
		"APIC": true,
	}

	var body bytes.Buffer
	writeFrame := func(id string, flags [2]byte, data []byte) {
		if len(data) == 0 {
			return
		}
		body.WriteString(id)
		if ver == 4 {
			body.Write(encodeSyncsafeUint32(uint32(len(data))))
		} else {
			body.Write(be32Bytes(uint32(len(data))))
		}
		body.Write(flags[:])
		body.Write(data)
	}

	if mode != WriteOverwrite {
		for _, f := range existing {
			if managedIDs[f.id] {
				continue
			}
			if f.id == "COMM" {
				// Preserve non-empty comment descriptors (e.g. iTunNORM / iTunSMPB),
				// but replace the default empty-description comment when Comment is set.
				if c, err := readTextWithDescrFrame(f.data, true, true); err == nil && strings.TrimSpace(c.Description) == "" && strings.TrimSpace(tags.Comment) != "" {
					continue
				}
			}
			if f.id == "TXXX" {
				if c, err := readTextWithDescrFrame(f.data, false, true); err == nil {
					if _, overridden := tags.Extra[c.Description]; overridden {
						continue
					}
					if _, overridden := tags.Extra[strings.ToLower(c.Description)]; overridden {
						continue
					}
				}
			}
			if len(tags.Extra[f.id]) > 0 {
				continue
			}
			writeFrame(f.id, f.flags, f.data)
		}
	}

	writeText := func(id, val string) {
		val = strings.TrimSpace(val)
		if val == "" {
			return
		}
		writeFrame(id, [2]byte{}, encodeID3TextPayload(ver, val))
	}

	writeText("TIT2", tags.Title)
	if artists := effectiveArtists(tags); len(artists) > 0 {
		if ver == 4 {
			writeFrame("TPE1", [2]byte{}, encodeID3TextMultiPayload(ver, artists))
		} else {
			// ID3v2.3 stores multiple artists via repeated TPE1 frames when more than one artist is present.
			if len(artists) == 1 {
				writeFrame("TPE1", [2]byte{}, encodeID3TextPayload(ver, artists[0]))
			} else {
				for _, a := range artists {
					writeFrame("TPE1", [2]byte{}, encodeID3TextPayload(ver, a))
				}
			}
		}
	}
	writeText("TALB", tags.Album)
	writeText("TPE2", tags.AlbumArtist)
	writeText("TCOM", tags.Composer)
	writeText("TCON", tags.Genre)

	dateStr := effectiveDate(tags)
	yearNum := effectiveYear(tags)
	if ver == 4 {
		writeText("TDRC", dateStr)
	} else {
		if yearNum > 0 {
			writeText("TYER", strconv.Itoa(yearNum))
		}
		if len(dateStr) >= 10 && dateStr[4] == '-' && dateStr[7] == '-' {
			// ID3v2.3 TDAT format is DDMM.
			ddmm := dateStr[8:10] + dateStr[5:7]
			writeText("TDAT", ddmm)
		}
	}

	if trk := formatXofN(tags.Track, tags.TrackTotal); trk != "" {
		writeText("TRCK", trk)
	}
	if dsc := formatXofN(tags.Disc, tags.DiscTotal); dsc != "" {
		writeText("TPOS", dsc)
	}
	if cmt := strings.TrimSpace(tags.Comment); cmt != "" {
		writeFrame("COMM", [2]byte{}, encodeID3TextWithDescPayload(ver, true, "", cmt))
	}
	if lyr := strings.TrimSpace(tags.Lyrics); lyr != "" {
		writeFrame("USLT", [2]byte{}, encodeID3TextWithDescPayload(ver, true, "", lyr))
	}

	id3Ver := ID3v2_3
	if ver == 4 {
		id3Ver = ID3v2_4
	}
	for key, vals := range tags.Extra {
		k := strings.TrimSpace(key)
		if k == "" || len(vals) == 0 {
			continue
		}
		if validID3Frame(id3Ver, k) && !managedIDs[k] && k != "COMM" && k != "TXXX" {
			writeText(k, vals[0])
			continue
		}
		for _, v := range vals {
			v = strings.TrimSpace(v)
			if v != "" {
				writeFrame("TXXX", [2]byte{}, encodeID3TextWithDescPayload(ver, false, k, v))
			}
		}
	}

	for _, pic := range effectivePictures(tags) {
		writeFrame("APIC", [2]byte{}, encodeID3APICPayload(ver, pic))
	}

	payload := body.Bytes()
	var out bytes.Buffer
	out.WriteString("ID3")
	out.WriteByte(ver)
	out.WriteByte(0) // revision
	out.WriteByte(0) // flags
	out.Write(encodeSyncsafeUint32(uint32(len(payload))))
	out.Write(payload)

	return out.Bytes()
}

func encodeUTF16LEWithBOM(s string) []byte {
	units := utf16.Encode([]rune(s))
	out := make([]byte, 2+len(units)*2)
	out[0] = 0xFF
	out[1] = 0xFE
	for i, u := range units {
		binary.LittleEndian.PutUint16(out[2+i*2:], u)
	}
	return out
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] > 0x7F {
			return false
		}
	}
	return true
}

func encodeID3TextPayload(ver byte, s string) []byte {
	if ver == 4 {
		b := make([]byte, 1+len(s))
		b[0] = encodingUTF8
		copy(b[1:], s)
		return b
	}
	if isASCII(s) {
		b := make([]byte, 1+len(s))
		b[0] = encodingISO8859
		copy(b[1:], s)
		return b
	}
	u16 := encodeUTF16LEWithBOM(s)
	b := make([]byte, 1+len(u16))
	b[0] = encodingUTF16WithBOM
	copy(b[1:], u16)
	return b
}

func encodeID3TextMultiPayload(ver byte, vals []string) []byte {
	joined := strings.Join(vals, "\x00")
	return encodeID3TextPayload(ver, joined)
}

func encodeID3TextWithDescPayload(ver byte, hasLang bool, desc, text string) []byte {
	var buf bytes.Buffer
	if ver == 4 {
		buf.WriteByte(encodingUTF8)
		if hasLang {
			buf.WriteString("eng")
		}
		buf.WriteString(desc)
		buf.WriteByte(0)
		buf.WriteString(text)
		return buf.Bytes()
	}
	if isASCII(desc) && isASCII(text) {
		buf.WriteByte(encodingISO8859)
		if hasLang {
			buf.WriteString("eng")
		}
		buf.WriteString(desc)
		buf.WriteByte(0)
		buf.WriteString(text)
		return buf.Bytes()
	}
	buf.WriteByte(encodingUTF16WithBOM)
	if hasLang {
		buf.WriteString("eng")
	}
	buf.Write(encodeUTF16LEWithBOM(desc))
	buf.Write([]byte{0, 0})
	buf.Write(encodeUTF16LEWithBOM(text))
	return buf.Bytes()
}

func encodeID3APICPayload(ver byte, pic *Picture) []byte {
	p := normalizedPicture(pic)
	picCode := byte(0x03) // Cover (front)
	for code, name := range pictureTypes {
		if strings.EqualFold(name, p.Type) {
			picCode = code
			break
		}
	}

	var buf bytes.Buffer
	desc := p.Description
	switch {
	case isASCII(desc):
		buf.WriteByte(encodingISO8859)
		buf.WriteString(p.MIMEType)
		buf.WriteByte(0)
		buf.WriteByte(picCode)
		buf.WriteString(desc)
		buf.WriteByte(0)
	case ver == 4:
		buf.WriteByte(encodingUTF8)
		buf.WriteString(p.MIMEType)
		buf.WriteByte(0)
		buf.WriteByte(picCode)
		buf.WriteString(desc)
		buf.WriteByte(0)
	default:
		buf.WriteByte(encodingUTF16WithBOM)
		buf.WriteString(p.MIMEType)
		buf.WriteByte(0)
		buf.WriteByte(picCode)
		buf.Write(encodeUTF16LEWithBOM(desc))
		buf.Write([]byte{0, 0})
	}
	buf.Write(p.Data)
	return buf.Bytes()
}

var _ = math.MaxUint32
