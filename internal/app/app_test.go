package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/orpheus-agents/orpheus-gitlab-mr-review/internal/config"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type serviceStub struct {
	run  func(ctx context.Context) error
	stop func(ctx context.Context) error
}

func TestNewRegistersIndependentWatcherAndReconcilerServices(t *testing.T) {
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer orpheus-token" {
			t.Error("missing access key")
		}
		switch r.URL.RequestURI() {
		case "/api/v1/profiles?name=review-profile":
			_, _ = w.Write([]byte(`{"items":[{"name":"review-profile","active":true,"account_active":true,"harness":"codex"}],"next_cursor":null,"prev_cursor":null}`))
		case "/api/v1/templates?name=review-sandbox":
			_, _ = w.Write([]byte(`{"items":[{"name":"review-sandbox","active":true,"harnesses":["codex","opencode"]}],"next_cursor":null,"prev_cursor":null}`))
		case "/api/v1/profiles?name=missing":
			_, _ = w.Write([]byte(`{"items":[],"next_cursor":null,"prev_cursor":null}`))
		default:
			t.Error(r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(catalog.Close)
	instructionsPath := filepath.Join(t.TempDir(), "instructions.md")
	require.NoError(t, os.WriteFile(instructionsPath, []byte("---\nid: project-review\nprofile: review-profile\nsandbox_template: review-sandbox\nservices: []\n---\n# Project policy\n\nReview the pinned diff.\n"), 0o600))
	for _, item := range []struct{ id, scope string }{{"first", "21"}, {"second", "22"}} {
		rule := "---\nid: " + item.id + "\nproject_ids: [" + item.scope + "]\nprofile: missing\nsandbox_template: review-sandbox\nservices: []\n---\nReview the diff.\n"
		require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(instructionsPath), item.id+".md"), []byte(rule), 0o600))
	}
	application, err := New(config.Config{
		WorkflowsDir:           filepath.Dir(instructionsPath),
		LogLevel:               "debug",
		HTTPTimeout:            time.Second,
		PollInterval:           time.Minute,
		ShutdownTimeout:        time.Second,
		RunTimeout:             time.Hour,
		HookTimeout:            time.Minute,
		MaxSessionRequestBytes: 1 << 20,
		ReconcileWorkerCount:   3,
		ReconcileQueueCapacity: 12,
		MaxConcurrentReviews:   5,
		GitLab: config.GitLab{
			BaseURL: "https://gitlab.example.com",
			Token:   "gitlab-token",
		},
		Orpheus: config.Orpheus{
			BaseURL: catalog.URL,
			APIKey:  "orpheus-token",
		},
	})
	require.NoError(t, err)
	t.Cleanup(application.Close)

	require.Len(t, application.services, 2)
	// A valid default must not allow either service to start with invalid scoped rules.
	for i := range application.services {
		application.services[i].service = serviceStub{}
	}
	err = application.Run(t.Context())
	require.ErrorContains(t, err, `workflow "first": base: profile "missing", template "review-sandbox": profile_not_found`)
	require.ErrorContains(t, err, `workflow "second": base: profile "missing", template "review-sandbox": profile_not_found`)
	require.NotContains(t, err.Error(), "review-profile")
	require.Equal(t, "review reconciler", application.services[0].name)
	require.Equal(t, "merge request watcher", application.services[1].name)
}

func (s serviceStub) Run(ctx context.Context) error {
	return s.run(ctx)
}

func (s serviceStub) Stop(ctx context.Context) error {
	return s.stop(ctx)
}

func TestRunStartsAndStopsAllServices(t *testing.T) {
	started := make(chan string, 2)
	stopped := make(chan string, 2)
	newService := func(name string) serviceStub {
		return serviceStub{
			run: func(ctx context.Context) error {
				started <- name
				<-ctx.Done()
				return nil
			},
			stop: func(ctx context.Context) error {
				require.NoError(t, ctx.Err())
				stopped <- name
				return nil
			},
		}
	}
	application := &App{
		checkWorkflows: func(context.Context, int) (bool, error) { return false, nil },
		logger:         zap.NewNop(),
		services: []namedService{
			{name: "first", service: newService("first")},
			{name: "second", service: newService("second")},
		},
		shutdownTimeout: time.Second,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- application.Run(ctx)
	}()

	require.ElementsMatch(t, []string{"first", "second"}, []string{<-started, <-started})
	cancel()

	require.NoError(t, <-done)
	require.ElementsMatch(t, []string{"first", "second"}, []string{<-stopped, <-stopped})
}

func TestRunStopsAllServicesAfterRunError(t *testing.T) {
	wantErr := errors.New("run failed")
	stopped := make(chan string, 2)
	application := &App{
		checkWorkflows: func(context.Context, int) (bool, error) { return false, nil },
		logger:         zap.NewNop(),
		services: []namedService{
			{
				name: "failed",
				service: serviceStub{
					run: func(context.Context) error { return wantErr },
					stop: func(context.Context) error {
						stopped <- "failed"
						return nil
					},
				},
			},
			{
				name: "peer",
				service: serviceStub{
					run: func(ctx context.Context) error {
						<-ctx.Done()
						return nil
					},
					stop: func(context.Context) error {
						stopped <- "peer"
						return nil
					},
				},
			},
		},
		shutdownTimeout: time.Second,
	}

	err := application.Run(context.Background())

	require.ErrorIs(t, err, wantErr)
	require.ErrorContains(t, err, "run failed")
	require.ElementsMatch(t, []string{"failed", "peer"}, []string{<-stopped, <-stopped})
}

func TestCatalogWaitBeforeStartingServices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, shutdown := range []bool{false, true} {
			ctx, cancel := context.WithCancel(t.Context())
			start := time.Now()
			var calls int
			started := make(chan struct{}, 1)
			logs, entries := observer.New(zap.ErrorLevel)
			app := App{logger: zap.New(logs), shutdownTimeout: time.Second,
				checkWorkflows: func(context.Context, int) (bool, error) {
					calls++
					if calls <= 2 {
						return true, errors.New("temporary outage")
					}
					return false, nil
				},
				services: []namedService{{name: "worker", service: serviceStub{
					run:  func(ctx context.Context) error { started <- struct{}{}; <-ctx.Done(); return nil },
					stop: func(context.Context) error { return nil },
				}}},
			}
			done := make(chan error, 1)
			go func() { done <- app.Run(ctx) }()
			synctest.Wait()
			require.Empty(t, started)
			if !shutdown {
				time.Sleep(10 * time.Second)
				synctest.Wait()
				require.Len(t, started, 1)
			}
			cancel()
			require.NoError(t, <-done)
			require.Equal(t, 1, entries.Len())
			require.Equal(t, "waiting for Orpheus catalogs", entries.All()[0].Message)
			if shutdown {
				require.Equal(t, 1, calls)
				require.Zero(t, time.Since(start))
			} else {
				require.Equal(t, 3, calls)
			}
		}
	})
}
