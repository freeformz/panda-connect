package bambu

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
	"github.com/prusa3d/prusa-connect/sdk/fault"
)

// startX1CFTPS serves ftpsServer's certificate on a test port and returns a synthetic storage monitor whose real FTPS
// opener is redirected from port 990 to it. ftpsServer is p unless the FTPS certificate must differ from MQTT's.
func startX1CFTPS(t *testing.T, p, ftpsServer *fakePrinter) (*X1CMonitor, *fakeFTPS) {
	t.Helper()
	card := startFTPS(t, ftpsServer)
	port := ftpsServer.endpoint.Options["ftps_port"]
	// The X1C monitor refuses the H3C endpoint options the shared fake sets.
	delete(p.endpoint.Options, "ftps_port")
	delete(p.endpoint.Options, "allow_uploads")
	d := NewX1CDriver(5 * time.Second)
	d.readOnlyStorage = true
	d.openStorage = func(ctx context.Context, address, pin, accessCode string) (x1cReader, error) {
		host, requested, err := net.SplitHostPort(address)
		if err != nil || requested != x1cFTPSPort {
			t.Errorf("storage dialed %q, want port %s", address, x1cFTPSPort)
		}
		return openX1CFTPS(ctx, net.JoinHostPort(host, port), pin, accessCode)
	}
	return d, card
}

func TestX1CStorageBrowseAndThumbnailOverWire(t *testing.T) {
	p := x1cFake(t, "x1c-running.synthetic.json")
	d, card := startX1CFTPS(t, p, p)
	picture := x1cPNG(t)
	archive := x1cArchive(t, map[string][]byte{"Metadata/plate_1.png": picture})
	card.files["/model.gcode.3mf"] = archive
	card.files["/cache/other.gcode.3mf"] = archive
	card.files["/private.3mf"] = archive

	wireDriver, _, _, _ := startX1CWire(t, d)
	s, err := wireDriver.Connect(t.Context(), p.endpoint, d.Baseline())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	files, ok := s.(connectorapi.Filesystem)
	if !ok {
		t.Fatal("eligible wire session exposes no Filesystem")
	}
	storages, err := files.Storages(t.Context())
	if err != nil || len(storages) != 1 || storages[0].Name != storageName || !storages[0].ReadOnly {
		t.Fatalf("storages: %+v %v", storages, err)
	}
	listing, err := files.List(t.Context(), storageName)
	if err != nil || len(listing.Entries) != 1 || listing.Entries[0].Path != "sdcard/model.gcode.3mf" ||
		listing.Entries[0].Size != int64(len(archive)) || listing.Entries[0].Preview != nil {
		t.Fatalf("listing: %+v %v", listing, err)
	}
	for _, hidden := range []string{"sdcard/cache", "sdcard/cache/other.gcode.3mf", "sdcard/private.3mf"} {
		if _, err := files.List(t.Context(), hidden); !fault.HasCode(err, connectorapi.ListingRefused.Code()) {
			t.Fatalf("hidden path %s: %v", hidden, err)
		}
	}
	card.mu.Lock()
	browsed := slices.Clone(card.verbs)
	card.mu.Unlock()
	if slices.Contains(browsed, "RETR") {
		t.Fatalf("directory browsing retrieved content: %v", browsed)
	}
	file, err := files.List(t.Context(), "sdcard/model.gcode.3mf")
	if err != nil || !bytes.Equal(file.Directory.Preview, picture) {
		t.Fatalf("thumbnail: %d preview bytes, %v", len(file.Directory.Preview), err)
	}

	card.mu.Lock()
	defer card.mu.Unlock()
	readOnly := []string{"USER", "PASS", "PBSZ", "PROT", "TYPE", "EPSV", "LIST", "RETR"}
	if slices.ContainsFunc(card.verbs, func(verb string) bool { return !slices.Contains(readOnly, verb) }) {
		t.Fatalf("unexpected FTP commands: %v", card.verbs)
	}
	if len(card.files) != 3 || !bytes.Equal(card.files["/model.gcode.3mf"], archive) {
		t.Fatal("card content changed")
	}
}

func TestX1CStorageWrongFTPSPinOverWire(t *testing.T) {
	p := x1cFake(t, "x1c-running.synthetic.json")
	// The pin matches MQTT, and FTPS presents another certificate.
	other := &fakePrinter{
		certificate: selfSignedCertificate(t), endpoint: connectorapi.Endpoint{Options: map[string]string{}},
	}
	d, card := startX1CFTPS(t, p, other)
	wireDriver, _, _, _ := startX1CWire(t, d)
	s, err := wireDriver.Connect(t.Context(), p.endpoint, d.Baseline())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	files, ok := s.(connectorapi.Filesystem)
	if !ok {
		t.Fatal("eligible wire session exposes no Filesystem")
	}
	// The host only knows faults the SDK registers, so it keeps this code instead of answering an undocumented error.
	storages, err := files.Storages(t.Context())
	if !fault.HasCode(err, connectorapi.ListingRefused.Code()) || len(storages) != 0 {
		t.Fatalf("storages: %+v %v", storages, err)
	}
	if _, err := files.List(t.Context(), "sdcard/model.gcode.3mf"); !fault.HasCode(err, connectorapi.ListingRefused.Code()) {
		t.Fatalf("list: %v", err)
	}
	if got := card.requests.Load(); got != 0 {
		t.Fatalf("sent %d FTP commands to an unpinned server", got)
	}
}

func selfSignedCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}
