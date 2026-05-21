package service

import (
	"context"
	"testing"
	"time"
)

func TestGPTWebHTTPVersion(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		cache map[string]string
		want  string
	}{
		{name: "missing defaults to http2", cache: map[string]string{}, want: "http2"},
		{name: "http1", cache: map[string]string{SettingGPTWebHTTPVersion: `"http1"`}, want: "http1"},
		{name: "http2", cache: map[string]string{SettingGPTWebHTTPVersion: `"http2"`}, want: "http2"},
		{name: "invalid falls back to http2", cache: map[string]string{SettingGPTWebHTTPVersion: `"h2"`}, want: "http2"},
		{name: "empty falls back to http2", cache: map[string]string{SettingGPTWebHTTPVersion: `""`}, want: "http2"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &SystemConfigService{
				cache:  tc.cache,
				loaded: time.Now(),
				ttl:    time.Hour,
			}
			if got := svc.GPTWebHTTPVersion(ctx); got != tc.want {
				t.Fatalf("GPTWebHTTPVersion() = %q, want %q", got, tc.want)
			}
		})
	}
}
