package x1cdispatch

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
)

type sliceArchiveOptions struct {
	gcode       string
	model       string
	slice       string
	project     string
	md5         bool
	md5Override string
	extra       map[string]string
}

func validArchive(t *testing.T) []byte {
	t.Helper()
	return makeArchive(t, sliceArchiveOptions{
		gcode: "G28\nG1 X1 Y1 Z0.2\n",
		model: `<config><plate><metadata key="plater_id" value="1"/><metadata key="plater_name" value=""/><metadata key="gcode_file" value="Metadata/plate_1.gcode"/></plate></config>`,
		slice: `<config><plate><metadata key="index" value="1"/><metadata key="printer_model_id" value="BL-P001"/><metadata key="nozzle_diameters" value="0.40"/><filament id="1" type=" pla " color="#aBc012" used_for_object="true" used_for_support="false" directly_used="false"/></plate></config>`,
	})
}

func makeArchive(t *testing.T, options sliceArchiveOptions) []byte {
	t.Helper()
	var output bytes.Buffer
	writer := zip.NewWriter(&output)
	members := map[string]string{
		"[Content_Types].xml":            "<Types/>",
		"3D/3dmodel.model":               "<model/>",
		"_rels/.rels":                    "<Relationships/>",
		"Metadata/plate_1.gcode":         options.gcode,
		"Metadata/model_settings.config": options.model,
		"Metadata/slice_info.config":     options.slice,
	}
	if options.project != "" {
		members["Metadata/project_settings.config"] = options.project
	}
	if options.md5 {
		sum := md5.Sum([]byte(options.gcode))
		members["Metadata/plate_1.gcode.md5"] = hex.EncodeToString(sum[:])
	}
	if options.md5Override != "" {
		members["Metadata/plate_1.gcode.md5"] = options.md5Override
	}
	for name, data := range options.extra {
		members[name] = data
	}
	for name, data := range members {
		file, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

func TestInspectValidatesAndNormalizesOnePlate(t *testing.T) {
	result, err := Inspect(context.Background(), validArchive(t))
	if err != nil {
		t.Fatal(err)
	}
	if result.Plate != 1 || result.Model != "Bambu Lab X1 Carbon" || result.Nozzle != "0.4" {
		t.Fatalf("unexpected result: %#v", result)
	}
	if len(result.Filaments) != 1 || result.Filaments[0] != (Filament{ID: 1, Material: "PLA", Color: "#ABC012"}) {
		t.Fatalf("unexpected filaments: %#v", result.Filaments)
	}
}

func TestInspectCarriesConfiguredFilamentCountWithoutReviewExposure(t *testing.T) {
	archive := makeArchive(t, sliceArchiveOptions{
		gcode:   "G1 X1\n",
		model:   modelXML(),
		slice:   sliceXML(),
		project: `{"filament_type":["PLA","ABS","PETG"],"filament_colour":["#000000","#FFFFFF","#FF0000"],"filament_settings_id":["PLA","ABS","PETG"]}`,
	})
	slice, err := Inspect(context.Background(), archive)
	if err != nil {
		t.Fatal(err)
	}
	if slice.FilamentCount != 3 || len(slice.Filaments) != 1 || slice.Filaments[0].ID != 1 {
		t.Fatalf("slice = %+v", slice)
	}
	mapping, err := Map(slice, Inventory{Revision: "revision", Nozzle: "0.4", Sources: []Source{{Label: "external", Material: "PLA"}}},
		[]Selection{{ID: 1, Source: "external"}})
	if err != nil || mapping.FilamentCount != 3 || mapping.UseAMS || mapping.Slots != nil {
		t.Fatalf("mapping = %+v, err=%v", mapping, err)
	}
	data, err := json.Marshal(slice)
	if err != nil || strings.Contains(string(data), "FilamentCount") {
		t.Fatalf("review slice JSON = %s, err=%v", data, err)
	}
}

func TestInspectRejectsInconsistentOrOversizedConfiguredFilamentArrays(t *testing.T) {
	base := sliceArchiveOptions{gcode: "G1 X1\n", model: modelXML(), slice: sliceXML()}
	for _, project := range []string{
		`{"filament_type":["PLA","ABS"],"filament_colour":["#000000"],"filament_settings_id":["PLA","ABS"]}`,
		`{"filament_type":[],"filament_colour":["#000000"]}`,
		`{"filament_type":[null],"filament_colour":["#000000"]}`,
		`{"filament_type":["  "],"filament_colour":["#000000"]}`,
		`{"filament_type":["PLA","PLA","PLA","PLA","PLA","PLA","PLA","PLA","PLA"],"filament_colour":["#000000","#000000","#000000","#000000","#000000","#000000","#000000","#000000","#000000"]}`,
	} {
		base.project = project
		if _, err := Inspect(context.Background(), makeArchive(t, base)); !errors.Is(err, ErrInvalidSlice) {
			t.Errorf("project %s error = %v, want ErrInvalidSlice", project, err)
		}
	}
}

func TestInspectFallbackCountIncludesUnusedDeclaredFilaments(t *testing.T) {
	slice := strings.Replace(sliceXML(), `</plate>`, `<filament id="2" type="ABS" color="#FFFFFF" used_for_object="false"/></plate>`, 1)
	result, err := Inspect(context.Background(), makeArchive(t, sliceArchiveOptions{gcode: "G1 X1\n", model: modelXML(), slice: slice}))
	if err != nil || result.FilamentCount != 2 || len(result.Filaments) != 1 {
		t.Fatalf("slice = %+v, err=%v", result, err)
	}
}

func TestInspectAcceptsOptionalMD5(t *testing.T) {
	archive := makeArchive(t, sliceArchiveOptions{
		gcode: "G1 X1\n",
		model: `<config><plate><metadata key="plater_id" value="1"/><metadata key="plater_name" value="plate"/><metadata key="gcode_file" value="Metadata/plate_1.gcode"/></plate></config>`,
		slice: `<config><plate><metadata key="index" value="1"/><metadata key="printer_model_id" value="BL-P001"/><metadata key="nozzle_diameters" value="0.4"/><filament id="1" type="PETG" color="#ffffff" used_for_object="true"/></plate></config>`,
		md5:   true,
	})
	if _, err := Inspect(context.Background(), archive); err != nil {
		t.Fatal(err)
	}
	archive = makeArchive(t, sliceArchiveOptions{
		gcode:       "G1 X1\n",
		model:       `<config><plate><metadata key="plater_id" value="1"/><metadata key="plater_name" value="plate"/><metadata key="gcode_file" value="Metadata/plate_1.gcode"/></plate></config>`,
		slice:       `<config><plate><metadata key="index" value="1"/><metadata key="printer_model_id" value="BL-P001"/><metadata key="nozzle_diameters" value="0.4"/><filament id="1" type="PETG" color="#ffffff" used_for_object="true"/></plate></config>`,
		md5Override: "00000000000000000000000000000000",
	})
	if _, err := Inspect(context.Background(), archive); !errors.Is(err, ErrInvalidSlice) {
		t.Fatalf("bad md5 error = %v, want ErrInvalidSlice", err)
	}
}

func TestInspectRequiresGCodeCommand(t *testing.T) {
	for _, gcode := range []string{"", "  \n; generated by Orca\n; another comment\n", "(comment only)\n"} {
		archive := makeArchive(t, sliceArchiveOptions{gcode: gcode, model: modelXML(), slice: sliceXML()})
		if _, err := Inspect(context.Background(), archive); err == nil {
			t.Errorf("gcode %q unexpectedly succeeded", gcode)
		}
	}
	archive := makeArchive(t, sliceArchiveOptions{gcode: "; comment\nG1 X1 ; move\n", model: modelXML(), slice: sliceXML()})
	if _, err := Inspect(context.Background(), archive); err != nil {
		t.Fatal(err)
	}
}

func TestInspectAcceptsEmptyPrinterModelIDOnlyWithExactProjectIdentity(t *testing.T) {
	base := sliceArchiveOptions{gcode: "G1 X1\n", model: modelXML(), slice: strings.Replace(sliceXML(), `value="BL-P001"`, `value=""`, 1)}
	base.project = exactIdentityProject()
	if _, err := Inspect(context.Background(), makeArchive(t, base)); err != nil {
		t.Fatalf("exact empty-ID project rejected: %v", err)
	}
	for _, project := range []string{
		"",
		`{"printer_model":"Bambu Lab X1 Carbon"}`,
		`{"printer_model":"Bambu Lab X1 Carbon","printer_settings_id":"wrong","printer_variant":"0.4","nozzle_diameter":["0.4"],"filament_type":["PLA"],"filament_colour":["#000000"]}`,
		`{"printer_model":"Bambu Lab X1 Carbon","printer_settings_id":"Bambu Lab X1 Carbon 0.4 nozzle","printer_variant":"0.6","nozzle_diameter":["0.4"],"filament_type":["PLA"],"filament_colour":["#000000"]}`,
		`{"printer_model":"Bambu Lab X1 Carbon","printer_settings_id":"Bambu Lab X1 Carbon 0.4 nozzle","printer_variant":"0.4","nozzle_diameter":["0.4"],"filament_type":["PLA"]}`,
	} {
		base.project = project
		if _, err := Inspect(context.Background(), makeArchive(t, base)); !errors.Is(err, ErrInvalidSlice) {
			t.Errorf("project %s error = %v, want ErrInvalidSlice", project, err)
		}
	}
	missingID := strings.Replace(sliceXML(), `<metadata key="printer_model_id" value="BL-P001"/>`, "", 1)
	base.project = exactIdentityProject()
	base.slice = missingID
	if _, err := Inspect(context.Background(), makeArchive(t, base)); !errors.Is(err, ErrInvalidSlice) {
		t.Fatalf("missing printer_model_id error = %v, want ErrInvalidSlice", err)
	}
}

func TestInspectRejectsMoreThanEightUsedFilaments(t *testing.T) {
	var filaments strings.Builder
	for id := 1; id <= 9; id++ {
		filaments.WriteString(`<filament id="`)
		filaments.WriteString(strconv.Itoa(id))
		filaments.WriteString(`" type="PLA" color="#000000" used_for_object="true"/>`)
	}
	slice := strings.Replace(sliceXML(), `<filament id="1" type="PLA" color="#000000" used_for_object="true"/>`, filaments.String(), 1)
	if _, err := Inspect(context.Background(), makeArchive(t, sliceArchiveOptions{gcode: "G1 X1\n", model: modelXML(), slice: slice})); !errors.Is(err, ErrInvalidSlice) {
		t.Fatalf("nine used filaments error = %v, want ErrInvalidSlice", err)
	}
}

func TestInspectRejectsMetadataConflictsAndAmbiguity(t *testing.T) {
	tests := []sliceArchiveOptions{
		{gcode: "G1 X1\n", model: strings.Replace(modelXML(), "</plate>", `<metadata key="plater_id" value="1"/></plate>`, 1), slice: sliceXML()},
		{gcode: "G1 X1\n", model: strings.Replace(modelXML(), "</config>", `<plate><metadata key="plater_id" value="2"/></plate></config>`, 1), slice: sliceXML()},
		{gcode: "G1 X1\n", model: strings.Replace(modelXML(), `value="Metadata/plate_1.gcode"`, `value="Metadata/plate_2.gcode"`, 1), slice: sliceXML()},
		{gcode: "G1 X1\n", model: modelXML(), slice: strings.Replace(sliceXML(), `value="BL-P001"`, `value="BL-P002"`, 1)},
		{gcode: "G1 X1\n", model: modelXML(), slice: strings.Replace(sliceXML(), `value="0.4"`, `value="0.6"`, 1)},
	}
	for i, options := range tests {
		if _, err := Inspect(context.Background(), makeArchive(t, options)); !errors.Is(err, ErrInvalidSlice) {
			t.Errorf("case %d error = %v, want ErrInvalidSlice", i, err)
		}
	}
}

func TestInspectRejectsSparseOrDuplicateFilamentIDs(t *testing.T) {
	for _, filaments := range []string{
		`<filament id="1" type="PLA" color="#000000" used_for_object="true"/><filament id="3" type="PETG" color="#ffffff" used_for_object="true"/>`,
		`<filament id="1" type="PLA" color="#000000" used_for_object="true"/><filament id="1" type="PETG" color="#ffffff" used_for_object="false"/>`,
		`<filament id="1" type="PLA" color="#000000" used_for_object="true"/><filament id="2" type="PETG" color="#ffffff" used_for_object="false"/><filament id="2" type="ABS" color="#ffffff" used_for_object="false"/>`,
	} {
		slice := strings.Replace(sliceXML(), `<filament id="1" type="PLA" color="#000000" used_for_object="true"/>`, filaments, 1)
		if _, err := Inspect(context.Background(), makeArchive(t, sliceArchiveOptions{gcode: "G1 X1\n", model: modelXML(), slice: slice})); !errors.Is(err, ErrInvalidSlice) {
			t.Errorf("filaments %q error = %v, want ErrInvalidSlice", filaments, err)
		}
	}
}

func TestInspectCrossChecksProjectSettings(t *testing.T) {
	base := sliceArchiveOptions{gcode: "G1 X1\n", model: modelXML(), slice: sliceXML()}
	for _, project := range []string{
		`{"printer_model":"Other"}`,
		`{"nozzle_diameter":["0.6"]}`,
		`{"filament_type":["ABS"]}`,
		`{"filament_colour":["#ffffff"]}`,
		`{"filament_colour":["#000000"],"filament_colour":["#ABC012"]}`,
	} {
		base.project = project
		if _, err := Inspect(context.Background(), makeArchive(t, base)); !errors.Is(err, ErrInvalidSlice) {
			t.Errorf("project %s error = %v, want ErrInvalidSlice", project, err)
		}
	}
	base.project = `{"printer_model":"Bambu Lab X1 Carbon","nozzle_diameter":["0.40"],"filament_type":["PLA"],"filament_colour":["#000000"]}`
	if _, err := Inspect(context.Background(), makeArchive(t, base)); err != nil {
		t.Fatal(err)
	}
}

func TestInspectRejectsOversizedMetadataAndCanceledContext(t *testing.T) {
	tooLarge := strings.Repeat("x", maxMetadataBytes+1)
	archive := makeArchive(t, sliceArchiveOptions{gcode: "G1 X1\n", model: tooLarge, slice: sliceXML()})
	if _, err := Inspect(context.Background(), archive); !errors.Is(err, ErrInvalidSlice) {
		t.Fatalf("oversized metadata error = %v, want ErrInvalidSlice", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Inspect(ctx, validArchive(t)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context error = %v, want context.Canceled", err)
	}
}

func TestCheckJSONBoundsAndRejectsTrailingOrDuplicateValues(t *testing.T) {
	if err := checkJSON([]byte(`{"a":[1,{"b":true}]}`)); err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{`{"a":1} {"b":2}`, `{"a":1,"a":2}`, `null`, `[1]`, strings.Repeat(`[`, maxJSONDepth+1) + strings.Repeat(`]`, maxJSONDepth+1)} {
		if err := checkJSON([]byte(data)); err == nil {
			t.Errorf("checkJSON(%q) succeeded", data)
		}
	}
}

func exactIdentityProject() string {
	return `{"printer_model":"Bambu Lab X1 Carbon","printer_settings_id":"Bambu Lab X1 Carbon 0.4 nozzle","printer_variant":"0.4","nozzle_diameter":["0.4"],"filament_type":["PLA"],"filament_colour":["#000000"]}`
}

func modelXML() string {
	return `<config><plate><metadata key="plater_id" value="1"/><metadata key="plater_name" value=""/><metadata key="gcode_file" value="Metadata/plate_1.gcode"/></plate></config>`
}

func sliceXML() string {
	return `<config><plate><metadata key="index" value="1"/><metadata key="printer_model_id" value="BL-P001"/><metadata key="nozzle_diameters" value="0.4"/><filament id="1" type="PLA" color="#000000" used_for_object="true"/></plate></config>`
}
