package bambu

import (
	"context"
	"net"
	"net/netip"
	"sync"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/skaronator/panda-connect/internal/printertls"
	"github.com/skaronator/panda-connect/internal/x1ccamera"
)

const (
	// X1CCameraFirmware is the only ota.sw_ver whose camera live view is supported.
	X1CCameraFirmware = "01.12.01.00"
	// x1cCameraPinOption is the endpoint option holding the camera certificate pin. It never defaults to the MQTT pin.
	x1cCameraPinOption = "camera_tls_fingerprint"
)

// X1CCameraSource builds the source of one camera feed. It must not contact the camera before the source runs.
type X1CCameraSource func(host, pin, accessCodeFile string) func(context.Context, func(x1ccamera.Unit) error) error

// X1CCameras records the connected X1C monitor sessions of a module by serial, to find the camera of a printer. It
// holds no video itself and outlives the drivers of successive configurations. It is safe for concurrent use.
type X1CCameras struct {
	source X1CCameraSource

	mu       sync.Mutex
	sessions map[string]map[*x1cCameraSession]struct{}
}

// x1cCameraSession is one connected session. Sessions without a camera are recorded too, to detect duplicate serials.
type x1cCameraSession struct {
	life  context.Context // ends with the MQTT session
	scope context.Context // ends when the driver of the session is retired
	feed  *x1ccamera.Feed // nil without an eligible camera
}

// NewX1CCameras returns an empty record. A nil source selects x1ccamera.CameraSource.
func NewX1CCameras(source X1CCameraSource) *X1CCameras {
	if source == nil {
		source = x1ccamera.CameraSource
	}
	return &X1CCameras{source: source, sessions: make(map[string]map[*x1cCameraSession]struct{})}
}

// Feed returns the camera of the printer with this serial. It fails closed: there is none unless exactly one connected
// session has the serial, and that one has an eligible camera which was not retired. The caller must authorize the
// viewer and call Feed again for every request.
func (c *X1CCameras) Feed(serial string) (*x1ccamera.Feed, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var found *x1cCameraSession
	for session := range c.sessions[serial] {
		if session.life.Err() != nil {
			continue // ended, and about to be removed
		}
		if found != nil {
			return nil, false
		}
		found = session
	}
	if found == nil || found.feed == nil || found.scope.Err() != nil {
		return nil, false
	}
	return found.feed, true
}

// add records a session until it ends, and then calls release.
func (c *X1CCameras) add(serial string, session *x1cCameraSession, release func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessions[serial] == nil {
		c.sessions[serial] = make(map[*x1cCameraSession]struct{})
	}
	c.sessions[serial][session] = struct{}{}
	context.AfterFunc(session.life, func() {
		release()
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.sessions[serial], session)
		if len(c.sessions[serial]) == 0 {
			delete(c.sessions, serial)
		}
	})
}

// UseCameras records the sessions this driver connects from now on. Call it before the first Connect.
func (d *X1CMonitor) UseCameras(cameras *X1CCameras) { d.cameras = cameras }

// RetireCameras permanently revokes camera streams, uploads, print controls and starts but leaves monitoring connected.
// A replaced driver must be retired, as its sessions were opened under other settings.
func (d *X1CMonitor) RetireCameras() { d.retireCameras() }

// registerCamera records a session whose identity and initial state are verified. It never contacts the camera.
func (d *X1CMonitor) registerCamera(s *Session, address string, options map[string]string) {
	if d.cameras == nil {
		return
	}
	session := &x1cCameraSession{life: s.life, scope: d.cameraScope}
	release := func() {}
	if host, pin, ok := d.cameraTarget(s.identity.Firmware, address, options); ok {
		ctx, cancel := context.WithCancel(s.life)
		stop := context.AfterFunc(d.cameraScope, cancel)
		release = func() { stop(); cancel() }
		session.feed = x1ccamera.NewFeed(ctx, d.cameras.source(host, pin, options["access_code_file"]))
	}
	d.cameras.add(s.serial, session, release)
}

// cameraTarget returns where a session may reach its camera. That needs the operator's opt-in, the verified firmware,
// a pinned MQTT certificate, a separately configured camera pin and a literal private IPv4 printer address, or exactly
// 127.0.0.1 for the synthetic harness. address was validated by mqttAddress.
func (d *X1CMonitor) cameraTarget(
	firmware connectorapi.FirmwareLabel, address string, options map[string]string,
) (host, pin string, eligible bool) {
	pin = options[x1cCameraPinOption]
	if !d.liveCamera || firmware.String() != X1CCameraFirmware || options["tls_fingerprint"] == "" || pin == "" {
		return "", "", false
	}
	if _, err := printertls.Config(map[string]string{"tls_fingerprint": pin}); err != nil {
		return "", "", false
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return "", "", false
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Is4() || !ip.IsPrivate() && ip != netip.AddrFrom4([4]byte{127, 0, 0, 1}) {
		return "", "", false
	}
	return host, pin, true
}
