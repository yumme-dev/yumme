package platformops

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestFetchReleasePayloadContract pins the release feed parsing: success
// payload extraction, request headers, non-200 and malformed payload
// degradation, and the 64 KiB body cap.
func TestFetchReleasePayloadContract(t *testing.T) {
	t.Run("成功解析发布快照", func(t *testing.T) {
		var gotHeader http.Header
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHeader = r.Header.Clone()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tag_name":"v9.9.9","html_url":"https://example.com/tag/v9.9.9","published_at":"2026-01-01T00:00:00Z"}`))
		}))
		t.Cleanup(server.Close)
		snap, err := FetchRelease(context.Background(), server.Client(), server.URL)
		if err != nil {
			t.Fatal(err)
		}
		if snap.Tag != "v9.9.9" || snap.URL != "https://example.com/tag/v9.9.9" || snap.PublishedAt != "2026-01-01T00:00:00Z" || snap.FetchedAt.IsZero() {
			t.Fatalf("发布快照=%#v", snap)
		}
		if gotHeader.Get("User-Agent") != "yumme-server" || gotHeader.Get("Accept") != "application/vnd.github+json" {
			t.Fatalf("请求头=%#v", gotHeader)
		}
	})
	t.Run("非200与非法载荷降级", func(t *testing.T) {
		for name, handler := range map[string]http.HandlerFunc{
			"500": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
			"HTML": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`<html>not json</html>`))
			},
			"缺tag": func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"html_url":"https://example.com"}`))
			},
		} {
			server := httptest.NewServer(handler)
			snap, err := FetchRelease(context.Background(), server.Client(), server.URL)
			server.Close()
			if err == nil || snap.Tag != "" {
				t.Fatalf("%s 应降级=%#v,%v", name, snap, err)
			}
		}
	})
	t.Run("超过64KiB的载荷被截断判为无效", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"tag_name":"` + strings.Repeat("a", UpgradeBodyLimit+8) + `"}`))
		}))
		t.Cleanup(server.Close)
		snap, err := FetchRelease(context.Background(), server.Client(), server.URL)
		if err == nil || snap.Tag != "" {
			t.Fatalf("超限载荷应判为无效=%#v,%v", snap, err)
		}
	})
	t.Run("连接失败降级", func(t *testing.T) {
		closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		closed.Close()
		snap, err := FetchRelease(context.Background(), nil, closed.URL)
		if err == nil || snap.Tag != "" {
			t.Fatalf("连接失败应降级=%#v,%v", snap, err)
		}
	})
}

// TestReleaseCacheTTLAndForceRefresh pins the shared TTL cache contract used
// by non-transport consumers: cached hits, force-refresh bypass, and that
// failed fetches keep the last good snapshot.
func TestReleaseCacheTTLAndForceRefresh(t *testing.T) {
	var fetches int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetches++
		_, _ = w.Write([]byte(`{"tag_name":"v9.9.9","html_url":"https://example.com/v9.9.9"}`))
	}))
	t.Cleanup(server.Close)

	cache := &ReleaseCache{}
	snap := cache.Fetch(context.Background(), server.Client(), server.URL, false)
	if snap.Tag != "v9.9.9" || fetches != 1 {
		t.Fatalf("首次抓取=%#v,%d", snap, fetches)
	}
	snap = cache.Fetch(context.Background(), server.Client(), server.URL, false)
	if fetches != 1 {
		t.Fatalf("TTL 内应命中缓存=%d", fetches)
	}
	snap = cache.Fetch(context.Background(), server.Client(), server.URL, true)
	if fetches != 2 || snap.Tag != "v9.9.9" {
		t.Fatalf("强制刷新=%#v,%d", snap, fetches)
	}

	// A failed fetch keeps the last good snapshot cached.
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(broken.Close)
	snap = cache.Fetch(context.Background(), server.Client(), broken.URL, true)
	if snap.Tag != "" {
		t.Fatalf("失败快照应为空=%#v", snap)
	}
	snap = cache.Fetch(context.Background(), server.Client(), server.URL, false)
	if snap.Tag != "v9.9.9" || fetches != 2 {
		t.Fatalf("失败不应驱逐旧快照=%#v,%d", snap, fetches)
	}
}
