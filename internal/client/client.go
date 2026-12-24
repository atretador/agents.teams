// Package client calls the broker's RPC over its unix socket.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"time"
)

type Client struct {
	Socket string
	Agent  string // X-AT-Agent; "" = user
	http   *http.Client
}

func New(socket, agent string) *Client {
	return &Client{Socket: socket, Agent: agent, http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}}}
}

// As returns a client for the same broker that speaks for agent.
func (c *Client) As(agent string) *Client {
	d := *c
	d.Agent = agent
	return &d
}

type RPCError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return e.Code + ": " + e.Message }

// Call invokes a method; result is decoded into out (if non-nil). Returns the raw result too.
func (c *Client) Call(ctx context.Context, method string, params any, out any) (json.RawMessage, error) {
	if params == nil {
		params = map[string]any{}
	}
	body, _ := json.Marshal(map[string]any{"method": method, "params": params})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://broker/rpc", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Agent != "" {
		req.Header.Set("X-AT-Agent", c.Agent)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("agents.teams broker is not reachable at %s (is `agents-teams serve` running?): %w", c.Socket, err)
	}
	defer resp.Body.Close()
	var r struct {
		Result json.RawMessage `json:"result"`
		Error  *RPCError       `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, fmt.Errorf("bad reply (HTTP %d): %w", resp.StatusCode, err)
	}
	if r.Error != nil {
		return nil, r.Error
	}
	if out != nil {
		if err := json.Unmarshal(r.Result, out); err != nil {
			return r.Result, err
		}
	}
	return r.Result, nil
}

// Ping reports whether the broker answers.
func (c *Client) Ping() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := c.Call(ctx, "lease.status", nil, nil)
	return err == nil
}
