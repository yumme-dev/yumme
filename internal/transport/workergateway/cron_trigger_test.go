package workergateway

import (
	"context"
	"errors"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/infra/workerexec"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	"github.com/yumme-dev/yumme/internal/transport/workerclient"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type cronTestGuard struct{}

func (cronTestGuard) Check(context.Context, kube.RuntimeChange) error { return nil }
func cronTestRuntime(t *testing.T, uid string) (*workerexec.Executor, *fake.Clientset) {
	t.Helper()
	labels := map[string]string{kube.LabelManaged: "worker", kube.LabelWorkspace: "201", kube.LabelApplication: "301", kube.LabelNodeUID: uid, kube.LabelDeployment: "default", kube.LabelGeneration: "1", kube.LabelOperation: "deploy-op", kube.LabelRelease: "7001", kube.LabelWorkloadRole: kube.WorkloadRoleCron}
	cron := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: "one-default", Namespace: "prod-space", UID: "cron-uid", Labels: labels}, Spec: batchv1.CronJobSpec{JobTemplate: batchv1.JobTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "registry.example.com/team/app:v1"}}}}}}}}
	client := fake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: types.UID(uid)}}, cron)
	client.PrependReactor("create", "jobs", func(action ktesting.Action) (bool, kruntime.Object, error) {
		obj := action.(ktesting.CreateAction).GetObject().(metav1.Object)
		obj.SetUID(types.UID("job-uid"))
		return false, nil, nil
	})
	node := kube.NodeTarget{Name: "worker-node", UID: types.UID(uid)}
	adapter, err := kube.New(client, kube.Config{Node: node, BuildNamespace: "build", RuntimeNamespace: "runtime", StorageClass: "local-path", IngressClass: "traefik", Installed: kube.InstalledCapabilities{Runtime: true}})
	if err != nil {
		t.Fatal(err)
	}
	executor, err := workerexec.NewExecutor(workerexec.Options{Adapter: adapter, Client: client, Node: node, BuildNamespace: "build", RuntimeNamespace: "runtime", Generation: cronTestGuard{}})
	if err != nil {
		t.Fatal(err)
	}
	return executor, client
}
func seedCronService(t *testing.T, pair *relayPair) (*authorization.Access, authorization.Principal) {
	t.Helper()
	db := pair.db
	for _, v := range []any{&model.Workspace{ID: "201", Name: "space", Slug: "space"}, &model.Application{ID: "301", WorkspaceID: "201", Name: "one"}} {
		if err := db.Create(v).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	principal := authorization.Principal{UserID: "101", AuthVersion: 1}
	inv := inventory.NewService(db, access, newTestSecretBox(t))
	ctx := context.Background()
	registry, err := inv.CreateRegistry(ctx, principal, inventory.RegistryInput{Name: "registry", URL: "https://registry.example.com", Username: "user", Password: "password"})
	if err != nil {
		t.Fatal(err)
	}
	env, err := inv.CreateEnvironment(ctx, principal, inventory.CreateEnvironmentInput{Slug: "prod", Name: "prod", ClusterIDs: []string{pair.clusterID}, DefaultClusterID: pair.clusterID, BuildClusterID: pair.clusterID, RegistryID: registry.ID, BaseDomain: "apps.example.com", ResourceDefault: inventory.Resources{CPUMillis: 100, MemoryMiB: 128}, ResourceLimits: inventory.Resources{CPUMillis: 1000, MemoryMiB: 1024}, IsDefault: true})
	if err != nil {
		t.Fatal(err)
	}
	testkit.SeedDeployments(t, db)
	slot := testkit.DeploymentID(t, db, "301", "", "default")
	if err := db.Exec(`INSERT INTO application_releases (id,workspace_id,application_id,environment_id,deployment_id,deployment_name,runtime_config_revision,platform,placement_snapshot,domains,image_ref,source) VALUES (7001,'201','301',?,?,'default',1,'IMAGE','{}'::jsonb,'[]'::jsonb,'registry.example.com/team/app:v1','DEPLOY')`, env.ID, slot).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO application_runtime_states (workspace_id,application_id,environment_id,deployment_id,deployment_name,cluster_id,worker_id,cluster_uid,policy_revision,runtime_type,serving_release_id,desired_state,generation) VALUES ('201','301',?,?,'default',?,'worker-1',?,1,'CRONJOB',7001,'RUN',1) ON CONFLICT (deployment_id) DO UPDATE SET cluster_id=EXCLUDED.cluster_id,worker_id=EXCLUDED.worker_id,cluster_uid=EXCLUDED.cluster_uid,policy_revision=1,runtime_type='CRONJOB',serving_release_id=7001,desired_state='RUN',generation=1`, env.ID, slot, pair.clusterID, pair.clusterUID).Error; err != nil {
		t.Fatal(err)
	}
	return access, principal
}
func TestCronTriggerThroughWorkerClientLocalAndRelay(t *testing.T) {
	pair := setupRelayPair(t)
	access, principal := seedCronService(t, pair)
	executor, kubeClient := cronTestRuntime(t, pair.clusterUID)
	store := victoria.NewMemoryStore(1024)
	pair.a.gateway.config.NodeMetrics = store
	journal, err := workerclient.OpenJournal(filepath.Join(t.TempDir(), "journal"), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	tlsConfig := pair.a.client.Transport.(*http.Transport).TLSClientConfig
	client, err := workerclient.NewWorkerClient(workerclient.WorkerConfig{URL: pair.a.url, NodeID: pair.clusterID, WorkerID: "worker-1", TLS: tlsConfig, Journal: journal, Executor: executor, HeartbeatInterval: time.Second, ReconnectDelay: time.Second,
		Heartbeat: func() *platformv1.WorkerHeartbeat {
			return &platformv1.WorkerHeartbeat{ClusterNodeUid: pair.clusterUID, Os: "linux", Arch: "amd64"}
		},
		Qualification: func(nonce string) *platformv1.WorkerQualification {
			return &platformv1.WorkerQualification{Nonce: nonce, ClusterNodeUid: pair.clusterUID, Os: "linux", Arch: "amd64", Runtime: true, Metrics: true}
		},
		NodeMetrics: func(context.Context) *platformv1.WorkerNodeMetricBatch {
			return receiveNodeMetricBatchFixture(pair.clusterUID).NodeMetricBatch
		}, TriggerCronJob: executor.TriggerCronJob})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()
	defer func() { cancel(); <-done }()
	waitUntil(t, func() bool {
		pair.a.gateway.mu.Lock()
		defer pair.a.gateway.mu.Unlock()
		return pair.a.gateway.sessions[pair.clusterID] != nil
	})
	waitUntil(t, func() bool {
		m, err := pair.redisClient.PubSubNumSub(ctx, clusterRPCChannel(pair.clusterID)).Result()
		return err == nil && m[clusterRPCChannel(pair.clusterID)] > 0
	})
	waitUntil(t, func() bool {
		samples, err := store.QueryNodeMetrics(ctx, victoria.NodeMetricQuery{ClusterID: pair.clusterID, MachineName: "node-1"})
		return err == nil && len(samples) > 0 && samples[0].CPUUtilization == 42.5
	})
	for _, g := range []*Gateway{pair.a.gateway, pair.b.gateway} {
		service := deployment.NewService(pair.db, access, nil, nil, nil).WithCronTrigger(g)
		op, err := service.TriggerCronJob(ctx, principal, "201", "301", "", "default", "same-trigger")
		if err != nil || op.Action != "TRIGGER" || op.State != deployment.Succeeded {
			t.Fatalf("trigger operation=%+v error=%v", op, err)
		}
	}

	jobs, err := kubeClient.BatchV1().Jobs("prod-space").List(ctx, metav1.ListOptions{})
	if err != nil || len(jobs.Items) != 1 {
		t.Fatalf("expected one idempotent job: %d, %v", len(jobs.Items), err)
	}
}

func TestReceiveCronTriggerResultBoundsCleanupAndClone(t *testing.T) {
	g := &Gateway{}
	for _, result := range []*platformv1.WorkerCronTriggerResult{nil, {}, {RequestId: strings.Repeat("a", 129)}, {RequestId: "id", ErrorCode: strings.Repeat("a", 65)}, {RequestId: "id", Message: strings.Repeat("a", 1025)}} {
		if err := g.receiveCronTriggerResult(&session{}, result); !errors.Is(err, workerprotocol.ErrProtocol) {
			t.Fatalf("expected protocol error for %v: %v", result, err)
		}
	}
	ch := make(chan *platformv1.WorkerCronTriggerResult, 1)
	s := &session{cronTriggerWaiters: map[string]chan *platformv1.WorkerCronTriggerResult{"id": ch}}
	result := &platformv1.WorkerCronTriggerResult{RequestId: "id", OperationId: "op", Message: "original"}
	if err := g.receiveCronTriggerResult(s, result); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.cronTriggerWaiters["id"]; ok {
		t.Fatal("waiter was not removed")
	}
	result.Message = "mutated"
	got := <-ch
	if got.Message != "original" {
		t.Fatalf("result was not cloned: %q", got.Message)
	}
	if err := g.receiveCronTriggerResult(s, result); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ch:
		t.Fatal("duplicate result delivered")
	default:
	}
}

func TestCronTriggerRejectsMissingIdentity(t *testing.T) {
	valid := deployment.CronTriggerRequest{ClusterID: "cluster", OperationID: "op", WorkspaceID: "201", ApplicationID: "301", EnvironmentSlug: "prod", SpaceSlug: "space", AppName: "one", CronJobName: "one-default", DeploymentName: "default", ReleaseID: "7001", Generation: 1}
	for _, mutate := range []func(*deployment.CronTriggerRequest){func(r *deployment.CronTriggerRequest) { r.DeploymentName = "" }, func(r *deployment.CronTriggerRequest) { r.ReleaseID = "" }, func(r *deployment.CronTriggerRequest) { r.Generation = 0 }} {
		req := valid
		mutate(&req)
		if _, err := (&Gateway{}).TriggerCronJob(context.Background(), req); !errors.Is(err, workerprotocol.ErrProtocol) {
			t.Fatalf("missing identity accepted: %+v %v", req, err)
		}
	}
}
