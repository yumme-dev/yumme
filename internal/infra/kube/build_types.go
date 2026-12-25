package kube

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"k8s.io/apimachinery/pkg/types"
)

// SourceGrant describes a bounded HTTPS source archive download without query
// string credentials; the authorization token is written to a private file.
type SourceGrant struct {
	URI, ArchiveSHA256 string
	MaxBytes           int64
	Token              []byte `json:"-"`
}

// BuildSecret is one build-time secret passed to BuildKit as a mounted file.
type BuildSecret struct {
	ID, Version string
	Value       []byte `json:"-"`
}

// MethodRailpack marks source builds without a Dockerfile: a pinned Railpack
// binary plans the build and BuildKit executes the Railpack frontend image.
// An empty BuildTask.Method denotes a Dockerfile build.
const MethodRailpack = "RAILPACK"

// BuildTask carries the frozen inputs for one host build attempt.
type BuildTask struct {
	AttemptID, JobName, StableJobName, WorkspaceID, ApplicationID string
	SpaceSlug                                                     string
	Node                                                          NodeTarget
	Platform                                                      string
	Source                                                        SourceGrant
	ImageTag, Dockerfile, Context, Target                         string
	Method                                                        string `json:",omitempty"`
	BuildArgs                                                     map[string]string
	Secrets                                                       []BuildSecret
	RegistryDockerConfig                                          []byte    `json:"-"`
	JobUID                                                        types.UID `json:"-"`
	Acknowledged                                                  bool      `json:"-"`
}

func fingerprint(v any) string {
	data, _ := json.Marshal(v)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
