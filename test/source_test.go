package test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cavaliergopher/rpm"
	"github.com/klauspost/compress/zstd"
	"github.com/moby/buildkit/client/llb"
	gwclient "github.com/moby/buildkit/frontend/gateway/client"
	"github.com/moby/buildkit/util/stack"
	"github.com/opencontainers/go-digest"
	"github.com/project-dalec/dalec"
	"github.com/project-dalec/dalec/frontend/pkg/bkfs"
	gitservices "github.com/project-dalec/dalec/test/git_services"
	"github.com/project-dalec/dalec/test/testenv"
	"github.com/ulikunitz/xz"
	"gotest.tools/v3/assert"
)

func TestSourceCmd(t *testing.T) {
	t.Parallel()

	ctx := startTestSpan(baseCtx, t)

	const (
		sourceName = "checkcmd"
		imgName    = "busybox:latest"
	)
	testSpec := func() *dalec.Spec {
		return &dalec.Spec{
			Args: map[string]string{
				"BAR": "bar",
			},
			Name: "cmd-source-ref",
			Sources: map[string]dalec.Source{
				sourceName: {
					Path: "/output",
					DockerImage: &dalec.SourceDockerImage{
						Ref: imgName,
						Cmd: &dalec.Command{
							Steps: []*dalec.BuildStep{
								{
									Command: `mkdir -p /output; echo "$FOO $BAR" > /output/foo`,
									Env: map[string]string{
										"FOO": "foo",
										"BAR": "$BAR", // make sure args are passed through
									},
								},
								// make sure state is preserved for multiple steps
								{
									Command: `echo "hello" > /output/hello`,
								},
								{
									Command: `cat /output/foo | grep "foo bar"`,
								},

								// Make sure changes to the rootfs (as opposed to the output dir)
								// persist across steps.
								{
									Command: `echo "hello world" > /tmp/hello`,
								},
								{
									Command: `grep "hello world" /tmp/hello`,
								},
							},
						},
					},
				},
			},
		}
	}

	t.Run("base", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)

		testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
			spec := testSpec()
			req := newSolveRequest(withBuildTarget("debug/sources"), withSpec(ctx, t, spec))
			res := solveT(ctx, t, gwc, req)

			checkFile(ctx, t, filepath.Join(sourceName, "foo"), res, []byte("foo bar\n"))
			checkFile(ctx, t, filepath.Join(sourceName, "hello"), res, []byte("hello\n"))
		})
	})

	t.Run("with mounted file", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		t.Run("at root", func(t *testing.T) {
			t.Parallel()
			ctx := startTestSpan(ctx, t)
			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				spec := testSpec()
				spec.Sources[sourceName].DockerImage.Cmd.Steps = []*dalec.BuildStep{
					{
						Command: `grep 'foo bar' /foo`,
					},
					{
						Command: `mkdir -p /output; cp /foo /output/foo`,
					},
				}
				spec.Sources[sourceName].DockerImage.Cmd.Mounts = []dalec.SourceMount{
					{
						Dest: "/foo",
						Spec: dalec.Source{
							Inline: &dalec.SourceInline{
								File: &dalec.SourceInlineFile{
									Contents: "foo bar",
								},
							},
						},
					},
				}

				req := newSolveRequest(withBuildTarget("debug/sources"), withSpec(ctx, t, spec))
				res := solveT(ctx, t, gwc, req)

				checkFile(ctx, t, filepath.Join(sourceName, "foo"), res, []byte("foo bar"))
			})
		})
		t.Run("nested", func(t *testing.T) {
			t.Parallel()
			ctx := startTestSpan(ctx, t)
			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				spec := testSpec()
				spec.Sources[sourceName].DockerImage.Cmd.Steps = []*dalec.BuildStep{
					{
						Command: `ls -lh /tmp; grep 'foo bar' /tmp/foo`,
					},
					{
						Command: `mkdir -p /output; cp /tmp/foo /output/foo`,
					},
				}
				spec.Sources[sourceName].DockerImage.Cmd.Mounts = []dalec.SourceMount{
					{
						Dest: "/tmp/foo",
						Spec: dalec.Source{
							Inline: &dalec.SourceInline{
								File: &dalec.SourceInlineFile{
									Contents: "foo bar",
								},
							},
						},
					},
				}

				req := newSolveRequest(withBuildTarget("debug/sources"), withSpec(ctx, t, spec))
				res := solveT(ctx, t, gwc, req)

				checkFile(ctx, t, filepath.Join(sourceName, "foo"), res, []byte("foo bar"))
			})
		})
		t.Run("per-step mount", func(t *testing.T) {
			t.Parallel()
			ctx := startTestSpan(ctx, t)
			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				spec := testSpec()
				spec.Sources[sourceName].DockerImage.Cmd.Steps = []*dalec.BuildStep{
					{
						Command: `mkdir -p /output; cp /tmp/foo /output/foo`,
						Mounts: []dalec.SourceMount{
							{
								Dest: "/tmp/foo",
								Spec: dalec.Source{
									Inline: &dalec.SourceInline{
										File: &dalec.SourceInlineFile{
											Contents: "per-step mount says hello",
										},
									},
								},
							},
						},
					},
					{
						Command: `[ ! -f /tmp/foo ]`,
					},
				}

				req := newSolveRequest(withBuildTarget("debug/sources"), withSpec(ctx, t, spec))
				res := solveT(ctx, t, gwc, req)

				checkFile(ctx, t, filepath.Join(sourceName, "foo"), res, []byte("per-step mount says hello"))
			})
		})
	})

	t.Run("with mounted dir", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		t.Run("at root", func(t *testing.T) {
			t.Parallel()
			ctx := startTestSpan(ctx, t)
			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				spec := testSpec()
				spec.Sources[sourceName].DockerImage.Cmd.Steps = []*dalec.BuildStep{
					{
						Command: `grep 'foo bar' /foo/bar`,
					},
					{
						Command: `mkdir -p /output; cp -r /foo /output/foo`,
					},
				}
				spec.Sources[sourceName].DockerImage.Cmd.Mounts = []dalec.SourceMount{
					{
						Dest: "/foo",
						Spec: dalec.Source{
							Inline: &dalec.SourceInline{
								Dir: &dalec.SourceInlineDir{
									Files: map[string]*dalec.SourceInlineFile{
										"bar": {Contents: "foo bar"},
									},
								},
							},
						},
					},
				}

				req := newSolveRequest(withBuildTarget("debug/sources"), withSpec(ctx, t, spec))
				res := solveT(ctx, t, gwc, req)

				checkFile(ctx, t, filepath.Join(sourceName, "foo/bar"), res, []byte("foo bar"))
			})
		})
		t.Run("nested", func(t *testing.T) {
			t.Parallel()
			ctx := startTestSpan(ctx, t)
			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				spec := testSpec()
				spec.Sources[sourceName].DockerImage.Cmd.Steps = []*dalec.BuildStep{
					{
						Command: `grep 'foo bar' /tmp/foo/bar`,
					},
					{
						Command: `mkdir -p /output; cp -r /tmp/foo /output/foo`,
					},
				}
				spec.Sources[sourceName].DockerImage.Cmd.Mounts = []dalec.SourceMount{
					{
						Dest: "/tmp/foo",
						Spec: dalec.Source{
							Inline: &dalec.SourceInline{
								Dir: &dalec.SourceInlineDir{
									Files: map[string]*dalec.SourceInlineFile{
										"bar": {Contents: "foo bar"},
									},
								},
							},
						},
					},
				}

				req := newSolveRequest(withBuildTarget("debug/sources"), withSpec(ctx, t, spec))
				res := solveT(ctx, t, gwc, req)

				checkFile(ctx, t, filepath.Join(sourceName, "foo/bar"), res, []byte("foo bar"))
			})
		})
		t.Run("per-step mount", func(t *testing.T) {
			t.Parallel()
			ctx := startTestSpan(ctx, t)
			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				spec := testSpec()
				spec.Sources[sourceName].DockerImage.Cmd.Steps = []*dalec.BuildStep{
					{
						Command: `mkdir -p /output; cp /tmp/foo/bar /output/bar`,
						Mounts: []dalec.SourceMount{
							{
								Dest: "/tmp/foo",
								Spec: dalec.Source{
									Inline: &dalec.SourceInline{
										Dir: &dalec.SourceInlineDir{
											Files: map[string]*dalec.SourceInlineFile{
												"bar": {
													Contents: "per-step mount says hello",
												},
											},
										},
									},
								},
							},
						},
					},
					{
						Command: `[ ! -f /tmp/foo/bar ]`,
					},
				}

				req := newSolveRequest(withBuildTarget("debug/sources"), withSpec(ctx, t, spec))
				res := solveT(ctx, t, gwc, req)

				checkFile(ctx, t, filepath.Join(sourceName, "bar"), res, []byte("per-step mount says hello"))
			})
		})
	})

	t.Run("image as source mount", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
			spec := testSpec()
			src := spec.Sources[sourceName]
			spec.Sources[sourceName] = dalec.Source{
				Path: "/output",
				DockerImage: &dalec.SourceDockerImage{
					Ref: imgName,
					Cmd: &dalec.Command{
						Mounts: []dalec.SourceMount{
							{Dest: "/tmp", Spec: src},
						},
						Steps: []*dalec.BuildStep{
							{Command: "grep hello /tmp/hello"},
							{Command: "mkdir -p /output"},
							{Command: "cp /tmp/hello /output/hello2"},
						},
					},
				},
			}

			req := newSolveRequest(withBuildTarget("debug/sources"), withSpec(ctx, t, spec))
			res := solveT(ctx, t, gwc, req)
			checkFile(ctx, t, "checkcmd/hello2", res, []byte("hello\n"))
		})
	})
}

func TestSourceBuild(t *testing.T) {
	t.Parallel()

	doBuildTest := func(t *testing.T, subTest string, spec *dalec.Spec) {
		t.Run(subTest, func(t *testing.T) {
			t.Parallel()

			testEnv.RunTest(baseCtx, t, func(ctx context.Context, gwc gwclient.Client) {
				ro := newSolveRequest(withBuildTarget("debug/sources"), withSpec(ctx, t, spec))

				res := solveT(ctx, t, gwc, ro)
				checkFile(ctx, t, "test/hello", res, []byte("hello\n"))

				ref, err := res.SingleRef()
				assert.NilError(t, err)
				fs := bkfs.FromRef(ctx, ref)
				checkFileStat(t, fs, "test/world", checkFileStatOpt{})
			})
		})
	}

	const dockerfile = `
FROM scratch
COPY <<EOF  /hello
hello
EOF
COPY <<EOF  /world
world
EOF
`

	newBuildSpec := func(p string, f func() dalec.Source) *dalec.Spec {
		return &dalec.Spec{
			Sources: map[string]dalec.Source{
				"test": {
					Path: "/hello",
					Build: &dalec.SourceBuild{
						DockerfilePath: p,
						Source:         f(),
					},
				},
			},
		}
	}

	t.Run("inline", func(t *testing.T) {
		t.Parallel()
		fileSrc := func() dalec.Source {
			return dalec.Source{
				Inline: &dalec.SourceInline{
					File: &dalec.SourceInlineFile{
						Contents: dockerfile,
					},
				},
			}
		}
		dirSrc := func(p string) func() dalec.Source {
			return func() dalec.Source {
				return dalec.Source{
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								p: {
									Contents: dockerfile,
								},
							},
						},
					},
				}
			}
		}

		t.Run("unspecified build file path", func(t *testing.T) {
			t.Parallel()
			doBuildTest(t, "file", newBuildSpec("", fileSrc))
			doBuildTest(t, "dir", newBuildSpec("", dirSrc("Dockerfile")))
		})

		t.Run("Dockerfile as build file path", func(t *testing.T) {
			t.Parallel()
			doBuildTest(t, "file", newBuildSpec("Dockerfile", fileSrc))
			doBuildTest(t, "dir", newBuildSpec("Dockerfile", dirSrc("Dockerfile")))
		})

		t.Run("non-standard build file path", func(t *testing.T) {
			t.Parallel()
			doBuildTest(t, "file", newBuildSpec("foo", fileSrc))
			doBuildTest(t, "dir", newBuildSpec("foo", dirSrc("foo")))
		})
	})
}

func TestSourceHTTP(t *testing.T) {
	t.Parallel()

	url := "https://raw.githubusercontent.com/project-dalec/dalec/0ae22acf69ab6ef0a0503affed1a8952c9dd1384/README.md"
	const badDigest = digest.Digest("sha256:000084c7170b4cfbad0690412259b5e252f84c0ccff79aaca023beb3f3ed0000")
	const goodDigest = digest.Digest("sha256:b0fa84c7170b4cfbad0690412259b5e252f84c0ccff79aaca023beb3f3ed6380")

	newSpec := func(url string, digest digest.Digest) *dalec.Spec {
		return &dalec.Spec{
			Sources: map[string]dalec.Source{
				"test": {
					HTTP: &dalec.SourceHTTP{
						URL:    url,
						Digest: digest,
					},
				},
			},
		}
	}

	testEnv.RunTest(baseCtx, t, func(ctx context.Context, gwc gwclient.Client) {
		bad := newSolveRequest(withBuildTarget("debug/sources"), withSpec(ctx, t, newSpec(url, badDigest)))
		bad.Evaluate = true
		_, err := gwc.Solve(ctx, bad)
		if err == nil {
			t.Fatal("expected digest mismatch, but received none")
		}

		if !strings.Contains(err.Error(), "digest mismatch") {
			t.Fatalf("expected digest mismatch, got: %+v", stack.Formatter(err))
		}

		good := newSolveRequest(withBuildTarget("debug/sources"), withSpec(ctx, t, newSpec(url, goodDigest)))
		good.Evaluate = true
		solveT(ctx, t, gwc, good)
	})
}

func TestSourceGitChecksumPreservesTagMetadata(t *testing.T) {
	t.Parallel()

	parentCtx := startTestSpan(baseCtx, t)

	const (
		secretName = "super-secret"
		sourceName = "repo"
		tagName    = "v1.2.3"
	)

	runGitServerTest := func(ctx context.Context, t *testing.T, f func(context.Context, gwclient.Client, llb.State, string, func(string) *dalec.Spec)) {
		t.Helper()

		testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
			t.Helper()

			attr := gitservices.Attributes{
				ServerRoot:      "/",
				PrivateRepoPath: "username/private",
				HTTPServerPath:  "/usr/local/bin/git_http_server",
				HTTPPort:        0,
			}

			testState := gitservices.NewTestState(t, gwc, &attr)
			worker := initWorker(gwc)
			repo := llb.Scratch().File(llb.Mkfile("foo", 0o644, []byte("bar\n")))
			repo = worker.Dir(attr.PrivateRepoAbsPath()).Run(dalec.ShArgs(`
			set -eux
			export GIT_CONFIG_NOGLOBAL=true
			git init
			git config user.name foo
			git config user.email foo@bar.com
			git add -A
			git commit -m commit --no-gpg-sign
			git tag -a `+tagName+` -m `+tagName+`
		`)).AddMount(attr.RepoAbsDir(), repo)

			commitSt := worker.Dir(attr.PrivateRepoAbsPath()).Run(dalec.ShArgs(`
			set -eu
			git rev-parse HEAD > /out/commit
		`), llb.AddMount(attr.RepoAbsDir(), repo, llb.Readonly)).AddMount("/out", llb.Scratch())
			commitDef, err := commitSt.Marshal(ctx)
			assert.NilError(t, err)

			commitRes, err := gwc.Solve(ctx, gwclient.SolveRequest{Definition: commitDef.ToPB(), Evaluate: true})
			assert.NilError(t, err)
			commit := strings.TrimSpace(string(readFile(ctx, t, "commit", commitRes)))

			gitHost := worker.With(hostedRepo(repo, attr.RepoAbsDir()))
			httpServer := testState.StartHTTPGitServer(ctx, gitHost)

			newSpec := func(checksum string) *dalec.Spec {
				return &dalec.Spec{
					Sources: map[string]dalec.Source{
						sourceName: {
							Git: &dalec.SourceGit{
								URL:        "http://" + httpServer.IP + ":" + strconv.Itoa(httpServer.Port) + "/" + attr.PrivateRepoPath,
								Commit:     tagName,
								Checksum:   checksum,
								KeepGitDir: true,
								Auth: dalec.GitAuth{
									Token: secretName,
								},
							},
						},
					},
				}
			}

			f(ctx, gwc, worker, commit, newSpec)
		}, testenv.WithSecrets(secretName, "password"))
	}

	t.Run("preserves tag metadata", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(parentCtx, t)

		runGitServerTest(ctx, t, func(ctx context.Context, gwc gwclient.Client, worker llb.State, commit string, newSpec func(string) *dalec.Spec) {
			req := newSolveRequest(withBuildTarget("debug/sources"), withSpec(ctx, t, newSpec(commit)))
			sourceRes := solveT(ctx, t, gwc, req)
			verifySt := worker.Run(dalec.ShArgs(`
			set -eu
			git -C /src/`+sourceName+` tag --points-at HEAD > /out/tag
			git -C /src/`+sourceName+` rev-parse HEAD > /out/head
			git -C /src/`+sourceName+` rev-parse `+tagName+`^{} > /out/tag-commit
			git -C /src/`+sourceName+` cat-file -t `+tagName+` > /out/tag-type
		`), llb.AddMount("/src", resultToState(t, sourceRes), llb.Readonly)).AddMount("/out", llb.Scratch())
			verifyDef, err := verifySt.Marshal(ctx)
			assert.NilError(t, err)

			verifyRes, err := gwc.Solve(ctx, gwclient.SolveRequest{Definition: verifyDef.ToPB(), Evaluate: true})
			assert.NilError(t, err)

			checkFile(ctx, t, "tag", verifyRes, []byte(tagName+"\n"))
			checkFile(ctx, t, "head", verifyRes, []byte(commit+"\n"))
			checkFile(ctx, t, "tag-commit", verifyRes, []byte(commit+"\n"))
			checkFile(ctx, t, "tag-type", verifyRes, []byte("tag\n"))
		})
	})

	t.Run("rejects checksum mismatch", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(parentCtx, t)

		runGitServerTest(ctx, t, func(ctx context.Context, gwc gwclient.Client, worker llb.State, commit string, newSpec func(string) *dalec.Spec) {
			_, err := gwc.Solve(ctx, newSolveRequest(withBuildTarget("debug/sources"), withSpec(ctx, t, newSpec("0000000000000000000000000000000000000000"))))
			if err == nil {
				t.Fatal("expected git checksum mismatch, but received none")
			}
			if !strings.Contains(err.Error(), "expected checksum to match") {
				t.Fatalf("expected git checksum mismatch, got: %+v", stack.Formatter(err))
			}
		})
	})
}

// Create a very simple fake module with a limited dependency tree just to
// keep the test as fast/reliable as possible.
const gomodFixtureMain = `package main

import (
	"fmt"

	"github.com/cpuguy83/tar2go"
)

func main() {
	var i *tar2go.Index
	fmt.Println("Print something to use the i var", i)
}
`

const gomodFixtureMod = `module testgomodsource

go 1.20

require github.com/cpuguy83/tar2go v0.3.1
`

const gomodFixtureSum = `
github.com/cpuguy83/tar2go v0.3.1 h1:DMWlaIyoh9FBWR4hyfZSOEDA7z8rmCiGF1IJIzlTlR8=
github.com/cpuguy83/tar2go v0.3.1/go.mod h1:2Ys2/Hu+iPHQRa4DjIVJ7UAaKnDhAhNACeK3A0Rr5rM=
`

const alternativeGomodFixtureMain = `package main

import (
	"fmt"

	"github.com/stretchr/testify/assert"
)

func main() {
	msg := "This is a dummy test from module2"
	fmt.Println(msg)
	assert.True(nil, true, msg)
}
`

const alternativeGomodFixtureMod = `module example.com/module2

go 1.20

require github.com/stretchr/testify v1.7.0

require (
	github.com/davecgh/go-spew v1.1.0 // indirect
	github.com/pmezard/go-difflib v1.0.0 // indirect
	gopkg.in/yaml.v3 v3.0.0-20200313102051-9f266ea9e77c // indirect
)
`

const alternativeGomodFixtureSum = `
github.com/davecgh/go-spew v1.1.0 h1:ZDRjVQ15GmhC3fiQ8ni8+OwkZQO4DARzQgrnXU1Liz8=
github.com/davecgh/go-spew v1.1.0/go.mod h1:J7Y8YcW2NihsgmVo/mv3lAwl/skON4iLHjSsI+c5H38=
github.com/pmezard/go-difflib v1.0.0 h1:4DBwDE0NGyQoBHbLQYPwSUPoCMWR5BEzIk/f1lZbAQM=
github.com/pmezard/go-difflib v1.0.0/go.mod h1:iKH77koFhYxTK1pcRnkKkqfTogsbg7gZNVY4sRDYZ/4=
github.com/stretchr/objx v0.1.0/go.mod h1:HFkY916IF+rwdDfMAkV7OtwuqBVzrE8GR6GFx+wExME=
github.com/stretchr/testify v1.7.0 h1:nwc3DEeHmmLAfoZucVR881uASk0Mfjw8xYJ99tb5CcY=
github.com/stretchr/testify v1.7.0/go.mod h1:6Fq8oRcR53rry900zMqJjRRixrwX3KX962/h/Wwjteg=
gopkg.in/check.v1 v0.0.0-20161208181325-20d25e280405 h1:yhCVgyC4o1eVCa2tZl7eS0r+SDo693bJlVdllGtEeKM=
gopkg.in/check.v1 v0.0.0-20161208181325-20d25e280405/go.mod h1:Co6ibVJAznAaIkqp8huTwlJQCZ016jof/cbN4VW5Yz0=
gopkg.in/yaml.v3 v3.0.0-20200313102051-9f266ea9e77c h1:dUUwHk2QECo/6vqA44rthZ8ie2QXMNeKRTHCNY2nXvo=
gopkg.in/yaml.v3 v3.0.0-20200313102051-9f266ea9e77c/go.mod h1:K4uyk7z7BCEPqu6E+C64Yfv1cQ7kz7rIZviUmN+EgEM=
`

const npmPackageJson = `
{
  "name": "npm-test",
  "version": "1.0.0",
  "main": "index.js",
  "scripts": {
    "test": "echo \"Error: no test specified\" && exit 1",
    "start": "node index.js"
  },
  "keywords": [],
  "author": "",
  "license": "MIT",
  "description": "",
  "dependencies": {
    "lodash": "^4.17.21"
  }
}
`

const npmPackageLockJson = `
{
  "name": "npm-test",
  "version": "1.0.0",
  "lockfileVersion": 3,
  "requires": true,
  "packages": {
    "": {
      "name": "npm-test",
      "version": "1.0.0",
      "license": "MIT",
      "dependencies": {
        "lodash": "^4.17.21"
      }
    },
    "node_modules/lodash": {
      "version": "4.17.21",
      "resolved": "https://registry.npmjs.org/lodash/-/lodash-4.17.21.tgz",
      "integrity": "sha512-v2kDEe57lecTulaDIuNTPy3Ry4gLGJ6Z1O3vE1krgXZNrsQ+LFTGHVxVjcXPs17LhbZVGedAJv8XZ1tvj5FvSg==",
      "license": "MIT"
    }
  }
}
`

const IndexJS = `
const _ = require('lodash');
console.log('Lodash chunk:', _.chunk([1,2,3,4], 2));
`

func TestSourceWithGomod(t *testing.T) {
	t.Parallel()

	const downgradePatch = `diff --git a/go.mod b/go.mod
index 0c18614..8a3a0ee 100644
--- a/go.mod
+++ b/go.mod
@@ -2,4 +2,4 @@ module testgomodsource

 go 1.20

-require github.com/cpuguy83/tar2go v0.3.1
+require github.com/cpuguy83/tar2go v0.3.0
diff --git a/go.sum b/go.sum
index ea874f5..ba38f84 100644
--- a/go.sum
+++ b/go.sum
@@ -1,2 +1,2 @@
-github.com/cpuguy83/tar2go v0.3.1 h1:DMWlaIyoh9FBWR4hyfZSOEDA7z8rmCiGF1IJIzlTlR8=
-github.com/cpuguy83/tar2go v0.3.1/go.mod h1:2Ys2/Hu+iPHQRa4DjIVJ7UAaKnDhAhNACeK3A0Rr5rM=
+github.com/cpuguy83/tar2go v0.3.0 h1:SDNIJgmRrx5+6SnhjfxqeYfWhwo3/HlF0Cphqw2rewY=
+github.com/cpuguy83/tar2go v0.3.0/go.mod h1:2Ys2/Hu+iPHQRa4DjIVJ7UAaKnDhAhNACeK3A0Rr5rM=
`

	// Note: module here should be moduyle+version because this is checking the go module path on disk
	checkModule := func(ctx context.Context, gwc gwclient.Client, module string, spec *dalec.Spec) {
		t.Helper()
		res := solveT(ctx, t, gwc, newSolveRequest(withBuildTarget("debug/gomods"), withSpec(ctx, t, spec)))

		ref, err := res.SingleRef()
		if err != nil {
			t.Fatal(err)
		}

		stat, err := ref.StatFile(ctx, gwclient.StatRequest{
			Path: module,
		})
		if err != nil {
			t.Fatal(err)
		}

		if !fs.FileMode(stat.Mode).IsDir() {
			t.Fatal("expected directory")
		}
	}

	const srcName = "src1"

	baseSpec := func() *dalec.Spec {
		return &dalec.Spec{
			Sources: map[string]dalec.Source{
				srcName: {
					Generate: []*dalec.SourceGenerator{
						{
							Gomod: &dalec.GeneratorGomod{},
						},
					},
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"main.go": {Contents: gomodFixtureMain},
								"go.mod":  {Contents: gomodFixtureMod},
								"go.sum":  {Contents: gomodFixtureSum},
							},
						},
					},
				},
			},
		}
	}

	t.Run("no patch", func(t *testing.T) {
		t.Parallel()
		testEnv.RunTest(baseCtx, t, func(ctx context.Context, gwc gwclient.Client) {
			checkModule(ctx, gwc, "github.com/cpuguy83/tar2go@v0.3.1", baseSpec())
		})
	})

	t.Run("with patch", func(t *testing.T) {
		t.Parallel()
		t.Run("file", func(t *testing.T) {
			t.Parallel()
			testEnv.RunTest(baseCtx, t, func(ctx context.Context, gwc gwclient.Client) {
				spec := baseSpec()

				patchName := "patch"
				spec.Sources[patchName] = dalec.Source{
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents: downgradePatch,
						},
					},
				}

				spec.Patches = map[string][]dalec.PatchSpec{
					srcName: {{Source: patchName}},
				}

				checkModule(ctx, gwc, "github.com/cpuguy83/tar2go@v0.3.0", spec)
			})
		})
		t.Run("dir", func(t *testing.T) {
			t.Parallel()
			testEnv.RunTest(baseCtx, t, func(ctx context.Context, gwc gwclient.Client) {
				spec := baseSpec()

				patchName := "patch"
				spec.Sources[patchName] = dalec.Source{
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"patch-file": {Contents: downgradePatch},
							},
						},
					},
				}

				spec.Patches = map[string][]dalec.PatchSpec{
					srcName: {{Source: patchName, Path: "patch-file"}},
				}

				checkModule(ctx, gwc, "github.com/cpuguy83/tar2go@v0.3.0", spec)
			})
		})
	})

	t.Run("multi-module", func(t *testing.T) {
		t.Parallel()
		/*
			dir/
				module1/
					go.mod
					go.sum
					main.go
				module2/
					go.mod
					go.sum
					main.go
		*/

		pg := dalec.ProgressGroup("test-multi-module-gomod")

		contextSt := llb.Scratch().File(llb.Mkdir("/dir", 0644), pg).
			File(llb.Mkdir("/dir/module1", 0644), pg).
			File(llb.Mkfile("/dir/module1/go.mod", 0644, []byte(alternativeGomodFixtureMod)), pg).
			File(llb.Mkfile("/dir/module1/go.sum", 0644, []byte(alternativeGomodFixtureSum)), pg).
			File(llb.Mkfile("/dir/module1/main.go", 0644, []byte(alternativeGomodFixtureMain)), pg).
			File(llb.Mkdir("/dir/module2", 0644), pg).
			File(llb.Mkfile("/dir/module2/go.mod", 0644, []byte(gomodFixtureMod)), pg).
			File(llb.Mkfile("/dir/module2/go.sum", 0644, []byte(gomodFixtureSum)), pg).
			File(llb.Mkfile("/dir/module2/main.go", 0644, []byte(gomodFixtureMain)), pg)

		const contextName = "multi-module"
		spec := &dalec.Spec{
			Name: "test-dalec-context-source",
			Sources: map[string]dalec.Source{
				"src": {
					Context: &dalec.SourceContext{Name: contextName},
					Generate: []*dalec.SourceGenerator{
						{
							Gomod: &dalec.GeneratorGomod{
								Paths: []string{"./dir/module1", "./dir/module2"},
							},
						},
					},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					"golang": {
						Version: []string{},
					},
				},
			},
		}

		runTest(t, func(ctx context.Context, gwc gwclient.Client) {
			req := newSolveRequest(withSpec(ctx, t, spec), withBuildContext(ctx, t, contextName, contextSt), withBuildTarget("debug/gomods"))
			res := solveT(ctx, t, gwc, req)
			ref, err := res.SingleRef()
			if err != nil {
				t.Fatal(err)
			}
			deps := []string{"github.com/cpuguy83/tar2go@v0.3.1", "github.com/stretchr/testify@v1.7.0"}
			for _, dep := range deps {
				stat, err := ref.StatFile(ctx, gwclient.StatRequest{
					Path: dep,
				})
				if err != nil {
					t.Fatal(err)
				}

				if !fs.FileMode(stat.Mode).IsDir() {
					t.Fatal("expected directory")
				}
			}
		})
	})

	t.Run("with replace directive", func(t *testing.T) {
		t.Parallel()
		testEnv.RunTest(baseCtx, t, func(ctx context.Context, gwc gwclient.Client) {
			spec := &dalec.Spec{
				Sources: map[string]dalec.Source{
					srcName: {
						Generate: []*dalec.SourceGenerator{
							{
								Gomod: &dalec.GeneratorGomod{
									Edits: &dalec.GomodEdits{
										Replace: []dalec.GomodReplace{
											{Original: "github.com/cpuguy83/tar2go@v0.3.1", Update: "github.com/cpuguy83/tar2go@v0.3.0"},
										},
									},
								},
							},
						},
						Inline: &dalec.SourceInline{
							Dir: &dalec.SourceInlineDir{
								Files: map[string]*dalec.SourceInlineFile{
									"main.go": {Contents: gomodFixtureMain},
									"go.mod":  {Contents: gomodFixtureMod},
									"go.sum":  {Contents: gomodFixtureSum},
								},
							},
						},
					},
				},
			}

			res := solveT(ctx, t, gwc, newSolveRequest(withBuildTarget("debug/patched-sources"), withSpec(ctx, t, spec)))
			gomodContent := readFile(ctx, t, filepath.Join(srcName, "go.mod"), res)

			content := string(gomodContent)
			assert.Check(t, strings.Contains(content, "replace github.com/cpuguy83/tar2go"),
				"go.mod should contain replace directive, got:\n%s", content)
			assert.Check(t, strings.Contains(content, "v0.3.0"),
				"go.mod should reference v0.3.0, got:\n%s", content)
		})
	})
}

var (
	// Other existing fixtures...

	cargoFixtureToml = `
[package]
name = "cargo-test"
version = "0.1.0"
edition = "2021"

[dependencies]
once_cell = "1.18.0"  # Small crate with no dependencies

[lib]
path = "main.rs"
`

	cargoFixtureLock = `# This file is automatically @generated by Cargo.
# It is not intended for manual editing.
version = 3

[[package]]
name = "cargo-test"
version = "0.1.0"
dependencies = [
 "once_cell",
]

[[package]]
name = "once_cell"
version = "1.18.0"
source = "registry+https://github.com/rust-lang/crates.io-index"
checksum = "dd8b5dd2ae5ed71462c540258bedcb51965123ad7e7ccf4b9a8cafaa4a63576d"
`

	cargoFixtureMain = `
fn main() {
    use once_cell::sync::Lazy;

    static GREETING: Lazy<String> = Lazy::new(|| "Hello from Rust with Cargo!".to_string());
    println!("{}", *GREETING);
}
`
)

const (
	cargoAuthRegistryHost   = "cargo-registry.test"
	cargoAuthRegistryName   = "test-feed"
	cargoAuthRegistryToken  = "Bearer cargo-test-token"
	cargoAuthSecretID       = "dalec-cargo-token"
	cargoRegistryCertPath   = "/etc/cargo-test/registry.crt"
	cargoRegistryKeyPath    = "/etc/cargo-test/registry.key"
	cargoRegistryCAPath     = "/etc/cargo-test/registry-ca.crt"
	cargoRegistryConfigPath = "/work/.cargo/config.toml"
)

func startCargoRegistryFixture(ctx context.Context, t *testing.T, gwc gwclient.Client) (gitservices.ServerResult, []byte) {
	t.Helper()

	certPEM, keyPEM := cargoRegistryCertificate(t, cargoAuthRegistryHost)
	attr := &gitservices.Attributes{HTTPServerPath: "/usr/local/bin/git_http_server"}
	testState := gitservices.NewTestState(t, gwc, attr)
	registryRoot := llb.Image("alpine:latest", llb.WithMetaResolver(gwc)).
		File(llb.Mkdir(filepath.Dir(cargoRegistryCertPath), 0o755, llb.WithParents(true))).
		File(llb.Mkfile(cargoRegistryCertPath, 0o600, certPEM)).
		File(llb.Mkfile(cargoRegistryKeyPath, 0o600, keyPEM))
	registry := testState.StartCargoRegistryServer(ctx, registryRoot, cargoRegistryCertPath, cargoRegistryKeyPath, cargoAuthRegistryToken)

	return registry, certPEM
}

func cargoRegistryURL(registry gitservices.ServerResult) string {
	return fmt.Sprintf("sparse+https://%s:%d/index", cargoAuthRegistryHost, registry.Port)
}

func withCargoRegistryCA(worker llb.State, certPEM []byte) llb.State {
	return worker.
		File(llb.Mkdir(filepath.Dir(cargoRegistryCAPath), 0o755, llb.WithParents(true))).
		File(llb.Mkfile(cargoRegistryCAPath, 0o644, certPEM)).
		File(llb.Mkdir(filepath.Dir(cargoRegistryConfigPath), 0o755, llb.WithParents(true))).
		File(llb.Mkfile(cargoRegistryConfigPath, 0o644, []byte("[http]\ncainfo = \""+cargoRegistryCAPath+"\"\n"))).
		Run(dalec.ShArgs(`for bundle in /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-bundle.crt /etc/ssl/ca-bundle.pem /etc/ssl/cert.pem /etc/pki/tls/certs/ca-bundle.crt /etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem; do
	if [ -f "$bundle" ]; then cat "`+cargoRegistryCAPath+`" >> "$bundle"; fi
done`)).Root().
		AddEnv("CARGO_HTTP_CAINFO", cargoRegistryCAPath)
}

func TestSourceWithAuthenticatedCargohomeAndOfflineBuild(t *testing.T) {
	t.Parallel()
	ctx := startTestSpan(baseCtx, t)

	var cargoHome llb.State

	// The first solve exercises the DALEC frontend and the authenticated Cargo
	// fetch. The registry fixture rejects every request without the exact token.
	testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
		registry, certPEM := startCargoRegistryFixture(ctx, t, gwc)

		worker := withCargoRegistryCA(
			llb.Image("rust:latest", llb.WithMetaResolver(gwc)).
				File(llb.Symlink("/usr/local/cargo/bin/cargo", "/usr/bin/cargo")).
				File(llb.Symlink("/usr/local/cargo/bin/rustc", "/usr/bin/rustc")).
				File(llb.Symlink("/usr/local/rustup", "/root/.rustup")),
			certPEM,
		)
		registryURL := cargoRegistryURL(registry)
		spec := authenticatedCargoSpec()
		res := solveT(ctx, t, gwc, newSolveRequest(
			withBuildTarget("debug/cargohome"),
			withSpec(ctx, t, spec),
			withBuildArg(dalec.BuildArgDalecCargoRegistry, registryURL),
			withBuildArg(dalec.BuildArgDalecCargoRegistryName, cargoAuthRegistryName),
			withBuildContext(ctx, t, "cargohome-worker", worker),
			withExtraHost(cargoAuthRegistryHost, registry.IP),
			withIgnoreCache(),
		))

		assertReferenceDoesNotContain(ctx, t, res, cargoAuthRegistryToken)
		cargoHome = resultToState(t, res)
	}, testenv.WithSecrets(cargoAuthSecretID, cargoAuthRegistryToken))

	// The second solve has no secret session and no network entitlement. It can
	// succeed only if the first solve exported a usable, token-free Cargo home.
	testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
		source := authenticatedCargoSource()
		worker := llb.Image("rust:latest", llb.WithMetaResolver(gwc)).
			AddEnv("CARGO_HOME", "/cargo/registry").
			AddEnv("CARGO_NET_OFFLINE", "true").
			Run(
				dalec.ShArgs("cd /work/src && cargo build --offline && test -f target/debug/libcargo_auth_test.rlib"),
				llb.AddMount("/cargo/registry", cargoHome),
				llb.AddMount("/work/src", source),
				llb.Network(llb.NetModeNone),
			).Root()

		def, err := worker.Marshal(ctx)
		assert.NilError(t, err)
		_, err = gwc.Solve(ctx, gwclient.SolveRequest{Definition: def.ToPB(), Evaluate: true})
		assert.NilError(t, err)
	})
}

func authenticatedCargoSpec() *dalec.Spec {
	return &dalec.Spec{
		Sources: map[string]dalec.Source{
			"src": {
				Generate: []*dalec.SourceGenerator{{Cargohome: &dalec.GeneratorCargohome{}}},
				Inline: &dalec.SourceInline{Dir: &dalec.SourceInlineDir{Files: map[string]*dalec.SourceInlineFile{
					"Cargo.toml": {Contents: `[package]
name = "cargo-auth-test"
version = "0.1.0"
edition = "2021"

[dependencies]
dalec-auth-fixture = "0.1.0"

[lib]
path = "main.rs"
`},
					"main.rs": {Contents: `pub fn marker() -> &'static str {
    dalec_auth_fixture::marker()
}
`},
				}}},
			},
		},
	}
}

func authenticatedCargoSource() llb.State {
	return llb.Scratch().
		File(llb.Mkdir("/src", 0o755, llb.WithParents(true))).
		File(llb.Mkfile("/Cargo.toml", 0o644, []byte(`[package]
name = "cargo-auth-test"
version = "0.1.0"
edition = "2021"

[dependencies]
dalec-auth-fixture = "0.1.0"

[lib]
path = "main.rs"
`))).
		File(llb.Mkfile("/main.rs", 0o644, []byte(`pub fn marker() -> &'static str {
    dalec_auth_fixture::marker()
}
`)))
}

func cargoRegistryCertificate(t *testing.T, hostname string) ([]byte, []byte) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	assert.NilError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: hostname},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:              []string{hostname},
	}
	template.KeyUsage |= x509.KeyUsageCertSign
	certDER, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	assert.NilError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(private)
	assert.NilError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

func assertReferenceDoesNotContain(ctx context.Context, t *testing.T, res *gwclient.Result, forbidden string) {
	t.Helper()
	ref, err := res.SingleRef()
	assert.NilError(t, err)

	var walk func(string)
	walk = func(dir string) {
		entries, err := ref.ReadDir(ctx, gwclient.ReadDirRequest{Path: dir})
		assert.NilError(t, err)
		for _, entry := range entries {
			entryPath := filepath.Join(dir, entry.Path)
			if fs.FileMode(entry.Mode).IsDir() {
				walk(entryPath)
				continue
			}
			contents, err := ref.ReadFile(ctx, gwclient.ReadRequest{Filename: entryPath})
			assert.NilError(t, err)
			if err := scanForForbiddenContent(entryPath, contents, []byte(forbidden)); err != nil {
				t.Fatal(err)
			}
		}
	}
	walk("")
}

const maxArchiveScanDepth = 32

func scanForForbiddenContent(path string, contents, forbidden []byte) error {
	return scanForForbiddenContentAtDepth(path, contents, forbidden, 0)
}

func scanForForbiddenContentAtDepth(path string, contents, forbidden []byte, depth int) error {
	if bytes.Contains(contents, forbidden) {
		return fmt.Errorf("exported output contains the registry token in %q", path)
	}
	if depth >= maxArchiveScanDepth {
		return nil
	}

	switch {
	case bytes.HasPrefix(contents, []byte("!<arch>\n")):
		return scanArArchive(path, contents, forbidden, depth+1)
	case bytes.HasPrefix(contents, []byte{0xed, 0xab, 0xee, 0xdb}):
		return scanRPMArchive(path, contents, forbidden, depth+1)
	case bytes.HasPrefix(contents, []byte{0x1f, 0x8b}):
		return scanGzipArchive(path, contents, forbidden, depth+1)
	case bytes.HasPrefix(contents, []byte{0xfd, '7', 'z', 'X', 'Z', 0x00}):
		return scanXZArchive(path, contents, forbidden, depth+1)
	case bytes.HasPrefix(contents, []byte("BZh")):
		return scanBzip2Archive(path, contents, forbidden, depth+1)
	case bytes.HasPrefix(contents, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		return scanZstdArchive(path, contents, forbidden, depth+1)
	case bytes.HasPrefix(contents, []byte("PK\x03\x04")),
		bytes.HasPrefix(contents, []byte("PK\x05\x06")),
		bytes.HasPrefix(contents, []byte("PK\x07\x08")):
		return scanZipArchive(path, contents, forbidden, depth+1)
	case strings.HasSuffix(strings.ToLower(path), ".tar"):
		return scanTarArchive(path, contents, forbidden, depth+1)
	default:
		return nil
	}
}

func scanRPMArchive(path string, contents, forbidden []byte, depth int) error {
	reader := bytes.NewReader(contents)
	pkg, err := rpm.Read(reader)
	if err != nil {
		return fmt.Errorf("read RPM archive %q: %w", path, err)
	}
	payload := contents[len(contents)-reader.Len():]
	return scanRPMPayload(path, pkg.PayloadFormat(), pkg.PayloadCompression(), payload, forbidden, depth)
}

func scanRPMPayload(path, format, compression string, payload, forbidden []byte, depth int) error {
	var decompressor io.Reader
	var closeFn func() error
	switch strings.ToLower(compression) {
	case "", "none":
		decompressor = bytes.NewReader(payload)
	case "gzip", "gz":
		reader, err := gzip.NewReader(bytes.NewReader(payload))
		if err != nil {
			return fmt.Errorf("decompress RPM payload %q: %w", path, err)
		}
		decompressor, closeFn = reader, reader.Close
	case "bzip2", "bzip":
		decompressor = bzip2.NewReader(bytes.NewReader(payload))
	case "xz":
		reader, err := xz.NewReader(bytes.NewReader(payload))
		if err != nil {
			return fmt.Errorf("decompress RPM payload %q: %w", path, err)
		}
		decompressor = reader
	case "zstd", "zstandard":
		reader, err := zstd.NewReader(bytes.NewReader(payload))
		if err != nil {
			return fmt.Errorf("decompress RPM payload %q: %w", path, err)
		}
		decompressor, closeFn = reader, func() error { reader.Close(); return nil }
	default:
		return fmt.Errorf("unsupported RPM payload compression %q in %q", compression, path)
	}

	decompressed, err := io.ReadAll(decompressor)
	if closeFn != nil {
		closeErr := closeFn()
		if err == nil {
			err = closeErr
		}
	}
	if err != nil {
		return fmt.Errorf("read RPM payload %q: %w", path, err)
	}
	if !strings.EqualFold(format, "cpio") {
		return fmt.Errorf("unsupported RPM payload format %q in %q", format, path)
	}
	return scanCPIOArchive(path, decompressed, forbidden, depth)
}

func scanCPIOArchive(path string, contents, forbidden []byte, depth int) error {
	const headerSize = 110
	for offset := 0; offset < len(contents); {
		if len(contents)-offset < headerSize {
			return fmt.Errorf("read CPIO archive %q: truncated entry header", path)
		}
		header := contents[offset : offset+headerSize]
		if string(header[:6]) != "070701" && string(header[:6]) != "070702" {
			return fmt.Errorf("read CPIO archive %q: invalid entry header", path)
		}
		fileSize, err := strconv.ParseUint(string(header[54:62]), 16, 32)
		if err != nil {
			return fmt.Errorf("read CPIO archive %q: invalid file size", path)
		}
		nameSize, err := strconv.ParseUint(string(header[94:102]), 16, 32)
		if err != nil || nameSize == 0 {
			return fmt.Errorf("read CPIO archive %q: invalid file name size", path)
		}
		nameStart := offset + headerSize
		nameEnd := nameStart + int(nameSize)
		if nameEnd > len(contents) {
			return fmt.Errorf("read CPIO archive %q: truncated file name", path)
		}
		name := strings.TrimRight(string(contents[nameStart:nameEnd]), "\x00")
		dataStart := (nameEnd + 3) &^ 3
		dataEnd := dataStart + int(fileSize)
		if dataEnd > len(contents) {
			return fmt.Errorf("read CPIO archive %q: truncated file %q", path, name)
		}
		if name == "TRAILER!!!" {
			return nil
		}
		if err := scanForForbiddenContentAtDepth(path+"!/"+name, contents[dataStart:dataEnd], forbidden, depth); err != nil {
			return err
		}
		offset = (dataEnd + 3) &^ 3
	}
	return fmt.Errorf("read CPIO archive %q: missing trailer", path)
}

func scanGzipArchive(path string, contents, forbidden []byte, depth int) error {
	reader, err := gzip.NewReader(bytes.NewReader(contents))
	if err != nil {
		return fmt.Errorf("read gzip archive %q: %w", path, err)
	}
	decompressed, err := io.ReadAll(reader)
	closeErr := reader.Close()
	if err != nil {
		return fmt.Errorf("read gzip archive %q: %w", path, err)
	}
	if closeErr != nil {
		return fmt.Errorf("close gzip archive %q: %w", path, closeErr)
	}

	archivePath := path + "!/gzip"
	return scanDecompressedArchive(archivePath, decompressed, forbidden, depth)
}

func scanXZArchive(path string, contents, forbidden []byte, depth int) error {
	reader, err := xz.NewReader(bytes.NewReader(contents))
	if err != nil {
		return fmt.Errorf("read xz archive %q: %w", path, err)
	}
	decompressed, err := io.ReadAll(reader)
	if err != nil {
		return fmt.Errorf("read xz archive %q: %w", path, err)
	}
	return scanDecompressedArchive(path+"!/xz", decompressed, forbidden, depth)
}

func scanBzip2Archive(path string, contents, forbidden []byte, depth int) error {
	decompressed, err := io.ReadAll(bzip2.NewReader(bytes.NewReader(contents)))
	if err != nil {
		return fmt.Errorf("read bzip2 archive %q: %w", path, err)
	}
	return scanDecompressedArchive(path+"!/bzip2", decompressed, forbidden, depth)
}

func scanZstdArchive(path string, contents, forbidden []byte, depth int) error {
	reader, err := zstd.NewReader(bytes.NewReader(contents))
	if err != nil {
		return fmt.Errorf("read zstd archive %q: %w", path, err)
	}
	decompressed, err := io.ReadAll(reader)
	reader.Close()
	if err != nil {
		return fmt.Errorf("read zstd archive %q: %w", path, err)
	}
	return scanDecompressedArchive(path+"!/zstd", decompressed, forbidden, depth)
}

func scanDecompressedArchive(path string, decompressed, forbidden []byte, depth int) error {
	if tarData(decompressed) {
		return scanTarArchive(path, decompressed, forbidden, depth)
	}
	return scanForForbiddenContentAtDepth(path, decompressed, forbidden, depth)
}

func scanTarArchive(path string, contents, forbidden []byte, depth int) error {
	reader := tar.NewReader(bytes.NewReader(contents))
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read tar archive %q: %w", path, err)
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}

		fileContents, err := io.ReadAll(reader)
		if err != nil {
			return fmt.Errorf("read %q from tar archive %q: %w", header.Name, path, err)
		}
		if err := scanForForbiddenContentAtDepth(path+"!/"+header.Name, fileContents, forbidden, depth); err != nil {
			return err
		}
	}
}

func scanZipArchive(path string, contents, forbidden []byte, depth int) error {
	archive, err := zip.NewReader(bytes.NewReader(contents), int64(len(contents)))
	if err != nil {
		return fmt.Errorf("read zip archive %q: %w", path, err)
	}
	for _, file := range archive.File {
		if file.FileInfo().IsDir() {
			continue
		}
		reader, err := file.Open()
		if err != nil {
			return fmt.Errorf("open %q from zip archive %q: %w", file.Name, path, err)
		}
		fileContents, readErr := io.ReadAll(reader)
		closeErr := reader.Close()
		if readErr != nil {
			return fmt.Errorf("read %q from zip archive %q: %w", file.Name, path, readErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close %q from zip archive %q: %w", file.Name, path, closeErr)
		}
		if err := scanForForbiddenContentAtDepth(path+"!/"+file.Name, fileContents, forbidden, depth); err != nil {
			return err
		}
	}
	return nil
}

func scanArArchive(path string, contents, forbidden []byte, depth int) error {
	const arHeaderSize = 60

	for offset := len("!<arch>\n"); offset < len(contents); {
		if len(contents)-offset < arHeaderSize {
			return fmt.Errorf("read ar archive %q: truncated entry header", path)
		}
		header := contents[offset : offset+arHeaderSize]
		if string(header[58:60]) != "`\n" {
			return fmt.Errorf("read ar archive %q: invalid entry header", path)
		}
		size, err := strconv.ParseInt(strings.TrimSpace(string(header[48:58])), 10, 64)
		if err != nil || size < 0 || size > int64(len(contents)-offset-arHeaderSize) {
			return fmt.Errorf("read ar archive %q: invalid entry size", path)
		}

		name := strings.TrimSpace(string(header[:16]))
		start := offset + arHeaderSize
		end := start + int(size)
		if err := scanForForbiddenContentAtDepth(path+"!/"+name, contents[start:end], forbidden, depth); err != nil {
			return err
		}

		offset = end
		if offset%2 != 0 {
			offset++
		}
	}
	return nil
}

func tarData(contents []byte) bool {
	_, err := tar.NewReader(bytes.NewReader(contents)).Next()
	return err == nil || err == io.EOF
}

func TestScanForForbiddenContentInNestedCargoArchive(t *testing.T) {
	t.Parallel()

	const token = "Bearer cargo-test-token"
	cargoHome := tarGzipFixture(t, map[string][]byte{
		"credentials.toml": []byte("[registry]\ntoken = \"" + token + "\"\n"),
	})
	sourceArchive := tarGzipFixture(t, map[string][]byte{
		"xxxdalecCargoHomeInternal.tar.gz": cargoHome,
	})
	if bytes.Contains(sourceArchive, []byte(token)) {
		t.Fatal("compressed fixture unexpectedly contains the token in the outer bytes")
	}

	err := scanForForbiddenContent("package.orig.tar.gz", sourceArchive, []byte(token))
	if err == nil || !strings.Contains(err.Error(), "credentials.toml") {
		t.Fatalf("expected nested Cargo credentials to be detected, got %v", err)
	}
}

func TestScanForForbiddenContentInCompressedRPMPayload(t *testing.T) {
	t.Parallel()

	const token = "Bearer cargo-test-token"
	var cpio bytes.Buffer
	writeNewcFixtureEntry(t, &cpio, "usr/share/cargo-home/credentials.toml", []byte("token = \""+token+"\"\n"))
	writeNewcFixtureEntry(t, &cpio, "TRAILER!!!", nil)

	var compressed bytes.Buffer
	gzipWriter := gzip.NewWriter(&compressed)
	if _, err := gzipWriter.Write(cpio.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(compressed.Bytes(), []byte(token)) {
		t.Fatal("compressed RPM fixture unexpectedly contains the token in its raw bytes")
	}

	err := scanRPMPayload("package.src.rpm", "cpio", "gzip", compressed.Bytes(), []byte(token), 0)
	if err == nil || !strings.Contains(err.Error(), "credentials.toml") {
		t.Fatalf("expected nested RPM credentials to be detected, got %v", err)
	}
}

func writeNewcFixtureEntry(t *testing.T, output *bytes.Buffer, name string, contents []byte) {
	t.Helper()
	fields := []uint32{1, 0o100600, 0, 0, 1, 0, uint32(len(contents)), 0, 0, 0, 0, uint32(len(name) + 1), 0}
	if _, err := fmt.Fprintf(output, "070701"); err != nil {
		t.Fatal(err)
	}
	for _, field := range fields {
		if _, err := fmt.Fprintf(output, "%08x", field); err != nil {
			t.Fatal(err)
		}
	}
	output.WriteString(name)
	output.WriteByte(0)
	for output.Len()%4 != 0 {
		output.WriteByte(0)
	}
	output.Write(contents)
	for output.Len()%4 != 0 {
		output.WriteByte(0)
	}
}

func tarGzipFixture(t *testing.T, files map[string][]byte) []byte {
	t.Helper()

	var output bytes.Buffer
	gzipWriter := gzip.NewWriter(&output)
	tarWriter := tar.NewWriter(gzipWriter)
	for name, contents := range files {
		if err := tarWriter.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(contents))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tarWriter.Write(contents); err != nil {
			t.Fatal(err)
		}
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

func TestSourceWithCargohome(t *testing.T) {
	t.Parallel()

	const downgradePatch = `diff --git a/Cargo.toml b/Cargo.toml
--- a/Cargo.toml
+++ b/Cargo.toml
@@ -7,1 +7,1 @@
-once_cell = "1.18.0"  # Small crate with no dependencies
+once_cell = "1.17.0"  # Small crate with no dependencies
`
	// Helper function to check if a specific Cargo registry directory exists
	checkCargoRegistry := func(ctx context.Context, gwc gwclient.Client, registryPath string, spec *dalec.Spec) {
		t.Helper()
		res := solveT(ctx, t, gwc, newSolveRequest(withBuildTarget("debug/cargohome"), withSpec(ctx, t, spec)))

		ref, err := res.SingleRef()
		if err != nil {
			t.Fatal(err)
		}

		stat, err := ref.StatFile(ctx, gwclient.StatRequest{
			Path: filepath.Join("registry", registryPath),
		})
		if err != nil {
			t.Fatal(err)
		}

		if !fs.FileMode(stat.Mode).IsDir() {
			t.Fatal("expected directory")
		}
	}

	const srcName = "src1"

	baseSpec := func() *dalec.Spec {
		return &dalec.Spec{
			Sources: map[string]dalec.Source{
				srcName: {
					Generate: []*dalec.SourceGenerator{
						{
							Cargohome: &dalec.GeneratorCargohome{},
						},
					},
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"main.rs":    {Contents: cargoFixtureMain},
								"Cargo.toml": {Contents: cargoFixtureToml},
								"Cargo.lock": {Contents: cargoFixtureLock},
							},
						},
					},
				},
			},
		}
	}

	t.Run("no patch", func(t *testing.T) {
		t.Parallel()
		testEnv.RunTest(baseCtx, t, func(ctx context.Context, gwc gwclient.Client) {
			checkCargoRegistry(ctx, gwc, "index", baseSpec())
		})
	})

	t.Run("with patch", func(t *testing.T) {
		t.Parallel()
		t.Run("file", func(t *testing.T) {
			t.Parallel()
			testEnv.RunTest(baseCtx, t, func(ctx context.Context, gwc gwclient.Client) {
				spec := baseSpec()

				patchName := "patch"
				spec.Sources[patchName] = dalec.Source{
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents: downgradePatch,
						},
					},
				}

				spec.Patches = map[string][]dalec.PatchSpec{
					srcName: {{Source: patchName}},
				}

				checkCargoRegistry(ctx, gwc, "index", spec)
			})
		})
		t.Run("dir", func(t *testing.T) {
			t.Parallel()
			testEnv.RunTest(baseCtx, t, func(ctx context.Context, gwc gwclient.Client) {
				spec := baseSpec()

				patchName := "patch"
				spec.Sources[patchName] = dalec.Source{
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"patch-file": {Contents: downgradePatch},
							},
						},
					},
				}

				spec.Patches = map[string][]dalec.PatchSpec{
					srcName: {{Source: patchName, Path: "patch-file"}},
				}

				checkCargoRegistry(ctx, gwc, "index", spec)
			})
		})
	})

	t.Run("multi-module", func(t *testing.T) {
		t.Parallel()

		pg := dalec.ProgressGroup("test-multi-module-cargo")

		// Create a context with multiple cargo modules
		contextSt := llb.Scratch().File(llb.Mkdir("/dir", 0644), pg).
			File(llb.Mkdir("/dir/module1", 0644), pg).
			File(llb.Mkfile("/dir/module1/Cargo.toml", 0644, []byte(cargoFixtureToml)), pg).
			File(llb.Mkfile("/dir/module1/Cargo.lock", 0644, []byte(cargoFixtureLock)), pg).
			File(llb.Mkfile("/dir/module1/main.rs", 0644, []byte(cargoFixtureMain)), pg).
			File(llb.Mkdir("/dir/module2", 0644), pg).
			File(llb.Mkfile("/dir/module2/Cargo.toml", 0644, []byte(cargoFixtureToml)), pg).
			File(llb.Mkfile("/dir/module2/Cargo.lock", 0644, []byte(cargoFixtureLock)), pg).
			File(llb.Mkfile("/dir/module2/main.rs", 0644, []byte(cargoFixtureMain)), pg)

		const contextName = "multi-cargo-module"
		spec := &dalec.Spec{
			Name: "test-dalec-cargo-context-source",
			Sources: map[string]dalec.Source{
				"src": {
					Context: &dalec.SourceContext{Name: contextName},
					Generate: []*dalec.SourceGenerator{
						{
							Cargohome: &dalec.GeneratorCargohome{
								Paths: []string{"./dir/module1", "./dir/module2"},
							},
						},
					},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					"rust": {
						Version: []string{},
					},
				},
			},
		}

		runTest(t, func(ctx context.Context, gwc gwclient.Client) {
			req := newSolveRequest(withSpec(ctx, t, spec), withBuildContext(ctx, t, contextName, contextSt), withBuildTarget("debug/cargohome"))

			res := solveT(ctx, t, gwc, req)
			ref, err := res.SingleRef()
			if err != nil {
				t.Fatal(err)
			}

			// Check that the registry directory exists
			stat, err := ref.StatFile(ctx, gwclient.StatRequest{
				Path: "registry/index",
			})
			if err != nil {
				t.Fatal(err)
			}
			if !fs.FileMode(stat.Mode).IsDir() {
				t.Fatal("expected directory")
			}
		})
	})
}

func TestDebugGomodSourceFilterConfig(t *testing.T) {
	t.Parallel()

	spec := &dalec.Spec{
		Name:        "test-source-filter-gomod",
		Version:     "0.0.1",
		Revision:    "1",
		License:     "MIT",
		Website:     "https://github.com/project-dalec/dalec",
		Vendor:      "Dalec",
		Packager:    "Dalec",
		Description: "Testing source filter config with gomod",
		Sources: map[string]dalec.Source{
			"src": {
				Generate: []*dalec.SourceGenerator{{Gomod: &dalec.GeneratorGomod{}}},
				Inline: &dalec.SourceInline{
					Dir: &dalec.SourceInlineDir{
						Files: map[string]*dalec.SourceInlineFile{
							"main.go": {Contents: gomodFixtureMain},
							"go.mod":  {Contents: gomodFixtureMod},
							"go.sum":  {Contents: gomodFixtureSum},
						},
					},
				},
			},
		},
		Dependencies: &dalec.PackageDependencies{
			Build: map[string]dalec.PackageConstraints{
				"golang": {},
			},
		},
	}

	filterConfig := llb.Scratch().File(llb.Mkfile("/source-filter.yml", 0o644, []byte(`
global_excludes:
  - github.com/cpuguy83/tar2go@v0.3.1
`)))

	runTest(t, func(ctx context.Context, gwc gwclient.Client) {
		req := newSolveRequest(
			withBuildTarget("debug/gomods"),
			withSpec(ctx, t, spec),
			withBuildContext(ctx, t, dalec.DefaultSourceOptionsContextName, filterConfig),
			withBuildArg(dalec.BuildArgDalecSourceFilterConfigPath, "/source-filter.yml"),
		)

		res := solveT(ctx, t, gwc, req)
		ref, err := res.SingleRef()
		assert.NilError(t, err)

		_, err = ref.StatFile(ctx, gwclient.StatRequest{Path: "github.com/cpuguy83/tar2go@v0.3.1"})
		assert.Assert(t, err != nil, "expected filtered gomod directory to be absent")

		_, err = ref.StatFile(ctx, gwclient.StatRequest{Path: "cache"})
		assert.NilError(t, err)
	})
}

// TestGomodDepsExcludesZipCache is an integration-level regression test for
// GomodDeps' built-in zip-cache exclusion. It runs a real `go mod download`
// through the "debug/gomods" target and inspects the resulting filesystem,
// rather than only unit-testing the LLB the generator constructs.
func TestGomodDepsExcludesZipCache(t *testing.T) {
	t.Parallel()

	const (
		module    = "github.com/cpuguy83/tar2go"
		version   = "v0.3.1"
		moduleDir = module + "@" + version
		// Real on-disk layout of the go module cache for this module/version,
		// as populated by `go mod download` under $GOMODCACHE.
		zipPath  = "cache/download/" + module + "/@v/" + version + ".zip"
		modPath  = "cache/download/" + module + "/@v/" + version + ".mod"
		infoPath = "cache/download/" + module + "/@v/" + version + ".info"
	)

	newSpec := func() *dalec.Spec {
		return &dalec.Spec{
			Name:        "test-gomod-zip-cache-excludes",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Testing that GomodDeps excludes the go module zip cache",
			Sources: map[string]dalec.Source{
				"src": {
					Generate: []*dalec.SourceGenerator{{Gomod: &dalec.GeneratorGomod{}}},
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"main.go": {Contents: gomodFixtureMain},
								"go.mod":  {Contents: gomodFixtureMod},
								"go.sum":  {Contents: gomodFixtureSum},
							},
						},
					},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					"golang": {},
				},
			},
		}
	}

	t.Run("when no source filter is configured, the module zip is excluded but the extracted module and its metadata remain", func(t *testing.T) {
		t.Parallel()

		runTest(t, func(ctx context.Context, gwc gwclient.Client) {
			req := newSolveRequest(withBuildTarget("debug/gomods"), withSpec(ctx, t, newSpec()))
			res := solveT(ctx, t, gwc, req)
			ref, err := res.SingleRef()
			assert.NilError(t, err)

			_, err = ref.StatFile(ctx, gwclient.StatRequest{Path: zipPath})
			assert.Assert(t, err != nil, "expected module zip cache file %q to be excluded from GomodDeps output", zipPath)

			stat, err := ref.StatFile(ctx, gwclient.StatRequest{Path: moduleDir})
			assert.NilError(t, err, "extracted module sources must still be present")
			assert.Assert(t, fs.FileMode(stat.Mode).IsDir())

			_, err = ref.StatFile(ctx, gwclient.StatRequest{Path: modPath})
			assert.NilError(t, err, "go.mod cache metadata must be retained")

			_, err = ref.StatFile(ctx, gwclient.StatRequest{Path: infoPath})
			assert.NilError(t, err, "module info cache metadata must be retained")
		})
	})

	t.Run("when a downstream source filter negates the zip exclude, the zip remains excluded", func(t *testing.T) {
		t.Parallel()

		// This directly exercises the pattern-ordering fix: a downstream
		// config that (accidentally or otherwise) tries to re-include the
		// zip cache via a "!" negated pattern must not be able to override
		// the generator's mandatory exclude.
		filterConfig := llb.Scratch().File(llb.Mkfile("/source-filter.yml", 0o644, []byte(`
global_excludes:
  - "!cache/download/**/*.zip"
`)))

		runTest(t, func(ctx context.Context, gwc gwclient.Client) {
			req := newSolveRequest(
				withBuildTarget("debug/gomods"),
				withSpec(ctx, t, newSpec()),
				withBuildContext(ctx, t, dalec.DefaultSourceOptionsContextName, filterConfig),
				withBuildArg(dalec.BuildArgDalecSourceFilterConfigPath, "/source-filter.yml"),
			)
			res := solveT(ctx, t, gwc, req)
			ref, err := res.SingleRef()
			assert.NilError(t, err)

			_, err = ref.StatFile(ctx, gwclient.StatRequest{Path: zipPath})
			assert.Assert(t, err != nil, "a downstream negated pattern must not be able to re-include the module zip cache")
		})
	})
}

func TestDebugSourcesSourceFilterConfig(t *testing.T) {
	t.Parallel()

	spec := &dalec.Spec{
		Name:        "test-source-filter-debug-sources",
		Version:     "0.0.1",
		Revision:    "1",
		License:     "MIT",
		Website:     "https://github.com/project-dalec/dalec",
		Vendor:      "Dalec",
		Packager:    "Dalec",
		Description: "Testing source filter config with debug sources",
		Sources: map[string]dalec.Source{
			"src": {
				Inline: &dalec.SourceInline{
					Dir: &dalec.SourceInlineDir{
						Files: map[string]*dalec.SourceInlineFile{
							"keep.txt": {Contents: "keep"},
							"drop.txt": {Contents: "drop"},
						},
					},
				},
			},
		},
	}

	filterConfig := llb.Scratch().File(llb.Mkfile("/source-filter.yml", 0o644, []byte(`
global_excludes:
  - drop.txt
`)))

	runTest(t, func(ctx context.Context, gwc gwclient.Client) {
		req := newSolveRequest(
			withBuildTarget("debug/sources"),
			withSpec(ctx, t, spec),
			withBuildContext(ctx, t, dalec.DefaultSourceOptionsContextName, filterConfig),
			withBuildArg(dalec.BuildArgDalecSourceFilterConfigPath, "/source-filter.yml"),
		)

		res := solveT(ctx, t, gwc, req)
		ref, err := res.SingleRef()
		assert.NilError(t, err)

		_, err = ref.StatFile(ctx, gwclient.StatRequest{Path: "src/keep.txt"})
		assert.NilError(t, err)

		_, err = ref.StatFile(ctx, gwclient.StatRequest{Path: "src/drop.txt"})
		assert.Assert(t, err != nil, "expected filtered source file to be absent")
	})
}

func TestSourceContext(t *testing.T) {
	t.Parallel()

	pg := dalec.ProgressGroup("test-dalec-context-source")

	contextSt := llb.Scratch().
		File(llb.Mkfile("/base", 0o644, nil), pg).
		File(llb.Mkdir("/foo/bar", 0o755, llb.WithParents(true)), pg).
		File(llb.Mkfile("/foo/file", 0o644, nil), pg).
		File(llb.Mkfile("/foo/bar/another", 0o644, nil), pg)

	spec := &dalec.Spec{
		Name: "test-dalec-context-source",
		Sources: map[string]dalec.Source{
			"basic":         {Context: &dalec.SourceContext{}},
			"with-path":     {Path: "/foo/bar", Context: &dalec.SourceContext{}},
			"with-includes": {Includes: []string{"foo/**/*"}, Context: &dalec.SourceContext{}},
			"with-excludes": {Excludes: []string{"foo/**/*"}, Context: &dalec.SourceContext{}},
			"with-path-and-includes-excludes": {
				Path:     "/foo",
				Includes: []string{"file", "bar"},
				Excludes: []string{"bar/another"},
				Context:  &dalec.SourceContext{},
			},
		},
	}

	runTest(t, func(ctx context.Context, gwc gwclient.Client) {
		req := newSolveRequest(withSpec(ctx, t, spec), withBuildContext(ctx, t, "context", contextSt), withBuildTarget("debug/sources"))
		res := solveT(ctx, t, gwc, req)
		ref, err := res.SingleRef()
		if err != nil {
			t.Fatal(err)
		}

		dir := bkfs.FromRef(ctx, ref)

		existsNotDir := checkFileStatOpt{Exists: true}
		existsDir := checkFileStatOpt{Exists: true, IsDir: true}
		notExists := checkFileStatOpt{}

		checkFileStat(t, dir, "basic/base", existsNotDir)
		checkFileStat(t, dir, "basic/foo/bar", existsDir)
		checkFileStat(t, dir, "basic/foo/file", existsNotDir)
		checkFileStat(t, dir, "basic/foo/bar/another", existsNotDir)

		checkFileStat(t, dir, "with-path/base", notExists)
		checkFileStat(t, dir, "with-path/foo", notExists)
		checkFileStat(t, dir, "with-path/another", existsNotDir)

		checkFileStat(t, dir, "with-includes/base", notExists)
		checkFileStat(t, dir, "with-includes/foo/bar", existsDir)
		checkFileStat(t, dir, "with-includes/foo/file", existsNotDir)
		checkFileStat(t, dir, "with-includes/foo/bar/another", existsNotDir)

		checkFileStat(t, dir, "with-excludes/base", existsNotDir)
		checkFileStat(t, dir, "with-excludes/foo", existsDir)
		checkFileStat(t, dir, "with-excludes/foo/file", notExists)
		checkFileStat(t, dir, "with-excludes/foo/bar", notExists)

		checkFileStat(t, dir, "with-path-and-includes-excludes/base", notExists)
		checkFileStat(t, dir, "with-path-and-includes-excludes/foo", notExists)
		checkFileStat(t, dir, "with-path-and-includes-excludes/file", existsNotDir)
		checkFileStat(t, dir, "with-path-and-includes-excludes/bar", existsDir)
		checkFileStat(t, dir, "with-path-and-includes-excludes/bar/another", notExists)
	})
}

type checkFileStatOpt struct {
	IsDir  bool
	Exists bool
}

func checkFileStat(t *testing.T, dir fs.FS, p string, opt checkFileStatOpt) {
	t.Helper()

	stat, err := fs.Stat(dir, p)
	if err != nil && !os.IsNotExist(err) {
		// TODO: the error returned from the buildkit client is not giving us what we want here.
		// So we need to check the error string for now
		if !strings.Contains(err.Error(), "no such file or directory") {
			t.Error(err)
			return
		}

		if opt.Exists {
			t.Errorf("file %q should exist", p)
		}
		return
	}

	if !opt.Exists {
		t.Errorf("file %q should not exist", p)
		return
	}

	if stat == nil {
		return
	}

	if stat.IsDir() != opt.IsDir {
		t.Errorf("expected file %q isDir=%v, got %v", p, opt.IsDir, stat.IsDir())
	}
}

func TestPatchSources_MalformedPatch(t *testing.T) {
	t.Parallel()

	contextSt := llb.Scratch()

	testEnv.RunTest(baseCtx, t, func(ctx context.Context, gwc gwclient.Client) {
		spec := &dalec.Spec{
			Name:        "test-patch-sources",
			License:     "MIT",
			Version:     "1.0.0",
			Revision:    "1",
			Description: "This is a test package",
			Website:     "https://example.com",
			Patches: map[string][]dalec.PatchSpec{
				"source1": {
					{Source: "malformed_patch"},
				},
			},
			Sources: map[string]dalec.Source{
				"source1": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents: "Hello World",
						},
					},
				},
				"malformed_patch": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents: "invalid patch content",
						},
					},
				},
			},
		}

		req := newSolveRequest(withBuildTarget("debug/patched-sources"), withBuildContext(ctx, t, "context", contextSt), withSpec(ctx, t, spec))
		req.Evaluate = true
		_, err := gwc.Solve(ctx, req)
		if err == nil {
			t.Fatal("expected error, got none")
		}
	})
}

func TestPatchSources_ConflictingPatches(t *testing.T) {
	t.Parallel()

	contextSt := llb.Scratch()

	testEnv.RunTest(baseCtx, t, func(ctx context.Context, gwc gwclient.Client) {
		spec := &dalec.Spec{
			Name:        "test-patch-sources",
			License:     "MIT",
			Version:     "1.0.0",
			Revision:    "1",
			Description: "This is a test package",
			Website:     "https://example.com",
			Patches: map[string][]dalec.PatchSpec{
				"source1": {
					{Source: "patch1"},
					{Source: "patch2"},
				},
			},
			Sources: map[string]dalec.Source{
				"source1": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents: "Hello World",
						},
					},
				},
				"patch1": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents: "diff --git a/file.txt b/file.txt\nindex 123..456 100644\n--- a/file.txt\n+++ b/file.txt\n@@ -1 +1 @@\n-Hello World\n+Hello Universe",
						},
					},
				},
				"patch2": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents: "diff --git a/file.txt b/file.txt\nindex 123..789 100644\n--- a/file.txt\n+++ b/file.txt\n@@ -1 +1 @@\n-Hello World\n+Hello Galaxy",
						},
					},
				},
			},
		}

		req := newSolveRequest(withBuildTarget("debug/patched-sources"), withBuildContext(ctx, t, "context", contextSt), withSpec(ctx, t, spec))
		req.Evaluate = true
		_, err := gwc.Solve(ctx, req)
		if err == nil {
			t.Fatal("expected error, got none")
		}
	})
}

const pipFixtureRequirements = `certifi==2023.7.22
`

const pipFixtureMain = `#!/usr/bin/env python3
import certifi

def main():
    print("Hello from Python with pip dependencies!")
    print(f"Certifi version: {certifi.__version__}")
    print(f"Certifi provides certificates: {len(certifi.where()) > 0}")

if __name__ == "__main__":
    main()
`
