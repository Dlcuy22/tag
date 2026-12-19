package tag

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

type flacMetadataBlock struct {
	blockType byte
	payload   []byte
}

func writeFLACTags(r io.ReadSeeker, w io.Writer, tags Tags, mode WriteMode) error {
	existingTags, err := ReadTags(r)
	if err != nil && !errors.Is(err, ErrNoTagsFound) {
		return err
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return err
	}

	var magic [4]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil {
		return err
	}
	if string(magic[:]) != "fLaC" {
		return errors.New("tag: invalid FLAC header")
	}

	var (
		keepBlocks []flacMetadataBlock
		vendor     string
		rawPairs   []VorbisCommentPair
	)

	for {
		var hdr [4]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return err
		}
		isLast := (hdr[0] & 0x80) != 0
		blockType := hdr[0] & 0x7f
		blockLen := int(hdr[1])<<16 | int(hdr[2])<<8 | int(hdr[3])

		payload := make([]byte, blockLen)
		if _, err := io.ReadFull(r, payload); err != nil {
			return err
		}

		switch blockType {
		case 4: // VORBIS_COMMENT
			if len(payload) > 0 && vendor == "" && len(rawPairs) == 0 {
				if v, p, perr := ParseRawVorbisComments(bytes.NewReader(payload)); perr == nil {
					vendor = v
					rawPairs = p
				}
			}
		case 6: // PICTURE
			// Re-emitted below from merged Tags pictures.
		case 1: // PADDING
			if mode != WriteOverwrite {
				keepBlocks = append(keepBlocks, flacMetadataBlock{blockType: blockType, payload: payload})
			}
		default:
			keepBlocks = append(keepBlocks, flacMetadataBlock{blockType: blockType, payload: payload})
		}

		if isLast {
			break
		}
	}

	merged := mergeTagsForMode(existingTags, tags, mode)
	commentPayload := EncodeVorbisCommentPacket(nil, vendor, rawPairs, merged, mode, false)

	blocks := make([]flacMetadataBlock, 0, len(keepBlocks)+2+len(merged.Pictures))
	var padding []flacMetadataBlock
	for _, b := range keepBlocks {
		if b.blockType == 1 {
			padding = append(padding, b)
			continue
		}
		blocks = append(blocks, b)
	}
	if len(commentPayload) > 0 {
		blocks = append(blocks, flacMetadataBlock{blockType: 4, payload: commentPayload})
	}
	for _, pic := range effectivePictures(merged) {
		picPayload := EncodeFLACPicture(pic)
		if len(picPayload) > 0 {
			blocks = append(blocks, flacMetadataBlock{blockType: 6, payload: picPayload})
		}
	}
	blocks = append(blocks, padding...)

	if len(blocks) == 0 {
		return errors.New("tag: FLAC stream missing metadata blocks")
	}

	if _, err := w.Write([]byte("fLaC")); err != nil {
		return err
	}
	for i, blk := range blocks {
		if len(blk.payload) > 0xFFFFFF {
			return fmt.Errorf("tag: FLAC metadata block %d exceeds 16 MiB limit (%d bytes)", blk.blockType, len(blk.payload))
		}
		var hdr [4]byte
		hdr[0] = blk.blockType & 0x7f
		if i == len(blocks)-1 {
			hdr[0] |= 0x80
		}
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(blk.payload)))
		copy(hdr[1:4], lenBuf[1:4])
		if _, err := w.Write(hdr[:]); err != nil {
			return err
		}
		if _, err := w.Write(blk.payload); err != nil {
			return err
		}
	}

	_, err = io.Copy(w, r)
	return err
}
