// Package x1cupload validates names and the bounded structure of sliced Bambu and Orca 3MF archives.
package x1cupload

import (
	"archive/zip"
	"context"
	"errors"
	"hash/crc32"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/skaronator/panda-connect/internal/x1cpreview"
)

// MaxBytes is the maximum accepted archive size.
const MaxBytes = x1cpreview.MaxArchiveBytes

const (
	maxMemberBytes   = 128 << 20
	maxExpandedBytes = 128 << 20
	maxFilenameBytes = 128
	zipEncryptedFlag = 1
)

// Errors returned by Validate. They intentionally do not include archive member names.
var (
	ErrUnsafeArchive = errors.New("archive contains an unsafe member")
	ErrArchiveData   = errors.New("archive member data is invalid")
	ErrArchiveShape  = errors.New("archive is not a sliced 3MF")
)

var fatReserved = map[string]struct{}{
	"CON": {}, "PRN": {}, "AUX": {}, "NUL": {},
	"COM1": {}, "COM2": {}, "COM3": {}, "COM4": {}, "COM5": {}, "COM6": {}, "COM7": {}, "COM8": {}, "COM9": {},
	"LPT1": {}, "LPT2": {}, "LPT3": {}, "LPT4": {}, "LPT5": {}, "LPT6": {}, "LPT7": {}, "LPT8": {}, "LPT9": {},
}

// ValidName reports whether name is a conservative, root-level Orca/Bambu filename.
// It accepts only an ASCII basename, never a mount path, and requires the lowercase
// .gcode.3mf suffix.
func ValidName(name string) bool {
	if len(name) == 0 || len(name) > maxFilenameBytes || !utf8.ValidString(name) || strings.HasPrefix(name, ".") {
		return false
	}
	if !strings.HasSuffix(name, ".gcode.3mf") || strings.ContainsAny(name, "/\\") {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == ' ' || c == '-' || c == '.' || c == '_' || c == '(' || c == ')') {
			return false
		}
	}
	stem := strings.TrimSuffix(name, ".gcode.3mf")
	if stem == "" || strings.HasPrefix(stem, " ") || strings.HasSuffix(stem, " ") || strings.HasSuffix(stem, ".") ||
		strings.Contains(stem, "..") {
		return false
	}
	// FAT and Windows aliases are case-insensitive, and trailing dots/spaces are ignored by those filesystems.
	reserved := strings.ToUpper(strings.TrimRight(stem, " ."))
	if dot := strings.IndexByte(reserved, '.'); dot >= 0 {
		reserved = strings.TrimRight(reserved[:dot], " .")
	}
	_, forbidden := fatReserved[reserved]
	return !forbidden
}

// Validate checks the ZIP structure and required 3MF slice members. It does not
// inspect G-code commands or otherwise assess print safety.
func Validate(ctx context.Context, archive []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(archive) > MaxBytes {
		return x1cpreview.ErrArchiveLimit
	}
	reader, err := x1cpreview.Open(archive)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	seen := make(map[string]bool, len(reader.File))
	var hasTypes, hasModel, hasRels, hasPlate bool
	var expanded int64
	scratch := make([]byte, 32<<10)
	for _, file := range reader.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		directory := strings.HasSuffix(file.Name, "/") || file.FileInfo().IsDir()
		baseName := strings.TrimSuffix(file.Name, "/")
		if !safeMemberName(file.Name) || file.Flags&zipEncryptedFlag != 0 ||
			(strings.HasSuffix(file.Name, "/") != file.FileInfo().IsDir()) ||
			(!directory && !file.FileInfo().Mode().IsRegular()) || file.Method != zip.Store && file.Method != zip.Deflate ||
			(directory && strings.HasPrefix(baseName, "Metadata/plate_") && strings.HasSuffix(baseName, ".gcode")) {
			return ErrUnsafeArchive
		}
		key := strings.ToLower(strings.TrimSuffix(file.Name, "/"))
		if seen[key] {
			return x1cpreview.ErrArchiveDuplicate
		}
		seen[key] = true
		remainingBudget := uint64(maxExpandedBytes) - uint64(expanded)
		if file.UncompressedSize64 > maxMemberBytes || file.UncompressedSize64 > remainingBudget ||
			file.CompressedSize64 > uint64(len(archive)) {
			return x1cpreview.ErrArchiveLimit
		}
		if file.Name == "[Content_Types].xml" {
			hasTypes = true
		}
		if file.Name == "3D/3dmodel.model" {
			hasModel = true
		}
		if file.Name == "_rels/.rels" {
			hasRels = true
		}
		if isPlateGCode(file.Name) {
			hasPlate = true
		}

		member, openErr := file.Open()
		if openErr != nil {
			return ErrArchiveData
		}
		n, checksum, readErr := boundedDrain(ctx, member, maxMemberBytes, scratch)
		closeErr := member.Close()
		if readErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return readErr
		}
		if closeErr != nil {
			return ErrArchiveData
		}
		if n != int64(file.UncompressedSize64) || checksum != file.CRC32 {
			return ErrArchiveData
		}
		if directory && n != 0 {
			return ErrUnsafeArchive
		}
		requiredEmpty := isPlateGCode(file.Name) || file.Name == "[Content_Types].xml" ||
			file.Name == "3D/3dmodel.model" || file.Name == "_rels/.rels"
		if n == 0 && requiredEmpty {
			return ErrArchiveShape
		}
		expanded += n
		if expanded > maxExpandedBytes {
			return x1cpreview.ErrArchiveLimit
		}
	}
	if !hasTypes || !hasModel || !hasRels || !hasPlate {
		return ErrArchiveShape
	}
	return nil
}

func safeMemberName(name string) bool {
	if name == "" || !utf8.ValidString(name) || strings.ContainsAny(name, "\\:\x00") || strings.HasPrefix(name, "/") {
		return false
	}
	if strings.HasSuffix(name, "/") {
		name = strings.TrimSuffix(name, "/")
		if name == "" || strings.HasSuffix(name, "/") {
			return false
		}
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
		for i := 0; i < len(part); i++ {
			if part[i] < 0x20 || part[i] == 0x7f {
				return false
			}
		}
	}
	return true
}

func isPlateGCode(name string) bool {
	const prefix, suffix = "Metadata/plate_", ".gcode"
	rest, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return false
	}
	digits, ok := strings.CutSuffix(rest, suffix)
	if !ok || len(digits) == 0 || digits[0] == '0' {
		return false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	number, err := strconv.Atoi(digits)
	return err == nil && number > 0 && strconv.Itoa(number) == digits
}

func boundedDrain(ctx context.Context, reader io.Reader, limit int64, buffer []byte) (int64, uint32, error) {
	var total int64
	var checksum uint32
	for {
		if err := ctx.Err(); err != nil {
			return total, checksum, err
		}
		readLimit := int64(len(buffer))
		if remaining := limit + 1 - total; remaining < readLimit {
			readLimit = remaining
		}
		if readLimit <= 0 {
			return total, checksum, x1cpreview.ErrArchiveLimit
		}
		n, err := reader.Read(buffer[:readLimit])
		checksum = crc32.Update(checksum, crc32.IEEETable, buffer[:n])
		total += int64(n)
		if total > limit {
			return total, checksum, x1cpreview.ErrArchiveLimit
		}
		if err == io.EOF {
			return total, checksum, nil
		}
		if err != nil {
			return total, checksum, ErrArchiveData
		}
	}
}
