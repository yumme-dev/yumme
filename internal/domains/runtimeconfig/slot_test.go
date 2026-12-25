package runtimeconfig

import (
	"context"
	"errors"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"gorm.io/gorm"
)

func workerSlotInput(replicas int32, queueValue string) runtimeconfig.Input {
	input := runtimeconfig.DefaultInput()
	input.Type = runtimeconfig.TypeWorker
	// WORKER apps reject HTTP-only fields (port/probe/domains/extra ports).
	input.Port = 0
	input.Probe = runtimeconfig.Probe{}
	input.Replicas = replicas
	input.Confirmed = true
	input.Variables = []runtimeconfig.VariableInput{{Name: "QUEUE", Value: queueValue, Sensitive: true}}
	return input
}

func TestSlotIsolationAndPerSlotRevisions(t *testing.T) {
	s, db, p := setup(t)
	ctx := context.Background()

	defaultInput := runtimeconfig.DefaultInput()
	defaultInput.Confirmed = true
	defaultInput.Replicas = 1
	defaultInput.Domains = []string{"gw.example.com"}
	defaultInput.Variables = []runtimeconfig.VariableInput{
		{Name: "PUBLIC", Value: "hello"},
		{Name: "PASSWORD", Value: "private-secret-value", Sensitive: true},
	}
	savedDefault, _, err := s.SaveForSlot(ctx, p, "201", "301", "", "default", defaultInput)
	if err != nil {
		t.Fatal(err)
	}
	if savedDefault.Revision != 1 || savedDefault.DeploymentName != "default" || savedDefault.Confirmed != true {
		t.Fatalf("default slot save = %#v", savedDefault)
	}

	savedWorker, _, err := s.SaveForSlot(ctx, p, "201", "301", "", "worker", workerSlotInput(2, "amqp://first"))
	if err != nil {
		t.Fatal(err)
	}
	// The same (app, env) keeps a fully independent revision sequence per slot.
	if savedWorker.Revision != 1 || savedWorker.DeploymentName != "worker" || savedWorker.Type != runtimeconfig.TypeWorker || savedWorker.Replicas != 2 {
		t.Fatalf("worker slot save = %#v", savedWorker)
	}

	viewDefault, envID, err := s.GetForSlot(ctx, p, "201", "301", "", "default")
	if err != nil || viewDefault.Revision != 1 || len(viewDefault.Domains) != 1 || viewDefault.Variables[0].Value != "hello" {
		t.Fatalf("GetForSlot(default) = %#v, env=%s, %v", viewDefault, envID, err)
	}
	viewWorker, _, err := s.GetForSlot(ctx, p, "201", "301", "", "worker")
	if err != nil || viewWorker.Revision != 1 || viewWorker.Replicas != 2 {
		t.Fatalf("GetForSlot(worker) = %#v, %v", viewWorker, err)
	}

	material := func(slot string, revision int64) runtimeconfig.Materialized {
		t.Helper()
		var result runtimeconfig.Materialized
		if err := db.Transaction(func(tx *gorm.DB) error {
			var err error
			result, err = s.MaterializeForDeploymentSlot(tx, "201", "301", "", slot, revision)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return result
	}
	defaultMat := material("default", 1)
	if defaultMat.Variables["PASSWORD"] != "private-secret-value" || defaultMat.Variables["PUBLIC"] != "hello" {
		t.Fatalf("default slot material = %#v", defaultMat.Variables)
	}
	if _, leaked := defaultMat.Variables["QUEUE"]; leaked {
		t.Fatal("default slot materialized a worker-only variable")
	}
	workerMat := material("worker", 1)
	if workerMat.Variables["QUEUE"] != "amqp://first" {
		t.Fatalf("worker slot material = %#v", workerMat.Variables)
	}
	if _, leaked := workerMat.Variables["PASSWORD"]; leaked {
		t.Fatal("worker slot materialized a default-only variable")
	}

	// Worker slot revision 2, then restore revision 1 inside the worker slot
	// only; the default slot keeps its own single revision.
	input := workerSlotInput(2, "amqp://second")
	input.ExpectedRevision = 1
	if _, _, err := s.SaveForSlot(ctx, p, "201", "301", "", "worker", input); err != nil {
		t.Fatalf("worker slot second save = %v", err)
	}
	changes, err := s.CompareForSlot(ctx, p, "201", "301", "", "worker", 1, 2)
	if err != nil || len(changes) != 1 || changes[0].Field != "variable" || changes[0].Name != "QUEUE" || changes[0].Operation != "UPDATED" {
		t.Fatalf("CompareForSlot(worker) = %#v, %v", changes, err)
	}
	if _, err := s.CompareForSlot(ctx, p, "201", "301", "", "worker", 1, 3); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("compare against missing worker revision = %v", err)
	}
	restored, _, err := s.RestoreRevisionForSlot(ctx, p, "201", "301", "", "worker", 1, 2, "restore-worker-1")
	if err != nil || restored.Revision != 3 || restored.DeploymentName != "worker" {
		t.Fatalf("RestoreRevisionForSlot(worker) = %#v, %v", restored, err)
	}
	workerReveal, _, err := s.RevealLatestVariablesForSlot(ctx, p, "201", "301", "", "worker")
	if err != nil || workerReveal.Revision != 3 {
		t.Fatalf("RevealLatestVariablesForSlot(worker) = %#v, %v", workerReveal, err)
	}
	if workerReveal.Variables[0].Value != "" || workerReveal.Variables[0].Sensitive != true {
		t.Fatalf("revealed view must mask sensitive values: %#v", workerReveal.Variables)
	}
	_, workerSecrets, err := s.RevealLatestVariablesForSlot(ctx, p, "201", "301", "", "worker")
	if err != nil || workerSecrets["QUEUE"] != "amqp://first" {
		t.Fatalf("worker slot restored secret = %#v, %v", workerSecrets, err)
	}
	if _, _, err := s.GetRevisionForSlot(ctx, p, "201", "301", "", "default", 2); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("default slot revision 2 must not exist: %v", err)
	}

	// Summaries scope strictly to the requested slot.
	workerSummaries, err := s.LatestSummariesForSlot(ctx, "201", "", "worker", []string{"301"})
	if err != nil || len(workerSummaries) != 1 || workerSummaries["301"].Revision != 3 {
		t.Fatalf("LatestSummariesForSlot(worker) = %#v, %v", workerSummaries, err)
	}
	defaultSummaries, err := s.LatestSummariesForSlot(ctx, "201", "", "default", []string{"301"})
	if err != nil || len(defaultSummaries) != 1 || defaultSummaries["301"].Revision != 1 {
		t.Fatalf("LatestSummariesForSlot(default) = %#v, %v", defaultSummaries, err)
	}
}

func TestCloneLatestToDeployment(t *testing.T) {
	s, db, p := setup(t)
	ctx := context.Background()

	source := runtimeconfig.DefaultInput()
	source.Confirmed = true
	source.Port = 9090
	source.Command = []string{"./bin/app"}
	source.Args = []string{"serve", "--quiet"}
	source.Replicas = 1 // persistent RWO volumes force a single replica
	source.Domains = []string{"clone.example.com"}
	source.Volumes = []runtimeconfig.Volume{{Name: "data", MountPath: "/data", SizeGiB: 2}}
	source.Resources = runtimeconfig.Resources{CPURequestMilli: 150, CPULimitMilli: 750, MemoryRequestMiB: 192, MemoryLimitMiB: 896}
	source.Variables = []runtimeconfig.VariableInput{
		{Name: "PUBLIC", Value: "visible"},
		{Name: "PASSWORD", Value: "s3cret-source-value", Sensitive: true},
	}
	source.Files = []runtimeconfig.FileInput{{Path: "/app/tls.key", Content: "key-material", Sensitive: true}}
	if _, _, err := s.SaveForSlot(ctx, p, "201", "301", "", "default", source); err != nil {
		t.Fatal(err)
	}

	clone := func(from, to string) (int64, error) {
		var revision int64
		err := db.Transaction(func(tx *gorm.DB) error {
			var err error
			revision, err = s.CloneLatestToDeployment(tx, "201", "301", "", from, to, "101")
			return err
		})
		return revision, err
	}

	revision, err := clone("default", "worker")
	if err != nil || revision != 1 {
		t.Fatalf("CloneLatestToDeployment = (%d, %v)", revision, err)
	}

	// The cloned draft mirrors variables/files/command/resources/replicas,
	// strips custom domains, and starts as unconfirmed revision 1.
	view, _, err := s.GetForSlot(ctx, p, "201", "301", "", "worker")
	if err != nil {
		t.Fatal(err)
	}
	if view.Revision != 1 || view.Confirmed || view.DeploymentName != "worker" {
		t.Fatalf("cloned view header = %#v", view)
	}
	if view.Type != source.Type || view.Port != 9090 || view.Replicas != 1 || !slicesEqualStrings(view.Command, source.Command) || !slicesEqualStrings(view.Args, source.Args) {
		t.Fatalf("cloned view body = %#v", view)
	}
	if len(view.Domains) != 0 || len(view.Volumes) != 1 || view.Resources != source.Resources {
		t.Fatalf("cloned view domains/volumes/resources = %#v", view)
	}
	if view.Variables[0].Value != "visible" || view.Variables[1].Value != "" || !view.Variables[1].Sensitive {
		t.Fatalf("cloned variables = %#v", view.Variables)
	}
	if view.Files[0].Path != "/app/tls.key" || view.Files[0].Content != "" || !view.Files[0].Sensitive {
		t.Fatalf("cloned files = %#v", view.Files)
	}

	// Sensitive values decrypt under the target slot's AAD only after the
	// draft is confirmed, and the source slot stays fully intact.
	if err := db.Model(&record{}).Where("application_id = ? AND deployment_name = ?", "301", "worker").Update("confirmed", true).Error; err != nil {
		t.Fatal(err)
	}
	var workerMat runtimeconfig.Materialized
	if err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		workerMat, err = s.MaterializeForDeploymentSlot(tx, "201", "301", "", "worker", 1)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if workerMat.Variables["PASSWORD"] != "s3cret-source-value" || workerMat.Files["/app/tls.key"] != "key-material" {
		t.Fatalf("cloned slot material = %#v %#v", workerMat.Variables, workerMat.Files)
	}
	_, sourceSecrets, err := s.RevealLatestVariablesForSlot(ctx, p, "201", "301", "", "default")
	if err != nil || sourceSecrets["PASSWORD"] != "s3cret-source-value" {
		t.Fatalf("source slot after clone = %#v, %v", sourceSecrets, err)
	}
	sourceView, _, err := s.GetForSlot(ctx, p, "201", "301", "", "default")
	if err != nil || len(sourceView.Domains) != 1 || sourceView.Domains[0] != "clone.example.com" {
		t.Fatalf("source domains after clone = %#v, %v", sourceView.Domains, err)
	}

	// Cloning into an occupied slot conflicts; cloning a slot onto itself
	// conflicts; an empty source returns (0, nil); invalid slugs are invalid.
	if _, err := clone("default", "worker"); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("clone into occupied slot = %v", err)
	}
	if _, err := clone("worker", "worker"); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("self clone = %v", err)
	}
	revision, err = clone("canary", "spare")
	if err != nil || revision != 0 {
		t.Fatalf("clone from empty source = (%d, %v)", revision, err)
	}
	if _, err := clone("default", "Bad_Slug"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("clone with invalid slug = %v", err)
	}
}

func slicesEqualStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
