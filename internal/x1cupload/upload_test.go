package x1cupload

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"hash/crc32"
	"os"
	"testing"

	"github.com/skaronator/panda-connect/internal/x1cpreview"
)

type testMember struct {
	name string
	data []byte
}

type rawOptions struct {
	flags            uint16
	mode             os.FileMode
	crc              *uint32
	uncompressedSize *uint64
}

func archive(t *testing.T, members []testMember, options map[string]rawOptions) []byte {
	t.Helper()
	var out bytes.Buffer
	writer := zip.NewWriter(&out)
	for _, member := range members {
		option, raw := options[member.name]
		if !raw {
			entry, err := writer.Create(member.name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := entry.Write(member.data); err != nil {
				t.Fatal(err)
			}
			continue
		}
		header := &zip.FileHeader{
			Name:               member.name,
			Method:             zip.Store,
			Flags:              option.flags,
			CRC32:              crc32.ChecksumIEEE(member.data),
			CompressedSize64:   uint64(len(member.data)),
			UncompressedSize64: uint64(len(member.data)),
		}
		if option.mode != 0 {
			header.SetMode(option.mode)
		}
		if option.crc != nil {
			header.CRC32 = *option.crc
		}
		if option.uncompressedSize != nil {
			header.UncompressedSize64 = *option.uncompressedSize
		}
		entry, err := writer.CreateRaw(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write(member.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func baseMembers() []testMember {
	return []testMember{
		{"3D/", nil},
		{"Metadata/", nil},
		{"_rels/", nil},
		{"[Content_Types].xml", []byte("<Types/>")},
		{"_rels/.rels", []byte("<Relationships/>")},
		{"3D/3dmodel.model", []byte("<model/>")},
		{"Metadata/plate_1.gcode", []byte("G1 X1\n")},
		{"Metadata/plate_1.png", []byte("not decoded here")},
	}
}

func replaceMember(members []testMember, name string, data []byte) []testMember {
	out := make([]testMember, len(members))
	copy(out, members)
	for i := range out {
		if out[i].name == name {
			out[i].data = data
			return out
		}
	}
	return out
}

func removeMember(members []testMember, name string) []testMember {
	out := make([]testMember, 0, len(members)-1)
	for _, member := range members {
		if member.name != name {
			out = append(out, member)
		}
	}
	return out
}

func expectValidateError(t *testing.T, data []byte, want error) {
	t.Helper()
	err := Validate(context.Background(), data)
	if !errors.Is(err, want) {
		t.Fatalf("Validate() error = %v, want %v", err, want)
	}
}

func TestValidName(t *testing.T) {
	for _, test := range []struct {
		name string
		ok   bool
	}{
		{"fixture.gcode.3mf", true},
		{"My Orca (0.2mm)_v2.gcode.3mf", true},
		{"", false},
		{".fixture.gcode.3mf", false},
		{"fixture.GCODE.3MF", false},
		{"fixture.gcode.3mf.bak", false},
		{"dir/fixture.gcode.3mf", false},
		{"CON.gcode.3mf", false},
		{"com1.gcode.3mf", false},
		{"CON .x.gcode.3mf", false},
		{"fixture..gcode.3mf", false},
		{"fixture .gcode.3mf", false},
		{"fixture~1.gcode.3mf", false},
		{"fixture\x00.gcode.3mf", false},
		{string(bytes.Repeat([]byte("a"), 119)) + ".gcode.3mf", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := ValidName(test.name); got != test.ok {
				t.Fatalf("ValidName() = %v, want %v", got, test.ok)
			}
		})
	}
}

func TestValidateGoodArchive(t *testing.T) {
	if err := Validate(context.Background(), archive(t, baseMembers(), nil)); err != nil {
		t.Fatalf("valid archive rejected: %v", err)
	}
}

func TestValidateStructuralErrors(t *testing.T) {
	base := baseMembers()
	tests := []struct {
		name    string
		members []testMember
		options map[string]rawOptions
		want    error
	}{
		{"not zip", nil, nil, x1cpreview.ErrArchiveFormat},
		{"missing marker", removeMember(base, "_rels/.rels"), nil, ErrArchiveShape},
		{"missing plate", removeMember(base, "Metadata/plate_1.gcode"), nil, ErrArchiveShape},
		{"empty marker", replaceMember(base, "[Content_Types].xml", nil), nil, ErrArchiveShape},
		{"empty plate", replaceMember(base, "Metadata/plate_1.gcode", nil), nil, ErrArchiveShape},
		{"traversal", append(base, testMember{"Metadata/../unsafe", []byte("x")}), nil, ErrUnsafeArchive},
		{"backslash", append(base, testMember{`Metadata\\unsafe`, []byte("x")}), nil, ErrUnsafeArchive},
		{"colon drive path", append(base, testMember{"C:/unsafe", []byte("x")}), nil, ErrUnsafeArchive},
		{"plate directory impostor", append(base, testMember{"Metadata/plate_2.gcode/", nil}), nil, ErrUnsafeArchive},
		{
			"directory missing slash", append(base, testMember{"Metadata/not-a-file", nil}),
			map[string]rawOptions{"Metadata/not-a-file": {mode: os.ModeDir | 0o755}}, ErrUnsafeArchive,
		},
		{
			"directory with data", append(base, testMember{"Metadata/data", []byte("x")}),
			map[string]rawOptions{"Metadata/data": {mode: os.ModeDir | 0o755}}, ErrUnsafeArchive,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			data := test.members
			if data == nil {
				expectValidateError(t, []byte("not a zip"), test.want)
				return
			}
			expectValidateError(t, archive(t, data, test.options), test.want)
		})
	}
}

func TestValidateRejectsDuplicateSymlinkAndEncryption(t *testing.T) {
	base := baseMembers()
	t.Run("case duplicate", func(t *testing.T) {
		members := append(base, testMember{"METADATA/PLATE_1.GCODE", []byte("G1")})
		expectValidateError(t, archive(t, members, nil), x1cpreview.ErrArchiveDuplicate)
	})
	t.Run("symlink", func(t *testing.T) {
		members := replaceMember(base, "Metadata/plate_1.png", []byte("link"))
		mode := os.ModeSymlink | 0o777
		expectValidateError(t, archive(t, members, map[string]rawOptions{
			"Metadata/plate_1.png": {mode: mode},
		}), ErrUnsafeArchive)
	})
	t.Run("encrypted", func(t *testing.T) {
		expectValidateError(t, archive(t, base, map[string]rawOptions{
			"Metadata/plate_1.png": {flags: 1},
		}), ErrUnsafeArchive)
	})
}

func TestValidateLimitsAndCancellation(t *testing.T) {
	tooLarge := make([]byte, MaxBytes+1)
	expectValidateError(t, tooLarge, x1cpreview.ErrArchiveLimit)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Validate(ctx, archive(t, baseMembers(), nil)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Validate(canceled) = %v, want context.Canceled", err)
	}
}

func TestValidateCRCAndDeclaredSize(t *testing.T) {
	zero := uint32(0)
	expectValidateError(t, archive(t, baseMembers(), map[string]rawOptions{
		"[Content_Types].xml": {crc: &zero},
	}), ErrArchiveData)

	tooBig := uint64(maxMemberBytes + 1)
	expectValidateError(t, archive(t, baseMembers(), map[string]rawOptions{
		"Metadata/plate_1.png": {uncompressedSize: &tooBig},
	}), x1cpreview.ErrArchiveLimit)

	aggregate := uint64(maxExpandedBytes)
	aggregateMembers := append(baseMembers(), testMember{"Metadata/extra.bin", []byte("x")})
	aggregateOptions := map[string]rawOptions{"Metadata/extra.bin": {uncompressedSize: &aggregate}}
	expectValidateError(t, archive(t, aggregateMembers, aggregateOptions), x1cpreview.ErrArchiveLimit)
}
