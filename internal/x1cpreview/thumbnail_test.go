package x1cpreview

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"math/rand/v2"
	"slices"
	"testing"
)

func encodePNG(t *testing.T, source image.Image) []byte {
	t.Helper()
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, source); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func pngChunks(t *testing.T, data []byte) []string {
	t.Helper()
	var names []string
	for data = data[8:]; len(data) >= 12; {
		length := int(binary.BigEndian.Uint32(data))
		names = append(names, string(data[4:8]))
		data = data[12+length:]
	}
	if len(data) != 0 {
		t.Fatalf("%d bytes after the last chunk", len(data))
	}
	return names
}

// withChunk inserts one chunk after IHDR, which ends at byte 33.
func withChunk(data []byte, name, content string) []byte {
	chunk := binary.BigEndian.AppendUint32(nil, uint32(len(content)))
	chunk = append(chunk, name+content...)
	chunk = binary.BigEndian.AppendUint32(chunk, crc32.ChecksumIEEE(chunk[4:]))
	return slices.Concat(data[:33], chunk, data[33:])
}

func thumbnailOf(t *testing.T, source []byte) image.Image {
	t.Helper()
	got := Thumbnail(buildZIP(t, 8, member{"Metadata/plate_1.png", source}), 1)
	if got == nil || len(got) > ThumbnailMaxBytes {
		t.Fatalf("thumbnail of %d bytes", len(got))
	}
	for _, name := range pngChunks(t, got) {
		if name != "IHDR" && name != "IDAT" && name != "IEND" {
			t.Fatalf("kept chunk %s", name)
		}
	}
	decoded, err := png.Decode(bytes.NewReader(got))
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

func TestThumbnailBoundsAndAspect(t *testing.T) {
	for _, tc := range []struct{ width, height, wantWidth, wantHeight int }{
		{512, 512, 120, 120}, {1000, 500, 120, 60}, {300, 900, 40, 120}, {2000, 1, 120, 1}, {121, 121, 120, 120},
		{64, 32, 64, 32}, {1, 1, 1, 1},
	} {
		got := thumbnailOf(t, makePNG(t, tc.width, tc.height)).Bounds()
		if got.Dx() != tc.wantWidth || got.Dy() != tc.wantHeight {
			t.Errorf("%dx%d became %v", tc.width, tc.height, got)
		}
	}
}

// Random 16-bit colour with alpha is the least compressible source. It must still fit the byte limit.
func TestThumbnailWorstCaseFits(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	source := image.NewNRGBA64(image.Rect(0, 0, ThumbnailMaxSide, ThumbnailMaxSide))
	for i := range source.Pix {
		source.Pix[i] = byte(random.Uint32())
	}
	thumbnailOf(t, encodePNG(t, source))
}

func TestThumbnailAveragesWithoutTransparentColour(t *testing.T) {
	source := image.NewNRGBA(image.Rect(0, 0, 240, 240))
	for y := range 240 {
		for x := range 240 {
			pixel := color.NRGBA{R: 255, A: 255}
			if x%2 == 1 {
				pixel = color.NRGBA{G: 255} // transparent green adds no colour
			}
			source.Set(x, y, pixel)
		}
	}
	got := color.NRGBAModel.Convert(thumbnailOf(t, encodePNG(t, source)).At(60, 60)).(color.NRGBA)
	if got.R < 250 || got.G != 0 || got.A < 126 || got.A > 129 {
		t.Fatalf("averaged to %+v", got)
	}
}

func TestThumbnailDropsMetadata(t *testing.T) {
	const secret = "private-model-name"
	source := withChunk(makePNG(t, 32, 32), "tEXt", "Title\x00"+secret)
	source = append(source, secret...)
	archive := buildZIP(t, 0, member{"Metadata/plate_1.png", source})
	if !bytes.Contains(PNG(archive, 1), []byte(secret)) {
		t.Fatal("source lacks the metadata")
	}
	got := Thumbnail(archive, 1)
	if got == nil || bytes.Contains(got, []byte(secret)) || bytes.Contains(got, []byte("tEXt")) {
		t.Fatalf("metadata survived: %q", got)
	}
}

func TestThumbnailOnlyTheNamedPlate(t *testing.T) {
	archive := buildZIP(t, 8, member{"Metadata/plate_1.png", makePNG(t, 8, 8)},
		member{"Metadata/plate_2_small.png", makePNG(t, 8, 8)}, member{"Metadata/top_1.png", makePNG(t, 8, 8)})
	for _, plate := range []int{-1, 0, 2} {
		if Thumbnail(archive, plate) != nil {
			t.Errorf("plate %d had a thumbnail", plate)
		}
	}
}

func TestThumbnailOmitsRefusedSource(t *testing.T) {
	for name, source := range map[string][]byte{
		"not a PNG":      []byte("<svg/>"),
		"truncated":      makePNG(t, 32, 32)[:40],
		"too wide":       makePNG(t, maxPixelsPerSide+1, 1),
		"too many bytes": append(makePNG(t, 8, 8), make([]byte, maxPNGBytes)...),
	} {
		if Thumbnail(buildZIP(t, 8, member{"Metadata/plate_1.png", source}), 1) != nil {
			t.Errorf("%s had a thumbnail", name)
		}
	}
	if Thumbnail([]byte("not a zip"), 1) != nil {
		t.Error("not an archive")
	}
}
