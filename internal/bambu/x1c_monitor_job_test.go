package bambu

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
)

const (
	syntheticX1CJobPrefix = "/sdcard/"
	verifiedJobFile       = "/sdcard/model.gcode.3mf"
	exposedJobPath        = `"sdcard/model.gcode.3mf"`
)

func x1cJobFrame(t *testing.T, gcodeFile string) []byte {
	t.Helper()
	encoded, err := json.Marshal(gcodeFile)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(strings.Replace(string(fixture(t, "x1c-running.synthetic.json")),
		`"sample-calibration.gcode.3mf"`, string(encoded), 1))
}

func requireX1CJob(t *testing.T, state map[string]json.RawMessage, path string) {
	t.Helper()
	if string(state[connectorapi.JobIDPath]) != `"task:2002"` || string(state[connectorapi.JobPathPath]) != path {
		t.Fatalf("job id = %s, path = %s, want path %s", state[connectorapi.JobIDPath], state[connectorapi.JobPathPath], path)
	}
}

func TestX1CStorageJobPathOverWire(t *testing.T) {
	card := &fakeX1CCard{}
	d := syntheticX1CStorage(card)
	d.jobPrefixes = map[string]string{syntheticX1CFirmware: syntheticX1CJobPrefix}
	p := x1cFake(t, "x1c-running.synthetic.json")
	p.report = x1cJobFrame(t, verifiedJobFile)
	wireDriver, _, _, _ := startX1CWire(t, d)
	s, err := wireDriver.Connect(t.Context(), p.endpoint, grantedX1CReads())
	if err != nil {
		t.Fatal(err)
	}
	requireX1CJob(t, readUntil(t, s.State(), "/state"), exposedJobPath)

	for _, step := range []struct{ file, want string }{
		{"sdcard/model.gcode.3mf", "null"}, // Trimming alone would have named the exposed file.
		{"/data/Metadata/plate_1.gcode", "null"},
		{verifiedJobFile, exposedJobPath},
		{"/sdcard/../model.gcode.3mf", "null"},
	} {
		p.report = x1cJobFrame(t, step.file)
		if result, err := s.Do(t.Context(), connectorapi.Command{Verb: VerbSendStateInfo}); err != nil || !result.OK {
			t.Fatalf("refresh failed: %+v %v", result, err)
		}
		requireX1CJob(t, readUntil(t, s.State(), "/state"), step.want)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	p.report = x1cJobFrame(t, verifiedJobFile)
	reconnected, err := wireDriver.Connect(t.Context(), p.endpoint, grantedX1CReads())
	if err != nil {
		t.Fatal(err)
	}
	defer reconnected.Close()
	requireX1CJob(t, readUntil(t, reconnected.State(), "/state"), exposedJobPath)
	if opens, _ := card.recorded(); len(opens) != 0 {
		t.Fatalf("telemetry opened storage: %d", len(opens))
	}
}

func TestX1CJobPathNeedsStorageAndVerifiedPrefix(t *testing.T) {
	synthetic := map[string]string{syntheticX1CFirmware: syntheticX1CJobPrefix}
	for name, test := range map[string]struct {
		prefixes   map[string]string
		profile    connectorapi.Set
		file, want string
	}{
		"production prefix table": {x1cVerifiedJobPrefixes(), grantedX1CReads(), verifiedJobFile, "null"},
		"prefix of other firmware": {
			map[string]string{"01.00.00.00": syntheticX1CJobPrefix}, grantedX1CReads(), verifiedJobFile, "null",
		},
		// Monitoring-only sessions keep publishing the raw value without its leading slash.
		"monitoring only": {synthetic, x1cRefreshOnly(), "/data/Metadata/plate_1.gcode", `"data/Metadata/plate_1.gcode"`},
	} {
		t.Run(name, func(t *testing.T) {
			d := syntheticX1CStorage(&fakeX1CCard{})
			d.jobPrefixes = test.prefixes
			p := x1cFake(t, "x1c-running.synthetic.json")
			p.report = x1cJobFrame(t, test.file)
			s, err := d.Connect(t.Context(), p.endpoint, test.profile)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			requireX1CJob(t, readUntil(t, s.State(), "/state"), test.want)
		})
	}
	if prefixes := x1cVerifiedJobPrefixes(); len(prefixes) != 0 {
		t.Fatalf("production job prefix table must stay empty without an approved probe: %v", prefixes)
	}
}

func TestX1CJobPath(t *testing.T) {
	deepest := strings.Repeat("d/", x1cMaxDepth-1) + "model.gcode.3mf"
	for _, test := range []struct{ prefix, raw, want string }{
		{"/sdcard/", "/sdcard/model.gcode.3mf", "sdcard/model.gcode.3mf"},
		{"/sdcard/", "/sdcard/cache/My Model.gcode.3mf", "sdcard/cache/My Model.gcode.3mf"},
		{"/", "/model.gcode.3mf", "sdcard/model.gcode.3mf"},
		{"/sdcard/", "/sdcard/" + deepest, "sdcard/" + deepest},
		{"/sdcard/", "/sdcard/d/" + deepest, ""},
		{"", "/sdcard/model", ""},
		{"/sdcard", "/sdcard/model", ""},
		{"sdcard/", "sdcard/model", ""},
		{"/sdcard/", "sdcard/model", ""},
		{"/sdcard/", "model", ""},
		{"/sdcard/", "/sdcardx/model", ""},
		{"/sdcard/", "/SDCARD/model", ""},
		{"/sdcard/", "ftp:///sdcard/model", ""},
		{"/sdcard/", "/sdcard/", ""},
		{"/sdcard/", "/sdcard//model", ""},
		{"/sdcard/", "/sdcard/dir/", ""},
		{"/sdcard/", "/sdcard/../model", ""},
		{"/sdcard/", "/sdcard/dir/./model", ""},
		{"/sdcard/", "/sdcard/*.gcode.3mf", ""},
		{"/sdcard/", "/sdcard/model?", ""},
		{"/sdcard/", "/sdcard/model[1]", ""},
		{"/sdcard/", "/sdcard/{a}/model", ""},
		{"/sdcard/", "/sdcard/a%2fb", ""},
		{"/sdcard/", `/sdcard/a\b`, ""},
		{"/sdcard/", "/sdcard/a\nb", ""},
		{"/sdcard/", "/sdcard/" + strings.Repeat("a", 256), ""},
	} {
		got, ok := x1cJobPath(test.prefix, test.raw)
		if got != test.want || ok != (test.want != "") {
			t.Errorf("x1cJobPath(%q, %q) = %q, %t, want %q", test.prefix, test.raw, got, ok, test.want)
		}
	}
}
