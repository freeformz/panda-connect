package bambu

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skaronator/panda-connect/internal/x1cdispatch"
)

func adversarialReport(t *testing.T, state, task, subtask, mode string) []byte {
	t.Helper()
	report := dispatchReport(t, state, task, subtask)
	var envelope map[string]any
	if err := json.Unmarshal(report, &envelope); err != nil {
		t.Fatal(err)
	}
	print := envelope["print"].(map[string]any)
	switch mode {
	case "error":
		print["err"], print["err_code"] = 1, 1
	case "b4":
		ams := print["ams"].(map[string]any)
		ams["tray_exist_bits"] = "82"
		units := ams["ams"].([]any)
		unit := units[1].(map[string]any)
		trays := unit["tray"].([]any)
		for _, item := range trays {
			tray := item.(map[string]any)
			if tray["id"] == "3" {
				tray["tray_type"], tray["tray_color"] = "PLA", "112233FF"
			}
		}
	case "external":
		ams := print["ams"].(map[string]any)
		ams["tray_now"] = "254"
		print["vt_tray"] = map[string]any{"id": "254", "tray_type": "PETG", "tray_color": "445566FF"}
	}
	result, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func adversarialHandler(t *testing.T, f *dispatchFixture, mode string) *atomic.Int32 {
	t.Helper()
	var starts atomic.Int32
	f.printer.control = func(c *fakeConnection, cmd map[string]json.RawMessage) {
		starts.Add(1)
		var subtask string
		_ = json.Unmarshal(cmd["subtask_name"], &subtask)
		report := adversarialReport(t, "RUNNING", "9009", subtask, "")
		if mode == "error" {
			report = adversarialReport(t, "RUNNING", "9009", subtask, "error")
		} else if mode == "wrong subtask" {
			report = adversarialReport(t, "RUNNING", "9009", "not-the-command", "")
		} else if mode == "same job" {
			report = adversarialReport(t, "RUNNING", "4004", subtask, "")
		} else if mode == "idle" {
			report = adversarialReport(t, "FINISH", "9009", subtask, "")
		}
		if mode == "ack error" {
			reply := map[string]any{"print": map[string]any{"command": "project_file", "sequence_id": cmd["sequence_id"], "result": "success", "err_code": 1}}
			data, _ := json.Marshal(reply)
			_ = f.printer.sendTo(c, data)
			_ = f.printer.sendTo(c, report)
			return
		}
		if mode == "no ack" {
			_ = f.printer.sendTo(c, report)
			return
		}
		if mode == "contradictory before ack" {
			_ = f.printer.sendTo(c, report)
			_ = f.printer.sendTo(c, adversarialReport(t, "RUNNING", "9009", subtask, "error"))
			answerControl(f.printer, c, cmd, "success")
			return
		}
		if mode == "wrong sequence" {
			reply := make(map[string]json.RawMessage, len(cmd))
			for key, value := range cmd {
				reply[key] = value
			}
			reply["sequence_id"] = json.RawMessage(`"not-the-sequence"`)
			answerControl(f.printer, c, reply, "success")
		} else {
			answerControl(f.printer, c, cmd, "success")
		}
		_ = f.printer.sendTo(c, report)
	}
	return &starts
}

func TestX1CDispatchAdversarialConfirmation(t *testing.T) {
	for _, mode := range []string{"error", "ack error", "wrong subtask", "same job", "wrong sequence", "no ack", "contradictory before ack", "idle"} {
		t.Run(mode, func(t *testing.T) {
			f := newDispatchFixture(t, true)
			f.connect(t)
			review, err := f.monitor.Review(t.Context(), f.target, f.path)
			if err != nil {
				t.Fatal(err)
			}
			starts := adversarialHandler(t, f, mode)
			started := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if _, err := f.monitor.Start(ctx, f.target, dispatchStart(review)); !errors.Is(err, x1cdispatch.ErrUncertain) {
				t.Fatalf("adversarial confirmation succeeded or had wrong error: %v", err)
			}
			if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
				t.Fatalf("uncertain start exceeded context bound: %s", elapsed)
			}
			if starts.Load() != 1 {
				t.Fatalf("published %d starts, want exactly one", starts.Load())
			}
			if _, err := f.monitor.Start(t.Context(), f.target, dispatchStart(review)); !errors.Is(err, x1cdispatch.ErrUncertain) {
				t.Fatalf("uncertain outcome admitted another attempt: %v", err)
			}
			if starts.Load() != 1 {
				t.Fatalf("published another start after uncertainty: %d", starts.Load())
			}
		})
	}
}

func TestX1CDispatchB4AndExternalMappings(t *testing.T) {
	b4Frame := adversarialReport(t, "FINISH", "4004", "Synthetic", "b4")
	b4, err := x1cdispatch.ParseInventory(b4Frame)
	if err != nil {
		t.Fatalf("%v: %s", err, b4Frame)
	}
	mapped, err := x1cdispatch.Map(
		x1cdispatch.Slice{Plate: 1, Nozzle: "0.4", Filaments: []x1cdispatch.Filament{{ID: 1, Material: "PLA"}}},
		b4, []x1cdispatch.Selection{{ID: 1, Source: "B4"}},
	)
	if err != nil || !mapped.UseAMS || len(mapped.Slots) != 1 || mapped.Slots[0] != 7 {
		t.Fatalf("B4 mapping = %+v, err=%v", mapped, err)
	}
	external, err := x1cdispatch.ParseInventory(adversarialReport(t, "FINISH", "4004", "Synthetic", "external"))
	if err != nil {
		t.Fatal(err)
	}
	mapped, err = x1cdispatch.Map(
		x1cdispatch.Slice{Plate: 1, Nozzle: "0.4", Filaments: []x1cdispatch.Filament{{ID: 1, Material: "PETG"}}},
		external, []x1cdispatch.Selection{{ID: 1, Source: "external"}},
	)
	if err != nil || mapped.UseAMS || mapped.Slots != nil || mapped.FilamentCount != 1 {
		t.Fatalf("external mapping = %+v, err=%v", mapped, err)
	}
}
