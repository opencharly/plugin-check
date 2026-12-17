package check

import (
	"cuelang.org/go/cue"
	"cuelang.org/go/cue/cuecontext"
	"encoding/json"
	"github.com/opencharly/spec/schema"
	"github.com/opencharly/spec/schemaconcat"
	"github.com/opencharly/spec/spec"
	"testing"
)

func TestReleasedStepKeys(t *testing.T) {
	raw, _, err := schemaconcat.ConcatSchema(schema.FS, ".", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := cuecontext.New()
	step := ctx.CompileString(raw).LookupPath(cue.ParsePath("#Step"))
	if step.Err() != nil {
		t.Fatal(step.Err())
	}
	cases := []struct {
		name, wire string
		ok         bool
	}{
		{"ordinary", `{"check":"test","command":"printf ok","phase":"deployment"}`, true},
		{"tag-extra", `{"check":"test","command":"printf ok","tag":["smoke"]}`, false},
		{"depends-on-extra", `{"check":"test","command":"printf ok","depends_on":["prior"]}`, false},
		{"nested-include", `{"include":"candy:example"}`, false},
		{"tag-masquerade", `{"check":"test","tag":["smoke"]}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var s spec.Step
			err := json.Unmarshal([]byte(tc.wire), &s)
			// A bare check decoder may treat its only unknown field as a verb.
			// Whether it does or rejects earlier, the signed schema must refuse it.
			if tc.name != "tag-masquerade" && (err == nil) != tc.ok {
				t.Fatalf("err=%v verb=%s", err, s.Verb)
			}
			schemaErr := step.Unify(ctx.CompileString(tc.wire)).Validate(cue.Concrete(true))
			if (schemaErr == nil) != (tc.name == "ordinary") {
				t.Fatalf("release schema validation = %v", schemaErr)
			}
			t.Logf("verb=%q decoder_error=%v schema_valid=%t", s.Verb, err, schemaErr == nil)
		})
	}
}
