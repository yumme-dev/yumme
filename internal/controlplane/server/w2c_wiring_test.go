package server

import (
	"context"
	"github.com/gorilla/websocket"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/sharedvar"
)

func TestServerFreezesSharedVariablesForDeployment(t *testing.T) {
	b := openV040Bootstrap(t, false, nil)
	f := b.fixture()
	clusterID := seedExecutionFixture(t, f, true)
	ctx := context.Background()
	before := "frozen-value"
	variable, err := b.product.SharedVariables.Upsert(ctx, b.admin, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "FROZEN_WIRING", Value: &before})
	if err != nil {
		t.Fatal(err)
	}
	api := platformv1connect.NewDeploymentServiceClient(b.client, b.base+"/api", b.csrf)
	_, err = api.CreateDeployment(ctx, connect.NewRequest(&platformv1.CreateDeploymentRequest{WorkspaceId: b.ws, ApplicationId: b.app, ImageRef: "registry.example.com/team/app:v1", RuntimeConfigRevision: 1, ExpectedPolicyRevision: 1, Expected: &platformv1.ExpectedRuntime{Generation: 0, ConfigRevision: 1}, IdempotencyKey: "frozen-wiring"}))
	if err != nil {
		t.Fatal(err)
	}
	after := "edited-value"
	if _, err = b.product.SharedVariables.Upsert(ctx, b.admin, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "FROZEN_WIRING", Value: &after, ExpectedRevision: variable.Revision}); err != nil {
		t.Fatal(err)
	}
	hash, _ := insertWorkerCertificateFixture(t, f, clusterID)
	dispatch, err := b.product.Deployments.ClaimPending(ctx, deployment.WorkerIdentity{ClusterID: clusterID, WorkerID: "wiring-worker", CertificateSerial: "a1", CertificateSHA256: hash})
	if err != nil {
		t.Fatal(err)
	}
	if dispatch.Config.Variables["FROZEN_WIRING"] != before {
		t.Fatalf("dispatch did not retain frozen value: %q", dispatch.Config.Variables["FROZEN_WIRING"])
	}
}

func TestServerTunnelBearerScopeAndSessionHeader(t *testing.T) {
	b := openV040Bootstrap(t, true, nil)
	clusterID := seedExecutionFixture(t, b.fixture(), true)
	insertRuntimeStatePlacement(t, b.fixture(), clusterID)
	ids := platformv1connect.NewIdentityServiceClient(b.client, b.base+"/api", b.csrf)
	token := func(name string, scopes []string) string {
		r, err := ids.CreateAccessToken(context.Background(), connect.NewRequest(&platformv1.CreateAccessTokenRequest{Name: name, Scopes: scopes}))
		if err != nil {
			t.Fatal(err)
		}
		return r.Msg.Plaintext
	}
	denied := token("tunnel-denied", []string{"app:deploy"})
	permitted := token("tunnel-permitted", []string{"app:secret"})
	endpoint := "ws" + strings.TrimPrefix(b.base, "http") + "/ws/workspaces/" + b.ws + "/apps/" + b.app + "/tunnel?port=8080"
	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+denied)
	_, resp, err := websocket.DefaultDialer.Dial(endpoint, headers)
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("missing scope: response=%v error=%v", resp, err)
	}
	_ = resp.Body.Close()
	headers.Set("Authorization", "Bearer "+permitted)
	conn, resp, err := websocket.DefaultDialer.Dial(endpoint, headers)
	if err != nil {
		t.Fatalf("scoped handshake: response=%v error=%v", resp, err)
	}
	defer conn.Close()
	if resp.Header.Get("X-Yumme-Tunnel-Session") == "" {
		t.Fatal("missing tunnel session header")
	}
}
