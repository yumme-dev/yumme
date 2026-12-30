package transport

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"go.uber.org/zap"
)

func TestDeploymentHandlerTriggerCronJobNotUnimplemented(t *testing.T) {
	handler := &DeploymentHandler{
		Service: &deployment.Service{},
		Log:     zap.NewNop(),
	}
	ctx := authorization.WithPrincipal(context.Background(), authorization.Principal{UserID: "101", AuthVersion: 1})
	_, err := handler.TriggerCronJob(ctx, connect.NewRequest(&platformv1.TriggerCronJobRequest{
		WorkspaceId:   "201",
		ApplicationId: "301",
	}))
	if err == nil {
		t.Fatal("expected precondition error when cron trigger dispatcher is nil")
	}
	if connect.CodeOf(err) == connect.CodeUnimplemented {
		t.Fatalf("TriggerCronJob must no longer return CodeUnimplemented, got %v", err)
	}
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("expected CodeFailedPrecondition, got %v", err)
	}
}
