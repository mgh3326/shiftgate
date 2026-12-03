package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/mgh3326/shiftgate/internal/deploy"
)

// `status` shows the rollback target's run spec state on its own line and in
// JSON as previous_spec; a service without a rollback target shows neither.
func TestPrintStatusShowsPreviousSpec(t *testing.T) {
	for _, spec := range []string{"current", "stale", "unknown"} {
		all := []deploy.ServiceStatus{{Name: "web", PreviousSpec: spec}}

		var human bytes.Buffer
		printStatus(&human, all, false)
		if !strings.Contains(human.String(), "  previous spec: "+spec) {
			t.Fatalf("human status for %s:\n%s", spec, human.String())
		}

		var js bytes.Buffer
		printStatus(&js, all, true)
		if !strings.Contains(js.String(), `"previous_spec": "`+spec+`"`) {
			t.Fatalf("JSON status for %s:\n%s", spec, js.String())
		}
	}

	var none, noneJSON bytes.Buffer
	printStatus(&none, []deploy.ServiceStatus{{Name: "web"}}, false)
	printStatus(&noneJSON, []deploy.ServiceStatus{{Name: "web"}}, true)
	if strings.Contains(none.String(), "previous spec") || strings.Contains(noneJSON.String(), "previous_spec") {
		t.Fatalf("no rollback target must not print previous spec:\n%s\n%s", none.String(), noneJSON.String())
	}
}
