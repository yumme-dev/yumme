package mcp

import (
	"context"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yumme-dev/yumme/internal/domains/storage"
)

type storageIDInput struct {
	ID               string `json:"storageTargetId"`
	ExpectedRevision int64  `json:"expectedRevision,omitempty"`
}
type storageCreateInput struct {
	Name           string `json:"name"`
	Provider       string `json:"provider"`
	Endpoint       string `json:"endpoint"`
	Region         string `json:"region,omitempty"`
	Bucket         string `json:"bucket"`
	Prefix         string `json:"prefix,omitempty"`
	PathStyle      bool   `json:"pathStyle,omitempty"`
	AccessKey      string `json:"accessKey"`
	SecretKey      string `json:"secretKey"`
	EncryptionMode string `json:"encryptionMode,omitempty"`
}
type storageUpdateInput struct {
	ID               string  `json:"storageTargetId"`
	Name             string  `json:"name"`
	Endpoint         string  `json:"endpoint"`
	Region           string  `json:"region,omitempty"`
	Bucket           string  `json:"bucket"`
	Prefix           string  `json:"prefix,omitempty"`
	PathStyle        bool    `json:"pathStyle,omitempty"`
	AccessKey        *string `json:"accessKey,omitempty"`
	SecretKey        *string `json:"secretKey,omitempty"`
	EncryptionMode   string  `json:"encryptionMode,omitempty"`
	Status           string  `json:"status"`
	ExpectedRevision int64   `json:"expectedRevision"`
}
type storageTestInput struct {
	ID               string `json:"storageTargetId,omitempty"`
	ExpectedRevision int64  `json:"expectedRevision,omitempty"`
	Provider         string `json:"provider,omitempty"`
	Endpoint         string `json:"endpoint,omitempty"`
	Region           string `json:"region,omitempty"`
	Bucket           string `json:"bucket,omitempty"`
	Prefix           string `json:"prefix,omitempty"`
	PathStyle        bool   `json:"pathStyle,omitempty"`
	AccessKey        string `json:"accessKey,omitempty"`
	SecretKey        string `json:"secretKey,omitempty"`
}

func validStorageID(id string) bool { return id == "builtin" || validID(id) }
func registerStorageTools(server *sdk.Server, s scope) {
	if s.services.StorageTargets == nil {
		return
	}
	typedTool(server, "storage_target_list", "List storage targets.", annotations(true, false, true, false), func(ctx context.Context, _ emptyInput) (any, *sdk.CallToolResult) {
		out, err := s.services.StorageTargets.List(ctx, s.caller(ctx))
		if err != nil {
			return nil, failure(err)
		}
		return out, nil
	})
	typedTool(server, "storage_target_get", "Get a storage target.", annotations(true, false, true, false), func(ctx context.Context, in storageIDInput) (any, *sdk.CallToolResult) {
		if !validStorageID(in.ID) {
			return nil, toolError("INVALID_ARGUMENT", "Invalid target ID")
		}
		out, err := s.services.StorageTargets.Get(ctx, s.caller(ctx), in.ID)
		if err != nil {
			return nil, failure(err)
		}
		return out, nil
	})
	typedTool(server, "storage_target_create", "Create a storage target.", annotations(false, false, false, false), func(ctx context.Context, in storageCreateInput) (any, *sdk.CallToolResult) {
		out, err := s.services.StorageTargets.Create(ctx, s.caller(ctx), storage.CreateInput{Name: in.Name, Provider: in.Provider, Endpoint: in.Endpoint, Region: in.Region, Bucket: in.Bucket, Prefix: in.Prefix, PathStyle: in.PathStyle, AccessKey: in.AccessKey, SecretKey: in.SecretKey, EncryptionMode: in.EncryptionMode})
		if err != nil {
			return nil, failure(err)
		}
		return out, nil
	})
	typedTool(server, "storage_target_update", "Update a storage target.", annotations(false, true, true, false), func(ctx context.Context, in storageUpdateInput) (any, *sdk.CallToolResult) {
		if !validStorageID(in.ID) || in.ExpectedRevision < 1 {
			return nil, toolError("INVALID_ARGUMENT", "Invalid target ID or revision")
		}
		out, err := s.services.StorageTargets.Update(ctx, s.caller(ctx), in.ID, storage.UpdateInput{Name: in.Name, Endpoint: in.Endpoint, Region: in.Region, Bucket: in.Bucket, Prefix: in.Prefix, PathStyle: in.PathStyle, AccessKey: in.AccessKey, SecretKey: in.SecretKey, EncryptionMode: in.EncryptionMode, Status: in.Status, ExpectedRevision: in.ExpectedRevision})
		if err != nil {
			return nil, failure(err)
		}
		return out, nil
	})
	typedTool(server, "storage_target_delete", "Delete a storage target.", annotations(false, true, true, false), func(ctx context.Context, in storageIDInput) (any, *sdk.CallToolResult) {
		if !validStorageID(in.ID) || in.ExpectedRevision < 1 {
			return nil, toolError("INVALID_ARGUMENT", "Invalid target ID or revision")
		}
		if err := s.services.StorageTargets.Delete(ctx, s.caller(ctx), in.ID, in.ExpectedRevision); err != nil {
			return nil, failure(err)
		}
		return map[string]bool{"deleted": true}, nil
	})
	typedTool(server, "storage_target_test", "Test storage connectivity.", annotations(false, false, false, true), func(ctx context.Context, in storageTestInput) (any, *sdk.CallToolResult) {
		if in.ID != "" && !validStorageID(in.ID) {
			return nil, toolError("INVALID_ARGUMENT", "Invalid target ID")
		}
		out, err := s.services.StorageTargets.Test(ctx, s.caller(ctx), storage.TestInput{StorageTargetID: in.ID, ExpectedRevision: in.ExpectedRevision, Provider: in.Provider, Endpoint: in.Endpoint, Region: in.Region, Bucket: in.Bucket, Prefix: in.Prefix, PathStyle: in.PathStyle, AccessKey: in.AccessKey, SecretKey: in.SecretKey})
		if err != nil {
			return nil, failure(err)
		}
		return out, nil
	})
}
