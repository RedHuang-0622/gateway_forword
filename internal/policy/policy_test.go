package policy

import (
	"testing"

	"go-http-forward/internal/config"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestRuleClassifier(t *testing.T) {
	classifier, err := NewRuleClassifier(config.PolicyConfig{
		Default: config.RouteConfig{Name: "default", Cost: 1, Capacity: 10, RefillRate: 1},
		Routes: []config.RouteConfig{
			{Name: "blocked", ExactPath: "/blocked", Cost: 0, Capacity: 1, RefillRate: 0, Block: true, BlockCode: 204},
			{Name: "api", Methods: []string{"POST"}, PathPrefix: "/api/", Cost: 2, Capacity: 3, RefillRate: 1},
			{Name: "asset", Extensions: []string{"js"}, Cost: .2, Capacity: 20, RefillRate: 5},
			{Name: "regex", PathRegex: `^/v[0-9]+/items$`, Cost: 1, Capacity: 4, RefillRate: 1},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		method string
		path   string
		want   string
	}{
		{"GET", "/blocked", "blocked"},
		{"POST", "/api/users", "api"},
		{"GET", "/static/app.js", "asset"},
		{"GET", "/v2/items", "regex"},
		{"GET", "/unknown", "default"},
	}
	for _, tc := range cases {
		got := classifier.Classify(RequestInfo{Method: tc.method, Path: tc.path})
		if got.Name != tc.want {
			t.Fatalf("%s %s got %s want %s", tc.method, tc.path, got.Name, tc.want)
		}
	}
}
