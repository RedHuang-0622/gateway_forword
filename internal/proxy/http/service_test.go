package http

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go-http-forward/internal/config"
	"go-http-forward/internal/proxy/pipe"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestServiceSmokeForwardRewriteBlockAndRateLimit(t *testing.T) {
	var upstreamBase string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			upstreamHost := mustHostFromURL(t, upstreamBase)
			if r.Host != upstreamHost {
				t.Fatalf("host=%s", r.Host)
			}
			if r.Header.Get("X-Forwarded-Host") != "public.local" {
				t.Fatalf("xfh=%s", r.Header.Get("X-Forwarded-Host"))
			}
			_, _ = io.WriteString(w, "ok")
		case "/redirect":
			http.Redirect(w, r, upstreamBase+"/ok", http.StatusFound)
		case "/limited":
			_, _ = io.WriteString(w, "limited")
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	upstreamBase = upstream.URL

	cfg := config.Defaults()
	cfg.Public.BaseURL = "http://public.local"
	cfg.Upstream.BaseURL = upstream.URL
	cfg.Gate.MaxActive = 2
	cfg.Gate.MaxWaiting = 2
	cfg.Limiter.IdleTTL = config.Duration(time.Minute)
	cfg.Policy.Default = config.RouteConfig{Name: "default", Cost: 1, Capacity: 100, RefillRate: 0}
	cfg.Policy.Routes = []config.RouteConfig{
		{Name: "block", ExactPath: "/blocked", Cost: 0, Capacity: 1, RefillRate: 0, Block: true, BlockCode: 204},
		{Name: "limited", ExactPath: "/limited", Cost: 1, Capacity: 1, RefillRate: 0},
	}

	p := pipe.NewPipeline(cfg, log.New(io.Discard, "", 0))
	svc, err := NewService(cfg, p, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	server := httptest.NewServer(svc)
	defer server.Close()
	client := hostClient("public.local")

	resp, err := client.Get(server.URL + "/ok")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "ok" {
		t.Fatalf("forward status=%d body=%q", resp.StatusCode, string(body))
	}

	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resp, err = client.Get(server.URL + "/redirect")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	gotLocation := resp.Header.Get("Location")
	if gotLocation != "http://public.local/ok" {
		t.Fatalf("location=%q", gotLocation)
	}

	resp, err = client.Get(server.URL + "/blocked")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 204 {
		t.Fatalf("block status=%d", resp.StatusCode)
	}

	resp, err = client.Get(server.URL + "/limited")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("first limited status=%d", resp.StatusCode)
	}
	resp, err = client.Get(server.URL + "/limited")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 429 {
		t.Fatalf("second limited status=%d", resp.StatusCode)
	}

	snap := svc.Counters().Snapshot()
	if snap["blocked_total"] != 1 || snap["rate_limited_total"] != 1 {
		t.Fatalf("counters=%v", snap)
	}
}

func TestServiceShutdownClosesResources(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()
	cfg := config.Defaults()
	cfg.Listen.Port = freePortForTest(t)
	cfg.Upstream.BaseURL = upstream.URL
	cfg.Public.BaseURL = "http://public.local"

	p := pipe.NewPipeline(cfg, log.New(io.Discard, "", 0))
	svc, err := NewService(cfg, p, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- svc.Start() }()
	time.Sleep(20 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := svc.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestServiceGateBuffersNewestRequestAndExpiresOlderWaiter(t *testing.T) {
	blockFirst := make(chan struct{})
	releaseFirst := make(chan struct{})
	var mu sync.Mutex
	hits := make([]string, 0, 2)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hold":
			mu.Lock()
			hits = append(hits, r.URL.Path)
			mu.Unlock()
			close(blockFirst)
			<-releaseFirst
			_, _ = io.WriteString(w, "held")
		case "/newest":
			mu.Lock()
			hits = append(hits, r.URL.Path)
			mu.Unlock()
			_, _ = io.WriteString(w, "newest")
		default:
			t.Fatalf("unexpected upstream path=%s", r.URL.Path)
		}
	}))
	defer upstream.Close()

	cfg := config.Defaults()
	cfg.Public.BaseURL = "http://public.local"
	cfg.Upstream.BaseURL = upstream.URL
	cfg.Gate.MaxActive = 1
	cfg.Gate.MaxWaiting = 2
	cfg.Gate.Wait = config.Duration(time.Second)
	cfg.Limiter.IdleTTL = config.Duration(time.Minute)
	cfg.Policy.Default = config.RouteConfig{Name: "default", Cost: 1, Capacity: 100, RefillRate: 0}

	p := pipe.NewPipeline(cfg, log.New(io.Discard, "", 0))
	svc, err := NewService(cfg, p, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	server := httptest.NewServer(svc)
	defer server.Close()

	type response struct {
		status int
		body   string
		err    error
	}

	client := hostClient("public.local")
	doGet := func(path string, ch chan<- response) {
		resp, err := client.Get(server.URL + path)
		if err != nil {
			ch <- response{err: err}
			return
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			ch <- response{err: readErr}
			return
		}
		ch <- response{status: resp.StatusCode, body: string(body)}
	}

	firstCh := make(chan response, 1)
	secondCh := make(chan response, 1)
	thirdCh := make(chan response, 1)

	go doGet("/hold", firstCh)
	<-blockFirst
	go doGet("/older", secondCh)
	time.Sleep(20 * time.Millisecond)
	go doGet("/newest", thirdCh)
	time.Sleep(20 * time.Millisecond)

	close(releaseFirst)

	first := <-firstCh
	if first.err != nil {
		t.Fatal(first.err)
	}
	if first.status != 200 || first.body != "held" {
		t.Fatalf("first status=%d body=%q", first.status, first.body)
	}

	second := <-secondCh
	if second.err != nil {
		t.Fatal(second.err)
	}
	if second.status != 409 || second.body != "Request superseded by a newer request\n" {
		t.Fatalf("older waiter status=%d body=%q", second.status, second.body)
	}

	third := <-thirdCh
	if third.err != nil {
		t.Fatal(third.err)
	}
	if third.status != 200 || third.body != "newest" {
		t.Fatalf("newest status=%d body=%q", third.status, third.body)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(hits) != 2 || hits[0] != "/hold" || hits[1] != "/newest" {
		t.Fatalf("upstream hits=%v", hits)
	}
}

func TestServiceLocalHealthReadinessAndMetricsBypassControls(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	cfg := config.Defaults()
	cfg.Public.BaseURL = "http://public.local"
	cfg.Upstream.BaseURL = upstream.URL
	cfg.Gate.MaxActive = 1
	cfg.Gate.MaxWaiting = 0
	cfg.Limiter.IdleTTL = config.Duration(time.Minute)
	cfg.Policy.Default = config.RouteConfig{Name: "default", Cost: 1, Capacity: 1, RefillRate: 0}

	p := pipe.NewPipeline(cfg, log.New(io.Discard, "", 0))
	svc, err := NewService(cfg, p, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	server := httptest.NewServer(svc)
	defer server.Close()

	for _, tc := range []struct {
		path string
		body string
	}{
		{path: "/_healthz", body: "ok\n"},
		{path: "/_readyz", body: "ready\n"},
	} {
		client := hostClient("public.local")
		resp, err := client.Get(server.URL + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || string(body) != tc.body {
			t.Fatalf("path=%s status=%d body=%q", tc.path, resp.StatusCode, string(body))
		}
	}

	for i := 0; i < 2; i++ {
		client := hostClient("public.local")
		resp, err := client.Get(server.URL + "/_healthz")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("health status=%d", resp.StatusCode)
		}
	}

	client := hostClient("public.local")
	resp, err := client.Get(server.URL + "/missing")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("missing status=%d", resp.StatusCode)
	}

	resp, err = client.Get(server.URL + "/_metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("metrics status=%d", resp.StatusCode)
	}
	text := string(body)
	if !strings.Contains(text, "go_http_forward_upstream_forwarded_total 1\n") {
		t.Fatalf("metrics body=%q", text)
	}
	if !strings.Contains(text, "go_http_forward_build_info 1\n") {
		t.Fatalf("metrics body=%q", text)
	}
	if strings.Contains(text, "rate_limited_total") {
		t.Fatalf("local metrics endpoint should bypass limiter, body=%q", text)
	}
}

func TestServiceUpstreamTimeoutReturnsBadGateway(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(120 * time.Millisecond)
		_, _ = io.WriteString(w, "late")
	}))
	defer upstream.Close()

	cfg := config.Defaults()
	cfg.Public.BaseURL = "http://public.local"
	cfg.Upstream.BaseURL = upstream.URL
	cfg.Upstream.Timeout = config.Duration(50 * time.Millisecond)
	cfg.Limiter.IdleTTL = config.Duration(time.Minute)
	cfg.Policy.Default = config.RouteConfig{Name: "default", Cost: 1, Capacity: 100, RefillRate: 0}

	p := pipe.NewPipeline(cfg, log.New(io.Discard, "", 0))
	svc, err := NewService(cfg, p, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	server := httptest.NewServer(svc)
	defer server.Close()

	client := hostClient("public.local")
	resp, err := client.Get(server.URL + "/slow")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 502 || string(body) != "Bad Gateway\n" {
		t.Fatalf("status=%d body=%q", resp.StatusCode, string(body))
	}
	snapshot := svc.Counters().Snapshot()
	if snapshot["upstream_errors_total"] != 1 {
		t.Fatalf("counters=%v", svc.Counters().Snapshot())
	}
	if snapshot["upstream_forwarded_total"] != 0 {
		t.Fatalf("failed request should not count as forwarded, counters=%v", snapshot)
	}
}

func TestNewTransportUsesConfiguredTimeout(t *testing.T) {
	timeout := 150 * time.Millisecond
	transport := newTransport(timeout)
	dialer := transport.DialContext
	if dialer == nil {
		t.Fatal("dial context should be configured")
	}
	if transport.ResponseHeaderTimeout != timeout {
		t.Fatalf("response header timeout=%s", transport.ResponseHeaderTimeout)
	}
	if transport.TLSHandshakeTimeout != timeout {
		t.Fatalf("tls handshake timeout=%s", transport.TLSHandshakeTimeout)
	}
}

func TestServiceSupportsIncomingHostMode(t *testing.T) {
	var gotHost string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	cfg := config.Defaults()
	cfg.Publics = []config.PublicNodeConfig{{Name: "edge", BaseURL: "http://public.local"}}
	cfg.Upstreams = []config.UpstreamNodeConfig{{Name: "origin", BaseURL: upstream.URL, Timeout: config.Duration(time.Second)}}
	cfg.Bindings = []config.BindingConfig{{Public: "edge", Upstream: "origin", PathPrefix: "/", HostMode: "incoming"}}
	cfg.Limiter.IdleTTL = config.Duration(time.Minute)
	cfg.Policy.Default = config.RouteConfig{Name: "default", Cost: 1, Capacity: 100, RefillRate: 0}

	p := pipe.NewPipeline(cfg, log.New(io.Discard, "", 0))
	svc, err := NewService(cfg, p, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	server := httptest.NewServer(svc)
	defer server.Close()

	client := hostClient("public.local")
	resp, err := client.Get(server.URL + "/ok")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if gotHost != "public.local" {
		t.Fatalf("host=%s", gotHost)
	}
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func freePortForTest(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	addr := listener.Addr().String()
	parsed, err := url.Parse("tcp://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func hostClient(host string) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	return &http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			req.Host = host
			return transport.RoundTrip(req)
		}),
	}
}

func mustHostFromURL(t *testing.T, raw string) string {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.Host
}

type roundTripperFunc func(req *http.Request) (*http.Response, error)

func (fn roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}
