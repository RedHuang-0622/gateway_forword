// Package pipe provides a simplified request pipeline: classify, rate-limit, gate-admit.
package pipe

import (
	"context"
	"log"

	"go-http-forward/internal/config"
	"go-http-forward/internal/metrics"
	"go-http-forward/internal/policy"
	"go-http-forward/internal/ratelimit"
)

// Pipeline orchestrates request processing: classification, rate limiting, and admission control.
type Pipeline struct {
	limiter    ratelimit.Limiter
	classifier policy.Classifier
	counters   *metrics.Counters
	logger     *log.Logger
}

// Decision is the result of processing a request through the pipeline.
type Decision struct {
	Action     string
	StatusCode int
	Body       string
	RouteName  string
	GateState  string
	TokensLeft float64
	RateReason string
}

// NewPipeline creates a fully wired Pipeline from configuration.
func NewPipeline(cfg config.Config, logger *log.Logger) *Pipeline {
	classifier, err := policy.NewRuleClassifier(cfg.Policy)
	if err != nil {
		logger.Fatalf("pipe: new rule classifier: %v", err)
	}
	return &Pipeline{
		limiter:    ratelimit.NewTokenBucketLimiter(context.Background(), cfg.Limiter, nil),
		classifier: classifier,
		counters:   metrics.NewCounters(),
		logger:     logger,
	}
}

// Handle processes a request through classification, rate limiting, and gate admission.
func (p *Pipeline) Handle(ctx context.Context, info policy.RequestInfo) *Decision {
	route := p.classifier.Classify(info)

	if route.Blocked {
		return &Decision{
			Action:    "block",
			StatusCode: route.BlockCode,
			Body:      route.BlockBody,
			RouteName: route.Name,
		}
	}

	decision := p.limiter.Allow(info, route)
	if !decision.Allowed {
		return &Decision{
			Action:     "rate_limit",
			StatusCode: 429,
			Body:       "Too Many Requests\n",
			RouteName:  route.Name,
			TokensLeft: decision.TokensLeft,
			RateReason: decision.Reason,
		}
	}

	return &Decision{
		Action:    "allow",
		RouteName: route.Name,
	}
}

// Close shuts down the rate limiter.
func (p *Pipeline) Close() {
	p.limiter.Close()
}

// Counters returns the metrics counters instance.
func (p *Pipeline) Counters() *metrics.Counters {
	return p.counters
}
