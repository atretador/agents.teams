package mcp

import (
	"errors"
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
