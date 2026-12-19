package adapter

import "testing"

func TestProviderErrorKind(t *testing.T) {
	cases := map[string]string{
		// seen from real workers
		"server_error: Upstream request failed: Endpoint is unavailable.":                                           ProviderUnavailable,
		"Free usage limit reached. This workspace has OpenCode Go: switch to an OpenCode Go model to keep going":    ProviderQuota,
		"Free usage limit reached. Connect a provider or subscribe to OpenCode Go to keep going, or switch models.": ProviderQuota,
		"The 'no-such-model-xyz' model is not supported when using Codex with a ChatGPT account.":                   ProviderModel,
		`API Error: 529 {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`:                ProviderUnavailable,
		`API Error: 429 {"type":"error","error":{"type":"rate_limit_error","message":"Number of request tokens"}}`:  ProviderRateLimit,
		"429 Too Many Requests":                                   ProviderRateLimit,
		"502 Bad Gateway":                                         ProviderUnavailable,
		"Invalid API key · Please run /login":                     ProviderAuth,
		"connect ECONNREFUSED 127.0.0.1:8080":                     ProviderUnavailable,
		"Model gpt-x not found":                                   ProviderModel,
		"No endpoints found for qwen/qwen3-coder:free.":           ProviderModel,
		"You exceeded your current quota, please check your plan": ProviderQuota,
		// not provider errors: the task or the tooling failed
		"Failed to execute statement": ProviderNone,
		"Location not found: /home/u/.local/share/agents-teams/worktrees/Tower-t-108": ProviderNone,
		"token budget of 1000 used up": ProviderNone,
		"tests failed: 3 of 500 cases": ProviderNone,
		"":                             ProviderNone,
	}
	for in, want := range cases {
		if got := ProviderErrorKind(in); got != want {
			t.Errorf("ProviderErrorKind(%q) = %q, want %q", in, got, want)
		}
	}
}

const ProviderNone = ""
