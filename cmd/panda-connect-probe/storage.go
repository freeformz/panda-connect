package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"net"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/skaronator/panda-connect/internal/bambu"
	"github.com/skaronator/panda-connect/internal/ftps"
	"github.com/skaronator/panda-connect/internal/mqttwire"
	"github.com/skaronator/panda-connect/internal/printertls"
	"github.com/skaronator/panda-connect/internal/secret"
	"github.com/skaronator/panda-connect/internal/telemetry"
	"github.com/skaronator/panda-connect/internal/x1cpreview"
)

const (
	storageFTPSPort         = "990"
	storageHandshakeTimeout = 15 * time.Second
	storageMaxDepth         = 4
	storageMaxPreviews      = 64
)

var (
	firmwarePattern    = regexp.MustCompile(`^[0-9]{2}(\.[0-9]{2}){3}$`)
	previewNamePattern = regexp.MustCompile(`^Metadata/(plate|plate_no_light|top|pick)_[0-9]{1,3}(_small)?\.png$`)
	plateGCodePattern  = regexp.MustCompile(`(?:^|/)Metadata/plate_([1-9][0-9]{0,2})\.gcode$`)
)

// storageReader is the read-only subset of the X1C FTPS transport used by the storage probe.
type storageReader interface {
	List(path string, limit int64) ([]byte, error)
	Retrieve(path string, limit int64) ([]byte, error)
	Close() error
	Diagnostics() ftps.X1CDiagnostics
}

type storageOpener func(ctx context.Context, addr, pin, accessCode string) (storageReader, error)

// openX1CStorage relies on the transport to enforce the pin, PROT P, the data peer and TLS session resumption.
func openX1CStorage(ctx context.Context, addr, pin, accessCode string) (storageReader, error) {
	client, err := ftps.OpenX1C(ctx, addr, pin, accessCode)
	if err != nil {
		return nil, err
	}
	return client, nil
}

type storageProbeOptions struct {
	address  string
	serial   string
	codeFile string
	pin      string
	firmware string // operator-approved OTA firmware
	slice    string // owner-approved existing slice, as an absolute FTPS path
	open     storageOpener
	// jobReport optionally names a file holding one owner-approved raw MQTT job report, compared with slice offline.
	// It never replaces the live identity and idle checks.
	jobReport string

	handshakeTimeout time.Duration
}

// storageProbeReport is the only output of the storage probe. It must never carry the address, serial, pin, access
// code, remote names, job names or transport error text.
type storageProbeReport struct {
	Mode             string               `json:"mode"`
	Result           string               `json:"result"`
	FailedStage      string               `json:"failed_stage,omitempty"`
	IdentityVerified bool                 `json:"identity_verified"`
	Firmware         string               `json:"firmware,omitempty"`
	PrinterState     string               `json:"printer_state,omitempty"`
	FTPSOpened       bool                 `json:"ftps_opened"`
	Transport        *storageTransport    `json:"transport,omitempty"`
	Listings         []storageListing     `json:"listings,omitempty"`
	ListingExample   string               `json:"listing_example,omitempty"`
	ArchiveBytes     int64                `json:"archive_bytes,omitempty"`
	TransferMillis   int64                `json:"transfer_ms,omitempty"`
	Archive          *storageArchive      `json:"archive,omitempty"`
	Preview          *storagePreviewUse   `json:"preview,omitempty"`      // what browsing the slice would show
	IdleJob          *storageJobReference `json:"idle_job,omitempty"`     // from the live idle report
	ApprovedJob      *storageJobReference `json:"approved_job,omitempty"` // from -approved-job-report
}

// storageTransport is what the FTPS transport observed. Every value is a flag, a number or one of a fixed set of words.
type storageTransport struct {
	TLSVersion     string        `json:"tls_version,omitempty"`
	PassiveCommand string        `json:"passive_command,omitempty"`
	DataResumed    bool          `json:"data_resumed"`
	FailedStage    ftps.X1CStage `json:"failed_stage,omitempty"`
	ReplyCode      int           `json:"reply_code,omitempty"`
	Cause          string        `json:"cause,omitempty"`
}

func (t *storageTransport) recordDiagnostics(d ftps.X1CDiagnostics) {
	if d.TLSVersion != 0 {
		t.TLSVersion = tls.VersionName(d.TLSVersion)
	}
	t.PassiveCommand, t.DataResumed = d.PassiveCommand, d.DataResumed
}

// recordFailure keeps only the stage, reply code and known cause of a transport error.
func (t *storageTransport) recordFailure(err error) {
	var failure *ftps.X1CError
	if !errors.As(err, &failure) {
		return
	}
	t.FailedStage, t.ReplyCode = failure.Stage, failure.Reply
	for _, known := range []struct {
		err   error
		cause string
	}{
		{ftps.ErrX1CRequest, "invalid_request"},
		{ftps.ErrX1CPinMismatch, "pin_mismatch"},
		{ftps.ErrX1CCertificateExpired, "certificate_expired"},
		{ftps.ErrX1CDirectory, "directory_unavailable"},
		{ftps.ErrX1CNotResumed, "not_resumed"},
		{ftps.ErrX1CLimit, "limit"},
		{ftps.ErrX1CClosed, "closed"},
		{context.DeadlineExceeded, "timeout"},
		{context.Canceled, "canceled"},
	} {
		if errors.Is(failure, known.err) {
			t.Cause = known.cause
		}
	}
}

type storageListing struct {
	Depth       int `json:"depth"`
	Bytes       int `json:"bytes"`
	Files       int `json:"files"`
	Directories int `json:"directories"`
	Other       int `json:"other"`
}

type storageArchive struct {
	Entries  int              `json:"entries"`
	Previews []storagePreview `json:"previews"`
	OtherPNG int              `json:"other_png_entries"`
}

type storagePreview struct {
	Name  string `json:"name"` // always matches previewNamePattern
	Bytes uint64 `json:"bytes"`
}

// storagePreviewUse is the outcome of the reader's own thumbnail extraction.
type storagePreviewUse struct {
	Usable bool `json:"usable"`
	Width  int  `json:"width,omitempty"`
	Height int  `json:"height,omitempty"`
	Bytes  int  `json:"bytes,omitempty"`
}

// storageJobReference relates one reported gcode_file to the approved slice without quoting it.
type storageJobReference struct {
	GCodeFileForm string             `json:"gcode_file_form"`
	Plate         int                `json:"plate,omitempty"` // only when gcode_file names Metadata/plate_N.gcode
	PlatePreview  *storagePreviewUse `json:"plate_preview,omitempty"`
}

// runStorageProbe verifies identity over MQTT, then lists only the approved slice's ancestors and retrieves only that
// slice. A report is written for every attempt that passes argument validation.
func runStorageProbe(ctx context.Context, opts storageProbeOptions, out io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	address, err := validateMQTTAddress(opts.address)
	if err != nil {
		return err
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return errors.New("address must contain a valid host and port")
	}
	if err := validateSerial(opts.serial); err != nil {
		return err
	}
	if !firmwarePattern.MatchString(opts.firmware) {
		return errors.New("-firmware must be the approved OTA version, such as 00.00.00.00")
	}
	segments, err := approvedSliceSegments(opts.slice)
	if err != nil {
		return err
	}
	if _, err := printertls.Config(map[string]string{"tls_fingerprint": opts.pin}); err != nil {
		return err
	}
	var approvedJob *storageJobReference
	if opts.jobReport != "" {
		gcodeFile, err := readApprovedJobReport(opts.jobReport)
		if err != nil {
			return err
		}
		approvedJob = classifyGCodeFile(gcodeFile, opts.slice)
	}
	code, err := secret.Read(opts.codeFile)
	if err != nil {
		return errors.New("cannot read a nonempty access_code_file (maximum 128 bytes)")
	}

	report := storageProbeReport{Mode: "read-only-storage", Result: "failed", ApprovedJob: approvedJob}
	err = probeStorage(ctx, opts, address, net.JoinHostPort(host, storageFTPSPort), code, segments, &report)
	if err == nil {
		report.Result = "ok"
	}
	if encodeErr := json.NewEncoder(out).Encode(report); encodeErr != nil && err == nil {
		err = errors.New("cannot write storage probe report")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func probeStorage(ctx context.Context, opts storageProbeOptions, mqttAddress, ftpsAddress, code string, segments []string, report *storageProbeReport) (err error) {
	gcodeFile, err := verifyIdlePrinter(ctx, opts, mqttAddress, code, report)
	if err != nil {
		return err
	}
	report.IdleJob = classifyGCodeFile(gcodeFile, opts.slice)

	fail := func(stage, message string) error {
		report.FailedStage = stage
		return errors.New(message)
	}
	ctx, cancel := context.WithTimeout(ctx, ftps.X1COperationTimeout)
	defer cancel()
	started := time.Now()
	pin := strings.ToLower(strings.ReplaceAll(opts.pin, ":", ""))
	// Transport error text is never wrapped or printed; the report keeps only its stage, reply and known cause.
	report.Transport = &storageTransport{}
	reader, openErr := opts.open(ctx, ftpsAddress, pin, code)
	if openErr != nil {
		report.Transport.recordFailure(openErr)
		return fail("ftps_open", "FTPS connection failed; do not retry with a new pin or weaker TLS")
	}
	report.FTPSOpened = true
	defer func() {
		closeErr := reader.Close()
		report.Transport.recordDiagnostics(reader.Diagnostics())
		if closeErr != nil && err == nil {
			err = fail("close", "FTPS session did not close cleanly")
		}
	}()

	var size int64
	for depth, name := range segments {
		// One byte over the reader's bound tells a full listing from a longer one.
		raw, listErr := reader.List("/"+strings.Join(segments[:depth], "/"), ftps.X1CMaxListingBytes+1)
		report.Transport.recordFailure(listErr)
		if errors.Is(listErr, ftps.ErrX1CLimit) || (listErr == nil && len(raw) > ftps.X1CMaxListingBytes) {
			return fail("listing_limit", "FTPS listing exceeds the reader's byte limit")
		}
		if listErr != nil {
			return fail("list", "bounded FTPS LIST failed")
		}
		entries, parseErr := ftps.ParseUnixListing(raw, ftps.X1CMaxListingEntries)
		if errors.Is(parseErr, ftps.ErrUnixListingLimit) {
			return fail("listing_limit", "FTPS listing exceeds the reader's entry limit")
		}
		if parseErr != nil {
			return fail("listing_format", parseErr.Error())
		}
		summary := storageListing{Depth: depth, Bytes: len(raw)}
		for _, entry := range entries {
			switch {
			case entry.Folder():
				summary.Directories++
			case entry.Special():
				summary.Other++
			default:
				summary.Files++
			}
		}
		report.Listings = append(report.Listings, summary)
		if len(entries) == 0 {
			return fail("empty_listing", "FTPS listing is empty; storage media may be missing")
		}
		entry, matches := ftps.LookupUnixEntry(entries, name)
		if matches == 0 {
			return fail("slice_missing", "the approved slice path is not in the FTPS listing")
		}
		if matches > 1 {
			return fail("slice_ambiguous", "the approved slice path is ambiguous in the FTPS listing")
		}
		last := depth == len(segments)-1
		if last {
			size = entry.Size
			date := "YYYY"
			if strings.Contains(entry.YearOrClock, ":") {
				date = "HH:MM"
			}
			report.ListingExample = entry.Mode + " LINKS OWNER GROUP SIZE Mon DD " + date + " NAME"
		}
		if entry.Special() || entry.Folder() == last {
			return fail("slice_type", "the approved slice path contains a link, special file or unexpected entry type")
		}
	}
	if size <= 0 || size > x1cpreview.MaxArchiveBytes {
		return fail("slice_size", "the approved slice is empty or exceeds the 16 MiB archive limit")
	}

	data, retrieveErr := reader.Retrieve(opts.slice, size+1)
	if retrieveErr != nil {
		report.Transport.recordFailure(retrieveErr)
		return fail("retrieve", "bounded FTPS RETR failed")
	}
	if int64(len(data)) != size {
		return fail("retrieve_size", "retrieved size does not match the FTPS listing")
	}
	if ctx.Err() != nil {
		return fail("transfer_timeout", "FTPS transfer exceeded its deadline")
	}
	report.TransferMillis = time.Since(started).Milliseconds()
	report.ArchiveBytes = size

	archive, archiveErr := inspectSliceArchive(data)
	if archiveErr != nil {
		return fail("archive", archiveErr.Error())
	}
	report.Archive = &archive
	preview := slicePreview(opts.slice, data, 0)
	report.Preview = &preview
	for _, job := range []*storageJobReference{report.IdleJob, report.ApprovedJob} {
		if job != nil && job.Plate > 0 {
			use := slicePreview(opts.slice, data, job.Plate)
			job.PlatePreview = &use
		}
	}
	return nil
}

// finishedPrintEvidence holds the raw fields that decide whether a FINISH report is safe. They stay raw so that a
// missing or null value is never mistaken for zero.
type finishedPrintEvidence struct {
	Progress         json.RawMessage `json:"mc_percent"`
	Remaining        json.RawMessage `json:"mc_remaining_time"`
	BedTarget        json.RawMessage `json:"bed_target_temper"`
	NozzleTarget     json.RawMessage `json:"nozzle_target_temper"`
	PrintError       json.RawMessage `json:"print_error"`
	HMS              json.RawMessage `json:"hms"`
	Err              json.RawMessage `json:"err"`
	APError          json.RawMessage `json:"ap_err"`
	MCError          json.RawMessage `json:"mc_err"`
	MCPrintErrorCode json.RawMessage `json:"mc_print_error_code"`
}

// completedSafely requires a completed 100% print, both heater targets zero and no reported error or HMS alert. The
// err, ap_err, mc_err and mc_print_error_code fields are not in every report, so they need to be zero only if present.
func (e finishedPrintEvidence) completedSafely() bool {
	if !reportedAs(e.Progress, 100) {
		return false
	}
	for _, required := range []json.RawMessage{e.Remaining, e.BedTarget, e.NozzleTarget, e.PrintError} {
		if !reportedAs(required, 0) {
			return false
		}
	}
	for _, optional := range []json.RawMessage{e.Err, e.APError, e.MCError, e.MCPrintErrorCode} {
		if len(optional) != 0 && !reportedAs(optional, 0) {
			return false
		}
	}
	var alerts []json.RawMessage
	return json.Unmarshal(e.HMS, &alerts) == nil && alerts != nil && len(alerts) == 0
}

// reportedAs reports whether raw is the number want, given as a JSON number or a numeric string.
func reportedAs(raw json.RawMessage, want float64) bool {
	value, err := strconv.ParseFloat(strings.Trim(string(raw), `"`), 64)
	return err == nil && value == want
}

// verifyIdlePrinter checks the pinned MQTT identity, product, serial and firmware before requesting state, and returns
// the last gcode_file of a printer that is IDLE or has safely finished a print. No FTPS connection exists until it
// succeeds.
func verifyIdlePrinter(ctx context.Context, opts storageProbeOptions, address, code string, report *storageProbeReport) (string, error) {
	timeout := opts.handshakeTimeout
	if timeout <= 0 {
		timeout = storageHandshakeTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	fail := func(stage, message string) (string, error) {
		report.FailedStage = stage
		return "", errors.New(message)
	}
	tlsConfig, err := printertls.Config(map[string]string{"tls_fingerprint": opts.pin})
	if err != nil {
		return fail("mqtt_connect", "invalid certificate pin")
	}
	reports, err := openProbeReports(ctx, address, opts.serial, code, tlsConfig, timeout)
	if err != nil {
		return fail("mqtt_connect", "MQTT connection failed; check network, credentials and certificate")
	}
	defer reports.client.Disconnect(0)
	// identify returns fixed messages that carry no printer-reported values.
	identity, _, err := reports.identify(ctx)
	if err != nil {
		return fail("identity", err.Error())
	}
	if identity.productName != bambu.X1CProductName {
		return fail("product", "reported product is not "+bambu.X1CProductName)
	}
	if identity.firmware != opts.firmware {
		return fail("firmware", "reported OTA firmware does not match the approved -firmware")
	}
	report.IdentityVerified = true
	report.Firmware = opts.firmware

	requested := time.Now()
	if err := reports.publish(ctx, "pushing", "pushall"); err != nil {
		return fail("state", "cannot request printer state")
	}
	parser := telemetry.NewStandard(telemetry.StandardOptions{SingleNozzle: true, AllowUnmarkedSnapshot: true})
	for {
		select {
		case frame := <-reports.incoming:
			_, full, _, err := parser.Parse(frame.data)
			if err != nil {
				return fail("state", "printer sent a malformed state report")
			}
			if !full {
				continue
			}
			var status struct {
				Print struct {
					State     string `json:"gcode_state"`
					GCodeFile string `json:"gcode_file"`
					finishedPrintEvidence
				} `json:"print"`
			}
			if err := json.Unmarshal(frame.data, &status); err != nil {
				return fail("state", "printer sent a malformed state report")
			}
			switch status.Print.State {
			case "IDLE":
			case "FINISH":
				// A report queued before pushall was requested says nothing about the heaters now.
				if frame.at.Before(requested) {
					continue
				}
				if !status.Print.completedSafely() {
					return fail("not_idle", "finished print is not verifiably complete, with heaters off and no errors")
				}
			default:
				return fail("not_idle", "printer is not idle")
			}
			report.PrinterState = status.Print.State
			return status.Print.GCodeFile, nil
		case <-ctx.Done():
			return fail("state", "printer state timed out")
		case <-reports.done:
			return fail("state", "printer disconnected before reporting its state")
		}
	}
}

// approvedSliceSegments validates the operator's absolute FTPS path to one existing 3MF slice.
func approvedSliceSegments(slice string) ([]string, error) {
	invalid := errors.New("-approved-slice must be an absolute .3mf path of at most 4 plain segments")
	rest, absolute := strings.CutPrefix(slice, "/")
	if !absolute || !strings.HasSuffix(rest, ".3mf") {
		return nil, invalid
	}
	segments := strings.Split(rest, "/")
	if len(segments) > storageMaxDepth || slices.ContainsFunc(segments, func(s string) bool {
		return !ftps.ValidX1CSegment(s)
	}) {
		return nil, invalid
	}
	return segments, nil
}

// inspectSliceArchive reads only the ZIP directory; no member is decompressed or extracted.
func inspectSliceArchive(data []byte) (storageArchive, error) {
	reader, err := x1cpreview.Open(data)
	if err != nil {
		return storageArchive{}, err
	}
	archive := storageArchive{Entries: len(reader.File), Previews: []storagePreview{}}
	for _, file := range reader.File {
		switch {
		case previewNamePattern.MatchString(file.Name):
			if len(archive.Previews) >= storageMaxPreviews {
				return storageArchive{}, errors.New("approved slice has too many preview entries")
			}
			archive.Previews = append(archive.Previews, storagePreview{Name: file.Name, Bytes: file.UncompressedSize64})
		case strings.HasSuffix(strings.ToLower(file.Name), ".png"):
			archive.OtherPNG++
		}
	}
	return archive, nil
}

// slicePreview extracts plate's thumbnail as the reader would, which previews only .gcode.3mf files. Plate 0 is the sole
// plate.
func slicePreview(slice string, archive []byte, plate int) storagePreviewUse {
	if !strings.HasSuffix(strings.ToLower(slice), ".gcode.3mf") {
		return storagePreviewUse{}
	}
	data := x1cpreview.PNG(archive, plate)
	config, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return storagePreviewUse{}
	}
	return storagePreviewUse{Usable: true, Width: config.Width, Height: config.Height, Bytes: len(data)}
}

// readApprovedJobReport returns print.gcode_file from a file holding exactly one raw MQTT report. Its error quotes
// neither the file's name nor its content.
func readApprovedJobReport(name string) (string, error) {
	invalid := errors.New("-approved-job-report must be a regular file of at most 256 KiB holding one JSON report with print.gcode_file")
	// Check the type first: opening a pipe would block.
	if info, err := os.Stat(name); err != nil || !info.Mode().IsRegular() {
		return "", invalid
	}
	file, err := os.Open(name)
	if err != nil {
		return "", invalid
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, mqttwire.MaxPayloadBytes+1))
	if err != nil || len(data) > mqttwire.MaxPayloadBytes {
		return "", invalid
	}
	var report struct {
		Print struct {
			GCodeFile string `json:"gcode_file"`
		} `json:"print"`
	}
	if err := json.Unmarshal(data, &report); err != nil || report.Print.GCodeFile == "" {
		return "", invalid
	}
	return report.Print.GCodeFile, nil
}

// classifyGCodeFile compares gcode_file with the approved slice as text only; the reported string is never returned.
func classifyGCodeFile(gcodeFile, slice string) *storageJobReference {
	job := &storageJobReference{GCodeFileForm: "other"}
	switch {
	case gcodeFile == "":
		job.GCodeFileForm = "empty"
	case gcodeFile == slice:
		job.GCodeFileForm = "absolute_path"
	case gcodeFile == strings.TrimPrefix(slice, "/"):
		// A root-level slice's relative path is also its basename.
		job.GCodeFileForm = "relative_path"
	case gcodeFile == path.Base(slice):
		job.GCodeFileForm = "basename"
	case path.Base(gcodeFile) == path.Base(slice):
		job.GCodeFileForm = "basename_under_other_directory"
	}
	if match := plateGCodePattern.FindStringSubmatch(gcodeFile); match != nil {
		job.GCodeFileForm = "plate_gcode"
		job.Plate, _ = strconv.Atoi(match[1])
	}
	return job
}
