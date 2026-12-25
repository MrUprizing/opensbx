package proxy

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
)

// Server is a reverse proxy that routes HTTP requests based on subdomain.
type Server struct {
	resolve func(context.Context, string) (string, error)
}

// New requires a live resolver because published ports can be reassigned
// between requests when a sandbox stops or restarts.
func New(resolve func(context.Context, string) (string, error)) *Server {
	if resolve == nil {
		panic("proxy: nil route resolver")
	}
	return &Server{resolve: resolve}
}

// Handler returns the http.Handler for the proxy server.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.handleRequest)
}

func (s *Server) handleRequest(w http.ResponseWriter, r *http.Request) {
	name := s.extractSubdomain(r.Host)
	if name == "" {
		http.Error(w, "no subdomain in request", http.StatusBadGateway)
		return
	}

	port, err := s.resolve(r.Context(), name)
	if err == nil {
		port, err = checkedHostPort(port)
	}
	if err != nil {
		http.Error(w, fmt.Sprintf("sandbox %q: %v", name, err), http.StatusBadGateway)
		return
	}

	target := &url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", port)}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = r.Host
		},
		FlushInterval: -1, // stream immediately (SSE, WebSocket, HMR)
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("proxy error for %s: %v", name, err)
			http.Error(w, "sandbox unavailable", http.StatusBadGateway)
		},
	}

	proxy.ServeHTTP(w, r)
}

func checkedHostPort(port string) (string, error) {
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("invalid published port")
	}
	return strconv.Itoa(n), nil
}

// extractSubdomain extracts the sandbox name from the Host header.
// "mi-app.localhost:3000" with baseDomain "localhost" → "mi-app"
func (s *Server) extractSubdomain(host string) string {
	h, _, err := canonicalAuthority(host)
	if err != nil {
		return ""
	}
	if !sandboxHost.MatchString(h) {
		return ""
	}
	return strings.TrimSuffix(h, ".localhost")
}
