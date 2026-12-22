package x1cpreview

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/png"
	"testing"
)

type member struct {
	name string
	data []byte
}

func buildZIP(t testing.TB, method uint16, members ...member) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for _, m := range members {
		file, err := writer.CreateHeader(&zip.FileHeader{Name: m.name, Method: method})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(m.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

// rawZIP writes one member with caller-controlled header fields, so they can contradict the stored bytes.
func rawZIP(t testing.TB, header zip.FileHeader, compressed []byte) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	header.Name = "Metadata/plate_1.png"
	header.CompressedSize64 = uint64(len(compressed))
	file, err := writer.CreateRaw(&header)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(compressed); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func deflate(t testing.TB, data []byte) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer, err := flate.NewWriter(&buffer, flate.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func makePNG(t testing.TB, width, height int) []byte {
	t.Helper()
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, image.NewGray(image.Rect(0, 0, width, height))); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

// padPNG grows a valid PNG to exactly size bytes with an ancillary chunk placed before IEND.
func padPNG(t testing.TB, data []byte, size int) []byte {
	t.Helper()
	const chunkOverhead, iendBytes = 12, 12
	padding := size - len(data) - chunkOverhead
	if padding < 0 {
		t.Fatalf("cannot pad %d bytes to %d", len(data), size)
	}
	chunk := binary.BigEndian.AppendUint32(nil, uint32(padding))
	chunk = append(chunk, "teSt"...)
	chunk = append(chunk, make([]byte, padding)...)
	chunk = binary.BigEndian.AppendUint32(chunk, crc32.ChecksumIEEE(chunk[4:]))
	end := len(data) - iendBytes
	return append(append(append([]byte(nil), data[:end]...), chunk...), data[end:]...)
}

// withDimensions rewrites the IHDR size and checksum without supplying matching pixels.
func withDimensions(data []byte, width, height uint32) []byte {
	out := bytes.Clone(data)
	binary.BigEndian.PutUint32(out[16:], width)
	binary.BigEndian.PutUint32(out[20:], height)
	binary.BigEndian.PutUint32(out[29:], crc32.ChecksumIEEE(out[12:29]))
	return out
}

func TestPNGSelection(t *testing.T) {
	one, two := makePNG(t, 2, 2), makePNG(t, 3, 3)
	plate1 := member{"Metadata/plate_1.png", one}
	plate2 := member{"Metadata/plate_2.png", two}
	tests := []struct {
		name    string
		members []member
		plate   int
		want    []byte
	}{
		{"sole", []member{plate1}, 0, one},
		{"sole not numbered one", []member{plate2}, 0, two},
		{"sole with G-code and variants", []member{
			plate1,
			{"Metadata/plate_1.gcode", nil},
			{"Metadata/plate_1.gcode.md5", nil},
			{"Metadata/plate_1_small.png", two},
			{"Metadata/plate_no_light_1.png", two},
			{"Metadata/top_1.png", two},
		}, 0, one},
		{"explicit", []member{plate1, plate2}, 2, two},
		{"ambiguous images", []member{plate1, plate2}, 0, nil},
		{"ambiguous G-code", []member{plate1, {"Metadata/plate_2.gcode", nil}}, 0, nil},
		{"sole G-code belongs to another plate", []member{plate1, {"Metadata/plate_2.gcode", nil}}, 2, nil},
		{"missing plate", []member{plate1}, 2, nil},
		{"negative plate", []member{plate1}, -1, nil},
		{"no plates", []member{{"Metadata/thumbnail.png", one}}, 0, nil},
		{"empty archive", nil, 0, nil},
		{"leading zero", []member{{"Metadata/plate_01.png", one}}, 1, nil},
		{"plate zero member", []member{{"Metadata/plate_0.png", one}}, 0, nil},
		{"signed number", []member{{"Metadata/plate_+1.png", one}}, 0, nil},
		{"overflowing number", []member{{"Metadata/plate_99999999999999999999.png", one}}, 0, nil},
		{"wrong case", []member{{"metadata/Plate_1.PNG", one}}, 1, nil},
		{"absolute", []member{{"/Metadata/plate_1.png", one}}, 1, nil},
		{"traversal", []member{{"../Metadata/plate_1.png", one}}, 1, nil},
		{"backslash", []member{{`Metadata\plate_1.png`, one}}, 1, nil},
		{"nested", []member{{"x/Metadata/plate_1.png", one}}, 1, nil},
		{"duplicate selected", []member{plate1, {"Metadata/plate_1.png", two}}, 1, nil},
		{"identical duplicate", []member{plate1, plate1}, 0, nil},
		{"duplicate unrelated", []member{plate1, {"a", nil}, {"a", nil}}, 1, nil},
	}
	for _, test := range tests {
		for _, method := range []uint16{zip.Store, zip.Deflate} {
			t.Run(fmt.Sprintf("%s/method %d", test.name, method), func(t *testing.T) {
				got := PNG(buildZIP(t, method, test.members...), test.plate)
				if !bytes.Equal(got, test.want) || (got == nil) != (test.want == nil) {
					t.Fatalf("PNG returned %d bytes, want %d", len(got), len(test.want))
				}
			})
		}
	}
}

func TestPNGImageLimits(t *testing.T) {
	small := makePNG(t, 2, 2)
	badChecksum := bytes.Clone(small)
	badChecksum[len(badChecksum)-13]++ // Last byte of the IDAT CRC.
	tests := []struct {
		name string
		data []byte
		ok   bool
	}{
		{"widest", makePNG(t, 2048, 1), true},
		{"tallest", makePNG(t, 1, 2048), true},
		{"most pixels", makePNG(t, 1000, 1000), true},
		{"too wide", makePNG(t, 2049, 1), false},
		{"too tall", makePNG(t, 1, 2049), false},
		{"too many pixels", makePNG(t, 1001, 1000), false},
		{"huge declared dimensions", withDimensions(small, 1<<30, 1<<30), false},
		{"zero width", withDimensions(small, 0, 2), false},
		{"missing pixels", withDimensions(small, 500, 500), false},
		{"largest bytes", padPNG(t, small, maxPNGBytes), true},
		{"too many bytes", padPNG(t, small, maxPNGBytes+1), false},
		{"empty", []byte{}, false},
		{"not PNG", []byte("\xff\xd8\xff\xe0 jpeg"), false},
		{"signature only", small[:8], false},
		{"header only", small[:33], false},
		{"no IEND", small[:len(small)-12], false},
		{"bad chunk checksum", badChecksum, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := PNG(buildZIP(t, zip.Deflate, member{"Metadata/plate_1.png", test.data}), 1)
			if test.ok && !bytes.Equal(got, test.data) {
				t.Fatalf("PNG returned %d bytes, want %d", len(got), len(test.data))
			}
			if !test.ok && got != nil {
				t.Fatalf("PNG returned %d bytes, want nil", len(got))
			}
		})
	}
}

func TestPNGLyingZIPHeaders(t *testing.T) {
	image := makePNG(t, 2, 2)
	compressed := deflate(t, image)
	honest := zip.FileHeader{Method: zip.Deflate, CRC32: crc32.ChecksumIEEE(image), UncompressedSize64: uint64(len(image))}
	if !bytes.Equal(PNG(rawZIP(t, honest, compressed), 1), image) {
		t.Fatal("honest raw member was rejected")
	}
	bomb := padPNG(t, image, 8<<20)
	tests := map[string]struct {
		change func(*zip.FileHeader)
		data   []byte
	}{
		"declared size too small":    {func(h *zip.FileHeader) { h.UncompressedSize64-- }, compressed},
		"declared size too large":    {func(h *zip.FileHeader) { h.UncompressedSize64++ }, compressed},
		"declared size over limit":   {func(h *zip.FileHeader) { h.UncompressedSize64 = maxPNGBytes + 1 }, compressed},
		"wrong checksum":             {func(h *zip.FileHeader) { h.CRC32++ }, compressed},
		"unsupported method":         {func(h *zip.FileHeader) { h.Method = 99 }, compressed},
		"truncated deflate stream":   {func(*zip.FileHeader) {}, compressed[:len(compressed)/2]},
		"expansion beyond declared":  {func(*zip.FileHeader) {}, deflate(t, bomb)},
		"expansion without checksum": {func(h *zip.FileHeader) { h.CRC32 = 0 }, deflate(t, bomb)},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			header := honest
			test.change(&header)
			if got := PNG(rawZIP(t, header, test.data), 1); got != nil {
				t.Fatalf("PNG returned %d bytes, want nil", len(got))
			}
		})
	}
}

func TestPNGArchiveLimits(t *testing.T) {
	image := makePNG(t, 2, 2)
	plate := member{"Metadata/plate_1.png", image}
	archive := buildZIP(t, zip.Store, plate)

	// archive/zip tolerates prefix data, which makes an otherwise valid archive of any size.
	padded := func(size int) []byte { return append(make([]byte, size-len(archive)), archive...) }
	if !bytes.Equal(PNG(padded(MaxArchiveBytes), 1), image) {
		t.Fatal("archive at the size limit was rejected")
	}
	if PNG(padded(MaxArchiveBytes+1), 1) != nil {
		t.Fatal("oversized archive was accepted")
	}

	members := []member{plate}
	for i := 1; i < maxEntries; i++ {
		members = append(members, member{name: fmt.Sprintf("entry-%d", i)})
	}
	if !bytes.Equal(PNG(buildZIP(t, zip.Store, members...), 1), image) {
		t.Fatal("archive at the entry limit was rejected")
	}
	members = append(members, member{name: "one-too-many"})
	if PNG(buildZIP(t, zip.Store, members...), 1) != nil {
		t.Fatal("archive over the entry limit was accepted")
	}

	for name, data := range map[string][]byte{
		"nil":                 nil,
		"not ZIP":             []byte("not a ZIP archive"),
		"truncated":           archive[:len(archive)-1],
		"no central records":  archive[:len(archive)/2],
		"signature flood":     bytes.Repeat([]byte("PK\x01\x02"), maxEntries+1),
		"bare PNG, not a ZIP": image,
	} {
		if PNG(data, 1) != nil {
			t.Errorf("%s: PNG returned data", name)
		}
	}
}

func FuzzPNG(f *testing.F) {
	data := makePNG(f, 2, 2)
	f.Add(buildZIP(f, zip.Deflate, member{"Metadata/plate_1.png", data}), 0)
	f.Add(buildZIP(f, zip.Store, member{"Metadata/plate_1.png", data}, member{"Metadata/plate_2.gcode", nil}), 1)
	f.Fuzz(func(t *testing.T, archive []byte, plate int) {
		got := PNG(archive, plate)
		if got == nil {
			return
		}
		if len(got) > maxPNGBytes {
			t.Fatalf("PNG returned %d bytes", len(got))
		}
		decoded, err := png.Decode(bytes.NewReader(got))
		if err != nil {
			t.Fatal(err)
		}
		size := decoded.Bounds().Size()
		if size.X > maxPixelsPerSide || size.Y > maxPixelsPerSide || size.X*size.Y > maxPixels {
			t.Fatalf("PNG returned a %v image", size)
		}
	})
}
