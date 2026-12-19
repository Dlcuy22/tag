package tag

import (
	"bytes"
	"errors"
	"io"
)

type oggPacketMeta struct {
	data    []byte
	flags   byte
	granule uint64
}

func writeOggTags(r io.ReadSeeker, w io.Writer, tags Tags, mode WriteMode) error {
	existingTags, err := ReadTags(r)
	if err != nil && !errors.Is(err, ErrNoTagsFound) {
		return err
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return err
	}

	pages, err := ReadOggPages(r)
	if err != nil {
		return err
	}
	if len(pages) < 2 {
		return errors.New("tag: truncated ogg stream")
	}

	primarySerial := pages[0].Serial
	idPkt := pages[0].Body
	var (
		isVorbis    bool
		prefix      []byte
		wantHeaders int
	)
	switch {
	case bytes.HasPrefix(idPkt, []byte("\x01vorbis")):
		isVorbis = true
		prefix = vorbisCommentPrefix
		wantHeaders = 3 // id, comment, setup
	case bytes.HasPrefix(idPkt, []byte("OpusHead")):
		prefix = opusTagsPrefix
		wantHeaders = 2 // id, tags
	default:
		return errors.New("tag: unsupported ogg bitstream codec")
	}

	packets, nextPage, err := readOggHeaderPackets(pages, primarySerial, wantHeaders)
	if err != nil {
		return err
	}
	if len(packets) < 2 {
		return errors.New("tag: ogg stream missing comment packet")
	}

	commentPkt := packets[1].data
	if !bytes.HasPrefix(commentPkt, prefix) {
		return errors.New("tag: invalid ogg comment header")
	}

	var (
		vendor   string
		rawPairs []VorbisCommentPair
	)
	if v, p, perr := ParseRawVorbisComments(bytes.NewReader(commentPkt[len(prefix):])); perr == nil {
		vendor = v
		rawPairs = p
	}

	merged := mergeTagsForMode(existingTags, tags, mode)
	newCommentPkt := EncodeVorbisCommentPacket(prefix, vendor, rawPairs, merged, mode, true)
	if isVorbis {
		// Vorbis I section 5.2.2 requires a nonzero framing bit at the end of the comment header.
		newCommentPkt = append(newCommentPkt, 0x01)
	}

	writers := map[uint32]*OggWriter{
		primarySerial: NewOggWriter(w),
	}
	ow := writers[primarySerial]

	if err := ow.WritePage(pages[0].Flags, pages[0].Granule, primarySerial, pages[0].Lacing, pages[0].Body); err != nil {
		return err
	}
	if err := ow.WritePacket(0, 0, 0, 0, primarySerial, newCommentPkt); err != nil {
		return err
	}
	for _, trailing := range packets[2:] {
		if err := ow.WritePacket(0, trailing.flags&0x04, trailing.granule, 0, primarySerial, trailing.data); err != nil {
			return err
		}
	}

	for _, p := range pages[nextPage:] {
		pw, ok := writers[p.Serial]
		if !ok {
			pw = NewOggWriter(w)
			writers[p.Serial] = pw
		}
		if err := pw.WritePage(p.Flags, p.Granule, p.Serial, p.Lacing, p.Body); err != nil {
			return err
		}
	}

	return nil
}

func readOggHeaderPackets(pages []OggPage, serial uint32, wantHeaders int) ([]oggPacketMeta, int, error) {
	var (
		packets []oggPacketMeta
		buf     bytes.Buffer
	)

	for pageIdx := 0; pageIdx < len(pages); pageIdx++ {
		p := pages[pageIdx]
		if p.Serial != serial {
			break
		}

		off := 0
		for _, seg := range p.Lacing {
			l := int(seg)
			buf.Write(p.Body[off : off+l])
			off += l
			if l < 255 {
				packets = append(packets, oggPacketMeta{
					data:    append([]byte(nil), buf.Bytes()...),
					flags:   p.Flags,
					granule: p.Granule,
				})
				buf.Reset()
			}
		}

		// Stop once all header packets are complete and no partial packet crosses to pageIdx+1.
		if len(packets) >= wantHeaders && buf.Len() == 0 {
			return packets, pageIdx + 1, nil
		}
	}

	return nil, 0, errors.New("tag: incomplete ogg header packets")
}
