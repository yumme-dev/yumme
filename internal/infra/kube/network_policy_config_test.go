package kube

import (
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// netpolFixture builds an adapter around an empty fake cluster with the given
// Config overrides applied (Node/namespace/deadline plumbing stays fixed).
func netpolFixture(t *testing.T, overrides func(*Config)) (*Adapter, *fake.Clientset) {
	t.Helper()
	client := fake.NewClientset()
	config := Config{Node: NodeTarget{"worker", "node-uid"}, BuildNamespace: "build", RuntimeNamespace: "runtime", BuildDeadline: time.Minute, Installed: InstalledCapabilities{Build: true, Runtime: true, Ingress: true, Metrics: true}}
	if overrides != nil {
		overrides(&config)
	}
	a, err := New(client, config)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	return a, client
}

func TestParseIngressPodSelector(t *testing.T) {
	selector, err := ParseIngressPodSelector("app.kubernetes.io/name=ingress-nginx, app.kubernetes.io/component=controller")
	if err != nil {
		t.Fatalf("合法多键选择器不应失败: %v", err)
	}
	if len(selector) != 2 || selector["app.kubernetes.io/name"] != "ingress-nginx" || selector["app.kubernetes.io/component"] != "controller" {
		t.Fatalf("多键选择器解析不正确: %+v", selector)
	}
	if selector, err := ParseIngressPodSelector(""); err != nil || selector != nil {
		t.Fatalf("空选择器应返回 nil 且无错误: %+v %v", selector, err)
	}
	selector, err = ParseIngressPodSelector("   ")
	if err != nil || selector != nil {
		t.Fatalf("空白选择器应返回 nil 且无错误: %+v %v", selector, err)
	}
	for _, malformed := range []string{
		"no-equals-sign",
		"=missing-key",
		"missing-value=",
		"k=v,k=v",
		"k=v,,w=x",
		"-bad-key=v",
		"k=-bad-value",
		"k=" + strings.Repeat("x", 64),
	} {
		if _, err := ParseIngressPodSelector(malformed); err == nil {
			t.Fatalf("畸形选择器 %q 必须被拒绝", malformed)
		}
	}
}

func TestNewAppliesIngressNetworkPolicyDefaults(t *testing.T) {
	a, _ := netpolFixture(t, nil)
	if a.config.IngressNamespace != "kube-system" {
		t.Fatalf("IngressNamespace 默认必须是 kube-system: %q", a.config.IngressNamespace)
	}
	if a.config.IngressPodSelector != DefaultIngressPodSelector {
		t.Fatalf("IngressPodSelector 默认必须是 %q: %q", DefaultIngressPodSelector, a.config.IngressPodSelector)
	}
	want := map[string]string{"app.kubernetes.io/name": "traefik"}
	for k, v := range want {
		if a.config.ingressPodSelector[k] != v {
			t.Fatalf("解析后的默认选择器必须保留 traefik 标签: %+v", a.config.ingressPodSelector)
		}
	}
	if a.config.DisableNetworkPolicy {
		t.Fatal("DisableNetworkPolicy 默认必须是 false")
	}
	// 默认配置下 bootstrap 下发的放行源必须与既有硬编码行为逐字一致。
	if err := a.BootstrapRuntimeNamespace(ctx, "policydef", "ws-1"); err != nil {
		t.Fatal(err)
	}
	policy, err := a.client.NetworkingV1().NetworkPolicies(RuntimeNamespaceFor("policydef")).Get(ctx, "yumme-workspace-isolation", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(policy.Spec.Ingress) != 1 || len(policy.Spec.Ingress[0].From) != 2 {
		t.Fatalf("默认隔离规则结构不正确: %+v", policy.Spec)
	}
	peer := policy.Spec.Ingress[0].From[1]
	if peer.NamespaceSelector == nil || peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "kube-system" {
		t.Fatalf("默认放行命名空间必须是 kube-system: %+v", peer)
	}
	if peer.PodSelector == nil || !equalStringMap(peer.PodSelector.MatchLabels, want) {
		t.Fatalf("默认放行 Pod 选择器必须是 traefik: %+v", peer.PodSelector)
	}
}

func TestNewAcceptsCustomIngressConfig(t *testing.T) {
	a, _ := netpolFixture(t, func(c *Config) {
		c.IngressNamespace = "ingress-nginx"
		c.IngressPodSelector = "app.kubernetes.io/name=ingress-nginx,app.kubernetes.io/component=controller"
	})
	if a.config.IngressNamespace != "ingress-nginx" {
		t.Fatalf("自定义命名空间未生效: %q", a.config.IngressNamespace)
	}
	want := map[string]string{"app.kubernetes.io/name": "ingress-nginx", "app.kubernetes.io/component": "controller"}
	if !equalStringMap(a.config.ingressPodSelector, want) {
		t.Fatalf("自定义选择器解析不正确: %+v", a.config.ingressPodSelector)
	}
	if err := a.BootstrapRuntimeNamespace(ctx, "policycustom", "ws-1"); err != nil {
		t.Fatal(err)
	}
	policy, err := a.client.NetworkingV1().NetworkPolicies(RuntimeNamespaceFor("policycustom")).Get(ctx, "yumme-workspace-isolation", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	peer := policy.Spec.Ingress[0].From[1]
	if peer.NamespaceSelector == nil || peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "ingress-nginx" {
		t.Fatalf("放行命名空间必须跟随配置: %+v", peer)
	}
	if peer.PodSelector == nil || !equalStringMap(peer.PodSelector.MatchLabels, want) {
		t.Fatalf("放行 Pod 选择器必须跟随配置: %+v", peer.PodSelector)
	}
}

func TestNewRejectsInvalidIngressConfig(t *testing.T) {
	for name, overrides := range map[string]func(*Config){
		"malformed selector": func(c *Config) { c.IngressPodSelector = "not-a-selector" },
		"empty pair":         func(c *Config) { c.IngressPodSelector = "k=v,," },
		"invalid value":      func(c *Config) { c.IngressPodSelector = "app.kubernetes.io/name=" },
		"invalid namespace":  func(c *Config) { c.IngressNamespace = "Kube-System" },
		"namespace space":    func(c *Config) { c.IngressNamespace = "kube system" },
	} {
		_, err := func() (*Adapter, error) {
			client := fake.NewClientset()
			config := Config{Node: NodeTarget{"worker", "node-uid"}, BuildNamespace: "build", RuntimeNamespace: "runtime", BuildDeadline: time.Minute}
			overrides(&config)
			return New(client, config)
		}()
		if err == nil {
			t.Fatalf("%s 必须被 New 拒绝", name)
		}
	}
}

func TestBootstrapRuntimeNamespaceDisableNetworkPolicySkipsPolicy(t *testing.T) {
	a, client := netpolFixture(t, func(c *Config) { c.DisableNetworkPolicy = true })
	if err := a.BootstrapRuntimeNamespace(ctx, "free", "ws-1"); err != nil {
		t.Fatalf("DisableNetworkPolicy 下 bootstrap 不应失败: %v", err)
	}
	// 命名空间与平台归属标签必须照常创建。
	ns, err := client.CoreV1().Namespaces().Get(ctx, RuntimeNamespaceFor("free"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("命名空间仍必须被引导创建: %v", err)
	}
	if ns.Labels[LabelManaged] != "worker" || ns.Labels[LabelWorkspace] != "ws-1" {
		t.Fatalf("命名空间平台标签缺失: %+v", ns.Labels)
	}
	if _, err := client.NetworkingV1().NetworkPolicies(RuntimeNamespaceFor("free")).Get(ctx, "yumme-workspace-isolation", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("DisableNetworkPolicy 必须跳过 NetworkPolicy 创建: %v", err)
	}
	// 重复 bootstrap 保持幂等且不创建策略。
	if err := a.BootstrapRuntimeNamespaceForEnv(ctx, "dev", "free", "ws-1"); err != nil {
		t.Fatalf("重复 bootstrap 不应失败: %v", err)
	}
	if _, err := client.NetworkingV1().NetworkPolicies("dev-free").Get(ctx, "yumme-workspace-isolation", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("重复 bootstrap 也不得创建 NetworkPolicy: %v", err)
	}
	if _, err := client.CoreV1().Namespaces().Get(ctx, "dev-free", metav1.GetOptions{}); err != nil {
		t.Fatalf("dev-free 命名空间必须存在: %v", err)
	}
}

func equalStringMap(got, want map[string]string) bool {
	if len(got) != len(want) {
		return false
	}
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}
