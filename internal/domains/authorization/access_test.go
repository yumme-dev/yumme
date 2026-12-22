package authorization

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"gorm.io/gorm"
)

// newReplica builds an independent Access instance over the shared schema,
// simulating one yumme-server replica; a process-local mutex could never
// order transactions across two of these.
func newReplica(t *testing.T, db *gorm.DB) *Access {
	t.Helper()
	access, err := NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	return access
}

// waitForEntered fails instead of hanging when a transaction never makes it
// into its callback (for example on an unexpected database error).
func waitForEntered(t *testing.T, entered chan struct{}, what string) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s never entered its transaction", what)
	}
}

// assertStillBlocked proves no lock handoff happened while the holder keeps
// its transaction open.
func assertStillBlocked(t *testing.T, started chan struct{}, what string) {
	t.Helper()
	select {
	case <-started:
		t.Fatalf("%s acquired the advisory lock while another replica still held it", what)
	case <-time.After(200 * time.Millisecond):
	}
}

// TestAdvisoryLockSerializesAcrossReplicas proves the transaction-scoped
// advisory lock orders authorization transactions across two independent
// Access instances, i.e. across yumme-server replicas.
func TestAdvisoryLockSerializesAcrossReplicas(t *testing.T) {
	db := testkit.OpenDatabase(t)
	user := &model.User{ID: "901", Username: "replica-lock", PasswordHash: "hash", AuthVersion: 1}
	if err := db.Create(user).Error; err != nil {
		t.Fatal(err)
	}
	replicaA, replicaB := newReplica(t, db), newReplica(t, db)
	principal := Principal{UserID: user.ID, AuthVersion: user.AuthVersion}
	ctx := context.Background()

	// Phase 1: an exclusive mutation on replica A waits for a shared read
	// transaction opened first on replica B.
	sharedEntered, releaseShared, sharedDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		sharedDone <- replicaB.Do(ctx, principal, false, func(tx *gorm.DB, _ Principal) error {
			close(sharedEntered)
			<-releaseShared
			return nil
		})
	}()
	waitForEntered(t, sharedEntered, "replica B shared read")

	exclusiveStarted, exclusiveDone := make(chan struct{}), make(chan error, 1)
	go func() {
		exclusiveDone <- replicaA.Do(ctx, principal, true, func(tx *gorm.DB, _ Principal) error {
			close(exclusiveStarted)
			return nil
		})
	}()
	assertStillBlocked(t, exclusiveStarted, "replica A exclusive mutation")
	close(releaseShared)
	if err := <-sharedDone; err != nil {
		t.Fatal(err)
	}
	if err := <-exclusiveDone; err != nil {
		t.Fatal(err)
	}

	// Phase 2: a shared read on replica B waits for an exclusive mutation
	// held open on replica A.
	exclusiveEntered, releaseExclusive, exclusiveDone2 := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		exclusiveDone2 <- replicaA.Do(ctx, principal, true, func(tx *gorm.DB, _ Principal) error {
			close(exclusiveEntered)
			<-releaseExclusive
			return nil
		})
	}()
	waitForEntered(t, exclusiveEntered, "replica A exclusive mutation")

	sharedStarted, sharedDone2 := make(chan struct{}), make(chan error, 1)
	go func() {
		sharedDone2 <- replicaB.Do(ctx, principal, false, func(tx *gorm.DB, _ Principal) error {
			close(sharedStarted)
			return nil
		})
	}()
	assertStillBlocked(t, sharedStarted, "replica B shared read")
	close(releaseExclusive)
	if err := <-exclusiveDone2; err != nil {
		t.Fatal(err)
	}
	if err := <-sharedDone2; err != nil {
		t.Fatal(err)
	}

	// Phase 3: PublicMutation holds the exclusive lock across replicas too.
	publicEntered, releasePublic, publicDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		publicDone <- replicaA.PublicMutation(ctx, func(tx *gorm.DB) error {
			close(publicEntered)
			<-releasePublic
			return nil
		})
	}()
	waitForEntered(t, publicEntered, "replica A PublicMutation")

	sharedStarted2, sharedDone3 := make(chan struct{}), make(chan error, 1)
	go func() {
		sharedDone3 <- replicaB.Do(ctx, principal, false, func(tx *gorm.DB, _ Principal) error {
			close(sharedStarted2)
			return nil
		})
	}()
	assertStillBlocked(t, sharedStarted2, "replica B shared read against PublicMutation")
	close(releasePublic)
	if err := <-publicDone; err != nil {
		t.Fatal(err)
	}
	if err := <-sharedDone3; err != nil {
		t.Fatal(err)
	}

	// Phase 4: shared reads from both replicas coexist instead of
	// serializing against each other.
	var mu sync.Mutex
	held, overlap := 0, false
	inTransaction := func(tx *gorm.DB, _ Principal) error {
		mu.Lock()
		if held == 1 {
			overlap = true
		}
		held++
		mu.Unlock()
		time.Sleep(150 * time.Millisecond)
		mu.Lock()
		held--
		mu.Unlock()
		return nil
	}
	var wait sync.WaitGroup
	for _, replica := range []*Access{replicaA, replicaB} {
		wait.Add(1)
		go func(replica *Access) {
			defer wait.Done()
			if err := replica.Do(ctx, principal, false, inTransaction); err != nil {
				t.Errorf("concurrent shared read failed: %v", err)
			}
		}(replica)
	}
	wait.Wait()
	mu.Lock()
	defer mu.Unlock()
	if !overlap {
		t.Fatal("shared reads from two replicas serialized instead of coexisting")
	}
}
