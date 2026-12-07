package broker

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/atretador/agents.teams/internal/config"
)

// Managed models: a local model whose runtime the broker starts before a worker needs it and
// stops once the last worker on it is gone (config: [models."..."] managed = { broker, runtime }).
// The broker names an entry under [brokers] (type, url); its API key is kept apart in the config
// dir. Only the "unswarm" type exists so far; it drives the `unswarm` CLI. Unmanaged models are
// never touched here.

// brokerConn is how the broker reaches one runtime server: type, URL from config.toml [brokers.x]
// and the key from brokers/<name>.key in the config dir (0600, set from the dashboard; never
// returned by any API). Empty fields leave the CLI's own settings in place.
type brokerConn struct{ Name, Type, URL, Key string }

// unswarmRun runs the unswarm CLI. A package variable so tests can stand in for the server.
var unswarmRun = func(c brokerConn, args ...string) ([]byte, error) {
	cmd := exec.Command("unswarm", append([]string{"--output", "json"}, args...)...)
	cmd.Env = os.Environ()
	if c.URL != "" {
		cmd.Env = append(cmd.Env, "UNSWARM_URL="+c.URL)
	}
	if c.Key != "" {
		cmd.Env = append(cmd.Env, "UNSWARM_API_KEY="+c.Key)
	}
	return cmd.CombinedOutput()
}

func brokerKeyPath(name string) string { return filepath.Join(config.Dir(), "brokers", name+".key") }

func readBrokerKey(name string) string {
	b, err := os.ReadFile(brokerKeyPath(name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// brokerConn returns the connection settings now in effect for a named broker.
func (b *Broker) brokerConn(name string) (brokerConn, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.brokerConnLocked(name)
}

func (b *Broker) brokerConnLocked(name string) (brokerConn, error) {
	br, ok := b.cfg.Brokers[name]
	if !ok {
		return brokerConn{}, errf("not_found", "no broker named %q", name)
	}
	return brokerConn{Name: name, Type: br.Type, URL: br.URL, Key: readBrokerKey(name)}, nil
}

// BrokerInfo is what the dashboard shows of a broker's key: whether one is stored (never the key).
type BrokerInfo struct {
	Name   string `json:"name"`
	KeySet bool   `json:"key_set"`
}

// BrokersGet lists the configured brokers with whether each has a key stored.
func (b *Broker) BrokersGet() []BrokerInfo {
	b.mu.Lock()
	names := make([]string, 0, len(b.cfg.Brokers))
	for n := range b.cfg.Brokers {
		names = append(names, n)
	}
	b.mu.Unlock()
	sort.Strings(names)
	out := make([]BrokerInfo, 0, len(names))
	for _, n := range names {
		out = append(out, BrokerInfo{Name: n, KeySet: readBrokerKey(n) != ""})
	}
	return out
}

// BrokerSetKey stores a broker's key in brokers/<name>.key (0600). An empty key removes it.
func (b *Broker) BrokerSetKey(name, key string) error {
	if !config.ValidBrokerName(name) {
		return errf("bad_request", "bad broker name %q", name)
	}
	key = strings.TrimSpace(key)
	if key == "" {
		if err := os.Remove(brokerKeyPath(name)); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(brokerKeyPath(name)), 0o700); err != nil {
		return err
	}
	return os.WriteFile(brokerKeyPath(name), []byte(key+"\n"), 0o600)
}

// connFor is the connection for a broker; ov, when given, stands in for the saved entry so the
// dashboard can test an address that has not been saved yet. The key is always the stored one.
func (b *Broker) connFor(name string, ov *config.Broker) (brokerConn, error) {
	if ov == nil {
		return b.brokerConn(name)
	}
	if !config.ValidBrokerName(name) || ov.Type != "unswarm" {
		return brokerConn{}, errf("bad_request", "bad broker %q", name)
	}
	return brokerConn{Name: name, Type: ov.Type, URL: ov.URL, Key: readBrokerKey(name)}, nil
}

// BrokerTest runs the backend's connection test against a broker's settings.
func (b *Broker) BrokerTest(name string, ov *config.Broker) (string, error) {
	c, err := b.connFor(name, ov)
	if err != nil {
		return "", err
	}
	out, err := unswarmRun(c, "config", "test")
	if err != nil {
		return "", fmt.Errorf("unswarm config test: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

const (
	runtimeReadyWait = 3 * time.Minute
	runtimePoll      = 3 * time.Second
)

// runtimeMu serialises starts and stops of managed runtimes, so a stop cannot land just after
// a new worker decided the runtime was ready.
var runtimeMu sync.Mutex

// managedLocked returns the runtime a model entry needs, or the zero value when it is not managed. An empty runtime in the config means the model's own name.
func (b *Broker) managedLocked(entry string) config.Managed {
	t := b.targetLocked(entry)
	if t.Def.Managed == nil || b.cfg.Brokers[t.Def.Managed.Broker].Type != "unswarm" {
		return config.Managed{}
	}
	m := *t.Def.Managed
	if m.Runtime == "" { // default: the runtime is named like the model
		m.Runtime = t.Model[strings.Index(t.Model, ":")+1:]
	}
	return m
}

// ensureModel makes sure a managed model's runtime is ready. It runs outside b.mu, before a worker
// starts, and is a no-op for unmanaged models.
func (b *Broker) ensureModel(entry string) error {
	b.mu.Lock()
	m := b.managedLocked(entry)
	b.mu.Unlock()
	if m.Runtime == "" {
		return nil
	}
	c, err := b.brokerConn(m.Broker)
	if err != nil {
		return err
	}
	runtimeMu.Lock()
	defer runtimeMu.Unlock()
	return ensureUnswarmRuntime(c, m.Runtime)
}

func ensureUnswarmRuntime(c brokerConn, rt string) error {
	status, err := unswarmStatus(c, rt)
	if err != nil {
		return err
	}
	if status == "ready" {
		return nil
	}
	if out, err := unswarmRun(c, "runtimes", "start", rt); err != nil {
		return fmt.Errorf("unswarm runtimes start %s: %v: %s", rt, err, out)
	}
	deadline := time.Now().Add(runtimeReadyWait)
	for time.Now().Before(deadline) {
		status, err = unswarmStatus(c, rt)
		if err != nil {
			return err
		}
		switch status {
		case "ready":
			return nil
		case "error":
			return fmt.Errorf("runtime %s went to error while starting", rt)
		}
		time.Sleep(runtimePoll)
	}
	return fmt.Errorf("runtime %s not ready after %s (status %q)", rt, runtimeReadyWait, status)
}

func unswarmStatus(c brokerConn, rt string) (string, error) {
	out, err := unswarmRun(c, "runtimes", "get", rt)
	if err != nil {
		return "", fmt.Errorf("unswarm runtimes get %s: %v: %s", rt, err, out)
	}
	var r struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return "", fmt.Errorf("unswarm runtimes get %s: unreadable output: %v", rt, err)
	}
	return r.Status, nil
}

// runtimeBusyLocked reports whether any worker occupies, or any reservation is held on, a model
// that uses runtime m (several models may share one runtime).
func (b *Broker) runtimeBusyLocked(m config.Managed) bool {
	for _, a := range b.agents {
		if a.State != "exited" && b.occupyingLocked(a) && b.managedLocked(a.modelEntry) == m {
			return true
		}
	}
	for _, r := range b.reserved {
		if b.managedLocked(r.entry) == m {
			return true
		}
	}
	return false
}

// unloadIfIdleLocked stops a managed model's runtime when no worker occupies any model on that
// runtime and none is reserved for one. Called under b.mu after a worker has stopped occupying
// its model. The stop runs in the background, after the check, so the lock is not held during
// the call.
func (b *Broker) unloadIfIdleLocked(entry string) {
	m := b.managedLocked(entry)
	if m.Runtime == "" || b.runtimeBusyLocked(m) {
		return
	}
	c, err := b.brokerConnLocked(m.Broker)
	if err != nil {
		log.Printf("agents-teams: cannot stop runtime %s: %v", m.Runtime, err)
		return
	}
	idle := b.cfg.Brokers[m.Broker].IdleStopDur()
	key := m.Broker + "\x00" + m.Runtime
	pendingMu.Lock()
	if pendingStops[key] { // a stop is already waiting for this runtime to go quiet
		pendingMu.Unlock()
		return
	}
	if b.ctx.Err() != nil { // shutting down: leave the runtime as it is
		pendingMu.Unlock()
		return
	}
	pendingStops[key] = true
	pendingMu.Unlock()
	b.bg.Add(1)
	go func() {
		defer b.bg.Done()
		b.stopWhenIdle(c, m, idle)
		pendingMu.Lock()
		delete(pendingStops, key)
		pendingMu.Unlock()
	}()
}

var (
	pendingMu    sync.Mutex
	pendingStops = map[string]bool{}
)

const stopIdlePoll = 10 * time.Second // how often to look again while the server is busy

// stopWhenIdle stops a runtime after it has been unused for the broker's idle_stop time: check it
// is idle, wait, check again, stop; if it got busy at either check, start over. "Idle" means no
// worker of ours, no request in flight and nothing queued for it on the server, whoever sent them.
// It gives up when one of our own workers comes back, since that worker keeps the runtime up.
func (b *Broker) stopWhenIdle(c brokerConn, m config.Managed, idle time.Duration) {
	// quiet reports (done, why): done when our own workers need the runtime again.
	quiet := func() (bool, string, error) {
		b.mu.Lock()
		busy := b.runtimeBusyLocked(m)
		b.mu.Unlock()
		if busy {
			return true, "", nil
		}
		why, err := unswarmInUse(c, m.Runtime)
		return false, why, err
	}
	for {
		if b.ctx.Err() != nil {
			return
		}
		runtimeMu.Lock()
		done, why, err := quiet()
		runtimeMu.Unlock()
		if done {
			return
		}
		if err != nil {
			log.Printf("agents-teams: not stopping runtime %s: %v", m.Runtime, err)
			return
		}
		if why != "" { // busy on the server: look again shortly
			if !b.sleep(stopIdlePoll) {
				return
			}
			continue
		}
		if !b.sleep(idle) { // idle now: it must stay that way for the whole delay
			return
		}
		runtimeMu.Lock()
		done, why, err = quiet()
		if done {
			runtimeMu.Unlock()
			return
		}
		if err != nil {
			runtimeMu.Unlock()
			log.Printf("agents-teams: not stopping runtime %s: %v", m.Runtime, err)
			return
		}
		if why != "" || b.ctx.Err() != nil {
			runtimeMu.Unlock()
			continue
		}
		out, serr := unswarmRun(c, "runtimes", "stop", m.Runtime)
		runtimeMu.Unlock()
		if serr != nil {
			log.Printf("agents-teams: unswarm runtimes stop %s: %v: %s", m.Runtime, serr, out)
			return
		}
		log.Printf("agents-teams: stopped runtime %s (idle for %s)", m.Runtime, idle)
		return
	}
}

// sleep waits d, or until the broker is closed (false).
func (b *Broker) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-b.ctx.Done():
		return false
	}
}

// unswarmInUse says what still uses a runtime on the server ("" = nothing): requests in flight on
// it, or queue entries processing or waiting for it. A waiting entry that names no runtime yet
// counts as using it, since it may be headed here.
func unswarmInUse(c brokerConn, rt string) (string, error) {
	out, err := unswarmRun(c, "runtimes", "get", rt)
	if err != nil {
		return "", fmt.Errorf("unswarm runtimes get %s: %v: %s", rt, err, out)
	}
	var r struct {
		ID           string `json:"id"`
		CurrentCount int    `json:"currentCount"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return "", fmt.Errorf("unswarm runtimes get %s: unreadable output: %v", rt, err)
	}
	if r.CurrentCount > 0 {
		return fmt.Sprintf("%d request(s) in flight", r.CurrentCount), nil
	}
	out, err = unswarmRun(c, "queue", "snapshot")
	if err != nil {
		return "", fmt.Errorf("unswarm queue snapshot: %v: %s", err, out)
	}
	var q struct {
		Processing []struct {
			RuntimeID string `json:"runtimeId"`
		} `json:"processing"`
		Waiting []struct {
			RuntimeID string `json:"runtimeId"`
		} `json:"waiting"`
	}
	if err := json.Unmarshal(out, &q); err != nil {
		return "", fmt.Errorf("unswarm queue snapshot: unreadable output: %v", err)
	}
	for _, it := range q.Processing {
		if it.RuntimeID == r.ID {
			return "a request is processing", nil
		}
	}
	for _, it := range q.Waiting {
		if it.RuntimeID == r.ID || it.RuntimeID == "" {
			return "a request is queued", nil
		}
	}
	return "", nil
}

// ManagedCheck reports a managed runtime's status ("ready", "starting", "error", ...) for the
// settings dialog. It does not start or stop anything.
func (b *Broker) ManagedCheck(broker, runtime string) (string, error) {
	if runtime == "" {
		return "", errf("bad_request", "runtime name is empty")
	}
	c, err := b.brokerConn(broker)
	if err != nil {
		return "", err
	}
	return unswarmStatus(c, runtime)
}

// RuntimeInfo is one runtime a broker offers, for the model picker.
type RuntimeInfo struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

// BrokerRuntimes lists the runtimes a broker offers (`unswarm runtimes list`).
func (b *Broker) BrokerRuntimes(name string, ov *config.Broker) ([]RuntimeInfo, error) {
	c, err := b.connFor(name, ov)
	if err != nil {
		return nil, err
	}
	out, err := unswarmRun(c, "runtimes", "list")
	if err != nil {
		return nil, fmt.Errorf("unswarm runtimes list: %v: %s", err, strings.TrimSpace(string(out)))
	}
	var t struct {
		Headers []string   `json:"headers"`
		Rows    [][]string `json:"rows"`
	}
	if err := json.Unmarshal(out, &t); err != nil {
		return nil, fmt.Errorf("unswarm runtimes list: unreadable output: %v", err)
	}
	ni, si := -1, -1
	for i, h := range t.Headers {
		switch strings.ToUpper(h) {
		case "NAME":
			ni = i
		case "STATUS":
			si = i
		}
	}
	if ni < 0 {
		return nil, fmt.Errorf("unswarm runtimes list: no NAME column")
	}
	rts := []RuntimeInfo{}
	for _, r := range t.Rows {
		if ni < len(r) {
			ri := RuntimeInfo{Name: r[ni]}
			if si >= 0 && si < len(r) {
				ri.Status = r[si]
			}
			rts = append(rts, ri)
		}
	}
	return rts, nil
}
