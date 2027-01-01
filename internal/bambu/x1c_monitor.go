package bambu

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"regexp"
	"strings"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/extension"
)

const (
	// X1CModuleName is the short module name for the out-of-process X1C monitor.
	X1CModuleName = "panda-connect"
	// X1CModuleVersion is the version declared in the module manifest and plugin info.
	X1CModuleVersion = extension.Version("0.8.0")
	// X1CProductName is the exact ota.product_name reported by the X1 Carbon.
	X1CProductName = "Bambu Lab X1-Carbon"
)

// NativeCameraConfig is the fixed camera binding requested by native_camera.
// It is deliberately only a name and a canonical printer UUID; no request can
// choose a target at runtime.
type NativeCameraConfig struct {
	Name   string
	Device string
}

var nativeCameraName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// ParseNativeCamera validates the native_camera setting. An empty setting is
// disabled; any nonempty value must bind exactly one camera to one UUIDv4.
func ParseNativeCamera(value string) (NativeCameraConfig, error) {
	if value == "" {
		return NativeCameraConfig{}, nil
	}
	name, device, ok := strings.Cut(value, ":")
	if !ok || !nativeCameraName.MatchString(name) || !canonicalUUIDv4(device) {
		return NativeCameraConfig{}, InvalidConfig.New("native_camera must be <camera-name>:<canonical UUIDv4>")
	}
	return NativeCameraConfig{Name: name, Device: device}, nil
}

func canonicalUUIDv4(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i := range len(id) {
		c := id[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return false
			}
		}
	}
	return id[14] == '4' && strings.ContainsRune("89ab", rune(id[19]))
}

// X1CBaseline returns the capability ceiling module.yaml declares for the X1C monitor module: status refresh, the
// two file reads and the non-sequential upload feature.
//
// It names the reads even while storage is off, so it is not what a session grants: only a session eligible for storage
// gets them. Stock host beta.4 advertises the whole declared baseline for every session regardless, because driverwire
// forwards no ReportsProbe (https://github.com/prusa3d/prusa-connect/issues/247).
func X1CBaseline() connectorapi.Set {
	baseline := connectorapi.Set{VerbSendStateInfo: {Flag: true}, connectorapi.VerbFileUpload: {Flag: true}}
	maps.Copy(baseline, x1cReadCapabilities())
	maps.Copy(baseline, x1cControlCapabilities())
	return baseline
}

// X1CDialect returns the X1C-only read-only dialect matching module.yaml.
func X1CDialect() connectorapi.Dialect {
	names := []string{"IDLE", "BUSY", "PRINTING", "PAUSED", "FINISHED", x1cStoppedState, "ERROR", "UNKNOWN"}
	set := connectorapi.StateSet{}
	for _, name := range names {
		accepts := []connectorapi.Capability{VerbSendStateInfo, connectorapi.VerbSendInfo, connectorapi.VerbSendFileInfo}
		switch name {
		case "PRINTING":
			accepts = append(accepts, VerbPausePrint, VerbStopPrint)
		case "PAUSED":
			accepts = append(accepts, VerbResumePrint, VerbStopPrint)
		}
		set.States = append(set.States, connectorapi.DeviceState{
			Name: connectorapi.StateName(name), DisplayName: name, Accepts: accepts,
		})
		for _, next := range names {
			if name != next {
				set.Transitions = append(set.Transitions, connectorapi.Transition{
					From: connectorapi.StateName(name),
					To:   connectorapi.StateName(next),
				})
			}
		}
	}
	model, _ := modelForProduct(X1CProductName)
	return connectorapi.Dialect{
		Brands: []string{"Bambu Lab"},
		Needs:  connectorapi.NeedsAddress,
		Models: []connectorapi.DeviceModel{model.device},
		States: set,
	}
}

// X1CMonitor monitors the X1 Carbon with optional storage, uploads, camera and print controls. Dispatch is a separate opt-in.
type X1CMonitor struct {
	driver             *Driver
	readOnlyStorage    bool
	allowUploads       bool
	allowPrintControls bool
	allowPrintDispatch bool
	dispatch           x1cDispatchRegistry
	storageRoots       map[string]string // Exact OTA firmware to verified card root.
	jobPrefixes        map[string]string // Exact OTA firmware to verified raw gcode_file prefix of that root.
	openStorage        func(ctx context.Context, address, pin, accessCode string) (x1cReader, error)

	liveCamera    bool
	nativeCamera  NativeCameraConfig
	cameras       *X1CCameras     // nil offers no camera
	cameraScope   context.Context // driver generation; retires camera streams and print controls
	retireCameras context.CancelFunc
}

var _ connectorapi.Outbound = (*X1CMonitor)(nil)

// NewX1C constructs an X1C-only monitor driver with strict settings decoding.
func NewX1C(spec connectorapi.Spec) (connectorapi.Driver, error) {
	cfg := struct {
		Timeout            string `json:"timeout"`
		StaleAfter         string `json:"stale_after"`
		ReadOnlyStorage    bool   `json:"read_only_storage"`
		AllowUploads       bool   `json:"allow_uploads"`
		AllowPrintControls bool   `json:"allow_print_controls"`
		AllowPrintDispatch bool   `json:"allow_print_dispatch"`
		LiveCamera         bool   `json:"live_camera"`
		NativeCamera       string `json:"native_camera"`
	}{}
	if raw := bytes.TrimSpace(spec.Config); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&cfg); err != nil {
			return nil, InvalidConfig.New("cannot decode connector settings")
		}
		if err := dec.Decode(&struct{}{}); err != io.EOF {
			return nil, InvalidConfig.New("cannot decode connector settings")
		}
	}
	native, err := ParseNativeCamera(cfg.NativeCamera)
	if err != nil {
		return nil, err
	}
	d := NewDriver(0)
	for _, setting := range []struct {
		value  string
		target *time.Duration
	}{{cfg.Timeout, &d.timeout}, {cfg.StaleAfter, &d.staleAfter}} {
		if setting.value != "" {
			value, err := time.ParseDuration(setting.value)
			if err != nil || value <= 0 {
				return nil, InvalidConfig.New("timeout and stale_after must be positive durations")
			}
			*setting.target = value
		}
	}
	if spec.Logger != nil {
		d.log = spec.Logger
	}
	monitor := newX1CMonitor(d)
	monitor.readOnlyStorage = cfg.ReadOnlyStorage
	monitor.allowUploads = cfg.AllowUploads
	monitor.allowPrintControls = cfg.AllowPrintControls
	if cfg.AllowPrintDispatch && !cfg.ReadOnlyStorage {
		return nil, InvalidConfig.New("print dispatch requires read_only_storage")
	}
	monitor.allowPrintDispatch = cfg.AllowPrintDispatch
	monitor.liveCamera = cfg.LiveCamera
	monitor.nativeCamera = native
	return monitor, nil
}

// NativeCamera returns the configured binding only when native playback is enabled.
func (d *X1CMonitor) NativeCamera() (NativeCameraConfig, bool) {
	return d.nativeCamera, d.liveCamera && d.nativeCamera.Name != ""
}

// NewX1CDriver constructs an X1C-only monitor driver with a bounded timeout.
func NewX1CDriver(timeout time.Duration) *X1CMonitor {
	return newX1CMonitor(NewDriver(timeout))
}

func newX1CMonitor(driver *Driver) *X1CMonitor {
	scope, retire := context.WithCancel(context.Background())
	return &X1CMonitor{
		driver: driver, storageRoots: x1cVerifiedStorageRoots(), jobPrefixes: x1cVerifiedJobPrefixes(),
		openStorage: openX1CFTPS, cameraScope: scope, retireCameras: retire,
	}
}

// Baseline returns X1CBaseline whatever the settings, matching module.yaml.
func (d *X1CMonitor) Baseline() connectorapi.Set {
	return X1CBaseline()
}

// Connect rejects non-monitoring endpoint options and non-X1C printers before requesting telemetry.
func (d *X1CMonitor) Connect(ctx context.Context, endpoint connectorapi.Endpoint, profile connectorapi.Set) (connectorapi.Session, error) {
	if err := validateX1CEndpointOptions(endpoint.Options); err != nil {
		return nil, err
	}
	return d.driver.connect(ctx, endpoint, profile, d)
}

func validateX1CEndpointOptions(options map[string]string) error {
	for key := range options {
		switch key {
		case "serial", "access_code_file", "tls_fingerprint", "ca_file", "tls_server_name", x1cCameraPinOption:
		default:
			return InvalidConfig.New("unsupported endpoint option for X1C monitor")
		}
	}
	if options["tls_fingerprint"] != "" && options["ca_file"] != "" {
		return InvalidConfig.New("set either tls_fingerprint or ca_file, not both")
	}
	return nil
}
