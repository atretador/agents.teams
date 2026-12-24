package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestLostIdentityMatchesABrokerRestart(t *testing.T) {
	for _, m := range []string{`not_found: unknown or exited agent "claude-77" (register first)`, "register first"} {
		if !lostIdentity(errors.New(m)) {
			t.Fatalf("%q should count as a lost identity", m)
		}
	}
	if lostIdentity(errors.New("denied: only the user")) {
		t.Fatal("an ordinary error is not a lost identity")
	}
}

// fakeBroker answers register with an id per session and records who called what.
func fakeBroker(t *testing.T) (socket string, calls func() []string) {
	t.Helper()
	var mu sync.Mutex
	var log []string
	socket = filepath.Join(t.TempDir(), "s")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct {
			Method string
			Params struct{ Session string }
		}
		json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		log = append(log, r.Header.Get("X-AT-Agent")+" "+m.Method)
		mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"result": map[string]string{"agent_id": "agent-" + m.Params.Session}})
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return socket, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), log...) }
}

func TestEachOpencodeSessionSpeaksForItself(t *testing.T) {
	t.Setenv("AT_HARNESS", "opencode")
	t.Setenv("AT_AGENT_ID", "")
	socket, calls := fakeBroker(t)
	in := `{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"
	for i, ses := range []string{"ses_a", "ses_b", "ses_a"} {
		in += fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"at_inbox","arguments":{},"_meta":{"ai.opencode/sessionID":%q}}}`+"\n", i, ses)
	}
	var out bytes.Buffer
	if err := Run(context.Background(), socket, strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	n := map[string]int{}
	for _, c := range calls() {
		n[c]++
	}
	want := map[string]int{" register": 2, "agent-ses_a inbox": 2, "agent-ses_b inbox": 1} // and no unregister: sessions outlive the shim
	if !reflect.DeepEqual(n, want) {
		t.Fatalf("calls = %v, want %v", n, want)
	}
}

func TestWorkDirIgnoresAnInheritedPWD(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	os.Symlink(real, link)
	t.Chdir(real)
	t.Setenv("PWD", t.TempDir())
	if got := workDir(); got != real {
		t.Fatalf("another folder's PWD: %s", got)
	}
	t.Setenv("PWD", link)
	if got := workDir(); got != link {
		t.Fatalf("a symlink to it: %s", got)
	}
}
