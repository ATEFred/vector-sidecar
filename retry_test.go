// retry_test.go: when the upstream stream dies before the child hears a
// single word, the sidecar must silently re-issue the request once.
package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func readAllSSE(rc io.Reader) string {
	b, _ := io.ReadAll(rc)
	return string(b)
}

func TestRetryWhenStreamDanglesTag(t *testing.T) {
	withTestMem(t)
	// upstream dies mid-tag: no sentence terminator => nothing emitted
	first := `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"It{{think"}}]}` + "\n\n"
	calls := 0
	replay := func() (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200,
			Body: io.NopCloser(strings.NewReader(sseStream("I see zero fingers!")))}, nil
	}
	got := readAllSSE(fixSSEBodyRetry(
		io.NopCloser(strings.NewReader(first)),
		&reqMeta{UserText: "how many fingers", retryBody: []byte(`{}`)},
		replay))
	if calls != 1 {
		t.Errorf("replay calls = %d, want 1", calls)
	}
	if strings.Contains(got, "think") {
		t.Errorf("dying stream leaked: %s", got)
	}
	if !strings.Contains(got, "I see zero fingers!") {
		t.Errorf("retry content missing: %s", got)
	}
	if strings.Count(got, "[DONE]") != 1 {
		t.Errorf("want exactly one [DONE]: %s", got)
	}
}

func TestNoRetryAfterSpeech(t *testing.T) {
	withTestMem(t)
	// first sentence completes (gets emitted) before the stream dies
	first := sseStream("Hello dear friend.")[:len(sseStream("Hello dear friend."))-len("\ndata: [DONE]\n\n")]
	first = strings.Replace(first, "Hello dear friend.", "Hello dear friend. And the rest {{gone", 1)
	calls := 0
	replay := func() (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200,
			Body: io.NopCloser(strings.NewReader(sseStream("IGNORED SECOND VOICE")))}, nil
	}
	got := readAllSSE(fixSSEBodyRetry(
		io.NopCloser(strings.NewReader(first)),
		&reqMeta{UserText: "hi", retryBody: []byte(`{}`)},
		replay))
	if calls != 0 {
		t.Errorf("must NOT retry after speech started, calls=%d", calls)
	}
	if !strings.Contains(got, "Hello dear friend.") {
		t.Errorf("first sentence lost: %s", got)
	}
}

func TestNoReplayConfiguredFailsOpen(t *testing.T) {
	withTestMem(t)
	first := `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"It{{think"}}]}` + "\n\n"
	got := readAllSSE(fixSSEBodyRetry(
		io.NopCloser(strings.NewReader(first)),
		&reqMeta{UserText: "how many fingers"}, nil))
	if !strings.Contains(got, "It") {
		t.Errorf("fail-open should still flush partial content: %s", got)
	}
}
