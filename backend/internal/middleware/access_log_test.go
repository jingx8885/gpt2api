package middleware

import "testing"

func TestIsProbePath(t *testing.T) {
	tests := []struct {
		name string
		path string
		want bool
	}{
		{name: "healthz", path: "/healthz", want: true},
		{name: "readyz", path: "/readyz", want: true},
		{name: "openai health", path: "/v1/health", want: true},
		{name: "api ping is normal access", path: "/api/v1/ping", want: false},
		{name: "generation task is normal access", path: "/api/v1/gen/tasks/abc", want: false},
		{name: "prefix does not match", path: "/healthz/details", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsProbePath(tt.path); got != tt.want {
				t.Fatalf("IsProbePath(%q) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}
