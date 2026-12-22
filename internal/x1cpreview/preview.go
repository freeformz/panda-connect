// Package x1cpreview extracts a bounded plate thumbnail from an in-memory X1 Carbon .gcode.3mf archive. It never
// touches disk or the network, and decompresses no archive member other than the selected image.
package x1cpreview

import (
	"archive/zip"
	"bytes"
	"errors"
	"image/png"
	"io"
	"strconv"
	"strings"
)

// MaxArchiveBytes is the largest archive PNG accepts. Callers retrieving an archive can use it to bound the read.
const MaxArchiveBytes = 16 << 20

const (
	maxEntries       = 1024
	maxPNGBytes      = 512 << 10
	maxPixelsPerSide = 2048
	maxPixels        = 1_000_000
)

// Errors returned by Open.
var (
	ErrArchiveLimit     = errors.New("archive exceeds the size or entry limit")
	ErrArchiveFormat    = errors.New("archive is not a readable ZIP")
	ErrArchiveDuplicate = errors.New("archive has duplicate entries")
)

// Open parses an archive's directory, decompressing nothing, within the bounds every X1C consumer shares. It refuses
// duplicate member names.
func Open(archive []byte) (*zip.Reader, error) {
	// Count central directory signatures before parsing: archive/zip allocates a record for every header it finds,
	// whatever count the archive declares. A signature inside stored data counts too, which only errs towards rejection.
	if len(archive) > MaxArchiveBytes || bytes.Count(archive, []byte("PK\x01\x02")) > maxEntries {
		return nil, ErrArchiveLimit
	}
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return nil, ErrArchiveFormat
	}
	seen := make(map[string]bool, len(reader.File))
	for _, file := range reader.File {
		if seen[file.Name] {
			return nil, ErrArchiveDuplicate
		}
		seen[file.Name] = true
	}
	return reader, nil
}

// PNG returns the thumbnail stored as Metadata/plate_N.png for plate N. A plate of 0 selects the sole plate, and fails
// if the archive's plate images and G-code name more than one. PNG returns nil if the thumbnail is missing, invalid,
// ambiguous or over a limit.
func PNG(archive []byte, plate int) []byte {
	if plate < 0 {
		return nil
	}
	reader, err := Open(archive)
	if err != nil {
		return nil
	}
	entries := make(map[string]*zip.File, len(reader.File))
	plates := make(map[int]bool)
	for _, file := range reader.File {
		entries[file.Name] = file
		if number := plateNumber(file.Name); number > 0 {
			plates[number] = true
		}
	}
	if plate == 0 {
		if len(plates) != 1 {
			return nil
		}
		for number := range plates {
			plate = number
		}
	}
	return readPNG(entries["Metadata/plate_"+strconv.Itoa(plate)+".png"])
}

// plateNumber returns N for the exact names Metadata/plate_N.png and Metadata/plate_N.gcode, and 0 otherwise. Variants
// such as plate_N_small.png do not identify a plate.
func plateNumber(name string) int {
	rest, ok := strings.CutPrefix(name, "Metadata/plate_")
	if !ok {
		return 0
	}
	digits, ok := strings.CutSuffix(rest, ".png")
	if !ok {
		digits, ok = strings.CutSuffix(rest, ".gcode")
	}
	number, err := strconv.Atoi(digits)
	if !ok || err != nil || number <= 0 || strconv.Itoa(number) != digits {
		return 0
	}
	return number
}

// readPNG returns the member's bytes only if they are a complete PNG within the size and dimension limits.
func readPNG(file *zip.File) []byte {
	if file == nil || file.UncompressedSize64 > maxPNGBytes {
		return nil
	}
	member, err := file.Open()
	if err != nil {
		return nil
	}
	defer member.Close()
	// The declared size is untrusted, so bound the bytes actually read as well.
	data, err := io.ReadAll(io.LimitReader(member, maxPNGBytes+1))
	if err != nil || len(data) > maxPNGBytes {
		return nil
	}
	// Check dimensions from the header before a full decode allocates pixels.
	config, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width > maxPixelsPerSide || config.Height > maxPixelsPerSide ||
		config.Width*config.Height > maxPixels {
		return nil
	}
	if _, err := png.Decode(bytes.NewReader(data)); err != nil {
		return nil
	}
	return data
}
