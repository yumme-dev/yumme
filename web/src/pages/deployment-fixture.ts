// Provision the application's default deployment in page tests that exercise runtime actions.
export function defaultDeploymentFixture(method: string) {
  if (method === "ListApplicationEnvironments") {
    return { environments: [{ environmentId: "env-prod", environmentSlug: "prod", environmentName: "生产", isDefault: true, status: "ACTIVE" }] };
  }
  if (method === "ListApplicationDeployments") {
    return { deployments: [{ id: "deployment-prod", environmentId: "env-prod", slug: "default", name: "默认部署", status: "ACTIVE" }] };
  }
  return undefined;
}
