// Package x1cdispatch contains the offline-only 0.7.0 X1 Carbon dispatch
// preflight prototype. It validates operator-provided evidence and builds no
// device command, wire frame, or payload.
package x1cdispatch

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/skaronator/panda-connect/internal/x1cupload"
)

const (
	// GCode3MF is the only artifact format this prototype accepts.
	GCode3MF          = "gcode.3mf"
	maxUsedFilaments  = 8
	maxNozzleDiameter = 10 // generic sanity bound; not a vendor capability claim
	// X1CProfile values are exact captured profile identities, not inferred
	// aliases or manufacturer codes.
	X1CVendor  = "Bambu Lab"
	X1CProduct = "Bambu Lab X1-Carbon"
	X1CModel   = "X1 Carbon"
)

var (
	ErrNotConfirmed     = errors.New("slice was not explicitly user-confirmed")
	ErrNotVerified      = errors.New("slice evidence is not independently verified")
	ErrWrongFormat      = errors.New("artifact is not a .gcode.3mf slice")
	ErrWrongPlate       = errors.New("artifact is not the confirmed single plate")
	ErrWrongProfile     = errors.New("slice profile is not the exact X1 Carbon profile")
	ErrStale            = errors.New("receipt or inventory evidence is stale")
	ErrReceiptMismatch  = errors.New("current receipt does not identify the confirmed artifact")
	ErrUnknownEvidence  = errors.New("required evidence is absent or unknown")
	ErrAmbiguousMapping = errors.New("filament-to-inventory mapping is ambiguous")
	ErrNoInventory      = errors.New("no independently verified active inventory mapping exists")
	ErrSelection        = errors.New("an explicit user-selected inventory mapping is required")
	ErrAttemptExists    = errors.New("a local attempt already exists for this receipt")
	ErrInvalidAttempt   = errors.New("attempt state cannot be advanced")
)

// Profile is an exact slicer/printer profile identity. Empty fields are never
// treated as wildcards.
type Profile struct {
	Vendor  string
	Product string
	Model   string
}

var x1cProfile = Profile{Vendor: X1CVendor, Product: X1CProduct, Model: X1CModel}

// X1CProfile returns the exact profile identity accepted by this prototype.
func X1CProfile() Profile { return x1cProfile }

func (p Profile) equal(other Profile) bool {
	return p == other
}

// Filament is one used filament recorded by the verified slice. ID is opaque:
// this package never invents or normalizes vendor filament codes.
type Filament struct {
	ID             string
	Material       string
	NozzleDiameter float64
}

// Receipt is a local, user-confirmed receipt for one exact sliced artifact and
// plate. Verified must mean that the archive and plate metadata were checked by
// the caller; this package does not trust a filename or parse untrusted archives.
type Receipt struct {
	ID                string
	PrinterID         string
	SessionID         string
	InventoryRevision string
	Path              string
	SHA256            string
	Size              int64
	Format            string
	Plate             int
	SinglePlate       bool
	Profile           Profile
	UsedFilaments     []Filament
	UserConfirmed     bool
	Verified          bool
	CreatedAt         time.Time
}

// CurrentReceipt is a fresh local observation of the receipt selected for an
// attempt. Identity and all artifact identity fields must match Receipt.
type CurrentReceipt struct {
	ID                string
	PrinterID         string
	SessionID         string
	InventoryRevision string
	Path              string
	SHA256            string
	Size              int64
	ObservedAt        time.Time
}

// DeviceEvidence is a fresh, verified local observation of the selected
// printer/session. The Known fields make omitted negative evidence fail closed.
type DeviceEvidence struct {
	PrinterID      string
	SessionID      string
	NozzleDiameter float64
	ObservedAt     time.Time
	Verified       bool
	Connected      bool
	State          string
	ActiveJobKnown bool
	ActiveJob      bool
	ErrorKnown     bool
	HasError       bool
	TransferKnown  bool
	TransferActive bool
}

// Slot is independently verified inventory evidence. Labels are deliberately
// restricted to the neutral A1-B4 vocabulary; no Bambu/AMS code is inferred.
type Slot struct {
	Label          string
	FilamentID     string
	Material       string
	NozzleDiameter float64
	Verified       bool
	Active         bool
}

// External is explicit evidence for one external spool. It is never inferred
// from an active feed, a missing slot, or any other telemetry.
type External struct {
	FilamentID     string
	Material       string
	NozzleDiameter float64
	Verified       bool
	Active         bool
}

// Inventory is an independently verified, active inventory snapshot. Revision
// identifies the snapshot locally; it is not a vendor revision or wire code.
type Inventory struct {
	PrinterID  string
	SessionID  string
	Revision   string
	ObservedAt time.Time
	Verified   bool
	// Active is an explicit caller assertion that this is the inventory used
	// for the attempt; it is never inferred from a feed or a missing slot.
	Active   bool
	Slots    []Slot
	External *External
}

// Request is all evidence needed by Preflight. Now and MaxAge are explicit so
// tests and callers cannot silently use an ambient clock or freshness policy.
// Selection is the operator's explicit mapping choice. Source is an A1-B4
// label or "external"; it is never derived from a matching filament ID.
type Selection struct {
	InventoryRevision string
	FilamentID        string
	Source            string
}

type Request struct {
	Receipt   Receipt
	Current   CurrentReceipt
	Device    DeviceEvidence
	Inventory Inventory
	Selected  []Selection
	Now       time.Time
	MaxAge    time.Duration
}

// Mapping is an exact mapping of one used slice filament to one inventory
// source. Source is either an A1-B4 slot label or the literal "external".
type Mapping struct {
	FilamentID string
	Source     string
}

// Plan is a pure, local result. It is not a command and cannot be sent to a
// printer by this package.
type Plan struct {
	ReceiptID string
	Path      string
	Mappings  []Mapping
}

// Preflight validates every required piece of evidence and returns a local
// mapping plan. Unknown, missing, stale, inconsistent, or ambiguous evidence
// always fails closed.
func Preflight(r Request) (Plan, error) {
	if r.MaxAge <= 0 || r.Now.IsZero() {
		return Plan{}, ErrUnknownEvidence
	}
	if !r.Receipt.UserConfirmed {
		return Plan{}, ErrNotConfirmed
	}
	if !r.Receipt.Verified {
		return Plan{}, ErrNotVerified
	}
	if r.Receipt.Format != GCode3MF || r.Receipt.Path != path.Base(r.Receipt.Path) ||
		!x1cupload.ValidName(r.Receipt.Path) || r.Receipt.Size <= 0 || r.Receipt.Size > x1cupload.MaxBytes {
		return Plan{}, ErrWrongFormat
	}
	if r.Receipt.Plate != 1 || !r.Receipt.SinglePlate {
		return Plan{}, ErrWrongPlate
	}
	if !r.Receipt.Profile.equal(x1cProfile) {
		return Plan{}, ErrWrongProfile
	}
	if !validID(r.Receipt.ID) || !validID(r.Receipt.PrinterID) || !validID(r.Receipt.SessionID) ||
		!validID(r.Receipt.InventoryRevision) || !validID(r.Current.ID) || !validID(r.Current.PrinterID) ||
		!validID(r.Current.SessionID) || !validID(r.Current.InventoryRevision) || !validDigest(r.Receipt.SHA256) ||
		!validDigest(r.Current.SHA256) || r.Current.Path == "" || r.Current.Size <= 0 {
		return Plan{}, ErrUnknownEvidence
	}
	if r.Receipt.ID != r.Current.ID || r.Receipt.PrinterID != r.Current.PrinterID ||
		r.Receipt.SessionID != r.Current.SessionID || r.Receipt.InventoryRevision != r.Current.InventoryRevision ||
		r.Receipt.Path != r.Current.Path || !strings.EqualFold(r.Receipt.SHA256, r.Current.SHA256) ||
		r.Receipt.Size != r.Current.Size {
		return Plan{}, ErrReceiptMismatch
	}
	if !validID(r.Device.PrinterID) || !validID(r.Device.SessionID) || !r.Device.Verified || !r.Device.Connected ||
		r.Device.PrinterID != r.Receipt.PrinterID || r.Device.SessionID != r.Receipt.SessionID ||
		(r.Device.State != "IDLE" && r.Device.State != "FINISHED") || !r.Device.ActiveJobKnown || r.Device.ActiveJob ||
		!r.Device.ErrorKnown || r.Device.HasError || !r.Device.TransferKnown || r.Device.TransferActive {
		return Plan{}, ErrUnknownEvidence
	}
	if !validID(r.Inventory.PrinterID) || !validID(r.Inventory.SessionID) || !validID(r.Inventory.Revision) ||
		r.Inventory.PrinterID != r.Receipt.PrinterID || r.Inventory.SessionID != r.Receipt.SessionID ||
		r.Inventory.Revision != r.Receipt.InventoryRevision || !r.Inventory.Verified || !r.Inventory.Active {
		return Plan{}, ErrUnknownEvidence
	}
	if len(r.Receipt.UsedFilaments) == 0 || len(r.Receipt.UsedFilaments) > maxUsedFilaments ||
		len(r.Selected) != len(r.Receipt.UsedFilaments) {
		return Plan{}, ErrSelection
	}
	if stale(r.Now, r.Receipt.CreatedAt, r.MaxAge) || stale(r.Now, r.Current.ObservedAt, r.MaxAge) ||
		stale(r.Now, r.Device.ObservedAt, r.MaxAge) || stale(r.Now, r.Inventory.ObservedAt, r.MaxAge) ||
		r.Current.ObservedAt.Before(r.Receipt.CreatedAt) {
		return Plan{}, ErrStale
	}

	if !validNozzleDiameter(r.Device.NozzleDiameter) {
		return Plan{}, ErrUnknownEvidence
	}
	filaments := make(map[string]Filament, len(r.Receipt.UsedFilaments))
	for _, f := range r.Receipt.UsedFilaments {
		if !validFilament(f) {
			return Plan{}, ErrUnknownEvidence
		}
		if _, exists := filaments[f.ID]; exists {
			return Plan{}, ErrAmbiguousMapping
		}
		if f.NozzleDiameter != r.Device.NozzleDiameter {
			return Plan{}, ErrUnknownEvidence
		}
		for _, existing := range filaments {
			if existing.NozzleDiameter != f.NozzleDiameter {
				return Plan{}, ErrUnknownEvidence
			}
		}
		filaments[f.ID] = f
	}
	if len(r.Inventory.Slots) == 0 && r.Inventory.External == nil {
		return Plan{}, ErrNoInventory
	}
	seenLabels := make(map[string]struct{}, len(r.Inventory.Slots))
	seenInventoryFilaments := make(map[string]struct{}, len(r.Inventory.Slots))
	for _, slot := range r.Inventory.Slots {
		if !validSlotLabel(slot.Label) || !slot.Verified || !slot.Active || !validFilament(slotAsFilament(slot)) {
			return Plan{}, ErrUnknownEvidence
		}
		if _, exists := seenLabels[slot.Label]; exists {
			return Plan{}, ErrAmbiguousMapping
		}
		if _, exists := seenInventoryFilaments[slot.FilamentID]; exists {
			return Plan{}, ErrAmbiguousMapping
		}
		seenLabels[slot.Label] = struct{}{}
		seenInventoryFilaments[slot.FilamentID] = struct{}{}
	}
	if r.Inventory.External != nil {
		if len(r.Inventory.Slots) != 0 || len(r.Receipt.UsedFilaments) != 1 ||
			!r.Inventory.External.Verified || !r.Inventory.External.Active ||
			!validFilamentFields(r.Inventory.External.FilamentID, r.Inventory.External.Material,
				r.Inventory.External.NozzleDiameter) {
			return Plan{}, ErrAmbiguousMapping
		}
	}
	seenSources := make(map[string]struct{}, len(r.Selected))
	chosen := make(map[string]string, len(r.Selected))
	for _, selection := range r.Selected {
		if !validID(selection.InventoryRevision) || selection.InventoryRevision != r.Inventory.Revision ||
			!validID(selection.FilamentID) {
			return Plan{}, ErrSelection
		}
		f, exists := filaments[selection.FilamentID]
		if !exists || selection.Source == "" {
			return Plan{}, ErrSelection
		}
		if _, exists := chosen[f.ID]; exists {
			return Plan{}, ErrAmbiguousMapping
		}
		if _, exists := seenSources[selection.Source]; exists {
			return Plan{}, ErrAmbiguousMapping
		}
		seenSources[selection.Source] = struct{}{}
		if selection.Source == "external" {
			if len(r.Receipt.UsedFilaments) != 1 || len(r.Inventory.Slots) != 0 || r.Inventory.External == nil ||
				!r.Inventory.External.Verified || !r.Inventory.External.Active ||
				!sameFilament(f, r.Inventory.External.FilamentID, r.Inventory.External.Material,
					r.Inventory.External.NozzleDiameter) {
				return Plan{}, ErrAmbiguousMapping
			}
		} else {
			slot, ok := inventorySlot(r.Inventory.Slots, selection.Source)
			if !ok || !slot.Verified || !slot.Active || !sameFilament(f, slot.FilamentID, slot.Material, slot.NozzleDiameter) {
				return Plan{}, ErrNoInventory
			}
		}
		chosen[f.ID] = selection.Source
	}
	mappings := make([]Mapping, 0, len(r.Receipt.UsedFilaments))
	for _, f := range r.Receipt.UsedFilaments {
		mappings = append(mappings, Mapping{FilamentID: f.ID, Source: chosen[f.ID]})
	}
	return Plan{ReceiptID: r.Receipt.ID, Path: r.Receipt.Path, Mappings: mappings}, nil
}

func inventorySlot(slots []Slot, label string) (Slot, bool) {
	if !validSlotLabel(label) {
		return Slot{}, false
	}
	for _, slot := range slots {
		if slot.Label == label {
			return slot, true
		}
	}
	return Slot{}, false
}

func slotAsFilament(slot Slot) Filament {
	return Filament{ID: slot.FilamentID, Material: slot.Material, NozzleDiameter: slot.NozzleDiameter}
}

func validID(s string) bool {
	if s == "" || strings.TrimSpace(s) != s || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			(r == '-' || r == '_' || r == '.' || r == ':') {
			continue
		}
		return false
	}
	return true
}

func stale(now, at time.Time, maxAge time.Duration) bool {
	if at.IsZero() || at.After(now) {
		return true
	}
	return now.Sub(at) > maxAge
}

func validDigest(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func validFilament(f Filament) bool {
	return validFilamentFields(f.ID, f.Material, f.NozzleDiameter)
}

func validFilamentFields(id, material string, diameter float64) bool {
	return validID(id) && utf8.ValidString(material) && strings.TrimSpace(material) == material &&
		len(material) > 0 && len(material) <= 64 && validNozzleDiameter(diameter)
}

func validNozzleDiameter(diameter float64) bool {
	return diameter > 0 && diameter <= maxNozzleDiameter && !math.IsNaN(diameter) && !math.IsInf(diameter, 0)
}

func sameFilament(f Filament, id, material string, diameter float64) bool {
	return f.ID == id && f.Material == material && f.NozzleDiameter == diameter
}

func validSlotLabel(label string) bool {
	if len(label) != 2 || (label[0] != 'A' && label[0] != 'B') || label[1] < '1' || label[1] > '4' {
		return false
	}
	return true
}

// AttemptStatus records the local, at-most-once state of one receipt attempt.
type AttemptStatus uint8

const (
	AttemptNone AttemptStatus = iota
	AttemptStarted
	AttemptAccepted
	AttemptRefused
	AttemptUncertain
)

// Attempt is a local state value. AttemptStore keeps it in memory only;
// persistence and device reconciliation are out of scope.
type Attempt struct {
	ReceiptID string
	Status    AttemptStatus
}

// AttemptStore provides concurrency-safe, at-most-once reservations keyed by
// receipt ID. Reserve runs Preflight before committing the reservation. It
// does not send anything or persist across a process restart.
type AttemptStore struct {
	mu       sync.Mutex
	attempts map[string]Attempt
}

// NewAttemptStore returns an empty non-durable local reservation store.
func NewAttemptStore() *AttemptStore {
	return &AttemptStore{attempts: make(map[string]Attempt)}
}

// Reserve validates evidence and reserves its receipt exactly once.
func (s *AttemptStore) Reserve(r Request) (Plan, error) {
	if s == nil {
		return Plan{}, ErrInvalidAttempt
	}
	plan, err := Preflight(r)
	if err != nil {
		return Plan{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attempts == nil {
		s.attempts = make(map[string]Attempt)
	}
	if _, exists := s.attempts[plan.ReceiptID]; exists {
		return Plan{}, ErrAttemptExists
	}
	s.attempts[plan.ReceiptID] = Attempt{ReceiptID: plan.ReceiptID, Status: AttemptStarted}
	return plan, nil
}

// Finish records a terminal local acknowledgement. Uncertain is terminal and
// callers must not retry this receipt through this store.
func (s *AttemptStore) Finish(receiptID string, ack Acknowledgement) error {
	if s == nil || !validID(receiptID) {
		return ErrInvalidAttempt
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	attempt, exists := s.attempts[receiptID]
	if !exists {
		return ErrInvalidAttempt
	}
	finished, err := finishAttempt(attempt, ack)
	if err != nil {
		return err
	}
	s.attempts[receiptID] = finished
	return nil
}

// Attempt returns a snapshot of a reservation, or false when none exists.
func (s *AttemptStore) Attempt(receiptID string) (Attempt, bool) {
	if s == nil {
		return Attempt{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	attempt, ok := s.attempts[receiptID]
	return attempt, ok
}

// Acknowledgement is the locally observed result of an attempted dispatch.
type Acknowledgement uint8

const (
	AckAccepted Acknowledgement = iota + 1
	AckRefused
	AckUncertain
)

func finishAttempt(attempt Attempt, ack Acknowledgement) (Attempt, error) {
	if attempt.ReceiptID == "" || attempt.Status != AttemptStarted {
		return Attempt{}, ErrInvalidAttempt
	}
	var status AttemptStatus
	switch ack {
	case AckAccepted:
		status = AttemptAccepted
	case AckRefused:
		status = AttemptRefused
	case AckUncertain:
		status = AttemptUncertain
	default:
		return Attempt{}, fmt.Errorf("%w: unknown acknowledgement", ErrInvalidAttempt)
	}
	attempt.Status = status
	return attempt, nil
}
