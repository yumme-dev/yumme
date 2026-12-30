package kube

import (
	"context"
	"fmt"
	"sync"

	"github.com/yumme-dev/yumme/internal/lib/naming"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	kruntime "k8s.io/apimachinery/pkg/runtime"
)

type CleanupTask struct {
	WorkspaceID, ApplicationID, SpaceSlug, AppName string
	EnvironmentSlug                                string
	// DeploymentName scopes cleanup to one deployment slot of the application;
	// empty means the whole application (build namespace plus every slot).
	DeploymentName string
	DeleteVolumes  bool
}

// cleanupDeleteConcurrency bounds how many Kubernetes delete calls a single
// cleanup batch issues in parallel; enough to drain accumulated objects well
// within the cleanup command timeout, small enough to stay polite to etcd.
const cleanupDeleteConcurrency = 4

type cleanupTarget struct {
	object metav1.Object
	remove func(context.Context, string, metav1.DeleteOptions) error
}

// cleanupCronTarget pairs one owned CronJob with its typed object so cleanup
// can suspend it before deletion (stopping the CronJob controller from
// scheduling new trigger jobs mid-cleanup).
type cleanupCronTarget struct {
	cronJob *batchv1.CronJob
	remove  func(context.Context, string, metav1.DeleteOptions) error
}

type cleanupList func(context.Context, metav1.ListOptions) ([]cleanupTarget, error)

func cleanupKind[L kruntime.Object](list func(context.Context, metav1.ListOptions) (L, error), remove func(context.Context, string, metav1.DeleteOptions) error) cleanupList {
	return func(ctx context.Context, options metav1.ListOptions) ([]cleanupTarget, error) {
		page, err := list(ctx, options)
		if err != nil {
			return nil, err
		}
		items, err := apimeta.ExtractList(page)
		if err != nil {
			return nil, err
		}
		targets := make([]cleanupTarget, 0, len(items))
		for _, item := range items {
			if secret, ok := item.(*corev1.Secret); ok && secret.Type == corev1.SecretTypeTLS {
				continue
			}
			meta, err := apimeta.Accessor(item)
			if err != nil {
				return nil, err
			}
			targets = append(targets, cleanupTarget{object: meta, remove: remove})
		}
		return targets, nil
	}
}

func (a *Adapter) cleanupNamespace(ctx context.Context, name, workspace, role string) (bool, error) {
	ns, err := a.client.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, owns(ns, map[string]string{LabelManaged: "worker", LabelWorkspace: workspace, "yumme.dev/role": role}, "")
}

func collectCleanup(ctx context.Context, owner map[string]string, kinds ...cleanupList) ([]cleanupTarget, error) {
	// The server-side selector carries the full ownership set (workspace,
	// application, node UID, and — for single-deployment cleanup — the
	// deployment slot) so objects of other deployments or other applications
	// are never even listed, then every listed object is re-checked client-side.
	options := metav1.ListOptions{LabelSelector: labels.Set(owner).String()}
	var targets []cleanupTarget
	for _, kind := range kinds {
		items, err := kind(ctx, options)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if err := owns(item.object, owner, ""); err != nil {
				return nil, err
			}
			if item.object.GetUID() == "" || item.object.GetResourceVersion() == "" {
				return nil, fmt.Errorf("%w: 清理对象缺少 UID 或 resourceVersion", ErrOwnership)
			}
		}
		targets = append(targets, items...)
	}
	return targets, nil
}

func checkCleanupName[T metav1.Object](ctx context.Context, name string, owner map[string]string, get func(context.Context, string, metav1.GetOptions) (T, error)) error {
	object, err := get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return owns(object, owner, "")
}

// CleanupApplication 先核对目标命名空间中的所有对象，再清理应用专属工作负载。
// DeploymentName 非空时只清理该部署槽位的运行时资源（绝不触碰 build-<space>，
// 构建属于应用而不属于单个部署），同应用其他部署完全不受影响；DeploymentName
// 为空时清理整个应用（build-<space> 加全部部署槽位）。持久卷需要单独授权；
// 删除请求成功后仍需下一轮确认对象已消失。
func (a *Adapter) CleanupApplication(ctx context.Context, t CleanupTask, before func(context.Context) error) (done, hasVolumes bool, err error) {
	if !validIdentity(t.WorkspaceID) || !validIdentity(t.ApplicationID) ||
		!naming.ValidWorkspaceSlug(t.SpaceSlug) || !naming.ValidName(t.AppName) || before == nil {
		return false, false, ErrInvalid
	}
	if t.EnvironmentSlug != "" && !naming.ValidEnvironmentSlug(t.EnvironmentSlug) {
		return false, false, ErrInvalid
	}
	if t.DeploymentName != "" && !naming.ValidDeploymentSlug(t.DeploymentName) {
		return false, false, ErrInvalid
	}
	if err := a.checkNodeIdentity(ctx, a.config.Node); err != nil {
		return false, false, err
	}
	build := BuildNamespaceFor(t.SpaceSlug)
	wholeApplication := t.DeploymentName == ""
	var buildExists bool
	if wholeApplication {
		buildExists, err = a.cleanupNamespace(ctx, build, t.WorkspaceID, "build")
		if err != nil {
			return false, false, err
		}
	}
	var namespaces []string
	if wholeApplication && t.EnvironmentSlug == "" {
		// An application can occupy multiple environment namespaces on the same cluster.
		selector := labels.Set{LabelManaged: "worker", LabelWorkspace: t.WorkspaceID, "yumme.dev/role": "runtime"}
		list, err := a.client.CoreV1().Namespaces().List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
		if err != nil {
			return false, false, err
		}
		for i := range list.Items {
			ns := &list.Items[i]
			env := ns.Labels["yumme.dev/env"]
			if !naming.ValidEnvironmentSlug(env) || ns.Name != RuntimeNamespaceForEnv(env, t.SpaceSlug) || owns(ns, selector, "") != nil {
				return false, false, ErrOwnership
			}
			namespaces = append(namespaces, ns.Name)
		}
	} else {
		name := RuntimeNamespaceForEnv(t.EnvironmentSlug, t.SpaceSlug)
		exists, err := a.cleanupNamespace(ctx, name, t.WorkspaceID, "runtime")
		if err != nil {
			return false, false, err
		}
		if exists {
			namespaces = append(namespaces, name)
		}
	}
	core := a.client.CoreV1()
	var workload, volumes []cleanupTarget
	var crons []cleanupCronTarget
	pendingEndpoints := false
	if buildExists {
		jobs, pods, secrets := a.client.BatchV1().Jobs(build), core.Pods(build), core.Secrets(build)
		workload, err = collectCleanup(ctx, map[string]string{LabelManaged: "worker", LabelWorkspace: t.WorkspaceID, LabelApplication: t.ApplicationID},
			cleanupKind(jobs.List, jobs.Delete), cleanupKind(pods.List, pods.Delete), cleanupKind(secrets.List, secrets.Delete))
		if err != nil {
			return false, false, err
		}
	}
	for _, runtimeNS := range namespaces {
		apps := a.client.AppsV1()
		deployments, replicas, pods := apps.Deployments(runtimeNS), apps.ReplicaSets(runtimeNS), core.Pods(runtimeNS)
		ingresses, services := a.client.NetworkingV1().Ingresses(runtimeNS), core.Services(runtimeNS)
		configs, secrets := core.ConfigMaps(runtimeNS), core.Secrets(runtimeNS)
		cronjobs, jobs := a.client.BatchV1().CronJobs(runtimeNS), a.client.BatchV1().Jobs(runtimeNS)
		var owner map[string]string
		if wholeApplication {
			// Whole-application cleanup sweeps every deployment slot of the app:
			// the ownership set carries no deployment label, so each slot's
			// Deployments/Services/Ingresses/ConfigMaps/Secrets/ReplicaSets/Pods
			// and PVCs all match.
			owner = labelsFor(t.WorkspaceID, t.ApplicationID, a.config.Node.UID)
		} else {
			// Single-deployment cleanup: strict yumme.dev/deployment ownership;
			// objects of any other slot of the same application are never listed
			// and never deleted.
			owner = labelsForDeployment(t.WorkspaceID, t.ApplicationID, a.config.Node.UID, t.DeploymentName)
		}
		if wholeApplication {
			for _, name := range []string{DeployedName(t.AppName), AppName(t.ApplicationID)} {
				if err := checkCleanupName(ctx, name, owner, deployments.Get); err != nil {
					return false, false, err
				}
				if err := checkCleanupName(ctx, name, owner, services.Get); err != nil {
					return false, false, err
				}
				if err := checkCleanupName(ctx, name, owner, ingresses.Get); err != nil {
					return false, false, err
				}
				// EndpointSlice 由 Kubernetes 回收。旧入口未消失时继续保留应用名。
				slices, err := a.client.DiscoveryV1().EndpointSlices(runtimeNS).List(ctx, metav1.ListOptions{LabelSelector: labels.Set{discoveryv1.LabelServiceName: name}.String()})
				if err != nil {
					return false, false, err
				}
				pendingEndpoints = pendingEndpoints || len(slices.Items) != 0
			}
			// Check owned EndpointSlices so non-default deployment slots also block early name release.
			ownedSlices, err := a.client.DiscoveryV1().EndpointSlices(runtimeNS).List(ctx, metav1.ListOptions{LabelSelector: labels.Set(owner).String()})
			if err != nil {
				return false, false, err
			}
			pendingEndpoints = pendingEndpoints || len(ownedSlices.Items) != 0
		} else {
			name := DeployedNameFor(t.AppName, t.DeploymentName)
			if err := checkCleanupName(ctx, name, owner, deployments.Get); err != nil {
				return false, false, err
			}
			if err := checkCleanupName(ctx, name, owner, services.Get); err != nil {
				return false, false, err
			}
			if err := checkCleanupName(ctx, name, owner, ingresses.Get); err != nil {
				return false, false, err
			}
			// The CronJob shares the canonical deployed name; verify ownership
			// before any deletion so a foreign object with the same name fails closed.
			if err := checkCleanupName(ctx, name, owner, cronjobs.Get); err != nil {
				return false, false, err
			}
			// EndpointSlice 由 Kubernetes 回收。旧入口未消失时继续保留本部署。
			slices, err := a.client.DiscoveryV1().EndpointSlices(runtimeNS).List(ctx, metav1.ListOptions{LabelSelector: labels.Set{discoveryv1.LabelServiceName: name}.String()})
			if err != nil {
				return false, false, err
			}
			pendingEndpoints = len(slices.Items) != 0
		}
		// Owned CronJobs are suspended and deleted FIRST (strict owns() re-check
		// per object) so the CronJob controller stops scheduling new trigger jobs
		// before the Jobs and pods below are removed.
		cronList, err := cronjobs.List(ctx, metav1.ListOptions{LabelSelector: labels.Set(owner).String()})
		if err != nil {
			return false, false, err
		}
		for i := range cronList.Items {
			item := &cronList.Items[i]
			if err := owns(item, owner, ""); err != nil {
				return false, false, err
			}
			if item.UID == "" || item.ResourceVersion == "" {
				return false, false, fmt.Errorf("%w: 清理对象缺少 UID 或 resourceVersion", ErrOwnership)
			}
			crons = append(crons, cleanupCronTarget{cronJob: item, remove: cronjobs.Delete})
		}
		runtime, err := collectCleanup(ctx, owner,
			cleanupKind(deployments.List, deployments.Delete), cleanupKind(replicas.List, replicas.Delete),
			cleanupKind(pods.List, pods.Delete), cleanupKind(ingresses.List, ingresses.Delete),
			cleanupKind(services.List, services.Delete), cleanupKind(configs.List, configs.Delete), cleanupKind(secrets.List, secrets.Delete),
			cleanupKind(jobs.List, jobs.Delete))
		if err != nil {
			return false, false, err
		}
		workload = append(workload, runtime...)
		claims := core.PersistentVolumeClaims(runtimeNS)
		pvcs, err := collectCleanup(ctx, owner, cleanupKind(claims.List, claims.Delete))
		if err != nil {
			return false, false, err
		}
		volumes = append(volumes, pvcs...)
	}

	hasVolumes = len(volumes) > 0
	if len(crons) > 0 {
		if err := before(ctx); err != nil {
			return false, hasVolumes, err
		}
		for _, target := range crons {
			if err := a.suspendAndDeleteCronJob(ctx, target); err != nil {
				return false, hasVolumes, err
			}
		}
	}
	if len(workload) > 0 {
		if _, err := removeCleanupTargets(ctx, workload, before); err != nil {
			return false, hasVolumes, err
		}
		return false, hasVolumes, nil
	}
	if pendingEndpoints {
		return false, hasVolumes, nil
	}
	if t.DeleteVolumes && hasVolumes {
		if _, err := removeCleanupTargets(ctx, volumes, before); err != nil {
			return false, true, err
		}
		return false, true, nil
	}
	return true, hasVolumes, nil
}

// suspendAndDeleteCronJob suspends one owned CronJob (stopping the controller
// from scheduling new trigger jobs) and then deletes it, both with UID and
// resourceVersion preconditions. The delete uses the resourceVersion returned
// by the suspend update so a real API server accepts the precondition; any
// update error (including conflict) fails closed so the cleanup loop retries.
func (a *Adapter) suspendAndDeleteCronJob(ctx context.Context, target cleanupCronTarget) error {
	cronJob := target.cronJob
	if cronJob.DeletionTimestamp != nil {
		return nil
	}
	api := a.client.BatchV1().CronJobs(cronJob.Namespace)
	current, err := api.Get(ctx, cronJob.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if current.UID != cronJob.UID {
		return nil
	}
	uid := current.UID
	resourceVersion := current.ResourceVersion
	if current.Spec.Suspend == nil || !*current.Spec.Suspend {
		current.Spec.Suspend = ptr(true)
		updated, err := api.Update(ctx, current, metav1.UpdateOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if updated != nil {
			if updated.ResourceVersion != "" {
				resourceVersion = updated.ResourceVersion
			}
			if updated.UID != "" {
				uid = updated.UID
			}
		}
	}
	err = api.Delete(ctx, cronJob.Name, metav1.DeleteOptions{
		Preconditions:     &metav1.Preconditions{UID: &uid, ResourceVersion: &resourceVersion},
		PropagationPolicy: ptr(metav1.DeletePropagationBackground),
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func removeCleanupTargets(ctx context.Context, targets []cleanupTarget, before func(context.Context) error) (int, error) {
	work := make([]cleanupTarget, 0, len(targets))
	for _, target := range targets {
		if target.object.GetDeletionTimestamp() == nil {
			work = append(work, target)
		}
	}
	if len(work) == 0 {
		return 0, nil
	}
	// Node identity / authorization is validated once for the whole batch
	// instead of once per object; every delete below still carries full
	// UID+ResourceVersion preconditions.
	if err := before(ctx); err != nil {
		return 0, err
	}
	// Bounded concurrent deletion: a buffered-channel semaphore caps in-flight
	// deletes, new dispatches stop on the first fatal (non-NotFound) error,
	// and the derived batch context cancels in-flight calls while wg.Wait
	// drains them cleanly.
	batchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	semaphore := make(chan struct{}, cleanupDeleteConcurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	deleted := 0
	var firstErr error
dispatch:
	for _, target := range work {
		mu.Lock()
		failed := firstErr != nil
		mu.Unlock()
		if failed {
			break
		}
		select {
		case semaphore <- struct{}{}:
		case <-batchCtx.Done():
			break dispatch
		}
		wg.Add(1)
		go func(target cleanupTarget) {
			defer wg.Done()
			defer func() { <-semaphore }()
			uid, rv := target.object.GetUID(), target.object.GetResourceVersion()
			options := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}, PropagationPolicy: ptr(metav1.DeletePropagationForeground)}
			err := target.remove(batchCtx, target.object.GetName(), options)
			mu.Lock()
			defer mu.Unlock()
			if err != nil && !apierrors.IsNotFound(err) {
				if firstErr == nil {
					firstErr = err
					cancel()
				}
				return
			}
			deleted++
		}(target)
	}
	wg.Wait()
	if firstErr == nil && ctx.Err() != nil {
		return deleted, ctx.Err()
	}
	return deleted, firstErr
}
