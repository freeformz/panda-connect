package bambu

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/skaronator/panda-connect/internal/x1cdispatch"
)

func TestX1CProjectFile(t *testing.T) {
	for _, tc := range []struct {
		mapping      x1cdispatch.Mapping
		flat, detail string
	}{
		{x1cdispatch.Mapping{UseAMS: true, Slots: []int{0, 7, 4}, FilamentCount: 3}, `[0,7,4]`, `[{"ams_id":0,"slot_id":0},{"ams_id":1,"slot_id":3},{"ams_id":1,"slot_id":0}]`},
		{x1cdispatch.Mapping{UseAMS: true, Slots: []int{0}, FilamentCount: 3}, `[0,-1,-1]`, `[{"ams_id":0,"slot_id":0},{"ams_id":255,"slot_id":255},{"ams_id":255,"slot_id":255}]`},
		{x1cdispatch.Mapping{FilamentCount: 1}, `[-1]`, `[{"ams_id":255,"slot_id":0}]`},
		{x1cdispatch.Mapping{FilamentCount: 3}, `[-1,-1,-1]`, `[{"ams_id":255,"slot_id":0},{"ams_id":255,"slot_id":255},{"ams_id":255,"slot_id":255}]`},
	} {
		data, err := x1cProjectFile("Test Cube.gcode.3mf", 2, tc.mapping, x1cdispatch.Options{BedLeveling: true}, "123", "panda-test")
		if err != nil {
			t.Fatal(err)
		}
		var frame struct {
			Print map[string]json.RawMessage `json:"print"`
		}
		if err := json.Unmarshal(data, &frame); err != nil {
			t.Fatal(err)
		}
		useAMS := `false`
		if tc.mapping.UseAMS {
			useAMS = `true`
		}
		for key, want := range map[string]string{
			"command": `"project_file"`, "url": `"file:///sdcard/Test Cube.gcode.3mf"`, "param": `"Metadata/plate_2.gcode"`,
			"sequence_id": `"123"`, "subtask_name": `"panda-test"`, "use_ams": useAMS, "ams_mapping": tc.flat, "ams_mapping2": tc.detail,
		} {
			if string(frame.Print[key]) != want {
				t.Errorf("%s: got %s; want %s", key, frame.Print[key], want)
			}
		}
	}
	for _, mapping := range []x1cdispatch.Mapping{{UseAMS: true}, {Slots: []int{0}}, {UseAMS: true, Slots: []int{0, 0}, FilamentCount: 2},
		{UseAMS: true, Slots: []int{28}, FilamentCount: 1}, {UseAMS: true, Slots: []int{-1, 0}, FilamentCount: 2},
		{Slots: []int{0}, FilamentCount: 1}} {
		if _, err := x1cProjectFile("test.gcode.3mf", 1, mapping, x1cdispatch.Options{}, "1", "panda-test"); err == nil {
			t.Fatal("accepted invalid mapping")
		}
	}
	for _, bad := range []string{"/test.gcode.3mf", "../test.gcode.3mf", "ftp://test.gcode.3mf", "Test%20Cube.gcode.3mf"} {
		if _, err := x1cProjectFile(bad, 1, x1cdispatch.Mapping{FilamentCount: 1}, x1cdispatch.Options{}, "1", "panda-test"); err == nil {
			t.Fatal("accepted unsafe path")
		}
	}
}

func TestX1CProjectFileOptions(t *testing.T) {
	for bits := range 8 {
		options := x1cdispatch.Options{Timelapse: bits&1 != 0, BedLeveling: bits&2 != 0, FlowCalibration: bits&4 != 0}
		data, err := x1cProjectFile("test.gcode.3mf", 1, x1cdispatch.Mapping{FilamentCount: 1}, options, "1", "panda-test")
		if err != nil {
			t.Fatal(err)
		}
		var frame struct {
			Print map[string]json.RawMessage `json:"print"`
		}
		if err := json.Unmarshal(data, &frame); err != nil {
			t.Fatal(err)
		}
		number := map[bool]string{false: "0", true: "1"}
		for key, want := range map[string]string{
			"timelapse":    strconv.FormatBool(options.Timelapse),
			"bed_leveling": strconv.FormatBool(options.BedLeveling), "auto_bed_leveling": number[options.BedLeveling],
			"flow_cali": strconv.FormatBool(options.FlowCalibration), "extrude_cali_flag": number[options.FlowCalibration],
			"bed_type": `"auto"`, "vibration_cali": "false", "layer_inspect": "false",
		} {
			if string(frame.Print[key]) != want {
				t.Errorf("%+v %s: got %s; want %s", options, key, frame.Print[key], want)
			}
		}
	}
}
