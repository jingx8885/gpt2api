package gpt

import (
	"net/http"
	"testing"
)

func TestIsChatGPTWebChallengeResponse(t *testing.T) {
	tests := []struct {
		name   string
		status int
		header http.Header
		body   string
		want   bool
	}{
		{
			name:   "cf mitigated header",
			status: http.StatusForbidden,
			header: http.Header{"Cf-Mitigated": []string{"challenge"}},
			want:   true,
		},
		{
			name:   "just a moment html",
			status: http.StatusForbidden,
			body:   `<!doctype html><title>Just a moment...</title>`,
			want:   true,
		},
		{
			name:   "plain bootstrap forbidden is still a challenge",
			status: http.StatusForbidden,
			body:   `forbidden`,
			want:   true,
		},
		{
			name:   "token unauthorized is not bootstrap challenge",
			status: http.StatusUnauthorized,
			body:   `{"error":"invalid access token"}`,
			want:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isChatGPTWebChallengeResponse(tc.status, tc.header, []byte(tc.body)); got != tc.want {
				t.Fatalf("isChatGPTWebChallengeResponse() = %v, want %v", got, tc.want)
			}
		})
	}
}
