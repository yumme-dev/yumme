package workergateway

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/infra/workerexec"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	"github.com/yumme-dev/yumme/internal/transport/workerclient"
)

type budgetExecutor struct {
	received chan *platformv1.WorkerDeploymentCommand
}

func (*budgetExecutor) Build(context.Context, *platformv1.WorkerBuildCommand, bool, workerexec.Emitter) error {
	return nil
}
func (e *budgetExecutor) Deploy(_ context.Context, cmd *platformv1.WorkerDeploymentCommand, _ bool, _ workerexec.Emitter) error {
	e.received <- cmd
	return nil
}

func TestStreamBudgetDeploymentAndOversizeKeepHeartbeat(t *testing.T) {
	env := setupTLS(t, nil)
	journal, err := workerclient.OpenJournal(filepath.Join(t.TempDir(), "journal"), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	executor := &budgetExecutor{received: make(chan *platformv1.WorkerDeploymentCommand, 1)}
	heartbeats := make(chan struct{}, 100)
	client, err := workerclient.NewWorkerClient(workerclient.WorkerConfig{URL: env.url, NodeID: "301", WorkerID: "worker-1", TLS: env.tlsConfig, Journal: journal, Executor: executor, HeartbeatInterval: 100 * time.Millisecond, RetransmitInterval: time.Hour, Heartbeat: func() *platformv1.WorkerHeartbeat {
		select {
		case heartbeats <- struct{}{}:
		default:
		}
		return &platformv1.WorkerHeartbeat{ReportedBuildCapacity: 500}
	}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-heartbeats:
	case <-time.After(10 * time.Second):
		t.Fatal("initial heartbeat not received")
	}
	env.gateway.mu.Lock()
	s := env.gateway.sessions["301"]
	env.gateway.mu.Unlock()
	if s == nil {
		t.Fatal("session not found after heartbeat")
	}
	random := func(n int) string {
		b := make([]byte, n*3/4)
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
		return base64.RawStdEncoding.EncodeToString(b)
	}
	vars := map[string]string{}
	for i := 0; i < 5; i++ {
		vars[fmt.Sprint(i)] = random(60 << 10)
	}
	value := deployment.Dispatch{OperationID: "budget", WorkspaceID: "workspace", ApplicationID: "app", Action: deployment.Reconcile, Generation: 1, Placement: deployment.Placement{ClusterID: "301", WorkerID: "worker-1"}, Config: runtimeconfig.Materialized{Files: map[string]string{"file": random(800 << 10)}, Variables: vars}}
	if err := env.gateway.sendDeployment(ctx, s, value); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-executor.received:
		if got.MaterializedFiles["file"] != value.Config.Files["file"] || len(got.MaterializedVariables) != 5 {
			t.Fatal("deployment payload changed")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("deployment not received")
	}
	value.Config.Files["file"] = random(workerprotocol.MaxStreamMessageBytes + 1024)
	if err := env.gateway.sendDeployment(ctx, s, value); !errors.Is(err, workerprotocol.ErrProtocol) {
		t.Fatalf("oversize error: %v", err)
	}
	if err := env.db.Exec("UPDATE clusters SET auto_capacity = 1 WHERE id = ?", "301").Error; err != nil {
		t.Fatal(err)
	}
	for len(heartbeats) > 0 {
		<-heartbeats
	}
	select {
	case <-heartbeats:
	case <-time.After(3 * time.Second):
		t.Fatal("heartbeat stopped")
	}
	waitUntil(t, func() bool {
		var capacity int
		return env.db.Raw("SELECT auto_capacity FROM clusters WHERE id = ?", "301").Scan(&capacity).Error == nil && capacity == 500
	})
	env.gateway.mu.Lock()
	current := env.gateway.sessions["301"]
	env.gateway.mu.Unlock()
	if current != s {
		t.Fatal("stream disconnected")
	}
}
