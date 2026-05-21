package outbound

import (
	"reflect"
	"testing"
)

func TestNormalizeHTTPVersion(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{raw: "", want: HTTPVersion2},
		{raw: "http2", want: HTTPVersion2},
		{raw: "HTTP2", want: HTTPVersion2},
		{raw: "http1", want: HTTPVersion1},
		{raw: " HTTP1 ", want: HTTPVersion1},
		{raw: "h2", want: HTTPVersion2},
	}
	for _, tc := range cases {
		if got := normalizeHTTPVersion(tc.raw); got != tc.want {
			t.Fatalf("normalizeHTTPVersion(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestUTLSTransportNextProtos(t *testing.T) {
	cases := []struct {
		name        string
		httpVersion string
		want        []string
	}{
		{name: "default offers h2 first", want: []string{"h2", "http/1.1"}},
		{name: "http2 offers h2 first", httpVersion: HTTPVersion2, want: []string{"h2", "http/1.1"}},
		{name: "http1 forces http1 only", httpVersion: HTTPVersion1, want: []string{"http/1.1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := &utlsTransport{httpVersion: tc.httpVersion}
			if got := tr.nextProtos(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("nextProtos() = %#v, want %#v", got, tc.want)
			}
		})
	}
}
