package config

import (
	"os"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestLoadFileAndApplyFlags(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "config-*.json")
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteString(`{
		"listen":{"host":"127.0.0.1","port":18080},
		"public":{"base_url":"http://public.local"},
		"upstream":{"base_url":"http://upstream.local","timeout":1000000000},
		"gate":{"max_active":2,"max_waiting":4,"wait":2000000000},
		"limiter":{"max_buckets":8,"idle_ttl":1000000000,"key_by":["client_ip","route"]},
		"policy":{"default":{"name":"default","cost":1,"capacity":2,"refill_rate":1}}
	}`)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen.Port != 18080 {
		t.Fatalf("port=%d", cfg.Listen.Port)
	}
	cfg, err = ApplyFlags(cfg, []string{"--listen-port", "19090", "--timeout", "3s"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen.Port != 19090 || cfg.Upstream.Timeout != Duration(3*time.Second) {
		t.Fatalf("unexpected override: %+v", cfg)
	}
}

func TestApplyFlagsSupportsZeroMaxWaiting(t *testing.T) {
	cfg := Defaults()
	cfg.Gate.MaxWaiting = 4
	cfg, err := ApplyFlags(cfg, []string{"--max-waiting", "0"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Gate.MaxWaiting != 0 {
		t.Fatalf("max waiting=%d", cfg.Gate.MaxWaiting)
	}
}

func TestLoadFileSupportsTopologyFirstConfig(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "config-topology-*.json")
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteString(`{
		"listen":{"host":"127.0.0.1","port":18080},
		"publics":[{"name":"edge","base_url":"http://edge.local"}],
		"upstreams":[{"name":"origin","base_url":"http://origin.local","timeout":1000000000}],
		"bindings":[{"public":"edge","upstream":"origin","path_prefix":"/"}],
		"gate":{"max_active":2,"max_waiting":4,"wait":2000000000},
		"limiter":{"max_buckets":8,"idle_ttl":1000000000,"key_by":["client_ip","route"]},
		"policy":{"default":{"name":"default","cost":1,"capacity":2,"refill_rate":1}}
	}`)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Publics) != 1 || cfg.Publics[0].Name != "edge" {
		t.Fatalf("publics=%+v", cfg.Publics)
	}
	if len(cfg.Upstreams) != 1 || cfg.Upstreams[0].Name != "origin" {
		t.Fatalf("upstreams=%+v", cfg.Upstreams)
	}
}

func TestValidateRejectsBadConfig(t *testing.T) {
	cfg := Defaults()
	cfg.Policy.Default.Capacity = 0
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected validation error")
	}
}

func TestValidateRejectsBadPublicURLAndHostMode(t *testing.T) {
	cfg := Defaults()
	cfg.Public.BaseURL = "/relative"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected bad public URL error")
	}

	cfg = Defaults()
	cfg.Bindings = []BindingConfig{{Public: "default-public", Upstream: "default-upstream", PathPrefix: "/", HostMode: "broken"}}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected bad host mode error")
	}
}

func TestEffectiveTopologyConfigUsesExplicitNodes(t *testing.T) {
	cfg := Defaults()
	cfg.Publics = []PublicNodeConfig{{Name: "edge", BaseURL: "http://edge.local"}}
	cfg.Upstreams = []UpstreamNodeConfig{{Name: "origin", BaseURL: "http://origin.local", Timeout: Duration(time.Second)}}
	cfg.Bindings = []BindingConfig{{Public: "edge", Upstream: "origin", PathPrefix: "/api"}}

	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := cfg.EffectivePublics(); len(got) != 1 || got[0].Name != "edge" {
		t.Fatalf("publics=%+v", got)
	}
	if got := cfg.EffectiveUpstreams(); len(got) != 1 || got[0].Name != "origin" {
		t.Fatalf("upstreams=%+v", got)
	}
	if got := cfg.EffectiveBindings(); len(got) != 1 || got[0].PathPrefix != "/api" {
		t.Fatalf("bindings=%+v", got)
	}
}

func TestEffectiveTopologyConfigFallsBackToLegacyFields(t *testing.T) {
	cfg := Defaults()
	cfg.Publics = nil
	cfg.Upstreams = nil
	cfg.Bindings = nil
	cfg.Public = PublicConfig{BaseURL: "http://legacy-public.local"}
	cfg.Upstream = UpstreamConfig{BaseURL: "http://legacy-upstream.local", Timeout: Duration(2 * time.Second)}

	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	publics := cfg.EffectivePublics()
	if len(publics) != 1 || publics[0].BaseURL != "http://legacy-public.local" {
		t.Fatalf("publics=%+v", publics)
	}
	upstreams := cfg.EffectiveUpstreams()
	if len(upstreams) != 1 || upstreams[0].BaseURL != "http://legacy-upstream.local" {
		t.Fatalf("upstreams=%+v", upstreams)
	}
	bindings := cfg.EffectiveBindings()
	if len(bindings) != 1 || bindings[0].Public != "default-public" || bindings[0].Upstream != "default-upstream" {
		t.Fatalf("bindings=%+v", bindings)
	}
}
