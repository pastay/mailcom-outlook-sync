package netx

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestIPv4CacheHitExpiryForceRefreshAndCopy(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var lookups atomic.Int32
	cache := NewIPv4CacheWithLookup(5*time.Minute, func(_ context.Context, host string) ([]string, error) {
		n := lookups.Add(1)
		return []string{fmt.Sprintf("1.2.3.%d", n)}, nil
	})
	cache.now = func() time.Time { return now }

	ctx := context.Background()
	ips1, fromCache, err := cache.Resolve(ctx, "Example.COM.", false)
	if err != nil || fromCache || !reflect.DeepEqual(ips1, []string{"1.2.3.1"}) {
		t.Fatalf("first resolve: ips=%v fromCache=%v err=%v", ips1, fromCache, err)
	}

	// 修改返回切片不得污染缓存
	ips1[0] = "9.9.9.9"
	ips2, fromCache, err := cache.Resolve(ctx, "example.com", false)
	if err != nil || !fromCache || !reflect.DeepEqual(ips2, []string{"1.2.3.1"}) || lookups.Load() != 1 {
		t.Fatalf("cached resolve: ips=%v fromCache=%v lookups=%d err=%v", ips2, fromCache, lookups.Load(), err)
	}

	// forceRefresh 失效重查
	ips3, fromCache, err := cache.Resolve(ctx, "example.com", true)
	if err != nil || fromCache || !reflect.DeepEqual(ips3, []string{"1.2.3.2"}) || lookups.Load() != 2 {
		t.Fatalf("force refresh: ips=%v fromCache=%v lookups=%d err=%v", ips3, fromCache, lookups.Load(), err)
	}

	// 超过 TTL 自动失效重查
	now = now.Add(6 * time.Minute)
	ips4, fromCache, err := cache.Resolve(ctx, "example.com", false)
	if err != nil || fromCache || !reflect.DeepEqual(ips4, []string{"1.2.3.3"}) || lookups.Load() != 3 {
		t.Fatalf("expired resolve: ips=%v fromCache=%v lookups=%d err=%v", ips4, fromCache, lookups.Load(), err)
	}
}

func TestIPv4CacheSingleflightAndMaxEntries(t *testing.T) {
	var lookups atomic.Int32
	cache := NewIPv4CacheWithLookup(5*time.Minute, func(_ context.Context, host string) ([]string, error) {
		lookups.Add(1)
		time.Sleep(20 * time.Millisecond)
		return []string{"1.1.1.1"}, nil
	})
	cache.maxEntries = 2

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ips, _, err := cache.Resolve(context.Background(), "graph.microsoft.com", false)
			if err != nil || len(ips) != 1 || ips[0] != "1.1.1.1" {
				t.Errorf("concurrent resolve: ips=%v err=%v", ips, err)
			}
		}()
	}
	wg.Wait()
	if got := lookups.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced lookup, got %d", got)
	}

	_, _, _ = cache.Resolve(context.Background(), "a.example", false)
	_, _, _ = cache.Resolve(context.Background(), "b.example", false)
	cache.mu.RLock()
	size := len(cache.entries)
	cache.mu.RUnlock()
	if size > 2 {
		t.Fatalf("expected cache bounded to maxEntries=2, got %d", size)
	}
}

func TestNewHTTPClientBlocksIPv6LiteralAndRespectsRedirectFlag(t *testing.T) {
	cache := NewIPv4CacheWithLookup(5*time.Minute, func(_ context.Context, _ string) ([]string, error) {
		return []string{"127.0.0.1"}, nil
	})

	client := NewHTTPClient(cache, HTTPClientOptions{FollowRedirects: false})
	if _, err := client.Get("http://[::1]:8080/"); err == nil || !strings.Contains(err.Error(), "IPv6 literal blocked") {
		t.Fatalf("expected IPv6 literal blocked error, got %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/end", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("final"))
	}))
	defer srv.Close()

	resp, err := client.Get(srv.URL + "/start")
	if err != nil {
		t.Fatalf("GET /start: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("FollowRedirects=false expected 302, got %d", resp.StatusCode)
	}
}
