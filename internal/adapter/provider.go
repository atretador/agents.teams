package adapter

import (
	"regexp"
	"strings"
)

// Provider error kinds: the model's provider could not serve it, so the work itself is not at
// fault and another model can carry on. Anything else (a tool failing, a missing worktree, a
// budget) is not a provider error.
const (
	ProviderAuth        = "auth"        // the key or login was refused
	ProviderQuota       = "quota"       // a usage limit or out of credit
	ProviderRateLimit   = "rate_limit"  // too many requests right now
	ProviderModel       = "model"       // the model name is unknown or not offered
	ProviderUnavailable = "unavailable" // endpoint down, overloaded, 5xx, network
)

var (
	// a bare number is too common in error text ("3 of 500 cases"): only a code that leads the
	// message or follows status/http/error/code counts
	statusCode    = regexp.MustCompile(`(?:^\s*|(?:status|http|error|code)[^0-9a-z]{0,12})(429|500|502|503|504|520|521|522|524|529)\b`)
	authCode      = regexp.MustCompile(`(?:^\s*|(?:status|http|error|code)[^0-9a-z]{0,12})(401|403)\b`)
	providerRules = []struct {
		kind  string
		match func(s string) bool
	}{
		{ProviderAuth, anyOf("unauthorized", "invalid api key", "invalid_api_key", "invalid x-api-key", "authentication_error",
			"authentication failed", "not logged in", "please run /login", "api key not valid", "permission_denied")},
		{ProviderQuota, anyOf("usage limit", "quota", "insufficient credit", "insufficient_quota", "insufficient balance",
			"credit balance", "out of credits", "billing", "payment required", "exceeded your current", "spending limit")},
		{ProviderRateLimit, anyOf("rate limit", "rate_limit", "ratelimit", "rate-limit", "too many requests")},
		{ProviderModel, func(s string) bool {
			return strings.Contains(s, "no endpoints found") || strings.Contains(s, "model") && anyOf("not found", "not supported", "does not exist", "unknown model",
				"no such model", "invalid model", "model_not_found", "unsupported model", "is not available")(s)
		}},
		{ProviderUnavailable, anyOf("upstream", "unavailable", "overloaded", "server_error", "server error", "internal error",
			"bad gateway", "gateway timeout", "service error", "api_error", "api error", "connection refused", "econnrefused",
			"econnreset", "connection reset", "connection error", "fetch failed", "socket hang up", "network error",
			"etimedout", "request timed out", "timed out waiting", "no response from", "provider returned error")},
	}
)

func anyOf(subs ...string) func(string) bool {
	return func(s string) bool {
		for _, x := range subs {
			if strings.Contains(s, x) {
				return true
			}
		}
		return false
	}
}

// ProviderErrorKind says whether an error a harness reported is a provider failure, and which:
// one of the Provider* kinds, or "" when it is not (the task itself failed). Pass the error text
// only, never the model's own reply.
func ProviderErrorKind(errText string) string {
	s := strings.ToLower(errText)
	if strings.TrimSpace(s) == "" {
		return ""
	}
	for _, r := range providerRules {
		if r.match(s) {
			return r.kind
		}
	}
	if authCode.MatchString(s) {
		return ProviderAuth
	}
	if m := statusCode.FindStringSubmatch(s); m != nil {
		if m[1] == "429" {
			return ProviderRateLimit
		}
		return ProviderUnavailable
	}
	return ""
}
