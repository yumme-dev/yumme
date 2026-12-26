package testkit

import (
	"testing"

	"gorm.io/gorm"
)

// PG-specific: uses ON CONFLICT DO NOTHING, ::text casts, and md5(); MySQL alternative: INSERT IGNORE, CAST(... AS CHAR), and MD5().
// SeedDeployments gives pre-seeded applications real default slots in each
// configured environment. The caller controls the set of apps and environments.
func SeedDeployments(t testing.TB, db *gorm.DB) {
	t.Helper()
	for _, query := range []string{
		`INSERT INTO application_environments (workspace_id, application_id, environment_id)
         SELECT a.workspace_id, a.id, e.environment_id
         FROM applications a CROSS JOIN environment_clusters e
         WHERE e.is_default
         ORDER BY a.id, e.environment_id
         ON CONFLICT DO NOTHING`,
		`INSERT INTO application_deployments (workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix)
         SELECT a.workspace_id, a.id, e.environment_id, e.cluster_id, 'default', 'Default',
                's' || left(md5(a.id::text || ':' || e.environment_id::text), 5)
         FROM applications a CROSS JOIN environment_clusters e
         WHERE e.is_default
         ORDER BY a.id, e.environment_id
         ON CONFLICT DO NOTHING`,
	} {
		if err := db.Exec(query).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func DeploymentID(t testing.TB, db *gorm.DB, app, env, slug string) string {
	t.Helper()
	q := db.Table("application_deployments d").Select("d.id").Joins("JOIN environments e ON d.environment_id=e.id").Where("d.application_id=? AND d.slug=?", app, slug)
	if env == "" {
		q = q.Where("e.is_default")
	} else {
		q = q.Where("e.slug=? OR CAST(e.id AS TEXT)=?", env, env)
	}
	var id string
	if err := q.Take(&id).Error; err != nil {
		t.Fatal(err)
	}
	return id
}

// PG-specific: uses RETURNING id; MySQL alternative: read LAST_INSERT_ID() after INSERT.
// SeedServingDatabase installs a serving release independent of later drafts.
func SeedServingDatabase(t testing.TB, db *gorm.DB, dep string) {
	t.Helper()
	var release string
	if err := db.Raw(`INSERT INTO application_releases(workspace_id,application_id,environment_id,deployment_id,deployment_name,runtime_config_revision,image_ref,platform,placement_snapshot,domains,source)
 SELECT workspace_id,application_id,environment_id,id,slug,1,'docker.io/library/postgres:18-alpine','linux/amd64','{}','[]','DEPLOY' FROM application_deployments WHERE id=? RETURNING id`, dep).Row().Scan(&release); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO application_runtime_states(workspace_id,application_id,environment_id,deployment_id,deployment_name,cluster_id,worker_id,cluster_uid,policy_revision,runtime_type,desired_state,observed_state,serving_release_id)
 SELECT workspace_id,application_id,environment_id,id,slug,cluster_id,'worker-one','uid-1',1,'TCP','RUN','RUNNING',? FROM application_deployments WHERE id=?`, release, dep).Error; err != nil {
		t.Fatal(err)
	}
}
