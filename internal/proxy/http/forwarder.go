package http

import (
	"context"
	"log"
	"net/http"
	"net/http/httputil"
	"time"

	"go-http-forward/internal/metrics"
)

// countingResponseWriter wraps http.ResponseWriter to capture the written status code.
type countingResponseWriter struct {
	http.ResponseWriter
	status int
}

func (w *countingResponseWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

// httpForwarder owns the ReverseProxy template, topology, and buffer pool for
// forwarding HTTP requests to upstream servers.
type httpForwarder struct {
	topology *topology
	bufPool  chan []byte
	rp       httputil.ReverseProxy
}

// newForwarder creates a forwarder with a channel-based buffer pool and a
// ReverseProxy template. The ErrorHandler should be configured by the caller
// before the first use.
func newForwarder(top *topology) *httpForwarder {
	f := &httpForwarder{
		topology: top,
		bufPool:  make(chan []byte, 128),
	}
	f.rp = httputil.ReverseProxy{
		BufferPool: f,
	}
	return f
}

// Get returns a reusable 32 KB buffer from the pool, or allocates a new one.
func (f *httpForwarder) Get() []byte {
	select {
	case b := <-f.bufPool:
		return b
	default:
		return make([]byte, 32*1024)
	}
}

// Put returns a buffer to the pool, dropping it if the pool is full.
func (f *httpForwarder) Put(buf []byte) {
	select {
	case f.bufPool <- buf:
	default:
	}
}

// forward resolves the upstream route, shallow-copies the ReverseProxy
// template, sets per-request Director / ModifyResponse / Transport, and
// serves the upstream response. It returns the HTTP status code and
// records latency and metrics for successful requests.
func (f *httpForwarder) forward(
	w http.ResponseWriter,
	r *http.Request,
	start time.Time,
	counters *metrics.Counters,
	logger *log.Logger,
	latency *metrics.LatencyTracker,
) int {
	public, upstream, selectedBinding, ok := f.topology.resolve(r.Host, r.URL.Path)
	if !ok {
		counters.Increment("route_miss_total", 1)
		writeLocal(w, r, http.StatusBadGateway, "No upstream binding matched request\n")
		logger.Printf("outcome=route_miss method=%s path=%s host=%s latency=%s",
			r.Method, r.URL.Path, r.Host, time.Since(start))
		return http.StatusBadGateway
	}

	ctx, cancel := context.WithTimeout(r.Context(), upstream.Timeout)
	defer cancel()

	// Shallow-copy the template proxy and set per-request fields.
	rp := f.rp
	rp.Director = func(req *http.Request) {
		director(req, public, upstream, selectedBinding)
	}
	rp.ModifyResponse = func(resp *http.Response) error {
		return modifyResponse(resp, public, upstream)
	}
	rp.Transport = upstream.Transport

	cw := &countingResponseWriter{ResponseWriter: w, status: http.StatusOK}
	rp.ServeHTTP(cw, r.WithContext(ctx))

	elapsed := time.Since(start)
	if cw.status >= http.StatusBadGateway {
		logger.Printf("outcome=upstream_error method=%s path=%s upstream=%s status=%d latency=%s",
			r.Method, r.URL.Path, upstream.BaseURL.Host, cw.status, elapsed)
	} else {
		counters.Increment("upstream_forwarded_total", 1)
		if latency != nil {
			latency.Record(elapsed.Seconds())
		}
		logger.Printf("outcome=forwarded method=%s path=%s upstream=%s status=%d latency=%s",
			r.Method, r.URL.Path, upstream.BaseURL.Host, cw.status, elapsed)
	}
	return cw.status
}
