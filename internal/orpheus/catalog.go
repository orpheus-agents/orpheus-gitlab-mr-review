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
	"sync/atomic"
	"time"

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
func (c *Client) CheckWorkflows(ctx context.Context, timeout time.Duration, attempt int, workflows []Selection) (retry bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := *c.api
	client.Client = catalogHTTP{client.Client}
	type pair struct{ profile, template string }
	type check struct {
		pair
		reason string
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
	// Rotate the first batch on retries so stalled lookups cannot starve
	// later workflows. Report results in the original definition order.
	deadline, _ := ctx.Deadline()
	var permanent atomic.Bool
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for i := range checks {
		entry := checks[(i+attempt*cap(slots))%len(checks)]
		if ctx.Err() != nil {
			break
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if ctx.Err() == nil {
				// After a permanent failure this slot may be the only one
				// still making progress. Share its time with all remaining pairs.
				pairCtx := ctx
				if remaining := len(checks) - i; permanent.Load() && remaining > 1 {
					var stop context.CancelFunc
					pairCtx, stop = context.WithTimeout(ctx, time.Until(deadline)/time.Duration(remaining))
					defer stop()
				}
				if err := client.ValidateProfileTemplate(pairCtx, entry.profile, entry.template); err != nil {
					reason, retry := catalogFailure(err)
					entry.reason = reason
					if !retry {
						permanent.Store(true)
					}
				}
			}
		})
	}
	wg.Wait()
	var failures []error
	for _, w := range workflows {
		entry := byPair[pair{w.Profile, w.SandboxTemplate}]
		if entry.reason == "" {
			continue
		}
		failures = append(failures, fmt.Errorf("workflow %q: base: profile %q, template %q: %s", w.ID, entry.profile, entry.template, entry.reason))
	}
	if ctx.Err() != nil {
		failures = append(failures, ctx.Err())
	}
	return len(failures) > 0 && !permanent.Load(), errors.Join(failures...)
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
