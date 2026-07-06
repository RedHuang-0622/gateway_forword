package http

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"go-http-forward/internal/config"
	"go-http-forward/internal/gate"
	"go-http-forward/internal/metrics"
	"go-http-forward/internal/policy"
	"go-http-forward/internal/proxy/pipe"
)

// Service wires the policy pipeline with the HTTP reverse proxy.
type Service struct {
	pipe      *pipe.Pipeline
	forwarder *httpForwarder
	server    *http.Server
	gate      gate.Gate
	logger    *log.Logger
	latency   *metrics.LatencyTracker
}

// NewService constructs the HTTP service: topology, forwarder, HTTP server,
// and ReverseProxy template (ErrorHandler + BufferPool).
func NewService(cfg config.Config, p *pipe.Pipeline, logger *log.Logger) (*Service, error) {
	top, err := newTopology(cfg)
	if err != nil {
		return nil, fmt.Errorf("http: new topology: %w", err)
	}

	f := newForwarder(top)

	if logger == nil {
		logger = log.Default()
	}

	latency := metrics.NewLatencyTracker()

	s := &Service{
		pipe:      p,
		forwarder: f,
		gate:      gate.NewLifoGate(cfg.Gate.MaxActive, cfg.Gate.MaxWaiting, time.Duration(cfg.Gate.Wait)),
		logger:    logger,
		latency:   latency,
	}

	// Attach error handler to the forwarder's ReverseProxy template.
	counters := p.Counters()
	f.rp.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		counters.Increment("upstream_errors_total", 1)
		logger.Printf("proxy upstream error method=%s path=%s err=%v", r.Method, r.URL.Path, err)
		writeLocal(w, r, http.StatusBadGateway, "Bad Gateway\n")
	}

	s.server = &http.Server{
		Addr:              cfg.Address(),
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      maxUpstreamTimeout(cfg) + 5*time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return s, nil
}

// ServeHTTP applies serve-local checks, then runs the pipeline (classify,
// rate-limit, gate-admit) and either rejects the request or forwards it.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.serveLocal(w, r) {
		return
	}
	start := time.Now()
	info := extractInfo(r)
	decision := s.pipe.Handle(r.Context(), info)

	switch decision.Action {
	case "block":
		s.pipe.Counters().Increment("blocked_total", 1)
		writeLocal(w, r, decision.StatusCode, decision.Body)
		s.logger.Printf("outcome=blocked method=%s path=%s client_ip=%s route=%s status=%d latency=%s",
			r.Method, r.URL.Path, info.ClientIP, decision.RouteName, decision.StatusCode, time.Since(start))

	case "rate_limit":
		s.pipe.Counters().Increment("rate_limited_total", 1)
		w.Header().Set("Retry-After", "1")
		writeLocal(w, r, decision.StatusCode, decision.Body)
		s.logger.Printf("outcome=rate_limited method=%s path=%s client_ip=%s route=%s tokens_left=%.1f reason=%s latency=%s",
			r.Method, r.URL.Path, info.ClientIP, decision.RouteName, decision.TokensLeft, decision.RateReason, time.Since(start))

	case "allow":
		ticket := s.gate.Enter(r.Context())
		if ticket.Rejected() {
			s.pipe.Counters().Increment("gate_rejected_total", 1)
			status, body := gateRejectionResponse(ticket.State)
			writeLocal(w, r, status, body)
			s.logger.Printf("outcome=gate_rejected method=%s path=%s client_ip=%s route=%s gate_state=%s latency=%s",
				r.Method, r.URL.Path, info.ClientIP, decision.RouteName, string(ticket.State), time.Since(start))
			return
		}
		defer s.gate.Leave(ticket)
		s.forwarder.forward(w, r, start, s.pipe.Counters(), s.logger, s.latency)

	default:
		writeLocal(w, r, http.StatusInternalServerError, "Unknown decision action\n")
		s.logger.Printf("outcome=unknown_action method=%s path=%s action=%s",
			r.Method, r.URL.Path, decision.Action)
	}
}

// Counters returns the metrics counters instance.
func (s *Service) Counters() *metrics.Counters {
	return s.pipe.Counters()
}

// LatencyTracker returns the latency tracker for reporting.
func (s *Service) LatencyTracker() *metrics.LatencyTracker {
	return s.latency
}

// extractInfo builds a policy.RequestInfo from the incoming HTTP request.
func extractInfo(r *http.Request) policy.RequestInfo {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return policy.RequestInfo{
		Method:   r.Method,
		Path:     r.URL.Path,
		ClientIP: host,
		Header:   r.Header,
	}
}

// serveLocal handles built-in endpoints and returns true when the request
// was fully served.
func (s *Service) serveLocal(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case "/_healthz":
		writeLocal(w, r, http.StatusOK, "ok\n")
		return true
	case "/_readyz":
		writeLocal(w, r, http.StatusOK, "ready\n")
		return true
	case "/_metrics":
		s.writeMetrics(w, r)
		return true
	default:
		return false
	}
}

// writeMetrics renders Prometheus-format metrics with counters, latency
// percentiles, and upstream node information.
func (s *Service) writeMetrics(w http.ResponseWriter, r *http.Request) {
	snapshot := s.pipe.Counters().Snapshot()
	latSnapshot := s.latency.Snapshot()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	lines := metricsLines(snapshot, latSnapshot)
	lines = append(lines, s.forwarder.topology.publicMetrics()...)
	sort.Strings(lines)
	for _, line := range lines {
		if r.Method == http.MethodHead {
			return
		}
		_, _ = io.WriteString(w, line)
	}
}

// Start begins serving HTTP requests. Returns nil on graceful shutdown.
func (s *Service) Start() error {
	err := s.server.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown gracefully stops the server and closes idle connections and the pipeline.
func (s *Service) Shutdown(ctx context.Context) error {
	s.gate.Close()
	s.forwarder.topology.closeIdleConnections()
	s.pipe.Close()
	return s.server.Shutdown(ctx)
}

// Close forcefully terminates the server, closes idle connections and the pipeline.
func (s *Service) Close() error {
	s.gate.Close()
	s.forwarder.topology.closeIdleConnections()
	s.pipe.Close()
	return s.server.Close()
}

// gateRejectionResponse translates a gate state into HTTP status and body.
func gateRejectionResponse(state gate.State) (int, string) {
	switch state {
	case gate.Expired:
		return http.StatusConflict, "Request superseded by a newer request\n"
	case gate.Timeout:
		return http.StatusServiceUnavailable, "Forwarder wait timeout\n"
	case gate.Canceled:
		return 499, "Client closed request while waiting\n"
	case gate.QueueFull:
		return http.StatusServiceUnavailable, "Forwarder queue is full\n"
	case gate.Closed:
		return http.StatusServiceUnavailable, "Forwarder is shutting down\n"
	default:
		return http.StatusServiceUnavailable, "Forwarder unavailable\n"
	}
}

// ---------------------------------------------------------------------------
// Package-level helpers shared by Service and httpForwarder.
// ---------------------------------------------------------------------------

// writeLocal writes a plain-text response with the given status and body.
func writeLocal(w http.ResponseWriter, r *http.Request, status int, body string) {
	if body == "" {
		body = http.StatusText(status) + "\n"
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Connection", "close")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, body)
	}
}

// director rewrites the outgoing request URL, host, and headers to target
// the upstream, applying the binding's host mode and X-Forwarded-* headers.
func director(r *http.Request, public *publicNode, upstream *upstreamNode, selectedBinding binding) {
	incomingHost := r.Host
	r.URL.Scheme = upstream.BaseURL.Scheme
	r.URL.Host = upstream.BaseURL.Host
	if upstream.BaseURL.Path != "" && upstream.BaseURL.Path != "/" {
		r.URL.Path = singleJoiningSlash(upstream.BaseURL.Path, r.URL.Path)
	}
	switch selectedBinding.HostMode {
	case "incoming":
		r.Host = incomingHost
	case "public":
		r.Host = public.BaseURL.Host
	default:
		r.Host = upstream.BaseURL.Host
	}
	removeHopHeaders(r.Header)
	prior := r.Header.Get("X-Forwarded-For")
	clientIP := ""
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		clientIP = host
	}
	if prior == "" {
		r.Header.Set("X-Forwarded-For", clientIP)
	} else if clientIP != "" {
		r.Header.Set("X-Forwarded-For", prior+", "+clientIP)
	}
	r.Header.Set("X-Real-IP", clientIP)
	r.Header.Set("X-Forwarded-Host", public.BaseURL.Host)
	r.Header.Set("X-Forwarded-Proto", public.BaseURL.Scheme)
}

// modifyResponse strips hop-by-hop headers and rewrites the Location header
// from the upstream's origin to the public origin.
func modifyResponse(resp *http.Response, public *publicNode, upstream *upstreamNode) error {
	removeHopHeaders(resp.Header)
	location := resp.Header.Get("Location")
	if location == "" {
		return nil
	}
	rewritten := rewriteLocation(location, public, upstream)
	if rewritten != location {
		resp.Header.Set("Location", rewritten)
	}
	return nil
}

// rewriteLocation rewrites a Location header that points to the upstream
// so that it points to the public URL instead.
func rewriteLocation(value string, public *publicNode, upstream *upstreamNode) string {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" {
		return value
	}
	if parsed.Scheme == upstream.BaseURL.Scheme && parsed.Host == upstream.BaseURL.Host {
		parsed.Scheme = public.BaseURL.Scheme
		parsed.Host = public.BaseURL.Host
		return parsed.String()
	}
	return value
}

// removeHopHeaders deletes hop-by-hop headers that must not be forwarded.
func removeHopHeaders(header http.Header) {
	for _, key := range []string{
		"Connection",
		"Keep-Alive",
		"Proxy-Authenticate",
		"Proxy-Authorization",
		"TE",
		"Trailer",
		"Transfer-Encoding",
		"Upgrade",
	} {
		header.Del(key)
	}
}

// singleJoiningSlash joins two URL path segments ensuring exactly one slash
// between them.
func singleJoiningSlash(a, b string) string {
	aslash := strings.HasSuffix(a, "/")
	bslash := strings.HasPrefix(b, "/")
	switch {
	case aslash && bslash:
		return a + b[1:]
	case !aslash && !bslash:
		return a + "/" + b
	default:
		return a + b
	}
}

// metricsLines formats counters and latency percentiles as Prometheus metric
// lines.
func metricsLines(snapshot map[string]int64, lat metrics.LatencySnapshot) []string {
	lines := make([]string, 0, len(snapshot)+4)
	lines = append(lines, "go_http_forward_build_info 1\n")
	for name, value := range snapshot {
		lines = append(lines, fmt.Sprintf("go_http_forward_%s %d\n", name, value))
	}
	if lat.P50 > 0 || lat.P95 > 0 || lat.P99 > 0 {
		lines = append(lines, fmt.Sprintf("go_http_forward_latency_p50_seconds %g\n", lat.P50))
		lines = append(lines, fmt.Sprintf("go_http_forward_latency_p95_seconds %g\n", lat.P95))
		lines = append(lines, fmt.Sprintf("go_http_forward_latency_p99_seconds %g\n", lat.P99))
	}
	sort.Strings(lines)
	return lines
}

// maxUpstreamTimeout returns the longest upstream timeout among all
// configured upstream nodes.
func maxUpstreamTimeout(cfg config.Config) time.Duration {
	values := cfg.EffectiveUpstreams()
	maxTimeout := time.Second
	for _, item := range values {
		d := time.Duration(item.Timeout)
		if d > maxTimeout {
			maxTimeout = d
		}
	}
	return maxTimeout
}
