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
