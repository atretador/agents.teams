// Package api serves the broker over HTTP: POST /rpc, GET /events (SSE) and the
// dashboard, on a unix socket (no auth, file permissions) and a loopback TCP
// port (bearer token).
package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/atretador/agents.teams/internal/broker"
	"github.com/atretador/agents.teams/internal/config"
)

// SocketPath is where the daemon listens and clients connect.
func SocketPath() string {
	if s := os.Getenv("AT_SOCKET"); s != "" {
		return s
	}
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = filepath.Join(os.TempDir(), fmt.Sprintf("agents-teams-%d", os.Getuid()))
	} else {
		dir = filepath.Join(dir, "agents-teams")
	}
	return filepath.Join(dir, "broker.sock")
}

func TokenPath() string { return filepath.Join(config.Dir(), "token") }

// Token reads (or creates) the dashboard token.
func Token() (string, error) {
	if b, err := os.ReadFile(TokenPath()); err == nil && len(strings.TrimSpace(string(b))) > 0 {
		return strings.TrimSpace(string(b)), nil
	}
	buf := make([]byte, 24)
	rand.Read(buf)
	tok := hex.EncodeToString(buf)
	if err := os.MkdirAll(config.Dir(), 0o700); err != nil {
		return "", err
	}
	return tok, os.WriteFile(TokenPath(), []byte(tok+"\n"), 0o600)
}

type Server struct {
	B     *broker.Broker
	Token string
	Web   fs.FS // dashboard files (may be nil)
}

type rpcReq struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type rpcErr struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (s *Server) handler(tcp bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/rpc", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		caller := r.Header.Get("X-AT-Agent")
		if tcp {
			caller = "user" // the dashboard is the human
		}
		var req rpcReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"error": rpcErr{"bad_request", err.Error()}})
			return
		}
		if len(req.Params) == 0 || string(req.Params) == "null" {
			req.Params = json.RawMessage("{}")
		}
		res, err := s.dispatch(r.Context(), caller, req.Method, req.Params)
		if err != nil {
			var be *broker.Err
			if errors.As(err, &be) {
				writeJSON(w, map[string]any{"error": rpcErr{be.Code, be.Msg}})
			} else {
				writeJSON(w, map[string]any{"error": rpcErr{"internal", err.Error()}})
			}
			return
		}
		if res == nil {
			res = map[string]any{}
		}
		writeJSON(w, map[string]any{"result": res})
	})
	mux.HandleFunc("/events", s.sse)
	if s.Web != nil {
		fsrv := http.FileServer(http.FS(s.Web))
		mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-cache") // embedded files carry no mtime: without this a browser keeps stale modules after an upgrade
			fsrv.ServeHTTP(w, r)
		}))
	}
	if !tcp {
		return mux
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// static files are public (they hold no data); the API needs the token
		if r.URL.Path == "/rpc" || r.URL.Path == "/events" {
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if tok == "" {
				tok = r.URL.Query().Get("token")
			}
			if subtle.ConstantTimeCompare([]byte(tok), []byte(s.Token)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if !originOK(r) {
				http.Error(w, "bad origin", http.StatusForbidden)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

// loopbackHost reports whether a host (with or without port) is exactly a loopback name.
func loopbackHost(hostport string) bool {
	h := hostport
	if i := strings.LastIndex(h, ":"); i >= 0 && !strings.HasSuffix(h, "]") {
		h = h[:i]
	}
	switch strings.Trim(h, "[]") {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	return false
}

// originOK rejects cross-site requests to the dashboard API: the Origin, when sent, must be a
// loopback host (exact match, so localhost.evil.com fails), and so must the Host header, which
// stops DNS rebinding. A broker deliberately listening on a non-loopback address skips the Host
// check, since its users reach it by that name.
func originOK(r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" {
		u, err := url.Parse(o)
		if err != nil || !loopbackHost(u.Host) {
			return false
		}
	}
	if lh, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		if ta, ok := lh.(*net.TCPAddr); ok && ta.IP.IsLoopback() && !loopbackHost(r.Host) {
			return false
		}
	}
	return true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (s *Server) sse(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", 500)
		return
	}
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	if r.URL.Query().Get("since") == "" {
		since = s.B.Seq()
	}
	ch, replay, cancel := s.B.Subscribe(since)
	defer cancel()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	last := since
	write := func(typ string, seq int64, data []byte) {
		fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", seq, typ, data)
	}
	for _, e := range replay {
		b, _ := json.Marshal(e)
		write(e.Type, e.Seq, b)
		last = e.Seq
	}
	fl.Flush()
	hb := time.NewTicker(15 * time.Second)
	defer hb.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-hb.C:
			fmt.Fprint(w, ": hb\n\n")
			fl.Flush()
		case e, ok := <-ch:
			if !ok {
				return // fell behind; client reconnects with Last-Event-ID / since
			}
			if e.Seq <= last {
				continue
			}
			b, _ := json.Marshal(e)
			write(e.Type, e.Seq, b)
			last = e.Seq
			fl.Flush()
		}
	}
}

// Serve listens on the socket and TCP address until ctx ends.
func (s *Server) Serve(ctx context.Context, socket, listen string) error {
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		return err
	}
	if c, err := net.DialTimeout("unix", socket, 300*time.Millisecond); err == nil {
		c.Close()
		return fmt.Errorf("another broker is already listening on %s", socket)
	}
	os.Remove(socket)
	ul, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	os.Chmod(socket, 0o600)
	tl, err := net.Listen("tcp", listen)
	if err != nil {
		ul.Close()
		return fmt.Errorf("dashboard listener %s: %w", listen, err)
	}
	us := &http.Server{Handler: s.handler(false)}
	ts := &http.Server{Handler: s.handler(true), ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 2)
	go func() { errc <- us.Serve(ul) }()
	go func() { errc <- ts.Serve(tl) }()
	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	us.Shutdown(sctx)
	ts.Shutdown(sctx)
	os.Remove(socket)
	return err
}
