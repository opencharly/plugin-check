package check

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/grpc"

	"github.com/opencharly/spec/exec"
	pb "github.com/opencharly/spec/proto"
	"github.com/opencharly/spec/spec"
)

// retentionCapture is an in-proc ExecutorService client that records the verb:retention request the
// post-run prune sends and answers with an engine-shaped reply echoing the retention it was given.
// Every other RPC is the embedded nil interface: the prune must not reach one.
type retentionCapture struct {
	pb.ExecutorServiceClient
	reqs []spec.RetentionRequest
}

func (c *retentionCapture) InvokeProvider(_ context.Context, in *pb.InvokeProviderRequest, _ ...grpc.CallOption) (*pb.InvokeReply, error) {
	var req spec.RetentionRequest
	if err := json.Unmarshal(in.GetParamsJson(), &req); err != nil {
		return nil, err
	}
	c.reqs = append(c.reqs, req)
	out, err := json.Marshal(spec.RetentionReply{Retention: req.Retention, CheckPaths: []string{"old-run"}})
	if err != nil {
		return nil, err
	}
	return &pb.InvokeReply{ResultJson: out}, nil
}

// TestHostRetention_SendsLocalRetention: the post-run prune keeps what the local document's
// `section.operations.retention` says (DESIGN D-STORE-16: "Every command that prunes reads that one
// section"), so the verb:retention request carries it verbatim; with no local document it carries
// none (the engine then keeps the check-run category disabled). An unreadable section is an error
// and sends NO request.
func TestHostRetention_SendsLocalRetention(t *testing.T) {
	doc := filepath.Join(t.TempDir(), "charly.yml")
	t.Setenv(spec.DeployConfigEnv, doc)
	capture := &retentionCapture{}
	ex := exec.NewInProcExecutor(capture)
	ctx := context.Background()
	dir := t.TempDir()

	if _, err := hostRetention(ex, ctx, spec.RetentionRequest{Check: true, Dir: dir}); err != nil {
		t.Fatalf("no local document: %v", err)
	}
	if len(capture.reqs) != 1 || capture.reqs[0].Retention != nil || !capture.reqs[0].Check || capture.reqs[0].Dir != dir {
		t.Fatalf("no local document: want one {Check, Dir, Retention:nil} request, got %+v", capture.reqs)
	}

	if err := os.WriteFile(doc, []byte("section: {operations: {retention: {check_run: 2}}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reply, err := hostRetention(ex, ctx, spec.RetentionRequest{Check: true, Dir: dir})
	if err != nil {
		t.Fatalf("hostRetention: %v", err)
	}
	if r := capture.reqs[1].Retention; r == nil || r.CheckRun == nil || *r.CheckRun != 2 || r.Image != nil {
		t.Fatalf("retention sent = %+v, want the local document's {check_run: 2}", r)
	}
	if got := appliedCheckRuns(reply); got != 2 {
		t.Fatalf("appliedCheckRuns = %d, want the echoed 2", got)
	}

	if err := os.WriteFile(doc, []byte("section: [not, a, mapping]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := hostRetention(ex, ctx, spec.RetentionRequest{Check: true, Dir: dir}); err == nil {
		t.Fatal("an unreadable section must be an error, never a prune run as if the section set nothing")
	}
	if len(capture.reqs) != 2 {
		t.Fatalf("an unreadable section sent a request: %+v", capture.reqs)
	}
}

// TestAppliedCheckRuns covers the reported count when the reply echoes no retention.
func TestAppliedCheckRuns(t *testing.T) {
	if got := appliedCheckRuns(spec.RetentionReply{}); got != 0 {
		t.Errorf("no echoed retention = %d, want 0", got)
	}
	if got := appliedCheckRuns(spec.RetentionReply{Retention: &spec.Retention{Image: new(3)}}); got != 0 {
		t.Errorf("no check_run count = %d, want 0", got)
	}
}
