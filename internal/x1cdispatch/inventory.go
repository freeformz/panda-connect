package x1cdispatch

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"

	"strconv"
	"strings"
	"unicode"
)

var (
	errInvalidInventory = errors.New("invalid X1C inventory")
	errInvalidMapping   = errors.New("invalid X1C mapping")
)

type inventoryOptional struct {
	Present bool
	Raw     json.RawMessage
}

func (o *inventoryOptional) UnmarshalJSON(raw []byte) error {
	o.Present = true
	o.Raw = append(o.Raw[:0], raw...)
	return nil
}

type inventoryEnvelope struct {
	Print json.RawMessage `json:"print"`
}

type inventoryPrint struct {
	Command        string            `json:"command"`
	Message        *int              `json:"msg"`
	NozzleDiameter inventoryOptional `json:"nozzle_diameter"`
	AMS            inventoryOptional `json:"ams"`
	VTTray         inventoryOptional `json:"vt_tray"`
}

type inventoryAMS struct {
	AMSExistBits  inventoryOptional `json:"ams_exist_bits"`
	TrayExistBits inventoryOptional `json:"tray_exist_bits"`
	TrayNow       inventoryOptional `json:"tray_now"`
	Units         inventoryOptional `json:"ams"`
}

type inventoryUnit struct {
	ID    inventoryOptional `json:"id"`
	Trays inventoryOptional `json:"tray"`
}

type inventoryTray struct {
	UUID  string            `json:"tray_uuid"`
	Tag   string            `json:"tag_uid"`
	ID    inventoryOptional `json:"id"`
	Type  inventoryOptional `json:"tray_type"`
	Color inventoryOptional `json:"tray_color"`
}

// ParseInventory parses one complete, already-classified X1 Carbon push_status
// envelope. Only explicit AMS existence bits and tray metadata become sources;
// an active feed never makes a source appear. External is included only when
// tray_now explicitly selects it and vt_tray supplies its metadata.
func ParseInventory(frame []byte) (Inventory, error) {
	var envelope inventoryEnvelope
	if checkJSON(frame) != nil || json.Unmarshal(frame, &envelope) != nil || len(envelope.Print) == 0 {
		return Inventory{}, errInvalidInventory
	}
	var report inventoryPrint
	if err := json.Unmarshal(envelope.Print, &report); err != nil || report.Command != "push_status" ||
		(report.Message != nil && *report.Message != 0) {
		return Inventory{}, errInvalidInventory
	}
	nozzle, err := parseNozzle(report.NozzleDiameter)
	if err != nil {
		return Inventory{}, err
	}
	ams, err := parseAMS(report.AMS)
	if err != nil {
		return Inventory{}, err
	}

	// Bind the review to any available tag identities without disclosing them in the UI or journal.
	// These are supporting evidence, not proof that the physical filament is correct.
	type identity struct{ UUID, Tag string }
	var identities [9]identity
	sources := make([]Source, 0, 9)
	for slot := 0; slot < 8; slot++ {
		if !ams.trayExists[slot] {
			continue
		}
		tray := ams.trays[slot]
		identities[slot] = identity{tray.UUID, tray.Tag}
		material, color, err := parseMaterialColor(tray)
		if err != nil {
			return Inventory{}, err
		}
		label := string(rune('A'+slot/4)) + strconv.Itoa(slot%4+1)
		sources = append(sources, Source{Label: label, Material: material, Color: color})
	}
	if ams.trayNow == 254 {
		if !report.VTTray.Present || string(report.VTTray.Raw) == "null" {
			return Inventory{}, errInvalidInventory
		}
		var tray inventoryTray
		if err := json.Unmarshal(report.VTTray.Raw, &tray); err != nil {
			return Inventory{}, errInvalidInventory
		}
		if tray.ID.Present {
			id, err := requiredString(tray.ID)
			if err != nil || (id != "254" && id != "255") {
				return Inventory{}, errInvalidInventory
			}
		}
		identities[8] = identity{tray.UUID, tray.Tag}
		material, color, err := parseMaterialColor(tray)
		if err != nil {
			return Inventory{}, err
		}
		sources = append(sources, Source{Label: "external", Material: material, Color: color})
	} else if report.VTTray.Present && string(report.VTTray.Raw) != "null" {
		// Validate supplied metadata, but do not use it unless tray_now explicitly
		// selects the external source. This prevents stale vt_tray inference.
		var tray inventoryTray
		if err := json.Unmarshal(report.VTTray.Raw, &tray); err != nil {
			return Inventory{}, errInvalidInventory
		}
		if tray.Type.Present && string(tray.Type.Raw) != "null" {
			if _, err := requiredString(tray.Type); err != nil {
				return Inventory{}, errInvalidInventory
			}
		}
		if tray.Color.Present && string(tray.Color.Raw) != "null" {
			if _, err := inventoryColor(tray.Color); err != nil {
				return Inventory{}, errInvalidInventory
			}
		}
	}
	// Source order is always canonical: A1..B4, then the external feed if active.
	canonical, err := json.Marshal([]any{nozzle, sources, identities})
	if err != nil {
		return Inventory{}, errInvalidInventory
	}
	digest := sha256.Sum256(canonical)
	return Inventory{Revision: hex.EncodeToString(digest[:]), Nozzle: nozzle, Sources: sources}, nil
}

type parsedAMS struct {
	trayExists [8]bool
	trays      [8]inventoryTray
	trayNow    int
}

func parseAMS(raw inventoryOptional) (parsedAMS, error) {
	var result parsedAMS
	if !raw.Present || string(raw.Raw) == "null" {
		return result, errInvalidInventory
	}
	var report inventoryAMS
	if err := json.Unmarshal(raw.Raw, &report); err != nil || !report.AMSExistBits.Present ||
		!report.TrayExistBits.Present || !report.TrayNow.Present || !report.Units.Present {
		return result, errInvalidInventory
	}
	unitsBits, err := parseBits(report.AMSExistBits, 2)
	if err != nil {
		return result, errInvalidInventory
	}
	trayBits, err := parseBits(report.TrayExistBits, 8)
	if err != nil {
		return result, errInvalidInventory
	}
	result.trayNow, err = parseTrayNow(report.TrayNow)
	if err != nil {
		return result, errInvalidInventory
	}
	if string(report.Units.Raw) == "null" {
		return result, errInvalidInventory
	}
	var units []inventoryUnit
	if err := json.Unmarshal(report.Units.Raw, &units); err != nil {
		return result, errInvalidInventory
	}
	seenUnits := [2]bool{}
	for _, unit := range units {
		id, err := parseIdentifier(unit.ID, 2)
		if err != nil || seenUnits[id] || unitsBits&(1<<id) == 0 {
			return result, errInvalidInventory
		}
		seenUnits[id] = true
		if !unit.Trays.Present {
			for trayID := 0; trayID < 4; trayID++ {
				if trayBits&(1<<(id*4+trayID)) != 0 {
					return result, errInvalidInventory
				}
			}
			continue
		}
		if string(unit.Trays.Raw) == "null" {
			return result, errInvalidInventory
		}
		var trays []inventoryTray
		if err := json.Unmarshal(unit.Trays.Raw, &trays); err != nil {
			return result, errInvalidInventory
		}
		seenTrays := [4]bool{}
		for _, tray := range trays {
			trayID, err := parseIdentifier(tray.ID, 4)
			if err != nil || seenTrays[trayID] {
				return result, errInvalidInventory
			}
			seenTrays[trayID] = true
			// Unloaded tray entries may omit metadata, but supplied metadata must
			// still be typed and canonical rather than silently guessed.
			if tray.Type.Present && string(tray.Type.Raw) != "null" {
				material, err := requiredString(tray.Type)
				if err != nil || !validMaterial(material) {
					return result, errInvalidInventory
				}
			}
			if tray.Color.Present && string(tray.Color.Raw) != "null" {
				if _, err := inventoryColor(tray.Color); err != nil {
					return result, errInvalidInventory
				}
			}
			slot := id*4 + trayID
			if trayBits&(1<<slot) != 0 {
				if !tray.Type.Present || !tray.Color.Present {
					return result, errInvalidInventory
				}
				result.trayExists[slot] = true
				result.trays[slot] = tray
			}
		}
		for trayID := 0; trayID < 4; trayID++ {
			slot := id*4 + trayID
			if trayBits&(1<<slot) != 0 && !seenTrays[trayID] {
				return result, errInvalidInventory
			}
		}
	}
	for unit := 0; unit < 2; unit++ {
		if unitsBits&(1<<unit) != 0 && !seenUnits[unit] {
			return result, errInvalidInventory
		}
	}
	for slot := 0; slot < 8; slot++ {
		if trayBits&(1<<slot) != 0 && !result.trayExists[slot] {
			return result, errInvalidInventory
		}
	}
	if result.trayNow < 8 && !result.trayExists[result.trayNow] {
		return result, errInvalidInventory
	}
	return result, nil
}

func parseBits(raw inventoryOptional, width uint) (uint64, error) {
	value, err := requiredString(raw)
	if err != nil || value == "" || strings.HasPrefix(value, "0x") || strings.HasPrefix(value, "0X") {
		return 0, errInvalidInventory
	}
	bits, err := strconv.ParseUint(value, 16, 64)
	if err != nil || width < 64 && bits>>width != 0 {
		return 0, errInvalidInventory
	}
	return bits, nil
}

func parseIdentifier(raw inventoryOptional, limit int) (int, error) {
	value, err := requiredString(raw)
	if err != nil || value == "" || (len(value) > 1 && value[0] == '0') {
		return 0, errInvalidInventory
	}
	id, err := strconv.Atoi(value)
	if err != nil || strconv.Itoa(id) != value || id < 0 || id >= limit {
		return 0, errInvalidInventory
	}
	return id, nil
}

func parseTrayNow(raw inventoryOptional) (int, error) {
	value, err := requiredString(raw)
	if err != nil || value == "" || (len(value) > 1 && value[0] == '0') {
		return 0, errInvalidInventory
	}
	tray, err := strconv.Atoi(value)
	if err != nil || strconv.Itoa(tray) != value || (tray < 0 || tray > 7) && tray != 254 && tray != 255 {
		return 0, errInvalidInventory
	}
	return tray, nil
}

func requiredString(raw inventoryOptional) (string, error) {
	if !raw.Present || string(raw.Raw) == "null" {
		return "", errInvalidInventory
	}
	var value string
	if err := json.Unmarshal(raw.Raw, &value); err != nil || value == "" || strings.TrimSpace(value) != value {
		return "", errInvalidInventory
	}
	return value, nil
}

func parseNozzle(raw inventoryOptional) (string, error) {
	if !raw.Present || string(raw.Raw) == "null" {
		return "", errInvalidInventory
	}
	var text string
	if err := json.Unmarshal(raw.Raw, &text); err != nil {
		var number json.Number
		if err := json.Unmarshal(raw.Raw, &number); err != nil {
			return "", errInvalidInventory
		}
		text = number.String()
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 || value > 2 {
		return "", errInvalidInventory
	}
	return strconv.FormatFloat(value, 'f', -1, 64), nil
}

func parseMaterialColor(tray inventoryTray) (string, string, error) {
	material, err := requiredString(tray.Type)
	if err != nil || !validMaterial(material) {
		return "", "", errInvalidInventory
	}
	color, err := inventoryColor(tray.Color)
	if err != nil {
		return "", "", errInvalidInventory
	}
	return material, color, nil
}

func validMaterial(material string) bool {
	if material == "" || material == "---" || strings.EqualFold(material, "unknown") ||
		material == "N/A" || len(material) > 64 || strings.TrimSpace(material) != material {
		return false
	}
	for _, r := range material {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func inventoryColor(raw inventoryOptional) (string, error) {
	value, err := requiredString(raw)
	if err != nil {
		return "", errInvalidInventory
	}
	value = strings.TrimPrefix(value, "#")
	if len(value) != 6 && len(value) != 8 {
		return "", errInvalidInventory
	}
	if len(value) == 8 && !strings.EqualFold(value[6:], "ff") {
		return "", errInvalidInventory
	}
	if _, err := hex.DecodeString(value[:6]); err != nil {
		return "", errInvalidInventory
	}
	return "#" + strings.ToUpper(value[:6]), nil
}

// Map validates explicit per-filament source selections and converts AMS labels
// A1..B4 to firmware slots 0..7. It never chooses a source by matching data.
func Map(slice Slice, inventory Inventory, selections []Selection) (Mapping, error) {
	count := slice.FilamentCount
	if count == 0 {
		// Preserve the direct-call behavior for callers that construct a Slice rather than
		// obtaining one from Inspect. Inspected archives always carry a bounded count.
		count = len(slice.Filaments)
	}
	if len(slice.Filaments) == 0 || count < len(slice.Filaments) || count > 8 || len(selections) != len(slice.Filaments) ||
		slice.Nozzle == "" || slice.Nozzle != inventory.Nozzle || len(inventory.Sources) == 0 || inventory.Revision == "" {
		return Mapping{}, errInvalidMapping
	}
	if _, err := parseNozzle(inventoryOptional{Present: true, Raw: json.RawMessage(strconv.Quote(inventory.Nozzle))}); err != nil {
		return Mapping{}, errInvalidMapping
	}
	filaments := make(map[int]Filament, len(slice.Filaments))
	for _, filament := range slice.Filaments {
		if filament.ID < 1 || filament.ID > len(slice.Filaments) {
			return Mapping{}, errInvalidMapping
		}
		if _, exists := filaments[filament.ID]; exists || !validMaterial(filament.Material) {
			return Mapping{}, errInvalidMapping
		}
		filaments[filament.ID] = filament
	}
	for id := 1; id <= len(slice.Filaments); id++ {
		if _, exists := filaments[id]; !exists {
			return Mapping{}, errInvalidMapping
		}
	}
	sources := make(map[string]Source, len(inventory.Sources))
	for _, source := range inventory.Sources {
		if !validSourceLabel(source.Label) || !validMaterial(source.Material) {
			return Mapping{}, errInvalidMapping
		}
		if _, exists := sources[source.Label]; exists {
			return Mapping{}, errInvalidMapping
		}
		sources[source.Label] = source
	}
	selectedIDs := make(map[int]bool, len(selections))
	selectedSources := make(map[string]bool, len(selections))
	useExternal := false
	useAMS := false
	slots := make([]int, len(slice.Filaments))
	for _, selection := range selections {
		if selection.ID < 1 || selection.ID > len(slice.Filaments) || selectedIDs[selection.ID] || selectedSources[selection.Source] {
			return Mapping{}, errInvalidMapping
		}
		filament, ok := filaments[selection.ID]
		if !ok {
			return Mapping{}, errInvalidMapping
		}
		source, ok := sources[selection.Source]
		if !ok || filament.Material != source.Material {
			return Mapping{}, errInvalidMapping
		}
		selectedIDs[selection.ID] = true
		selectedSources[selection.Source] = true
		switch {
		case selection.Source == "external":
			if len(slice.Filaments) != 1 || useAMS {
				return Mapping{}, errInvalidMapping
			}
			useExternal = true
		case validAMSSource(selection.Source):
			if useExternal {
				return Mapping{}, errInvalidMapping
			}
			useAMS = true
			slot := amsSlot(selection.Source)
			slots[selection.ID-1] = slot
		default:
			return Mapping{}, errInvalidMapping
		}
	}
	for id := 1; id <= len(slice.Filaments); id++ {
		if !selectedIDs[id] {
			return Mapping{}, errInvalidMapping
		}
	}
	if useExternal {
		return Mapping{UseAMS: false, FilamentCount: count}, nil
	}
	if !useAMS {
		return Mapping{}, errInvalidMapping
	}
	return Mapping{UseAMS: true, Slots: slots, FilamentCount: count}, nil
}

func validSourceLabel(label string) bool { return label == "external" || validAMSSource(label) }

func validAMSSource(label string) bool {
	return len(label) == 2 && (label[0] == 'A' || label[0] == 'B') && label[1] >= '1' && label[1] <= '4'
}

func amsSlot(label string) int {
	return int(label[0]-'A')*4 + int(label[1]-'1')
}
