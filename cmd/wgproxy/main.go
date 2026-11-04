// Command wgproxy is the Windguru fetch proxy. It runs on a VM with its own
// public IP, so Windguru only ever sees that IP and never the ikite server's.
// It speaks the same protocol as deploy/beget/proxy_post.php (POST JSON
// {url, method, headers, body} with header X-Proxy-Secret) and forwards only
// to Windguru hosts, so it cannot be used as an open proxy.
//
// Env: WGPROXY_LISTEN (e.g. 10.0.0.115:8091), WGPROXY_SECRET.
package main

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const maxBody = 16 << 20

type request struct {
	URL     string            `json:"url"`
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

// allowedHost reports whether host is windguru.cz / windguru.net or a subdomain.
func allowedHost(host string) bool {
	host = strings.ToLower(host)
	for _, d := range []string{"windguru.cz", "windguru.net"} {
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

type proxy struct {
	secret string
	client *http.Client
	log    *slog.Logger
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method"}`, http.StatusMethodNotAllowed)
		return
	}
	got := r.Header.Get("X-Proxy-Secret")
	if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(p.secret)) != 1 {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	var req request
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil || req.URL == "" {
		http.Error(w, `{"error":"missing url"}`, http.StatusBadRequest)
		return
	}
	u, err := url.Parse(req.URL)
	if err != nil || u.Scheme != "https" || !allowedHost(u.Hostname()) {
		http.Error(w, `{"error":"target not allowed"}`, http.StatusForbidden)
		return
	}
	method := strings.ToUpper(req.Method)
	if method == "" {
		method = http.MethodGet
	}
	var body io.Reader
	if req.Body != "" && method != http.MethodGet && method != http.MethodHead {
		body = strings.NewReader(req.Body)
	}
	up, err := http.NewRequestWithContext(r.Context(), method, u.String(), body)
	if err != nil {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return
	}
	for k, v := range req.Headers {
		// Let the transport negotiate and decode compression itself.
		if strings.EqualFold(k, "accept-encoding") {
			continue
		}
		up.Header.Set(k, v)
	}
	start := time.Now()
	resp, err := p.client.Do(up)
	if err != nil {
		p.log.Warn("upstream failed", "host", u.Hostname(), "err", err)
		http.Error(w, `{"error":"upstream failed"}`, http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		http.Error(w, `{"error":"upstream read"}`, http.StatusBadGateway)
		return
	}
	p.log.Info("fetched", "host", u.Hostname(), "status", resp.StatusCode, "bytes", len(data), "ms", time.Since(start).Milliseconds())
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	listen := os.Getenv("WGPROXY_LISTEN")
	secret := os.Getenv("WGPROXY_SECRET")
	if listen == "" || len(secret) < 32 {
		log.Error("WGPROXY_LISTEN and WGPROXY_SECRET (32+ chars) are required")
		os.Exit(1)
	}
	srv := &http.Server{
		Addr:              listen,
		Handler:           &proxy{secret: secret, client: &http.Client{Timeout: 80 * time.Second}, log: log},
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      90 * time.Second,
	}
	log.Info("wgproxy listening", "addr", listen)
	if err := srv.ListenAndServe(); err != nil {
		log.Error("listen", "err", err)
		os.Exit(1)
	}
}
