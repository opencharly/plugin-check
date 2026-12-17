package check

import (
	"github.com/opencharly/spec/spec"
	"testing"
)

func TestReadHarnessTemplate(t *testing.T) {
	valid := spec.RawBody(`{"description":"fixture","argv":["fake","${PROMPT}"],"permission":"standard","progress":{"interval":"5m","no_improvement":"30m"}}`)
	both := map[string]spec.RawBody{"tools.review": valid, "review": valid}
	for _, tc := range []struct {
		name, ref, want string
		catalog         map[string]spec.RawBody
	}{
		{"exact qualified", "tools.review", "tools.review", both},
		{"sole default", "", "review", map[string]spec.RawBody{"review": valid}},
		{"ambiguous", "", "", both},
		{"missing", "unknown", "", both},
		{"empty catalog", "review", "", nil},
		{"null", "review", "", map[string]spec.RawBody{"review": spec.RawBody("null")}},
		{"legacy", "review", "", map[string]spec.RawBody{"review": spec.RawBody(`{"argv":["fake"],"command":["wrong"]}`)}},
		{"no executable", "review", "", map[string]spec.RawBody{"review": spec.RawBody(`{"argv":[]}`)}},
		{"trailing", "review", "", map[string]spec.RawBody{"review": append(append(spec.RawBody(nil), valid...), []byte(" {}")...)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name, h, err := readHarnessTemplate(tc.catalog, tc.ref)
			if tc.want == "" {
				if err == nil || h != nil {
					t.Fatalf("bad input admitted: %q, %+v", name, h)
				}
				return
			}
			if err != nil || name != tc.want || h == nil || h.Argv[1] != "${PROMPT}" || h.Progress.Interval != "5m" || h.Progress.NoImprovement != "30m" {
				t.Fatalf("name=%q harness=%+v err=%v", name, h, err)
			}
		})
	}
}
