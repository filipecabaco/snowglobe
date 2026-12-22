// Package ui serves snowglobe's orchestration UI (`snowglobe ui`): the daemon's templates,
// machines, services, snapshots, builds and metrics in a browser, with a terminal on machines.
//
// It listens on 127.0.0.1 only and forwards /api/ to the daemon's API. Since any page the user
// visits could send requests to it, every request of the API must bear the session token, and
// every request name localhost as its Host (so a DNS-rebound name is refused) and, for anything
// that changes state or opens a WebSocket, come from this origin. The token is in the fragment
// of the URL `snowglobe ui` opens; the page keeps it in its origin's storage and sends it as a
// header (or, for a WebSocket and a download's link, the query of a GET). It is never a cookie:
// cookies go to every port of a host, and so to whatever a guest serves on one. The page's own
// files hold nothing of the session, and need none.
package ui

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net"
	"net/http"
	"strings"
)

// Server is the UI of one daemon.
type Server struct {
	// API is the daemon's API (daemon.Client.Proxy)
	API http.Handler
	// Token is what a browser must present; NewToken makes one
	Token string
}

// NewToken is a fresh random session token.
func NewToken() string {
	b := make([]byte, 24)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// Handler serves the UI and, under /api/, the daemon's API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/api/", s.session(http.StripPrefix("/api", s.API)))
	mux.Handle("/", assets())
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self'; "+
			"img-src 'self' data:; font-src 'self'; connect-src 'self' data: ws://"+r.Host+"; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		if !localHost(r.Host) {
			http.Error(w, "snowglobe ui answers only on localhost", http.StatusForbidden)
			return
		}
		if (r.Method != http.MethodGet && r.Method != http.MethodHead || isWebSocket(r)) && !sameOrigin(r) {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// session lets through what bears the token, and takes it off: it is the ui's, not the daemon's.
func (s *Server) session(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		q := r.URL.Query()
		if !ok && r.Method == http.MethodGet {
			t = q.Get("token")
		}
		if !s.valid(t) {
			http.Error(w, "open the link snowglobe ui printed (it carries this session's token)", http.StatusUnauthorized)
			return
		}
		r = r.Clone(r.Context())
		r.Header.Del("Authorization")
		if q.Has("token") {
			q.Del("token")
			r.URL.RawQuery = q.Encode()
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) valid(t string) bool {
	return s.Token != "" && subtle.ConstantTimeCompare([]byte(t), []byte(s.Token)) == 1
}

// localHost says whether a Host header names this machine's loopback.
func localHost(host string) bool {
	h, _, err := net.SplitHostPort(host)
	if err != nil {
		h = host
	}
	h = strings.Trim(h, "[]")
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func isWebSocket(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// sameOrigin says whether a request comes from a page of this server: its Origin (which browsers
// send on these) names this host.
func sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	return o == "http://"+r.Host
}
