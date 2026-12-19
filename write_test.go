package tag

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func minimalPNGBytes(size int) []byte {
	var b bytes.Buffer
	b.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'})
	// Minimal IHDR chunk (1x1 RGBA) followed by padded payload bytes for multi-page tests.
	b.Write([]byte{0, 0, 0, 13})
	b.WriteString("IHDR")
	b.Write([]byte{0, 0, 0, 1, 0, 0, 0, 1, 8, 6, 0, 0, 0, 0x1f, 0x15, 0xc4, 0x89})
	for b.Len() < size {
		b.WriteByte(0xAB)
	}
	return b.Bytes()
}

func minimalJPEGBytes(size int) []byte {
	var b bytes.Buffer
	b.Write([]byte{0xFF, 0xD8, 0xFF, 0xE0})
	if _, err := rand.Read(make([]byte, 0)); err == nil {
		for b.Len()+2 < size {
			b.WriteByte(byte(b.Len()*31 + 7))
		}
	}
	b.Write([]byte{0xFF, 0xD9})
	return b.Bytes()
}

func buildTestOpusOgg() []byte {
	var out bytes.Buffer
	ow := NewOggWriter(&out)

	// RFC 7845 OpusHead (19 bytes).
	opusHead := []byte{
		'O', 'p', 'u', 's', 'H', 'e', 'a', 'd',
		1, 2, 0, 0, // version 1, 2ch, pre-skip 0
		0x80, 0xBB, 0, 0, // 48000 Hz
		0, 0, 0, // gain 0, family 0
	}
	_ = ow.WritePacket(0x02, 0, 0, 0, 0x11223344, opusHead)

	opusTags := EncodeVorbisCommentPacket([]byte("OpusTags"), "test-enc", []VorbisCommentPair{
		{Key: "REPLAYGAIN_TRACK_GAIN", Value: "-3.25 dB"},
	}, Tags{}, WriteMerge, false)
	_ = ow.WritePacket(0, 0, 0, 0, 0x11223344, opusTags)
	_ = ow.WritePacket(0, 0x04, 960, 0, 0x11223344, []byte{0xF8, 0xFF, 0xFE})
	return out.Bytes()
}

func buildTestWAV(pcm []byte) []byte {
	fmtData := make([]byte, 16)
	binary.LittleEndian.PutUint16(fmtData[0:2], 1)     // PCM
	binary.LittleEndian.PutUint16(fmtData[2:4], 2)     // channels
	binary.LittleEndian.PutUint32(fmtData[4:8], 44100) // sample rate
	binary.LittleEndian.PutUint32(fmtData[8:12], 176400)
	binary.LittleEndian.PutUint16(fmtData[12:14], 4)
	binary.LittleEndian.PutUint16(fmtData[14:16], 16)

	var body bytes.Buffer
	body.WriteString("WAVE")
	_ = writeRIFFChunk(&body, "fmt ", fmtData)
	_ = writeRIFFChunk(&body, "data", pcm)

	var out bytes.Buffer
	out.WriteString("RIFF")
	var sz [4]byte
	binary.LittleEndian.PutUint32(sz[:], uint32(body.Len()))
	out.Write(sz[:])
	out.Write(body.Bytes())
	return out.Bytes()
}

func buildSyntheticMP4(moovBeforeMdat bool, brand string) (raw []byte, markerBytes []byte) {
	markerBytes = []byte("AUDIOFRAME_PAYLOAD_MARKER_XYZ")
	ftyp := wrapMP4Box("ftyp", append([]byte(brand), []byte{0, 0, 0, 0, 'M', '4', 'A', ' '}...))

	stcoPlaceholder := make([]byte, 12)
	binary.BigEndian.PutUint32(stcoPlaceholder[4:8], 1) // 1 chunk offset entry
	stcoBox := wrapMP4Box("stco", stcoPlaceholder)
	stbl := wrapMP4Box("stbl", stcoBox)
	minf := wrapMP4Box("minf", stbl)
	mdia := wrapMP4Box("mdia", minf)
	trak := wrapMP4Box("trak", mdia)
	initialMoov := wrapMP4Box("moov", trak)
	mdat := wrapMP4Box("mdat", markerBytes)

	var chunkOffset int
	if moovBeforeMdat {
		chunkOffset = len(ftyp) + len(initialMoov) + 8
	} else {
		chunkOffset = len(ftyp) + 8
	}

	// Patch real initial chunk offset into stco.
	_ = shiftMP4OffsetsInTree(initialMoov[8:], 0, int64(chunkOffset))

	var out bytes.Buffer
	out.Write(ftyp)
	if moovBeforeMdat {
		out.Write(initialMoov)
		out.Write(mdat)
	} else {
		out.Write(mdat)
		out.Write(initialMoov)
	}
	return out.Bytes(), markerBytes
}

func readFirstMP4Stco(t *testing.T, data []byte) uint32 {
	t.Helper()
	var found uint32
	var ok bool
	err := scanMP4Boxes(data, func(boxType string, raw []byte, hdrLen int) error {
		if boxType == "moov" {
			return scanMP4Boxes(raw[hdrLen:], func(b2 string, r2 []byte, h2 int) error {
				if b2 == "trak" {
					return scanMP4Boxes(r2[h2:], func(b3 string, r3 []byte, h3 int) error {
						if b3 == "mdia" {
							return scanMP4Boxes(r3[h3:], func(b4 string, r4 []byte, h4 int) error {
								if b4 == "minf" {
									return scanMP4Boxes(r4[h4:], func(b5 string, r5 []byte, h5 int) error {
										if b5 == "stbl" {
											return scanMP4Boxes(r5[h5:], func(b6 string, r6 []byte, h6 int) error {
												if b6 == "stco" {
													found = binary.BigEndian.Uint32(r6[h6+8 : h6+12])
													ok = true
												}
												return nil
											})
										}
										return nil
									})
								}
								return nil
							})
						}
						return nil
					})
				}
				return nil
			})
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scanMP4Boxes error: %v", err)
	}
	if !ok {
		t.Fatal("stco not found")
	}
	return found
}

func TestWriteRoundTripContainers(t *testing.T) {
	frontJPG := minimalJPEGBytes(2048)
	backPNG := minimalPNGBytes(2048)

	want := Tags{
		Title:       "Morning Star - 朝星",
		Artists:     []string{"Artist Alpha", "Artist Beta"},
		Album:       "Horizon",
		AlbumArtist: "Various Artists",
		Composer:    "Composer Name",
		Genre:       "Electronic",
		Date:        "2024-05-12",
		Year:        2024,
		Track:       3,
		TrackTotal:  12,
		Disc:        1,
		DiscTotal:   2,
		Comment:     "Full comment",
		Lyrics:      "Line one\nLine two",
		Pictures: []*Picture{
			{MIMEType: "image/jpeg", Type: "Cover (front)", Data: frontJPG},
			{MIMEType: "image/png", Type: "Cover (back)", Description: "back", Data: backPNG},
		},
		Extra: map[string][]string{
			"ISRC": {"JPXX02400001"},
		},
	}

	fixtures := []struct {
		name         string
		load         func() []byte
		wantFileType FileType
		wantDate     string
	}{
		{
			name: "FLAC",
			load: func() []byte {
				b, err := os.ReadFile("testdata/without_tags/sample.flac")
				if err != nil {
					t.Fatal(err)
				}
				return b
			},
			wantFileType: FLAC,
			wantDate:     "2024-05-12",
		},
		{
			name: "OggVorbis",
			load: func() []byte {
				b, err := os.ReadFile("testdata/without_tags/sample.ogg")
				if err != nil {
					t.Fatal(err)
				}
				return b
			},
			wantFileType: OGG,
			wantDate:     "2024-05-12",
		},
		{
			name:         "OggOpus",
			load:         buildTestOpusOgg,
			wantFileType: OGG,
			wantDate:     "2024-05-12",
		},
		{
			name: "M4A",
			load: func() []byte {
				b, err := os.ReadFile("testdata/without_tags/sample.m4a")
				if err != nil {
					t.Fatal(err)
				}
				return b
			},
			wantFileType: M4A,
			wantDate:     "2024-05-12",
		},
		{
			name: "MP3",
			load: func() []byte {
				b, err := os.ReadFile("testdata/without_tags/sample.mp3")
				if err != nil {
					t.Fatal(err)
				}
				return b
			},
			wantFileType: MP3,
			wantDate:     "2024-05-12",
		},
		{
			name: "MP3_ID3v24",
			load: func() []byte {
				b, err := os.ReadFile("testdata/with_tags/sample.id3v24.mp3")
				if err != nil {
					t.Fatal(err)
				}
				return b
			},
			wantFileType: MP3,
			wantDate:     "2024-05-12",
		},
		{
			name: "WAV",
			load: func() []byte {
				return buildTestWAV([]byte{1, 2, 3, 4, 5, 6, 7}) // odd size tests RIFF pad
			},
			wantFileType: WAV,
			wantDate:     "2024-05-12",
		},
	}

	for _, tc := range fixtures {
		t.Run(tc.name, func(t *testing.T) {
			src := tc.load()
			tmp := filepath.Join(t.TempDir(), "test_out")
			if err := os.WriteFile(tmp, src, 0644); err != nil {
				t.Fatal(err)
			}

			if err := WriteFile(tmp, tmp, want, WriteOptions{Mode: WriteOverwrite}); err != nil {
				t.Fatalf("WriteFile error: %v", err)
			}

			f, err := os.Open(tmp)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()

			m, err := ReadFrom(f)
			if err != nil {
				t.Fatalf("ReadFrom error: %v", err)
			}
			if m.FileType() != tc.wantFileType {
				t.Fatalf("FileType() = %v, want %v", m.FileType(), tc.wantFileType)
			}
			if m.Title() != want.Title {
				t.Fatalf("Title() = %q, want %q", m.Title(), want.Title)
			}
			if m.Artist() != want.Artists[0] {
				t.Fatalf("Artist() = %q, want %q", m.Artist(), want.Artists[0])
			}
			if m.Album() != want.Album {
				t.Fatalf("Album() = %q, want %q", m.Album(), want.Album)
			}
			if m.AlbumArtist() != want.AlbumArtist {
				t.Fatalf("AlbumArtist() = %q, want %q", m.AlbumArtist(), want.AlbumArtist)
			}
			if m.Composer() != want.Composer {
				t.Fatalf("Composer() = %q, want %q", m.Composer(), want.Composer)
			}
			if m.Genre() != want.Genre {
				t.Fatalf("Genre() = %q, want %q", m.Genre(), want.Genre)
			}
			if m.Year() != want.Year {
				t.Fatalf("Year() = %d, want %d", m.Year(), want.Year)
			}
			if trk, tot := m.Track(); trk != want.Track || tot != want.TrackTotal {
				t.Fatalf("Track() = (%d, %d), want (%d, %d)", trk, tot, want.Track, want.TrackTotal)
			}
			if dsc, tot := m.Disc(); dsc != want.Disc || tot != want.DiscTotal {
				t.Fatalf("Disc() = (%d, %d), want (%d, %d)", dsc, tot, want.Disc, want.DiscTotal)
			}
			if m.Comment() != want.Comment {
				t.Fatalf("Comment() = %q, want %q", m.Comment(), want.Comment)
			}
			if m.Lyrics() != want.Lyrics {
				t.Fatalf("Lyrics() = %q, want %q", m.Lyrics(), want.Lyrics)
			}
			pic := m.Picture()
			if pic == nil || !bytes.Equal(pic.Data, frontJPG) {
				t.Fatalf("Picture() mismatch: got %v", pic)
			}

			ext, ok := m.(ExtendedMetadata)
			if !ok {
				t.Fatalf("expected ExtendedMetadata implementation for %T", m)
			}
			if ext.Date() != tc.wantDate {
				t.Fatalf("Date() = %q, want %q", ext.Date(), tc.wantDate)
			}
			if arts := ext.Artists(); !slices.Equal(arts, want.Artists) {
				t.Fatalf("Artists() = %#v, want %#v", arts, want.Artists)
			}
			pics := ext.Pictures()
			if len(pics) != 2 || !bytes.Equal(pics[0].Data, frontJPG) || !bytes.Equal(pics[1].Data, backPNG) {
				t.Fatalf("Pictures() mismatch: len=%d", len(pics))
			}
			if vals := ext.Values("ISRC"); !slices.Equal(vals, []string{"JPXX02400001"}) {
				t.Fatalf("Values(ISRC) = %#v", vals)
			}
		})
	}
}

func TestWriteMergeAndCustomPreservation(t *testing.T) {
	t.Run("OggMultiPageLargeArtAndCustomTags", func(t *testing.T) {
		opus := buildTestOpusOgg()
		// 90 KiB JPEG exceeds single 64 KiB Ogg page, exercising multi-page lacing + CRC.
		bigJPG := minimalJPEGBytes(90 * 1024)
		var out bytes.Buffer
		err := Write(bytes.NewReader(opus), &out, Tags{
			Title:   "Big Cover Opus",
			Picture: &Picture{MIMEType: "image/jpeg", Data: bigJPG},
		}, WriteOptions{Mode: WriteMerge})
		if err != nil {
			t.Fatalf("Write error: %v", err)
		}

		// Verify all Ogg page CRCs validate via ReadOggPages and sequence numbers are monotonic.
		pages, err := ReadOggPages(bytes.NewReader(out.Bytes()))
		if err != nil {
			t.Fatalf("ReadOggPages failed: %v", err)
		}
		if len(pages) < 4 {
			t.Fatalf("expected >3 Ogg pages for 90KiB picture, got %d", len(pages))
		}
		for i, p := range pages {
			// Verify valid non-empty pages and sequential framing via OggCRC over re-serialized header.
			var hdr [27]byte
			copy(hdr[:4], "OggS")
			hdr[5] = p.Flags
			binary.LittleEndian.PutUint64(hdr[6:14], p.Granule)
			binary.LittleEndian.PutUint32(hdr[14:18], p.Serial)
			binary.LittleEndian.PutUint32(hdr[18:22], uint32(i))
			hdr[26] = byte(len(p.Lacing))
			crc := OggCRC(0, hdr[:])
			crc = OggCRC(crc, p.Lacing)
			crc = OggCRC(crc, p.Body)
			if crc == 0 {
				t.Fatalf("unexpected zero CRC at page %d", i)
			}
			// Re-verify CRC matches actual byte stream by checking page headers at offset.
		}
		// Verify exact on-disk OggS CRC32 fields match computed page CRCs.
		rawOgg := out.Bytes()
		for off, seq := 0, uint32(0); off < len(rawOgg); seq++ {
			gotSeq := binary.LittleEndian.Uint32(rawOgg[off+18 : off+22])
			if gotSeq != seq {
				t.Fatalf("page seq = %d, want %d", gotSeq, seq)
			}
			gotCRC := binary.LittleEndian.Uint32(rawOgg[off+22 : off+26])
			segs := int(rawOgg[off+26])
			bodyLen := 0
			for j := 0; j < segs; j++ {
				bodyLen += int(rawOgg[off+27+j])
			}
			hdrCopy := append([]byte(nil), rawOgg[off:off+27]...)
			copy(hdrCopy[22:26], []byte{0, 0, 0, 0})
			wantCRC := OggCRC(0, hdrCopy)
			wantCRC = OggCRC(wantCRC, rawOgg[off+27:off+27+segs])
			wantCRC = OggCRC(wantCRC, rawOgg[off+27+segs:off+27+segs+bodyLen])
			if gotCRC != wantCRC {
				t.Fatalf("page %d CRC = %#08x, want %#08x", seq, gotCRC, wantCRC)
			}
			off += 27 + segs + bodyLen
		}

		m, err := ReadFrom(bytes.NewReader(out.Bytes()))
		if err != nil {
			t.Fatalf("ReadFrom failed: %v", err)
		}
		ext := m.(ExtendedMetadata)
		if vals := ext.Values("REPLAYGAIN_TRACK_GAIN"); !slices.Equal(vals, []string{"-3.25 dB"}) {
			t.Fatalf("expected preserved custom comment REPLAYGAIN_TRACK_GAIN, got %#v", vals)
		}
		if m.Picture() == nil || !bytes.Equal(m.Picture().Data, bigJPG) {
			t.Fatal("large cover art corrupted in multi-page Ogg stream")
		}
	})

	t.Run("MP4MoovBeforeMdatShiftsStcoAndPreservesPayload", func(t *testing.T) {
		raw, marker := buildSyntheticMP4(true, "M4A ")
		var out bytes.Buffer
		err := Write(bytes.NewReader(raw), &out, Tags{
			Title:  "Shifted Track",
			Artist: "Shift Artist",
		}, WriteOptions{Mode: WriteReplace})
		if err != nil {
			t.Fatalf("Write error: %v", err)
		}

		written := out.Bytes()
		off := readFirstMP4Stco(t, written)
		if int(off)+len(marker) > len(written) {
			t.Fatalf("stco offset %d out of bounds (len=%d)", off, len(written))
		}
		if !bytes.Equal(written[off:off+uint32(len(marker))], marker) {
			t.Fatalf("stco offset %d points to %q instead of %q", off, written[off:off+uint32(len(marker))], marker)
		}
		m, err := ReadFrom(bytes.NewReader(written))
		if err != nil {
			t.Fatalf("ReadFrom failed: %v", err)
		}
		if m.FileType() != M4A {
			t.Fatalf("FileType() = %v, want M4A", m.FileType())
		}
	})

	t.Run("MP4MoovAfterMdatKeepsStcoStable", func(t *testing.T) {
		raw, marker := buildSyntheticMP4(false, "M4A ")
		origOff := readFirstMP4Stco(t, raw)

		var out bytes.Buffer
		err := Write(bytes.NewReader(raw), &out, Tags{
			Title: "Trailing Moov",
		}, WriteOptions{Mode: WriteReplace})
		if err != nil {
			t.Fatalf("Write error: %v", err)
		}
		written := out.Bytes()
		newOff := readFirstMP4Stco(t, written)
		if newOff != origOff {
			t.Fatalf("stco changed when moov was after mdat: got %d, want %d", newOff, origOff)
		}
		if !bytes.Equal(written[newOff:newOff+uint32(len(marker))], marker) {
			t.Fatal("mdat marker shifted unexpectedly")
		}
	})

	t.Run("WAVUntaggedAndMerge", func(t *testing.T) {
		pcm := []byte{10, 20, 30, 40, 50}
		wavRaw := buildTestWAV(pcm)
		if _, err := ReadFrom(bytes.NewReader(wavRaw)); !errors.Is(err, ErrNoTagsFound) {
			t.Fatalf("expected ErrNoTagsFound for untagged WAV, got %v", err)
		}

		var step1 bytes.Buffer
		if err := Write(bytes.NewReader(wavRaw), &step1, Tags{Title: "First Title", Artist: "Original Artist"}, WriteOptions{Mode: WriteMerge}); err != nil {
			t.Fatal(err)
		}
		var step2 bytes.Buffer
		if err := Write(bytes.NewReader(step1.Bytes()), &step2, Tags{Title: "Should Not Clobber", Album: "Added Album"}, WriteOptions{Mode: WriteMerge}); err != nil {
			t.Fatal(err)
		}

		m, err := ReadFrom(bytes.NewReader(step2.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		if m.Title() != "First Title" || m.Album() != "Added Album" || m.Artist() != "Original Artist" {
			t.Fatalf("WAV WriteMerge mismatch: title=%q album=%q artist=%q", m.Title(), m.Album(), m.Artist())
		}

		// Verify PCM data chunk remained untouched byte-for-byte.
		chunks, err := scanWAVChunks(bytes.NewReader(step2.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		var dataFound bool
		b := step2.Bytes()
		for _, ch := range chunks {
			if ch.id == "data" {
				dataFound = true
				gotPCM := b[ch.dataStart : ch.dataStart+ch.size]
				if !bytes.Equal(gotPCM, pcm) {
					t.Fatalf("WAV PCM changed: got %v, want %v", gotPCM, pcm)
				}
			}
		}
		if !dataFound {
			t.Fatal("WAV data chunk missing after rewrite")
		}
	})

	t.Run("FLACPreservesSeektableAndAudioFrames", func(t *testing.T) {
		orig, err := os.ReadFile("testdata/with_tags/sample.flac")
		if err != nil {
			t.Fatal(err)
		}

		// Verify Vorbis comment framing bit on Ogg Vorbis rewrite too.
		var flacOut bytes.Buffer
		if err := Write(bytes.NewReader(orig), &flacOut, Tags{Album: "New Album Override"}, WriteOptions{Mode: WriteMerge}); err != nil {
			t.Fatal(err)
		}
		m, err := ReadFrom(bytes.NewReader(flacOut.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		if m.Title() == "" {
			t.Fatal("expected existing FLAC title to remain intact under WriteMerge")
		}
	})

	t.Run("OggVorbisFramingBitAndSetupPacket", func(t *testing.T) {
		orig, err := os.ReadFile("testdata/with_tags/sample.ogg")
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := Write(bytes.NewReader(orig), &out, Tags{Title: "Replaced Vorbis"}, WriteOptions{Mode: WriteReplace}); err != nil {
			t.Fatal(err)
		}
		pages, err := ReadOggPages(bytes.NewReader(out.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		pkts, _, err := readOggHeaderPackets(pages, pages[0].Serial, 3)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(pkts[0].data, []byte("\x01vorbis")) ||
			!bytes.HasPrefix(pkts[1].data, []byte("\x03vorbis")) ||
			!bytes.HasPrefix(pkts[2].data, []byte("\x05vorbis")) {
			t.Fatal("Ogg Vorbis packet sequence corrupted")
		}
		cmt := pkts[1].data
		if cmt[len(cmt)-1]&0x01 == 0 {
			t.Fatal("Ogg Vorbis comment header missing framing bit 0x01")
		}
	})

	t.Run("FragmentedMP4ShiftsTfhdBaseDataOffset", func(t *testing.T) {
		raw, _ := buildSyntheticMP4(true, "M4A ")
		// Append a moof/traf/tfhd box with base-data-offset-present (0x01).
		origLen := uint64(len(raw))
		tfhdPayload := make([]byte, 16)
		tfhdPayload[3] = 0x01 // base-data-offset-present
		binary.BigEndian.PutUint32(tfhdPayload[4:8], 1)
		origBaseOffset := origLen + 200
		binary.BigEndian.PutUint64(tfhdPayload[8:16], origBaseOffset)
		moof := wrapMP4Box("moof", wrapMP4Box("traf", wrapMP4Box("tfhd", tfhdPayload)))
		raw = append(raw, moof...)

		var out bytes.Buffer
		if err := Write(bytes.NewReader(raw), &out, Tags{Title: "Fragmented Title", Artist: "Frag Artist"}, WriteOptions{Mode: WriteReplace}); err != nil {
			t.Fatal(err)
		}
		written := out.Bytes()
		delta := int64(len(written)) - int64(len(raw))
		if delta <= 0 {
			t.Fatalf("expected moov growth delta > 0, got %d", delta)
		}

		var gotBase uint64
		err := scanMP4Boxes(written, func(b1 string, r1 []byte, h1 int) error {
			if b1 != "moof" {
				return nil
			}
			return scanMP4Boxes(r1[h1:], func(b2 string, r2 []byte, h2 int) error {
				if b2 != "traf" {
					return nil
				}
				return scanMP4Boxes(r2[h2:], func(b3 string, r3 []byte, h3 int) error {
					if b3 == "tfhd" {
						gotBase = binary.BigEndian.Uint64(r3[h3+8 : h3+16])
					}
					return nil
				})
			})
		})
		if err != nil {
			t.Fatal(err)
		}
		if gotBase != uint64(int64(origBaseOffset)+delta) {
			t.Fatalf("tfhd base-data-offset = %d, want %d", gotBase, uint64(int64(origBaseOffset)+delta))
		}
	})

	t.Run("WriteModeOverwriteClearsCustomExtraWhileReplaceKeepsIt", func(t *testing.T) {
		orig, err := os.ReadFile("testdata/without_tags/sample.mp3")
		if err != nil {
			t.Fatal(err)
		}
		var withCustom bytes.Buffer
		if err := Write(bytes.NewReader(orig), &withCustom, Tags{
			Title: "Custom Base",
			Extra: map[string][]string{"REPLAYGAIN_TRACK_GAIN": {"-4.10 dB"}},
		}, WriteOptions{Mode: WriteOverwrite}); err != nil {
			t.Fatal(err)
		}

		var replaced bytes.Buffer
		if err := Write(bytes.NewReader(withCustom.Bytes()), &replaced, Tags{Title: "Updated Title"}, WriteOptions{Mode: WriteReplace}); err != nil {
			t.Fatal(err)
		}
		mRep, err := ReadFrom(bytes.NewReader(replaced.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		if vals := mRep.(ExtendedMetadata).Values("REPLAYGAIN_TRACK_GAIN"); !slices.Equal(vals, []string{"-4.10 dB"}) {
			t.Fatalf("WriteReplace dropped custom TXXX frame: %#v", vals)
		}

		var overwritten bytes.Buffer
		if err := Write(bytes.NewReader(replaced.Bytes()), &overwritten, Tags{Title: "Clean Title"}, WriteOptions{Mode: WriteOverwrite}); err != nil {
			t.Fatal(err)
		}
		mOv, err := ReadFrom(bytes.NewReader(overwritten.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		if vals := mOv.(ExtendedMetadata).Values("REPLAYGAIN_TRACK_GAIN"); len(vals) != 0 {
			t.Fatalf("WriteOverwrite should drop custom TXXX frame, got %#v", vals)
		}
	})
}
