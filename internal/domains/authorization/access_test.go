package authorization

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"gorm.io/gorm"
)

// newReplica builds an independent Access instance over the shared schema,
// simulating one yumme-server replica.
func newReplica(t *testing.T, db *gorm.DB) *Access {
	t.Helper()
	access, err := NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	return access
}

func waitForSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func waitForErr(t *testing.T, ch <-chan error, what string) {
	t.Helper()
	select {
	case err := <-ch:
		if err != nil {
			t.Fatalf("%s failed: %v", what, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s to finish", what)
	}
}

// TestConcurrentAccessDoesNotBlockAcrossReplicas proves that Do (with
// exclusive=false or exclusive=true) and PublicMutation execute concurrently
// across independent Access instances without blocking each other.
func TestConcurrentAccessDoesNotBlockAcrossReplicas(t *testing.T) {
	db := testkit.OpenDatabase(t)
	user := &model.User{Username: "concurrent-access", PasswordHash: "hash", AuthVersion: 1}
	if err := db.Create(user).Error; err != nil {
		t.Fatal(err)
	}
	replicaA, replicaB := newReplica(t, db), newReplica(t, db)
	principal := Principal{UserID: user.ID, AuthVersion: user.AuthVersion}
	ctx := context.Background()

	cases := []struct {
		name   string
		hold   func(entered chan struct{}, release <-chan struct{}) error
		second func() error
	}{
		{
			name: "shared_held_exclusive_completes",
			hold: func(entered chan struct{}, release <-chan struct{}) error {
				return replicaB.Do(ctx, principal, false, func(_ *gorm.DB, _ Principal) error {
					close(entered)
					<-release
					return nil
				})
			},
			second: func() error {
				return replicaA.Do(ctx, principal, true, func(_ *gorm.DB, _ Principal) error {
					return nil
				})
			},
		},
		{
			name: "exclusive_held_shared_completes",
			hold: func(entered chan struct{}, release <-chan struct{}) error {
				return replicaA.Do(ctx, principal, true, func(_ *gorm.DB, _ Principal) error {
					close(entered)
					<-release
					return nil
				})
			},
			second: func() error {
				return replicaB.Do(ctx, principal, false, func(_ *gorm.DB, _ Principal) error {
					return nil
				})
			},
		},
		{
			name: "public_mutation_held_shared_completes",
			hold: func(entered chan struct{}, release <-chan struct{}) error {
				return replicaA.PublicMutation(ctx, func(_ *gorm.DB) error {
					close(entered)
					<-release
					return nil
				})
			},
			second: func() error {
				return replicaB.Do(ctx, principal, false, func(_ *gorm.DB, _ Principal) error {
					return nil
				})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entered := make(chan struct{})
			release := make(chan struct{})
			holderDone := make(chan error, 1)
			go func() {
				holderDone <- tc.hold(entered, release)
			}()
			waitForSignal(t, entered, "first transaction to enter")

			secondDone := make(chan error, 1)
			go func() {
				secondDone <- tc.second()
			}()
			waitForErr(t, secondDone, "second transaction while first is still open")

			close(release)
			waitForErr(t, holderDone, "first transaction")
		})
	}
}

func assertPrincipalRejected(t *testing.T, ctx context.Context, db *gorm.DB, replica *Access, stale Principal) {
	t.Helper()

	if err := replica.Do(ctx, stale, false, func(_ *gorm.DB, _ Principal) error {
		t.Fatal("Do accepted stale principal after committed revocation")
		return nil
	}); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("Do error = %v, want %v", err, ErrUnauthenticated)
	}

	if err := replica.Authorize(ctx, stale, func(_ *gorm.DB, _ Principal) error {
		t.Fatal("Authorize accepted stale principal after committed revocation")
		return nil
	}); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("Authorize error = %v, want %v", err, ErrUnauthenticated)
	}

	if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return replica.DoInTx(ctx, stale, tx, func(_ *gorm.DB, _ Principal) error {
			t.Fatal("DoInTx accepted stale principal after committed revocation")
			return nil
		})
	}); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("DoInTx error = %v, want %v", err, ErrUnauthenticated)
	}
}

// TestCommittedRevocationImmediatelyRejectsStalePrincipal verifies that once a
// revocation (auth_version bump, user disable, or token revoke) commits via one
// Access instance, subsequent Do, Authorize, and DoInTx calls on another Access
// instance immediately reject the stale principal.
func TestCommittedRevocationImmediatelyRejectsStalePrincipal(t *testing.T) {
	ctx := context.Background()

	t.Run("auth_version_bump", func(t *testing.T) {
		db := testkit.OpenDatabase(t)
		replicaA, replicaB := newReplica(t, db), newReplica(t, db)
		user := &model.User{Username: "revoked-version", PasswordHash: "hash", AuthVersion: 1}
		if err := db.Create(user).Error; err != nil {
			t.Fatal(err)
		}
		stale := Principal{UserID: user.ID, AuthVersion: 1}

		if err := replicaA.Do(ctx, stale, true, func(tx *gorm.DB, current Principal) error {
			return tx.Model(&model.User{}).Where("id = ?", current.UserID).Update("auth_version", 2).Error
		}); err != nil {
			t.Fatal(err)
		}

		assertPrincipalRejected(t, ctx, db, replicaB, stale)

		fresh := Principal{UserID: user.ID, AuthVersion: 2}
		if err := replicaB.Do(ctx, fresh, false, func(_ *gorm.DB, current Principal) error {
			if current.AuthVersion != 2 {
				t.Fatalf("current.AuthVersion = %d, want 2", current.AuthVersion)
			}
			return nil
		}); err != nil {
			t.Fatalf("fresh principal rejected: %v", err)
		}
	})

	t.Run("user_disabled", func(t *testing.T) {
		db := testkit.OpenDatabase(t)
		replicaA, replicaB := newReplica(t, db), newReplica(t, db)
		user := &model.User{Username: "revoked-disabled", PasswordHash: "hash", AuthVersion: 1}
		if err := db.Create(user).Error; err != nil {
			t.Fatal(err)
		}
		principal := Principal{UserID: user.ID, AuthVersion: 1}

		if err := replicaA.Do(ctx, principal, true, func(tx *gorm.DB, current Principal) error {
			return tx.Model(&model.User{}).Where("id = ?", current.UserID).Update("status", model.UserDisabled).Error
		}); err != nil {
			t.Fatal(err)
		}

		assertPrincipalRejected(t, ctx, db, replicaB, principal)
	})

	t.Run("token_revoked", func(t *testing.T) {
		db := testkit.OpenDatabase(t)
		replicaA, replicaB := newReplica(t, db), newReplica(t, db)
		user := &model.User{Username: "revoked-token", PasswordHash: "hash", AuthVersion: 1}
		if err := db.Create(user).Error; err != nil {
			t.Fatal(err)
		}
		token := &model.AccessToken{
			UserID:      user.ID,
			Name:        "ci-token",
			TokenHash:   strings.Repeat("a", 64),
			AuthVersion: 1,
			Scopes:      authscope.DefaultReadOnlyScopes(),
			ExpiresAt:   time.Now().Add(time.Hour),
		}
		if err := db.Create(token).Error; err != nil {
			t.Fatal(err)
		}
		session := Principal{UserID: user.ID, AuthVersion: 1}
		pat := Principal{UserID: user.ID, AuthVersion: 1, TokenID: token.ID, AuthKind: "pat"}

		if err := replicaB.Do(ctx, pat, false, func(_ *gorm.DB, current Principal) error {
			if current.TokenID != token.ID {
				t.Fatalf("current.TokenID = %q, want %q", current.TokenID, token.ID)
			}
			return nil
		}); err != nil {
			t.Fatalf("valid PAT rejected before revocation: %v", err)
		}

		if err := replicaA.Do(ctx, session, true, func(tx *gorm.DB, _ Principal) error {
			now := time.Now()
			return tx.Model(&model.AccessToken{}).Where("id = ?", token.ID).Update("revoked_at", now).Error
		}); err != nil {
			t.Fatal(err)
		}

		assertPrincipalRejected(t, ctx, db, replicaB, pat)

		if err := replicaB.Do(ctx, session, false, func(_ *gorm.DB, _ Principal) error {
			return nil
		}); err != nil {
			t.Fatalf("unrelated session rejected after PAT revocation: %v", err)
		}
	})
}
