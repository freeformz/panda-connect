package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"
	"github.com/prusa3d/prusa-connect/sdk/deviceapi"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
	"github.com/skaronator/panda-connect/internal/bambu"
	"github.com/skaronator/panda-connect/internal/x1ccamera"
	"github.com/skaronator/panda-connect/internal/x1ccamera/rtsp"
)

const (
	// cameraMediaType must be asked for by name, so that following a link in a browser cannot start a stream.
	cameraMediaType     = "application/vnd.panda.camera+json"
	cameraLookupTimeout = time.Second
	// Keep at least half of beta.4's eight shared call slots free of camera lookups. Don't queue inside the driver:
	// waiting for a slot would occupy a host call needed for printer reconnection.
	cameraSlots    = 4
	maxEpochBytes  = 64
	maxSafeInteger = 1<<53 - 1

	problemMediaType = "application/problem+json"
	// cameraTrustProblem is the RFC 9457 body of a refused certificate or access code, so that the UI can tell it from a
	// 502 of a proxy on the way. It does not say which of the two it was.
	cameraTrustProblem = `{"status":502,"code":"panda.camera/TRUST_REFUSED",` +
		`"title":"Camera verification failed","retryable":false}`
)

// deviceGetter is the part of deviceapi.Client the camera route uses.
type deviceGetter interface {
	Get(ctx context.Context, params deviceapi.GetParams) (deviceapi.Device, error)
}

// cameraFeeds is the part of bambu.X1CCameras the camera route uses.
type cameraFeeds interface {
	Feed(serial string) (*x1ccamera.Feed, bool)
}

type cameraRequest struct {
	metadata bool
	camera   string // optional native camera name
	epoch    string // empty is an explicit start
	after    uint64
}

type cameraBatch struct {
	Epoch string       `json:"epoch"`
	After uint64       `json:"after"`
	Reset bool         `json:"reset"`
	Units []cameraUnit `json:"units"`
}

type cameraUnit struct {
	Data      []byte `json:"data"` // standard padded base64
	Timestamp uint32 `json:"timestamp"`
	Key       bool   `json:"key"`
}

type cameraBinding struct {
	mu         sync.RWMutex
	name       string
	device     string
	active     bool
	generation uint64
}

func (b *cameraBinding) set(config bambu.NativeCameraConfig, active bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.setLocked(config, active)
}

// setLocked updates the binding while the caller also swaps the module and
// retires the prior monitor under the same write lock.
func (b *cameraBinding) setLocked(config bambu.NativeCameraConfig, active bool) {
	b.name, b.device, b.active = config.Name, config.Device, active
	b.generation++
}

func (b *cameraBinding) get() (bambu.NativeCameraConfig, bool, uint64) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return bambu.NativeCameraConfig{Name: b.name, Device: b.device}, b.active, b.generation
}

type accessChecker interface {
	Check(context.Context, accessapi.CheckParams) (accessapi.Decision, error)
}

// cameraRoutes serves GET /camera/{device}. Every request is authorized anew by reading the device as the caller, which
// the host allows only for a device the caller may observe. Errors are bare statuses, except for the fixed problem of a
// refused camera: nothing of a printer, a camera or the host leaves this handler but the media itself, and nothing is
// logged.
func cameraRoutes(devices deviceGetter, cameras cameraFeeds) http.Handler {
	return cameraRoutesConfigured(devices, cameras, nil, nil)
}

func cameraRoutesConfigured(devices deviceGetter, cameras cameraFeeds, access accessChecker, binding *cameraBinding) http.Handler {
	slots := make(chan struct{}, cameraSlots)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("Cache-Control", "no-store")
		header.Set("Content-Type", cameraMediaType)
		header.Set("X-Content-Type-Options", "nosniff")
		body, status := answerCameraConfigured(r, devices, cameras, slots, access, binding)
		if status == http.StatusBadGateway { // only answerCamera's refusal of a pin or an access code
			header.Set("Content-Type", problemMediaType)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, cameraTrustProblem)
			return
		}
		w.WriteHeader(status)
		if body != nil {
			_ = json.NewEncoder(w).Encode(body) // the recorder of routesapi does not fail
		}
	})
}

// answerCamera returns the body and status of one request. The body is nil unless the status is 200.
func answerCamera(r *http.Request, devices deviceGetter, cameras cameraFeeds, slots chan struct{}) (any, int) {
	return answerCameraConfigured(r, devices, cameras, slots, nil, nil)
}

func answerCameraConfigured(r *http.Request, devices deviceGetter, cameras cameraFeeds, slots chan struct{}, access accessChecker, binding *cameraBinding) (any, int) {
	id, found := strings.CutPrefix(r.URL.Path, "/camera/")
	if !found || strings.Contains(id, "/") {
		return nil, http.StatusNotFound
	}
	if r.Method != http.MethodGet || !deviceID(id) {
		return nil, http.StatusBadRequest
	}
	if accept := r.Header.Values("Accept"); len(accept) != 1 || accept[0] != cameraMediaType {
		return nil, http.StatusNotAcceptable
	}
	request, ok := parseCameraQuery(r.URL.RawQuery)
	if !ok {
		return nil, http.StatusBadRequest
	}
	bound, boundActive, boundGeneration := bambu.NativeCameraConfig{}, false, uint64(0)
	if binding != nil {
		bound, boundActive, boundGeneration = binding.get()
	}
	if request.camera != "" && (!boundActive || request.camera != bound.Name || id != bound.Device) {
		return nil, http.StatusNotFound
	}
	principal := routesapi.PrincipalOf(r)
	if principal == "" {
		return nil, http.StatusUnauthorized // a call without a principal would be the module's own
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	default:
		return nil, http.StatusTooManyRequests
	}

	ctx, cancel := context.WithTimeout(r.Context(), cameraLookupTimeout)
	defer cancel()
	device, err := devices.Get(ctx, deviceapi.GetParams{Principal: principal, ID: id})
	switch {
	case errors.Is(err, deviceapi.ErrDenied):
		return nil, http.StatusForbidden
	case errors.Is(err, deviceapi.ErrNoDevice):
		return nil, http.StatusNotFound
	case errors.Is(err, deviceapi.ErrBusy):
		return nil, http.StatusTooManyRequests
	case err != nil:
		return nil, http.StatusServiceUnavailable
	}
	// Only the instance named after the module is supported.
	if device.ID != id || device.Driver != bambu.X1CModuleName || device.Kind != "printer" ||
		device.Vendor != "Bambu Lab" || device.Model != "X1 Carbon" || device.Retired {
		return nil, http.StatusNotFound
	}
	// The native camera is a separate device in the host authorization graph.
	// Check it on every request for the bound printer, including legacy requests
	// without camera=, and fail closed if the host cannot answer.
	if boundActive && id == bound.Device {
		if access == nil {
			return nil, http.StatusServiceUnavailable
		}
		decision, err := access.Check(ctx, accessapi.CheckParams{
			Subject: principal, Action: "observe", ObjectType: "device", ObjectID: bound.Name,
		})
		if err != nil {
			return nil, http.StatusServiceUnavailable
		}
		if !decision.Allowed {
			return nil, http.StatusForbidden
		}
	}

	var feed *x1ccamera.Feed
	enabled := false
	var unlock func()
	if binding != nil {
		// No external call is made while this read lock is held. A configure
		// writer swaps the module, retires old sessions and updates generation
		// as one operation, so this request cannot acquire an old feed after the
		// binding changes.
		binding.mu.RLock()
		unlock = binding.mu.RUnlock
		current := bambu.NativeCameraConfig{Name: binding.name, Device: binding.device}
		if binding.generation != boundGeneration || binding.active != boundActive || binding.active && current != bound {
			unlock()
			return nil, http.StatusConflict
		}
		if device.Connected && device.Firmware == bambu.X1CCameraFirmware && device.Serial != "" {
			feed, enabled = cameras.Feed(device.Serial)
		}
	} else if device.Connected && device.Firmware == bambu.X1CCameraFirmware && device.Serial != "" {
		feed, enabled = cameras.Feed(device.Serial)
	}
	if request.metadata {
		if unlock != nil {
			unlock()
		}
		return struct {
			Enabled bool `json:"enabled"`
		}{enabled}, http.StatusOK
	}
	if !enabled {
		if unlock != nil {
			unlock()
		}
		return nil, http.StatusConflict
	}
	batch, err := feed.Poll(r.Context(), request.epoch, request.after)
	if unlock != nil {
		unlock()
	}
	switch {
	case errors.Is(err, rtsp.ErrPin), errors.Is(err, rtsp.ErrAuth):
		return nil, http.StatusBadGateway
	case errors.Is(err, x1ccamera.ErrBusy):
		return nil, http.StatusTooManyRequests
	case errors.Is(err, x1ccamera.ErrStale), errors.Is(err, x1ccamera.ErrClosed):
		return nil, http.StatusConflict
	case err != nil:
		return nil, http.StatusServiceUnavailable
	}
	answer := cameraBatch{Epoch: batch.Epoch, After: batch.After, Reset: batch.Reset,
		Units: make([]cameraUnit, len(batch.Units))}
	for i, unit := range batch.Units {
		answer.Units[i] = cameraUnit{Data: unit.Data, Timestamp: unit.Timestamp, Key: unit.Key}
	}
	return answer, http.StatusOK
}

// deviceID reports whether id is a UUIDv4 in its canonical lower case form.
func deviceID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i := range len(id) {
		switch c := id[i]; i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
	}
	return id[14] == '4' && strings.IndexByte("89ab", id[19]) >= 0
}

// parseCameraQuery accepts no query, start=1, or an epoch with a cursor, each parameter once.
func parseCameraQuery(raw string) (cameraRequest, bool) {
	if raw == "" {
		return cameraRequest{metadata: true}, true
	}
	query, err := url.ParseQuery(raw)
	if err != nil {
		return cameraRequest{}, false
	}
	for _, values := range query {
		if len(values) != 1 {
			return cameraRequest{}, false
		}
	}
	camera := query.Get("camera")
	if query.Has("camera") && (camera == "" || !cameraName(camera)) {
		return cameraRequest{}, false
	}
	// Validate camera independently, then remove it so the legacy strict
	// grammar remains the only grammar for the stream cursor.
	query.Del("camera")
	if len(query) == 0 {
		return cameraRequest{metadata: true, camera: camera}, camera != ""
	}
	if len(query) == 1 && query.Get("start") == "1" {
		return cameraRequest{camera: camera}, true
	}
	if len(query) != 2 || !query.Has("epoch") || !query.Has("after") || !epochName(query.Get("epoch")) {
		return cameraRequest{}, false
	}
	after, err := strconv.ParseUint(query.Get("after"), 10, 64)
	if err != nil || after > maxSafeInteger {
		return cameraRequest{}, false
	}
	return cameraRequest{epoch: query.Get("epoch"), after: after, camera: camera}, true
}

func cameraName(name string) bool {
	if len(name) == 0 || len(name) > 63 || name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

func epochName(epoch string) bool {
	return epoch != "" && len(epoch) <= maxEpochBytes && strings.IndexFunc(epoch, func(r rune) bool {
		return !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-')
	}) < 0
}

// cameraFragment describes the route for the host's OpenAPI document.
func cameraFragment() ([]byte, error) {
	type object = map[string]any
	parameter := func(in, name, description string, required bool, schema object) object {
		return object{"name": name, "in": in, "required": required, "description": description, "schema": schema}
	}
	integer := func(maximum uint64) object { return object{"type": "integer", "minimum": 0, "maximum": maximum} }
	closed := func(properties object, required ...string) object {
		return object{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
	}
	responses := object{"200": object{
		"description": "Metadata for a request without a query, otherwise the next access units, possibly none.",
		"content": object{cameraMediaType: object{"schema": object{"oneOf": []any{
			closed(object{"enabled": object{"type": "boolean"}}, "enabled"),
			closed(object{
				"epoch": object{"type": "string", "pattern": "^[A-Za-z0-9_-]{1,64}$"},
				"after": integer(maxSafeInteger),
				"reset": object{"type": "boolean"},
				"units": object{"type": "array", "maxItems": 32, "items": closed(object{
					"data": object{"type": "string", "contentEncoding": "base64",
						"description": "H.264 access unit in Annex B form."},
					"timestamp": integer(1<<32 - 1),
					"key":       object{"type": "boolean"},
				}, "data", "timestamp", "key")},
			}, "epoch", "after", "reset", "units"),
		}}}},
	}}
	for status, description := range map[int]string{
		http.StatusBadRequest:         "Invalid request.",
		http.StatusUnauthorized:       "No caller.",
		http.StatusForbidden:          "The caller may not observe the printer.",
		http.StatusNotFound:           "No such printer of this module.",
		http.StatusNotAcceptable:      "The Accept header does not name " + cameraMediaType + " exactly.",
		http.StatusConflict:           "The stream ended or the camera is disabled. Only an explicit start opens a stream.",
		http.StatusTooManyRequests:    "Busy. Do not retry automatically.",
		http.StatusServiceUnavailable: "The camera or lookup is unavailable. Do not retry automatically.",
	} {
		responses[strconv.Itoa(status)] = object{"description": description}
	}
	constant := func(kind string, value any) object { return object{"type": kind, "const": value} }
	responses[strconv.Itoa(http.StatusBadGateway)] = object{
		"description": "The camera certificate or access code was refused. Never retry automatically.",
		"content": object{problemMediaType: object{"schema": closed(object{
			"status":    constant("integer", http.StatusBadGateway),
			"code":      constant("string", "panda.camera/TRUST_REFUSED"),
			"title":     constant("string", "Camera verification failed"),
			"retryable": constant("boolean", false),
		}, "status", "code", "title", "retryable")}},
	}
	return json.Marshal(object{
		"openapi": "3.1.0",
		"info":    object{"title": "Panda Connect camera", "version": string(bambu.X1CModuleVersion)},
		"paths": object{"/camera/{device}": object{"get": object{
			"operationId": "getPandaConnectCamera",
			"summary":     "Watch the camera of an X1 Carbon",
			"description": "Requires Accept: " + cameraMediaType + " and permission to observe the printer and its bound camera. Without " +
				"a query it only reports whether the camera is enabled. Add the configured camera name to every native " +
				"request. start=1 explicitly starts or joins the live " +
				"view; then poll with the returned epoch and after. It never waits for media, and a view that is not " +
				"polled for about 3 seconds ends.",
			"parameters": []any{
				parameter("path", "device", "Device id.", true, object{"type": "string", "format": "uuid"}),
				parameter("query", "camera", "Configured native camera name; excludes no legacy parameters.", false,
					object{"type": "string", "pattern": "^[a-z][a-z0-9-]{0,62}$"}),
				parameter("query", "start", "Explicit start; excludes the other parameters.", false,
					object{"type": "string", "const": "1"}),
				parameter("query", "epoch", "Stream of the previous answer; requires after.", false,
					object{"type": "string", "pattern": "^[A-Za-z0-9_-]{1,64}$"}),
				parameter("query", "after", "Cursor of the previous answer; requires epoch.", false,
					integer(maxSafeInteger)),
			},
			"responses": responses,
		}}},
	})
}
