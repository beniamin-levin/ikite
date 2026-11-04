package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAllowedHost(t *testing.T) {
	for host, want := range map[string]bool{
		"www.windguru.cz":     true,
		"micro.windguru.cz":   true,
		"www.windguru.net":    true,
		"windguru.net":        true,
		"evilwindguru.cz":     false,
		"windguru.cz.evil.io": false,
		"surfo.co.il":         false,
	} {
		if got := allowedHost(host); got != want {
			t.Errorf("allowedHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestProxyRejects(t *testing.T) {
	p := &proxy{secret: strings.Repeat("s", 32), client: http.DefaultClient, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	cases := []struct {
		name, secret, body string
		want               int
	}{
		{"no secret", "", `{"url":"https://www.windguru.cz/"}`, http.StatusUnauthorized},
		{"wrong secret", "x", `{"url":"https://www.windguru.cz/"}`, http.StatusUnauthorized},
		{"other host", p.secret, `{"url":"https://example.com/"}`, http.StatusForbidden},
		{"plain http", p.secret, `{"url":"http://www.windguru.cz/"}`, http.StatusForbidden},
		{"no url", p.secret, `{}`, http.StatusBadRequest},
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(c.body))
		if c.secret != "" {
			req.Header.Set("X-Proxy-Secret", c.secret)
		}
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s: status %d, want %d", c.name, rec.Code, c.want)
		}
	}
}
