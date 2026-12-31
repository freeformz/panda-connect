package x1cdispatch

import (
	"context"
	"errors"
)

// Target identifies an authorized caller and connected printer for a single module request.
// Recheck must repeat authorization and verify the same device, session and safe host state.
type Target struct {
	Principal string
	DeviceID  string
	Serial    string
	Epoch     uint64
	// Both are empty unless the host sees the device STOPPED. StoppedHostJob is the host's id for the failed job, and a
	// review and its start must name the same one. StoppedDeviceJob is the printer's job id in the host's device state,
	// which the printer's fresh evidence must match.
	StoppedHostJob   string
	StoppedDeviceJob string
	Recheck          func(context.Context) bool
	ConfirmJob       func(context.Context, string) bool
}

var ErrUncertain = errors.New("inspect printer: start outcome is uncertain")

type Dispatcher interface {
	Review(context.Context, Target, string) (Review, error)
	Start(context.Context, Target, Start) (Result, error)
}
