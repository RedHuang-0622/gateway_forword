// Package policy classifies requests and describes proxy rewrite behavior.
package policy

import (
	"net/http"
	"regexp"
	"strings"

	"go-http-forward/internal/config"
)

// RequestInfo is the minimal request data needed by classifiers and key builders.
type RequestInfo struct {
	Method   string
	Path     string
	ClientIP string
	Header   http.Header
}

// RoutePolicy describes the handling class selected for one request.
type RoutePolicy struct {
	Name       string
	Cost       float64
	Capacity   float64
	RefillRate float64
	Blocked    bool
	BlockCode  int
	BlockBody  string
}

// Classifier maps request metadata to a route policy.
type Classifier interface {
	Classify(info RequestInfo) RoutePolicy
}

// RuleClassifier classifies requests using ordered route rules.
type RuleClassifier struct {
	defaultPolicy RoutePolicy
	rules         []compiledRule
}

type compiledRule struct {
	policy     RoutePolicy
	methods    map[string]struct{}
	exactPath  string
	pathPrefix string
	pathRegex  *regexp.Regexp
	extensions []string
}

// NewRuleClassifier builds a classifier from configuration.
func NewRuleClassifier(cfg config.PolicyConfig) (*RuleClassifier, error) {
	rules := make([]compiledRule, 0, len(cfg.Routes))
	for _, route := range cfg.Routes {
		rule, err := compileRoute(route)
		if err != nil {
			return nil, err
		}
		rules = append(rules, rule)
	}
	return &RuleClassifier{
		defaultPolicy: toPolicy(cfg.Default),
		rules:         rules,
	}, nil
}

// Classify returns the first matching route policy or the configured default.
func (c *RuleClassifier) Classify(info RequestInfo) RoutePolicy {
	method := strings.ToUpper(info.Method)
	for _, rule := range c.rules {
		if rule.matches(method, info.Path) {
			return rule.policy
		}
	}
	return c.defaultPolicy
}

func compileRoute(route config.RouteConfig) (compiledRule, error) {
	methods := make(map[string]struct{}, len(route.Methods))
	for _, method := range route.Methods {
		methods[strings.ToUpper(method)] = struct{}{}
	}
	var rx *regexp.Regexp
	var err error
	if route.PathRegex != "" {
		rx, err = regexp.Compile(route.PathRegex)
		if err != nil {
			return compiledRule{}, err
		}
	}
	return compiledRule{
		policy:     toPolicy(route),
		methods:    methods,
		exactPath:  route.ExactPath,
		pathPrefix: route.PathPrefix,
		pathRegex:  rx,
		extensions: normalizeExtensions(route.Extensions),
	}, nil
}

func (r compiledRule) matches(method string, path string) bool {
	if len(r.methods) > 0 {
		if _, ok := r.methods[method]; !ok {
			return false
		}
	}
	if r.exactPath != "" && path != r.exactPath {
		return false
	}
	if r.pathPrefix != "" && !strings.HasPrefix(path, r.pathPrefix) {
		return false
	}
	if r.pathRegex != nil && !r.pathRegex.MatchString(path) {
		return false
	}
	if len(r.extensions) > 0 {
		lower := strings.ToLower(path)
		for _, ext := range r.extensions {
			if strings.HasSuffix(lower, ext) {
				return true
			}
		}
		return false
	}
	return r.exactPath != "" || r.pathPrefix != "" || r.pathRegex != nil || len(r.methods) > 0
}

func normalizeExtensions(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.ToLower(value)
		if value != "" && !strings.HasPrefix(value, ".") {
			value = "." + value
		}
		if value != "" {
			out = append(out, value)
		}
	}
	return out
}

func toPolicy(route config.RouteConfig) RoutePolicy {
	body := route.BlockBody
	if body == "" {
		body = http.StatusText(route.BlockCode)
	}
	return RoutePolicy{
		Name:       route.Name,
		Cost:       route.Cost,
		Capacity:   route.Capacity,
		RefillRate: route.RefillRate,
		Blocked:    route.Block,
		BlockCode:  route.BlockCode,
		BlockBody:  body,
	}
}
