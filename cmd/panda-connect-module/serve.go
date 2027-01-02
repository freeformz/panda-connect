package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"sync"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"
	"github.com/prusa3d/prusa-connect/sdk/cameraapi"
	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/deviceapi"
	"github.com/prusa3d/prusa-connect/sdk/driverwire"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
	"github.com/prusa3d/prusa-connect/sdk/wirerpc"
	"github.com/skaronator/panda-connect/internal/bambu"
	"github.com/skaronator/panda-connect/internal/x1cdispatch"
)

// serve answers the host on channel until it goes, and then closes every session. It is driverwire.Run of SDK
// v0.1.0-beta.4 without the handshake, which offers no way to add the camera route.
func serve(ctx context.Context, channel io.ReadWriteCloser, cameras *bambu.X1CCameras, log *slog.Logger) error {
	methods := wirerpc.Methods{}
	conn, err := wirerpc.NewConn(channel, wirerpc.Options{Role: wirerpc.RoleChild, Methods: methods, Logger: log})
	if err != nil {
		return fmt.Errorf("build the session: %w", err)
	}
	module := driverwire.NewModule(conn, log)
	defer module.Close()

	maps.Copy(methods, module.Handlers())
	methods[driverwire.MethodSend] = cancelOnStreamEnd(methods[driverwire.MethodSend])
	methods[driverwire.MethodDo] = cancelOnStreamEnd(methods[driverwire.MethodDo])
	cameraClient := cameraapi.NewClient(conn)
	binding := &cameraBinding{}
	var mu sync.Mutex
	var current *bambu.X1CMonitor
	devices, access := deviceapi.NewClient(conn), accessapi.NewClient(conn)
	camera := cameraRoutesConfigured(devices, cameras, access, binding)
	thumbnails := newThumbnailCache() // RAM only, for as long as the module runs
	jobThumbnails := thumbnailRoutes(devices, access, thumbnails)
	jobPlates := plateRoutes(devices, access, thumbnails)
	dispatch := dispatchRoutes(devices, access, func() x1cdispatch.Dispatcher {
		mu.Lock()
		defer mu.Unlock()
		if current == nil {
			return nil
		}
		return current
	}, thumbnails)
	// Do not clean or redirect a path. Each handler validates its own exact request and caller.
	methods[routesapi.MethodServe] = cancelOnStreamEnd(routesapi.Serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/dispatch/") {
			dispatch.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == platesRoute {
			jobPlates.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/jobs/") {
			jobThumbnails.ServeHTTP(w, r)
			return
		}
		camera.ServeHTTP(w, r)
	})))
	methods[wirerpc.MethodInfo] = func(context.Context, wirerpc.Call) (any, error) {
		fragment, err := cameraFragment()
		if err != nil {
			return nil, err
		}
		fragment, err = dispatchFragment(fragment)
		if err != nil {
			return nil, err
		}
		return routesapi.Describe(wirerpc.Info{
			Name: bambu.X1CModuleName, Version: bambu.X1CModuleVersion, Contract: wirerpc.Contract,
			Serves: append(driverwire.Methods(), wirerpc.MethodConfigure),
		}, fragment)
	}
	var nativeCancel context.CancelFunc
	stopCamera := func() {
		mu.Lock()
		defer mu.Unlock()
		binding.mu.Lock()
		defer binding.mu.Unlock()
		if current != nil {
			current.RetireCameras()
			current = nil
		}
		if nativeCancel != nil {
			nativeCancel()
			nativeCancel = nil
		}
	}
	defer stopCamera()
	methods[wirerpc.MethodConfigure] = wirerpc.ConfigureGranted(
		func(_ context.Context, settings json.RawMessage, grants wirerpc.Grants) error {
			driver, err := bambu.NewX1C(connectorapi.Spec{Config: settings, Logger: log})
			if err != nil {
				return err
			}
			monitor, ok := driver.(*bambu.X1CMonitor)
			if !ok {
				return fmt.Errorf("unexpected driver %T", driver)
			}
			if err := monitor.UseDispatchData(grants.Data); err != nil {
				return err
			}
			monitor.UseCameras(cameras)
			mu.Lock()
			defer mu.Unlock()
			binding.mu.Lock()
			defer binding.mu.Unlock()
			if err := module.Use(monitor); err != nil {
				return err
			}
			if nativeCancel != nil {
				nativeCancel()
				nativeCancel = nil
			}
			if current != nil {
				current.RetireCameras() // the streams of the previous settings end, its MQTT sessions stay
			}
			current = monitor
			config, active := monitor.NativeCamera()
			binding.setLocked(config, active)
			if active {
				var nativeCtx context.Context
				nativeCtx, nativeCancel = context.WithCancel(ctx)
				go runNativeCamera(nativeCtx, cameraClient, config)
			}
			return nil
		})
	methods[wirerpc.MethodShutdown] = func(context.Context, wirerpc.Call) (any, error) {
		stopCamera()
		module.Close()
		return nil, nil
	}

	if err := conn.Serve(ctx); err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}
