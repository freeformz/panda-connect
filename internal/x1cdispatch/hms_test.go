package x1cdispatch

import (
	"encoding/json"
	"testing"
)

func TestLensNoticeOnly(t *testing.T) {
	for _, raw := range []string{
		`[{"attr":201326848,"code":65540}]`,
		`[{"code":65540,"attr":201326848}]`,
		" [ {\n\t\"attr\" : 201326848 , \"code\" : 65540 } ] ",
	} {
		if !LensNoticeOnly(json.RawMessage(raw)) {
			t.Errorf("refused %s", raw)
		}
	}
	const entry = `{"attr":201326848,"code":65540}`
	refused := []string{
		``, `null`, `[]`, `{}`, `[{}]`, `[null]`, entry, `[[` + entry + `]]`, `"[` + entry + `]"`,
		`[` + entry + `,` + entry + `]`,
		`[` + entry + `,{"attr":117534720,"code":131074}]`,
		`[{"attr":117534720,"code":131074},` + entry + `]`,
		`[` + entry + `,null]`,
		`[{"attr":201326848}]`, `[{"code":65540}]`,
		`[{"attr":201326848,"code":65541}]`, `[{"attr":201326849,"code":65540}]`, `[{"attr":65540,"code":201326848}]`,
		`[{"attr":201326848,"code":65540,"level":1}]`, `[{"attr":201326848,"code":65540,"level":null}]`,
		`[{"attr":201326848,"attr":201326848,"code":65540}]`, `[{"attr":201326848,"code":65540,"code":65540}]`,
		`[{"attr":201326848,"attr":65540}]`, `[{"attr":1,"attr":201326848,"code":65540}]`,
		`[{"Attr":201326848,"code":65540}]`, `[{"attr":201326848,"CODE":65540}]`,
		`[` + entry + `]x`, `[` + entry + `][]`, `[` + entry + `,]`, `[` + entry,
	}
	for _, value := range []string{`"65540"`, `65540.0`, `6554e1`, `6.554e4`, `65540E0`, `065540`, `+65540`, `-65540`,
		`0x10004`, `null`, `true`, `[65540]`, `{}`} {
		refused = append(refused, `[{"attr":201326848,"code":`+value+`}]`)
	}
	for _, value := range []string{`"201326848"`, `201326848.0`, `2.01326848e8`, `201326848e0`} {
		refused = append(refused, `[{"attr":`+value+`,"code":65540}]`)
	}
	for _, raw := range refused {
		if LensNoticeOnly(json.RawMessage(raw)) {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestUnambiguousReport(t *testing.T) {
	if !UnambiguousReport([]byte(`{"print":{"hms":[],"print_error":0,"ams":{"id":"0"}}}`)) {
		t.Fatal("refused a plain report")
	}
	for _, raw := range []string{
		`{"print":{"hms":[{"code":1}],"hms":[]}}`, `{"print":{"HMS":[{"code":1}],"hms":[]}}`,
		`{"print":{"hms":[],"hmſ":[{"code":1}]}}`, `{"print":{"print_error":1,"print_error":0}}`,
		`{"print":{"hms":[{"code":1}]},"print":{"hms":[]}}`, `{"Print":{},"print":{}}`, `{"Print":{}}`,
		`{"print":null}`, `{"print":[]}`, `{}`, `[]`, `{"print":{}}{}`,
	} {
		if UnambiguousReport([]byte(raw)) {
			t.Errorf("accepted %s", raw)
		}
	}
}
