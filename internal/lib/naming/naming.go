// Package naming 提供统一命名规范（2026-10-26 设计，负责人已确认）：应用名与工作空间
// 的空间名共用同一规范——小写字母、数字和中划线，字母开头，字母或数字结尾，最长 30 位，
// 不能有连续的 --；正则无前瞻语法，Go regexp、浏览器与 Zod 可共用。
// 本包是领域无关的公共库，不依赖任何业务域与基础设施。
package naming

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
)

var NamePattern = regexp.MustCompile(`^[a-z](-?[a-z0-9])*$`)

const NameMaxLen = 30

// ValidName 报告名称是否符合统一命名规范（规范本身已排除连续 -- 与结尾 -）。
func ValidName(name string) bool {
	return len(name) >= 1 && len(name) <= NameMaxLen && NamePattern.MatchString(name)
}

// ReservedWorkspaceNames lists workspace slugs that workspace creation must
// reject because they collide with K8s system namespaces or platform component
// namespaces. "default" is deliberately allowed: a workspace slug derives the
// namespaces build-<slug>/prod-<slug>, so prod-default never conflicts with
// the K8s built-in "default" namespace, and bootstrap uses "default" as the
// default workspace slug.
var ReservedWorkspaceNames = map[string]bool{
	"kube-system":     true,
	"kube-public":     true,
	"kube-node-lease": true,
	"kube":            true,
	"k3s":             true,
	"yumme":           true,
	"build":           true,
	"prod":            true,
	"traefik":         true,
	"yumme-system":    true,
	"yumme-build":     true,
	"yumme-runtime":   true,
}

// ValidWorkspaceSlug 报告空间名是否符合规范且不在保留名单中。
func ValidWorkspaceSlug(slug string) bool {
	return ValidName(slug) && !ReservedWorkspaceNames[slug]
}

// DefaultEnvironmentSlug is the slug of the built-in default deployment
// environment; an empty environment slug always resolves to it.
const DefaultEnvironmentSlug = "prod"

// EnvironmentSlugMaxLen bounds environment slugs. Slugs are used as the first
// segment of the runtime namespace <env>-<space>, so the combined name must
// stay a valid DNS label; the 20-char cap leaves room for the 30-char space
// slug without exceeding the 63-char K8s namespace limit.
const EnvironmentSlugMaxLen = 20

// ReservedEnvironmentSlugs lists environment slugs environment creation must
// reject because they collide with K8s system namespaces, platform component
// namespaces, or the build namespace prefix convention: an environment slug
// derives the namespace <env>-<space>, so a bare reserved word would either
// collide with a K8s built-in (kube, default, system) or with platform-owned
// namespaces (k3s, yumme, build, traefik).
var ReservedEnvironmentSlugs = map[string]bool{
	"kube":    true,
	"k3s":     true,
	"yumme":   true,
	"build":   true,
	"traefik": true,
	"default": true,
	"system":  true,
}

// ValidEnvironmentSlug reports whether slug is a valid environment slug: the
// shared name pattern, at most EnvironmentSlugMaxLen bytes, and not reserved.
func ValidEnvironmentSlug(slug string) bool {
	return len(slug) >= 1 && len(slug) <= EnvironmentSlugMaxLen && NamePattern.MatchString(slug) && !ReservedEnvironmentSlugs[slug]
}

// RuntimeNamespace derives the K8s namespace hosting an application's runtime
// in the given environment: <env>-<space>. An empty environment slug resolves
// to DefaultEnvironmentSlug.
func RuntimeNamespace(envSlug, spaceSlug string) string {
	if envSlug == "" {
		envSlug = DefaultEnvironmentSlug
	}
	return envSlug + "-" + spaceSlug
}

// DefaultDeploymentSlug is the slug of the built-in default deployment of an
// application; an empty deployment slug always resolves to it.
const DefaultDeploymentSlug = "default"

// DeploymentSlugMaxLen bounds deployment slugs. A deployment slug becomes the
// second segment of the K8s workload name <app>-<deployment>, so a 30-char
// app name plus separator plus a 20-char slug stays within the 63-char DNS
// label limit.
const DeploymentSlugMaxLen = 20

// ValidDeploymentSlug reports whether slug is a valid deployment slug: the
// shared name pattern with 1..DeploymentSlugMaxLen bytes. Unlike environment
// slugs, "default" is a regular valid value because it names the built-in
// default deployment.
func ValidDeploymentSlug(slug string) bool {
	return len(slug) >= 1 && len(slug) <= DeploymentSlugMaxLen && NamePattern.MatchString(slug)
}

// NormalizeDeploymentSlug resolves a blank deployment slug to the built-in
// default deployment; otherwise it returns the trimmed input unchanged.
func NormalizeDeploymentSlug(slug string) string {
	trimmed := strings.TrimSpace(slug)
	if trimmed == "" {
		return DefaultDeploymentSlug
	}
	return trimmed
}

// PreDeployHookJobName derives the deterministic DNS-1123 Kubernetes Job name
// for a deployment operation's pre-deploy hook. Both worker execution and
// control-plane read paths share this formula so retries and log queries
// address the exact same object.
func PreDeployHookJobName(workspaceID, applicationID, deploymentSlug, operationID string, generation int64) string {
	identity := workspaceID + "/" + applicationID + "/" + NormalizeDeploymentSlug(deploymentSlug) + "/" + operationID + "/" + strconv.FormatInt(generation, 10)
	sum := sha256.Sum256([]byte(identity))
	return "yh-" + hex.EncodeToString(sum[:])[:32]
}
