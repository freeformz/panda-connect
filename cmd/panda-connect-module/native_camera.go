package main

import (
	"context"
	_ "embed"
	"errors"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/cameraapi"
	"github.com/skaronator/panda-connect/internal/bambu"
)

//go:embed standby.jpg
var standbyJPEG []byte

const (
	nativeCameraStartupRetry  = 7 * time.Second
	nativeCameraRetry         = 30 * time.Second
	nativeCameraRefresh       = 3 * time.Minute
	nativeCameraAcceptTimeout = 10 * time.Second
)

type nativeCameraAccepter interface {
	Accept(context.Context, string, string, []byte) error
}

// runNativeCamera keeps the configured push camera alive with a static standby
// image. A missing camera is expected while the operator is declaring it, so
// retries are bounded and silent; every other error is treated the same way to
// avoid turning host outages into a log loop.
func runNativeCamera(ctx context.Context, cameras nativeCameraAccepter, config bambu.NativeCameraConfig) {
	runNativeCameraWithTiming(ctx, cameras, config, nativeCameraStartupRetry, nativeCameraRetry,
		nativeCameraRefresh, nativeCameraAcceptTimeout)
}

func runNativeCameraWithTiming(ctx context.Context, cameras nativeCameraAccepter, config bambu.NativeCameraConfig,
	startupRetry, retry, refresh, acceptTimeout time.Duration,
) {
	if config.Name == "" || config.Device == "" || len(standbyJPEG) == 0 {
		return
	}
	delay := time.Duration(0)
	startup := true
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		case <-timer.C:
		}
		acceptCtx, cancel := context.WithTimeout(ctx, acceptTimeout)
		err := cameras.Accept(acceptCtx, "", config.Name, standbyJPEG)
		cancel()
		// ErrNoCamera is the normal declaration race. Give startup declaration
		// a short second chance, then stay quiet for 30 seconds. Successful
		// pushes refresh before the five-minute generic camera frame expiry.
		switch {
		case err == nil:
			startup = false
			delay = refresh
		case errors.Is(err, cameraapi.ErrNoCamera) && startup:
			startup = false
			delay = startupRetry
		default:
			startup = false
			delay = retry
		}
	}
}
