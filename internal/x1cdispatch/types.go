package x1cdispatch

import (
	"encoding/json"
	"errors"
)

var errOptions = errors.New("print options must be exactly three booleans")

// BedTypes are the only plate identifiers that Slice.BedType repeats from a slicer's plate metadata.
var BedTypes = []string{"cool_plate", "eng_plate", "hot_plate", "textured_plate", "supertack_plate", "textured_cool_plate",
	"3d_effect_plate"}

// Slice describes a verified single-plate archive. Filament IDs are one-based; do not compress sparse IDs.
type Slice struct {
	Plate     int        `json:"plate"`
	Model     string     `json:"model"`
	Nozzle    string     `json:"nozzle"`
	Filaments []Filament `json:"filaments"`
	// BedType is the plate the slicer says this one was sliced for, one of BedTypes, or empty if unknown. It is only
	// information for the operator: nothing reads it back, and it says nothing about the plate in the printer.
	BedType       string `json:"bed_type,omitempty"`
	FilamentCount int    `json:"-"`
}
type Filament struct {
	ID       int    `json:"id"`
	Material string `json:"material"`
	Color    string `json:"color"`
}
type Source struct {
	Label    string `json:"label"` // A1..B4 or external
	Material string `json:"material"`
	Color    string `json:"color"`
}
type Selection struct {
	ID     int    `json:"id"`
	Source string `json:"source"`
}
type Inventory struct {
	Revision string
	Nozzle   string
	Sources  []Source
}
type Mapping struct {
	UseAMS        bool  `json:"-"`
	Slots         []int `json:"-"`
	FilamentCount int   `json:"-"`
}
type Review struct {
	Token   string   `json:"token"`
	Path    string   `json:"path"` // /sdcard/<basename>.gcode.3mf
	SHA256  string   `json:"sha256"`
	Size    int64    `json:"size"`
	Slice   Slice    `json:"slice"`
	Sources []Source `json:"sources"`
	// Thumbnail is the reviewed plate's image, regenerated as a small PNG. It is absent if none could be made.
	Thumbnail []byte `json:"thumbnail_png,omitempty"`
}

// Options are the only per-print choices an operator makes in a reviewed start.
type Options struct {
	Timelapse       bool `json:"timelapse"`
	BedLeveling     bool `json:"bed_leveling"`
	FlowCalibration bool `json:"flow_calibration"`
}

// UnmarshalJSON requires exactly the three keys, each a literal true or false. A missing or null value never
// becomes a default.
func (o *Options) UnmarshalJSON(raw []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || len(fields) != 3 {
		return errOptions
	}
	var parsed Options
	for key, target := range map[string]*bool{
		"timelapse": &parsed.Timelapse, "bed_leveling": &parsed.BedLeveling, "flow_calibration": &parsed.FlowCalibration,
	} {
		switch string(fields[key]) {
		case "true":
			*target = true
		case "false":
			*target = false
		default:
			return errOptions
		}
	}
	*o = parsed
	return nil
}

type Start struct {
	Token      string      `json:"token"`
	SHA256     string      `json:"sha256"`
	Plate      int         `json:"plate"`
	Selections []Selection `json:"selections"`
	Options    *Options    `json:"options"` // required; nil is refused
	Confirm    string      `json:"confirm"` // exact "start"
}
type Result struct {
	JobID string `json:"job_id"`
	// Thumbnail is the confirmed start's Review.Thumbnail, for the module's own use. It is not part of the start answer.
	Thumbnail []byte `json:"-"`
}
