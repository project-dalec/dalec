package testenv

import (
	"context"
	"errors"
	"testing"

	gwclient "github.com/moby/buildkit/frontend/gateway/client"
	"gotest.tools/v3/assert"
)

func TestRunBuildWithRetry(t *testing.T) {
	t.Run("retries with fresh build on transient buildkit state error", func(t *testing.T) {
		var builds int
		var gotRes *gwclient.Result
		wantRes := gwclient.NewResult()

		err := runBuildWithRetry(t.Context(), t, 2, 0,
			func(ctx context.Context, buildFn gwclient.BuildFunc) error {
				builds++
				// Each build simulates a distinct BuildKit solver.Job: once a solve
				// fails on this job, retrying on the same gateway would keep failing.
				jobFailed := false
				jobAttempt := builds
				gwc := &stubSolveClient{
					solveFn: func(ctx context.Context, req gwclient.SolveRequest) (*gwclient.Result, error) {
						if jobFailed || jobAttempt == 1 {
							jobFailed = true
							return nil, errors.New("failed to compute cache key: failed to get state for index 0 on copy / /\nstack line")
						}
						return wantRes, nil
					},
				}
				_, err := buildFn(ctx, gwc)
				return err
			},
			nil,
			func(ctx context.Context, gwc gwclient.Client) {
				res, err := gwc.Solve(ctx, gwclient.SolveRequest{})
				assert.NilError(t, err)
				gotRes = res
			},
		)

		assert.NilError(t, err)
		assert.Equal(t, gotRes, wantRes)
		assert.Equal(t, builds, 2)
	})

	t.Run("retries inconsistent graph state error across fresh builds", func(t *testing.T) {
		var builds int
		var gotRes *gwclient.Result
		wantRes := gwclient.NewResult()

		err := runBuildWithRetry(t.Context(), t, 2, 0,
			func(ctx context.Context, buildFn gwclient.BuildFunc) error {
				builds++
				jobAttempt := builds
				gwc := &stubSolveClient{
					solveFn: func(ctx context.Context, req gwclient.SolveRequest) (*gwclient.Result, error) {
						if jobAttempt <= 2 {
							return nil, errors.New("failed to get edge: inconsistent graph state")
						}
						return wantRes, nil
					},
				}
				_, err := buildFn(ctx, gwc)
				return err
			},
			nil,
			func(ctx context.Context, gwc gwclient.Client) {
				res, err := gwc.Solve(ctx, gwclient.SolveRequest{})
				assert.NilError(t, err)
				gotRes = res
			},
		)

		assert.NilError(t, err)
		assert.Equal(t, gotRes, wantRes)
		assert.Equal(t, builds, 3)
	})

	t.Run("does not retry non-matching error", func(t *testing.T) {
		var builds int
		wantErr := errors.New("process exited with code 1")
		var gotErr error

		err := runBuildWithRetry(t.Context(), t, 2, 0,
			func(ctx context.Context, buildFn gwclient.BuildFunc) error {
				builds++
				gwc := &stubSolveClient{
					solveFn: func(ctx context.Context, req gwclient.SolveRequest) (*gwclient.Result, error) {
						return nil, wantErr
					},
				}
				_, err := buildFn(ctx, gwc)
				return err
			},
			nil,
			func(ctx context.Context, gwc gwclient.Client) {
				_, gotErr = gwc.Solve(ctx, gwclient.SolveRequest{})
			},
		)

		assert.NilError(t, err)
		assert.ErrorIs(t, gotErr, wantErr)
		assert.Equal(t, builds, 1)
	})

	t.Run("stops after max retries and returns final error to caller", func(t *testing.T) {
		var builds int
		wantErr := errors.New("failed to compute cache key: failed to get state for index 0 on copy / /")
		var gotErr error

		err := runBuildWithRetry(t.Context(), t, 2, 0,
			func(ctx context.Context, buildFn gwclient.BuildFunc) error {
				builds++
				gwc := &stubSolveClient{
					solveFn: func(ctx context.Context, req gwclient.SolveRequest) (*gwclient.Result, error) {
						return nil, wantErr
					},
				}
				_, err := buildFn(ctx, gwc)
				return err
			},
			nil,
			func(ctx context.Context, gwc gwclient.Client) {
				_, gotErr = gwc.Solve(ctx, gwclient.SolveRequest{})
			},
		)

		assert.NilError(t, err)
		assert.ErrorIs(t, gotErr, wantErr)
		assert.Equal(t, builds, 3)
	})

	t.Run("respects canceled context", func(t *testing.T) {
		var builds int
		ctx, cancel := context.WithCancel(t.Context())
		wantErr := errors.New("failed to compute cache key: failed to get state for index 0 on copy / /")
		var gotErr error

		err := runBuildWithRetry(ctx, t, 2, 0,
			func(ctx context.Context, buildFn gwclient.BuildFunc) error {
				builds++
				gwc := &stubSolveClient{
					solveFn: func(ctx context.Context, req gwclient.SolveRequest) (*gwclient.Result, error) {
						cancel()
						return nil, wantErr
					},
				}
				_, err := buildFn(ctx, gwc)
				return err
			},
			nil,
			func(ctx context.Context, gwc gwclient.Client) {
				_, gotErr = gwc.Solve(ctx, gwclient.SolveRequest{})
			},
		)

		assert.NilError(t, err)
		assert.ErrorIs(t, gotErr, wantErr)
		assert.Equal(t, builds, 1)
	})

	t.Run("does not panic when Solve is called from a child goroutine", func(t *testing.T) {
		var builds int
		wantErr := errors.New("failed to compute cache key: failed to get state for index 0 on copy / /")
		var gotErr error

		err := runBuildWithRetry(t.Context(), t, 2, 0,
			func(ctx context.Context, buildFn gwclient.BuildFunc) error {
				builds++
				gwc := &stubSolveClient{
					solveFn: func(ctx context.Context, req gwclient.SolveRequest) (*gwclient.Result, error) {
						return nil, wantErr
					},
				}
				_, err := buildFn(ctx, gwc)
				return err
			},
			nil,
			func(ctx context.Context, gwc gwclient.Client) {
				t.Run("subtest", func(t *testing.T) {
					_, gotErr = gwc.Solve(ctx, gwclient.SolveRequest{})
				})
			},
		)

		assert.NilError(t, err)
		assert.ErrorIs(t, gotErr, wantErr)
		assert.Equal(t, builds, 1)
	})
}

type stubSolveClient struct {
	gwclient.Client
	solveFn func(ctx context.Context, req gwclient.SolveRequest) (*gwclient.Result, error)
}

func (s *stubSolveClient) Solve(ctx context.Context, req gwclient.SolveRequest) (*gwclient.Result, error) {
	return s.solveFn(ctx, req)
}
