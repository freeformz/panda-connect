package bambu

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skaronator/panda-connect/internal/x1cdispatch"
)

// thumbnailDispatchFixture is a connected dispatch fixture whose archive carries the given plate image, if any.
func thumbnailDispatchFixture(t *testing.T, plate []byte) (*dispatchFixture, string) {
	t.Helper()
	f := newDispatchFixture(t, true)
	dir := t.TempDir()
	if err := f.monitor.UseDispatchData(dir); err != nil {
		t.Fatal(err)
	}
	if plate != nil {
		members := unzipMembers(t, f.body)
		members["Metadata/plate_1.png"] = plate
		f.body = x1cArchive(t, members)
		f.card.listings["/"] = x1cLine("-", len(f.body), "sample.gcode.3mf")
		f.card.files["/sample.gcode.3mf"] = f.body
	}
	f.connect(t)
	return f, dir
}

func unzipMembers(t *testing.T, archive []byte) map[string][]byte {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	members := make(map[string][]byte)
	for _, file := range reader.File {
		content, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		members[file.Name], err = io.ReadAll(content)
		if err != nil {
			t.Fatal(err)
		}
		_ = content.Close()
	}
	return members
}

func plateImage(t *testing.T) []byte {
	t.Helper()
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, image.NewNRGBA(image.Rect(0, 0, 512, 512))); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func TestX1CDispatchThumbnailFollowsReviewToConfirmedStart(t *testing.T) {
	f, dir := thumbnailDispatchFixture(t, plateImage(t))
	review, err := f.monitor.Review(t.Context(), f.target, f.path)
	if err != nil {
		t.Fatal(err)
	}
	config, err := png.DecodeConfig(bytes.NewReader(review.Thumbnail))
	if err != nil || config.Width != 120 || config.Height != 120 {
		t.Fatalf("thumbnail %+v %v", config, err)
	}
	wire, err := json.Marshal(review)
	if err != nil || !bytes.Contains(wire, []byte(`"thumbnail_png":"iVBOR`)) {
		t.Fatalf("review wire: %v", err)
	}
	want := bytes.Clone(review.Thumbnail)
	review.Thumbnail[0] ^= 1 // The stored review does not alias the answer.
	f.startHandler(t, true)
	result, err := f.monitor.Start(t.Context(), f.target, dispatchStart(review))
	if err != nil || !bytes.Equal(result.Thumbnail, want) {
		t.Fatalf("start: %v, thumbnail of %d bytes", err, len(result.Thumbnail))
	}
	wire, err = json.Marshal(result)
	if err != nil || string(wire) != `{"job_id":"task:9009"}` {
		t.Fatalf("result wire: %s %v", wire, err)
	}
	// Nothing of the image reaches the durable journal.
	files := 0
	err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		files++
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), "PNG") || strings.Contains(string(data), "iVBOR") || len(data) > 4<<10 {
			t.Errorf("%s holds an image", entry.Name())
		}
		return nil
	})
	if err != nil || files == 0 {
		t.Fatalf("journal: %d files, %v", files, err)
	}
}

func TestX1CDispatchThumbnailOmitted(t *testing.T) {
	for name, plate := range map[string][]byte{"none": nil, "broken": []byte("not a png")} {
		t.Run(name, func(t *testing.T) {
			f, _ := thumbnailDispatchFixture(t, plate)
			review, err := f.monitor.Review(t.Context(), f.target, f.path)
			if err != nil || review.Thumbnail != nil {
				t.Fatalf("review: %v, %d bytes", err, len(review.Thumbnail))
			}
			if wire, err := json.Marshal(review); err != nil || bytes.Contains(wire, []byte("thumbnail")) {
				t.Fatalf("review wire: %v", err)
			}
			f.startHandler(t, true)
			result, err := f.monitor.Start(t.Context(), f.target, dispatchStart(review))
			if err != nil || result.Thumbnail != nil {
				t.Fatalf("start: %v", err)
			}
		})
	}
}

func TestX1CDispatchThumbnailNeedsConfirmedStart(t *testing.T) {
	f, _ := thumbnailDispatchFixture(t, plateImage(t))
	review, err := f.monitor.Review(t.Context(), f.target, f.path)
	if err != nil {
		t.Fatal(err)
	}
	f.startHandler(t, true)
	f.target.ConfirmJob = func(context.Context, string) bool { return false }
	result, err := f.monitor.Start(t.Context(), f.target, dispatchStart(review))
	if !errors.Is(err, x1cdispatch.ErrUncertain) || result.JobID != "" || result.Thumbnail != nil {
		t.Fatalf("unconfirmed start: %+v %v", result, err)
	}
}
