package workergateway

import (
	"context"
	"testing"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
)

func TestDeploymentCommandPreservesSensitiveMetadata(t *testing.T) {
	value := deployment.Dispatch{WorkspaceID: "space", ApplicationID: "app", Config: runtimeconfig.Materialized{View: runtimeconfig.View{Variables: []runtimeconfig.Variable{{Name: "SECRET", Sensitive: true, Configured: true}, {Name: "MODE"}}, Files: []runtimeconfig.ConfigFile{{Path: "/run/config", Sensitive: true, Configured: true}}}, Variables: map[string]string{"SECRET": "private-value", "MODE": "prod"}, Files: map[string]string{"/run/config": "private-file"}}}
	command := deploymentCommand(value)
	if len(command.Config.Variables) != 2 || !command.Config.Variables[0].Sensitive || command.Config.Variables[0].Value != "" || command.Config.Variables[1].Sensitive || len(command.Config.Files) != 1 || !command.Config.Files[0].Sensitive || command.Config.Files[0].Content != "" {
		t.Fatalf("变量/文件敏感元数据丢失或明文重复: %+v", command.Config)
	}
	if command.MaterializedVariables["SECRET"] != "private-value" || command.MaterializedFiles["/run/config"] != "private-file" {
		t.Fatal("内部执行材料没有正确交付")
	}
}

// 入口 TLS 汇聚事实只按命令映射：TLS=nil 时如实下发 https=false 与空 Secret。
func TestDeploymentCommandMapsTLSFact(t *testing.T) {
	value := deployment.Dispatch{TLS: &deployment.DispatchTLS{HTTPS: true, SecretName: "wildcard-example"}}
	command := deploymentCommand(value)
	if !command.Https || command.TlsSecretName != "wildcard-example" {
		t.Fatalf("TLS绑定映射丢失: %+v", command)
	}
	value.TLS = nil
	command = deploymentCommand(value)
	if command.Https || command.TlsSecretName != "" {
		t.Fatalf("未绑定不得伪造TLS字段: %+v", command)
	}
}

// Direct image deployments must preserve ImageRef on the wire command so the
// worker routes them through Release.DirectImage instead of requiring a digest.
func TestDeploymentCommandMapsDirectImageRef(t *testing.T) {
	value := deployment.Dispatch{
		Artifact: deployment.ArtifactSnapshot{
			Repository: "docker.io/nginxinc/nginx-unprivileged",
			ImageRef:   "docker.io/nginxinc/nginx-unprivileged:1.27-alpine",
			Platform:   "linux/amd64",
		},
	}
	command := deploymentCommand(value)
	if command.ImageRef != value.Artifact.ImageRef || command.Digest != "" {
		t.Fatalf("direct image ref not mapped on WorkerDeploymentCommand: %+v", command)
	}
}

// Stateless workers must receive next_event_seq on every deployment command so
// a restarted worker can seed its journal instead of replaying stale entries.
func TestDeploymentCommandCarriesNextEventSeq(t *testing.T) {
	value := deployment.Dispatch{NextEventSeq: 42}
	command := deploymentCommand(value)
	if command.NextEventSeq != 42 {
		t.Fatalf("next_event_seq not mapped on WorkerDeploymentCommand: %+v", command)
	}
	value.NextEventSeq = 0
	if deploymentCommand(value).NextEventSeq != 0 {
		t.Fatal("zero next_event_seq must stay zero")
	}
}

// ExtraPorts (dual-port middleware) must reach the wire RuntimeConfig so the
// worker can open the additional ClusterIP ports on the same Service.
func TestDeploymentCommandMapsExtraPorts(t *testing.T) {
	value := deployment.Dispatch{Config: runtimeconfig.Materialized{View: runtimeconfig.View{ExtraPorts: []runtimeconfig.ExtraPort{{Name: "admin", Port: 8080}, {Name: "console", Port: 9001}}}}}
	command := deploymentCommand(value)
	if len(command.Config.ExtraPorts) != 2 {
		t.Fatalf("extra ports dropped: %+v", command.Config)
	}
	if command.Config.ExtraPorts[0].Name != "admin" || command.Config.ExtraPorts[0].Port != 8080 || command.Config.ExtraPorts[1].Name != "console" || command.Config.ExtraPorts[1].Port != 9001 {
		t.Fatalf("extra port mapping wrong: %+v", command.Config.ExtraPorts)
	}
	value.Config.View.ExtraPorts = nil
	if ports := deploymentCommand(value).Config.ExtraPorts; len(ports) != 0 {
		t.Fatalf("empty extra ports must stay empty: %+v", ports)
	}
}

// SEQUENCE_CONFLICT rejections must carry expected_next_seq so a stateless
// worker resyncs its journal instead of guessing after a restart.
func TestRejectReportsExpectedNextSeqOnSequenceConflict(t *testing.T) {
	gateway := &Gateway{}
	s := &session{ctx: context.Background(), cancel: func() {}, queue: make(chan *platformv1.ControlEnvelope, 1)}
	if err := gateway.reject(s, "deployment", "op-1", 7, &deployment.SequenceConflictError{ExpectedNextSeq: 12}); err != nil {
		t.Fatalf("reject failed: %v", err)
	}
	message := <-s.queue
	rejection := message.GetRejection()
	if rejection == nil || rejection.Code != "SEQUENCE_CONFLICT" || rejection.ExpectedNextSeq != 12 {
		t.Fatalf("expected SEQUENCE_CONFLICT with expected_next_seq=12, got %+v", rejection)
	}
}

// Non-sequence failures stay generic REJECTED without a fabricated resync hint.
func TestRejectOmitsExpectedNextSeqOnOtherErrors(t *testing.T) {
	gateway := &Gateway{}
	s := &session{ctx: context.Background(), cancel: func() {}, queue: make(chan *platformv1.ControlEnvelope, 1)}
	if err := gateway.reject(s, "deployment", "op-1", 7, context.DeadlineExceeded); err != nil {
		t.Fatalf("reject failed: %v", err)
	}
	message := <-s.queue
	rejection := message.GetRejection()
	if rejection == nil || rejection.Code != "REJECTED" || rejection.ExpectedNextSeq != 0 {
		t.Fatalf("plain failure must stay REJECTED without expected_next_seq, got %+v", rejection)
	}
}

func TestDeploymentCommandCarriesEnvironmentFields(t *testing.T) {
	value := deployment.Dispatch{
		WorkspaceID:     "201",
		ApplicationID:   "301",
		EnvironmentID:   "42",
		EnvironmentSlug: "staging",
	}
	command := deploymentCommand(value)
	if command.EnvironmentId != "42" || command.EnvironmentSlug != "staging" {
		t.Fatalf("environment fields not mapped on WorkerDeploymentCommand: %+v", command)
	}
	if command.Config == nil || command.Config.EnvironmentId != "42" {
		t.Fatalf("environment_id not mapped on RuntimeConfig: %+v", command.Config)
	}
}
