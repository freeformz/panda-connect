package x1cdispatch

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/skaronator/panda-connect/internal/x1cpreview"
	"github.com/skaronator/panda-connect/internal/x1cupload"
)

// ErrInvalidSlice reports a structurally valid archive whose slice metadata is not a
// complete, unambiguous X1 Carbon slice. The error deliberately contains no archive
// member names or raw metadata.
var ErrInvalidSlice = errors.New("slice metadata is invalid")

const (
	maxMetadataBytes = 4 << 20
	maxJSONDepth     = 32
	maxJSONTokens    = 32768
	maxXMLDepth      = 64
	maxXMLTokens     = 32768
)

var plateGCodeRE = regexp.MustCompile(`^Metadata/plate_([1-9][0-9]*)\.gcode$`)

// Inspect validates and summarizes one Bambu/Orca X1 Carbon plate. It validates
// archive structure and checks the optional G-code MD5 sidecar, but never assesses
// G-code safety or executes/extracts archive content to disk.
func Inspect(ctx context.Context, archive []byte) (Slice, error) {
	var result Slice
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := x1cupload.Validate(ctx, archive); err != nil {
		return result, err
	}
	reader, err := x1cpreview.Open(archive)
	if err != nil {
		return result, err
	}

	entries := make(map[string]*zip.File, len(reader.File))
	var gcodeName string
	var sidecars []string
	plate := 0
	for _, file := range reader.File {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if _, exists := entries[file.Name]; exists {
			return result, ErrInvalidSlice
		}
		entries[file.Name] = file
		if strings.HasSuffix(file.Name, ".gcode") {
			match := plateGCodeRE.FindStringSubmatch(file.Name)
			if match == nil || gcodeName != "" {
				return result, ErrInvalidSlice
			}
			gcodeName = file.Name
			plate, err = strconv.Atoi(match[1])
			if err != nil || plate <= 0 {
				return result, ErrInvalidSlice
			}
		}
		if strings.HasSuffix(file.Name, ".gcode.md5") {
			sidecars = append(sidecars, file.Name)
		}
	}
	if gcodeName == "" {
		return result, ErrInvalidSlice
	}
	for _, sidecar := range sidecars {
		if sidecar != gcodeName+".md5" {
			return result, ErrInvalidSlice
		}
	}

	gcode := entries[gcodeName]
	if ok, readErr := hasGCodeCommand(ctx, gcode); readErr != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, ErrInvalidSlice
	} else if !ok {
		return result, ErrInvalidSlice
	}
	if sidecar := entries[gcodeName+".md5"]; sidecar != nil {
		data, readErr := readMember(ctx, sidecar)
		if readErr != nil {
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			return result, ErrInvalidSlice
		}
		if !validMD5(data, gcode, ctx) {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			return result, ErrInvalidSlice
		}
	}

	modelData, ok := entries["Metadata/model_settings.config"]
	if !ok {
		return result, ErrInvalidSlice
	}
	model, err := parseModelSettings(ctx, modelData)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, ErrInvalidSlice
	}
	if model.index != plate || model.gcode != gcodeName || !model.namePresent {
		return result, ErrInvalidSlice
	}
	sliceData, ok := entries["Metadata/slice_info.config"]
	if !ok {
		return result, ErrInvalidSlice
	}
	info, err := parseSliceInfo(ctx, sliceData)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, ErrInvalidSlice
	}
	if info.index != plate || !info.modelPresent || (info.model != "" && info.model != "BL-P001") || info.nozzle != "0.4" {
		return result, ErrInvalidSlice
	}
	filamentCount, err := crossCheckProject(ctx, entries["Metadata/project_settings.config"], info.filaments, info.maxID, info.model == "")
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, ErrInvalidSlice
	}
	bedType, err := plateBedType(ctx, entries[strings.TrimSuffix(gcodeName, ".gcode")+".json"])
	if err != nil {
		return result, err
	}
	return Slice{Plate: plate, Model: "Bambu Lab X1 Carbon", Nozzle: info.nozzle,
		Filaments: info.filaments, BedType: bedType, FilamentCount: filamentCount}, nil
}

// plateBedType returns the bed_type of the reviewed plate's own metadata member. It is an optional hint, so a missing,
// oversized, ambiguous or unrecognized value yields "" and never refuses the slice. The only error is the context's.
func plateBedType(ctx context.Context, file *zip.File) (string, error) {
	var bedType string
	if data, err := readMember(ctx, file); err == nil && checkJSON(data) == nil {
		// A map matches the key exactly, where a struct field would also accept other capitalizations.
		var object map[string]json.RawMessage
		var value string
		if json.Unmarshal(data, &object) == nil && json.Unmarshal(object["bed_type"], &value) == nil &&
			slices.Contains(BedTypes, value) {
			bedType = value
		}
	}
	return bedType, ctx.Err()
}

type modelSettings struct {
	index       int
	namePresent bool
	gcode       string
	plates      int
}

type sliceInfo struct {
	index        int
	model        string
	modelPresent bool
	nozzle       string
	filaments    []Filament
	maxID        int
}

type xmlAttrs struct {
	values map[string]string
}

func attrs(start xml.StartElement) (xmlAttrs, error) {
	values := make(map[string]string, len(start.Attr))
	for _, attr := range start.Attr {
		if attr.Name.Space != "" || attr.Name.Local == "" {
			return xmlAttrs{}, ErrInvalidSlice
		}
		if _, exists := values[attr.Name.Local]; exists {
			return xmlAttrs{}, ErrInvalidSlice
		}
		values[attr.Name.Local] = attr.Value
	}
	return xmlAttrs{values: values}, nil
}

func (a xmlAttrs) get(name string) (string, bool) {
	value, ok := a.values[name]
	return value, ok
}

func parseModelSettings(ctx context.Context, file *zip.File) (modelSettings, error) {
	data, err := readMember(ctx, file)
	if err != nil {
		return modelSettings{}, err
	}
	decoder := xml.NewDecoder(bytes.NewReader(data))
	decoder.Strict = true
	var result modelSettings
	var stack []string
	var tokens int
	rootSeen, rootClosed := false, false
	for {
		if err := ctx.Err(); err != nil {
			return modelSettings{}, err
		}
		token, tokenErr := decoder.Token()
		if tokenErr == io.EOF {
			break
		}
		if tokenErr != nil {
			return modelSettings{}, ErrInvalidSlice
		}
		tokens++
		if tokens > maxXMLTokens {
			return modelSettings{}, ErrInvalidSlice
		}
		switch item := token.(type) {
		case xml.StartElement:
			if item.Name.Space != "" {
				return modelSettings{}, ErrInvalidSlice
			}
			if _, err := attrs(item); err != nil {
				return modelSettings{}, err
			}
			if !rootSeen {
				if item.Name.Local != "config" || len(stack) != 0 {
					return modelSettings{}, ErrInvalidSlice
				}
				rootSeen = true
			} else if rootClosed {
				return modelSettings{}, ErrInvalidSlice
			}
			if item.Name.Local == "plate" && len(stack) == 1 {
				result.plates++
				if result.plates > 1 {
					return modelSettings{}, ErrInvalidSlice
				}
			}
			if item.Name.Local == "metadata" && len(stack) == 2 && stack[1] == "plate" {
				if err := modelMetadata(&result, item); err != nil {
					return modelSettings{}, err
				}
			}
			stack = append(stack, item.Name.Local)
			if len(stack) > maxXMLDepth {
				return modelSettings{}, ErrInvalidSlice
			}
		case xml.EndElement:
			if len(stack) == 0 || stack[len(stack)-1] != item.Name.Local {
				return modelSettings{}, ErrInvalidSlice
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				rootClosed = true
			}
		case xml.CharData:
			if len(stack) == 0 && strings.TrimSpace(string(item)) != "" {
				return modelSettings{}, ErrInvalidSlice
			}
		case xml.Comment:
		case xml.ProcInst:
			if item.Target != "xml" {
				return modelSettings{}, ErrInvalidSlice
			}
		case xml.Directive:
			return modelSettings{}, ErrInvalidSlice
		}
	}
	if !rootSeen || !rootClosed || len(stack) != 0 || result.plates != 1 || result.index <= 0 || !result.namePresent || result.gcode == "" {
		return modelSettings{}, ErrInvalidSlice
	}
	return result, nil
}

func modelMetadata(result *modelSettings, start xml.StartElement) error {
	parsed, err := attrs(start)
	if err != nil {
		return err
	}
	key, keyOK := parsed.get("key")
	value, valueOK := parsed.get("value")
	if !keyOK || !valueOK {
		return ErrInvalidSlice
	}
	switch key {
	case "plater_id":
		if result.index != 0 || value == "" {
			return ErrInvalidSlice
		}
		result.index, err = strconv.Atoi(value)
		if err != nil || result.index <= 0 || strconv.Itoa(result.index) != value {
			return ErrInvalidSlice
		}
	case "plater_name":
		if result.namePresent {
			return ErrInvalidSlice
		}
		result.namePresent = true
	case "gcode_file":
		if result.gcode != "" || value == "" {
			return ErrInvalidSlice
		}
		result.gcode = value
	}
	return nil
}

func parseSliceInfo(ctx context.Context, file *zip.File) (sliceInfo, error) {
	data, err := readMember(ctx, file)
	if err != nil {
		return sliceInfo{}, err
	}
	decoder := xml.NewDecoder(bytes.NewReader(data))
	decoder.Strict = true
	var result sliceInfo
	var stack []string
	var tokens int
	rootSeen, rootClosed := false, false
	plateCount := 0
	ids := make(map[int]bool)
	usedIDs := make(map[int]bool)
	for {
		if err := ctx.Err(); err != nil {
			return sliceInfo{}, err
		}
		token, tokenErr := decoder.Token()
		if tokenErr == io.EOF {
			break
		}
		if tokenErr != nil {
			return sliceInfo{}, ErrInvalidSlice
		}
		tokens++
		if tokens > maxXMLTokens {
			return sliceInfo{}, ErrInvalidSlice
		}
		switch item := token.(type) {
		case xml.StartElement:
			if item.Name.Space != "" {
				return sliceInfo{}, ErrInvalidSlice
			}
			parsed, attrErr := attrs(item)
			if attrErr != nil {
				return sliceInfo{}, attrErr
			}
			if !rootSeen {
				if item.Name.Local != "config" || len(stack) != 0 {
					return sliceInfo{}, ErrInvalidSlice
				}
				rootSeen = true
			} else if rootClosed {
				return sliceInfo{}, ErrInvalidSlice
			}
			if item.Name.Local == "plate" && len(stack) == 1 {
				plateCount++
				if plateCount > 1 {
					return sliceInfo{}, ErrInvalidSlice
				}
			}
			if len(stack) == 2 && stack[1] == "plate" {
				switch item.Name.Local {
				case "metadata":
					if err := sliceMetadata(&result, parsed); err != nil {
						return sliceInfo{}, err
					}
				case "filament":
					filament, used, filamentErr := parseFilament(parsed)
					if filamentErr != nil {
						return sliceInfo{}, filamentErr
					}
					if filament.ID > 8 {
						return sliceInfo{}, ErrInvalidSlice
					}
					result.maxID = max(result.maxID, filament.ID)
					if ids[filament.ID] {
						return sliceInfo{}, ErrInvalidSlice
					}
					ids[filament.ID] = true
					if used {
						usedIDs[filament.ID] = true
						result.filaments = append(result.filaments, filament)
					}
				case "mixed_filament":
					return sliceInfo{}, ErrInvalidSlice
				}
			}
			stack = append(stack, item.Name.Local)
			if len(stack) > maxXMLDepth {
				return sliceInfo{}, ErrInvalidSlice
			}
		case xml.EndElement:
			if len(stack) == 0 || stack[len(stack)-1] != item.Name.Local {
				return sliceInfo{}, ErrInvalidSlice
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				rootClosed = true
			}
		case xml.CharData:
			if len(stack) == 0 && strings.TrimSpace(string(item)) != "" {
				return sliceInfo{}, ErrInvalidSlice
			}
		case xml.Comment:
		case xml.ProcInst:
			if item.Target != "xml" {
				return sliceInfo{}, ErrInvalidSlice
			}
		case xml.Directive:
			return sliceInfo{}, ErrInvalidSlice
		}
	}
	if !rootSeen || !rootClosed || len(stack) != 0 || plateCount != 1 || result.index <= 0 || !result.modelPresent || result.nozzle == "" || len(result.filaments) == 0 || len(result.filaments) > 8 {
		return sliceInfo{}, ErrInvalidSlice
	}
	for index := 1; index <= len(result.filaments); index++ {
		if !usedIDs[index] {
			return sliceInfo{}, ErrInvalidSlice
		}
	}
	return result, nil
}

func sliceMetadata(result *sliceInfo, parsed xmlAttrs) error {
	key, keyOK := parsed.get("key")
	value, valueOK := parsed.get("value")
	if !keyOK || !valueOK || (value == "" && key != "printer_model_id") {
		return ErrInvalidSlice
	}
	switch key {
	case "index":
		if result.index != 0 {
			return ErrInvalidSlice
		}
		var err error
		result.index, err = strconv.Atoi(value)
		if err != nil || result.index <= 0 || strconv.Itoa(result.index) != value {
			return ErrInvalidSlice
		}
	case "printer_model_id":
		if result.modelPresent || (value != "" && value != "BL-P001") {
			return ErrInvalidSlice
		}
		result.model = value
		result.modelPresent = true
	case "nozzle_diameters":
		if result.nozzle != "" {
			return ErrInvalidSlice
		}
		values := strings.Fields(value)
		if len(values) != 1 || normalizeNozzle(values[0]) != "0.4" {
			return ErrInvalidSlice
		}
		result.nozzle = "0.4"
	}
	return nil
}

func parseFilament(parsed xmlAttrs) (Filament, bool, error) {
	idText, idOK := parsed.get("id")
	typeText, typeOK := parsed.get("type")
	colorText, colorOK := parsed.get("color")
	if !idOK || !typeOK || !colorOK {
		return Filament{}, false, ErrInvalidSlice
	}
	id, err := strconv.Atoi(idText)
	if err != nil || id <= 0 || strconv.Itoa(id) != idText {
		return Filament{}, false, ErrInvalidSlice
	}
	material, ok := normalizeMaterial(typeText)
	if !ok {
		return Filament{}, false, ErrInvalidSlice
	}
	color, ok := normalizeColor(colorText)
	if !ok {
		return Filament{}, false, ErrInvalidSlice
	}
	used, found := false, false
	for _, key := range []string{"used_for_object", "used_for_support", "directly_used"} {
		if value, exists := parsed.get(key); exists {
			flag, flagErr := parseBool(value)
			if flagErr != nil {
				return Filament{}, false, ErrInvalidSlice
			}
			used = used || flag
			found = true
		}
	}
	if !found {
		return Filament{}, false, ErrInvalidSlice
	}
	return Filament{ID: id, Material: material, Color: color}, used, nil
}

func crossCheckProject(ctx context.Context, file *zip.File, filaments []Filament, maxID int, requireIdentity bool) (int, error) {
	if file == nil {
		if requireIdentity {
			return 0, ErrInvalidSlice
		}
		return maxID, nil
	}
	data, err := readMember(ctx, file)
	if err != nil {
		return 0, err
	}
	if err := checkJSON(data); err != nil {
		return 0, ErrInvalidSlice
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil || object == nil {
		return 0, ErrInvalidSlice
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !projectString(object, "printer_model", "Bambu Lab X1 Carbon", requireIdentity) ||
		!projectString(object, "printer_settings_id", "Bambu Lab X1 Carbon 0.4 nozzle", requireIdentity) ||
		!projectString(object, "printer_variant", "0.4", requireIdentity) {
		return 0, ErrInvalidSlice
	}
	if value, present := object["nozzle_diameter"]; present || requireIdentity {
		if !present {
			return 0, ErrInvalidSlice
		}
		values, ok := jsonStrings(value)
		if !ok || len(values) != 1 || normalizeNozzle(values[0]) != "0.4" || (requireIdentity && values[0] != "0.4") {
			return 0, ErrInvalidSlice
		}
	}
	count, ok := projectFilamentCount(object)
	if count == 0 {
		count = maxID
	}
	if !ok || count < len(filaments) || count < maxID ||
		!projectFilamentTypes(object, "filament_type", filaments, requireIdentity) ||
		!projectFilamentColors(object, "filament_colour", filaments, requireIdentity) {
		return 0, ErrInvalidSlice
	}
	return count, nil
}

func projectString(object map[string]json.RawMessage, name, expected string, required bool) bool {
	value, present := object[name]
	if !present {
		return !required
	}
	var actual string
	return json.Unmarshal(value, &actual) == nil && actual == expected
}

func projectFilamentCount(object map[string]json.RawMessage) (int, bool) {
	count := 0
	for _, name := range []string{"filament_type", "filament_colour", "filament_settings_id"} {
		value, present := object[name]
		if !present {
			continue
		}
		values, ok := jsonStrings(value)
		if !ok || len(values) == 0 || len(values) > 8 {
			return 0, false
		}
		for _, entry := range values {
			if strings.TrimSpace(entry) == "" {
				return 0, false
			}
		}
		if count == 0 {
			count = len(values)
		} else if count != len(values) {
			return 0, false
		}
	}
	return count, true
}

func projectFilamentTypes(object map[string]json.RawMessage, name string, filaments []Filament, required bool) bool {
	value, present := object[name]
	if !present {
		return !required
	}
	values, ok := jsonStrings(value)
	if !ok || len(values) < len(filaments) {
		return false
	}
	for _, filament := range filaments {
		material, materialOK := normalizeMaterial(values[filament.ID-1])
		if !materialOK || material != filament.Material {
			return false
		}
	}
	return true
}

func projectFilamentColors(object map[string]json.RawMessage, name string, filaments []Filament, required bool) bool {
	value, present := object[name]
	if !present {
		return !required
	}
	values, ok := jsonStrings(value)
	if !ok || len(values) < len(filaments) {
		return false
	}
	for _, filament := range filaments {
		color, colorOK := normalizeColor(values[filament.ID-1])
		if !colorOK || color != filament.Color {
			return false
		}
	}
	return true
}

func jsonStrings(data []byte) ([]string, bool) {
	var values []string
	if err := json.Unmarshal(data, &values); err != nil {
		return nil, false
	}
	return values, true
}

func checkJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var tokens int
	var walk func(int) error
	walk = func(depth int) error {
		tokens++
		if tokens > maxJSONTokens || depth > maxJSONDepth {
			return ErrInvalidSlice
		}
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		if depth == 0 && token != json.Delim('{') {
			return ErrInvalidSlice
		}
		switch value := token.(type) {
		case json.Delim:
			switch value {
			case '{':
				keys := make(map[string]bool)
				for decoder.More() {
					keyToken, keyErr := decoder.Token()
					key, keyOK := keyToken.(string)
					if keyErr != nil || !keyOK || keys[key] {
						return ErrInvalidSlice
					}
					keys[key] = true
					if err := walk(depth + 1); err != nil {
						return err
					}
				}
				end, endErr := decoder.Token()
				if endErr != nil || end != json.Delim('}') {
					return ErrInvalidSlice
				}
			case '[':
				for decoder.More() {
					if err := walk(depth + 1); err != nil {
						return err
					}
				}
				end, endErr := decoder.Token()
				if endErr != nil || end != json.Delim(']') {
					return ErrInvalidSlice
				}
			}
		}
		return nil
	}
	if err := walk(0); err != nil {
		return err
	}
	if token, err := decoder.Token(); err != io.EOF || token != nil {
		return ErrInvalidSlice
	}
	return nil
}

func readMember(ctx context.Context, file *zip.File) ([]byte, error) {
	if file == nil || file.UncompressedSize64 > maxMetadataBytes {
		return nil, ErrInvalidSlice
	}
	reader, err := file.Open()
	if err != nil {
		return nil, ErrInvalidSlice
	}
	defer reader.Close()
	var data bytes.Buffer
	data.Grow(int(file.UncompressedSize64))
	buffer := make([]byte, 32<<10)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		readLimit := len(buffer)
		if remaining := maxMetadataBytes + 1 - data.Len(); remaining < readLimit {
			readLimit = remaining
		}
		if readLimit <= 0 {
			return nil, ErrInvalidSlice
		}
		n, readErr := reader.Read(buffer[:readLimit])
		if n > 0 {
			_, _ = data.Write(buffer[:n])
		}
		if data.Len() > maxMetadataBytes {
			return nil, ErrInvalidSlice
		}
		if readErr == io.EOF {
			if uint64(data.Len()) != file.UncompressedSize64 {
				return nil, ErrInvalidSlice
			}
			return data.Bytes(), nil
		}
		if readErr != nil {
			return nil, ErrInvalidSlice
		}
	}
}

func hasGCodeCommand(ctx context.Context, file *zip.File) (bool, error) {
	if file == nil || file.UncompressedSize64 == 0 {
		return false, ErrInvalidSlice
	}
	reader, err := file.Open()
	if err != nil {
		return false, ErrInvalidSlice
	}
	defer reader.Close()
	buffer := make([]byte, 32<<10)
	inParentheticalComment := false
	inLineComment := false
	lineHasCommand := false
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		n, readErr := reader.Read(buffer)
		for _, char := range buffer[:n] {
			switch char {
			case '\n', '\r':
				if lineHasCommand {
					return true, nil
				}
				lineHasCommand = false
				inParentheticalComment = false
				inLineComment = false
			case ';':
				if !inParentheticalComment {
					if lineHasCommand {
						return true, nil
					}
					inLineComment = true
				}
			case '(':
				if !inLineComment && !lineHasCommand {
					inParentheticalComment = true
				}
			case ')':
				if inParentheticalComment {
					inParentheticalComment = false
				}
			default:
				if !inLineComment && !inParentheticalComment && char > ' ' {
					lineHasCommand = true
				}
			}
		}
		if readErr == io.EOF {
			return lineHasCommand, nil
		}
		if readErr != nil {
			return false, ErrInvalidSlice
		}
	}
}

func validMD5(data []byte, file *zip.File, ctx context.Context) bool {
	text := strings.TrimSpace(string(data))
	if len(text) != md5.Size*2 {
		return false
	}
	decoded, err := hex.DecodeString(text)
	if err != nil {
		return false
	}
	reader, err := file.Open()
	if err != nil {
		return false
	}
	defer reader.Close()
	hash := md5.New()
	buffer := make([]byte, 32<<10)
	for {
		if ctx.Err() != nil {
			return false
		}
		n, readErr := reader.Read(buffer)
		if n > 0 {
			_, _ = hash.Write(buffer[:n])
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return false
		}
	}
	return bytes.Equal(decoded, hash.Sum(nil))
}

func normalizeMaterial(value string) (string, bool) {
	value = strings.TrimSpace(value)
	if value == "" || !utf8.ValidString(value) || strings.IndexFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return "", false
	}
	return strings.ToUpper(value), true
}

func normalizeColor(value string) (string, bool) {
	if len(value) != 7 || value[0] != '#' {
		return "", false
	}
	for _, char := range value[1:] {
		if !((char >= '0' && char <= '9') || (char >= 'a' && char <= 'f') || (char >= 'A' && char <= 'F')) {
			return "", false
		}
	}
	return strings.ToUpper(value), true
}

func normalizeNozzle(value string) string {
	value = strings.TrimSpace(value)
	if value == "0.4" || (strings.HasPrefix(value, "0.4") && strings.Trim(value[3:], "0") == "") {
		return "0.4"
	}
	return value
}

func parseBool(value string) (bool, error) {
	switch value {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("invalid bool")
	}
}
