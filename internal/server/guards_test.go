package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func guardedHandler(host string) http.Handler {
	s := &Server{host: host}
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	return s.hostGuard(crossSiteGuard(ok))
}

func TestGuards(t *testing.T) {
	tests := []struct {
		name    string
		host    string
		method  string
		reqHost string
		headers map[string]string
		body    string
		want    int
	}{
		{"same-origin json post", "127.0.0.1", "POST", "127.0.0.1:8080", map[string]string{"Origin": "http://127.0.0.1:8080", "Content-Type": "application/json", "Sec-Fetch-Site": "same-origin"}, "{}", 200},
		{"cross-origin text/plain post", "127.0.0.1", "POST", "127.0.0.1:8080", map[string]string{"Origin": "http://evil.example", "Content-Type": "text/plain"}, "{}", 403},
		{"cross-origin json post", "127.0.0.1", "POST", "127.0.0.1:8080", map[string]string{"Origin": "http://evil.example", "Content-Type": "application/json"}, "{}", 403},
		{"sec-fetch-site cross-site get", "127.0.0.1", "GET", "127.0.0.1:8080", map[string]string{"Sec-Fetch-Site": "cross-site"}, "", 403},
		{"same-origin text/plain post", "127.0.0.1", "POST", "localhost:8080", map[string]string{"Content-Type": "text/plain"}, "{}", 415},
		{"empty-body post without content type", "127.0.0.1", "POST", "localhost:8080", nil, "", 200},
		{"dns rebinding host", "127.0.0.1", "GET", "evil.example:8080", nil, "", 403},
		{"non-loopback bind skips host check", "0.0.0.0", "GET", "192.168.1.5:8080", nil, "", 200},
		{"ipv6 loopback host", "127.0.0.1", "GET", "[::1]:8080", nil, "", 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, "http://"+tt.reqHost+"/api/x", strings.NewReader(tt.body))
			req.Host = tt.reqHost
			for k, v := range tt.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			guardedHandler(tt.host).ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d", rec.Code, tt.want)
			}
		})
	}
}

func TestMaskURIMasksSignature(t *testing.T) {
	got := maskURI("https://example.com/f?signature=abc123&x=1")
	if strings.Contains(got, "abc123") {
		t.Fatalf("signature leaked: %s", got)
	}
}
