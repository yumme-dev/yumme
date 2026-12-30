package workerclient

import (
	"testing"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
)

func TestJournalGenerationIsolationByDeploymentID(t *testing.T) {
	j, err := OpenJournal(journalDirectory(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()

	// Two slots of the same application track independent generation numbers.
	if err := j.generationForSlot("slot-a", "app-1", 5); err != nil {
		t.Fatalf("slot-a gen 5: %v", err)
	}
	if err := j.generationForSlot("slot-b", "app-1", 1); err != nil {
		t.Fatalf("slot-b gen 1 must not collide with slot-a gen 5: %v", err)
	}
	// Regressing within the same slot still fails closed.
	if err := j.generationForSlot("slot-a", "app-1", 4); err == nil {
		t.Fatal("expected regression within slot-a to fail")
	}
	// Empty deploymentID falls back to the legacy key.
	if err := j.generationForSlot("", "legacy-app", 3); err != nil {
		t.Fatalf("legacy fallback gen 3: %v", err)
	}
	if j.state.Generations["legacy-app"] != 3 {
		t.Fatalf("expected legacy key to hold 3, got %v", j.state.Generations)
	}
}

func TestDeploymentFingerprintIgnoresMutableHookAuthFields(t *testing.T) {
	base := &platformv1.WorkerDeploymentCommand{
		WorkspaceId:    "201",
		ApplicationId:  "301",
		OperationId:    "op-1",
		ReleaseId:      "rel-1",
		Generation:     1,
		ClusterNodeUid: "node-1",
		Repository:     "registry.example/app",
		Digest:         "sha256:abc",
		Platform:       "linux/amd64",
		Config:         &platformv1.RuntimeConfig{WorkspaceId: "201", ApplicationId: "301", Revision: 1},
	}
	armed := &platformv1.WorkerDeploymentCommand{
		WorkspaceId:          base.WorkspaceId,
		ApplicationId:        base.ApplicationId,
		OperationId:          base.OperationId,
		ReleaseId:            base.ReleaseId,
		Generation:           base.Generation,
		ClusterNodeUid:       base.ClusterNodeUid,
		Repository:           base.Repository,
		Digest:               base.Digest,
		Platform:             base.Platform,
		Config:               base.Config,
		AuthorizedHookJobUid: "hook-job-uid-1",
		SkipPreDeployHook:    false,
	}
	skipped := &platformv1.WorkerDeploymentCommand{
		WorkspaceId:       base.WorkspaceId,
		ApplicationId:     base.ApplicationId,
		OperationId:       base.OperationId,
		ReleaseId:         base.ReleaseId,
		Generation:        base.Generation,
		ClusterNodeUid:    base.ClusterNodeUid,
		Repository:        base.Repository,
		Digest:            base.Digest,
		Platform:          base.Platform,
		Config:            base.Config,
		SkipPreDeployHook: true,
	}
	fpBase, err := deploymentFingerprint(base)
	if err != nil {
		t.Fatal(err)
	}
	fpArmed, err := deploymentFingerprint(armed)
	if err != nil {
		t.Fatal(err)
	}
	fpSkipped, err := deploymentFingerprint(skipped)
	if err != nil {
		t.Fatal(err)
	}
	if fpBase != fpArmed || fpBase != fpSkipped {
		t.Fatalf("fingerprint changed across mutable hook auth fields: base=%s armed=%s skipped=%s", fpBase, fpArmed, fpSkipped)
	}
}
