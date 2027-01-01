package testenv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/cpuguy83/dockercfg"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/client/llb"
	gwclient "github.com/moby/buildkit/frontend/gateway/client"
	"github.com/moby/buildkit/session/auth"
	"github.com/moby/buildkit/session/secrets/secretsprovider"
	"github.com/moby/buildkit/session/sshforward/sshprovider"
	"github.com/moby/buildkit/solver/pb"
	spb "github.com/moby/buildkit/sourcepolicy/pb"
	"github.com/moby/buildkit/util/stack"
	pkgerrors "github.com/pkg/errors"
	"github.com/project-dalec/dalec/internal/frontendcoverage"
	"github.com/project-dalec/dalec/sessionutil/socketprovider"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"gotest.tools/v3/assert"
)

type BuildxEnv struct {
	builder string

	mu     sync.Mutex
	client *client.Client

	supportedOnce sync.Once
	supportedErr  error

	refs map[string]gwclient.BuildFunc
}

func New() *BuildxEnv {
	return &BuildxEnv{}
}

func (b *BuildxEnv) WithBuilder(builder string) *BuildxEnv {
	b.builder = builder
	return b
}

// Close closes the underlying buildkit client connection, which triggers
// cleanup of the dial-stdio process.
func (b *BuildxEnv) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.client != nil {
		err := b.client.Close()
		b.client = nil
		return err
	}
	return nil
}

// Load loads the output of the specified [gwclient.BuildFunc] into the buildkit instance.
func (b *BuildxEnv) Load(ctx context.Context, id string, f gwclient.BuildFunc) error {
	if b.refs == nil {
		b.refs = make(map[string]gwclient.BuildFunc)
	}
	b.refs[id] = f
	return nil
}

func (b *BuildxEnv) supportsDialStdio(ctx context.Context) (bool, error) {
	// Check `docker buildx --help` output to see if `dial-stdio` is listed.
	// If its listed then dial-stdio is supported.
	cmd := exec.CommandContext(ctx, "docker", "buildx", "--help")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return false, pkgerrors.Wrap(err, string(out))
	}
	return strings.Contains(string(out), "dial-stdio"), nil
}

var errDialStdioNotSupported = errors.New("buildx dial-stdio not supported")

// cmdConn wraps a net.Conn and replaces generic pipe errors with the
// actual error from the underlying command when it has exited.
type cmdConn struct {
	net.Conn
	close   func()
	cmdWait <-chan error
}

func (c *cmdConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if err != nil {
		// If the command has exited with an error, surface that instead
		// of the generic pipe closed error.
		select {
		case cmdErr := <-c.cmdWait:
			if cmdErr != nil {
				return n, fmt.Errorf("%v: %w", cmdErr, err)
			}
		default:
		}
	}

	return n, err
}

func (c *cmdConn) Close() error {
	if c.close != nil {
		c.close()
	}
	return c.Conn.Close()
}

func (b *BuildxEnv) dialStdio(ctx context.Context) error {
	// Use gRPC keepalive to detect when the dial-stdio connection goes dead.
	// Without this, if the Docker daemon restarts, dial-stdio hangs until
	// something is written to its stdin. The keepalive pings force periodic
	// writes through the net.Pipe, which causes dial-stdio to notice the
	// broken upstream connection and exit.
	keepaliveOpt := client.WithGRPCDialOption(grpc.WithKeepaliveParams(keepalive.ClientParameters{
		Time:    10 * time.Second,
		Timeout: 5 * time.Second,
	}))

	c, err := client.New(ctx, "", keepaliveOpt, client.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		args := []string{"buildx", "dial-stdio", "--progress=plain"}
		if b.builder != "" {
			args = append(args, "--builder="+b.builder)
		}

		// NOTE: Do *not* use exec.CommandContext here as it will prevent proper cleanup of the process
		// or more specifically, the subprocess it spawns.
		// This is because go sends SIGKILL forcing the process to exit immediately, which prevents
		// the buildx dial-stdio process from cleaning up its resources properly.
		cmd := exec.Command("docker", args...)
		cmd.Env = os.Environ()
		setSysProcAttr(cmd)

		dialStdioConn, clientConn := net.Pipe()
		cmd.Stdout = dialStdioConn

		// Capture stderr so we can include it in error messages
		// when the command fails.
		var stderr bytes.Buffer
		cmd.Stderr = &stderr

		// Use StdinPipe instead of setting cmd.Stdin directly.
		// When cmd.Stdin is set to a non-*os.File (like net.Conn),
		// exec creates an internal goroutine to copy data into the
		// process's stdin pipe, and cmd.Wait blocks until that
		// goroutine finishes. If the process exits immediately (e.g.
		// bad arguments), the goroutine is stuck reading from
		// dialStdioConn (nobody is writing yet), so cmd.Wait hangs.
		// StdinPipe avoids the internal goroutine entirely.
		stdinPipe, err := cmd.StdinPipe()
		if err != nil {
			_, _ = dialStdioConn.Close(), clientConn.Close()

			return nil, fmt.Errorf("creating stdin pipe: %w", err)
		}

		if err := cmd.Start(); err != nil {
			_, _, _ = stdinPipe.Close(), dialStdioConn.Close(), clientConn.Close()

			if s := strings.TrimSpace(stderr.String()); s != "" {
				return nil, fmt.Errorf("starting buildx dial-stdio: %s: %w", strings.TrimSpace(stderr.String()), err)
			}

			return nil, fmt.Errorf("starting buildx dial-stdio: %w", err)
		}

		// Copy client writes to the process's stdin.
		// This goroutine stops when dialStdioConn is closed (read
		// returns error) or stdinPipe is closed (write returns error).
		go func() {
			io.Copy(stdinPipe, dialStdioConn) //nolint:errcheck
			stdinPipe.Close()
		}()

		// cmdWait is closed when cmd.Wait() returns, signaling the cleanup
		// function that the process has exited.
		// waitErr is written before cmdWait is closed, so it is safe to
		// read after receiving from cmdWait.
		cmdWait := make(chan error, 1)
		cmdDone := make(chan struct{})
		go func() {
			err := cmd.Wait()
			if stderr.Len() > 0 && err != nil {
				err = fmt.Errorf("%v: %w", strings.TrimSpace(stderr.String()), err)
			}
			cmdWait <- err
			close(cmdWait)
			dialStdioConn.Close()
			close(cmdDone)
		}()

		out := &cmdConn{
			Conn:    clientConn,
			cmdWait: cmdWait,
			close: sync.OnceFunc(func() {
				// Close the pipe to the process. This sends EOF on stdin
				// (like Ctrl+D), which triggers closeWrite(conn) on the
				// buildkit connection and starts the chain reaction for the
				// docker CLI process to exit.
				dialStdioConn.Close()

				select {
				case <-cmdDone:
				case <-time.After(10 * time.Second):
					killProcessGroup(cmd)
					<-cmdWait
				}
			}),
		}

		return out, nil
	}))
	if err != nil {
		return err
	}

	b.client = c
	return nil
}

// bootstrap is ultimately responsible for creating a buildkit client.
func (b *BuildxEnv) bootstrap(ctx context.Context) (retErr error) {
	if b.client != nil {
		return nil
	}

	defer func() {
		if retErr != nil {
			return
		}

		b.supportedOnce.Do(func() {
			info, err := b.client.Info(ctx)
			if err != nil {
				b.supportedErr = pkgerrors.WithStack(err)
				return
			}

			if !supportsFrontendAsInput(info) {
				b.supportedErr = fmt.Errorf("buildkit version not supported: min version is v%s, got: %s", minVersion, info.BuildkitVersion.Version)
			}
		})
		if b.supportedErr != nil {
			b.client.Close() //nolint:errcheck
			b.client = nil
			retErr = b.supportedErr
		}
	}()

	ok, err := b.supportsDialStdio(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", errDialStdioNotSupported, err)
	}

	if !ok {
		return errDialStdioNotSupported
	}

	return b.dialStdio(ctx)
}

func (b *BuildxEnv) Buildkit(ctx context.Context) (*client.Client, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if err := b.bootstrap(ctx); err != nil {
		return nil, err
	}

	if b.client != nil {
		return b.client, nil
	}

	panic("unreachable: if you see this then this is a bug in the testenv bootstrap code")
}

type FrontendSpec struct {
	ID    string
	Build gwclient.BuildFunc
}

// withResolveLocal tells buildkit to prefer local images when resolving image references.
// This prevents unnecessary API requests to registries.
func withResolveLocal(so *client.SolveOpt) {
	if so.FrontendAttrs == nil {
		so.FrontendAttrs = make(map[string]string)
	}

	if _, ok := so.FrontendAttrs[pb.AttrImageResolveMode]; ok {
		// Don't set it if it's already set.
		return
	}

	so.FrontendAttrs[pb.AttrImageResolveMode] = pb.AttrImageResolveModePreferLocal
}

type TestFunc func(context.Context, gwclient.Client)

type TestRunnerConfig struct {
	// SolveStatusFn replaces the builtin status logger with a custom implementation.
	// This is useful particularly if you need to inspect the solve statuses.
	SolveStatusFn func(*client.SolveStatus)
	SolveOptFns   []func(*client.SolveOpt)
	// SocketProxies is the list of sockets that need to be forwarded into the build.
	SocketProxies []socketprovider.ProxyConfig
}

type TestRunnerOpt func(*TestRunnerConfig)

// SolveStatus is convenience wrapper for [client.SolveStatus] to help disambiguate
// imports of the [client] package.
type SolveStatus = client.SolveStatus
type SolveOpt = client.SolveOpt

func WithSolveStatusFn(f func(*SolveStatus)) TestRunnerOpt {
	return func(cfg *TestRunnerConfig) {
		cfg.SolveStatusFn = f
	}
}

func WithSecrets(k, v string) TestRunnerOpt {
	return func(cfg *TestRunnerConfig) {
		cfg.SolveOptFns = append(cfg.SolveOptFns, func(so *client.SolveOpt) {
			m := map[string][]byte{
				k: []byte(v),
			}
			so.Session = append(so.Session, secretsprovider.FromMap(m))
		})
	}
}

func WithSSHSocket(id, addr string) TestRunnerOpt {
	return func(cfg *TestRunnerConfig) {
		a, err := sshprovider.NewSSHAgentProvider([]sshprovider.AgentConfig{
			{
				ID:    id,
				Paths: []string{addr},
			},
		})
		if err != nil {
			panic(err)
		}
		cfg.SolveOptFns = append(cfg.SolveOptFns, func(so *client.SolveOpt) {
			so.Session = append(so.Session, a)
		})
	}
}

func WithHostNetworking(trc *TestRunnerConfig) {
	trc.SolveOptFns = append(trc.SolveOptFns, func(so *client.SolveOpt) {
		so.AllowedEntitlements = append(so.AllowedEntitlements, "network.host")
	})
}

func WithProxyNetwork(trc *TestRunnerConfig) {
	trc.SolveOptFns = append(trc.SolveOptFns, func(so *client.SolveOpt) {
		so.ProxyNetwork = true
	})
}

func WithSocketProxies(proxies ...socketprovider.ProxyConfig) TestRunnerOpt {
	return func(cfg *TestRunnerConfig) {
		cfg.SocketProxies = append(cfg.SocketProxies, proxies...)
	}
}

// WithOCIStore registers an OCI layout content store with the build session under
// the provided id. The store can then be referenced from a build context using an
// "oci-layout:<id>@<digest>" value, allowing platform-specific manifest selection
// from a multi-platform index without needing a registry.
func WithOCIStore(id string, store content.Store) TestRunnerOpt {
	return func(cfg *TestRunnerConfig) {
		cfg.SolveOptFns = append(cfg.SolveOptFns, func(so *client.SolveOpt) {
			if so.OCIStores == nil {
				so.OCIStores = make(map[string]content.Store)
			}
			so.OCIStores[id] = store
		})
	}
}

// WithSourcePolicy merges the given source policy rules into the build's source
// policy. Rules are appended to any policy already configured (e.g. via the
// EXPERIMENTAL_BUILDKIT_SOURCE_POLICY environment variable).
func WithSourcePolicy(pol *spb.Policy) TestRunnerOpt {
	return func(cfg *TestRunnerConfig) {
		cfg.SolveOptFns = append(cfg.SolveOptFns, func(so *client.SolveOpt) {
			if pol == nil {
				return
			}
			if so.SourcePolicy == nil {
				so.SourcePolicy = &spb.Policy{}
			}
			so.SourcePolicy.Rules = append(so.SourcePolicy.Rules, pol.Rules...)
		})
	}
}

func setSolveOpts(cfg TestRunnerConfig, so *client.SolveOpt) error {
	if err := withProjectRoot(so); err != nil {
		return err
	}

	withResolveLocal(so)
	err := withSocketProxies(cfg.SocketProxies)(so)
	if err != nil {
		return err
	}
	withDockerAuth(so)

	err = withSourcePolicy(so)
	if err != nil {
		return err
	}

	for _, f := range cfg.SolveOptFns {
		f(so)
	}

	return nil
}

func (b *BuildxEnv) runTestWithStatus(ctx context.Context, t *testing.T, f TestFunc, opts ...TestRunnerOpt) iter.Seq2[*client.SolveStatus, error] {
	var cfg TestRunnerConfig

	for _, o := range opts {
		o(&cfg)
	}

	ch := make(chan *client.SolveStatus)
	errCh := make(chan error, 1)

	c, err := b.Buildkit(ctx)
	assert.NilError(t, err)

	ctx, cancel := context.WithCancel(ctx)

	go func() {
		defer close(ch)

		err := runBuildWithRetry(ctx, t, defaultMaxSolveRetries, defaultRetryBaseDelay,
			func(ctx context.Context, buildFn gwclient.BuildFunc) error {
				var so client.SolveOpt
				if err := setSolveOpts(cfg, &so); err != nil {
					return err
				}

				attemptCh := make(chan *client.SolveStatus)
				var forwardWg sync.WaitGroup
				forwardWg.Go(func() {
					for st := range attemptCh {
						select {
						case ch <- st:
						case <-ctx.Done():
						}
					}
				})

				_, err := c.Build(ctx, so, "", buildFn, attemptCh)
				forwardWg.Wait()
				return err
			},
			func(gwc gwclient.Client) gwclient.Client {
				gwc = withCurrentFrontend(gwc, &clientForceDalecWithInput{gwc})
				b.mu.Lock()
				for id, fn := range b.refs {
					gwc = wrapWithInput(gwc, id, fn)
				}
				b.mu.Unlock()
				return withDeterminismCheck(gwc, t)
			},
			f,
		)
		if err != nil {
			errCh <- err
		}
	}()

	return func(yield func(*client.SolveStatus, error) bool) {
		defer cancel()

		for {
			select {
			case <-ctx.Done():
				yield(nil, ctx.Err())
				return
			case err := <-errCh:
				if err != nil {
					if !yield(nil, err) {
						return
					}
				}
				// there may still be statuses to read, so continue
			case status, ok := <-ch:
				if status != nil {
					if !yield(status, nil) {
						return
					}
					continue
				}

				if !ok {
					return
				}
			}
		}
	}
}

func (b *BuildxEnv) RunTest(ctx context.Context, t *testing.T, f TestFunc, opts ...TestRunnerOpt) {
	var cfg TestRunnerConfig

	for _, o := range opts {
		o(&cfg)
	}

	statusFn, cancelOutput := outputStreamStatusFn(ctx, t)
	defer cancelOutput()

	ch := make(chan *client.SolveStatus)
	var wg sync.WaitGroup
	wg.Go(func() {
		fowardToSolveStatusFn(ctx, ch, statusFn, cfg.SolveStatusFn)
	})

	defer func() {
		close(ch)
		wg.Wait()
	}()

	for status, err := range b.runTestWithStatus(ctx, t, f, opts...) {
		if err != nil {
			t.Errorf("%+v", stack.Formatter(err))
			// drain the status channel
			// the range itself will stop once everything is done
			continue
		}

		if status == nil {
			continue
		}

		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return
		case ch <- status:
		}
	}
}

// clientForceDalecWithInput is a gwclient.Client that forces the solve request to use the main dalec frontend.
type clientForceDalecWithInput struct {
	gwclient.Client
}

func (c *clientForceDalecWithInput) Solve(ctx context.Context, req gwclient.SolveRequest) (*gwclient.Result, error) {
	covRoot := os.Getenv("DALEC_FRONTEND_GOCOVERDIR")
	if req.Definition == nil {
		// Only inject the frontend when there is no "definition" set.
		// If a definition is set, it is intended for this to go directly to the buildkit solver.
		if err := withDalecInput(ctx, c.Client, &req); err != nil {
			return nil, err
		}
	}

	// IMPORTANT: set this *after* withDalecInput, since it may replace/normalize FrontendOpt.
	if covRoot != "" {
		if req.FrontendOpt == nil {
			req.FrontendOpt = map[string]string{}
		}
		// Frontend-only toggle (NOT a dalec build arg)
		req.FrontendOpt[frontendcoverage.OptKey] = "1"
	}
	res, err := c.Client.Solve(ctx, req)

	if covRoot != "" {
		if covErr := writeFrontendCovdata(filepath.Clean(covRoot), res, err); covErr != nil {
			if err != nil {
				return res, errors.Join(err, covErr)
			}
			return res, covErr
		}
	}

	return res, err
}

// gwClientInputInject is a gwclient.Client that injects the result of a build func into the solve request as an input named by the id.
// This is used to inject a custom frontend into the solve request.
// This does not change what frontend is used, but it does add the custom frontend as an input to the solve request.
// This is so we don't need to have an actual external image from a registry or docker image store.
type gwClientInputInject struct {
	gwclient.Client

	id string
	f  gwclient.BuildFunc
}

func wrapWithInput(c gwclient.Client, id string, f gwclient.BuildFunc) gwclient.Client {
	return withCurrentFrontend(c, &gwClientInputInject{
		Client: c,
		id:     id,
		f:      f,
	})
}

func (c *gwClientInputInject) Solve(ctx context.Context, req gwclient.SolveRequest) (*gwclient.Result, error) {
	res, err := c.f(ctx, c.Client)
	if err != nil {
		return nil, err
	}
	if err := injectInput(ctx, res, c.id, &req); err != nil {
		return nil, err
	}
	return c.Client.Solve(ctx, req)
}

func withSourcePolicy(so *client.SolveOpt) error {
	p := os.Getenv("EXPERIMENTAL_BUILDKIT_SOURCE_POLICY")
	if p == "" {
		return nil
	}

	dt, err := os.ReadFile(p)
	if err != nil {
		return fmt.Errorf("could not read source policy file: %w", err)
	}

	var pol spb.Policy
	if err := json.Unmarshal(dt, &pol); err != nil {
		// maybe it's in protobuf format?
		e2 := proto.Unmarshal(dt, &pol)
		if e2 != nil {
			return pkgerrors.Wrap(err, "failed to parse source policy")
		}
	}

	so.SourcePolicy = &pol
	return nil
}

func withSocketProxies(proxies []socketprovider.ProxyConfig) func(*client.SolveOpt) error {
	return func(so *client.SolveOpt) error {
		if len(proxies) == 0 {
			return nil
		}

		handler, err := socketprovider.NewProxyHandler(proxies)
		if err != nil {
			return err
		}
		so.Session = append(so.Session, handler)
		return nil
	}
}

func withDockerAuth(so *client.SolveOpt) {
	so.Session = append(so.Session, &authProvider{})
}

type authProvider struct{}

func (ap *authProvider) FetchToken(ctx context.Context, req *auth.FetchTokenRequest) (rr *auth.FetchTokenResponse, err error) {
	return nil, status.Error(codes.Unimplemented, "token fetch not supported")
}

func (ap *authProvider) Credentials(ctx context.Context, req *auth.CredentialsRequest) (*auth.CredentialsResponse, error) {
	host := strings.TrimSpace(req.GetHost())
	if host == "" {
		return &auth.CredentialsResponse{}, nil
	}

	resolved := dockercfg.ResolveRegistryHost(host)
	username, secret, err := dockercfg.GetRegistryCredentials(resolved)
	if err != nil {
		if errors.Is(err, dockercfg.ErrCredentialsMissingServerURL) {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		return nil, status.Errorf(codes.Internal, "get credentials for %s: %v", resolved, err)
	}

	return &auth.CredentialsResponse{
		Username: username,
		Secret:   secret,
	}, nil
}

func (ap *authProvider) GetTokenAuthority(ctx context.Context, req *auth.GetTokenAuthorityRequest) (*auth.GetTokenAuthorityResponse, error) {
	return nil, status.Error(codes.Unimplemented, "token authority not supported")
}

func (ap *authProvider) VerifyTokenAuthority(ctx context.Context, req *auth.VerifyTokenAuthorityRequest) (*auth.VerifyTokenAuthorityResponse, error) {
	return nil, status.Error(codes.Unimplemented, "token authority not supported")
}

func (ap *authProvider) Register(server *grpc.Server) {
	auth.RegisterAuthServer(server, ap)
}

// currentFrontend is the interface for obtaining the current frontend's rootfs.
// This mirrors the unexported interface in the frontend package.
type currentFrontend interface {
	CurrentFrontend() (*llb.State, error)
}

// withCurrentFrontend wraps a gwclient.Client to preserve the currentFrontend
// interface through client wrapping.
func withCurrentFrontend(inner gwclient.Client, wrapper gwclient.Client) gwclient.Client {
	cf, ok := inner.(currentFrontend)
	if !ok {
		return wrapper
	}
	return &clientWithCurrentFrontend{Client: wrapper, cf: cf}
}

type clientWithCurrentFrontend struct {
	gwclient.Client
	cf currentFrontend
}

func (c *clientWithCurrentFrontend) CurrentFrontend() (*llb.State, error) {
	return c.cf.CurrentFrontend()
}
