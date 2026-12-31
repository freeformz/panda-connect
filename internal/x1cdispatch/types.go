package x1cdispatch

// Slice describes a verified single-plate archive. Filament IDs are one-based; do not compress sparse IDs.
type Slice struct {
	Plate         int        `json:"plate"`
	Model         string     `json:"model"`
	Nozzle        string     `json:"nozzle"`
	Filaments     []Filament `json:"filaments"`
	FilamentCount int        `json:"-"`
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
}
type Start struct {
	Token      string      `json:"token"`
	SHA256     string      `json:"sha256"`
	Plate      int         `json:"plate"`
	Selections []Selection `json:"selections"`
	Confirm    string      `json:"confirm"` // exact "start"
}
type Result struct {
	JobID string `json:"job_id"`
}
