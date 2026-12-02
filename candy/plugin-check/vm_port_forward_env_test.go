package check

import (
	"context"
	"reflect"
	"testing"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
	"gopkg.in/yaml.v3"
)

// TestMergeVmForwardedHostPortVars pins the VM venue's forwarding runtime vars: every
// auto allocation becomes a HOST_PORT:<guest> var (the exact grammar the bed's addr:/http:
// checks use), allocations <= 0 are dropped, and a nil forwards map is a no-op.
func TestMergeVmForwardedHostPortVars(t *testing.T) {
	env := map[string]string{"HOST_PORT:22": "39389"}
	mergeVmForwardedHostPortVars(env, map[string]int{"18765": 41307, "8080": 0})
	want := map[string]string{"HOST_PORT:22": "39389", "HOST_PORT:18765": "41307"}
	if !reflect.DeepEqual(env, want) {
		t.Errorf("mergeVmForwardedHostPortVars = %#v, want %#v", env, want)
	}

	nilEnv := map[string]string{}
	mergeVmForwardedHostPortVars(nilEnv, nil)
	if len(nilEnv) != 0 {
		t.Errorf("mergeVmForwardedHostPortVars(nil forwards) mutated the env: %#v", nilEnv)
	}
}

// TestRewriteLoopbackPort pins the mcp_provide URL rewrite: a loopback URL whose port has a
// persisted auto-forward is rewritten to the allocated host port; unmapped ports, fixed
// ports, non-loopback URLs and malformed URLs are untouched.
func TestRewriteLoopbackPort(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		forwards map[string]int
		want     string
		wantOK   bool
	}{
		{
			name:     "auto-forwarded guest port rewrites to the allocated host port",
			raw:      "http://127.0.0.1:18765/mcp",
			forwards: map[string]int{"18765": 41307},
			want:     "http://127.0.0.1:41307/mcp",
			wantOK:   true,
		},
		{
			name:     "localhost host rewrites too",
			raw:      "http://localhost:18765/mcp",
			forwards: map[string]int{"18765": 41307},
			want:     "http://localhost:41307/mcp",
			wantOK:   true,
		},
		{
			name:     "unmapped port left untouched",
			raw:      "http://127.0.0.1:9999/mcp",
			forwards: map[string]int{"18765": 41307},
			want:     "",
			wantOK:   false,
		},
		{
			name:     "non-loopback host left untouched",
			raw:      "http://vm.example:18765/mcp",
			forwards: map[string]int{"18765": 41307},
			want:     "",
			wantOK:   false,
		},
		{
			name:     "portless URL left untouched",
			raw:      "http://127.0.0.1/mcp",
			forwards: map[string]int{"18765": 41307},
			want:     "",
			wantOK:   false,
		},
		{
			name:     "malformed URL left untouched",
			raw:      "::not-a-url",
			forwards: map[string]int{},
			want:     "",
			wantOK:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := rewriteLoopbackPort(tc.raw, tc.forwards)
			if ok != tc.wantOK || got != tc.want {
				t.Errorf("rewriteLoopbackPort(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// TestHostRoutableMcpProvide pins the env-seed rewrite end-to-end off the template body: the
// bed's declared charly server (loopback, auto-forwarded) is rewritten; a nil forwards map
// (no deployed state) degrades to the unrewritten declarations.
func TestHostRoutableMcpProvide(t *testing.T) {
	rp := &spec.ResolvedProject{Templates: &spec.ProjectTemplates{VM: map[string]spec.RawBody{
		"cachyos-vm": spec.RawBody(`{"mcp_provide":[{"name":"charly","url":"http://127.0.0.1:18765/mcp","transport":"http"}]}`),
	}}}
	forwards := map[string]int{"18765": 41307}
	got := hostRoutableMcpProvide(rp, "cachyos-vm", forwards)
	want := []spec.CandyMCPProvide{{
		Name:      "charly",
		URL:       "http://127.0.0.1:41307/mcp", // the host-reachable address of the guest's MCP server
		Transport: "http",
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("hostRoutableMcpProvide = %#v, want %#v", got, want)
	}

	if got := hostRoutableMcpProvide(rp, "cachyos-vm", nil); got[0].URL != "http://127.0.0.1:18765/mcp" {
		t.Errorf("hostRoutableMcpProvide(nil forwards) = %#v, want the unrewritten template URL", got)
	}
}

// The endpoints a VM's publications name come from its AUTHORED node: the nested leaf when the
// check targets a nested member, else the project deploy node; nil when neither provides.
func TestVmAuthoredProvide(t *testing.T) {
	leafProvide := &spec.Provide{}
	treeProvide := &spec.Provide{}
	tree := map[string]spec.DeployNode{"k3s-vm": {From: "k3s-template", Provide: treeProvide}}
	if got := vmAuthoredProvide(tree, &spec.DeployNode{Provide: leafProvide}, "k3s-vm", "k3s-template"); got != leafProvide {
		t.Fatal("a nested leaf's provide must win")
	}
	if got := vmAuthoredProvide(tree, nil, "k3s-vm", "k3s-template"); got != treeProvide {
		t.Fatalf("the project deploy node's provide: got %p, want %p", got, treeProvide)
	}
	if got := vmAuthoredProvide(map[string]spec.DeployNode{}, nil, "nope", "nope"); got != nil {
		t.Fatal("no authored node must be nil")
	}
}

// TestVmForwardedPortAllocations proves the forwarded guest ports a vm check resolves come from the
// deployment's REALIZED publications joined with the endpoints its authored node provides: the
// recorded `k8s-api` publication at host port 41000, for the provided `k8s-api` endpoint on guest
// port 6443, plus the vm's built-in ssh endpoint (guest 22) at 41022, gives {22: 41022, 6443: 41000}. The pre-D-PUB code read the retired
// `vm_state.port_forwards` and would return nothing for this deployment.
func TestVmForwardedPortAllocations(t *testing.T) {
	prev := loadVmDeployConfig
	loadVmDeployConfig = func(context.Context, *sdk.Executor) (*deploykit.DeployConfig, error) {
		return &deploykit.DeployConfig{Deploy: map[string]spec.DeployNode{
			"check-k3s-vm": {Target: "vm", Publication: map[string]spec.PublicationRecord{
				"ssh":     {Address: "127.0.0.1", Port: 41022, Mode: "derived"},
				"k8s-api": {Address: "127.0.0.1", Port: 41000, Mode: "derived"},
			}},
		}}, nil
	}
	t.Cleanup(func() { loadVmDeployConfig = prev })
	provide := &spec.Provide{}
	if err := yaml.Unmarshal([]byte("endpoint: {k8s-api: {port: 6443, protocol: http}}"), provide); err != nil {
		t.Fatal(err)
	}
	got := vmForwardedPortAllocations(nil, context.Background(), "check-k3s-vm", provide)
	if len(got) != 2 || got["6443"] != 41000 || got["22"] != 41022 {
		t.Fatalf("vmForwardedPortAllocations = %v, want {22: 41022, 6443: 41000}", got)
	}
	if none := vmForwardedPortAllocations(nil, context.Background(), "unknown-vm", provide); none != nil {
		t.Fatalf("an unknown deployment must give no forwards, got %v", none)
	}
}
