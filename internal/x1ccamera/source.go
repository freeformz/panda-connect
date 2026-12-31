package x1ccamera

import (
	"context"

	"github.com/skaronator/panda-connect/internal/x1ccamera/h264"
	"github.com/skaronator/panda-connect/internal/x1ccamera/rtsp"
)

// streamFunc is rtsp.Stream, or a synthetic stand-in for tests.
type streamFunc func(ctx context.Context, host, pin, accessCodeFile string,
	start func(rtsp.Track) error, onPacket func([]byte) error) error

// CameraSource returns a source for NewFeed that plays the camera of the X1 Carbon at host. The arguments are those of
// rtsp.Stream, which also checks them. Nothing is read or dialed before the source runs, each run makes one connection
// attempt, and its errors are those of rtsp.Stream or of emit.
func CameraSource(host, pin, accessCodeFile string) func(context.Context, func(Unit) error) error {
	return cameraSource(rtsp.Stream, host, pin, accessCodeFile)
}

func cameraSource(play streamFunc, host, pin, accessCodeFile string) func(context.Context, func(Unit) error) error {
	return func(ctx context.Context, emit func(Unit) error) error {
		// Both callbacks run on this goroutine, and no packet precedes the track.
		var decoder *h264.Decoder
		return play(ctx, host, pin, accessCodeFile, func(track rtsp.Track) error {
			d, err := h264.New(track.PayloadType, track.ParameterSets)
			if err != nil {
				return rtsp.ErrProtocol // nothing of what the camera sent may leave
			}
			decoder = d
			return nil
		}, func(packet []byte) error {
			unit, ok := decoder.Push(packet)
			if !ok {
				return nil
			}
			return emit(Unit{Data: unit.Data, Timestamp: unit.Timestamp, Key: unit.Key})
		})
	}
}
