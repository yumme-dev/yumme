package workerclient

import (
	"context"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/workerexec"
	"google.golang.org/protobuf/proto"
	"testing"
	"time"
)

type barrierExecutor struct {
	calls   chan string
	release chan struct{}
}

func (e *barrierExecutor) Build(context.Context, *platformv1.WorkerBuildCommand, bool, workerexec.Emitter) error {
	return nil
}
func (e *barrierExecutor) Deploy(_ context.Context, c *platformv1.WorkerDeploymentCommand, _ bool, _ workerexec.Emitter) error {
	e.calls <- c.AuthorizedHookJobUid
	if c.AuthorizedHookJobUid == "" {
		<-e.release
	}
	return nil
}
func TestHookAuthorizationQueuedUntilRunningStageExits(t *testing.T) {
	j, err := OpenJournal(journalDirectory(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	e := &barrierExecutor{calls: make(chan string, 3), release: make(chan struct{})}
	c := &WorkerClient{config: WorkerConfig{NodeID: "node", WorkerID: "worker", Journal: j, Executor: e, MaxExecutions: 4}, active: map[string]bool{}}
	cmd := &platformv1.WorkerDeploymentCommand{WorkspaceId: "ws", ApplicationId: "app", OperationId: "op", Generation: 1, Action: "DEPLOY", NodeId: "node", WorkerId: "worker"}
	if err = c.startDeployment(context.Background(), cmd); err != nil {
		t.Fatal(err)
	}
	<-e.calls
	armed := proto.CloneOf(cmd)
	armed.AuthorizedHookJobUid = "job-uid"
	if err = c.startDeployment(context.Background(), armed); err != nil {
		t.Fatal(err)
	}
	select {
	case <-e.calls:
		t.Fatal("stages ran concurrently")
	default:
	}
	close(e.release)
	select {
	case got := <-e.calls:
		if got != "job-uid" {
			t.Fatalf("got %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("authorized stage dropped")
	}
	waitUntil(t, func() bool { c.mu.Lock(); defer c.mu.Unlock(); return len(c.active) == 0 })
}

func TestHookStageQueueNeverRegresses(t *testing.T) {
	cases := []struct {
		name            string
		active          deployHookStage
		pending         *platformv1.WorkerDeploymentCommand
		incoming        deployHookStage
		wantPendingUID  string
		wantPendingSkip bool
		wantPending     bool
	}{
		{name: "running authorized ignores prepared", active: deployHookStage{authorizedUID: "uid-a"}, incoming: deployHookStage{}},
		{name: "running authorized ignores different uid", active: deployHookStage{authorizedUID: "uid-a"}, incoming: deployHookStage{authorizedUID: "uid-b"}},
		{name: "running skipped ignores authorized", active: deployHookStage{skip: true}, incoming: deployHookStage{authorizedUID: "uid-a"}},
		{name: "running skipped ignores prepared", active: deployHookStage{skip: true}, incoming: deployHookStage{}},
		{name: "pending authorized ignores prepared", pending: &platformv1.WorkerDeploymentCommand{AuthorizedHookJobUid: "uid-a"}, incoming: deployHookStage{}, wantPending: true, wantPendingUID: "uid-a"},
		{name: "pending authorized preserves uid", pending: &platformv1.WorkerDeploymentCommand{AuthorizedHookJobUid: "uid-a"}, incoming: deployHookStage{authorizedUID: "uid-b"}, wantPending: true, wantPendingUID: "uid-a"},
		{name: "pending skip ignores authorized", pending: &platformv1.WorkerDeploymentCommand{SkipPreDeployHook: true}, incoming: deployHookStage{authorizedUID: "uid-a"}, wantPending: true, wantPendingSkip: true},
		{name: "pending skip ignores prepared", pending: &platformv1.WorkerDeploymentCommand{SkipPreDeployHook: true}, incoming: deployHookStage{}, wantPending: true, wantPendingSkip: true},
		{name: "prepared advances to authorized", incoming: deployHookStage{authorizedUID: "uid-a"}, wantPending: true, wantPendingUID: "uid-a"},
		{name: "prepared advances to skip", incoming: deployHookStage{skip: true}, wantPending: true, wantPendingSkip: true},
		{name: "authorized advances to skip", active: deployHookStage{authorizedUID: "uid-a"}, incoming: deployHookStage{skip: true}, wantPending: true, wantPendingSkip: true},
		{name: "pending authorized advances to skip", pending: &platformv1.WorkerDeploymentCommand{AuthorizedHookJobUid: "uid-a"}, incoming: deployHookStage{skip: true}, wantPending: true, wantPendingSkip: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			j, err := OpenJournal(journalDirectory(t), 0)
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			key := "deployment:op"
			c := &WorkerClient{config: WorkerConfig{NodeID: "node", WorkerID: "worker", Journal: j, MaxExecutions: 4}, active: map[string]bool{key: true}, hookStages: map[string]deployHookStage{key: tc.active}, pendingDeploy: map[string]*platformv1.WorkerDeploymentCommand{}}
			if tc.pending != nil {
				c.pendingDeploy[key] = tc.pending
			}
			cmd := &platformv1.WorkerDeploymentCommand{WorkspaceId: "ws", ApplicationId: "app", OperationId: "op", Generation: 1, Action: "DEPLOY", NodeId: "node", WorkerId: "worker", SkipPreDeployHook: tc.incoming.skip, AuthorizedHookJobUid: tc.incoming.authorizedUID}
			if err := c.startDeployment(context.Background(), cmd); err != nil {
				t.Fatal(err)
			}
			got := c.pendingDeploy[key]
			if (got != nil) != tc.wantPending {
				t.Fatalf("pending = %v", got)
			}
			if got != nil && (got.AuthorizedHookJobUid != tc.wantPendingUID || got.SkipPreDeployHook != tc.wantPendingSkip) {
				t.Fatalf("unexpected pending command: %v", got)
			}
		})
	}
}
