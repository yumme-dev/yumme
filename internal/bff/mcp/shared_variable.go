package mcp

import (
	"context"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yumme-dev/yumme/internal/domains/sharedvar"
)

type sharedScopeInput struct {
	ScopeType     string `json:"scopeType"`
	ScopeID       string `json:"scopeId,omitempty"`
	EnvironmentID string `json:"environmentId,omitempty"`
}
type sharedUpsertInput struct {
	sharedScopeInput
	VariableID        string   `json:"variableId,omitempty"`
	Name              string   `json:"name"`
	Sensitive         *bool    `json:"sensitive,omitempty"`
	Value             *string  `json:"value,omitempty"`
	ConsumerScopeMode string   `json:"consumerScopeMode,omitempty"`
	AllowedTargetIDs  []string `json:"allowedTargetIds,omitempty"`
	Description       string   `json:"description,omitempty"`
	ExpectedRevision  int64    `json:"expectedRevision,omitempty"`
}
type sharedDeleteInput struct {
	sharedScopeInput
	VariableID       string `json:"variableId"`
	ExpectedRevision int64  `json:"expectedRevision"`
}
type sharedPreviewInput struct {
	appTarget
	EnvironmentID  string `json:"environmentId,omitempty"`
	DeploymentName string `json:"deploymentName,omitempty"`
}

func safeVariable(v sharedvar.VariableView) sharedvar.VariableView {
	if v.Sensitive {
		v.Value = ""
	}
	return v
}
func registerSharedVariableTools(server *sdk.Server, s scope) {
	if s.services.SharedVariables == nil {
		return
	}
	typedTool(server, "shared_variable_list", "List shared variables.", annotations(true, false, true, false), func(ctx context.Context, in sharedScopeInput) (any, *sdk.CallToolResult) {
		out, err := s.services.SharedVariables.List(ctx, s.caller(ctx), in.ScopeType, in.ScopeID, in.EnvironmentID)
		if err != nil {
			return nil, failure(err)
		}
		for i := range out {
			out[i] = safeVariable(out[i])
		}
		return out, nil
	})
	typedTool(server, "shared_variable_upsert", "Save a shared variable.", annotations(false, true, true, false), func(ctx context.Context, in sharedUpsertInput) (any, *sdk.CallToolResult) {
		if in.ExpectedRevision < 0 {
			return nil, toolError("INVALID_ARGUMENT", "Invalid revision")
		}
		sensitive := in.Sensitive != nil && *in.Sensitive
		out, err := s.services.SharedVariables.Upsert(ctx, s.caller(ctx), sharedvar.UpsertInput{VariableID: in.VariableID, ScopeType: in.ScopeType, ScopeID: in.ScopeID, EnvironmentID: in.EnvironmentID, Name: in.Name, Sensitive: sensitive, PreserveSensitivity: in.Sensitive == nil, Value: in.Value, ConsumerScopeMode: in.ConsumerScopeMode, AllowedTargetIDs: in.AllowedTargetIDs, Description: in.Description, ExpectedRevision: in.ExpectedRevision})
		if err != nil {
			return nil, failure(err)
		}
		return safeVariable(out), nil
	})
	typedTool(server, "shared_variable_delete", "Delete a shared variable.", annotations(false, true, true, false), func(ctx context.Context, in sharedDeleteInput) (any, *sdk.CallToolResult) {
		if !validID(in.VariableID) || in.ExpectedRevision < 1 {
			return nil, toolError("INVALID_ARGUMENT", "Invalid variable ID or revision")
		}
		if err := s.services.SharedVariables.Delete(ctx, s.caller(ctx), in.VariableID, in.ScopeType, in.ScopeID, in.ExpectedRevision); err != nil {
			return nil, failure(err)
		}
		return map[string]bool{"deleted": true}, nil
	})
	typedTool(server, "shared_variable_preview", "Preview resolved variables.", annotations(true, false, true, false), func(ctx context.Context, in sharedPreviewInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) {
			return nil, toolError("INVALID_ARGUMENT", "Invalid application or environment")
		}
		out, err := s.services.SharedVariables.PreviewResolvedVariables(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.DeploymentName)
		if err != nil {
			return nil, failure(err)
		}
		for i := range out.Items {
			if out.Items[i].Sensitive {
				out.Items[i].PlainValue = ""
			}
		}
		return out, nil
	})
}
