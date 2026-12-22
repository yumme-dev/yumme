package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// 并发主体严格隔离：三个不同主体（管理员 PAT、普通成员 PAT、OAuth 管理员）
// 在同一个共享单例 handler 上交错调用，管理员可用的工具对成员必须始终
// PERMISSION_DENIED；任何一次串号（成员拿到管理员结果或反之）都判定失败。
func TestConcurrentRequestsWithDifferentPrincipalsAreIsolated(t *testing.T) {
	ts, _, _, _ := fixture(t, true)
	defer ts.Close()
	admin := connectClient(t, ts.URL+ResourcePath, "ym_pat_admin")
	member := connectClient(t, ts.URL+ResourcePath, "ym_pat_member")
	oauth := connectClient(t, ts.URL+ResourcePath, "oauth_good")

	const rounds = 40
	var wg sync.WaitGroup
	problems := make(chan string, 8*rounds)

	// callSafe 在非测试 goroutine 中调用工具并回传结果（call/contentJSON 的
	// t.Fatalf 只能在测试 goroutine 使用）。
	callSafe := func(session *sdk.ClientSession, name string, args map[string]any) (bool, string, error) {
		result, callErr := session.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
		if callErr != nil {
			return false, "", callErr
		}
		body, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			return false, "", marshalErr
		}
		return result.IsError, string(body), nil
	}

	expectAllowed := func(session *sdk.ClientSession, label, name string, args map[string]any) {
		defer wg.Done()
		isError, body, callErr := callSafe(session, name, args)
		if callErr != nil {
			problems <- fmt.Sprintf("%s %s transport error: %v", label, name, callErr)
			return
		}
		if isError {
			problems <- fmt.Sprintf("%s %s unexpectedly failed: %s", label, name, body)
		}
	}
	expectDenied := func(session *sdk.ClientSession, label, name string, args map[string]any) {
		defer wg.Done()
		isError, body, callErr := callSafe(session, name, args)
		if callErr != nil {
			problems <- fmt.Sprintf("%s %s transport error: %v", label, name, callErr)
			return
		}
		if !isError || !strings.Contains(body, "PERMISSION_DENIED") {
			problems <- fmt.Sprintf("%s %s must be PERMISSION_DENIED, got isError=%v %s", label, name, isError, body)
		}
	}

	for i := 0; i < rounds; i++ {
		wg.Add(6)
		go expectAllowed(admin, "admin", "platform_node_list", map[string]any{})
		go expectDenied(member, "member", "platform_node_list", map[string]any{})
		go expectAllowed(oauth, "oauth", "platform_node_list", map[string]any{})
		memberArgs := map[string]any{"workspaceId": "ws_a", "username": "alice", "role": "member"}
		go expectAllowed(admin, "admin", "workspace_member_add", memberArgs)
		go expectDenied(member, "member", "workspace_member_add", memberArgs)
		go expectAllowed(oauth, "oauth", "workspace_member_add", memberArgs)
	}
	wg.Wait()
	close(problems)
	for problem := range problems {
		t.Error(problem)
	}
}
