# tag

Go library for reading and writing embedded audio metadata tags and cover artwork.

This repository is a maintained fork of [github.com/dhowden/tag](https://github.com/dhowden/tag) extended with unified tag writing, multi-value metadata extraction, and WAV support.

## Supported Formats

| Container / Tag Format | Read | Write |
| --- | --- | --- |
| MP3 (ID3v1, ID3v2.2, ID3v2.3, ID3v2.4) | Yes | Yes (ID3v2.3 / ID3v2.4) |
| MP4 / M4A / M4B / M4P / ALAC (`moov/udta/meta/ilst`) | Yes | Yes (with `stco`/`co64`/`tfhd` offset shifting) |
| FLAC (`VORBIS_COMMENT`, `PICTURE`) | Yes | Yes |
| Ogg Vorbis & Ogg Opus (`\x03vorbis`, `OpusTags`, `METADATA_BLOCK_PICTURE`) | Yes | Yes (multi-page & CRC-32 framed) |
| WAV (`RIFF` `WAVE` `id3 ` & `LIST INFO`) | Yes | Yes |
| DSF (ID3v2) | Yes | - |

## Usage

```go
package main

import (
	"log"
	"os"

	"github.com/dlcuy22/tag"
)

func main() {
	f, err := os.Open("track.flac")
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()

	m, err := tag.ReadFrom(f)
	if err != nil {
		log.Fatal(err)
	}
	log.Println(m.Format(), m.FileType(), m.Title(), m.Artist())

	if ext, ok := m.(tag.ExtendedMetadata); ok {
		log.Println("Artists:", ext.Artists(), "Date:", ext.Date(), "Pictures:", len(ext.Pictures()))
	}

	err = tag.WriteFile("track.flac", "track.flac", tag.Tags{
		Title:   "Updated Title",
		Artists: []string{"Primary Artist", "Featured Artist"},
		Date:    "2024-05-12",
	}, tag.WriteOptions{Mode: tag.WriteMerge})
	if err != nil {
		log.Fatal(err)
	}
}
```

## Write Modes

- `tag.WriteMerge` (default): fills empty tag fields and artwork without overwriting existing tags.
- `tag.WriteReplace`: updates supplied fields while preserving unrelated custom frames/atoms (such as `REPLAYGAIN_*`, `TXXX`, or custom MP4 atoms).
- `tag.WriteOverwrite`: replaces container tag entries strictly with the supplied `tag.Tags`.

## License

BSD 2-Clause License. See [LICENSE](LICENSE).
