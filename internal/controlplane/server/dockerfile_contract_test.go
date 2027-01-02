package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestServerDockerfileEnablesGinRelease ensures the final runtime stage of
// deploy/server.Dockerfile keeps ENV GIN_MODE=release so production containers
// never emit Gin debug warnings.
func TestServerDockerfileEnablesGinRelease(t *testing.T) {
	path := filepath.Join("..", "..", "..", "deploy", "server.Dockerfile")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	lines := strings.Split(string(data), "\n")
	lastFrom := -1
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(strings.ToUpper(line)), "FROM ") {
			lastFrom = i
		}
	}
	if lastFrom < 0 {
		t.Fatalf("%s has no FROM stage", path)
	}
	found := false
	for _, line := range lines[lastFrom+1:] {
		trimmed := strings.TrimSpace(line)
		if trimmed == "ENV GIN_MODE=release" || trimmed == "ENV GIN_MODE=\"release\"" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("final runtime stage of %s must declare ENV GIN_MODE=release", path)
	}
}
