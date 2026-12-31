package bambu

import (
	"encoding/json"
	"strconv"

	"github.com/skaronator/panda-connect/internal/x1cdispatch"
	"github.com/skaronator/panda-connect/internal/x1cupload"
)

// x1cProjectFile encodes the X1 Carbon SD-root convention, not the H3C FTP address or rack offsets.
// Neither the path inside the archive nor any MQTT field can be supplied verbatim by the browser.
func x1cProjectFile(name string, plate int, mapping x1cdispatch.Mapping, sequence, subtask string) ([]byte, error) {
	if !x1cupload.ValidName(name) || plate < 1 || sequence == "" || subtask == "" {
		return nil, errDispatchRefused
	}
	type tray struct {
		Unit int `json:"ams_id"`
		Slot int `json:"slot_id"`
	}
	flat := mapping.Slots
	var detail []tray
	if mapping.UseAMS {
		var seen [8]bool
		if len(flat) == 0 || len(flat) > len(seen) {
			return nil, errDispatchRefused
		}
		for _, slot := range flat {
			if slot < 0 || slot >= len(seen) || seen[slot] {
				return nil, errDispatchRefused
			}
			seen[slot] = true
			detail = append(detail, tray{Unit: slot / 4, Slot: slot % 4})
		}
	} else {
		if len(flat) != 0 {
			return nil, errDispatchRefused
		}
		// External is a single explicitly selected non-AMS filament. A tray_now reading is not a mapping.
		flat = []int{-1}
		detail = []tray{{Unit: 255, Slot: 255}}
	}
	return json.Marshal(map[string]any{"print": map[string]any{
		"command": "project_file", "sequence_id": sequence, "subtask_name": subtask,
		"param": "Metadata/plate_" + strconv.Itoa(plate) + ".gcode", "file": name, "url": "file:///sdcard/" + name,
		"project_id": "0", "profile_id": "0", "task_id": "0", "subtask_id": "0",
		"use_ams": mapping.UseAMS, "ams_mapping": flat, "ams_mapping2": detail,
		"bed_type": "auto", "timelapse": false, "bed_leveling": true, "auto_bed_leveling": 1,
		"flow_cali": false, "extrude_cali_flag": 0, "vibration_cali": false, "layer_inspect": false,
	}})
}
