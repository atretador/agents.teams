// Package ocserver talks to opencode's background service, the one process that hosts every
// opencode session the user has open. It is how the broker tells those sessions apart and
// puts a prompt into one of them.
package ocserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// ErrNoSession: the service answers, but has no such session (deleted), or it is archived.
var ErrNoSession = errors.New("no such opencode session")

// Server is the running background service, as it describes itself in its state file.
type Server struct {
	URL      string `json:"url"`
	Pid      int    `json:"pid"`
	Password string `json:"password"`
}

type Session struct {
	ID       string `json:"id"`
	ParentID string `json:"parentID"` // set on a subagent's session
	Title    string `json:"title"`
	Location struct {
		Directory string `json:"directory"`
	} `json:"location"`
	Time struct {
		Updated  float64 `json:"updated"` // ms
		Archived float64 `json:"archived"`
	} `json:"time"`
}

func (s Session) UpdatedAt() time.Time { return time.UnixMilli(int64(s.Time.Updated)) }

func statePath() string {
	d := os.Getenv("XDG_STATE_HOME")
	if d == "" {
		h, _ := os.UserHomeDir()
		d = filepath.Join(h, ".local", "state")
	}
	return filepath.Join(d, "opencode", "service.json")
}

// Find returns the background service if it is running. It never starts it.
func Find() (*Server, error) {
	raw, err := os.ReadFile(statePath())
	if err != nil {
		return nil, fmt.Errorf("opencode's service is not running: %w", err)
	}
	var s Server
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("%s: %w", statePath(), err)
	}
	if s.URL == "" || s.Pid <= 0 || syscall.Kill(s.Pid, 0) != nil {
		return nil, errors.New("opencode's service is not running")
	}
	return &s, nil
}

func (s *Server) call(ctx context.Context, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.URL+path, rd)
	if err != nil {
		return err
	}
	req.SetBasicAuth("opencode", s.Password)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return ErrNoSession
	case resp.StatusCode >= 300:
		return fmt.Errorf("opencode answered HTTP %d", resp.StatusCode)
	case out == nil:
		return nil
	}
	return json.Unmarshal(raw, &struct {
		Data any `json:"data"`
	}{out})
}

func (s *Server) Get(ctx context.Context, id string) (Session, error) {
	var ses Session
	err := s.call(ctx, http.MethodGet, "/api/session/"+url.PathEscape(id), nil, &ses)
	return ses, err
}

// Root returns the session the user talks to: id itself, or the one above it when id is a subagent's.
func (s *Server) Root(ctx context.Context, id string) (Session, error) {
	ses, err := s.Get(ctx, id)
	for depth := 0; err == nil && ses.ParentID != "" && depth < 8; depth++ {
		ses, err = s.Get(ctx, ses.ParentID)
	}
	return ses, err
}

// Recent lists the latest sessions that are neither archived nor a subagent's, newest first.
func (s *Server) Recent(ctx context.Context, limit int) ([]Session, error) {
	var out []Session
	err := s.call(ctx, http.MethodGet, "/api/session?order=desc&archived=false&parentID=null&limit="+strconv.Itoa(limit), nil, &out)
	return out, err
}

// Prompt puts text into a session as its next message, starting a turn if it is idle. With steer a
// running turn takes it in at its next step; otherwise it waits for that turn to end.
func (s *Server) Prompt(ctx context.Context, id, text string, steer bool) error {
	ses, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if ses.Time.Archived > 0 {
		return ErrNoSession
	}
	delivery := "queue"
	if steer {
		delivery = "steer"
	}
	return s.call(ctx, http.MethodPost, "/api/session/"+url.PathEscape(id)+"/prompt", map[string]any{"text": text, "delivery": delivery}, nil)
}
