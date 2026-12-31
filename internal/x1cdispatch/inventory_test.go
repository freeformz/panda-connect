package x1cdispatch

import (
	"strings"
	"testing"
)

func inventoryFrame(trayNow string) []byte {
	return []byte(`{"print":{"command":"push_status","msg":0,"nozzle_diameter":"0.400","ams":{"ams_exist_bits":"3","tray_exist_bits":"12","tray_now":"` + trayNow + `","ams":[{"id":"0","tray":[{"id":"0"},{"id":"1","tray_type":"PLA","tray_color":"aabbccff"},{"id":"2"},{"id":"3"}]},{"id":"1","tray":[{"id":"0","tray_type":"ABS","tray_color":"112233FF"},{"id":"1"},{"id":"2"},{"id":"3"}]}]},"vt_tray":{"id":"255","tray_type":"PETG","tray_color":"445566FF"}}}`)
}

func TestParseInventoryUsesExplicitLoadedBitsAndNormalizes(t *testing.T) {
	inventory, err := ParseInventory(inventoryFrame("255"))
	if err != nil {
		t.Fatalf("ParseInventory() error = %v", err)
	}
	if inventory.Nozzle != "0.4" || len(inventory.Sources) != 2 {
		t.Fatalf("inventory = %+v", inventory)
	}
	if inventory.Sources[0] != (Source{Label: "A2", Material: "PLA", Color: "#AABBCC"}) ||
		inventory.Sources[1] != (Source{Label: "B1", Material: "ABS", Color: "#112233"}) {
		t.Fatalf("sources = %+v", inventory.Sources)
	}
	if inventory.Revision == "" || len(inventory.Revision) != 64 {
		t.Fatalf("revision = %q", inventory.Revision)
	}
	volatile := strings.Replace(string(inventoryFrame("255")), `"tray_now":"255"`, `"tray_now":"1"`, 1)
	other, err := ParseInventory([]byte(volatile))
	if err != nil || other.Revision != inventory.Revision {
		t.Fatalf("volatile revision changed: other=%+v err=%v", other, err)
	}
}

func TestParseInventoryRequiresExactClaimedIDs(t *testing.T) {
	tests := []struct {
		name string
		edit string
	}{
		{"missing unit", `{"id":"1","tray":[{"id":"0","tray_type":"ABS","tray_color":"112233FF"}]}`},
		{"duplicate unit", `{"id":"0","tray":[]},{"id":"0","tray":[]}`},
		{"missing loaded tray", `{"id":"0","tray":[{"id":"0"},{"id":"2"},{"id":"3"}]},{"id":"1","tray":[{"id":"0","tray_type":"ABS","tray_color":"112233FF"}]}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			frame := string(inventoryFrame("255"))
			start := strings.Index(frame, `"ams":[`) + len(`"ams":[`)
			end := strings.Index(frame[start:], `],"vt_tray"`) + start
			frame = frame[:start] + test.edit + frame[end:]
			if _, err := ParseInventory([]byte(frame)); err == nil {
				t.Fatal("accepted ambiguous AMS identifiers")
			}
		})
	}
}

func TestParseInventoryExternalRequiresIndependentVTTray(t *testing.T) {
	frame := string(inventoryFrame("254"))
	inventory, err := ParseInventory([]byte(frame))
	if err != nil || len(inventory.Sources) != 3 || inventory.Sources[2].Label != "external" {
		t.Fatalf("external inventory = %+v, err=%v", inventory, err)
	}
	withoutVT := strings.Replace(frame, `,"vt_tray":{"id":"255","tray_type":"PETG","tray_color":"445566FF"}`, "", 1)
	if _, err := ParseInventory([]byte(withoutVT)); err == nil {
		t.Fatal("accepted external feed without independent vt_tray")
	}
}

func TestParseInventoryAcceptsAnAlreadyClassifiedUnmarkedFullFrame(t *testing.T) {
	frame := strings.Replace(string(inventoryFrame("255")), `,"msg":0`, "", 1)
	if _, err := ParseInventory([]byte(frame)); err != nil {
		t.Fatalf("unmarked full frame: %v", err)
	}
}

func TestParseInventoryRejectsUnknownMaterial(t *testing.T) {
	frame := strings.Replace(string(inventoryFrame("255")), `"tray_type":"PLA"`, `"tray_type":"---"`, 1)
	if _, err := ParseInventory([]byte(frame)); err == nil {
		t.Fatal("accepted placeholder material")
	}
}

func TestParseInventoryDoesNotInferExternalFromVTTray(t *testing.T) {
	inventory, err := ParseInventory(inventoryFrame("255"))
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range inventory.Sources {
		if source.Label == "external" {
			t.Fatal("inferred external source from inactive vt_tray")
		}
	}
}

func TestMapRequiresExplicitSequentialSelections(t *testing.T) {
	inventory, err := ParseInventory(inventoryFrame("255"))
	if err != nil {
		t.Fatal(err)
	}
	slice := Slice{Nozzle: "0.4", Filaments: []Filament{
		{ID: 1, Material: "PLA", Color: "#FFFFFF"},
		{ID: 2, Material: "ABS", Color: "#000000"},
	}}
	mapping, err := Map(slice, inventory, []Selection{{ID: 1, Source: "A2"}, {ID: 2, Source: "B1"}})
	if err != nil || !mapping.UseAMS || len(mapping.Slots) != 2 || mapping.Slots[0] != 1 || mapping.Slots[1] != 4 {
		t.Fatalf("mapping = %+v, err=%v", mapping, err)
	}
	for _, selections := range [][]Selection{
		{{ID: 1, Source: "A2"}, {ID: 1, Source: "B1"}},
		{{ID: 1, Source: "A1"}, {ID: 2, Source: "B1"}},
		{{ID: 2, Source: "A2"}, {ID: 1, Source: "B1"}},
	} {
		if _, err := Map(slice, inventory, selections); err == nil {
			t.Fatalf("accepted invalid selections: %+v", selections)
		}
	}
}

func TestMapExternalIsOneFilamentAndNoAMS(t *testing.T) {
	inventory, err := ParseInventory(inventoryFrame("254"))
	if err != nil {
		t.Fatal(err)
	}
	slice := Slice{Nozzle: "0.4", Filaments: []Filament{{ID: 1, Material: "PETG"}}}
	mapping, err := Map(slice, inventory, []Selection{{ID: 1, Source: "external"}})
	if err != nil || mapping.UseAMS || mapping.Slots != nil || mapping.FilamentCount != 1 {
		t.Fatalf("external mapping = %+v, err=%v", mapping, err)
	}
	multi := Slice{Nozzle: "0.4", Filaments: []Filament{{ID: 1, Material: "PETG"}, {ID: 2, Material: "PLA"}}}
	if _, err := Map(multi, inventory, []Selection{{ID: 1, Source: "external"}, {ID: 2, Source: "A2"}}); err == nil {
		t.Fatal("accepted mixed external mapping")
	}
}

func TestParseInventoryAllowsAbsentUnloadedTrayLists(t *testing.T) {
	frame := string(inventoryFrame("255"))
	frame = strings.Replace(frame, `{"id":"0","tray":[{"id":"0"},{"id":"1","tray_type":"PLA","tray_color":"aabbccff"},{"id":"2"},{"id":"3"}]}`, `{"id":"0"}`, 1)
	frame = strings.Replace(frame, `"tray_exist_bits":"12"`, `"tray_exist_bits":"10"`, 1)
	if inventory, err := ParseInventory([]byte(frame)); err != nil || len(inventory.Sources) != 1 || inventory.Sources[0].Label != "B1" {
		t.Fatalf("absent unloaded trays = %+v, err=%v", inventory, err)
	}
}

func TestInventoryIdentityAndAmbiguity(t *testing.T) {
	raw := string(inventoryFrame("254"))
	inv, err := ParseInventory([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range [][2]string{{`"id":"255"`, `"id":"1"`}, {`"id":"1"`, `"id":"+1"`}, {`"tray_type":"PLA"`, `"tray_type":"ABS","tray_type":"PLA"`}} {
		if _, err := ParseInventory([]byte(strings.Replace(raw, change[0], change[1], 1))); err == nil {
			t.Errorf("accepted %v", change)
		}
	}
	for _, where := range []string{`"tray_type":"PLA"`, `"tray_type":"PETG"`} {
		next, err := ParseInventory([]byte(strings.Replace(raw, where, where+`,"tag_uid":"test-tag"`, 1)))
		if err != nil || next.Revision == inv.Revision {
			t.Errorf("missed change at %s: %v", where, err)
		}
	}
}
