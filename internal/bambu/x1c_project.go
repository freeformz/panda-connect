package bambu

import (
	"encoding/json"
	"strconv"

	"github.com/skaronator/panda-connect/internal/x1cdispatch"
	"github.com/skaronator/panda-connect/internal/x1cupload"
)

// x1cProjectFile encodes the X1 Carbon SD-root convention, not the H3C FTP address or rack offsets.
// Neither the path inside the archive nor any MQTT field can be supplied verbatim by the browser.
func x1cProjectFile(name string, plate int, mapping x1cdispatch.Mapping, options x1cdispatch.Options,
	sequence, subtask string) ([]byte, error) {
	if !x1cupload.ValidName(name) || plate < 1 || sequence == "" || subtask == "" {
		return nil, errDispatchRefused
	}
	type tray struct {
		Unit int `json:"ams_id"`
		Slot int `json:"slot_id"`
	}
	if mapping.FilamentCount < 1 || mapping.FilamentCount > 8 {
		return nil, errDispatchRefused
	}
	flat := make([]int, mapping.FilamentCount)
	detail := make([]tray, mapping.FilamentCount)
	for index := range flat {
		flat[index] = -1
		detail[index] = tray{Unit: 255, Slot: 255}
	}
	if mapping.UseAMS {
		if len(mapping.Slots) == 0 || len(mapping.Slots) > mapping.FilamentCount {
			return nil, errDispatchRefused
		}
		var seen [8]bool
		for index, slot := range mapping.Slots {
			if slot < 0 || slot >= len(seen) || seen[slot] {
				return nil, errDispatchRefused
			}
			seen[slot] = true
			flat[index] = slot
			detail[index] = tray{Unit: slot / 4, Slot: slot % 4}
		}
	} else {
		// External is a single explicitly selected non-AMS filament. A tray_now reading is not a mapping.
		if len(mapping.Slots) != 0 {
			return nil, errDispatchRefused
		}
		detail[0] = tray{Unit: 255, Slot: 0}
	}
	// The printer takes bed leveling and flow calibration in a boolean and an integer form; keep each pair in step.
	leveling, flow := 0, 0
	if options.BedLeveling {
		leveling = 1
	}
	if options.FlowCalibration {
		flow = 1
	}
	return json.Marshal(map[string]any{"print": map[string]any{
		"command": "project_file", "sequence_id": sequence, "subtask_name": subtask,
		"param": "Metadata/plate_" + strconv.Itoa(plate) + ".gcode", "file": name, "url": "file:///sdcard/" + name,
		"project_id": "0", "profile_id": "0", "task_id": "0", "subtask_id": "0",
		"use_ams": mapping.UseAMS, "ams_mapping": flat, "ams_mapping2": detail,
		"bed_type": "auto", "timelapse": options.Timelapse,
		"bed_leveling": options.BedLeveling, "auto_bed_leveling": leveling,
		"flow_cali": options.FlowCalibration, "extrude_cali_flag": flow,
		"vibration_cali": false, "layer_inspect": false,
	}})
}
