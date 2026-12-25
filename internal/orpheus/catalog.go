package orpheus

import (
	"context"
	"crypto/tls"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"sync"

	api "github.com/orpheus-agents/orpheus/client"
)

// Selection is the effective profile and template of one review workflow.
type Selection struct {
	ID, Profile, SandboxTemplate string
}

// One exact lookup contains at most one record, including at most 65,536
// instruction characters. Bound the decoded response even for chunked gzip.
const maxCatalogBytes = 1 << 20

type catalogHTTP struct{ api.HttpRequestDoer }

func (h catalogHTTP) Do(r *http.Request) (*http.Response, error) {
	response, err := h.HttpRequestDoer.Do(r)
	if err != nil {
		return nil, err
	}
	response.Body = http.MaxBytesReader(nil, response.Body, maxCatalogBytes)
	return response, nil
}

// CheckWorkflows reports every invalid selection. Retry only when all failures
// are transient. A bad configuration must not wait for a restart indefinitely.
func (c *Client) CheckWorkflows(ctx context.Context, workflows []Selection) (retry bool, err error) {
	client := *c.api
	client.Client = catalogHTTP{client.Client}
	type pair struct{ profile, template string }
	type check struct {
		pair
		err error
	}
	byPair := make(map[pair]*check)
	var checks []*check
	for _, w := range workflows {
		key := pair{w.Profile, w.SandboxTemplate}
		entry := byPair[key]
		if entry == nil {
			entry = &check{pair: key}
			byPair[key] = entry
			checks = append(checks, entry)
		}
	}
	// HTTP_TIMEOUT_SECONDS applies to each of the two exact lookups. A pair
	// waiting for a slot does not consume any of its request timeout.
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for _, entry := range checks {
		if ctx.Err() != nil {
			break
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if ctx.Err() == nil {
				entry.err = client.ValidateProfileTemplate(ctx, entry.profile, entry.template)
			}
		})
	}
	wg.Wait()
	var failures []error
	permanent := false
	for _, w := range workflows {
		entry := byPair[pair{w.Profile, w.SandboxTemplate}]
		if entry.err == nil {
			continue
		}
		reason, retry := catalogFailure(entry.err)
		permanent = permanent || !retry
		failures = append(failures, fmt.Errorf("workflow %q: base: profile %q, template %q: %s", w.ID, entry.profile, entry.template, reason))
	}
	if ctx.Err() != nil {
		failures = append(failures, ctx.Err())
	}
	return len(failures) > 0 && !permanent, errors.Join(failures...)
}

// Catalog bodies and transport errors can include sensitive data.
func catalogFailure(err error) (reason string, retry bool) {
	if errors.Is(err, context.DeadlineExceeded) {
		return "catalog lookup timed out; selection not verified", true
	}
	if errors.Is(err, http.ErrSchemeMismatch) {
		return "Orpheus URL scheme does not match the endpoint", false
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return "Orpheus TLS certificate verification failed", false
	}
	if rejected, ok := errors.AsType[*api.ProfileTemplateError](err); ok {
		if rejected.Code == api.IncompatibleHarness {
			return fmt.Sprintf("incompatible_harness (profile requires %s)", rejected.Harness), false
		}
		return string(rejected.Code), false
	}
	if response, ok := errors.AsType[*api.CatalogResponseError](err); ok {
		status := response.StatusCode
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return response.Catalog + " catalog response exceeds 1 MiB", false
		}
		if status == http.StatusOK && response.Unwrap() != nil {
			// HTTP/2 stream resets need not implement net.Error. Retry interrupted
			// reads, but fail on complete, malformed catalog responses.
			_, syntax := errors.AsType[*jsontext.SyntacticError](err)
			_, semantic := errors.AsType[*json.SemanticError](err)
			return response.Error(), !syntax && !semantic
		}
		return response.Error(), status >= 500 || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests
	}
	return "Orpheus catalog unavailable", true
}
