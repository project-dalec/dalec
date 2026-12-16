package testenv

import (
	"bytes"
	"context"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	gwclient "github.com/moby/buildkit/frontend/gateway/client"
)

const (
	defaultMaxSolveRetries = 5
	defaultRetryBaseDelay  = 250 * time.Millisecond
)

type retryBuildSignal struct {
	err error
}

type buildAttemptFunc func(ctx context.Context, buildFn gwclient.BuildFunc) error

// runBuildWithRetry executes a BuildKit build callback and retries with a fresh
// build (and therefore a fresh BuildKit solver.Job) when a Solve call hits a
// transient BuildKit solver state error. Retrying on the same gateway client
// would reuse the failed edge in the existing solver job.
func runBuildWithRetry(
	ctx context.Context,
	t *testing.T,
	maxRetries int,
	baseDelay time.Duration,
	runBuild buildAttemptFunc,
	wrapClient func(gwclient.Client) gwclient.Client,
	f TestFunc,
) error {
	maxAttempts := maxRetries + 1
	var (
		retries      int
		lastRetryErr error
	)
	defer func() {
		if retries > 0 {
			msg := fmt.Sprintf("retried build %d time(s) after transient BuildKit solver error: %v", retries, lastRetryErr)
			t.Attr("warning", sanitizeAttrValue(msg))
		}
	}()

	for attempt := 1; ; attempt++ {
		var retryErr error
		canRetry := attempt < maxAttempts

		err := runBuild(ctx, func(ctx context.Context, gwc gwclient.Client) (_ *gwclient.Result, retErr error) {
			callbackGID := currentGoroutineID()
			defer func() {
				if r := recover(); r != nil {
					if sig, ok := r.(retryBuildSignal); ok {
						retryErr = sig.err
						retErr = sig.err
						return
					}
					retErr = fmt.Errorf("panic in test build function: %v", r)
				}
			}()

			gwc = withSolveRetry(gwc, t, canRetry, callbackGID)
			if wrapClient != nil {
				gwc = wrapClient(gwc)
			}
			f(ctx, gwc)
			return gwclient.NewResult(), nil
		})

		if retryErr == nil || !canRetry || ctx.Err() != nil || t.Failed() {
			return err
		}

		retries++
		lastRetryErr = retryErr
		t.Logf("transient BuildKit solver error (attempt %d/%d, retrying with fresh build): %v", attempt, maxAttempts, retryErr)

		delay := baseDelay * time.Duration(attempt)
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
}

func withSolveRetry(c gwclient.Client, t *testing.T, canRetry bool, callbackGID uint64) gwclient.Client {
	return withCurrentFrontend(c, &solveRetryClient{
		Client:      c,
		t:           t,
		canRetry:    canRetry,
		callbackGID: callbackGID,
	})
}

type solveRetryClient struct {
	gwclient.Client
	t           *testing.T
	canRetry    bool
	callbackGID uint64
}

func (c *solveRetryClient) Solve(ctx context.Context, req gwclient.SolveRequest) (*gwclient.Result, error) {
	res, err := c.Client.Solve(ctx, req)
	if err == nil {
		return res, nil
	}

	if c.canRetry && ctx.Err() == nil && !c.t.Failed() && isRetryableBuildkitSolveError(err) &&
		c.callbackGID != 0 && currentGoroutineID() == c.callbackGID {
		panic(retryBuildSignal{err: err})
	}

	return res, err
}

// isRetryableBuildkitSolveError reports whether err matches the upstream
// BuildKit merged-edge active-state deletion race (moby/buildkit#7268).
func isRetryableBuildkitSolveError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "failed to get state for index") ||
		strings.Contains(msg, "failed to get edge: inconsistent graph state")
}

// sanitizeAttrValue strips CR/LF characters because testing.T.Attr panics if
// the attribute value contains newlines or carriage returns.
func sanitizeAttrValue(s string) string {
	r := strings.NewReplacer(
		"\r\n", " ",
		"\r", " ",
		"\n", " ",
	)
	return r.Replace(s)
}

func currentGoroutineID() uint64 {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	rest, ok := bytes.CutPrefix(buf[:n], []byte("goroutine "))
	if !ok {
		return 0
	}
	idField, _, ok := bytes.Cut(rest, []byte(" "))
	if !ok {
		return 0
	}
	id, err := strconv.ParseUint(string(idField), 10, 64)
	if err != nil {
		return 0
	}
	return id
}
