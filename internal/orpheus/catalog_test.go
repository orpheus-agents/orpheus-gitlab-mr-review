package orpheus

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

func catalogClient(t *testing.T, status int) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer key" {
			t.Error("missing auth")
		}
		if status != 200 {
			http.Error(w, "private details", status)
			return
		}
		name := r.URL.Query().Get("name")
		var item string
		switch r.URL.Path {
		case "/api/v1/profiles":
			harness := "codex"
			if name == "kimi" {
				harness = "opencode"
			}
			item = fmt.Sprintf(`{"name":%q,"active":%t,"account_active":%t,"harness":%q}`, name, name != "inactive", name != "disabled", harness)
		case "/api/v1/templates":
			harnesses := `["codex"]`
			if name == "both" {
				harnesses = `["codex","opencode"]`
			}
			item = fmt.Sprintf(`{"name":%q,"active":%t,"harnesses":%s}`, name, name != "retired", harnesses)
		default:
			t.Error(r.URL.Path)
		}
		if name == "missing" {
			item = ""
		}
		_, _ = fmt.Fprintf(w, `{"items":[%s],"next_cursor":null,"prev_cursor":null}`, item)
	}))
	t.Cleanup(server.Close)
	c, err := New(server.URL, "key", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestWorkflowCatalog(t *testing.T) {
	c := catalogClient(t, 200)
	workflows := []Selection{
		{ID: "first", Profile: "kimi", SandboxTemplate: "base"},
		{ID: "second", Profile: "disabled", SandboxTemplate: "both"},
		{ID: "good", Profile: "kimi", SandboxTemplate: "both"},
		{ID: "duplicate", Profile: "kimi", SandboxTemplate: "base"},
	}
	retry, err := c.CheckWorkflows(t.Context(), workflows)
	if retry || err == nil {
		t.Fatal(retry, err)
	}
	want := `workflow "first": base: profile "kimi", template "base": incompatible_harness (profile requires opencode)
workflow "second": base: profile "disabled", template "both": account_inactive
workflow "duplicate": base: profile "kimi", template "base": incompatible_harness (profile requires opencode)`
	if err.Error() != want {
		t.Fatalf("expected diagnostics in workflow order, got %v", err)
	}
	for _, tc := range []struct{ profile, template, code string }{
		{"missing", "both", "profile_not_found"}, {"inactive", "both", "profile_inactive"}, {"default", "missing", "template_not_found"}, {"default", "retired", "template_inactive"},
	} {
		retry, err := c.CheckWorkflows(t.Context(), []Selection{{ID: "test", Profile: tc.profile, SandboxTemplate: tc.template}})
		if retry || err == nil || !strings.Contains(err.Error(), tc.code) {
			t.Fatal(tc, err)
		}
	}
}

func TestCatalogUnavailability(t *testing.T) {
	for status, want := range map[int]bool{401: false, 403: false, 422: false, 408: true, 429: true, 503: true} {
		c := catalogClient(t, status)
		retry, err := c.CheckWorkflows(t.Context(), []Selection{{ID: "bot", Profile: "default", SandboxTemplate: "base"}})
		if retry != want || err == nil || strings.Contains(err.Error(), "private") || !strings.Contains(err.Error(), fmt.Sprint(status)) {
			t.Fatal(status, retry, err)
		}
	}
}

// A connection reset after HTTP 200 is a transport failure, even though
// the client wraps the read error in a catalog response error.
type resetCatalogBody struct{}

func (resetCatalogBody) Do(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(iotest.ErrReader(syscall.ECONNRESET))}, nil
}

func TestCatalogConnectionResetAfterHeaders(t *testing.T) {
	c := catalogClient(t, 200)
	original := c.api.Client
	c.api.Client = resetCatalogBody{}
	workflows := []Selection{{ID: "bot", Profile: "default", SandboxTemplate: "base"}}
	if retry, err := c.CheckWorkflows(t.Context(), workflows); err == nil || !retry {
		t.Fatal("expected retry", err)
	}
	c.api.Client = original
	if retry, err := c.CheckWorkflows(t.Context(), workflows); err != nil || retry {
		t.Fatal("expected recovery", err)
	}
}

func TestCatalogHTTP2Reset(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Error(r.Proto)
		}
		_, _ = io.WriteString(w, `{"items":[`)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	c := catalogClient(t, 200)
	original := c.api.Client
	endpoint := c.api.Server
	c.api.Client = server.Client()
	c.api.Server = server.URL + "/"
	workflows := []Selection{{ID: "bot", Profile: "default", SandboxTemplate: "base"}}
	if retry, err := c.CheckWorkflows(t.Context(), workflows); err == nil || !retry || !strings.Contains(err.Error(), "HTTP 200") {
		t.Fatal("expected interrupted response", err)
	}
	c.api.Server = endpoint
	c.api.Client = original
	if retry, err := c.CheckWorkflows(t.Context(), workflows); err != nil || retry {
		t.Fatal("expected recovery", err)
	}
}

type stalledTransport struct{ calls atomic.Int32 }

func (s *stalledTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	s.calls.Add(1)
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func TestCatalogRequestTimeout(t *testing.T) {
	c := catalogClient(t, 200)
	stalled := &stalledTransport{}
	c.api.Client = &http.Client{Transport: stalled, Timeout: time.Second}
	var workflows []Selection
	for i := range 5 {
		workflows = append(workflows, Selection{ID: fmt.Sprint(i), Profile: fmt.Sprint(i), SandboxTemplate: "base"})
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		retry, err := c.CheckWorkflows(t.Context(), workflows)
		if !retry || err == nil || time.Since(start) != 2*time.Second || stalled.calls.Load() != 5 {
			t.Fatal(retry, err, time.Since(start), stalled.calls.Load())
		}
	})
}

type catalogBody string

func (body catalogBody) Do(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, ContentLength: int64(len(body)), Body: io.NopCloser(strings.NewReader(string(body)))}, nil
}

func TestMalformedCatalog(t *testing.T) {
	c := catalogClient(t, 200)
	for body, wantRetry := range map[catalogBody]bool{`{"items":{}}`: false, `<html>`: false, `{}`: false, `{"items":[`: false, "": false} {
		c.api.Client = body
		retry, err := c.CheckWorkflows(t.Context(), []Selection{{ID: "bot", Profile: "default", SandboxTemplate: "base"}})
		if err == nil || retry != wantRetry {
			t.Error(body, err, retry)
		}
	}
}

type countingCatalog struct {
	client *http.Client
	calls  int
}

func (c *countingCatalog) Do(r *http.Request) (*http.Response, error) {
	c.calls++
	return c.client.Do(r)
}

func TestCatalogReusesPairsOnlyWithinOnePass(t *testing.T) {
	c := catalogClient(t, 200)
	counter := &countingCatalog{client: http.DefaultClient}
	c.api.Client = counter
	workflows := []Selection{{ID: "first", Profile: "default", SandboxTemplate: "base"}, {ID: "second", Profile: "default", SandboxTemplate: "base"}}
	for pass := 1; pass <= 2; pass++ {
		if _, err := c.CheckWorkflows(t.Context(), workflows); err != nil || counter.calls != pass*2 {
			t.Fatal(err, counter.calls)
		}
	}
}

func TestCatalogUntrustedCertificate(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("untrusted request reached handler") }))
	t.Cleanup(server.Close)
	c := catalogClient(t, 200)
	c.api.Server = server.URL + "/"
	retry, err := c.CheckWorkflows(t.Context(), []Selection{{ID: "test", Profile: "default", SandboxTemplate: "base"}})
	if retry || err == nil || !strings.Contains(err.Error(), "TLS certificate verification failed") || strings.Contains(err.Error(), server.URL) {
		t.Fatal(retry, err)
	}
}

type delayedCatalog struct{}

func (delayedCatalog) RoundTrip(r *http.Request) (*http.Response, error) {
	delay := 300 * time.Millisecond
	select {
	case <-r.Context().Done():
		return nil, r.Context().Err()
	case <-time.After(delay):
	}
	name := r.URL.Query().Get("name")
	return catalogBody(fmt.Sprintf(`{"items":[{"name":%q,"active":true,"account_active":true,"harness":"codex","harnesses":["codex"]}],"next_cursor":null,"prev_cursor":null}`, name)).Do(r)
}

func TestCatalogSchemeMismatch(t *testing.T) {
	c := catalogClient(t, 200)
	c.api.Server = strings.Replace(c.api.Server, "http://", "https://", 1)
	retry, err := c.CheckWorkflows(t.Context(), []Selection{{ID: "test", Profile: "default", SandboxTemplate: "base"}})
	if retry || err == nil || !strings.Contains(err.Error(), "URL scheme") || strings.Contains(err.Error(), c.api.Server) {
		t.Fatal(retry, err)
	}
}

func TestCatalogCredentials(t *testing.T) {
	for _, key := range []string{"private-token\nkey", "private-token\rkey", "private-token\x7f"} {
		_, err := New("https://core.example", key, time.Second)
		if err == nil || !strings.Contains(err.Error(), "ORPHEUS_API_KEY") || strings.Contains(err.Error(), "private-token") {
			t.Fatal(err)
		}
	}
}

func TestCatalogLimitsDecompressedChunkedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/profiles" {
			_, _ = io.WriteString(w, `{"items":[{"name":"default","active":true,"account_active":true,"harness":"codex"}],"next_cursor":null,"prev_cursor":null}`)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.(http.Flusher).Flush()
		stream := gzip.NewWriter(w)
		_, _ = io.WriteString(stream, `{"description":"`+strings.Repeat("x", maxCatalogBytes)+`","items":[],"next_cursor":null,"prev_cursor":null}`)
		_ = stream.Close()
	}))
	t.Cleanup(server.Close)
	c, err := New(server.URL, "key", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := c.CheckWorkflows(t.Context(), []Selection{{ID: "test", Profile: "default", SandboxTemplate: "base"}})
	if retry || err == nil || !strings.Contains(err.Error(), "templates catalog response exceeds 1 MiB") {
		t.Fatal(retry, err)
	}
}

type partiallyStalledCatalog struct{}

func (partiallyStalledCatalog) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasPrefix(r.URL.Query().Get("name"), "missing") {
		return catalogBody(`{"items":[],"next_cursor":null,"prev_cursor":null}`).Do(r)
	}
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func TestCatalogReservesTimeForQueuedWorkflows(t *testing.T) {
	c := catalogClient(t, 200)
	c.api.Client = &http.Client{Transport: partiallyStalledCatalog{}, Timeout: time.Second}
	workflows := []Selection{{ID: "first", Profile: "missing-first", SandboxTemplate: "base"}}
	for i := range 4 {
		workflows = append(workflows, Selection{ID: fmt.Sprint(i), Profile: fmt.Sprint(i), SandboxTemplate: "base"})
	}
	workflows = append(workflows, Selection{ID: "last", Profile: "missing", SandboxTemplate: "base"})
	synctest.Test(t, func(t *testing.T) {
		retry, err := c.CheckWorkflows(t.Context(), workflows)
		if retry || err == nil || strings.Count(err.Error(), "profile_not_found") != 2 || strings.Count(err.Error(), "selection not verified") != 4 {
			t.Fatal(retry, err)
		}
	})
}

func TestQueuedPairsKeepTheirRequestTimeout(t *testing.T) {
	c := catalogClient(t, 200)
	c.api.Client = &http.Client{Transport: delayedCatalog{}, Timeout: time.Second}
	var workflows []Selection
	for i := range 5 {
		workflows = append(workflows, Selection{ID: fmt.Sprint(i), Profile: fmt.Sprint(i), SandboxTemplate: "slow"})
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		if retry, err := c.CheckWorkflows(t.Context(), workflows); retry || err != nil {
			t.Fatal(retry, err)
		}
		if elapsed := time.Since(start); elapsed != 1200*time.Millisecond {
			t.Fatal(elapsed)
		}
	})
}

func TestShutdownCancelsCatalogQueue(t *testing.T) {
	c := catalogClient(t, 200)
	stalled := &stalledTransport{}
	c.api.Client = &http.Client{Transport: stalled, Timeout: time.Minute}
	var workflows []Selection
	for i := range 5 {
		workflows = append(workflows, Selection{ID: fmt.Sprint(i), Profile: fmt.Sprint(i), SandboxTemplate: "base"})
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { _, err := c.CheckWorkflows(ctx, workflows); done <- err }()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || time.Since(start) != 0 || stalled.calls.Load() != 4 {
			t.Fatal(err, time.Since(start), stalled.calls.Load())
		}
	})
}
