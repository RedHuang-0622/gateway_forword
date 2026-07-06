package http

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"go-http-forward/internal/config"
)

type publicNode struct {
	Name    string
	BaseURL *url.URL
}

type upstreamNode struct {
	Name      string
	BaseURL   *url.URL
	Timeout   time.Duration
	Transport *transportBundle
}

type transportBundle struct {
	*http.Transport
	Timeout time.Duration
}

type binding struct {
	Public     string
	Upstream   string
	PathPrefix string
	HostMode   string
}

type topology struct {
	publics            map[string]*publicNode
	upstreams          map[string]*upstreamNode
	byPublic           map[string][]binding
	byUpstream         map[string][]binding
	publicNameByHost   map[string]string
	defaultPublicName  string
	defaultBindingPath string
}

func newTopology(cfg config.Config) (*topology, error) {
	t := &topology{
		publics:            make(map[string]*publicNode),
		upstreams:          make(map[string]*upstreamNode),
		byPublic:           make(map[string][]binding),
		byUpstream:         make(map[string][]binding),
		publicNameByHost:   make(map[string]string),
		defaultBindingPath: "/",
	}
	publics, err := newPublicFactory(cfg.EffectivePublics())
	if err != nil {
		return nil, err
	}
	for name, node := range publics {
		t.publics[name] = node
		host := normalizeHost(node.BaseURL.Host)
		if _, exists := t.publicNameByHost[host]; !exists {
			t.publicNameByHost[host] = name
		}
		if t.defaultPublicName == "" {
			t.defaultPublicName = name
		}
	}
	upstreams, err := newUpstreamFactory(cfg.EffectiveUpstreams())
	if err != nil {
		return nil, err
	}
	for name, node := range upstreams {
		t.upstreams[name] = node
	}
	for _, raw := range cfg.EffectiveBindings() {
		item := binding{
			Public:     raw.Public,
			Upstream:   raw.Upstream,
			PathPrefix: normalizePathPrefix(raw.PathPrefix),
			HostMode:   normalizeHostMode(raw.HostMode),
		}
		t.byPublic[item.Public] = append(t.byPublic[item.Public], item)
		t.byUpstream[item.Upstream] = append(t.byUpstream[item.Upstream], item)
	}
	for name := range t.byPublic {
		sort.Slice(t.byPublic[name], func(i, j int) bool {
			return len(t.byPublic[name][i].PathPrefix) > len(t.byPublic[name][j].PathPrefix)
		})
	}
	return t, nil
}

func newPublicFactory(values []config.PublicNodeConfig) (map[string]*publicNode, error) {
	out := make(map[string]*publicNode, len(values))
	for _, item := range values {
		parsed, err := url.Parse(item.BaseURL)
		if err != nil {
			return nil, fmt.Errorf("parse public node %q: %w", item.Name, err)
		}
		out[item.Name] = &publicNode{Name: item.Name, BaseURL: parsed}
	}
	return out, nil
}

func newUpstreamFactory(values []config.UpstreamNodeConfig) (map[string]*upstreamNode, error) {
	out := make(map[string]*upstreamNode, len(values))
	for _, item := range values {
		parsed, err := url.Parse(item.BaseURL)
		if err != nil {
			return nil, fmt.Errorf("parse upstream node %q: %w", item.Name, err)
		}
		out[item.Name] = &upstreamNode{
			Name:      item.Name,
			BaseURL:   parsed,
			Timeout:   time.Duration(item.Timeout),
			Transport: newTransport(time.Duration(item.Timeout)),
		}
	}
	return out, nil
}

func newTransport(timeout time.Duration) *transportBundle {
	return &transportBundle{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   timeout,
			ExpectContinueTimeout: time.Second,
			ResponseHeaderTimeout: timeout,
		},
		Timeout: timeout,
	}
}

func (t *topology) resolve(routingHost string, path string) (*publicNode, *upstreamNode, binding, bool) {
	publicName := t.publicNameByHost[normalizeHost(routingHost)]
	public := t.publics[publicName]
	if public == nil {
		return nil, nil, binding{}, false
	}
	bindings := t.byPublic[publicName]
	for _, item := range bindings {
		if matchesPathPrefix(path, item.PathPrefix) {
			upstream := t.upstreams[item.Upstream]
			if upstream == nil {
				return nil, nil, binding{}, false
			}
			return public, upstream, item, true
		}
	}
	return nil, nil, binding{}, false
}

func normalizePathPrefix(value string) string {
	if value == "" {
		return "/"
	}
	if !strings.HasPrefix(value, "/") {
		return "/" + value
	}
	return value
}

func normalizeHost(value string) string {
	host, port, err := net.SplitHostPort(value)
	if err == nil {
		if port == "80" || port == "443" {
			return strings.ToLower(host)
		}
		return strings.ToLower(net.JoinHostPort(host, port))
	}
	return strings.ToLower(value)
}

func normalizeHostMode(value string) string {
	if value == "" {
		return "upstream"
	}
	return value
}

// closeIdleConnections closes idle connections for all upstream transports.
func (t *topology) closeIdleConnections() {
	for _, upstream := range t.upstreams {
		if upstream.Transport != nil {
			upstream.Transport.CloseIdleConnections()
		}
	}
}

// publicMetrics returns Prometheus-style metric lines describing each upstream node.
func (t *topology) publicMetrics() []string {
	lines := make([]string, 0, len(t.upstreams))
	names := make([]string, 0, len(t.upstreams))
	for name := range t.upstreams {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		u := t.upstreams[name]
		lines = append(lines, fmt.Sprintf(
			"go_http_upstream_info{name=%q,base_url=%q,timeout=%q} 1\n",
			u.Name, u.BaseURL.String(), u.Timeout.String(),
		))
	}
	return lines
}

func matchesPathPrefix(path string, prefix string) bool {
	if prefix == "/" {
		return true
	}
	if path == prefix {
		return true
	}
	return strings.HasPrefix(path, prefix+"/")
}
