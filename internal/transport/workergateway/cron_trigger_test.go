package workergateway

import (
	"context"
	"errors"
	"fmt"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	configdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/infra/workerexec"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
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

type cronStopEmitter struct {
	t            *testing.T
	service      *deployment.Service
	identity     deployment.WorkerIdentity
	seq          int64
	ack          deployment.Ack
	observations []*platformv1.WorkerDeploymentObservation
}

func (*cronStopEmitter) BuildEvent(*platformv1.WorkerBuildEvent) error       { return nil }
func (*cronStopEmitter) BuildLog(*platformv1.WorkerBuildLog) error           { return nil }
func (*cronStopEmitter) RuntimeMetric(*platformv1.WorkerRuntimeMetric) error { return nil }
func (e *cronStopEmitter) Observation(v *platformv1.WorkerDeploymentObservation) error {
	e.seq++
	v.Seq = e.seq
	e.observations = append(e.observations, v)
	c := v.CronObservation
	ack, err := e.service.ApplyObservation(context.Background(), e.identity, deployment.Observation{WorkspaceID: v.WorkspaceId, ApplicationID: v.ApplicationId, EnvironmentID: v.EnvironmentId, DeploymentID: v.DeploymentId, DeploymentName: v.DeploymentName, OperationID: v.OperationId, ReleaseID: v.ReleaseId, Generation: v.Generation, Seq: v.Seq, ClusterUID: v.ClusterNodeUid, DeploymentUID: v.DeploymentUid, Digest: v.Digest, CorrectGeneration: v.CorrectGeneration, Kind: v.Kind, ErrorCode: v.ErrorCode, CollectedAt: time.UnixMilli(v.CollectedUnixMilli).UTC(), CronObservation: &deployment.CronObservation{CronJobName: c.CronjobName, Suspended: c.Suspended, ActiveJobs: c.ActiveJobs}})
	e.ack = ack
	return err
}

func TestCronJobStopWorkerObservationConvergesInControlPlane(t *testing.T) {
	for _, preSuspended := range []bool{false, true} {
		t.Run(fmt.Sprintf("preSuspended=%t", preSuspended), func(t *testing.T) {
			ctx := context.Background()
			db := testkit.OpenDatabase(t)
			if err := db.Create(&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Exec("INSERT INTO clusters(id,name,worker_id) VALUES(801, 'cluster', 'worker-1')").Error; err != nil {
				t.Fatal(err)
			}
			pair := &relayPair{db: db, clusterID: "801", clusterUID: "node-uid"}
			access, principal := seedCronService(t, pair)
			for _, q := range []string{"DELETE FROM application_runtime_states WHERE application_id=301", "DELETE FROM application_releases WHERE id=7001", "UPDATE clusters SET cluster_uid='node-uid',os='linux',arch='amd64',last_seen=NOW(),runtime_ready=TRUE,ingress_ready=TRUE,build_ready=TRUE,metrics_ready=TRUE WHERE id=801", "INSERT INTO worker_certificates(id,serial,cluster_id,worker_id,certificate_sha256,not_before,not_after) VALUES (601,'a1',801,'worker-1','" + strings.Repeat("1", 64) + "',NOW()-INTERVAL '1 minute',NOW()+INTERVAL '1 day')"} {
				if err := db.Exec(q).Error; err != nil {
					t.Fatal(err)
				}
			}
			configs := configdomain.NewService(db, access, newTestSecretBox(t))
			input := runtimeconfig.DefaultInput()
			input.Type = runtimeconfig.TypeCronJob
			input.Port = 0
			input.Probe = runtimeconfig.Probe{}
			input.Domains = nil
			input.ExtraPorts = nil
			input.Confirmed = true
			input.Cron = &runtimeconfig.CronSchedule{Schedule: "*/5 * * * *", ConcurrencyPolicy: "Forbid"}
			saved, err := configs.Save(ctx, principal, "201", "301", input)
			if err != nil {
				t.Fatal(err)
			}
			svc := deployment.NewService(db, access, configs, nil, nil).WithFrozenConfig(configs)
			result, err := svc.CreateDeployment(ctx, principal, "201", "301", deployment.CreateInput{ImageRef: "registry.example.com/team/app:v1", RuntimeConfigRevision: saved.Revision, ExpectedPolicyRevision: 1, Expected: deployment.Expected{ConfigRevision: saved.Revision}, IdempotencyKey: "cron-deploy"})
			if err != nil {
				t.Fatal(err)
			}
			identity := deployment.WorkerIdentity{ClusterID: "801", WorkerID: "worker-1", CertificateSerial: "a1", CertificateSHA256: strings.Repeat("1", 64)}
			executor, client := hookFakeRuntime(t, pair.clusterUID)
			dispatch, err := svc.ClaimPending(ctx, identity)
			if err != nil {
				t.Fatal(err)
			}
			em := &cronStopEmitter{t: t, service: svc, identity: identity}
			if err = executor.Deploy(ctx, deploymentCommand(dispatch), false, em); err != nil {
				t.Fatal(err)
			}
			if em.ack.State != deployment.Succeeded {
				t.Fatalf("deploy ack: %+v", em.ack)
			}
			if preSuspended {
				cj, err := client.BatchV1().CronJobs("prod-space").Get(ctx, "one-default", metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				suspended := true
				cj.Spec.Suspend = &suspended
				if _, err = client.BatchV1().CronJobs("prod-space").Update(ctx, cj, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			stopped, err := svc.Stop(ctx, principal, "201", "301", deployment.ChangeInput{Expected: deployment.Expected{Generation: 1, ServingReleaseID: result.Release.ID, ConfigRevision: saved.Revision}, IdempotencyKey: "cron-stop"})
			if err != nil {
				t.Fatal(err)
			}
			dispatch, err = svc.ClaimPending(ctx, identity)
			if err != nil {
				t.Fatal(err)
			}
			cmd := deploymentCommand(dispatch)
			for attempt := 0; attempt < 2; attempt++ {
				em = &cronStopEmitter{t: t, service: svc, identity: identity, seq: int64(attempt)}
				if err = executor.Deploy(ctx, cmd, false, em); err != nil {
					t.Fatal(err)
				}
				if len(em.observations) == 0 || em.ack.State != deployment.Succeeded {
					t.Fatalf("stop %d: %+v", attempt, em.ack)
				}
				for _, o := range em.observations {
					if !o.CorrectGeneration || o.CronObservation == nil || !o.CronObservation.Suspended {
						t.Fatalf("bad observation: %+v", o)
					}
				}
			}
			got, err := svc.Get(ctx, principal, "201", "301", stopped.Operation.ID)
			if err != nil || got.Operation.State != deployment.Succeeded {
				t.Fatalf("operation: %+v %v", got, err)
			}
			status, err := svc.GetStatus(ctx, principal, "201", "301")
			if err != nil || status.ObservedState != deployment.Stopped {
				t.Fatalf("status: %+v %v", status, err)
			}
		})
	}
}
