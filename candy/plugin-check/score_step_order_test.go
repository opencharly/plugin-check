package check

import (
	"slices"
	"testing"

	"github.com/opencharly/spec/spec"
)

func TestScoringKeepsDeclarationOrderAcrossVenues(t *testing.T) {
	plan := []spec.Step{
		{ID: "first", Check: "first check", Verb: "command", Input: "true", Venue: "room-one"},
		{ID: "prepare", Run: "prepare", Command: "true", Guard: &spec.Guard{Unless: "true"}, Venue: "room-one"},
		{ID: "middle", HarnessCheck: "middle check", Venue: "room-two"},
		{ID: "last", Check: "last check", Verb: "command", Input: "true", Venue: "room-one"},
	}
	buckets := groupScoredByPod(scoredSteps(plan))
	if len(buckets) != 3 || len(buckets[0]) != 2 || len(buckets[1]) != 1 || len(buckets[2]) != 1 {
		t.Fatalf("bucket sizes lost adjacent venues: %+v", buckets)
	}
	var order []string
	for _, bucket := range buckets {
		for _, e := range bucket {
			order = append(order, e.id)
		}
	}
	if !slices.Equal(order, []string{"first", "prepare", "middle", "last"}) {
		t.Fatal(order)
	}
	baseline, fps := synthesizeScoreBaseline("score", plan)
	if len(baseline) != 3 || len(fps) != 3 || baseline[0].ID != "first" || baseline[1].ID != "middle" || baseline[2].ID != "last" {
		t.Fatalf("unexpected baseline: %+v, hashes=%v", baseline, fps)
	}
	body := plan[0]
	body.Venue = "other-room"
	body.Origin = "other-source"
	if FingerprintStep(body) != fps["first"] {
		t.Fatal("runtime bookkeeping entered the signed-body fingerprint")
	}
	body.Phase = "deployment"
	if FingerprintStep(body) == fps["first"] {
		t.Fatal("changing the authored phase did not change the fingerprint")
	}
}
