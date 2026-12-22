package bambu

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/extension"
)

const (
	// X1CModuleName is the short module name for the out-of-process X1C monitor.
	X1CModuleName = "panda-connect"
	// X1CModuleVersion is the version declared in the module manifest and plugin info.
	X1CModuleVersion = extension.Version("0.1.1")
	// X1CProductName is the exact ota.product_name reported by the X1 Carbon.
	X1CProductName = "Bambu Lab X1-Carbon"
)

// X1CBaseline returns the capability ceiling module.yaml declares for the X1C monitor module: status refresh and the
// two file reads.
//
// It names the reads even while storage is off, so it is not what a session grants: only a session eligible for storage
// gets them. Stock host beta.4 advertises the whole declared baseline for every session regardless, because driverwire
// forwards no ReportsProbe (https://github.com/prusa3d/prusa-connect/issues/247).
func X1CBaseline() connectorapi.Set {
	baseline := connectorapi.Set{VerbSendStateInfo: {Flag: true}}
	maps.Copy(baseline, x1cReadCapabilities())
	return baseline
}

// X1CDialect returns the X1C-only read-only dialect matching module.yaml.
func X1CDialect() connectorapi.Dialect {
	names := []string{"IDLE", "BUSY", "PRINTING", "PAUSED", "FINISHED", "ERROR", "UNKNOWN"}
	set := connectorapi.StateSet{}
	for _, name := range names {
		set.States = append(set.States, connectorapi.DeviceState{
			Name:        connectorapi.StateName(name),
			DisplayName: name,
			Accepts: []connectorapi.Capability{
				VerbSendStateInfo, connectorapi.VerbSendInfo, connectorapi.VerbSendFileInfo,
			},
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

// X1CMonitor is an outbound driver restricted to read-only X1 Carbon monitoring.
type X1CMonitor struct {
	driver          *Driver
	readOnlyStorage bool
	storageRoots    map[string]string // Exact OTA firmware to verified card root.
	jobPrefixes     map[string]string // Exact OTA firmware to verified raw gcode_file prefix of that root.
	openStorage     func(ctx context.Context, address, pin, accessCode string) (x1cReader, error)
}

var _ connectorapi.Outbound = (*X1CMonitor)(nil)

// NewX1C constructs an X1C-only monitor driver with strict settings decoding.
func NewX1C(spec connectorapi.Spec) (connectorapi.Driver, error) {
	cfg := struct {
		Timeout         string `json:"timeout"`
		StaleAfter      string `json:"stale_after"`
		ReadOnlyStorage bool   `json:"read_only_storage"`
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
	return monitor, nil
}

// NewX1CDriver constructs an X1C-only monitor driver with a bounded timeout.
func NewX1CDriver(timeout time.Duration) *X1CMonitor {
	return newX1CMonitor(NewDriver(timeout))
}

func newX1CMonitor(driver *Driver) *X1CMonitor {
	return &X1CMonitor{
		driver: driver, storageRoots: x1cVerifiedStorageRoots(), jobPrefixes: x1cVerifiedJobPrefixes(),
		openStorage: openX1CFTPS,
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
		case "serial", "access_code_file", "tls_fingerprint", "ca_file", "tls_server_name":
		default:
			return InvalidConfig.New("unsupported endpoint option for X1C monitor")
		}
	}
	if options["tls_fingerprint"] != "" && options["ca_file"] != "" {
		return InvalidConfig.New("set either tls_fingerprint or ca_file, not both")
	}
	return nil
}
