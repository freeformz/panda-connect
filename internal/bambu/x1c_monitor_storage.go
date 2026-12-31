package bambu

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/fault"
	"github.com/skaronator/panda-connect/internal/ftps"
)

// x1cReadCapabilities are the two reads the host checks before it calls Storages or List. The path is optional, as the
// empty path lists the storages, so a connect profile without that argument keeps the verb.
func x1cReadCapabilities() connectorapi.Set {
	return connectorapi.Set{
		connectorapi.VerbSendInfo:     {Flag: true},
		connectorapi.VerbSendFileInfo: {Flag: true},
		connectorapi.ArgumentKey(connectorapi.VerbSendFileInfo, "path"): {
			Flag: true, Kind: connectorapi.KindString, HasLimit: true, Limit: 1024,
		},
	}
}

// x1cStorageSession adds only card browsing to the monitor session. Do stays limited to status refresh although the
// capability set names the two reads.
type x1cStorageSession struct {
	monitorSession
	connectorapi.Filesystem
}

// x1cUploadStorageSession adds Transfers only after every upload gate is satisfied. Noneligible sessions use the
// read-only base type and therefore do not expose a Transfers method set.
type x1cUploadStorageSession struct {
	x1cStorageSession
	*x1cTransfers
}

// Send preserves the SDK's transfer classifications across driverwire. A bare sentinel becomes an internal server
// error on beta.4. Do not include remote paths, printer responses or content in the detail.
func (s x1cUploadStorageSession) Send(ctx context.Context, up connectorapi.Upload) error {
	err := s.x1cTransfers.Send(ctx, up)
	switch {
	case errors.Is(err, connectorapi.ErrTransferBusy):
		return connectorapi.TransferBusy.New("another upload is in progress").Wrap(err)
	case errors.Is(err, connectorapi.ErrTransferRefused):
		return connectorapi.TransferRefused.New("upload refused; inspect the card before any further action").Wrap(err)
	case errors.Is(err, connectorapi.ErrTransferFailed), errors.Is(err, context.DeadlineExceeded):
		return connectorapi.TransferFailed.New("upload not confirmed; inspect the card before any further action").Wrap(err)
	default:
		return err
	}
}

// Do leaves file reads to Filesystem. Session.Do checks the granted verbs, arguments and active job.
func (s x1cStorageSession) Do(ctx context.Context, cmd connectorapi.Command) (connectorapi.Result, error) {
	if cmd.Verb != VerbSendStateInfo && cmd.Verb != VerbPausePrint && cmd.Verb != VerbResumePrint && cmd.Verb != VerbStopPrint {
		return connectorapi.Result{}, connectorapi.CapabilityNotSupported.
			New("the X1C monitor runs no command but a status refresh or guarded print control").
			With(fault.StringParam("verb", cmd.Verb.String()))
	}
	return s.monitorSession.Do(ctx, cmd)
}

// storageRoot returns the card root and read capabilities of a session that may browse storage. That needs the
// operator's opt-in, a verified firmware, a pinned printer certificate and a connect profile granting both reads. A
// CA-only endpoint stays monitoring-only.
func (d *X1CMonitor) storageRoot(
	firmware connectorapi.FirmwareLabel, options map[string]string, profile connectorapi.Set,
) (root string, grant connectorapi.Set, eligible bool) {
	root = d.storageRoots[firmware.String()]
	grant = x1cReadCapabilities().Intersect(profile)
	eligible = d.readOnlyStorage && root == "/" && options["tls_fingerprint"] != "" &&
		grant.Has(connectorapi.VerbSendInfo) && grant.Has(connectorapi.VerbSendFileInfo)
	return root, grant, eligible
}

// uploadEligible is stricter than read-only storage. Uploads are available only when the module has opted in, the
// endpoint is a literal RFC1918 IPv4 address with a certificate pin, the firmware is in the exact verified table, and
// the host profile grants the non-sequential upload feature. Endpoint options never opt uploads in.
func (d *X1CMonitor) uploadEligible(
	firmware connectorapi.FirmwareLabel, address string, options map[string]string, profile connectorapi.Set,
) bool {
	root := d.storageRoots[firmware.String()]
	return d.readOnlyStorage && d.allowUploads && root == "/" && firmware.String() == "01.12.01.00" &&
		x1cPrivateIPv4(address) && options["tls_fingerprint"] != "" && profile.Has(connectorapi.VerbFileUpload) &&
		!profile.Has(connectorapi.VerbFileUploadSequential)
}

func x1cPrivateIPv4(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Is4() && (ip.IsPrivate() || ip.IsLoopback())
}

// storageTelemetryFor selects the job path mapping and card signal of an eligible session. A storage session
// publishes only paths under the prefix verified for its firmware, independently of any card presence reports.
func (d *X1CMonitor) storageTelemetryFor(
	firmware connectorapi.FirmwareLabel, options map[string]string, profile connectorapi.Set,
) (func(string) (string, bool), *x1cMedia) {
	if _, _, eligible := d.storageRoot(firmware, options, profile); !eligible {
		return nil, nil
	}
	var media *x1cMedia
	if firmware.String() == "01.12.01.00" { // print.sdcard verified with and without media on this firmware only.
		media = &x1cMedia{removed: make(chan struct{}), unsafe: make(chan struct{})}
	}
	prefix := d.jobPrefixes[firmware.String()]
	return func(raw string) (string, bool) { return x1cJobPath(prefix, raw) }, media
}

// x1cJobPath maps a raw gcode_file under the verified prefix to a path on the sdcard mount. It only compares text: it
// never asks the printer, and rejects traversal, wildcards and anything the storage reader would not accept.
func x1cJobPath(prefix, raw string) (string, bool) {
	if !strings.HasPrefix(prefix, "/") || !strings.HasSuffix(prefix, "/") {
		return "", false
	}
	rest, found := strings.CutPrefix(raw, prefix)
	if !found || x1cGlob(rest) || strings.Count(rest, "/") >= x1cMaxDepth {
		return "", false
	}
	mapped := storageName + "/" + rest
	if _, err := storagePath(mapped, false); err != nil {
		return "", false
	}
	return mapped, true
}

// storageFor returns the card reader and added capabilities of an identified X1C session, or nils if it may not browse
// storage. It never dials: the reader opens FTPS on demand.
func (d *X1CMonitor) storageFor(
	s *Session, address string, options map[string]string, profile connectorapi.Set,
) (connectorapi.Filesystem, connectorapi.Set) {
	root, grant, eligible := d.storageRoot(s.identity.Firmware, options, profile)
	if !eligible {
		return nil, nil
	}
	pin, secretFile := options["tls_fingerprint"], options["access_code_file"]
	host, _, _ := net.SplitHostPort(address) // mqttAddress has already validated it.
	ftpsAddress, open := net.JoinHostPort(host, x1cFTPSPort), d.openStorage
	storage := newX1CStorage(s.done, root, func(ctx context.Context) (x1cReader, error) {
		code, err := readSecret(secretFile)
		if err != nil {
			return nil, x1cRefused("cannot read printer access-code file")
		}
		return open(ctx, ftpsAddress, pin, code)
	})
	storage.media = s.x1cMedia
	storage.scope = d.cameraScope
	storage.refreshUpload = func(ctx context.Context) error {
		return x1cRefreshed(s.refresh(ctx))
	}
	storage.uploadOptIn = d.uploadEligible(s.identity.Firmware, address, options, profile)
	if storage.uploadOptIn {
		grant[connectorapi.VerbFileUpload] = connectorapi.Value{Flag: true}
		// Retiring this driver cancels in-flight uploads. Release the callback when the session ends.
		stopRetirement := context.AfterFunc(d.cameraScope, s.x1cMedia.invalidate)
		context.AfterFunc(s.life, func() { stopRetirement() })
	}
	return storage, grant
}

// x1cRefreshed requires both an error-free and an OK status refresh.
func x1cRefreshed(result connectorapi.Result, err error) error {
	if err == nil && !result.OK {
		return x1cRefused("printer status refresh was not confirmed")
	}
	return err
}

func openX1CFTPS(ctx context.Context, address, pin, accessCode string) (x1cReader, error) {
	client, err := ftps.OpenX1C(ctx, address, pin, accessCode)
	if err != nil {
		return nil, err // Never return a typed nil reader.
	}
	return client, nil
}

func openX1CFTPSWriter(ctx context.Context, address, pin, accessCode string) (x1cWriter, error) {
	writer, err := ftps.OpenX1CWriter(ctx, address, pin, accessCode)
	if err != nil {
		return nil, err // Never return a typed nil writer.
	}
	return writer, nil
}
