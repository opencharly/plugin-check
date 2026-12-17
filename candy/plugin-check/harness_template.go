package check

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/opencharly/spec/spec"
)

// readHarnessTemplate reads only the named body from the signed project envelope.
// An empty name may select a sole nonempty entry, but never chooses among peers.
func readHarnessTemplate(catalog map[string]spec.RawBody, name string) (string, *spec.Harness, error) {
	if len(catalog) == 0 {
		return "", nil, fmt.Errorf("check: no harness templates in resolved project")
	}
	if name == "" {
		if len(catalog) != 1 {
			return "", nil, fmt.Errorf("check: choose one harness template (%s)", strings.Join(slices.Sorted(maps.Keys(catalog)), ", "))
		}
		for k := range catalog {
			name = k
		}
	}
	raw, ok := catalog[name]
	if !ok || name == "" {
		return "", nil, fmt.Errorf("check: harness %q not found in resolved project", name)
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	var h *spec.Harness
	if err := d.Decode(&h); err != nil {
		return "", nil, fmt.Errorf("check: invalid harness body for %q: %w", name, err)
	}
	if h == nil || len(h.Argv) == 0 || strings.TrimSpace(string(h.Argv[0])) == "" {
		return "", nil, fmt.Errorf("check: harness %q has no executable argv", name)
	}
	if err := d.Decode(new(json.RawMessage)); err != io.EOF {
		return "", nil, fmt.Errorf("check: extra data in harness body for %q", name)
	}
	return name, h, nil
}
