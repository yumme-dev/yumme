// Artifact manifest garbage collection: reference-checked deletion of
// registry manifests for builds whose image is no longer reachable by any
// release. Network deletion always runs outside database transactions.
package build

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
)

const (
	// DefaultKeepArtifactsPerApp keeps the newest unreferenced VERIFIED
	// artifacts per application when nothing else forces pruning.
	DefaultKeepArtifactsPerApp = 10
	// DefaultPruneArtifactBatch bounds the candidates per GC cycle so one
	// loop tick never unrolls into an unbounded deletion burst.
	DefaultPruneArtifactBatch = 50
)

// ArtifactDeleter deletes a single digest-pinned manifest from a registered
// container registry outside any database transaction.
type ArtifactDeleter interface {
	Delete(ctx context.Context, registryID, repository, digest string) error
}

// ErrArtifactDeleteUnsupported signals a registry does not allow manifest
// deletion (HTTP 405); PruneArtifacts skips without failing the whole batch.
var ErrArtifactDeleteUnsupported = errors.New("仓库不支持删除镜像清单")

// pruneCandidate is one GC-candidate projection of a builds row.
type pruneCandidate struct {
	ID            string
	ApplicationID string
	RegistryID    string
	Repository    string
	Digest        string `gorm:"column:artifact_digest"`
	State         string `gorm:"column:artifact_state"`
	CreatedAt     time.Time
}

// pruneCandidatesQuery selects GC candidates in one short read query.
//
// Safety invariants:
//   - Only terminal builds with artifact facts (digest/repository set) whose
//     artifact_state is VERIFIED, RESIDUAL, or INVALID are ever candidates;
//     ”, VERIFYING, and already PRUNED rows stay untouched.
//   - A build referenced by ANY application release — via build_id or via the
//     (registry_id, repository, digest) image origin — is never a candidate,
//     so deployed and rollbackable images are always protected.
//   - A candidate must additionally be one of: its application is DELETED,
//     its artifact_state is RESIDUAL/INVALID (unusable anyway), or it ranks
//     beyond keepPerApp among unreferenced VERIFIED builds of the same
//     application (newest first).
//
// The ranked subquery computes the keep window per application over
// unreferenced VERIFIED builds only, so protected rows never consume the
// budget of unreferenced ones.
// PG-specific: window function ROW_NUMBER is supported by both PostgreSQL
// and MySQL 8+ per the dialect policy in store.go.
const pruneCandidatesQuery = `
SELECT b.id, b.application_id, b.registry_id, b.repository, b.artifact_digest, b.artifact_state, b.created_at
FROM builds b
LEFT JOIN (
	SELECT r.id, ROW_NUMBER() OVER (PARTITION BY r.application_id ORDER BY r.created_at DESC, r.id DESC) AS keep_rank
	FROM builds r
	WHERE r.artifact_state = 'VERIFIED'
	  AND r.artifact_digest <> '' AND r.repository <> ''
	  AND r.state IN ('SUCCEEDED','FAILED','CANCELED','TIMED_OUT','LOST')
	  AND NOT EXISTS (
		SELECT 1 FROM application_releases rel
		WHERE rel.build_id = r.id
		   OR (rel.registry_id = r.registry_id AND rel.repository = r.repository AND rel.digest = r.artifact_digest)
	  )
) ranked ON ranked.id = b.id
WHERE b.artifact_digest <> '' AND b.repository <> ''
  AND b.artifact_state IN ('VERIFIED','RESIDUAL','INVALID')
  AND b.state IN ('SUCCEEDED','FAILED','CANCELED','TIMED_OUT','LOST')
  AND NOT EXISTS (
	SELECT 1 FROM application_releases rel
	WHERE rel.build_id = b.id
	   OR (rel.registry_id = b.registry_id AND rel.repository = b.repository AND rel.digest = b.artifact_digest)
  )
  AND (
	b.artifact_state IN ('RESIDUAL','INVALID')
	OR EXISTS (SELECT 1 FROM applications a WHERE a.id = b.application_id AND a.status = 'DELETED')
	OR (b.artifact_state = 'VERIFIED' AND ranked.keep_rank > ?)
  )
ORDER BY b.created_at ASC, b.id ASC
LIMIT ?`

// releaseReferenceExists reports whether any application release pins the
// candidate, either through its build_id or through the image origin tuple.
// The caller must hold an open transaction.
func releaseReferenceExists(tx *gorm.DB, buildID, registryID, repository, digest string) (bool, error) {
	var referenced bool
	err := tx.Raw(
		`SELECT EXISTS (
			SELECT 1 FROM application_releases r
			WHERE r.build_id = ?
			   OR (r.registry_id = ? AND r.repository = ? AND r.digest = ?)
		)`, buildID, registryID, repository, digest).Scan(&referenced).Error
	return referenced, err
}

// sharedWithOtherNonPrunedBuild reports whether another non-pruned build
// still shares the same image origin tuple; as long as one owner remains,
// the registry manifest must not be deleted.
// The caller must hold an open transaction.
func sharedWithOtherNonPrunedBuild(tx *gorm.DB, cand pruneCandidate) (bool, error) {
	var shared bool
	err := tx.Raw(
		`SELECT EXISTS (
			SELECT 1 FROM builds other
			WHERE other.id <> ?
			  AND other.artifact_state <> 'PRUNED'
			  AND other.registry_id = ? AND other.repository = ? AND other.artifact_digest = ?
		)`, cand.ID, cand.RegistryID, cand.Repository, cand.Digest).Scan(&shared).Error
	return shared, err
}

// PruneArtifacts garbage collects unreferenced registry manifests for
// terminal builds. Candidates are selected in one short read query, then each
// candidate is re-checked and either deleted remotely (outside any DB
// transaction) or only marked PRUNED when another build still owns the same
// manifest. Single-candidate failures never abort the batch; they are joined
// into the returned error so the next cycle retries.
func (s *Service) PruneArtifacts(ctx context.Context, deleter ArtifactDeleter, keepPerApp, batchLimit int) (int, error) {
	if deleter == nil {
		return 0, nil
	}
	if keepPerApp <= 0 {
		keepPerApp = DefaultKeepArtifactsPerApp
	}
	if batchLimit <= 0 {
		batchLimit = DefaultPruneArtifactBatch
	}
	var candidates []pruneCandidate
	if err := s.db.WithContext(ctx).Raw(pruneCandidatesQuery, keepPerApp, batchLimit).Scan(&candidates).Error; err != nil {
		return 0, err
	}
	pruned := 0
	var failures []error
	for _, cand := range candidates {
		// Short read transaction only: re-check release references (guarding
		// against a concurrent Deploy/Rollback) and shared-manifest ownership.
		var referenced, shared bool
		if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var err error
			referenced, err = releaseReferenceExists(tx, cand.ID, cand.RegistryID, cand.Repository, cand.Digest)
			if err != nil {
				return err
			}
			if referenced {
				return nil
			}
			shared, err = sharedWithOtherNonPrunedBuild(tx, cand)
			return err
		}); err != nil {
			failures = append(failures, err)
			continue
		}
		if referenced {
			continue
		}
		if !shared {
			// Network deletion deliberately outside any database transaction.
			err := deleter.Delete(ctx, cand.RegistryID, cand.Repository, cand.Digest)
			if errors.Is(err, ErrArtifactDeleteUnsupported) {
				// Registry refuses deletion permanently: skip this candidate
				// without failing the batch for other registries.
				continue
			}
			if err != nil {
				// Transient failure (network etc.): keep the row unchanged and
				// retry on the next cycle.
				failures = append(failures, err)
				continue
			}
		}
		// Short write transaction: the conditional UPDATE atomically re-checks
		// release references and the artifact state, so a concurrent deploy
		// that landed between the read check and here can never prune a
		// reachable manifest row.
		result := s.db.WithContext(ctx).Exec(
			`UPDATE builds SET artifact_state = ?, updated_at = now()
			 WHERE id = ? AND artifact_state IN ('VERIFIED','RESIDUAL','INVALID')
			   AND NOT EXISTS (
				SELECT 1 FROM application_releases r
				WHERE r.build_id = builds.id
				   OR (r.registry_id = builds.registry_id AND r.repository = builds.repository AND r.digest = builds.artifact_digest)
			   )`, ArtifactPruned, cand.ID)
		if result.Error != nil {
			failures = append(failures, result.Error)
			continue
		}
		if result.RowsAffected > 0 {
			pruned++
		}
	}
	return pruned, errors.Join(failures...)
}
