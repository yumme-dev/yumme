package clusterworker_test

// RBAC parity tests for the dual worker manifests:
//
//   deploy/all-in-one/manifests/00-namespace-rbac.yaml (all-in-one install)
//   deploy/cluster-worker/00-rbac.yaml                 (standalone remote cluster)
//
// The two manifests must grant exactly the same rules to
// ClusterRole/yumme-cluster-worker and Role/yumme-worker-identity-secret.
// These tests fail whenever the manifests drift, whenever one of the four
// required v0.4.0 permissions is missing (jobs patch for the Pre-deploy Hook
// two-phase barrier, cronjobs for the CRONJOB runtime type, pods/portforward
// for session-encrypted tunnels, nodes/stats for Kubelet /stats/summary
// monitoring), or whenever a forbidden permission (nodes/proxy, pods/attach,
// namespaces delete, cluster-admin, wildcard verbs) sneaks back in.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const (
	clusterRoleName     = "yumme-cluster-worker"
	identityRoleName    = "yumme-worker-identity-secret"
	workerNamespace     = "yumme-system"
	serviceAccountName  = "yumme-worker"
	clusterRoleBinding  = "yumme-cluster-worker"
	identityRoleBinding = "yumme-worker-identity-secret"
)

// policyRule mirrors rbac.authorization.k8s.io/v1 PolicyRule.
type policyRule struct {
	APIGroups     []string `json:"apiGroups,omitempty"`
	Resources     []string `json:"resources,omitempty"`
	ResourceNames []string `json:"resourceNames,omitempty"`
	Verbs         []string `json:"verbs,omitempty"`
}

// roleRef mirrors the binding roleRef block.
type roleRef struct {
	APIGroup string `json:"apiGroup,omitempty"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
}

// subject mirrors the binding subjects entries.
type subject struct {
	Kind      string `json:"kind,omitempty"`
	Name      string `json:"name,omitempty"`
	Namespace string `json:"namespace,omitempty"`
}

// rbacDocument mirrors the subset of the Kubernetes object envelope used by
// the manifests.
type rbacDocument struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Rules    []policyRule `json:"rules,omitempty"`
	RoleRef  *roleRef     `json:"roleRef,omitempty"`
	Subjects []subject    `json:"subjects,omitempty"`
}

// manifestSource ties a parsed manifest to its path for error messages.
type manifestSource struct {
	name string
	path string
	docs map[string]*rbacDocument
}

func thisDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed; cannot locate manifest directory")
	}
	return filepath.Dir(file)
}

// splitYAMLDocuments splits a multi-document YAML file on "---" separator
// lines. The manifests contain only scalar/flow mappings, so a separator is
// unambiguously a line that is exactly "---" after trimming trailing spaces.
func splitYAMLDocuments(t *testing.T, data string) []string {
	t.Helper()
	var docs []string
	var current []string
	for _, line := range strings.Split(data, "\n") {
		if strings.TrimRight(line, " \t") == "---" {
			docs = append(docs, strings.Join(current, "\n"))
			current = nil
			continue
		}
		current = append(current, line)
	}
	docs = append(docs, strings.Join(current, "\n"))

	var kept []string
	for _, doc := range docs {
		if strings.TrimSpace(doc) != "" {
			kept = append(kept, doc)
		}
	}
	return kept
}

// loadManifest parses every YAML document and indexes them by "<Kind>/<name>".
func loadManifest(t *testing.T, name, path string) manifestSource {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	src := manifestSource{name: name, path: path, docs: map[string]*rbacDocument{}}
	for i, chunk := range splitYAMLDocuments(t, string(data)) {
		var doc rbacDocument
		if err := yaml.Unmarshal([]byte(chunk), &doc); err != nil {
			t.Fatalf("parse %s document #%d: %v", path, i+1, err)
		}
		if doc.Kind == "" || doc.Metadata.Name == "" {
			t.Fatalf("%s document #%d missing kind/name: %.80q", path, i+1, chunk)
		}
		key := doc.Kind + "/" + doc.Metadata.Name
		if _, dup := src.docs[key]; dup {
			t.Fatalf("%s contains duplicate document %s", path, key)
		}
		src.docs[key] = &doc
	}
	return src
}

// loadBothManifests parses the all-in-one manifest and the standalone
// cluster-worker manifest.
func loadBothManifests(t *testing.T) (manifestSource, manifestSource) {
	t.Helper()
	dir := thisDir(t)
	allInOne := loadManifest(t, "all-in-one", filepath.Join(dir, "..", "all-in-one", "manifests", "00-namespace-rbac.yaml"))
	standalone := loadManifest(t, "cluster-worker", filepath.Join(dir, "00-rbac.yaml"))
	return allInOne, standalone
}

func (s manifestSource) document(t *testing.T, key string) *rbacDocument {
	t.Helper()
	doc, ok := s.docs[key]
	if !ok {
		t.Fatalf("%s (%s) is missing required document %s; got %v", s.name, s.path, key, docKeys(s))
	}
	return doc
}

func docKeys(s manifestSource) []string {
	keys := make([]string, 0, len(s.docs))
	for k := range s.docs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// rulesFor returns the rules whose resources list contains the given resource.
func rulesFor(doc *rbacDocument, resource string) []policyRule {
	var out []policyRule
	for _, rule := range doc.Rules {
		if slices.Contains(rule.Resources, resource) {
			out = append(out, rule)
		}
	}
	return out
}

// sortedVerbs returns the rule verbs as a sorted copy for set comparison.
func sortedVerbs(rule policyRule) []string {
	out := slices.Clone(rule.Verbs)
	slices.Sort(out)
	return out
}

// requireRule asserts exactly one rule on (apiGroup, resource) with exactly
// the given verbs (as a set), in every provided manifest.
func requireRule(t *testing.T, sources []manifestSource, docKey, apiGroup, resource string, wantVerbs ...string) {
	t.Helper()
	want := slices.Clone(wantVerbs)
	slices.Sort(want)
	for _, src := range sources {
		doc := src.document(t, docKey)
		matches := rulesFor(doc, resource)
		if len(matches) == 0 {
			t.Fatalf("%s: %s in %s has no rule covering resource %q", src.name, docKey, src.path, resource)
		}
		for _, rule := range matches {
			group := strings.Join(rule.APIGroups, ",")
			if group != apiGroup {
				t.Fatalf("%s: rule on %q targets apiGroups [%s], want [%s]", src.name, resource, group, apiGroup)
			}
			if got := sortedVerbs(rule); !slices.Equal(got, want) {
				t.Fatalf("%s: resource %q verbs %v, want exactly %v (least privilege: no extra verbs)",
					src.name, resource, got, want)
			}
		}
	}
}

// forbidResource asserts no rule in the document grants anything on a
// resource whose name contains the given fragment.
func forbidResource(t *testing.T, sources []manifestSource, docKey, fragment string) {
	t.Helper()
	for _, src := range sources {
		doc := src.document(t, docKey)
		for _, rule := range doc.Rules {
			for _, res := range rule.Resources {
				if strings.Contains(res, fragment) {
					t.Fatalf("%s: %s must not grant %q (found in rule %v)",
						src.name, docKey, res, rule)
				}
			}
		}
	}
}

// TestWorkerRBACParity fails when the standalone cluster-worker RBAC manifest
// drifts from the all-in-one manifest. Every object present in the all-in-one
// RBAC file (Namespace, ServiceAccount, ClusterRole, ClusterRoleBinding,
// identity Role, identity RoleBinding) must exist in the standalone file with
// deeply identical RBAC payloads.
func TestWorkerRBACParity(t *testing.T) {
	allInOne, standalone := loadBothManifests(t)

	requiredKeys := []string{
		"Namespace/" + workerNamespace,
		"ServiceAccount/" + serviceAccountName,
		"ClusterRole/" + clusterRoleName,
		"ClusterRoleBinding/" + clusterRoleBinding,
		"Role/" + identityRoleName,
		"RoleBinding/" + identityRoleBinding,
	}
	for _, key := range requiredKeys {
		one := allInOne.document(t, key)
		other := standalone.document(t, key)

		// Structural equality of the whole document envelope catches kind,
		// name, namespace, subjects and roleRef drift as well.
		oneJSON, err := json.Marshal(one)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", allInOne.name, key, err)
		}
		otherJSON, err := json.Marshal(other)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", standalone.name, key, err)
		}
		if !reflect.DeepEqual(one, other) {
			t.Fatalf("RBAC drift for %s:\n%s (%s):\n%s\n%s (%s):\n%s",
				key, allInOne.name, allInOne.path, oneJSON, standalone.name, standalone.path, otherJSON)
		}
	}

	// Extra documents are allowed in either manifest, but RBAC rule objects
	// beyond the mirrored set must not appear silently.
	for key := range standalone.docs {
		if slices.Contains(requiredKeys, key) {
			continue
		}
		if strings.HasPrefix(key, "ClusterRole/") || strings.HasPrefix(key, "Role/") ||
			strings.HasPrefix(key, "ClusterRoleBinding/") || strings.HasPrefix(key, "RoleBinding/") {
			t.Fatalf("cluster-worker manifest introduces unmirrored RBAC object %q; "+
				"add it to both manifests and update this test", key)
		}
	}
}

// TestRequiredWorkerPermissionsPresent asserts the four v0.4.0 least-privilege
// additions exist with exactly the intended verbs in BOTH manifests:
//   - batch/jobs get,list,create,patch,delete (patch unsuspends the authorized
//     suspended Pre-deploy Hook Job)
//   - batch/cronjobs get,list,create,update,delete (CRONJOB runtime type)
//   - core/pods/portforward create (session-encrypted yumme tunnel)
//   - core/nodes/stats get (Kubelet /stats/summary monitoring curves)
func TestRequiredWorkerPermissionsPresent(t *testing.T) {
	allInOne, standalone := loadBothManifests(t)
	sources := []manifestSource{allInOne, standalone}
	key := "ClusterRole/" + clusterRoleName

	requireRule(t, sources, key, "batch", "jobs", "get", "list", "create", "patch", "delete")
	requireRule(t, sources, key, "batch", "cronjobs", "get", "list", "create", "update", "delete")
	requireRule(t, sources, key, "", "pods/portforward", "create")
	requireRule(t, sources, key, "", "nodes/stats", "get")
	requireRule(t, sources, key, "apps", "daemonsets", "get", "list")
	requireRule(t, sources, key, "apps", "statefulsets", "get", "list")
}

// TestForbiddenPermissionsAbsent asserts the standing least-privilege
// redlines hold in BOTH manifests: no nodes/proxy, no pods/attach, no
// namespaces delete, no cluster-admin binding, and no wildcard verbs or
// wildcard apiGroups (a cluster-admin equivalent).
func TestForbiddenPermissionsAbsent(t *testing.T) {
	allInOne, standalone := loadBothManifests(t)
	sources := []manifestSource{allInOne, standalone}
	roleKey := "ClusterRole/" + clusterRoleName

	forbidResource(t, sources, roleKey, "nodes/proxy")
	forbidResource(t, sources, roleKey, "pods/attach")

	// namespaces may be get/list/create only; delete (or update/patch on
	// namespaces, which enables finalizer-based deletion abuse) is forbidden.
	for _, src := range sources {
		doc := src.document(t, roleKey)
		for _, rule := range rulesFor(doc, "namespaces") {
			for _, verb := range rule.Verbs {
				if verb == "delete" || verb == "update" || verb == "patch" {
					t.Fatalf("%s: namespaces verb %q is forbidden", src.name, verb)
				}
			}
		}
	}

	// No binding may reference cluster-admin, and no rule may use wildcard
	// verbs or wildcard apiGroups (both are cluster-admin equivalents).
	for _, src := range sources {
		for key, doc := range src.docs {
			if doc.RoleRef != nil && doc.RoleRef.Name == "cluster-admin" {
				t.Fatalf("%s: %s binds to cluster-admin", src.name, key)
			}
			for _, rule := range doc.Rules {
				if slices.Contains(rule.Verbs, "*") {
					t.Fatalf("%s: %s grants wildcard verb '*' (cluster-admin equivalent)", src.name, key)
				}
				if slices.Contains(rule.APIGroups, "*") {
					t.Fatalf("%s: %s grants wildcard apiGroup '*' (cluster-admin equivalent)", src.name, key)
				}
			}
		}
	}

	// The identity Role must stay scoped to the single worker identity
	// Secret: create-only on all secrets, get/update restricted to the
	// named resource.
	for _, src := range sources {
		doc := src.document(t, "Role/"+identityRoleName)
		for _, rule := range rulesFor(doc, "secrets") {
			if len(rule.ResourceNames) == 0 && !slices.Equal(sortedVerbs(rule), []string{"create"}) {
				t.Fatalf("%s: secrets rule without resourceNames must be create-only, got %v",
					src.name, sortedVerbs(rule))
			}
		}
	}
}

// TestRoleBindingsBindWorkerServiceAccount asserts both bindings target the
// yumme-worker ServiceAccount in yumme-system, so the manifests cannot be
// repointed at another subject without failing here.
func TestRoleBindingsBindWorkerServiceAccount(t *testing.T) {
	allInOne, standalone := loadBothManifests(t)
	sources := []manifestSource{allInOne, standalone}
	for _, src := range sources {
		for _, key := range []string{
			"ClusterRoleBinding/" + clusterRoleBinding,
			"RoleBinding/" + identityRoleBinding,
		} {
			binding := src.document(t, key)
			if len(binding.Subjects) != 1 {
				t.Fatalf("%s: %s must bind exactly one subject, got %d", src.name, key, len(binding.Subjects))
			}
			subject := binding.Subjects[0]
			if subject.Kind != "ServiceAccount" || subject.Name != serviceAccountName ||
				subject.Namespace != workerNamespace {
				t.Fatalf("%s: %s binds unexpected subject %+v", src.name, key, subject)
			}
		}
	}
}
