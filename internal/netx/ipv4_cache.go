package netx

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	DefaultTTL        = 5 * time.Minute
	defaultMaxEntries = 256
	defaultLookupTO   = 5 * time.Second
	defaultDialTO     = 15 * time.Second
)

type cacheEntry struct {
	ips       []string
	expiresAt time.Time
}

// LookupFunc 便于单元测试注入 stub，默认使用纯 Go IPv4 解析器。
type LookupFunc func(ctx context.Context, host string) ([]string, error)

type IPv4Cache struct {
	ttl        time.Duration
	maxEntries int
	lookup     LookupFunc
	now        func() time.Time

	mu      sync.RWMutex
	entries map[string]cacheEntry
	sf      singleflight.Group
}

func NewIPv4Cache(ttl time.Duration) *IPv4Cache {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	resolver := &net.Resolver{PreferGo: true}
	return NewIPv4CacheWithLookup(ttl, func(ctx context.Context, host string) ([]string, error) {
		ips, err := resolver.LookupIP(ctx, "ip4", host) // 严格仅发 A 记录查询
		if err != nil {
			return nil, err
		}
		out := make([]string, 0, len(ips))
		for _, ip := range ips {
			if v4 := ip.To4(); v4 != nil {
				out = append(out, v4.String())
			}
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("no IPv4 A record for %s", host)
		}
		return out, nil
	})
}

func NewIPv4CacheWithLookup(ttl time.Duration, lookup LookupFunc) *IPv4Cache {
	return &IPv4Cache{
		ttl:        ttl,
		maxEntries: defaultMaxEntries,
		lookup:     lookup,
		now:        time.Now,
		entries:    make(map[string]cacheEntry),
	}
}

func (c *IPv4Cache) Resolve(ctx context.Context, host string, forceRefresh bool) ([]string, bool, error) {
	key := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if key == "" {
		return nil, false, errors.New("empty hostname")
	}

	if !forceRefresh {
		c.mu.RLock()
		entry, ok := c.entries[key]
		c.mu.RUnlock()
		if ok && c.now().Before(entry.expiresAt) {
			return append([]string(nil), entry.ips...), true, nil
		}
	} else {
		c.Invalidate(key)
	}

	// 独立超时避免单个调用方 cancel 拖垮同航班的其他请求
	ch := c.sf.DoChan(key, func() (any, error) {
		lookupCtx, cancel := context.WithTimeout(context.Background(), defaultLookupTO)
		defer cancel()
		ips, err := c.lookup(lookupCtx, key)
		if err != nil {
			return nil, err
		}
		c.store(key, ips)
		return ips, nil
	})

	select {
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, false, res.Err
		}
		return append([]string(nil), res.Val.([]string)...), false, nil
	}
}

func (c *IPv4Cache) Invalidate(host string) {
	key := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	c.mu.Lock()
	delete(c.entries, key)
	c.mu.Unlock()
}

func (c *IPv4Cache) store(key string, ips []string) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= c.maxEntries {
		for k, v := range c.entries {
			if !now.Before(v.expiresAt) {
				delete(c.entries, k)
			}
		}
		// 仍超限时直接清空最简策略（本服务常驻域名通常 < 10 个）
		if len(c.entries) >= c.maxEntries {
			clear(c.entries)
		}
	}
	c.entries[key] = cacheEntry{
		ips:       append([]string(nil), ips...),
		expiresAt: now.Add(c.ttl),
	}
}

type HTTPClientOptions struct {
	Timeout         time.Duration
	FollowRedirects bool
}

func NewHTTPClient(cache *IPv4Cache, opts HTTPClientOptions) *http.Client {
	dialer := &net.Dialer{
		Timeout:       defaultDialTO,
		KeepAlive:     30 * time.Second,
		FallbackDelay: -1, // 禁用双栈 Happy Eyeballs 竞速
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ForceAttemptHTTP2 = true
	transport.Proxy = http.ProxyFromEnvironment
	transport.DialContext = func(ctx context.Context, _ string, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		// 已是 IP 字面量时直接校验并拨号，不入缓存
		if ip := net.ParseIP(host); ip != nil {
			v4 := ip.To4()
			if v4 == nil {
				return nil, fmt.Errorf("IPv6 literal blocked by IPv4-only policy: %s", host)
			}
			return dialer.DialContext(ctx, "tcp4", net.JoinHostPort(v4.String(), port))
		}

		dialIPs := func(ips []string) (net.Conn, error) {
			var lastErr error
			for _, ip := range ips {
				conn, err := dialer.DialContext(ctx, "tcp4", net.JoinHostPort(ip, port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		}

		ips, fromCache, err := cache.Resolve(ctx, host, false)
		if err != nil {
			return nil, err
		}
		conn, err := dialIPs(ips)
		if err == nil || !fromCache || ctx.Err() != nil {
			return conn, err
		}

		// 若缓存 IP 建连失败，失效缓存并强制重查一次
		freshIPs, _, refreshErr := cache.Resolve(ctx, host, true)
		if refreshErr != nil {
			return nil, err
		}
		return dialIPs(freshIPs)
	}

	timeout := opts.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}
	if !opts.FollowRedirects {
		client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	return client
}
