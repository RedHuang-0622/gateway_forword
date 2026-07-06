package pipe

import (
	"context"
	"log"
	"sync"
	"testing"
	"time"

	"go-http-forward/internal/config"
	"go-http-forward/internal/policy"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// newTestConfig returns a minimal valid config usable by most tests.
func newTestConfig() config.Config {
	return config.Config{
		Limiter: config.LimiterConfig{
			MaxBuckets: 100,
			IdleTTL:    config.Duration(5 * time.Minute),
			KeyBy:      []string{"route"},
		},
		Policy: config.PolicyConfig{
			Default: config.RouteConfig{
				Name:       "default",
				Cost:       1,
				Capacity:   100,
				RefillRate: 10,
			},
		},
	}
}

func TestBlockedRoute(t *testing.T) {
	cfg := newTestConfig()
	cfg.Policy.Routes = []config.RouteConfig{
		{
			Name:       "blocked-api",
			PathPrefix: "/admin",
			Block:      true,
			BlockCode:  403,
			BlockBody:  "Forbidden\n",
			Cost:       1,
			Capacity:   100,
			RefillRate: 10,
		},
	}

	p := NewPipeline(cfg, log.Default())
	defer p.Close()

	d := p.Handle(context.Background(), policy.RequestInfo{
		Method: "GET",
		Path:   "/admin/users",
	})

	if d.Action != "block" {
		t.Errorf("expected Action=%q, got %q", "block", d.Action)
	}
	if d.StatusCode != 403 {
		t.Errorf("expected StatusCode=%d, got %d", 403, d.StatusCode)
	}
	if d.Body != "Forbidden\n" {
		t.Errorf("expected Body=%q, got %q", "Forbidden\n", d.Body)
	}
	if d.RouteName != "blocked-api" {
		t.Errorf("expected RouteName=%q, got %q", "blocked-api", d.RouteName)
	}
}

func TestRateLimited(t *testing.T) {
	cfg := newTestConfig()
	cfg.Policy.Default.Capacity = 1
	cfg.Policy.Default.RefillRate = 0
	cfg.Policy.Default.Cost = 1

	p := NewPipeline(cfg, log.Default())
	defer p.Close()

	d1 := p.Handle(context.Background(), policy.RequestInfo{
		Method: "GET",
		Path:   "/resource",
	})
	if d1.Action != "allow" {
		t.Fatalf("first request: expected Action=%q, got %q", "allow", d1.Action)
	}

	d2 := p.Handle(context.Background(), policy.RequestInfo{
		Method: "GET",
		Path:   "/resource",
	})
	if d2.Action != "rate_limit" {
		t.Errorf("second request: expected Action=%q, got %q", "rate_limit", d2.Action)
	}
	if d2.StatusCode != 429 {
		t.Errorf("expected StatusCode=%d, got %d", 429, d2.StatusCode)
	}
	if d2.Body != "Too Many Requests\n" {
		t.Errorf("expected Body=%q, got %q", "Too Many Requests\n", d2.Body)
	}
}

func TestAllow(t *testing.T) {
	cfg := newTestConfig()
	cfg.Policy.Default.Capacity = 100
	cfg.Policy.Default.RefillRate = 10
	cfg.Policy.Default.Cost = 1

	p := NewPipeline(cfg, log.Default())
	defer p.Close()

	d := p.Handle(context.Background(), policy.RequestInfo{
		Method: "GET",
		Path:   "/allow",
	})
	if d.Action != "allow" {
		t.Errorf("expected Action=%q, got %q", "allow", d.Action)
	}
	if d.RouteName != "default" {
		t.Errorf("expected RouteName=%q, got %q", "default", d.RouteName)
	}
}

func TestRouteClassification(t *testing.T) {
	cfg := newTestConfig()
	cfg.Policy.Routes = []config.RouteConfig{
		{
			Name:       "api-route",
			PathPrefix: "/api",
			Cost:       1,
			Capacity:   100,
			RefillRate: 10,
		},
		{
			Name:       "health-check",
			ExactPath:  "/health",
			Cost:       1,
			Capacity:   100,
			RefillRate: 10,
		},
		{
			Name:       "image-route",
			Extensions: []string{"jpg", "png"},
			Cost:       1,
			Capacity:   100,
			RefillRate: 10,
		},
	}

	p := NewPipeline(cfg, log.Default())
	defer p.Close()

	tests := []struct {
		name     string
		info     policy.RequestInfo
		wantName string
		wantAct  string
	}{
		{
			name:     "path_prefix matches /api",
			info:     policy.RequestInfo{Method: "GET", Path: "/api/users"},
			wantName: "api-route",
			wantAct:  "allow",
		},
		{
			name:     "exact_path matches /health",
			info:     policy.RequestInfo{Method: "GET", Path: "/health"},
			wantName: "health-check",
			wantAct:  "allow",
		},
		{
			name:     "extension matches .jpg",
			info:     policy.RequestInfo{Method: "GET", Path: "/photo.jpg"},
			wantName: "image-route",
			wantAct:  "allow",
		},
		{
			name:     "extension matches .png",
			info:     policy.RequestInfo{Method: "GET", Path: "/img/logo.png"},
			wantName: "image-route",
			wantAct:  "allow",
		},
		{
			name:     "default fallback for unknown path",
			info:     policy.RequestInfo{Method: "GET", Path: "/unknown/path"},
			wantName: "default",
			wantAct:  "allow",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := p.Handle(context.Background(), tt.info)
			if d.RouteName != tt.wantName {
				t.Errorf("expected RouteName=%q, got %q", tt.wantName, d.RouteName)
			}
			if d.Action != tt.wantAct {
				t.Errorf("expected Action=%q, got %q", tt.wantAct, d.Action)
			}
		})
	}
}

func TestConcurrentHandle(t *testing.T) {
	cfg := newTestConfig()
	cfg.Policy.Default.Capacity = 64
	cfg.Policy.Default.RefillRate = 0
	cfg.Policy.Default.Cost = 1

	p := NewPipeline(cfg, log.Default())
	defer p.Close()

	const goroutines = 32
	var wg sync.WaitGroup
	wg.Add(goroutines)

	for i := range goroutines {
		go func(id int) {
			defer wg.Done()
			info := policy.RequestInfo{
				Method: "GET",
				Path:   "/concurrent",
			}
			_ = p.Handle(context.Background(), info)
		}(i)
	}

	wg.Wait()
}

func TestCounters(t *testing.T) {
	cfg := newTestConfig()
	p := NewPipeline(cfg, log.Default())
	defer p.Close()

	c := p.Counters()
	if c == nil {
		t.Fatal("Counters() returned nil")
	}

	// Verify the returned counter is functional.
	got := c.Increment("test", 1)
	if got != 1 {
		t.Errorf("expected counter value 1, got %d", got)
	}
	snap := c.Snapshot()
	if snap["test"] != 1 {
		t.Errorf("expected snapshot[test]=1, got %d", snap["test"])
	}
}

func TestClose(t *testing.T) {
	cfg := newTestConfig()
	cfg.Policy.Default.Capacity = 100
	cfg.Policy.Default.RefillRate = 10
	cfg.Policy.Default.Cost = 1

	p := NewPipeline(cfg, log.Default())
	p.Close()

	d := p.Handle(context.Background(), policy.RequestInfo{
		Method: "GET",
		Path:   "/after-close",
	})
	if d.Action != "rate_limit" {
		t.Errorf("after close: expected Action=%q, got %q", "rate_limit", d.Action)
	}
	if d.StatusCode != 429 {
		t.Errorf("after close: expected StatusCode=%d, got %d", 429, d.StatusCode)
	}
}
