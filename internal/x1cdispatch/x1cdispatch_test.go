package x1cdispatch

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/skaronator/panda-connect/internal/x1cupload"
)

func validRequest() Request {
	now := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	return Request{
		Now:    now,
		MaxAge: time.Hour,
		Receipt: Receipt{
			ID:                "receipt-1",
			PrinterID:         "printer-1",
			SessionID:         "session-1",
			InventoryRevision: "inventory-3",
			Path:              "job.gcode.3mf",
			SHA256:            strings.Repeat("a", 64),
			Size:              1234,
			Format:            GCode3MF,
			Plate:             1,
			SinglePlate:       true,
			Profile:           X1CProfile(),
			UsedFilaments:     []Filament{{ID: "filament-pla", Material: "PLA", NozzleDiameter: 0.4}},
			UserConfirmed:     true,
			Verified:          true,
			CreatedAt:         now.Add(-time.Minute),
		},
		Current: CurrentReceipt{
			ID:                "receipt-1",
			PrinterID:         "printer-1",
			SessionID:         "session-1",
			InventoryRevision: "inventory-3",
			Path:              "job.gcode.3mf",
			SHA256:            strings.Repeat("a", 64),
			Size:              1234,
			ObservedAt:        now.Add(-10 * time.Second),
		},
		Device: DeviceEvidence{
			PrinterID: "printer-1", SessionID: "session-1", NozzleDiameter: 0.4,
			ObservedAt: now.Add(-15 * time.Second), Verified: true,
			Connected: true, State: "IDLE", ActiveJobKnown: true, ErrorKnown: true, TransferKnown: true,
		},
		Inventory: Inventory{
			PrinterID:  "printer-1",
			SessionID:  "session-1",
			Revision:   "inventory-3",
			ObservedAt: now.Add(-30 * time.Second),
			Verified:   true,
			Active:     true,
			Slots: []Slot{{
				Label: "A1", FilamentID: "filament-pla", Material: "PLA", NozzleDiameter: 0.4, Verified: true, Active: true,
			}},
		},
		Selected: []Selection{{InventoryRevision: "inventory-3", FilamentID: "filament-pla", Source: "A1"}},
	}
}

func TestPreflightBuildsOnlyAnOfflineSlotPlan(t *testing.T) {
	plan, err := Preflight(validRequest())
	if err != nil {
		t.Fatalf("Preflight() error = %v", err)
	}
	if plan.ReceiptID != "receipt-1" || plan.Path != "job.gcode.3mf" || len(plan.Mappings) != 1 ||
		plan.Mappings[0].Source != "A1" {
		t.Fatalf("unexpected plan: %+v", plan)
	}
}

func TestPreflightAllowsOneExplicitExternalOnly(t *testing.T) {
	r := validRequest()
	r.Inventory.Slots = nil
	r.Inventory.External = &External{
		FilamentID: "filament-pla", Material: "PLA", NozzleDiameter: 0.4, Verified: true, Active: true,
	}
	r.Selected[0].Source = "external"
	plan, err := Preflight(r)
	if err != nil || plan.Mappings[0].Source != "external" {
		t.Fatalf("external preflight = %+v, %v", plan, err)
	}
}

func TestPreflightRequiresOneNozzleAcrossUsedFilaments(t *testing.T) {
	r := validRequest()
	r.Receipt.UsedFilaments = append(r.Receipt.UsedFilaments,
		Filament{ID: "filament-petg", Material: "PETG", NozzleDiameter: 0.4})
	r.Inventory.Slots = append(r.Inventory.Slots, Slot{
		Label: "B4", FilamentID: "filament-petg", Material: "PETG", NozzleDiameter: 0.4,
		Verified: true, Active: true,
	})
	r.Selected = append(r.Selected, Selection{InventoryRevision: "inventory-3", FilamentID: "filament-petg", Source: "B4"})
	if _, err := Preflight(r); err != nil {
		t.Fatalf("matching single-nozzle preflight error = %v", err)
	}
	r.Receipt.UsedFilaments[1].NozzleDiameter = 0.6
	r.Inventory.Slots[1].NozzleDiameter = 0.6
	if _, err := Preflight(r); !errors.Is(err, ErrUnknownEvidence) {
		t.Fatalf("mixed nozzle preflight error = %v, want %v", err, ErrUnknownEvidence)
	}
}

func TestPreflightRejectsUnknownOrAmbiguousEvidence(t *testing.T) {
	tests := []struct {
		name string
		edit func(*Request)
		want error
	}{
		{"not confirmed", func(r *Request) { r.Receipt.UserConfirmed = false }, ErrNotConfirmed},
		{"not verified", func(r *Request) { r.Receipt.Verified = false }, ErrNotVerified},
		{"wrong profile", func(r *Request) { r.Receipt.Profile.Model = "X1E" }, ErrWrongProfile},
		{"wrong plate", func(r *Request) { r.Receipt.SinglePlate = false }, ErrWrongPlate},
		{"receipt identity", func(r *Request) { r.Current.ID = "other" }, ErrReceiptMismatch},
		{"mismatched session", func(r *Request) { r.Current.SessionID = "session-2" }, ErrReceiptMismatch},
		{"busy printer", func(r *Request) { r.Device.State = "PRINTING" }, ErrUnknownEvidence},
		{"active job", func(r *Request) { r.Device.ActiveJob = true }, ErrUnknownEvidence},
		{"active transfer", func(r *Request) { r.Device.TransferActive = true }, ErrUnknownEvidence},
		{"negative nozzle", func(r *Request) { r.Receipt.UsedFilaments[0].NozzleDiameter = -0.4 }, ErrUnknownEvidence},
		{"extreme nozzle", func(r *Request) { r.Receipt.UsedFilaments[0].NozzleDiameter = 100 }, ErrUnknownEvidence},
		{"device nozzle mismatch", func(r *Request) {
			r.Device.NozzleDiameter = 0.6
		}, ErrUnknownEvidence},
		{"future device evidence", func(r *Request) { r.Device.ObservedAt = r.Now.Add(time.Minute) }, ErrStale},
		{"current before receipt", func(r *Request) { r.Current.ObservedAt = r.Receipt.CreatedAt.Add(-time.Second) }, ErrStale},
		{"invalid revision", func(r *Request) { r.Inventory.Revision = " inventory-3" }, ErrUnknownEvidence},
		{"stale inventory", func(r *Request) { r.Inventory.ObservedAt = r.Now.Add(-2 * time.Hour) }, ErrStale},
		{"missing selection", func(r *Request) { r.Selected = nil }, ErrSelection},
		{"mismatched nozzle", func(r *Request) { r.Inventory.Slots[0].NozzleDiameter = 0.6 }, ErrNoInventory},
		{"oversized artifact", func(r *Request) { r.Receipt.Size = x1cupload.MaxBytes + 1 }, ErrWrongFormat},
		{"noncanonical filename", func(r *Request) { r.Receipt.Path = "../job.gcode.3mf" }, ErrWrongFormat},
		{"unverified slot", func(r *Request) { r.Inventory.Slots[0].Verified = false }, ErrUnknownEvidence},
		{"duplicate slot match", func(r *Request) {
			r.Inventory.Slots = append(r.Inventory.Slots, Slot{
				Label: "A2", FilamentID: "filament-pla", Material: "PLA", NozzleDiameter: 0.4,
				Verified: true, Active: true,
			})
		}, ErrAmbiguousMapping},
		{"mixed external", func(r *Request) {
			r.Inventory.External = &External{
				FilamentID: "filament-pla", Material: "PLA", NozzleDiameter: 0.4, Verified: true, Active: true,
			}
		}, ErrAmbiguousMapping},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := validRequest()
			test.edit(&r)
			_, err := Preflight(r)
			if !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestPreflightDoesNotInferAnExternalFeed(t *testing.T) {
	r := validRequest()
	r.Inventory.Slots = []Slot{{
		Label: "A1", FilamentID: "filament-pla", Material: "PLA", NozzleDiameter: 0.4,
		Verified: false, Active: true,
	}}
	if _, err := Preflight(r); !errors.Is(err, ErrUnknownEvidence) {
		t.Fatalf("unverified active-feed-like evidence error = %v", err)
	}
}

func TestZeroValueAttemptStoreLazilyInitializes(t *testing.T) {
	var store AttemptStore
	if _, err := store.Reserve(validRequest()); err != nil {
		t.Fatalf("zero-value Reserve() error = %v", err)
	}
}

func TestAttemptStoreIsAtMostOnceWhenAcknowledgementIsUncertain(t *testing.T) {
	store := NewAttemptStore()
	const workers = 16
	results := make(chan error, workers)
	for i := 0; i < workers; i++ {
		go func() {
			_, err := store.Reserve(validRequest())
			results <- err
		}()
	}
	successes := 0
	for i := 0; i < workers; i++ {
		if err := <-results; err == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("concurrent reservations succeeded %d times, want 1", successes)
	}
	if err := store.Finish("receipt-1", AckUncertain); err != nil {
		t.Fatalf("finish uncertain: %v", err)
	}
	attempt, ok := store.Attempt("receipt-1")
	if !ok || attempt.Status != AttemptUncertain {
		t.Fatalf("uncertain attempt = %+v, %v", attempt, ok)
	}
	if _, err := store.Reserve(validRequest()); !errors.Is(err, ErrAttemptExists) {
		t.Fatalf("retry after uncertain error = %v", err)
	}
	if err := store.Finish("receipt-1", AckAccepted); !errors.Is(err, ErrInvalidAttempt) {
		t.Fatalf("advance terminal attempt error = %v", err)
	}
}
