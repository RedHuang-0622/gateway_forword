// Package config loads and validates reverse proxy configuration.
package config

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"time"
)

// Config contains all runtime settings required to construct the proxy.
type Config struct {
	Listen    ListenConfig         `json:"listen"`
	Public    PublicConfig         `json:"public"`
	Publics   []PublicNodeConfig   `json:"publics"`
	Upstream  UpstreamConfig       `json:"upstream"`
	Upstreams []UpstreamNodeConfig `json:"upstreams"`
	Bindings  []BindingConfig      `json:"bindings"`
	Gate      GateConfig           `json:"gate"`
	Limiter   LimiterConfig        `json:"limiter"`
	Policy    PolicyConfig         `json:"policy"`
	Logging   LoggingConfig        `json:"logging"`
}

// ListenConfig defines the local HTTP listener.
type ListenConfig struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

// PublicConfig defines the externally visible base URL used for forwarding metadata.
type PublicConfig struct {
	BaseURL string `json:"base_url"`
}

// PublicNodeConfig defines one externally visible listener identity.
type PublicNodeConfig struct {
	Name    string `json:"name"`
	BaseURL string `json:"base_url"`
}

// Duration is a time.Duration that marshals as a Go duration string ("30s", "5m").
type Duration time.Duration

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// UnmarshalJSON implements json.Unmarshaler.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		// Fallback: try nanosecond integer for backward compatibility.
		var ns int64
		if err2 := json.Unmarshal(b, &ns); err2 != nil {
			return fmt.Errorf("duration: %w", err)
		}
		*d = Duration(ns)
		return nil
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("duration %q: %w", s, err)
	}
	*d = Duration(parsed)
	return nil
}

// UpstreamConfig defines the upstream HTTP service and request timeout.
type UpstreamConfig struct {
	BaseURL string   `json:"base_url"`
	Timeout Duration `json:"timeout"`
}

// UpstreamNodeConfig defines one routable upstream target.
type UpstreamNodeConfig struct {
	Name    string   `json:"name"`
	BaseURL string   `json:"base_url"`
	Timeout Duration `json:"timeout"`
}

// BindingConfig links one public node to one upstream node, optionally by path prefix.
type BindingConfig struct {
	Public     string `json:"public"`
	Upstream   string `json:"upstream"`
	PathPrefix string `json:"path_prefix"`
	HostMode   string `json:"host_mode"`
}

// GateConfig defines active and waiting request limits.
type GateConfig struct {
	MaxActive  int      `json:"max_active"`
	MaxWaiting int      `json:"max_waiting"`
	Wait       Duration `json:"wait"`
}

// LimiterConfig defines token bucket lifecycle and key behavior.
type LimiterConfig struct {
	MaxBuckets int      `json:"max_buckets"`
	IdleTTL    Duration `json:"idle_ttl"`
	KeyBy      []string `json:"key_by"`
}

// PolicyConfig defines route matching and default route behavior.
type PolicyConfig struct {
	Default RouteConfig   `json:"default"`
	Routes  []RouteConfig `json:"routes"`
}

// RouteConfig defines one route classification and its rate/block behavior.
type RouteConfig struct {
	Name       string   `json:"name"`
	Methods    []string `json:"methods"`
	ExactPath  string   `json:"exact_path"`
	PathPrefix string   `json:"path_prefix"`
	PathRegex  string   `json:"path_regex"`
	Extensions []string `json:"extensions"`
	Cost       float64  `json:"cost"`
	Capacity   float64  `json:"capacity"`
	RefillRate float64  `json:"refill_rate"`
	Block      bool     `json:"block"`
	BlockCode  int      `json:"block_code"`
	BlockBody  string   `json:"block_body"`
}

// LoggingConfig defines basic logging output behavior.
type LoggingConfig struct {
	File      string `json:"file"`
	Directory string `json:"directory"`
}

// Defaults returns a complete production-safe default configuration.
func Defaults() Config {
	return Config{
		Listen: ListenConfig{Host: "127.0.0.1", Port: 8080},
		Public: PublicConfig{BaseURL: "http://127.0.0.1:8080"},
		Upstream: UpstreamConfig{
			BaseURL: "http://127.0.0.1:8081",
			Timeout: Duration(30 * time.Second),
		},
		Gate: GateConfig{
			MaxActive:  64,
			MaxWaiting: 256,
			Wait:       Duration(5 * time.Second),
		},
		Limiter: LimiterConfig{
			MaxBuckets: 4096,
			IdleTTL:    Duration(5 * time.Minute),
			KeyBy:      []string{"client_ip", "route"},
		},
		Policy: PolicyConfig{
			Default: RouteConfig{
				Name:       "default",
				Cost:       1,
				Capacity:   20,
				RefillRate: 3,
			},
		},
	}
}

// LoadFile reads a JSON configuration file and overlays it on top of defaults.
func LoadFile(path string) (Config, error) {
	cfg := Defaults()
	if path == "" {
		return cfg, cfg.Validate()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("decode config: %w", err)
	}
	return cfg, cfg.Validate()
}

// ApplyFlags overlays CLI flag values on the supplied configuration.
func ApplyFlags(cfg Config, args []string) (Config, error) {
	fs := flag.NewFlagSet("proxy", flag.ContinueOnError)
	listenHost := fs.String("listen-host", "", "listen host")
	listenPort := fs.Int("listen-port", 0, "listen port")
	publicBase := fs.String("public-base-url", "", "public base URL")
	upstreamBase := fs.String("upstream-base-url", "", "upstream base URL")
	timeout := fs.Duration("timeout", 0, "upstream timeout")
	maxActive := fs.Int("max-active", 0, "maximum active requests")
	maxWaiting := fs.Int("max-waiting", 0, "maximum waiting requests")
	wait := fs.Duration("wait-timeout", 0, "request gate wait timeout")
	logFile := fs.String("log-file", "", "log file path")
	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	if *listenHost != "" {
		cfg.Listen.Host = *listenHost
	}
	if *listenPort != 0 {
		cfg.Listen.Port = *listenPort
	}
	if *publicBase != "" {
		cfg.Public.BaseURL = *publicBase
		if len(cfg.Publics) == 1 {
			cfg.Publics[0].BaseURL = *publicBase
		}
	}
	if *upstreamBase != "" {
		cfg.Upstream.BaseURL = *upstreamBase
		if len(cfg.Upstreams) == 1 {
			cfg.Upstreams[0].BaseURL = *upstreamBase
		}
	}
	if *timeout != 0 {
		cfg.Upstream.Timeout = Duration(*timeout)
		if len(cfg.Upstreams) == 1 {
			cfg.Upstreams[0].Timeout = Duration(*timeout)
		}
	}
	if fs.Lookup("max-active").Value.String() != "0" || flagProvided(args, "max-active") {
		cfg.Gate.MaxActive = *maxActive
	}
	if flagProvided(args, "max-waiting") {
		cfg.Gate.MaxWaiting = *maxWaiting
	}
	if *wait != 0 {
		cfg.Gate.Wait = Duration(*wait)
	}
	if *logFile != "" {
		cfg.Logging.File = *logFile
	}
	return cfg, cfg.Validate()
}

// Validate checks semantic correctness before runtime components are built.
func (c Config) Validate() error {
	if c.Listen.Port <= 0 || c.Listen.Port > 65535 {
		return errors.New("listen port must be between 1 and 65535")
	}
	if c.Gate.MaxActive <= 0 {
		return errors.New("gate max active must be positive")
	}
	if c.Gate.MaxWaiting < 0 {
		return errors.New("gate max waiting cannot be negative")
	}
	if c.Gate.Wait <= 0 {
		return errors.New("gate wait timeout must be positive")
	}
	if c.Limiter.MaxBuckets <= 0 {
		return errors.New("limiter max buckets must be positive")
	}
	if c.Limiter.IdleTTL <= 0 {
		return errors.New("limiter idle ttl must be positive")
	}
	if err := validateRoute(c.Policy.Default); err != nil {
		return fmt.Errorf("default route: %w", err)
	}
	for _, route := range c.Policy.Routes {
		if err := validateRoute(route); err != nil {
			return fmt.Errorf("route %q: %w", route.Name, err)
		}
	}
	publics := c.EffectivePublics()
	if len(publics) == 0 {
		return errors.New("at least one public node is required")
	}
	seenPublics := make(map[string]struct{}, len(publics))
	for _, public := range publics {
		if public.Name == "" {
			return errors.New("public node name is required")
		}
		if _, exists := seenPublics[public.Name]; exists {
			return fmt.Errorf("duplicate public node %q", public.Name)
		}
		seenPublics[public.Name] = struct{}{}
		if parsed, err := url.Parse(public.BaseURL); err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return fmt.Errorf("public node %q base URL must include scheme and host", public.Name)
		}
	}
	upstreams := c.EffectiveUpstreams()
	if len(upstreams) == 0 {
		return errors.New("at least one upstream node is required")
	}
	seenUpstreams := make(map[string]struct{}, len(upstreams))
	for _, upstream := range upstreams {
		if upstream.Name == "" {
			return errors.New("upstream node name is required")
		}
		if _, exists := seenUpstreams[upstream.Name]; exists {
			return fmt.Errorf("duplicate upstream node %q", upstream.Name)
		}
		seenUpstreams[upstream.Name] = struct{}{}
		if parsed, err := url.Parse(upstream.BaseURL); err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return fmt.Errorf("upstream node %q base URL must include scheme and host", upstream.Name)
		}
		if upstream.Timeout <= 0 {
			return fmt.Errorf("upstream node %q timeout must be positive", upstream.Name)
		}
	}
	bindings := c.EffectiveBindings()
	if len(bindings) == 0 {
		return errors.New("at least one binding is required")
	}
	for _, binding := range bindings {
		if binding.Public == "" || binding.Upstream == "" {
			return errors.New("bindings require public and upstream names")
		}
		if binding.HostMode != "" && binding.HostMode != "upstream" && binding.HostMode != "incoming" && binding.HostMode != "public" {
			return fmt.Errorf("binding host mode %q must be one of upstream, incoming, public", binding.HostMode)
		}
		if _, ok := seenPublics[binding.Public]; !ok {
			return fmt.Errorf("binding references unknown public node %q", binding.Public)
		}
		if _, ok := seenUpstreams[binding.Upstream]; !ok {
			return fmt.Errorf("binding references unknown upstream node %q", binding.Upstream)
		}
	}
	return nil
}

// Address returns the listen address in host:port form.
func (c Config) Address() string {
	return fmt.Sprintf("%s:%d", c.Listen.Host, c.Listen.Port)
}

func validateRoute(route RouteConfig) error {
	if route.Name == "" {
		return errors.New("name is required")
	}
	if route.Cost < 0 {
		return errors.New("cost cannot be negative")
	}
	if route.Capacity <= 0 {
		return errors.New("capacity must be positive")
	}
	if route.RefillRate < 0 {
		return errors.New("refill rate cannot be negative")
	}
	if route.Block && route.BlockCode == 0 {
		return errors.New("blocked routes require block code")
	}
	return nil
}

// EffectivePublics returns configured public nodes or a legacy-compatible default.
func (c Config) EffectivePublics() []PublicNodeConfig {
	if len(c.Publics) > 0 {
		return append([]PublicNodeConfig(nil), c.Publics...)
	}
	return []PublicNodeConfig{{
		Name:    "default-public",
		BaseURL: c.Public.BaseURL,
	}}
}

// EffectiveUpstreams returns configured upstream nodes or a legacy-compatible default.
func (c Config) EffectiveUpstreams() []UpstreamNodeConfig {
	if len(c.Upstreams) > 0 {
		return append([]UpstreamNodeConfig(nil), c.Upstreams...)
	}
	return []UpstreamNodeConfig{{
		Name:    "default-upstream",
		BaseURL: c.Upstream.BaseURL,
		Timeout: c.Upstream.Timeout,
	}}
}

// EffectiveBindings returns configured bindings or a legacy-compatible default.
func (c Config) EffectiveBindings() []BindingConfig {
	if len(c.Bindings) > 0 {
		out := append([]BindingConfig(nil), c.Bindings...)
		for i := range out {
			if out[i].PathPrefix == "" {
				out[i].PathPrefix = "/"
			}
		}
		return out
	}
	return []BindingConfig{{
		Public:     "default-public",
		Upstream:   "default-upstream",
		PathPrefix: "/",
		HostMode:   "upstream",
	}}
}

func flagProvided(args []string, name string) bool {
	short := "--" + name
	prefix := short + "="
	for _, arg := range args {
		if arg == short || len(arg) > len(prefix) && arg[:len(prefix)] == prefix {
			return true
		}
	}
	return false
}
