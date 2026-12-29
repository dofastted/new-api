package channel

import (
	"net/http"
	"strings"
)

func connectionFields(h http.Header) map[string]bool {
	fields := make(map[string]bool)
	for _, v := range h.Values("Connection") {
		for _, k := range strings.Split(v, ",") {
			fields[http.CanonicalHeaderKey(strings.TrimSpace(k))] = true
		}
	}
	return fields
}

// Never forward an arbitrary SDK prefix. New headers must be reviewed before
// they can cross the channel's credential boundary.
var claudeClientFields = []string{
	"Accept", "Content-Type", "User-Agent", "X-App", "Anthropic-Beta", "Anthropic-Version",
	"X-Stainless-Lang", "X-Stainless-Package-Version", "X-Stainless-Os", "X-Stainless-Arch",
	"X-Stainless-Runtime", "X-Stainless-Runtime-Version", "X-Stainless-Retry-Count", "X-Stainless-Timeout",
	"X-Stainless-Helper-Method", "X-Client-Request-Id", "X-Claude-Code-Session-Id",
	"X-Claude-Code-Agent-Id", "X-Claude-Code-Request-Class",
}

func CopyClaudeClientHeaders(dst, src http.Header) {
	hop := connectionFields(src)
	for _, k := range claudeClientFields {
		if hop[k] {
			dst.Del(k)
			continue
		}
		if values := src.Values(k); len(values) > 0 {
			dst[k] = append([]string(nil), values...)
		}
	}
	// Suppress net/http's synthetic User-Agent when the client omitted it.
	if dst.Get("User-Agent") == "" {
		dst.Set("User-Agent", "")
	}
}

func setNativeHeaders(dst, src http.Header, stream bool) {
	// A previous retry may already have prepared standard SSE headers.
	for _, k := range []string{"Connection", "Transfer-Encoding", "Content-Length", "Content-Encoding", "Content-Type", "Trailer"} {
		dst.Del(k)
	}
	hop := connectionFields(src)
	for name, values := range src {
		name = http.CanonicalHeaderKey(name)
		if hop[name] {
			continue
		}
		k := strings.ToLower(name)
		switch {
		case k == "content-type", k == "cache-control", k == "retry-after", k == "request-id", k == "x-request-id",
			k == "openai-processing-ms", k == "openai-version", strings.HasPrefix(k, "x-ratelimit-"), strings.HasPrefix(k, "anthropic-ratelimit-"):
			dst[name] = append([]string(nil), values...)
		}
	}
	if stream {
		if dst.Get("Content-Type") == "" {
			dst.Set("Content-Type", "text/event-stream")
		}
		if dst.Get("Cache-Control") == "" {
			dst.Set("Cache-Control", "no-cache")
		}
		dst.Set("X-Accel-Buffering", "no")
	}
}
