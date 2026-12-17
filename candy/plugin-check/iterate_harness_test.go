package check

import (
	"reflect"
	"testing"

	"github.com/opencharly/spec/spec"
)

func TestIterateResolvedHarness(t *testing.T) {
	project := &spec.ResolvedProject{
		Templates: &spec.ProjectTemplates{Harness: map[string]spec.RawBody{
			"base.cli":  []byte(`{"description":"fixture","argv":["fake","${PROMPT}",""],"version_command":["fake","--version"],"progress":{"interval":"5s","no_improvement":"1m"},"env":{"EXAMPLE":"${RUN_ID}","EMPTY":""}}`),
			"other.cli": []byte(`{"description":"peer","argv":["peer"]}`),
			"old.cli":   []byte(`{"description":"retired","command":["old"]}`),
		}},
	}
	for _, tc := range []struct {
		name, requested, want string
		eligible              []string
	}{
		{name: "default", eligible: []string{"base.cli"}, want: "base.cli"},
		{name: "qualified", eligible: []string{"base.cli", "other.cli"}, requested: "other.cli", want: "other.cli"},
		{name: "explicit", requested: "base.cli", want: "base.cli"},
		{name: "missing", requested: "missing.cli"},
		{name: "no suffix matching", requested: "cli"},
		{name: "no arbitrary default", eligible: []string{"base.cli", "other.cli"}},
		{name: "empty", eligible: nil},
		{name: "invalid blank", eligible: []string{""}},
		{name: "retired shape", requested: "old.cli"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name, h, err := readIterateHarness(project, &spec.Iterate{Agent: tc.eligible}, "score", tc.requested)
			if tc.want == "" {
				if err == nil || h != nil {
					t.Fatalf("unexpected selection %q, %v, %v", name, h, err)
				}
				return
			}
			if err != nil || h == nil || name != tc.want {
				t.Fatalf("selection %q, %v, %v", name, h, err)
			}
			if name == "base.cli" {
				if !reflect.DeepEqual(harnessTextArgs(h.Argv), []string{"fake", "${PROMPT}", ""}) || !reflect.DeepEqual(harnessTextArgs(h.VersionCommand), []string{"fake", "--version"}) {
					t.Fatal("argv or version argv changed")
				}
				if !reflect.DeepEqual(harnessTextEnv(h.Env), map[string]string{"EXAMPLE": "${RUN_ID}", "EMPTY": ""}) || h.Progress.Interval != "5s" || h.Progress.NoImprovement != "1m" {
					t.Fatal("env or progress values changed")
				}
			}
		})
	}
	if _, _, err := readIterateHarness(nil, &spec.Iterate{}, "x", "base.cli"); err == nil {
		t.Fatal("accepted missing project")
	}
}
