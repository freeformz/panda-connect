package x1cdispatch

import (
	"context"
	"errors"
)

// Target identifies an authorized caller and connected printer for a single module request.
// Recheck must repeat authorization and verify the same device, session and safe host state.
type Target struct {
	Principal  string
	DeviceID   string
	Serial     string
	Epoch      uint64
	Recheck    func(context.Context) bool
	ConfirmJob func(context.Context, string) bool
}

var ErrUncertain = errors.New("inspect printer: start outcome is uncertain")

type Dispatcher interface {
	Review(context.Context, Target, string) (Review, error)
	Start(context.Context, Target, Start) (Result, error)
}
