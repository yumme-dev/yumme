package kube

// Multi-deployment isolation tests: two deployment slots ("default" HTTP and
// "worker" WORKER) of one application in the same <env>-<space> runtime
// namespace must stay fully isolated — distinct resource names, strict
// yumme.dev/deployment ownership, slot-scoped Observe/Stop/PruneOldReleases,
// and slot-scoped CleanupApplication that never touches the build namespace
// or the other slot.

import (
	"context"
	"testing"

	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

const multiDeploySpace = "team"

func multiDeployRuntimeNS() string { return RuntimeNamespaceForEnv("", multiDeploySpace) }

// multiDeployChange builds a frozen release change for one deployment slot.
// An empty deployment selects the built-in default slot.
func multiDeployChange(a *Adapter, deployment, releaseID, operationID string, generation int64) RuntimeChange {
	return RuntimeChange{
		Release: Release{
			ID:             releaseID,
			WorkspaceID:    "ws-1",
			ApplicationID:  "app-1",
			Image:          image,
			ConfigRevision: 1,
			Placement:      a.config.Node,
			SpaceSlug:      multiDeploySpace,
			AppName:        "demo",
			DeploymentName: deployment,
		},
		OperationID:        operationID,
		ExpectedGeneration: generation,
	}
}

// multiDeployMaterialized returns a materialized config for the slot: HTTP for
// the default slot, WORKER otherwise, always declaring one "data" volume so
// both slots prove their PVC names never collide.
func multiDeployMaterialized(c RuntimeChange, http bool) runtimeconfig.Materialized {
	m := materialized(c, http)
	m.View.Volumes = []runtimeconfig.Volume{{Name: "data", MountPath: "/data", SizeGiB: 1}}
	return m
}

// applySlot applies one slot and simulates Deployment controller convergence:
// one managed ReplicaSet plus one ready current-release pod. HTTP slots
// additionally get a Service-owned EndpointSlice so Observe converges fully.
func applySlot(t *testing.T, r *Runtime, client *fake.Clientset, c RuntimeChange, http bool) {
	t.Helper()
	m := multiDeployMaterialized(c, http)
	route := Route{}
	if http {
		route = Route{Hosts: []string{"app.example.com"}}
	}
	if _, err := r.Apply(ctx, c, m, route); err != nil {
		t.Fatalf("Apply slot %q failed: %v", c.Release.EffectiveDeploymentName(), err)
	}
	ns := multiDeployRuntimeNS()
	name := DeployedNameForRelease(c.Release)
	dep, err := client.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rs, err := client.AppsV1().ReplicaSets(ns).Create(ctx, &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name + "-rs",
			Namespace:       ns,
			Labels:          copyLabels(dep.Spec.Template.Labels),
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: dep.Name, UID: dep.UID, Controller: ptr(true)}},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name + "-pod",
			Namespace:       ns,
			Labels:          copyLabels(dep.Spec.Template.Labels),
			Annotations:     copyLabels(dep.Spec.Template.Annotations),
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: ptr(true)}},
		},
		Spec: corev1.PodSpec{
			NodeName:   r.adapter.config.Node.Name,
			Containers: []corev1.Container{{Name: "app", Image: c.Release.Image}},
		},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", ImageID: image}},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	if _, err := client.AppsV1().Deployments(ns).UpdateStatus(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if http {
		service, err := client.CoreV1().Services(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.DiscoveryV1().EndpointSlices(ns).Create(ctx, &discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{
				Name:            name + "-slice",
				Namespace:       ns,
				Labels:          map[string]string{discoveryv1.LabelServiceName: name},
				OwnerReferences: []metav1.OwnerReference{{Kind: "Service", Name: service.Name, UID: service.UID, Controller: ptr(true)}},
			},
			AddressType: discoveryv1.AddressTypeIPv4,
			Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.1"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr(true)}, TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: ns, Name: name + "-pod", UID: types.UID("uid-" + name + "-pod")}}},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
}

// slotConfigName derives the release-scoped ConfigMap/Secret name of a slot's
// release, matching runtime.objects().
func slotConfigName(c RuntimeChange) string {
	return DeployedNameForRelease(c.Release) + "-" + shortHash(c.Release.ID)[:12]
}

// requireDeploymentLabel asserts one object carries exactly the expected
// yumme.dev/deployment value (strict stamping, no missing-label legacy slack).
func requireDeploymentLabel(t *testing.T, kind, name string, got map[string]string, deployment string) {
	t.Helper()
	if got[LabelDeployment] != deployment {
		t.Fatalf("%s %q must carry %s=%q, got %q", kind, name, LabelDeployment, deployment, got[LabelDeployment])
	}
}

// TestMultiDeploymentSlotsCreateIsolatedResources proves that applying the
// "default" (HTTP) and "worker" (WORKER) slots of one application in the same
// <env>-<space> namespace creates isolated Deployments, Services, ConfigMaps,
// Secrets, PVCs, and Pods — every object strictly stamped with its own
// yumme.dev/deployment value and slot-unique names.
func TestMultiDeploymentSlotsCreateIsolatedResources(t *testing.T) {
	r, client, _, _ := runtimeFixture(t)
	a := r.adapter
	if err := a.BootstrapRuntimeNamespace(ctx, multiDeploySpace, "ws-1"); err != nil {
		t.Fatal(err)
	}
	defaultChange := multiDeployChange(a, "", "release-default-1", "op-default", 1)
	workerChange := multiDeployChange(a, "worker", "release-worker-1", "op-worker", 1)
	applySlot(t, r, client, defaultChange, true)
	applySlot(t, r, client, workerChange, false)

	ns := multiDeployRuntimeNS()
	// Slot-unique Deployment/Service/Ingress names.
	if _, err := client.AppsV1().Deployments(ns).Get(ctx, "demo-default", metav1.GetOptions{}); err != nil {
		t.Fatalf("default deployment missing: %v", err)
	}
	if _, err := client.AppsV1().Deployments(ns).Get(ctx, "demo-worker", metav1.GetOptions{}); err != nil {
		t.Fatalf("worker deployment missing: %v", err)
	}
	defaultService, err := client.CoreV1().Services(ns).Get(ctx, "demo-default", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("default service missing: %v", err)
	}
	if _, err := client.NetworkingV1().Ingresses(ns).Get(ctx, "demo-default", metav1.GetOptions{}); err != nil {
		t.Fatalf("default ingress missing: %v", err)
	}
	if _, err := client.CoreV1().Services(ns).Get(ctx, "demo-worker", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("WORKER slot must not create a Service: %v", err)
	}
	if _, err := client.NetworkingV1().Ingresses(ns).Get(ctx, "demo-worker", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("WORKER slot must not create an Ingress: %v", err)
	}

	// Slot-unique release-scoped ConfigMap/Secret names and strict labels.
	defaultConfig, workerConfig := slotConfigName(defaultChange), slotConfigName(workerChange)
	if defaultConfig == workerConfig {
		t.Fatalf("slots must never share a config name: %q", defaultConfig)
	}
	for _, item := range []struct{ kind, name string }{{"ConfigMap", defaultConfig}, {"Secret", defaultConfig}, {"ConfigMap", workerConfig}, {"Secret", workerConfig}} {
		var got map[string]string
		switch item.kind {
		case "ConfigMap":
			cm, err := client.CoreV1().ConfigMaps(ns).Get(ctx, item.name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("default+worker ConfigMaps must exist: %v", err)
			}
			got = cm.Labels
		case "Secret":
			secret, err := client.CoreV1().Secrets(ns).Get(ctx, item.name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("default+worker Secrets must exist: %v", err)
			}
			got = secret.Labels
		}
		requireDeploymentLabel(t, item.kind, item.name, got, defaultConfigNameSlot(item.name, defaultConfig, workerConfig))
	}

	// Slot-unique PVC names even when both slots declare a "data" volume.
	defaultClaim, err := client.CoreV1().PersistentVolumeClaims(ns).Get(ctx, "demo-default-pvc-data", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("default PVC missing: %v", err)
	}
	workerClaim, err := client.CoreV1().PersistentVolumeClaims(ns).Get(ctx, "demo-worker-pvc-data", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("worker PVC missing: %v", err)
	}
	if defaultClaim.Name == workerClaim.Name {
		t.Fatal("PVC names of distinct slots must never collide")
	}
	requireDeploymentLabel(t, "PVC", defaultClaim.Name, defaultClaim.Labels, "default")
	requireDeploymentLabel(t, "PVC", workerClaim.Name, workerClaim.Labels, "worker")

	// Deployment pod templates and selectors carry the slot label, so
	// ReplicaSets, pods, and Service traffic can never cross slots.
	for name, deployment := range map[string]*string{"demo-default": ptr("default"), "demo-worker": ptr("worker")} {
		dep, err := client.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		requireDeploymentLabel(t, "Deployment", name, dep.Labels, *deployment)
		requireDeploymentLabel(t, "pod template", name, dep.Spec.Template.Labels, *deployment)
		if dep.Spec.Selector.MatchLabels[LabelDeployment] != *deployment {
			t.Fatalf("deployment %q selector must pin %s", name, LabelDeployment)
		}
		if dep.Spec.Selector.MatchLabels[LabelApplication] != "app-1" {
			t.Fatalf("deployment %q selector must pin the application", name)
		}
	}
	_ = defaultService
}

// defaultConfigNameSlot maps a config object name back to its owning slot for
// the strict-label assertion above.
func defaultConfigNameSlot(name, defaultConfig, workerConfig string) string {
	if name == defaultConfig {
		return "default"
	}
	return "worker"
}

// TestMultiDeploymentObserveStopAndPruneStaySlotScoped proves Observe only
// ever reports its own slot's pods/status, Stop on "worker" leaves "default"
// untouched, and PruneOldReleases on "worker" never deletes "default"'s
// ConfigMaps or Secrets.
func TestMultiDeploymentObserveStopAndPruneStaySlotScoped(t *testing.T) {
	r, client, _, _ := runtimeFixture(t)
	a := r.adapter
	if err := a.BootstrapRuntimeNamespace(ctx, multiDeploySpace, "ws-1"); err != nil {
		t.Fatal(err)
	}
	defaultChange := multiDeployChange(a, "", "release-default-1", "op-default", 1)
	workerChange := multiDeployChange(a, "worker", "release-worker-1", "op-worker", 1)
	applySlot(t, r, client, defaultChange, true)
	applySlot(t, r, client, workerChange, false)

	// Observe reports only its own slot's pod and converges for both slots.
	workerEvidence, err := r.Observe(ctx, workerChange, runtimeconfig.TypeWorker)
	if err != nil || !workerEvidence.KubernetesReady {
		t.Fatalf("worker Observe must converge: ev=%+v err=%v", workerEvidence, err)
	}
	if len(workerEvidence.Pods) != 1 || workerEvidence.Pods[0].Name != "demo-worker-pod" {
		t.Fatalf("worker Observe must only see worker pods: %+v", workerEvidence.Pods)
	}
	defaultEvidence, err := r.Observe(ctx, defaultChange, runtimeconfig.TypeHTTP)
	if err != nil || !defaultEvidence.KubernetesReady {
		t.Fatalf("default Observe must converge: ev=%+v err=%v", defaultEvidence, err)
	}
	if len(defaultEvidence.Pods) != 1 || defaultEvidence.Pods[0].Name != "demo-default-pod" {
		t.Fatalf("default Observe must only see default pods: %+v", defaultEvidence.Pods)
	}

	// Stop scales only the worker slot to zero.
	if err := r.Stop(ctx, workerChange); err != nil {
		t.Fatalf("worker Stop failed: %v", err)
	}
	ns := multiDeployRuntimeNS()
	workerDeployment, err := client.AppsV1().Deployments(ns).Get(ctx, "demo-worker", metav1.GetOptions{})
	if err != nil || workerDeployment.Spec.Replicas == nil || *workerDeployment.Spec.Replicas != 0 {
		t.Fatalf("worker deployment must scale to zero: dep=%+v err=%v", workerDeployment, err)
	}
	defaultDeployment, err := client.AppsV1().Deployments(ns).Get(ctx, "demo-default", metav1.GetOptions{})
	if err != nil || defaultDeployment.Spec.Replicas == nil || *defaultDeployment.Spec.Replicas != 1 {
		t.Fatalf("default deployment must keep running: dep=%+v err=%v", defaultDeployment, err)
	}
	// Simulate the Deployment controller terminating the worker slot's pods.
	if err := client.CoreV1().Pods(ns).Delete(ctx, "demo-worker-pod", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	workerDeployment.Status = appsv1.DeploymentStatus{ObservedGeneration: workerDeployment.Generation, Replicas: 0, ReadyReplicas: 0, UpdatedReplicas: 0, AvailableReplicas: 0}
	if _, err := client.AppsV1().Deployments(ns).UpdateStatus(ctx, workerDeployment, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	stoppedEvidence, err := r.Observe(ctx, workerChange, runtimeconfig.TypeWorker)
	if err != nil || !stoppedEvidence.Stopped {
		t.Fatalf("worker Observe must report Stopped: ev=%+v err=%v", stoppedEvidence, err)
	}
	if len(stoppedEvidence.Pods) != 0 {
		t.Fatalf("stopped worker slot must have no pods: %+v", stoppedEvidence.Pods)
	}
	if after, err := r.Observe(ctx, defaultChange, runtimeconfig.TypeHTTP); err != nil || !after.KubernetesReady {
		t.Fatalf("default slot must stay fully ready after worker Stop: ev=%+v err=%v", after, err)
	}
	if _, err := client.CoreV1().Pods(ns).Get(ctx, "demo-default-pod", metav1.GetOptions{}); err != nil {
		t.Fatalf("default pod must survive worker Stop: %v", err)
	}

	// PruneOldReleases on the worker slot: upgrade worker to a second release
	// so a historical worker ConfigMap/Secret exists, then prune with zero
	// retention. The default slot's release-scoped objects must survive.
	workerUpgrade := multiDeployChange(a, "worker", "release-worker-2", "op-worker-2", 2)
	if _, err := r.Apply(ctx, workerUpgrade, multiDeployMaterialized(workerUpgrade, false), Route{}); err != nil {
		t.Fatalf("worker upgrade failed: %v", err)
	}
	obsoleteConfig := slotConfigName(workerChange)
	currentConfig := slotConfigName(workerUpgrade)
	for _, name := range []string{obsoleteConfig, currentConfig, slotConfigName(defaultChange)} {
		if _, err := client.CoreV1().ConfigMaps(ns).Get(ctx, name, metav1.GetOptions{}); err != nil {
			t.Fatalf("ConfigMap %q must exist before prune: %v", name, err)
		}
		if _, err := client.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{}); err != nil {
			t.Fatalf("Secret %q must exist before prune: %v", name, err)
		}
	}
	deleted, err := r.PruneOldReleases(ctx, workerUpgrade, 0)
	if err != nil || deleted != 2 {
		t.Fatalf("prune must delete the obsolete worker config pair: deleted=%d err=%v", deleted, err)
	}
	if _, err := client.CoreV1().ConfigMaps(ns).Get(ctx, obsoleteConfig, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("obsolete worker ConfigMap must be pruned: %v", err)
	}
	if _, err := client.CoreV1().Secrets(ns).Get(ctx, obsoleteConfig, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("obsolete worker Secret must be pruned: %v", err)
	}
	for _, name := range []string{currentConfig, slotConfigName(defaultChange)} {
		if _, err := client.CoreV1().ConfigMaps(ns).Get(ctx, name, metav1.GetOptions{}); err != nil {
			t.Fatalf("ConfigMap %q must survive the worker prune: %v", name, err)
		}
		if _, err := client.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{}); err != nil {
			t.Fatalf("Secret %q must survive the worker prune: %v", name, err)
		}
	}
}

// newMultiDeployCleanupFixture deploys both slots of the demo application plus
// a build job in build-team, ready for CleanupApplication isolation tests.
func newMultiDeployCleanupFixture(t *testing.T) (*Runtime, *fake.Clientset, RuntimeChange, RuntimeChange) {
	t.Helper()
	r, client, _, _ := runtimeFixture(t)
	a := r.adapter
	if err := a.BootstrapBuildNamespace(ctx, multiDeploySpace, "ws-1"); err != nil {
		t.Fatal(err)
	}
	if err := a.BootstrapRuntimeNamespace(ctx, multiDeploySpace, "ws-1"); err != nil {
		t.Fatal(err)
	}
	buildNS := BuildNamespaceFor(multiDeploySpace)
	if _, err := client.BatchV1().Jobs(buildNS).Create(ctx, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "build-job", Namespace: buildNS, Labels: labels.Set{LabelManaged: "worker", LabelWorkspace: "ws-1", LabelApplication: "app-1"}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CoreV1().Secrets(buildNS).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "build-auth", Namespace: buildNS, Labels: labels.Set{LabelManaged: "worker", LabelWorkspace: "ws-1", LabelApplication: "app-1"}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	defaultChange := multiDeployChange(a, "", "release-default-1", "op-default", 1)
	workerChange := multiDeployChange(a, "worker", "release-worker-1", "op-worker", 1)
	applySlot(t, r, client, defaultChange, true)
	applySlot(t, r, client, workerChange, false)
	stampCleanupIdentity(t, client, buildNS, multiDeployRuntimeNS())
	return r, client, defaultChange, workerChange
}

// stampCleanupIdentity gives every stored object an explicit resourceVersion:
// the fake clientset keeps RVs outside object metadata, while CleanupApplication
// requires UID+resourceVersion delete preconditions exactly like the real API
// server.
func stampCleanupIdentity(t *testing.T, client *fake.Clientset, namespaces ...string) {
	t.Helper()
	stampList := func(err error, list runtime.Object, update func(runtime.Object) error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		items, err := apimeta.ExtractList(list)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			meta, err := apimeta.Accessor(item)
			if err != nil {
				t.Fatal(err)
			}
			meta.SetResourceVersion("1")
			if err := update(item); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, ns := range namespaces {
		deps, err := client.AppsV1().Deployments(ns).List(ctx, metav1.ListOptions{})
		stampList(err, deps, func(item runtime.Object) error {
			_, uerr := client.AppsV1().Deployments(ns).Update(ctx, item.(*appsv1.Deployment), metav1.UpdateOptions{})
			return uerr
		})
		replicas, err := client.AppsV1().ReplicaSets(ns).List(ctx, metav1.ListOptions{})
		stampList(err, replicas, func(item runtime.Object) error {
			_, uerr := client.AppsV1().ReplicaSets(ns).Update(ctx, item.(*appsv1.ReplicaSet), metav1.UpdateOptions{})
			return uerr
		})
		pods, err := client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
		stampList(err, pods, func(item runtime.Object) error {
			_, uerr := client.CoreV1().Pods(ns).Update(ctx, item.(*corev1.Pod), metav1.UpdateOptions{})
			return uerr
		})
		services, err := client.CoreV1().Services(ns).List(ctx, metav1.ListOptions{})
		stampList(err, services, func(item runtime.Object) error {
			_, uerr := client.CoreV1().Services(ns).Update(ctx, item.(*corev1.Service), metav1.UpdateOptions{})
			return uerr
		})
		ingresses, err := client.NetworkingV1().Ingresses(ns).List(ctx, metav1.ListOptions{})
		stampList(err, ingresses, func(item runtime.Object) error {
			_, uerr := client.NetworkingV1().Ingresses(ns).Update(ctx, item.(*networkingv1.Ingress), metav1.UpdateOptions{})
			return uerr
		})
		configs, err := client.CoreV1().ConfigMaps(ns).List(ctx, metav1.ListOptions{})
		stampList(err, configs, func(item runtime.Object) error {
			_, uerr := client.CoreV1().ConfigMaps(ns).Update(ctx, item.(*corev1.ConfigMap), metav1.UpdateOptions{})
			return uerr
		})
		secrets, err := client.CoreV1().Secrets(ns).List(ctx, metav1.ListOptions{})
		stampList(err, secrets, func(item runtime.Object) error {
			_, uerr := client.CoreV1().Secrets(ns).Update(ctx, item.(*corev1.Secret), metav1.UpdateOptions{})
			return uerr
		})
		claims, err := client.CoreV1().PersistentVolumeClaims(ns).List(ctx, metav1.ListOptions{})
		stampList(err, claims, func(item runtime.Object) error {
			_, uerr := client.CoreV1().PersistentVolumeClaims(ns).Update(ctx, item.(*corev1.PersistentVolumeClaim), metav1.UpdateOptions{})
			return uerr
		})
		jobs, err := client.BatchV1().Jobs(ns).List(ctx, metav1.ListOptions{})
		stampList(err, jobs, func(item runtime.Object) error {
			_, uerr := client.BatchV1().Jobs(ns).Update(ctx, item.(*batchv1.Job), metav1.UpdateOptions{})
			return uerr
		})
	}
}

// assertCleanupGone asserts one runtime object no longer exists.
func assertCleanupGone(t *testing.T, client *fake.Clientset, namespace, kind, name string) {
	t.Helper()
	var err error
	switch kind {
	case "Deployment":
		_, err = client.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	case "ReplicaSet":
		_, err = client.AppsV1().ReplicaSets(namespace).Get(ctx, name, metav1.GetOptions{})
	case "Pod":
		_, err = client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	case "Service":
		_, err = client.CoreV1().Services(namespace).Get(ctx, name, metav1.GetOptions{})
	case "Ingress":
		_, err = client.NetworkingV1().Ingresses(namespace).Get(ctx, name, metav1.GetOptions{})
	case "ConfigMap":
		_, err = client.CoreV1().ConfigMaps(namespace).Get(ctx, name, metav1.GetOptions{})
	case "Secret":
		_, err = client.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
	case "PersistentVolumeClaim":
		_, err = client.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, name, metav1.GetOptions{})
	default:
		t.Fatalf("unsupported kind %q", kind)
	}
	if !apierrors.IsNotFound(err) {
		t.Fatalf("%s %q must be deleted, got err=%v", kind, name, err)
	}
}

// assertCleanupPresent asserts one runtime object still exists.
func assertCleanupPresent(t *testing.T, client *fake.Clientset, namespace, kind, name string) {
	t.Helper()
	var err error
	switch kind {
	case "Deployment":
		_, err = client.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	case "ReplicaSet":
		_, err = client.AppsV1().ReplicaSets(namespace).Get(ctx, name, metav1.GetOptions{})
	case "Pod":
		_, err = client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	case "Service":
		_, err = client.CoreV1().Services(namespace).Get(ctx, name, metav1.GetOptions{})
	case "Ingress":
		_, err = client.NetworkingV1().Ingresses(namespace).Get(ctx, name, metav1.GetOptions{})
	case "ConfigMap":
		_, err = client.CoreV1().ConfigMaps(namespace).Get(ctx, name, metav1.GetOptions{})
	case "Secret":
		_, err = client.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
	case "PersistentVolumeClaim":
		_, err = client.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, name, metav1.GetOptions{})
	default:
		t.Fatalf("unsupported kind %q", kind)
	}
	if err != nil {
		t.Fatalf("%s %q must remain intact, got err=%v", kind, name, err)
	}
}

// TestMultiDeploymentCleanupSingleSlotLeavesOtherSlotsAndBuildIntact proves
// CleanupApplication with DeploymentName="worker" deletes every worker runtime
// resource (respecting DeleteVolumes), never touches build-<space>, and keeps
// the default slot 100% intact.
func TestMultiDeploymentCleanupSingleSlotLeavesOtherSlotsAndBuildIntact(t *testing.T) {
	r, client, defaultChange, workerChange := newMultiDeployCleanupFixture(t)
	a := r.adapter
	buildNS, ns := BuildNamespaceFor(multiDeploySpace), multiDeployRuntimeNS()

	task := CleanupTask{WorkspaceID: "ws-1", ApplicationID: "app-1", SpaceSlug: multiDeploySpace, AppName: "demo", DeploymentName: "worker"}
	check := func(context.Context) error { return nil }
	done, volumes, err := a.CleanupApplication(ctx, task, check)
	if err != nil || done || !volumes {
		t.Fatalf("first worker cleanup must delete workload and report volumes: done=%v volumes=%v err=%v", done, volumes, err)
	}
	done, volumes, err = a.CleanupApplication(ctx, task, check)
	if err != nil || !done || !volumes {
		t.Fatalf("worker cleanup converges with volumes retained: done=%v volumes=%v err=%v", done, volumes, err)
	}
	// Every non-volume worker runtime object is gone; the PVC is retained
	// until DeleteVolumes is explicitly confirmed.
	for _, item := range []struct{ kind, name string }{
		{"Deployment", "demo-worker"}, {"ReplicaSet", "demo-worker-rs"}, {"Pod", "demo-worker-pod"},
		{"ConfigMap", slotConfigName(workerChange)}, {"Secret", slotConfigName(workerChange)},
	} {
		assertCleanupGone(t, client, ns, item.kind, item.name)
	}
	assertCleanupPresent(t, client, ns, "PersistentVolumeClaim", "demo-worker-pvc-data")
	// The build namespace is application-level state: a single-deployment
	// cleanup must never touch it.
	if _, err := client.BatchV1().Jobs(buildNS).Get(ctx, "build-job", metav1.GetOptions{}); err != nil {
		t.Fatalf("single-deployment cleanup must preserve the build namespace job: %v", err)
	}
	if _, err := client.CoreV1().Secrets(buildNS).Get(ctx, "build-auth", metav1.GetOptions{}); err != nil {
		t.Fatalf("single-deployment cleanup must preserve the build namespace secret: %v", err)
	}
	// The default slot is 100% intact.
	for _, item := range []struct{ kind, name string }{
		{"Deployment", "demo-default"}, {"ReplicaSet", "demo-default-rs"}, {"Pod", "demo-default-pod"},
		{"Service", "demo-default"}, {"Ingress", "demo-default"},
		{"ConfigMap", slotConfigName(defaultChange)}, {"Secret", slotConfigName(defaultChange)}, {"PersistentVolumeClaim", "demo-default-pvc-data"},
	} {
		assertCleanupPresent(t, client, ns, item.kind, item.name)
	}

	// DeleteVolumes removes only the worker slot's PVC.
	task.DeleteVolumes = true
	done, volumes, err = a.CleanupApplication(ctx, task, check)
	if err != nil || done || !volumes {
		t.Fatalf("volume deletion requested: done=%v volumes=%v err=%v", done, volumes, err)
	}
	if _, err := client.CoreV1().PersistentVolumeClaims(ns).Get(ctx, "demo-worker-pvc-data", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("worker PVC must be deleted when DeleteVolumes: %v", err)
	}
	done, volumes, err = a.CleanupApplication(ctx, task, check)
	if err != nil || !done || volumes {
		t.Fatalf("worker cleanup completes: done=%v volumes=%v err=%v", done, volumes, err)
	}
	if _, err := client.CoreV1().PersistentVolumeClaims(ns).Get(ctx, "demo-default-pvc-data", metav1.GetOptions{}); err != nil {
		t.Fatalf("default PVC must survive the worker slot cleanup: %v", err)
	}
	if _, err := r.Observe(ctx, defaultChange, runtimeconfig.TypeHTTP); err != nil {
		t.Fatalf("default slot Observe must still converge after worker cleanup: %v", err)
	}
}

// TestMultiDeploymentWholeApplicationCleanupSweepsAllSlotsAndBuild proves
// CleanupApplication with an empty DeploymentName cleans every deployment slot
// of the application in the runtime namespace plus the whole build namespace,
// while leaving other applications untouched.
func TestMultiDeploymentWholeApplicationCleanupSweepsAllSlotsAndBuild(t *testing.T) {
	r, client, defaultChange, workerChange := newMultiDeployCleanupFixture(t)
	a := r.adapter
	buildNS, ns := BuildNamespaceFor(multiDeploySpace), multiDeployRuntimeNS()
	// Another application's object in the same runtime namespace must survive.
	if _, err := client.CoreV1().Secrets(ns).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "other-app-secret", Labels: labelsFor("ws-1", "app-other", a.config.Node.UID)}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	task := CleanupTask{WorkspaceID: "ws-1", ApplicationID: "app-1", SpaceSlug: multiDeploySpace, AppName: "demo"}
	check := func(context.Context) error { return nil }
	done, volumes, err := a.CleanupApplication(ctx, task, check)
	if err != nil || done || !volumes {
		t.Fatalf("whole-application cleanup must sweep both slots and report volumes: done=%v volumes=%v err=%v", done, volumes, err)
	}
	// Both slots' non-volume runtime objects are gone after the first pass;
	// PVCs are retained until DeleteVolumes is explicitly confirmed.
	for _, item := range []struct{ kind, name string }{
		{"Deployment", "demo-default"}, {"Service", "demo-default"}, {"Ingress", "demo-default"}, {"Pod", "demo-default-pod"},
		{"ConfigMap", slotConfigName(defaultChange)}, {"Secret", slotConfigName(defaultChange)},
		{"Deployment", "demo-worker"}, {"Pod", "demo-worker-pod"},
		{"ConfigMap", slotConfigName(workerChange)}, {"Secret", slotConfigName(workerChange)},
	} {
		assertCleanupGone(t, client, ns, item.kind, item.name)
	}
	assertCleanupPresent(t, client, ns, "PersistentVolumeClaim", "demo-default-pvc-data")
	assertCleanupPresent(t, client, ns, "PersistentVolumeClaim", "demo-worker-pvc-data")
	// Build namespace workload is swept by the whole-application cleanup.
	if _, err := client.BatchV1().Jobs(buildNS).Get(ctx, "build-job", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("whole-application cleanup must remove build jobs: %v", err)
	}
	if _, err := client.CoreV1().Secrets(buildNS).Get(ctx, "build-auth", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("whole-application cleanup must remove build secrets: %v", err)
	}
	// Other applications are never touched.
	if _, err := client.CoreV1().Secrets(ns).Get(ctx, "other-app-secret", metav1.GetOptions{}); err != nil {
		t.Fatalf("other application must survive: %v", err)
	}
	// Kubernetes reclaims the deleted Service's EndpointSlice; the fake
	// clientset does not, so simulate the reclaim before the confirmation pass.
	if err := client.DiscoveryV1().EndpointSlices(ns).Delete(ctx, "demo-default-slice", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	// Volumes are only removed on explicit DeleteVolumes confirmation.
	done, volumes, err = a.CleanupApplication(ctx, task, check)
	if err != nil || !done || !volumes {
		t.Fatalf("whole-application cleanup converges keeping volumes: done=%v volumes=%v err=%v", done, volumes, err)
	}
	task.DeleteVolumes = true
	if _, _, err := a.CleanupApplication(ctx, task, check); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"demo-default-pvc-data", "demo-worker-pvc-data"} {
		if _, err := client.CoreV1().PersistentVolumeClaims(ns).Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("PVC %q must be deleted on confirmed DeleteVolumes: %v", name, err)
		}
	}
	done, volumes, err = a.CleanupApplication(ctx, task, check)
	if err != nil || !done || volumes {
		t.Fatalf("whole-application cleanup completes: done=%v volumes=%v err=%v", done, volumes, err)
	}
}
