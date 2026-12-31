package x1ccamera

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/skaronator/panda-connect/internal/x1ccamera/rtsp"
)

// Minimal parameter sets and slices: enough structure for the depacketizer, which never decodes.
var (
	testSPS   = []byte{0x67, 0x42, 0x00, 0x1f, 0xe0}
	testPPS   = []byte{0x68, 0xe0}
	testIDR   = []byte{0x65, 0xb8, 0x10}
	testDelta = []byte{0x41, 0xe0, 0x10}
)

func rtpPacket(sequence uint16, timestamp uint32, nal []byte) []byte {
	packet := []byte{0x80, 0x80 | 96}
	packet = binary.BigEndian.AppendUint16(packet, sequence)
	packet = binary.BigEndian.AppendUint32(packet, timestamp)
	packet = binary.BigEndian.AppendUint32(packet, 1)
	return append(packet, nal...)
}

func TestCameraSourceUnits(t *testing.T) {
	var got []Unit
	stopped := errors.New("stop")
	source := cameraSource(func(_ context.Context, host, pin, file string,
		start func(rtsp.Track) error, onPacket func([]byte) error) error {
		if host != "192.168.1.2" || pin != "pin" || file != "file" {
			t.Errorf("target = %q %q %q", host, pin, file)
		}
		if err := start(rtsp.Track{PayloadType: 96, ParameterSets: [][]byte{testSPS, testPPS}}); err != nil {
			return err
		}
		// One buffer for every packet, as rtsp.Stream reuses it.
		buffer := make([]byte, 64)
		for i, nal := range [][]byte{testDelta, testIDR, testDelta, testDelta} {
			n := copy(buffer, rtpPacket(uint16(i), uint32(i)*3000, nal))
			if err := onPacket(buffer[:n]); err != nil {
				return err
			}
		}
		return nil
	}, "192.168.1.2", "pin", "file")
	err := source(t.Context(), func(unit Unit) error {
		got = append(got, unit)
		if len(got) == 2 {
			return stopped
		}
		return nil
	})
	if err != stopped {
		t.Fatalf("error = %v, want the error of emit unchanged", err)
	}
	// The leading delta is dropped, and the key unit carries both parameter sets.
	start := []byte{0, 0, 0, 1}
	key := bytes.Join([][]byte{nil, testSPS, testPPS, testIDR}, start)
	delta := bytes.Join([][]byte{nil, testDelta}, start)
	if len(got) != 2 || !got[0].Key || got[0].Timestamp != 3000 || !bytes.Equal(got[0].Data, key) ||
		got[1].Key || got[1].Timestamp != 6000 || !bytes.Equal(got[1].Data, delta) {
		t.Fatalf("units = %+v", got)
	}
}

func TestCameraSourceRefusesTrack(t *testing.T) {
	for name, track := range map[string]rtsp.Track{
		"static payload type":   {PayloadType: 26},
		"invalid parameter set": {PayloadType: 96, ParameterSets: [][]byte{testIDR}},
	} {
		source := cameraSource(func(_ context.Context, _, _, _ string,
			start func(rtsp.Track) error, _ func([]byte) error) error {
			return start(track)
		}, "127.0.0.1", "pin", "file")
		if err := source(t.Context(), func(Unit) error { return nil }); err != rtsp.ErrProtocol {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The real source rejects a bad target before any network or file access.
func TestCameraSourceValidatesTarget(t *testing.T) {
	code := filepath.Join(t.TempDir(), "code")
	if err := os.WriteFile(code, []byte("test-code"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, target := range [][3]string{
		{"8.8.8.8", "00", code},
		{"printer.local", "00", code},
		{"127.0.0.1", "not-a-pin", code},
	} {
		err := CameraSource(target[0], target[1], target[2])(t.Context(), func(Unit) error { return nil })
		if err != rtsp.ErrConfig {
			t.Errorf("%v: %v", target[:2], err)
		}
	}
}

func TestCameraSourceThroughFeed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		source := cameraSource(func(ctx context.Context, _, _, _ string,
			start func(rtsp.Track) error, onPacket func([]byte) error) error {
			if err := start(rtsp.Track{PayloadType: 96, ParameterSets: [][]byte{testSPS, testPPS}}); err != nil {
				return err
			}
			if err := onPacket(rtpPacket(0, 0, testIDR)); err != nil {
				return err
			}
			<-ctx.Done()
			return ctx.Err()
		}, "127.0.0.1", "pin", "file")
		feed := NewFeed(ctx, source)
		first := poll(t, feed, "", 0)
		synctest.Wait()
		batch := poll(t, feed, first.Epoch, first.After)
		if !batch.Reset || len(batch.Units) != 1 || !batch.Units[0].Key || batch.After != 1 {
			t.Fatalf("batch = %+v", batch)
		}
	})
}
