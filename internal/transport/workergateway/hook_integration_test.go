package workergateway

import (
	"context"
	"crypto/x509"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/enrollment"
	configdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/infra/workerexec"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/transport/workerclient"
	"google.golang.org/protobuf/proto"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

type hookMaterializer struct{}

func (hookMaterializer) MaterializeDeployment(context.Context, enrollment.Identity, *x509.Certificate, deployment.Dispatch) (*platformv1.WorkerRegistryCredential, error) {
	return nil, nil
}

type hookStageExecutor struct {
	*workerexec.Executor
	entered   chan *platformv1.WorkerDeploymentCommand
	firstDone chan struct{}
	release   chan struct{}
	once      sync.Once
}

func (e *hookStageExecutor) Deploy(ctx context.Context, cmd *platformv1.WorkerDeploymentCommand, reconcile bool, out workerexec.Emitter) error {
	e.entered <- proto.CloneOf(cmd)
	err := e.Executor.Deploy(ctx, cmd, reconcile, out)
	if cmd.AuthorizedHookJobUid == "" && !cmd.SkipPreDeployHook {
		e.once.Do(func() {
			select {
			case <-e.release:
			case <-ctx.Done():
			}
			close(e.firstDone)
		})
	}
	return err
}
func hookFakeRuntime(t *testing.T, uid string) (*workerexec.Executor, *fake.Clientset) {
	t.Helper()
	node := kube.NodeTarget{Name: "worker-node", UID: types.UID(uid)}
	client := fake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: types.UID(uid)}}, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node.Name, UID: types.UID(uid)}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{OperatingSystem: "linux", Architecture: "amd64"}, Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}})
	client.PrependReactor("create", "*", func(action ktesting.Action) (bool, kruntime.Object, error) {
		obj := action.(ktesting.CreateAction).GetObject().(metav1.Object)
		obj.SetUID(types.UID("uid-" + obj.GetName()))
		return false, nil, nil
	})
	adapter, err := kube.New(client, kube.Config{Node: node, BuildNamespace: "build", RuntimeNamespace: "runtime", StorageClass: "local-path", IngressClass: "traefik", Installed: kube.InstalledCapabilities{Runtime: true}})
	if err != nil {
		t.Fatal(err)
	}
	executor, err := workerexec.NewExecutor(workerexec.Options{Adapter: adapter, Client: client, Node: node, BuildNamespace: "build", RuntimeNamespace: "runtime", Generation: cronTestGuard{}, ObserveInterval: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(executor.StopAllCollectors)
	return executor, client
}
func hookWait(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("hook condition timed out")
}
func hookReady(t *testing.T, client *fake.Clientset) {
	t.Helper()
	ctx := context.Background()
	ns := "prod-space"
	d, err := client.AppsV1().Deployments(ns).Get(ctx, "one-default", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	rs, err := client.AppsV1().ReplicaSets(ns).Create(ctx, &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "rs-one", Namespace: ns, Labels: d.Spec.Template.Labels, OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: d.Name, UID: d.UID, Controller: &yes}}}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-one", Namespace: ns, Labels: d.Spec.Template.Labels, Annotations: d.Spec.Template.Annotations, OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: &yes}}}, Spec: corev1.PodSpec{NodeName: "worker-node", Containers: []corev1.Container{{Name: "app", Image: d.Spec.Template.Spec.Containers[0].Image}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}, ContainerStatuses: []corev1.ContainerStatus{{Name: "app"}}}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	if _, err = client.AppsV1().Deployments(ns).UpdateStatus(ctx, d, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}
func TestHookBarrierThroughGatewayWorkerAndKubernetes(t *testing.T) {
	for _, mode := range []string{"authorization-before-exit", "reconnect-after-armed", "retry-already-unsuspended"} {
		t.Run(mode, func(t *testing.T) {
			pair := setupRelayPair(t)
			access, principal := seedCronService(t, pair)
			ctx := context.Background()
			if err := pair.db.Exec("DELETE FROM application_runtime_states WHERE application_id=301").Error; err != nil {
				t.Fatal(err)
			}
			if err := pair.db.Exec("DELETE FROM application_releases WHERE id=7001").Error; err != nil {
				t.Fatal(err)
			}
			if err := pair.db.Exec("UPDATE clusters SET cluster_uid=?,os='linux',arch='amd64',last_seen=NOW(),runtime_ready=TRUE,ingress_ready=TRUE,build_ready=TRUE,metrics_ready=TRUE WHERE id=?", pair.clusterUID, pair.clusterID).Error; err != nil {
				t.Fatal(err)
			}
			configs := configdomain.NewService(pair.db, access, newTestSecretBox(t))
			input := runtimeconfig.DefaultInput()
			input.Type = runtimeconfig.TypeWorker
			input.Port = 0
			input.Probe = runtimeconfig.Probe{}
			input.Domains = nil
			input.ExtraPorts = nil
			input.Confirmed = true
			input.PreDeployHook = &runtimeconfig.PreDeployHook{Command: []string{"/bin/true"}, TimeoutSeconds: 60}
			saved, err := configs.Save(ctx, principal, "201", "301", input)
			if err != nil {
				t.Fatal(err)
			}
			service := deployment.NewService(pair.db, access, configs, nil, nil).WithFrozenConfig(configs)
			pair.a.gateway.config.Deployments = service
			pair.a.gateway.config.DeploymentMaterial = hookMaterializer{}
			result, err := service.CreateDeployment(ctx, principal, "201", "301", deployment.CreateInput{ImageRef: "registry.example.com/team/app:v1", RuntimeConfigRevision: saved.Revision, ExpectedPolicyRevision: 1, Expected: deployment.Expected{ConfigRevision: saved.Revision}, IdempotencyKey: "hook-e2e"})
			if err != nil {
				t.Fatal(err)
			}
			base, kubeClient := hookFakeRuntime(t, pair.clusterUID)
			exec := &hookStageExecutor{Executor: base, entered: make(chan *platformv1.WorkerDeploymentCommand, 20), firstDone: make(chan struct{}), release: make(chan struct{})}
			journal, err := workerclient.OpenJournal(filepath.Join(t.TempDir(), "journal"), 0)
			if err != nil {
				t.Fatal(err)
			}
			defer journal.Close()
			client, err := workerclient.NewWorkerClient(workerclient.WorkerConfig{URL: pair.a.url, NodeID: pair.clusterID, WorkerID: "worker-1", TLS: pair.a.client.Transport.(*http.Transport).TLSClientConfig, Journal: journal, Executor: exec, HeartbeatInterval: time.Second, ReconnectDelay: 100 * time.Millisecond, RetransmitInterval: 100 * time.Millisecond, Qualification: func(nonce string) *platformv1.WorkerQualification {
				return &platformv1.WorkerQualification{Nonce: nonce, ClusterNodeUid: pair.clusterUID, Os: "linux", Arch: "amd64", Runtime: true, Ingress: true}
			}, Heartbeat: func() *platformv1.WorkerHeartbeat {
				return &platformv1.WorkerHeartbeat{ClusterNodeUid: pair.clusterUID, Os: "linux", Arch: "amd64"}
			}, OnError: func(err error) { t.Logf("worker: %v", err) }})
			if err != nil {
				t.Fatal(err)
			}
			start := func() (context.CancelFunc, <-chan error) {
				run, cancel := context.WithCancel(ctx)
				done := make(chan error, 1)
				go func() { done <- client.Run(run) }()
				return cancel, done
			}
			cancel, done := start()
			defer func() { cancel(); <-done }()
			select {
			case c := <-exec.entered:
				if c.AuthorizedHookJobUid != "" {
					t.Fatal("phase one unexpectedly authorized")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("missing initial command")
			}
			var uid string
			hookWait(t, func() bool {
				var row struct{ HookState, HookJobUID string }
				err := pair.db.Table("deployment_operations").Select("hook_state,hook_job_uid").Where("id=?", result.Operation.ID).Take(&row).Error
				if err == nil && row.HookState == "ARMED" {
					uid = row.HookJobUID
					return uid != ""
				}
				return false
			})
			if mode == "authorization-before-exit" {
				hookWait(t, func() bool {
					var count int
					pair.db.Table("deployment_operations").Select("dispatch_count").Where("id=?", result.Operation.ID).Scan(&count)
					return count >= 2
				})
				time.Sleep(100 * time.Millisecond)
				close(exec.release)
			} else {
				cancel()
				<-done
				select {
				case <-exec.firstDone:
				case <-time.After(5 * time.Second):
					t.Fatal("phase one did not stop")
				}
				if err := pair.db.Exec("UPDATE deployment_operations SET next_dispatch_at=NOW() WHERE id=?", result.Operation.ID).Error; err != nil {
					t.Fatal(err)
				}
				cancel, done = start()
			}
			var auth *platformv1.WorkerDeploymentCommand
			select {
			case auth = <-exec.entered:
			case <-time.After(10 * time.Second):
				t.Fatal("authorized dispatch missing")
			}
			if auth.AuthorizedHookJobUid != uid {
				t.Fatalf("authorized uid %q != %q", auth.AuthorizedHookJobUid, uid)
			}
			ns := "prod-space"
			var jobName string
			hookWait(t, func() bool {
				jobs, e := kubeClient.BatchV1().Jobs(ns).List(ctx, metav1.ListOptions{})
				if e != nil || len(jobs.Items) != 1 {
					return false
				}
				jobName = jobs.Items[0].Name
				return jobs.Items[0].Spec.Suspend != nil && !*jobs.Items[0].Spec.Suspend
			})
			if mode == "retry-already-unsuspended" {
				cancel()
				<-done
				if err := pair.db.Exec("UPDATE deployment_operations SET next_dispatch_at=NOW() WHERE id=?", result.Operation.ID).Error; err != nil {
					t.Fatal(err)
				}
				cancel, done = start()
				select {
				case retry := <-exec.entered:
					if retry.AuthorizedHookJobUid != uid {
						t.Fatalf("retry changed uid: %s", retry.AuthorizedHookJobUid)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("retry missing")
				}
			}
			job, err := kubeClient.BatchV1().Jobs(ns).Get(ctx, jobName, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			job.Status.Succeeded = 1
			if _, err = kubeClient.BatchV1().Jobs(ns).UpdateStatus(ctx, job, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			hookWait(t, func() bool {
				_, err := kubeClient.AppsV1().Deployments(ns).Get(ctx, "one-default", metav1.GetOptions{})
				return err == nil
			})
			hookReady(t, kubeClient)
			hookWait(t, func() bool {
				var state string
				err := pair.db.Table("deployment_operations").Select("state").Where("id=?", result.Operation.ID).Scan(&state).Error
				return err == nil && state == "SUCCEEDED"
			})
			jobs, err := kubeClient.BatchV1().Jobs(ns).List(ctx, metav1.ListOptions{})
			if err != nil || len(jobs.Items) != 1 || string(jobs.Items[0].UID) != uid {
				t.Fatalf("hook jobs: %v %v", jobs, err)
			}
		})
	}
}
