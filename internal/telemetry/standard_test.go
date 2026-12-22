package telemetry

import (
	"strings"
	"testing"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
)

func TestStandardJobPathNeverOutlivesItsJob(t *testing.T) {
	parser := NewStandard(StandardOptions{JobPath: func(raw string) (string, bool) {
		rest, ok := strings.CutPrefix(raw, "/verified/")
		return "sdcard/" + rest, ok
	}})
	for _, step := range []struct{ frame, want string }{
		{`"msg":0,"gcode_state":"FINISH","subtask_id":"1","gcode_file":"/verified/old"`, `"sdcard/old"`},
		// A new job without its own file must not inherit the finished job's path.
		{`"msg":1,"gcode_state":"PREPARE","subtask_id":"2"`, "null"},
		{`"msg":1,"gcode_file":"/verified/new"`, `"sdcard/new"`},
		{`"msg":1,"gcode_file":"verified/new"`, "null"},
	} {
		patches, _, status, err := parser.Parse([]byte(`{"print":{"command":"push_status",` + step.frame + `}}`))
		if err != nil || !status {
			t.Fatalf("%s: status=%v err=%v", step.frame, status, err)
		}
		if got := patchValues(patches)[connectorapi.JobPathPath]; got != step.want {
			t.Fatalf("%s: job path = %q, want %q", step.frame, got, step.want)
		}
	}
}
