package http

import (
	"testing"
	"time"

	"go-http-forward/internal/config"
)

func TestTopologyResolveByHostAndLongestPathPrefix(t *testing.T) {
	cfg := config.Defaults()
	cfg.Publics = []config.PublicNodeConfig{
		{Name: "public-a", BaseURL: "http://a.local"},
		{Name: "public-b", BaseURL: "http://b.local"},
	}
	cfg.Upstreams = []config.UpstreamNodeConfig{
		{Name: "api", BaseURL: "http://127.0.0.1:18081", Timeout: config.Duration(2 * time.Second)},
		{Name: "web", BaseURL: "http://127.0.0.1:18082", Timeout: config.Duration(3 * time.Second)},
	}
	cfg.Bindings = []config.BindingConfig{
		{Public: "public-a", Upstream: "web", PathPrefix: "/"},
		{Public: "public-a", Upstream: "api", PathPrefix: "/api"},
		{Public: "public-b", Upstream: "web", PathPrefix: "/"},
	}

	topology, err := newTopology(cfg)
	if err != nil {
		t.Fatal(err)
	}

	public, upstream, selectedBinding, ok := topology.resolve("a.local", "/api/v1/users")
	if !ok {
		t.Fatal("expected binding")
	}
	if public.Name != "public-a" || upstream.Name != "api" || selectedBinding.PathPrefix != "/api" {
		t.Fatalf("resolved public=%s upstream=%s binding=%+v", public.Name, upstream.Name, selectedBinding)
	}

	public, upstream, selectedBinding, ok = topology.resolve("b.local", "/any")
	if !ok {
		t.Fatal("expected binding")
	}
	if public.Name != "public-b" || upstream.Name != "web" || selectedBinding.PathPrefix != "/" {
		t.Fatalf("resolved public=%s upstream=%s binding=%+v", public.Name, upstream.Name, selectedBinding)
	}
}

func TestTopologyResolveRejectsUnknownHostAndPrefixLookalikes(t *testing.T) {
	cfg := config.Defaults()
	cfg.Publics = []config.PublicNodeConfig{
		{Name: "public-a", BaseURL: "http://a.local"},
	}
	cfg.Upstreams = []config.UpstreamNodeConfig{
		{Name: "api", BaseURL: "http://127.0.0.1:18081", Timeout: config.Duration(2 * time.Second)},
	}
	cfg.Bindings = []config.BindingConfig{
		{Public: "public-a", Upstream: "api", PathPrefix: "/api"},
	}

	topology, err := newTopology(cfg)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, _, ok := topology.resolve("unknown.local", "/api"); ok {
		t.Fatal("unexpected fallback for unknown host")
	}
	if _, _, _, ok := topology.resolve("a.local", "/api2"); ok {
		t.Fatal("prefix lookalike should not match")
	}
	if _, _, _, ok := topology.resolve("a.local:80", "/api"); !ok {
		t.Fatal("default port host should match")
	}
}
