package test

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cavaliergopher/rpm"
	"github.com/containerd/platforms"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/exporter/containerimage/exptypes"
	"github.com/moby/buildkit/frontend/dockerfile/shell"
	gwclient "github.com/moby/buildkit/frontend/gateway/client"
	moby_buildkit_v1_frontend "github.com/moby/buildkit/frontend/gateway/pb"
	"github.com/moby/buildkit/util/stack"
	"github.com/moby/go-archive/compression"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/project-dalec/dalec"
	"github.com/project-dalec/dalec/frontend"
	"github.com/project-dalec/dalec/frontend/pkg/bkfs"
	"github.com/project-dalec/dalec/internal/test"
	"github.com/project-dalec/dalec/targets"
	"github.com/project-dalec/dalec/test/testenv"
	"golang.org/x/exp/maps"
	"gotest.tools/v3/assert"
	"gotest.tools/v3/assert/cmp"
	"gotest.tools/v3/skip"
)

type workerConfig struct {
	// CreateRepo takes in a state which is the output of the sign target,
	// as well as optional state options for additional configuration.
	// the output [llb.StateOption] should install the repo into the worker image.
	CreateRepo func(st llb.State, repoPath string, opts ...llb.StateOption) llb.StateOption
	SignRepo   func(st llb.State, repoPath string) llb.StateOption
	// ContextName is the name of the worker context that the build target will use
	// to see if a custom worker is provided in a context
	ContextName string
	// BaseImageRef is the distro's worker base image reference (the image the
	// worker target resolves via the llb.Image path). It is used by the
	// source-policy variant of the cross-platform test to build a marker image
	// from the real base and to rewrite the base image to that marker store.
	BaseImageRef   string
	TestRepoConfig func(keyPath, repoPath string) map[string]dalec.Source
	Platform       *ocispecs.Platform
	SysextWorker   func(sOpt dalec.SourceOpts, opts ...llb.ConstraintsOpt) llb.State
}

type targetConfig struct {
	// Key is the base name for the distribution target.
	Key string
	// Package is the target for creating a package.
	Package string
	// Container is the target for creating a container
	Container string
	// DepsOnly is the target for creating a deps-only container (no package built, only runtime deps installed).
	DepsOnly string
	// MinimalContainer is the target for creating a minimal container.
	MinimalContainer string
	// Worker is the target for creating the worker image.
	Worker string
	// Sysext is the target for creating a systemd system extension.
	Sysext string

	Subpackages *subpackageTestConfig

	// FormatDepEqual, when set, alters the provided dependency version to match
	// what is necessary for the target distro to set a dependency for an equals
	// operator.
	FormatDepEqual func(ver, rev string) string

	// Given a spec, list all files (including the full path) that are expected
	// to be sent to be signed.
	ListExpectedSignFiles func(*dalec.Spec, ocispecs.Platform) []string

	// PackageOverrides is useful for replacing packages used in tests (such as `golang`)
	// with alternative ones.
	PackageOverrides map[string]string
}

func (cfg *targetConfig) GetPackage(name string) string {
	updated, ok := cfg.PackageOverrides[name]
	if ok {
		return updated
	}
	return name
}

const noPackageAvailable = ""

type testLinuxConfig struct {
	Target     targetConfig
	LicenseDir string
	SystemdDir struct {
		Units   string
		Targets string
	}
	Libdir string
	// LibexecDir is the distro's %{_libexecdir}. dnf-based distros (and openSUSE
	// Tumbleweed) use the FHS 3.0 path /usr/libexec; openSUSE Leap / SLE 15 still
	// use /usr/lib. Defaults to /usr/libexec when empty.
	LibexecDir string
	Worker     workerConfig
	Release    OSRelease

	SupportsGomodVersionUpdate bool
	// SupportsGomodGodebug is set when the distro's golang package is Go 1.23
	// or newer, which is required for `go mod edit -godebug`.
	SupportsGomodGodebug bool
}

type OSRelease struct {
	ID        string
	VersionID string
}

func (cfg *testLinuxConfig) GetPackage(name string) string {
	return cfg.Target.GetPackage(name)
}

func testLinuxDistro(ctx context.Context, t *testing.T, testConfig testLinuxConfig) {
	t.Run("Fail when non-zero exit code during build", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)

		spec := dalec.Spec{
			Name:        "test-build-commands-fail",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Testing builds commands that fail cause the whole build to fail",
			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					{
						Command: "exit 42",
					},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
			sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(testConfig.Target.Package))
			sr.Evaluate = true
			_, err := gwc.Solve(ctx, sr)
			var xErr *moby_buildkit_v1_frontend.ExitError
			if !errors.As(err, &xErr) {
				t.Fatalf("expected exit error, got %T: %+v", errors.Unwrap(err), stack.Formatter(err))
			}
		})
	})

	t.Run("target-prebuilt-packages", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		testPrebuiltPackages(ctx, t, testConfig)
	})

	t.Run("source-output-builds", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		testSourceOutputBuilds(ctx, t, testConfig.Target)
	})

	t.Run("package_source_labels", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		spec := &dalec.Spec{
			Name: "test-package-source", Version: "1.12.0", Revision: "1", License: "Apache-2.0",
			Description: "Package-only outputs do not acquire container metadata",
			Sources: map[string]dalec.Source{
				"src": {Git: &dalec.SourceGit{URL: "https://github.com/coredns/coredns.git", Commit: "v1.12.0"}},
			},
		}
		testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
			sr := newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(testConfig.Target.Package))
			res := solveT(ctx, t, gwc, sr)
			data, ok := res.Metadata[exptypes.ExporterImageConfigKey]
			assert.Assert(t, ok, "missing package output config")
			var img dalec.DockerImageSpec
			assert.NilError(t, json.Unmarshal(data, &img))
			assert.Check(t, cmp.Len(img.Config.Labels, 0))
			sr.FrontendOpt[frontend.KeyImageSourceLabel] = "true"
			enabled := solveT(ctx, t, gwc, sr)
			var enabledImg dalec.DockerImageSpec
			assert.NilError(t, json.Unmarshal(enabled.Metadata[exptypes.ExporterImageConfigKey], &enabledImg))
			// BuildWithPlatform stamps each solve with its own creation time.
			img.Created, enabledImg.Created = nil, nil
			assert.DeepEqual(t, enabledImg, img)
		})
	})

	t.Run("source-output-applies-gomod-edits", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		testSourceOutputAppliesGomodEdits(ctx, t, testConfig.Target)
	})

	t.Run("source-rpm-target", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		testSourceRPMTarget(ctx, t, testConfig.Target)
	})

	t.Run("source-package-excludes-gomod-zip-cache", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		testSourcePackageExcludesGomodZipCache(ctx, t, testConfig.Target)
	})

	t.Run("patch-applies-to-gitattributes-binary-file", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		testPatchGitattributesBinaryFile(ctx, t, testConfig.Target)
	})

	t.Run("patches-from-same-source", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		testPatchesFromSameSource(ctx, t, testConfig.Target)
	})

	t.Run("test-dalec-empty-artifacts", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		testEmptyArtifacts(ctx, t, testConfig.Target)
	})

	t.Run("test-dalec-single-artifact", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		testArtifactsAtSpecLevel(ctx, t, testConfig.Target)
	})

	t.Run("test-dalec-multiple-artifacts", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		testTargetArtifactsTakePrecedence(ctx, t, testConfig.Target)
	})

	t.Run("build_steps", func(t *testing.T) {
		t.Parallel()

		t.Run("multiline_command_works_with_env_vars", func(t *testing.T) {
			t.Parallel()

			ctx := startTestSpan(baseCtx, t)

			spec := testLinuxSpec(t, dalec.Spec{
				Build: dalec.ArtifactBuild{
					Steps: []dalec.BuildStep{
						{
							// Test that a multiline command works with env vars
							Env: map[string]string{
								"FOO": "foo",
								"BAR": "bar",
							},
							Command: `
echo "${FOO}_0" > foo0.txt
echo "${FOO}_1" > foo1.txt
echo "$BAR" > bar.txt
`,
						},
					},
				},

				Artifacts: dalec.Artifacts{
					Binaries: map[string]dalec.ArtifactConfig{
						// These are files we created in the build step
						// They aren't really binaries but we want to test that they are created and have the right content
						"foo0.txt": {},
						"foo1.txt": {},
						"bar.txt":  {},
					},
				},

				Tests: []*dalec.TestSpec{
					{
						Name: "Check that multi-line command (from build step) with env vars propagates env vars to whole command",
						Files: map[string]dalec.FileCheckOutput{
							"/usr/bin/foo0.txt": {CheckOutput: dalec.CheckOutput{StartsWith: "foo_0\n"}},
							"/usr/bin/foo1.txt": {CheckOutput: dalec.CheckOutput{StartsWith: "foo_1\n"}},
							"/usr/bin/bar.txt":  {CheckOutput: dalec.CheckOutput{StartsWith: "bar\n"}},
						},
					},
				},
			})

			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				sr := newSolveRequest(
					withSpec(ctx, t, &spec),
					withBuildTarget(testConfig.Target.Package),
				)
				solveT(ctx, t, gwc, sr)
			})
		})
	})

	t.Run("sources", func(t *testing.T) {
		t.Parallel()

		t.Run("patches_are_applied_in_order", func(t *testing.T) {
			t.Parallel()

			ctx := startTestSpan(baseCtx, t)

			const src2Patch3File = "patch3"
			src2Patch3Content := []byte(`
diff --git a/file3 b/file3
new file mode 100700
index 0000000..5260cb1
--- /dev/null
+++ b/file3
@@ -0,0 +1,3 @@
+#!/usr/bin/env bash
+
+echo "Added another new file"
`)

			src2Patch4Content := []byte(`
diff --git a/file4 b/file4
new file mode 100700
index 0000000..5260cb1
--- /dev/null
+++ b/file4
@@ -0,0 +1,3 @@
+#!/usr/bin/env bash
+
+echo "Added yet another new file"
`)

			src2Patch5Content := []byte(`
diff --git a/file5 b/file5
new file mode 100700
index 0000000..5260cb1
--- /dev/null
+++ b/file5
@@ -0,0 +1,3 @@
+#!/usr/bin/env bash
+
+echo "Added yet again...another new file"
`)

			const src2Patch4File = "patches/patch4"
			const src2Patch5File = "patches/patch5"
			const patchContextName = "patch-context"

			opts := dalec.ProgressGroup("test-patch-sources")

			patchContext := llb.Scratch().
				File(llb.Mkfile(src2Patch3File, 0o600, src2Patch3Content), opts).
				File(llb.Mkdir("patches", 0o755), opts).
				File(llb.Mkfile(src2Patch4File, 0o600, src2Patch4Content), opts).
				File(llb.Mkfile(src2Patch5File, 0o600, src2Patch5Content), opts)

			spec := testLinuxSpec(t, dalec.Spec{
				Sources: map[string]dalec.Source{
					"src2": {
						Inline: &dalec.SourceInline{
							Dir: &dalec.SourceInlineDir{
								Files: map[string]*dalec.SourceInlineFile{
									"file1": {Contents: "file1 contents\n"},
								},
							},
						},
					},
					"src2-patch1": {
						Inline: &dalec.SourceInline{
							File: &dalec.SourceInlineFile{
								Contents: `
diff --git a/file1 b/file1
index 84d55c5..22b9b11 100644
--- a/file1
+++ b/file1
@@ -1 +1 @@
-file1 contents
+file1 contents patched
`,
							},
						},
					},
					"src2-patch2": {
						Inline: &dalec.SourceInline{
							Dir: &dalec.SourceInlineDir{
								Files: map[string]*dalec.SourceInlineFile{
									"the-patch": {
										Contents: `
diff --git a/file2 b/file2
new file mode 100700
index 0000000..5260cb1
--- /dev/null
+++ b/file2
@@ -0,0 +1,3 @@
+#!/usr/bin/env bash
+
+echo "Added a new file"
`,
									},
								},
							},
						},
					},
					"src2-patch3": {
						Context: &dalec.SourceContext{
							Name: patchContextName,
						},
					},
					"src2-patch4": {
						Context: &dalec.SourceContext{
							Name: patchContextName,
						},
						Includes: []string{src2Patch4File},
					},
					"src2-patch5": {
						Context: &dalec.SourceContext{
							Name: patchContextName,
						},
						Path: src2Patch5File,
					},
				},
				Patches: map[string][]dalec.PatchSpec{
					"src2": {
						{Source: "src2-patch1"},
						{Source: "src2-patch2", Path: "the-patch"},
						{Source: "src2-patch3", Path: src2Patch3File},
						{Source: "src2-patch4", Path: src2Patch4File},
						{Source: "src2-patch5", Path: filepath.Base(src2Patch5File)},
					},
				},

				Build: dalec.ArtifactBuild{
					Steps: []dalec.BuildStep{
						{
							// file added by patch
							Command: "ls -lh ./src2/file2",
						},
						{
							// file added by patch
							Command: "test -f ./src2/file2",
						},
						{
							// file added by patch
							Command: "test -x ./src2/file2",
						},
						{
							Command: "grep 'Added a new file' ./src2/file2",
						},
						{
							// file added by patch
							Command: "test -f ./src2/file3",
						},
						{
							// file added by patch
							Command: "test -x ./src2/file3",
						},
						{
							Command: "grep 'Added another new file' ./src2/file3",
						},
					},
				},

				Image: &dalec.ImageConfig{
					Post: &dalec.PostInstall{
						Symlinks: map[string]dalec.SymlinkTarget{
							"/usr/bin/src2": {
								Paths: []string{"/non/existing/dir/src2"},
								Group: "coffee",
							},
						},
					},
				},

				Artifacts: dalec.Artifacts{
					Binaries: map[string]dalec.ArtifactConfig{
						"src2/file2": {},
					},
					Links: []dalec.ArtifactSymlinkConfig{
						{
							Source: "/usr/bin/src2/file2",
							Dest:   "/bin/owned-link2",
							User:   "need",
						},
					},
					Users: []dalec.AddUserConfig{
						{
							Name: "need",
						},
					},
					Groups: []dalec.AddGroupConfig{
						{
							Name: "coffee",
						},
					},
				},

				Tests: []*dalec.TestSpec{
					{
						Name: "Check that the binary artifacts execute and provide the expected output",
						Steps: []dalec.TestStep{
							{
								Command: "/usr/bin/file2",
								Stdout:  dalec.CheckOutput{Equals: "Added a new file\n"},
								Stderr:  dalec.CheckOutput{Empty: true},
							},
						},
					},
					{
						Name: "Post-install symlinks should be created and have correct ownership",
						Steps: []dalec.TestStep{
							{Command: "/bin/bash -exc 'test -L /non/existing/dir/src2'"},
							{Command: "/bin/bash -exc 'test \"$(readlink /non/existing/dir/src2)\" = \"/usr/bin/src2\"'"},
							{Command: "/bin/bash -exc 'NEED_UID=0; COFFEE_GID=$(getent group coffee | cut -d: -f3); LINK_OWNER=$(stat -c \"%u:%g\" /non/existing/dir/src2); [ \"$LINK_OWNER\" = \"$NEED_UID:$COFFEE_GID\" ]'"},
						},
					},
					{
						Name: "Artifact symlinks should have correct ownership",
						Steps: []dalec.TestStep{
							{Command: "/bin/bash -exc 'test -L /bin/owned-link2'"},
							{Command: "/bin/bash -exc 'test \"$(readlink /bin/owned-link2)\" = \"/usr/bin/src2/file2\"'"},
							{Command: "/bin/bash -exc 'NEED_UID=$(getent passwd need | cut -d: -f3); COFFEE_GID=0; LINK_OWNER=$(stat -c \"%u:%g\" /bin/owned-link2); [ \"$LINK_OWNER\" = \"$NEED_UID:$COFFEE_GID\" ]'"},
						},
					},
				},
			})

			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				sr := newSolveRequest(
					withSpec(ctx, t, &spec),
					withBuildTarget(testConfig.Target.Package),
					withBuildContext(ctx, t, patchContextName, patchContext),
				)
				sr.Evaluate = true

				solveT(ctx, t, gwc, sr)
			})
		})

		t.Run("are_available_in_build_steps", func(t *testing.T) {
			t.Parallel()

			ctx := startTestSpan(baseCtx, t)

			spec := testLinuxSpec(t, dalec.Spec{
				Sources: map[string]dalec.Source{
					"src1": {
						Inline: &dalec.SourceInline{
							File: &dalec.SourceInlineFile{
								Contents:    "#!/usr/bin/env bash\necho hello world",
								Permissions: 0o700,
							},
						},
					},
				},
				Build: dalec.ArtifactBuild{
					Steps: []dalec.BuildStep{
						// These are "build" steps where we aren't really building things just verifying
						// that sources are in the right place and have the right permissions and content
						{
							// file added by patch
							Command: "test -f ./src1",
						},
						{
							Command: "test -x ./src1",
						},
						{
							Command: "test ! -d ./src1",
						},
						{
							Command: "./src1 | grep 'hello world'",
						},
					},
				},
			})

			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				sr := newSolveRequest(
					withSpec(ctx, t, &spec),
					withBuildTarget(testConfig.Target.Package),
				)
				solveT(ctx, t, gwc, sr)
			})
		})
	})

	t.Run("artifacts", func(t *testing.T) {
		t.Parallel()

		ctx := startTestSpan(baseCtx, t)

		spec := testLinuxSpec(t, dalec.Spec{
			Sources: map[string]dalec.Source{
				"src1": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents:    "#!/usr/bin/env bash\necho hello world",
							Permissions: 0o700,
						},
					},
				},
			},
			Artifacts: dalec.Artifacts{
				Binaries: map[string]dalec.ArtifactConfig{
					"src1": {},
				},
				Links: []dalec.ArtifactSymlinkConfig{
					{
						Source: "/usr/bin/src1",
						Dest:   "/bin/owned-link3",
						Group:  "coffee",
					},
					{
						Source: "/usr/bin/src1",
						Dest:   "/bin/owned-link4",
						User:   "nobody",
					},
				},
				Users: []dalec.AddUserConfig{
					{
						Name: "need",
					},
				},
				Groups: []dalec.AddGroupConfig{
					{
						Name: "coffee",
					},
				},
			},
			Tests: []*dalec.TestSpec{
				{
					Name: "Check that the binary artifacts execute and provide the expected output",
					Steps: []dalec.TestStep{
						{
							Command: "/usr/bin/src1",
							Stdout:  dalec.CheckOutput{Equals: "hello world\n"},
							Stderr:  dalec.CheckOutput{Empty: true},
						},
					},
				},
				{
					Name: "Artifact symlinks should have correct ownership",
					Steps: []dalec.TestStep{
						{Command: "/bin/bash -exc 'test -L /bin/owned-link3'"},
						{Command: "/bin/bash -exc 'test \"$(readlink /bin/owned-link3)\" = \"/usr/bin/src1\"'"},
						{Command: "/bin/bash -exc 'NEED_UID=0; COFFEE_GID=$(getent group coffee | cut -d: -f3); LINK_OWNER=$(stat -c \"%u:%g\" /bin/owned-link3); [ \"$LINK_OWNER\" = \"$NEED_UID:$COFFEE_GID\" ]'"},
						{Command: "/bin/bash -exc 'test -L /bin/owned-link4'"},
						{Command: "/bin/bash -exc 'test \"$(readlink /bin/owned-link4)\" = \"/usr/bin/src1\"'"},
						{Command: "/bin/bash -exc 'NEED_UID=$(getent passwd nobody | cut -d: -f3); LINK_OWNER=$(stat -c \"%u:%g\" /bin/owned-link4); [ \"$LINK_OWNER\" = \"$NEED_UID:0\" ]'"},
					},
				},
			},
		})

		testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
			sr := newSolveRequest(
				withSpec(ctx, t, &spec),
				withBuildTarget(testConfig.Target.Package),
			)
			solveT(ctx, t, gwc, sr)
		})
	})

	t.Run("tests", func(t *testing.T) {
		t.Parallel()

		t.Run("have_access_to_source_mounts", func(t *testing.T) {
			t.Parallel()
			ctx := startTestSpan(baseCtx, t)

			spec := testLinuxSpec(t, dalec.Spec{
				Tests: []*dalec.TestSpec{
					{
						Name: "Verify source mounts work",
						Mounts: []dalec.SourceMount{
							{
								Dest: "/foo",
								Spec: dalec.Source{
									Inline: &dalec.SourceInline{
										File: &dalec.SourceInlineFile{
											Contents: "hello world",
										},
									},
								},
							},
							{
								Dest: "/nested/foo",
								Spec: dalec.Source{
									Inline: &dalec.SourceInline{
										File: &dalec.SourceInlineFile{
											Contents: "hello world nested",
										},
									},
								},
							},
							{
								Dest: "/dir",
								Spec: dalec.Source{
									Inline: &dalec.SourceInline{
										Dir: &dalec.SourceInlineDir{
											Files: map[string]*dalec.SourceInlineFile{
												"foo": {Contents: "hello from dir"},
											},
										},
									},
								},
							},
							{
								Dest: "/nested/dir",
								Spec: dalec.Source{
									Inline: &dalec.SourceInline{
										Dir: &dalec.SourceInlineDir{
											Files: map[string]*dalec.SourceInlineFile{
												"foo": {Contents: "hello from nested dir"},
											},
										},
									},
								},
							},
						},
						Steps: []dalec.TestStep{
							{
								Command: "/bin/sh -c 'cat /foo'",
								Stdout:  dalec.CheckOutput{Equals: "hello world"},
								Stderr:  dalec.CheckOutput{Empty: true},
							},
							{
								Command: "/bin/sh -c 'cat /nested/foo'",
								Stdout:  dalec.CheckOutput{Equals: "hello world nested"},
								Stderr:  dalec.CheckOutput{Empty: true},
							},
							{
								Command: "/bin/sh -c 'cat /dir/foo'",
								Stdout:  dalec.CheckOutput{Equals: "hello from dir"},
								Stderr:  dalec.CheckOutput{Empty: true},
							},
							{
								Command: "/bin/sh -c 'cat /nested/dir/foo'",
								Stdout:  dalec.CheckOutput{Equals: "hello from nested dir"},
								Stderr:  dalec.CheckOutput{Empty: true},
							},
						},
					},
				},
			})

			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				sr := newSolveRequest(
					withSpec(ctx, t, &spec),
					withBuildTarget(testConfig.Target.Package),
				)
				solveT(ctx, t, gwc, sr)
			})
		})

		t.Run("step_env_vars_are_passed_to_the_command", func(t *testing.T) {
			t.Parallel()
			ctx := startTestSpan(baseCtx, t)

			spec := testLinuxSpec(t, dalec.Spec{
				Tests: []*dalec.TestSpec{
					{
						Name: "Verify step env vars are passed to the command",
						Steps: []dalec.TestStep{
							{
								Command: `/bin/sh -c 'echo -n "${EMPTY-empty}_${FOO-foo}_${UNDEFINED-undefined}"'`,
								Env: map[string]string{
									"FOO":   "bar",
									"EMPTY": "",
								},
								Stdout: dalec.CheckOutput{Equals: "_bar_undefined"},
							},
						},
					},
				},
			})

			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				sr := newSolveRequest(
					withSpec(ctx, t, &spec),
					withBuildTarget(testConfig.Target.Package),
				)
				solveT(ctx, t, gwc, sr)
			})
		})
	})

	t.Run("depsonly", func(t *testing.T) {
		if testConfig.Target.DepsOnly == "" {
			t.Skip("depsonly target not defined")
		}

		t.Parallel()
		ctx := startTestSpan(ctx, t)
		testDepsOnly(ctx, t, testConfig)
	})

	t.Run("container", func(t *testing.T) {
		t.Parallel()

		testContainerTarget(ctx, t, testConfig, testConfig.Target.Container)

		t.Run("allows_upgrades", func(t *testing.T) {
			t.Parallel()

			ctx := startTestSpan(baseCtx, t)

			spec := testLinuxSpec(t, dalec.Spec{
				Build: dalec.ArtifactBuild{
					Steps: []dalec.BuildStep{
						{
							Command: `
# This is not a debian build, skip this.
[ ! -d debian ] && exit 0;

# Inject a custom postinst script to inspect the install environment
[ -f debian/postinst ] || (echo '#!/bin/sh' > debian/postinst; echo 'set -e' >> debian/postinst)
[ -x debian/postinst ] || chmod +x debian/postinst
cat >> debian/postinst << 'EOF'
if [ "${DALEC_UPGRADE}" != "true" ]; then echo "Expected DALEC_UPGRADE to be \"true\", got \"${DALEC_UPGRADE}\""; exit 1; fi
EOF
	`,
						},
					},
				},
			})

			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				sr := newSolveRequest(
					withSpec(ctx, t, &spec),
					withBuildTarget(testConfig.Target.Container),
				)

				solveT(ctx, t, gwc, sr)
			})
		})
	})

	t.Run("minimal_container", func(t *testing.T) {
		skip.If(t, testConfig.Target.MinimalContainer == "", "skipping test as it is not supported for this config")
		t.Parallel()

		if strings.HasSuffix(testConfig.Target.Package, "/rpm") {
			testRPMMinimalContainer(ctx, t, testConfig)
			return
		}

		testContainerTarget(ctx, t, testConfig, testConfig.Target.MinimalContainer)

		t.Run("cleanup", func(t *testing.T) {
			t.Parallel()
			target := testConfig.Target.MinimalContainer

			testLinuxSpec := func(t *testing.T, spec dalec.Spec) dalec.Spec {
				spec = testLinuxSpec(t, spec)
				spec.Dependencies.Runtime = map[string]dalec.PackageConstraints{}

				return spec
			}

			t.Run("removes_package_manager_binaries_when_unused", func(t *testing.T) {
				t.Parallel()
				ctx := startTestSpan(ctx, t)

				spec := testLinuxSpec(t, dalec.Spec{})

				testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
					sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target))
					res := solveT(ctx, t, gwc, sr)
					ref, err := res.SingleRef()
					assert.NilError(t, err)

					for _, bin := range []string{"/usr/bin/apt", "/usr/bin/apt-get", "/usr/bin/apt-cache", "/usr/bin/dpkg", "/usr/bin/tar"} {
						_, err = ref.StatFile(ctx, gwclient.StatRequest{Path: bin})
						assert.ErrorContains(t, err, "no such file", "expected %q to be removed", bin)
					}
				})
			})

			t.Run("removes_orphan_directories", func(t *testing.T) {
				t.Parallel()
				ctx := startTestSpan(ctx, t)

				spec := testLinuxSpec(t, dalec.Spec{})

				testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
					sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target))
					res := solveT(ctx, t, gwc, sr)
					ref, err := res.SingleRef()
					assert.NilError(t, err)

					// All directories that the cleanup script removes.
					for _, dir := range []string{
						"/etc/apt",
						"/etc/systemd",
						"/usr/lib/apt",
						"/usr/share/bash-completion",
						"/usr/share/bug",
						"/usr/share/debconf",
						"/usr/share/lintian",
						"/usr/share/locale",
						"/var/cache/apt",
						"/var/cache/debconf",
						"/var/lib/apt",
						"/var/lib/pam",
						"/var/lib/systemd",
					} {
						_, err = ref.StatFile(ctx, gwclient.StatRequest{Path: dir})
						assert.ErrorContains(t, err, "no such file", "expected %s to be removed", dir)
					}
				})
			})

			t.Run("empties_var_log_but_keeps_directory", func(t *testing.T) {
				// /var/log itself must remain as a directory: packages
				// and runtime processes (logrotate, journald, syslog,
				// libc's openlog(), various applications) assume it
				// exists and may fail or crash if it doesn't. Cleanup
				// should empty its contents but never remove the
				// directory entry.
				t.Parallel()
				ctx := startTestSpan(ctx, t)

				spec := testLinuxSpec(t, dalec.Spec{})

				testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
					sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target))
					res := solveT(ctx, t, gwc, sr)
					ref, err := res.SingleRef()
					assert.NilError(t, err)

					stat, err := ref.StatFile(ctx, gwclient.StatRequest{Path: "/var/log"})
					assert.NilError(t, err, "/var/log directory must be preserved")
					assert.Assert(t, stat.IsDir(), "/var/log must remain a directory, got mode %o", stat.Mode)

					entries, err := ref.ReadDir(ctx, gwclient.ReadDirRequest{Path: "/var/log"})
					assert.NilError(t, err)
					assert.Equal(t, len(entries), 0, "/var/log should be empty after cleanup, got %d entries", len(entries))
				})
			})

			t.Run("preserves_dpkg_status", func(t *testing.T) {
				t.Parallel()
				ctx := startTestSpan(ctx, t)

				spec := testLinuxSpec(t, dalec.Spec{})

				testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
					sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target))
					res := solveT(ctx, t, gwc, sr)
					ref, err := res.SingleRef()
					assert.NilError(t, err)

					_, err = ref.StatFile(ctx, gwclient.StatRequest{Path: "/var/lib/dpkg/status"})
					assert.NilError(t, err, "/var/lib/dpkg/status should be preserved for security scanners")
				})
			})

			t.Run("preserves_systemd_dirs_when_systemd_is_installed", func(t *testing.T) {
				// When the final image actually has the systemd package
				// installed (whether requested directly or pulled in
				// transitively), the cleanup script must not prune
				// /etc/systemd or /var/lib/systemd — those directories
				// hold unit files and runtime state required for
				// systemd to function.
				t.Parallel()
				ctx := startTestSpan(ctx, t)

				spec := testLinuxSpec(t, dalec.Spec{})
				spec.Dependencies = &dalec.PackageDependencies{
					Runtime: map[string]dalec.PackageConstraints{
						"systemd": {},
					},
				}

				testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
					sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target))
					res := solveT(ctx, t, gwc, sr)
					ref, err := res.SingleRef()
					assert.NilError(t, err)

					for _, dir := range []string{"/etc/systemd", "/var/lib/systemd"} {
						_, err = ref.StatFile(ctx, gwclient.StatRequest{Path: dir})
						assert.NilError(t, err, "%s must be preserved when systemd is installed", dir)
					}
				})
			})

			t.Run("removes_docs_without_doc_artifacts", func(t *testing.T) {
				t.Parallel()
				ctx := startTestSpan(ctx, t)

				// No doc artifacts → docs should be cleaned up.
				spec := testLinuxSpec(t, dalec.Spec{})

				testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
					sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target))
					res := solveT(ctx, t, gwc, sr)
					ref, err := res.SingleRef()
					assert.NilError(t, err)

					for _, dir := range []string{"/usr/share/doc", "/usr/share/man", "/usr/share/info"} {
						_, err = ref.StatFile(ctx, gwclient.StatRequest{Path: dir})
						assert.ErrorContains(t, err, "no such file", "expected %s to be removed when no doc artifacts", dir)
					}
				})
			})

			t.Run("preserves_docs_with_doc_artifacts", func(t *testing.T) {
				t.Parallel()
				ctx := startTestSpan(ctx, t)

				const readmeContents = "hello docs"
				spec := testLinuxSpec(t, dalec.Spec{
					Sources: map[string]dalec.Source{
						"README": {
							Inline: &dalec.SourceInline{
								File: &dalec.SourceInlineFile{
									Contents: readmeContents,
								},
							},
						},
					},
					Artifacts: dalec.Artifacts{
						Docs: map[string]dalec.ArtifactConfig{
							"README": {},
						},
					},
				})

				testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
					sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target))
					res := solveT(ctx, t, gwc, sr)
					ref, err := res.SingleRef()
					assert.NilError(t, err)

					// Verify the spec-declared doc artifact survives cleanup
					// in its expected on-disk location with intact contents.
					// A bare StatFile on /usr/share/doc would pass even if
					// cleanup accidentally emptied the directory but left
					// the mountpoint behind.
					docPath := "/usr/share/doc/" + spec.Name + "/README"
					got, err := ref.ReadFile(ctx, gwclient.ReadRequest{Filename: docPath})
					assert.NilError(t, err, "spec doc artifact must be present at %s after cleanup", docPath)
					assert.Equal(t, string(got), readmeContents, "spec doc artifact contents must be intact at %s", docPath)
				})
			})

			t.Run("preserves_usr_share_doc_with_only_license_artifacts", func(t *testing.T) {
				// On deb targets, dalec installs license artifacts under
				// /usr/share/doc/<pkg>/. A spec that declares licenses
				// but no docs or manpages must still keep /usr/share/doc
				// — otherwise the license files get swept away by the
				// cleanup pass and the resulting image ships without
				// the legally required attribution.
				t.Parallel()
				ctx := startTestSpan(ctx, t)

				const licenseContents = "MIT-licensed\n"
				spec := testLinuxSpec(t, dalec.Spec{
					Sources: map[string]dalec.Source{
						"LICENSE": {
							Inline: &dalec.SourceInline{
								File: &dalec.SourceInlineFile{
									Contents: licenseContents,
								},
							},
						},
					},
					Artifacts: dalec.Artifacts{
						Licenses: map[string]dalec.ArtifactConfig{
							"LICENSE": {},
						},
					},
				})

				testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
					sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target))
					res := solveT(ctx, t, gwc, sr)
					ref, err := res.SingleRef()
					assert.NilError(t, err)

					// Verify the actual license artifact survives cleanup
					// with intact contents. Checking only that
					// /usr/share/doc exists would pass even if cleanup
					// emptied the directory but kept the mountpoint.
					licensePath := "/usr/share/doc/" + spec.Name + "/LICENSE"
					got, err := ref.ReadFile(ctx, gwclient.ReadRequest{Filename: licensePath})
					assert.NilError(t, err, "license artifact must survive cleanup at %s", licensePath)
					assert.Equal(t, string(got), licenseContents, "license artifact contents must be intact at %s", licensePath)
				})
			})

			t.Run("keeps_runtime_dependencies_functional", func(t *testing.T) {
				t.Parallel()
				ctx := startTestSpan(ctx, t)

				// Asserts that spec-declared runtime deps survive the
				// cleanup pass both as files on disk AND as executable
				// binaries. Executing them (rather than only stat-ing)
				// catches missing dynamic linkers, broken shared library
				// closures, and merged-usr symlink damage (e.g. a purged
				// base-files removing /lib64 -> usr/lib64, which makes
				// every dynamically linked binary fail to exec) that a
				// bare StatFile check would silently miss.
				spec := testLinuxSpec(t, dalec.Spec{
					Tests: []*dalec.TestSpec{
						{
							Name: "runtime dep binaries are present after cleanup",
							Files: map[string]dalec.FileCheckOutput{
								"/usr/bin/curl": {},
								"/usr/bin/dpkg": {},
							},
						},
						{
							Name: "runtime dep binaries execute after cleanup",
							Steps: []dalec.TestStep{
								{
									Command: "/usr/bin/curl --version",
									Stdout:  dalec.CheckOutput{Contains: []string{"curl"}},
								},
								{
									Command: "/usr/bin/dpkg --version",
									Stdout:  dalec.CheckOutput{Contains: []string{"Debian"}},
								},
							},
						},
					},
				})

				spec.Dependencies = &dalec.PackageDependencies{
					Runtime: map[string]dalec.PackageConstraints{
						"curl": {},
						"dpkg": {},
					},
				}

				testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
					sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target))
					solveT(ctx, t, gwc, sr)
				})
			})

			t.Run("keeps_runtime_dep_whose_name_is_a_prefix_of_the_package_name", func(t *testing.T) {
				// Regression test for the cleanup script's unsafe
				// `grep -qw` package-name matching in resolve_deps. The
				// `-w` flag treats '-' as a word boundary, so a shorter
				// package name spuriously matches as a sub-token of a
				// longer name already in the resolved set.
				//
				// We force the collision deterministically by naming the
				// spec package a dash-superstring of its runtime dep:
				// the package "curl-prefix-collision" runtime-depends on
				// "curl". resolve_deps seeds with the spec package first,
				// so " curl-prefix-collision" is in the resolved set when
				// the bare "curl" dependency is dequeued; the check
				// `echo "${resolved}" | grep -qw curl` then matches the
				// "curl" sub-token inside "curl-prefix-collision" and
				// wrongly concludes curl is already resolved.
				//
				// curl itself survives on disk (the identical bug in the
				// purge loops also skips it), but because resolve_deps
				// never walks curl's own dependencies, libcurl4t64 —
				// reachable only through curl — never enters the keep set
				// and IS purged (its name collides with nothing). curl is
				// then present but unable to exec for want of its shared
				// library. A space-delimited exact match keeps curl and
				// its dependency closure intact.
				t.Parallel()
				ctx := startTestSpan(ctx, t)

				spec := testLinuxSpec(t, dalec.Spec{
					Tests: []*dalec.TestSpec{
						{
							Name: "curl and its shared libraries survive the name-prefix collision",
							Files: map[string]dalec.FileCheckOutput{
								"/usr/bin/curl": {},
							},
							Steps: []dalec.TestStep{
								{
									Command: "/usr/bin/curl --version",
									Stdout:  dalec.CheckOutput{Contains: []string{"curl"}},
								},
							},
						},
					},
				})
				// Make the package name a dash-superstring of "curl" so
				// the `grep -qw curl` check matches the package name.
				spec.Name = "curl-prefix-collision"
				spec.Dependencies = &dalec.PackageDependencies{
					Runtime: map[string]dalec.PackageConstraints{
						"curl": {},
					},
				}

				testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
					sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target))
					solveT(ctx, t, gwc, sr)
				})
			})
		})

		t.Run("squash_produces_single_layer", func(t *testing.T) {
			t.Parallel()
			ctx := startTestSpan(ctx, t)

			spec := testLinuxSpec(t, dalec.Spec{})

			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(testConfig.Target.MinimalContainer))
				res := solveT(ctx, t, gwc, sr)

				dt, ok := res.Metadata[exptypes.ExporterImageConfigKey]
				assert.Assert(t, ok, "missing image config in result metadata")

				var img dalec.DockerImageSpec
				assert.NilError(t, json.Unmarshal(dt, &img))

				assert.Check(t, len(img.RootFS.DiffIDs) <= 1,
					"expected squashed image to have at most 1 layer, got %d", len(img.RootFS.DiffIDs))
			})
		})

		// These tests exercise the bootstrap install script's lossy
		// extraction of the spec-built .deb's `Depends:` field. The
		// extraction pipeline strips version constraints, picks only the
		// first option of any `pkg-a | pkg-b` alternative, does not parse
		// arch restrictions, and never reads `Pre-Depends:`. The cases
		// below pin down whether each of those simplifications actually
		// causes user-visible failures end-to-end.
		t.Run("bootstrap_dependency_extraction", func(t *testing.T) {
			t.Parallel()
			target := testConfig.Target.MinimalContainer

			t.Run("loose_version_constraint_resolves", func(t *testing.T) {
				// The spec's Depends becomes `curl (>= 0.0.1)`. The
				// bootstrap strips it to `curl` before invoking apt.
				// apt installs the latest curl, which trivially satisfies
				// the original constraint, so the end-to-end result is
				// correct — the lossy extraction is benign here.
				t.Parallel()
				ctx := startTestSpan(ctx, t)

				spec := testLinuxSpec(t, dalec.Spec{
					Tests: []*dalec.TestSpec{
						{
							Name: "curl is installed and runnable",
							Files: map[string]dalec.FileCheckOutput{
								"/usr/bin/curl": {},
							},
						},
					},
				})
				spec.Dependencies = &dalec.PackageDependencies{
					Runtime: map[string]dalec.PackageConstraints{
						"curl": {Version: []string{">= 0.0.1"}},
					},
				}

				testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
					sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target))
					solveT(ctx, t, gwc, sr)
				})
			})

			t.Run("multiple_version_constraints_dedupe", func(t *testing.T) {
				// `Runtime: curl: { version: [">= 7", "<< 99"] }` makes
				// dalec emit two comma-separated entries in Depends:
				// `curl (>= 7), curl (<< 99)`. The bootstrap pipeline
				// must dedupe both back to a single `curl` so the apt
				// invocation does not repeat the name.
				t.Parallel()
				ctx := startTestSpan(ctx, t)

				spec := testLinuxSpec(t, dalec.Spec{
					Tests: []*dalec.TestSpec{
						{
							Name: "curl is installed exactly once",
							Files: map[string]dalec.FileCheckOutput{
								"/usr/bin/curl": {},
							},
						},
					},
				})
				spec.Dependencies = &dalec.PackageDependencies{
					Runtime: map[string]dalec.PackageConstraints{
						"curl": {Version: []string{">= 7", "<< 99"}},
					},
				}

				testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
					sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target))
					solveT(ctx, t, gwc, sr)
				})
			})

			t.Run("unsatisfiable_version_constraint_fails_build", func(t *testing.T) {
				// `curl (>= 99.0.0)` is impossible to satisfy from any
				// real Debian/Ubuntu archive. The bootstrap passes the
				// spec .deb path directly to apt-get install, which
				// reads the constraint from the .deb's control file and
				// refuses to find an installation plan — failing the
				// build at the bootstrap step.
				t.Parallel()
				ctx := startTestSpan(ctx, t)

				spec := testLinuxSpec(t, dalec.Spec{})
				spec.Dependencies = &dalec.PackageDependencies{
					Runtime: map[string]dalec.PackageConstraints{
						"curl": {Version: []string{">= 99.0.0"}},
					},
				}

				testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
					sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target))
					sr.Evaluate = true
					_, err := gwc.Solve(ctx, sr)
					assert.Assert(t, err != nil, "expected the bootstrap to fail because curl >= 99.0.0 is unsatisfiable")
				})
			})

			t.Run("runtime_dep_with_pre_depends_resolves_transitively", func(t *testing.T) {
				// `apt` itself declares Pre-Depends on a handful of libs
				// (libgcc-s1, libstdc++6 etc.). dalec never writes a
				// Pre-Depends field into its own .deb — only Depends —
				// so the bootstrap script never sees Pre-Depends in the
				// spec package. The reviewer asked whether this is a
				// real-world problem.
				//
				// In practice it is not, because the bootstrap hands the
				// extracted package names to `apt-get install`, and apt
				// is the one that recursively resolves Pre-Depends of
				// any package it pulls in. This test verifies that path:
				// a spec runtime-depending on `apt` builds cleanly and
				// the resulting container has apt installed (which means
				// its Pre-Depends were resolved correctly).
				t.Parallel()
				ctx := startTestSpan(ctx, t)

				spec := testLinuxSpec(t, dalec.Spec{
					Tests: []*dalec.TestSpec{
						{
							Name: "apt is installed (pre-depends resolved)",
							Files: map[string]dalec.FileCheckOutput{
								"/usr/bin/apt":     {},
								"/usr/bin/apt-get": {},
							},
						},
					},
				})
				spec.Dependencies = &dalec.PackageDependencies{
					Runtime: map[string]dalec.PackageConstraints{
						"apt": {},
					},
				}

				testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
					sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target))
					solveT(ctx, t, gwc, sr)
				})
			})

			t.Run("virtual_package_runtime_dep_resolves", func(t *testing.T) {
				// `awk` is a virtual package on Debian/Ubuntu, provided
				// by `mawk`, `gawk`, and `original-awk`. apt resolves
				// it via Provides when the bootstrap hands it the spec
				// .deb path (rather than the bare extracted name), and
				// the cleanup pass must keep the chosen provider
				// (`mawk`) installed.
				//
				// We exercise the provider binary (`/usr/bin/mawk`)
				// directly rather than `/usr/bin/awk`. The latter is an
				// update-alternatives symlink owned by no package and
				// created only by mawk's postinst; its presence depends
				// on update-alternatives machinery that behaves
				// inconsistently in the bootstrap-from-scratch flow
				// across distros, which is orthogonal to what this test
				// validates: that the virtual dep's provider survives
				// cleanup and is executable end-to-end.
				t.Parallel()
				ctx := startTestSpan(ctx, t)

				spec := testLinuxSpec(t, dalec.Spec{
					Tests: []*dalec.TestSpec{
						{
							Name: "awk provider is installed and executable",
							Steps: []dalec.TestStep{
								{
									Command: "/usr/bin/mawk 'BEGIN{print \"ok\"}'",
									Stdout:  dalec.CheckOutput{Contains: []string{"ok"}},
								},
							},
						},
					},
				})
				spec.Dependencies = &dalec.PackageDependencies{
					Runtime: map[string]dalec.PackageConstraints{
						"awk": {},
					},
				}

				testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
					sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target))
					solveT(ctx, t, gwc, sr)
				})
			})
		})
	})

	t.Run("sysext", func(t *testing.T) {
		skip.If(t, testConfig.Target.Sysext == "", "skipping test as it is not supported for this config")

		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		const src2Patch3File = "patch3"
		src2Patch3Content := []byte(`
diff --git a/file3 b/file3
new file mode 100700
index 0000000..5260cb1
--- /dev/null
+++ b/file3
@@ -0,0 +1,3 @@
+#!/usr/bin/env bash
+
+echo "Added another new file"
`)

		src2Patch4Content := []byte(`
diff --git a/file4 b/file4
new file mode 100700
index 0000000..5260cb1
--- /dev/null
+++ b/file4
@@ -0,0 +1,3 @@
+#!/usr/bin/env bash
+
+echo "Added yet another new file"
`)

		src2Patch5Content := []byte(`
diff --git a/file5 b/file5
new file mode 100700
index 0000000..5260cb1
--- /dev/null
+++ b/file5
@@ -0,0 +1,3 @@
+#!/usr/bin/env bash
+
+echo "Added yet again...another new file"
`)

		const src2Patch4File = "patches/patch4"
		const src2Patch5File = "patches/patch5"
		const patchContextName = "patch-context"

		opts := dalec.ProgressGroup("test-patch-sources")

		patchContext := llb.Scratch().
			File(llb.Mkfile(src2Patch3File, 0o600, src2Patch3Content), opts).
			File(llb.Mkdir("patches", 0o755), opts).
			File(llb.Mkfile(src2Patch4File, 0o600, src2Patch4Content), opts).
			File(llb.Mkfile(src2Patch5File, 0o600, src2Patch5Content), opts)

		spec := dalec.Spec{
			Name:        "test-sysext-build",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Testing sysext target",
			Sources: map[string]dalec.Source{
				"src1": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents:    "#!/usr/bin/env bash\necho hello world",
							Permissions: 0o700,
						},
					},
				},
				"src2": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"file1": {Contents: "file1 contents\n"},
							},
						},
					},
				},
				"src2-patch1": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents: `
diff --git a/file1 b/file1
index 84d55c5..22b9b11 100644
--- a/file1
+++ b/file1
@@ -1 +1 @@
-file1 contents
+file1 contents patched
`,
						},
					},
				},
				"src2-patch2": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"the-patch": {
									Contents: `
diff --git a/file2 b/file2
new file mode 100700
index 0000000..5260cb1
--- /dev/null
+++ b/file2
@@ -0,0 +1,3 @@
+#!/usr/bin/env bash
+
+echo "Added a new file"
`,
								},
							},
						},
					},
				},
				"src2-patch3": {
					Context: &dalec.SourceContext{
						Name: patchContextName,
					},
				},
				"src2-patch4": {
					Context: &dalec.SourceContext{
						Name: patchContextName,
					},
					Includes: []string{src2Patch4File},
				},
				"src2-patch5": {
					Context: &dalec.SourceContext{
						Name: patchContextName,
					},
					Path: src2Patch5File,
				},
				"src3": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents:    "#!/usr/bin/env bash\necho goodbye",
							Permissions: 0o700,
						},
					},
				},
			},
			Patches: map[string][]dalec.PatchSpec{
				"src2": {
					{Source: "src2-patch1"},
					{Source: "src2-patch2", Path: "the-patch"},
					{Source: "src2-patch3", Path: src2Patch3File},
					{Source: "src2-patch4", Path: src2Patch4File},
					{Source: "src2-patch5", Path: filepath.Base(src2Patch5File)},
				},
			},

			Dependencies: &dalec.PackageDependencies{
				Runtime: map[string]dalec.PackageConstraints{
					"bash":      {},
					"coreutils": {},
				},
				Sysext: map[string]dalec.PackageConstraints{
					"zsh":  {Version: []string{">= 3", "< 99"}},
					"zstd": {Version: []string{">= 1.5.0"}},
				},
				Test: map[string]dalec.PackageConstraints{
					"bash": {},
					"grep": {},
				},
			},

			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					// These are "build" steps where we aren't really building things just verifying
					// that sources are in the right place and have the right permissions and content
					{
						// file added by patch
						Command: "test -f ./src1",
					},
					{
						Command: "test -x ./src1",
					},
					{
						Command: "test ! -d ./src1",
					},
					{
						Command: "./src1 | grep 'hello world'",
					},
					{
						// file added by patch
						Command: "ls -lh ./src2/file2",
					},
					{
						// file added by patch
						Command: "test -f ./src2/file2",
					},
					{
						// file added by patch
						Command: "test -x ./src2/file2",
					},
					{
						Command: "grep 'Added a new file' ./src2/file2",
					},
					{
						// file added by patch
						Command: "test -f ./src2/file3",
					},
					{
						// file added by patch
						Command: "test -x ./src2/file3",
					},
					{
						Command: "grep 'Added another new file' ./src2/file3",
					},
					{
						// Test that a multiline command works with env vars
						Env: map[string]string{
							"FOO": "foo",
							"BAR": "bar",
						},
						Command: `
echo "${FOO}_0" > foo0.txt
echo "${FOO}_1" > foo1.txt
echo "$BAR" > bar.txt
`,
					},
				},
			},

			Artifacts: dalec.Artifacts{
				Binaries: map[string]dalec.ArtifactConfig{
					"src1":       {},
					"src2/file2": {},
					"src3":       {},
					// These are files we created in the build step
					// They aren't really binaries but we want to test that they are created and have the right content
					"foo0.txt": {},
					"foo1.txt": {},
					"bar.txt":  {},
				},
				Links: []dalec.ArtifactSymlinkConfig{
					{
						Source: "/usr/bin/src3",
						Dest:   "/bin/owned-link",
						User:   "need",
						Group:  "coffee",
					},
					{
						Source: "/usr/bin/src2/file2",
						Dest:   "/bin/owned-link2",
						User:   "need",
					},
					{
						Source: "/usr/bin/src1",
						Dest:   "/bin/owned-link3",
						Group:  "coffee",
					},
					{
						Source: "/usr/bin/src1",
						Dest:   "/bin/owned-link4",
						User:   "nobody",
					},
				},
				Users: []dalec.AddUserConfig{
					{
						Name: "need",
					},
				},
				Groups: []dalec.AddGroupConfig{
					{
						Name: "coffee",
					},
				},
			},

			Tests: []*dalec.TestSpec{
				{
					Name: "Verify source mounts work",
					Mounts: []dalec.SourceMount{
						{
							Dest: "/foo",
							Spec: dalec.Source{
								Inline: &dalec.SourceInline{
									File: &dalec.SourceInlineFile{
										Contents: "hello world",
									},
								},
							},
						},
						{
							Dest: "/nested/foo",
							Spec: dalec.Source{
								Inline: &dalec.SourceInline{
									File: &dalec.SourceInlineFile{
										Contents: "hello world nested",
									},
								},
							},
						},
						{
							Dest: "/dir",
							Spec: dalec.Source{
								Inline: &dalec.SourceInline{
									Dir: &dalec.SourceInlineDir{
										Files: map[string]*dalec.SourceInlineFile{
											"foo": {Contents: "hello from dir"},
										},
									},
								},
							},
						},
						{
							Dest: "/nested/dir",
							Spec: dalec.Source{
								Inline: &dalec.SourceInline{
									Dir: &dalec.SourceInlineDir{
										Files: map[string]*dalec.SourceInlineFile{
											"foo": {Contents: "hello from nested dir"},
										},
									},
								},
							},
						},
					},
					Steps: []dalec.TestStep{
						{
							Command: "/usr/bin/env bash -c 'cat /foo'",
							Stdout:  dalec.CheckOutput{Equals: "hello world"},
							Stderr:  dalec.CheckOutput{Empty: true},
						},
						{
							Command: "/usr/bin/env bash -c 'cat /nested/foo'",
							Stdout:  dalec.CheckOutput{Equals: "hello world nested"},
							Stderr:  dalec.CheckOutput{Empty: true},
						},
						{
							Command: "/usr/bin/env bash -c 'cat /dir/foo'",
							Stdout:  dalec.CheckOutput{Equals: "hello from dir"},
							Stderr:  dalec.CheckOutput{Empty: true},
						},
						{
							Command: "/usr/bin/env bash -c 'cat /nested/dir/foo'",
							Stdout:  dalec.CheckOutput{Equals: "hello from nested dir"},
							Stderr:  dalec.CheckOutput{Empty: true},
						},
					},
				},
				{
					Name: "Check that the binary artifacts execute and provide the expected output",
					Steps: []dalec.TestStep{
						{
							Command: "/usr/bin/src1",
							Stdout:  dalec.CheckOutput{Equals: "hello world\n"},
							Stderr:  dalec.CheckOutput{Empty: true},
						},
						{
							Command: "/usr/bin/file2",
							Stdout:  dalec.CheckOutput{Equals: "Added a new file\n"},
							Stderr:  dalec.CheckOutput{Empty: true},
						},
					},
				},
				{
					Name: "Check that multi-line command (from build step) with env vars propagates env vars to whole command",
					Files: map[string]dalec.FileCheckOutput{
						"/usr/bin/foo0.txt": {CheckOutput: dalec.CheckOutput{StartsWith: "foo_0\n"}},
						"/usr/bin/foo1.txt": {CheckOutput: dalec.CheckOutput{StartsWith: "foo_1\n"}},
						"/usr/bin/bar.txt":  {CheckOutput: dalec.CheckOutput{StartsWith: "bar\n"}},
					},
				},
				{
					Name: "Check /etc/os-release",
					Files: map[string]dalec.FileCheckOutput{
						"/etc/os-release": {
							CheckOutput: dalec.CheckOutput{
								Matches: []string{
									// Some distros have quotes around the values
									// Regex is to match the values with or without quotes
									// "(?m)" enables multi-line mode so that ^ and $ match the start and end of lines rather than the full document.
									//
									// Due to these values getting processed for build args, quotes are stripped unless they are escaped.
									`(?m)^ID=(\")?` + testConfig.Release.ID + `(\")?`,
									`(?m)^VERSION_ID=(\")?` + testConfig.Release.VersionID + `(\")?`,
								},
							},
						},
					},
				},
				{
					Name: "Artifact symlinks should have correct ownership",
					Steps: []dalec.TestStep{
						{Command: "/usr/bin/env bash -exc 'test -L /bin/owned-link'"},
						{Command: "/usr/bin/env bash -exc 'test \"$(readlink /bin/owned-link)\" = \"/usr/bin/src3\"'"},
						{Command: "/usr/bin/env bash -exc 'NEED_UID=$(grep ^need /etc/passwd | cut -d: -f3); COFFEE_GID=$(grep ^coffee /etc/group | cut -d: -f3); LINK_OWNER=$(stat -c \"%u:%g\" /bin/owned-link); [ \"$LINK_OWNER\" = \"$NEED_UID:$COFFEE_GID\" ]'"},
						{Command: "/usr/bin/env bash -exc 'test -L /bin/owned-link2'"},
						{Command: "/usr/bin/env bash -exc 'test \"$(readlink /bin/owned-link2)\" = \"/usr/bin/src2/file2\"'"},
						{Command: "/usr/bin/env bash -exc 'NEED_UID=$(grep ^need /etc/passwd | cut -d: -f3); COFFEE_GID=0; LINK_OWNER=$(stat -c \"%u:%g\" /bin/owned-link2); [ \"$LINK_OWNER\" = \"$NEED_UID:$COFFEE_GID\" ]'"},
						{Command: "/usr/bin/env bash -exc 'test -L /bin/owned-link3'"},
						{Command: "/usr/bin/env bash -exc 'test \"$(readlink /bin/owned-link3)\" = \"/usr/bin/src1\"'"},
						{Command: "/usr/bin/env bash -exc 'NEED_UID=0; COFFEE_GID=$(grep ^coffee /etc/group | cut -d: -f3); LINK_OWNER=$(stat -c \"%u:%g\" /bin/owned-link3); [ \"$LINK_OWNER\" = \"$NEED_UID:$COFFEE_GID\" ]'"},
						{Command: "/usr/bin/env bash -exc 'test -L /bin/owned-link4'"},
						{Command: "/usr/bin/env bash -exc 'test \"$(readlink /bin/owned-link4)\" = \"/usr/bin/src1\"'"},
						{Command: "/usr/bin/env bash -exc 'NEED_UID=$(grep ^nobody /etc/passwd | cut -d: -f3); LINK_OWNER=$(stat -c \"%u:%g\" /bin/owned-link4); [ \"$LINK_OWNER\" = \"$NEED_UID:0\" ]'"},
					},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
			sr := newSolveRequest(
				withSpec(ctx, t, &spec),
				withBuildTarget(testConfig.Target.Sysext),
				withBuildContext(ctx, t, patchContextName, patchContext),
			)
			sr.Evaluate = true

			beforeBuild := time.Now()
			res := solveT(ctx, t, gwc, sr)

			dt, ok := res.Metadata[exptypes.ExporterImageConfigKey]
			assert.Assert(t, ok, "result metadata should contain an image config: available metadata: %s", strings.Join(maps.Keys(res.Metadata), ", "))

			var cfg dalec.DockerImageSpec
			assert.Assert(t, json.Unmarshal(dt, &cfg))
			assert.Check(t, cfg.Created.After(beforeBuild))
			assert.Check(t, cfg.Created.Before(time.Now()))

			// Make sure the test framework was actually executed by the build target.
			// This appends a test case so that is expected to fail and as such cause the build to fail.
			spec.Tests = append(spec.Tests, &dalec.TestSpec{
				Name: "Test framework should be executed",
				Steps: []dalec.TestStep{
					{Command: "/usr/bin/env bash -c 'echo this command should fail; exit 42'"},
				},
			})

			// update the spec in the solve request
			withSpec(ctx, t, &spec)(&newSolveRequestConfig{req: &sr})

			_, solveErr := gwc.Solve(ctx, sr)
			if solveErr == nil {
				t.Fatal("expected test spec to run with error but got none")
			}

			// Map Docker to systemd architecture. Some (e.g. arm64) are the
			// same and are covered by the default case.
			var systemdArch string
			switch cfg.Platform.Architecture {
			case "amd64":
				systemdArch = "x86-64"
			default:
				systemdArch = cfg.Platform.Architecture
			}

			ref, refErr := res.SingleRef()
			if refErr != nil {
				t.Fatal(refErr)
			}

			expectedPath := fmt.Sprintf("/test-sysext-build-v0.0.1-1-%s-%s.raw", testConfig.Target.Key, systemdArch)
			_, statErr := ref.StatFile(ctx, gwclient.StatRequest{Path: expectedPath})
			if statErr != nil {
				t.Fatalf("expected sysext image not found: %v", statErr)
			}

			sr = newSolveRequest(withBuildTarget(testConfig.Target.Worker), withSpec(ctx, t, nil))

			sOpt, err := frontend.SourceOptFromClient(ctx, gwc, &cfg.Platform)
			assert.NilError(t, err)
			worker := testConfig.Worker.SysextWorker(sOpt)

			pc := dalec.Platform(&cfg.Platform)
			var opts []llb.ConstraintsOpt
			opts = append(opts, pc)

			state, stateErr := ref.ToState()
			if stateErr != nil {
				t.Fatal(stateErr)
			}

			output := worker.Run(
				llb.Args([]string{"fsck.erofs", "--extract=/output", "/input" + expectedPath}),
				llb.AddMount("/input", state, llb.Readonly),
				dalec.WithConstraints(opts...),
			).AddMount("/output", llb.Scratch())

			def, defErr := output.Marshal(ctx, pc)
			if defErr != nil {
				t.Fatalf("error marshalling llb: %v", defErr)
			}

			sr = gwclient.SolveRequest{
				Definition: def.ToPB(),
			}

			res = solveT(ctx, t, gwc, sr)

			ref, refErr = res.SingleRef()
			if refErr != nil {
				t.Fatal(refErr)
			}
			if evalErr := ref.Evaluate(ctx); evalErr != nil {
				t.Fatalf("error extracting sysext: %+v", stack.Formatter(evalErr))
			}

			for _, file := range []string{"/usr/bin/zsh", "/usr/bin/zstd"} {
				_, statErr = ref.StatFile(ctx, gwclient.StatRequest{Path: file})
				if statErr != nil {
					t.Fatalf("expected file in sysext not found: %v", statErr)
				}
			}

			// zlib is required by zstd, but it shouldn't be pulled into the
			// sysext. Its installed location varies by distro.
			for _, file := range []string{"/usr/bin/bash", "/usr/bin/ls", "/usr/lib/libz.so.1", "/usr/lib/x86_64-linux-gnu/libz.so.1"} {
				_, statErr = ref.StatFile(ctx, gwclient.StatRequest{Path: file})
				if statErr == nil {
					t.Fatalf("unexpected file in sysext found: %s", file)
				}
			}
		})
	})

	t.Run("signing", linuxSigningTests(ctx, testConfig))

	t.Run("test systemd unit single", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		spec := &dalec.Spec{
			Name:        "test-systemd-unit",
			Description: "Test systemd unit",
			Website:     "https://www.github.com/project-dalec/dalec",
			Version:     "0.0.1",
			Revision:    "1",
			Vendor:      "Microsoft",
			License:     "Apache 2.0",
			Packager:    "Microsoft <support@microsoft.com>",
			Sources: map[string]dalec.Source{
				"src": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"simple.service": {
									Contents: `
[Unit]
Description=Phony Service
After=network.target

[Service]
Type=simple
ExecStart=/usr/bin/service
Restart=always

[Install]
WantedBy=multi-user.target
`,
								},
							},
						},
					},
				},
			},
			Artifacts: dalec.Artifacts{
				Systemd: &dalec.SystemdConfiguration{
					Units: map[string]dalec.SystemdUnitConfig{
						"src/simple.service": {
							Enable: true,
						},
					},
				},
			},
			Tests: []*dalec.TestSpec{
				{
					Name: "Check service files",
					Files: map[string]dalec.FileCheckOutput{
						filepath.Join(testConfig.SystemdDir.Units, "system/simple.service"): {
							CheckOutput: dalec.CheckOutput{Contains: []string{"ExecStart=/usr/bin/service"}},
							Permissions: 0o644,
						},
						// symlinked file in multi-user.target.wants should point to simple.service.
						filepath.Join(testConfig.SystemdDir.Targets, "multi-user.target.wants/simple.service"): {
							CheckOutput: dalec.CheckOutput{Contains: []string{"ExecStart=/usr/bin/service"}},
						},
					},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec))
			solveT(ctx, t, client, req)
		})

		// Test to ensure disabling works by default
		spec.Artifacts.Systemd = &dalec.SystemdConfiguration{
			Units: map[string]dalec.SystemdUnitConfig{
				"src/simple.service": {},
			},
		}
		spec.Tests = []*dalec.TestSpec{
			{
				Name: "Check service files",
				Files: map[string]dalec.FileCheckOutput{
					filepath.Join(testConfig.SystemdDir.Units, "system/simple.service"): {
						CheckOutput: dalec.CheckOutput{Contains: []string{"ExecStart=/usr/bin/service"}},
						Permissions: 0o644,
					},
					filepath.Join(testConfig.SystemdDir.Targets, "multi-user.target.wants/simple.service"): {
						NotExist: true,
					},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec))
			solveT(ctx, t, client, req)
		})

		// Test to ensure unit can be installed under a different name
		spec.Artifacts.Systemd = &dalec.SystemdConfiguration{
			Units: map[string]dalec.SystemdUnitConfig{
				"src/simple.service": {
					Name: "phony.service",
				},
			},
		}

		spec.Tests = []*dalec.TestSpec{
			{
				Name: "Check service files",
				Files: map[string]dalec.FileCheckOutput{
					filepath.Join(testConfig.SystemdDir.Units, "system/phony.service"): {
						CheckOutput: dalec.CheckOutput{Contains: []string{"ExecStart=/usr/bin/service"}},
						Permissions: 0o644,
					},
					filepath.Join(testConfig.SystemdDir.Targets, "multi-user.target.wants/phony.service"): {
						NotExist: true,
					},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec))
			solveT(ctx, t, client, req)
		})
	})

	t.Run("test systemd unit multiple components", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		spec := &dalec.Spec{
			Name:        "test-systemd-unit",
			Description: "Test systemd unit",
			Website:     "https://www.github.com/project-dalec/dalec",
			Version:     "0.0.1",
			Revision:    "1",
			Vendor:      "Microsoft",
			License:     "Apache 2.0",
			Packager:    "Microsoft <support@microsoft.com>",
			Sources: map[string]dalec.Source{
				"src": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"foo.service": {
									Contents: `
[Unit]
Description=Foo Service
After=network.target foo.socket
Requires=foo.socket

[Service]
Type=simple
ExecStart=/usr/bin/foo
Restart=always

[Install]
WantedBy=multi-user.target
`,
								},

								"foo.socket": {
									Contents: `
[Unit]
Description=foo socket
PartOf=foo.service

[Socket]
ListenStream=127.0.0.1:8080

[Install]
WantedBy=sockets.target
									`,
								},
								"foo.conf": {
									Contents: `
[Service]
Environment="FOO_ARGS=--some-foo-arg"
									`,
								},
								"env.conf": {
									Contents: `
[Service]
Environment="FOO_ARGS=--some-foo-args"
									`,
								},
							},
						},
					},
				},
			},
			Artifacts: dalec.Artifacts{
				Systemd: &dalec.SystemdConfiguration{
					Units: map[string]dalec.SystemdUnitConfig{
						"src/foo.service": {},
						"src/foo.socket": {
							Enable: true,
						},
					},
					Dropins: map[string]dalec.SystemdDropinConfig{
						"src/foo.conf": {
							Unit: "foo.service",
						},
						"src/env.conf": {
							Unit: "foo.socket",
						},
					},
				},
			},
			Tests: []*dalec.TestSpec{
				{
					Name: "Check service files",
					Files: map[string]dalec.FileCheckOutput{
						filepath.Join(testConfig.SystemdDir.Units, "system/foo.service"): {
							CheckOutput: dalec.CheckOutput{Contains: []string{"ExecStart=/usr/bin/foo"}},
							Permissions: 0o644,
						},
						filepath.Join(testConfig.SystemdDir.Targets, "multi-user.target.wants/foo.service"): {
							NotExist: true,
						},
						filepath.Join(testConfig.SystemdDir.Targets, "sockets.target.wants/foo.socket"): {
							CheckOutput: dalec.CheckOutput{Contains: []string{"Description=foo socket"}},
						},
						filepath.Join(testConfig.SystemdDir.Units, "system/foo.service.d/foo.conf"): {
							CheckOutput: dalec.CheckOutput{Contains: []string{"Environment"}},
							Permissions: 0o644,
						},
						filepath.Join(testConfig.SystemdDir.Units, "system/foo.socket.d/env.conf"): {
							CheckOutput: dalec.CheckOutput{Contains: []string{"Environment"}},
							Permissions: 0o644,
						},
					},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec))
			solveT(ctx, t, client, req)
		})
	})

	t.Run("test systemd with only config dropin", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		spec := &dalec.Spec{
			Name:        "test-systemd-unit",
			Description: "Test systemd unit",
			Website:     "https://www.github.com/project-dalec/dalec",
			Version:     "0.0.1",
			Revision:    "1",
			Vendor:      "Microsoft",
			License:     "Apache 2.0",
			Packager:    "Microsoft <support@microsoft.com>",
			Sources: map[string]dalec.Source{
				"src": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"foo.conf": {
									Contents: `
[Service]
Environment="KUBELET_KUBECONFIG_ARGS=--bootstrap-kubeconfig=/etc/kubernetes/bootstrap-kubelet.conf --kubeconfig=/etc/kubernetes/kubelet.conf"
								`,
								},
							},
						},
					},
				},
			},
			Artifacts: dalec.Artifacts{
				Systemd: &dalec.SystemdConfiguration{
					Dropins: map[string]dalec.SystemdDropinConfig{
						"src/foo.conf": {
							Unit: "foo.service",
						},
					},
				},
			},
			Tests: []*dalec.TestSpec{
				{
					Name: "Check service files",
					Files: map[string]dalec.FileCheckOutput{
						filepath.Join(testConfig.SystemdDir.Units, "system/foo.service.d/foo.conf"): {
							CheckOutput: dalec.CheckOutput{Contains: []string{"Environment"}},
							Permissions: 0o644,
						},
					},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec))
			solveT(ctx, t, client, req)
		})
	})

	t.Run("go module", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		spec := &dalec.Spec{
			Name:        "test-build-with-gomod",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Testing container target",
			Sources: map[string]dalec.Source{
				"src": {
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
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					testConfig.GetPackage("golang"): {},
				},
			},
			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					{Command: "[ -d \"${GOMODCACHE}/github.com/cpuguy83/tar2go@v0.3.1\" ]"},
					{Command: "[ -d ./src ]"},
					{Command: "[ -f ./src/main.go ]"},
					{Command: "[ -f ./src/go.mod ]"},
					{Command: "[ -f ./src/go.sum ]"},
					{Command: "cd ./src && go build"},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec))
			solveT(ctx, t, client, req)
		})
	})

	t.Run("gomod replace directive", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		spec := &dalec.Spec{
			Name:        "test-gomod-replace",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Testing gomod replace directive",
			Sources: map[string]dalec.Source{
				"src": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"go.mod": {Contents: "module example.com/test\n\ngo 1.18\n\nrequire github.com/stretchr/testify v1.9.0\n"},
								"main.go": {Contents: `package main
import (
	"fmt"
	"github.com/stretchr/testify/assert"
)
func main() {
	fmt.Println("hello")
	assert.True(nil, true)
}
`},
							},
						},
					},
					Generate: []*dalec.SourceGenerator{
						{
							Gomod: &dalec.GeneratorGomod{
								Edits: &dalec.GomodEdits{
									Replace: []dalec.GomodReplace{
										{Original: "github.com/stretchr/testify", Update: "github.com/stretchr/testify@v1.8.0"},
									},
								},
							},
						},
					},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					testConfig.GetPackage("golang"): {},
				},
			},
			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					// Verify go.mod was patched with replace directive and correct version
					{Command: "grep -F 'replace github.com/stretchr/testify' ./src/go.mod"},
					{Command: "grep -F 'github.com/stretchr/testify v1.8.0' ./src/go.mod"},
					// Build the code - will fail if replace didn't work
					{Command: "cd ./src && go build"},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec))
			solveT(ctx, t, client, req)
		})
	})

	t.Run("gomod godebug directive", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		skip.If(t, !testConfig.SupportsGomodGodebug,
			"Test requires Go 1.23+ for 'go mod edit -godebug' support")

		spec := &dalec.Spec{
			Name:        "test-gomod-godebug",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Testing gomod godebug directive",
			Sources: map[string]dalec.Source{
				"src": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"go.mod":  {Contents: "module example.com/test\n\ngo 1.23\n"},
								"main.go": {Contents: "package main\n\nfunc main() {}\n"},
							},
						},
					},
					Generate: []*dalec.SourceGenerator{
						{
							Gomod: &dalec.GeneratorGomod{
								Edits: &dalec.GomodEdits{
									// Neither setting is part of the default GODEBUG
									// for a go 1.23 module, so both only show up in
									// the binary if the godebug block was applied.
									Godebug: []string{"panicnil=1", "httpmuxgo121=1"},
								},
							},
						},
					},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					testConfig.GetPackage("golang"): {},
				},
			},
			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					// Verify go.mod was patched with the godebug directives
					{Command: "grep -E '^godebug' ./src/go.mod"},
					{Command: "grep -E '^[[:space:]]+panicnil=1$' ./src/go.mod"},
					{Command: "grep -E '^[[:space:]]+httpmuxgo121=1$' ./src/go.mod"},
					// Verify the settings end up in the binary's default GODEBUG
					{Command: "cd ./src && go build -o test-gomod-godebug ."},
					{Command: "go version -m ./src/test-gomod-godebug | grep -E 'DefaultGODEBUG=(.*,)?panicnil=1(,|$)'"},
					{Command: "go version -m ./src/test-gomod-godebug | grep -E 'DefaultGODEBUG=(.*,)?httpmuxgo121=1(,|$)'"},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec))
			solveT(ctx, t, client, req)
		})
	})

	t.Run("gomod replace directive incompatible version", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		spec := &dalec.Spec{
			Name:        "test-gomod-replace-incompatible",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Testing gomod replace directive with in-compatible version",
			Sources: map[string]dalec.Source{
				"src": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"go.mod": {Contents: "module example.com/test\n\ngo 1.18\n\nrequire github.com/docker/cli v29.2.1+incompatible\n"},
								"main.go": {Contents: `package main

import _ "github.com/docker/cli/pkg/kvfile"

func main() {}
`},
							},
						},
					},
					Generate: []*dalec.SourceGenerator{
						{
							Gomod: &dalec.GeneratorGomod{
								Edits: &dalec.GomodEdits{
									Replace: []dalec.GomodReplace{
										{Original: "github.com/docker/cli", Update: "github.com/docker/cli@v29.2.1"},
									},
								},
							},
						},
					},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					testConfig.GetPackage("golang"): {},
				},
			},
			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					{Command: "grep -F 'replace github.com/docker/cli => github.com/docker/cli v29.2.1+incompatible' ./src/go.mod"},
					{Command: "[ -d \"${GOMODCACHE}/github.com/docker/cli@v29.2.1+incompatible\" ]"},
					{Command: "cd ./src && go build"},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec))
			solveT(ctx, t, client, req)
		})
	})

	t.Run("gomod multi-module with paths", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		opts := dalec.ProgressGroup("gomod-multi-module")

		// Create a multi-module repo with two modules
		contextSt := llb.Scratch().
			File(llb.Mkdir("/module1", 0755), opts).
			File(llb.Mkfile("/module1/go.mod", 0644, []byte("module example.com/module1\n\ngo 1.18\n")), opts).
			File(llb.Mkfile("/module1/main.go", 0644, []byte(`package main
import (
	"fmt"
	"github.com/stretchr/testify/assert"
)
func main() {
	fmt.Println("module1")
	assert.True(nil, true)
}
`)), opts).
			File(llb.Mkdir("/module2", 0755), opts).
			File(llb.Mkfile("/module2/go.mod", 0644, []byte("module example.com/module2\n\ngo 1.18\n")), opts).
			File(llb.Mkfile("/module2/main.go", 0644, []byte(`package main
import (
	"fmt"
	"github.com/stretchr/testify/assert"
)
func main() {
	fmt.Println("module2")
	assert.True(nil, true)
}
`)), opts)

		const contextName = "multi-module-edits"
		spec := &dalec.Spec{
			Name:        "test-gomod-multi-module",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Testing gomod multi-module with paths",
			Sources: map[string]dalec.Source{
				"src": {
					Context: &dalec.SourceContext{Name: contextName},
					Generate: []*dalec.SourceGenerator{
						{
							Gomod: &dalec.GeneratorGomod{
								Paths: []string{"module1", "module2"},
								Edits: &dalec.GomodEdits{
									Replace: []dalec.GomodReplace{
										{Original: "github.com/stretchr/testify@v1.7.0", Update: "github.com/stretchr/testify@v1.8.0"},
									},
								},
							},
						},
					},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					testConfig.GetPackage("golang"): {},
				},
			},
			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					// Verify both modules were patched with replace directive
					{Command: "grep -F 'replace github.com/stretchr/testify' ./src/module1/go.mod"},
					{Command: "grep -F 'replace github.com/stretchr/testify' ./src/module2/go.mod"},
					{Command: "cd ./src/module1 && go build"},
					{Command: "cd ./src/module2 && go build"},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec), withBuildContext(ctx, t, contextName, contextSt))
			solveT(ctx, t, client, req)
		})
	})

	t.Run("gomod with subpath", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		opts := dalec.ProgressGroup("gomod-subpath")

		// Create a context with a subdirectory structure
		contextSt := llb.Scratch().
			File(llb.Mkdir("/subdir", 0755), opts).
			File(llb.Mkfile("/subdir/go.mod", 0644, []byte("module example.com/test\n\ngo 1.18\n")), opts).
			File(llb.Mkfile("/subdir/main.go", 0644, []byte(`package main
import (
	"fmt"
	"github.com/stretchr/testify/assert"
)
func main() {
	fmt.Println("hello")
	assert.True(nil, true)
}
`)), opts)

		const contextName = "subpath-test"
		spec := &dalec.Spec{
			Name:        "test-gomod-subpath",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Testing gomod with subpath",
			Sources: map[string]dalec.Source{
				"src": {
					Context: &dalec.SourceContext{Name: contextName},
					Generate: []*dalec.SourceGenerator{
						{
							Subpath: "subdir",
							Gomod: &dalec.GeneratorGomod{
								Edits: &dalec.GomodEdits{
									Replace: []dalec.GomodReplace{
										{Original: "github.com/stretchr/testify@v1.7.0", Update: "github.com/stretchr/testify@v1.8.0"},
									},
								},
							},
						},
					},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					testConfig.GetPackage("golang"): {},
				},
			},
			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					// Verify the go.mod in subdir was patched with replace directive
					{Command: "grep -F 'replace github.com/stretchr/testify' ./src/subdir/go.mod"},
					{Command: "cd ./src/subdir && go build"},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec), withBuildContext(ctx, t, contextName, contextSt))
			solveT(ctx, t, client, req)
		})
	})

	t.Run("gomod replace with vendor directory", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		pg := dalec.ProgressGroup("Setup test context")
		contextSt := llb.Scratch().
			File(llb.Mkfile("/go.mod", 0644, []byte("module example.com/test\n\ngo 1.18\n\nrequire github.com/stretchr/testify v1.9.0\n")), pg).
			File(llb.Mkfile("/main.go", 0644, []byte(`package main
import (
	"fmt"
	"github.com/stretchr/testify/assert"
)
func main() {
	fmt.Println("hello")
	assert.True(nil, true)
}
`)), pg).
			File(llb.Mkdir("/vendor/github.com/stretchr/testify/assert", 0755, llb.WithParents(true)), pg).
			File(llb.Mkfile("/vendor/modules.txt", 0644, []byte(`# github.com/stretchr/testify v1.9.0
## explicit; go 1.17
github.com/stretchr/testify/assert
`)), pg).
			File(llb.Mkfile("/vendor/github.com/stretchr/testify/VERSION", 0644, []byte("v1.9.0\n")), pg).
			File(llb.Mkfile("/vendor/github.com/stretchr/testify/assert/assertions.go", 0644, []byte(`// Package assert - stub for v1.9.0
package assert

// True stub
func True(t interface{}, value bool, msgAndArgs ...interface{}) bool {
	return value
}
`)), pg)

		const contextName = "vendor-test"
		spec := &dalec.Spec{
			Name:        "test-gomod-vendor",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Testing gomod replace with vendor directory",
			Sources: map[string]dalec.Source{
				"src": {
					Context: &dalec.SourceContext{Name: contextName},
					Generate: []*dalec.SourceGenerator{
						{
							Gomod: &dalec.GeneratorGomod{
								Edits: &dalec.GomodEdits{
									Replace: []dalec.GomodReplace{
										{Original: "github.com/stretchr/testify", Update: "github.com/stretchr/testify@v1.8.0"},
									},
								},
							},
						},
					},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					testConfig.GetPackage("golang"): {},
				},
			},
			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					{Command: "grep -F 'replace github.com/stretchr/testify' ./src/go.mod"},
					{Command: "grep -F 'github.com/stretchr/testify v1.8.0' ./src/go.mod"},
					{Command: "grep -F 'v1.8.0' ./src/vendor/modules.txt"},
					{Command: "cd ./src && go build -mod=vendor"},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec), withBuildContext(ctx, t, contextName, contextSt))
			solveT(ctx, t, client, req)
		})
	})

	t.Run("gomod replace with go work only", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		pg := dalec.ProgressGroup("Setup test context")
		contextSt := llb.Scratch().
			File(llb.Mkfile("/go.mod", 0644, []byte("module example.com/test\n\ngo 1.18\n\nrequire github.com/stretchr/testify v1.9.0\n")), pg).
			File(llb.Mkfile("/go.work", 0644, []byte("go 1.18\n\nuse .\n")), pg).
			File(llb.Mkfile("/main.go", 0644, []byte(`package main
import (
	"fmt"
	"github.com/stretchr/testify/assert"
)
func main() {
	fmt.Println("hello")
	assert.True(nil, true)
}
`)), pg)

		const contextName = "gowork-test"
		spec := &dalec.Spec{
			Name:        "test-gomod-gowork",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Testing gomod with go.work",
			Sources: map[string]dalec.Source{
				"src": {
					Context: &dalec.SourceContext{Name: contextName},
					Generate: []*dalec.SourceGenerator{
						{
							Gomod: &dalec.GeneratorGomod{
								Edits: &dalec.GomodEdits{
									Replace: []dalec.GomodReplace{
										{Original: "github.com/stretchr/testify", Update: "github.com/stretchr/testify@v1.8.0"},
									},
								},
							},
						},
					},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					testConfig.GetPackage("golang"): {},
				},
			},
			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					{Command: "grep -F 'replace github.com/stretchr/testify' ./src/go.mod"},
					{Command: "grep -F 'github.com/stretchr/testify v1.8.0' ./src/go.mod"},
					// Verify go.work was updated to match go.mod version if it was bumped
					{Command: "cd ./src && go build"},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec), withBuildContext(ctx, t, contextName, contextSt))
			solveT(ctx, t, client, req)
		})
	})

	t.Run("gomod replace with go work and vendor", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		pg := dalec.ProgressGroup("Setup test context")
		contextSt := llb.Scratch().
			File(llb.Mkfile("/go.mod", 0644, []byte("module example.com/test\n\ngo 1.18\n\nrequire github.com/stretchr/testify v1.9.0\n")), pg).
			File(llb.Mkfile("/go.work", 0644, []byte("go 1.18\n\nuse .\n")), pg).
			File(llb.Mkfile("/main.go", 0644, []byte(`package main
import (
	"fmt"
	"github.com/stretchr/testify/assert"
)
func main() {
	fmt.Println("hello")
	assert.True(nil, true)
}
`)), pg).
			File(llb.Mkdir("/vendor/github.com/stretchr/testify/assert", 0755, llb.WithParents(true)), pg).
			File(llb.Mkfile("/vendor/modules.txt", 0644, []byte(`## workspace
# github.com/stretchr/testify v1.9.0
## explicit; go 1.17
github.com/stretchr/testify/assert
`)), pg).
			File(llb.Mkfile("/vendor/github.com/stretchr/testify/assert/assertions.go", 0644, []byte(`// Package assert - stub for v1.9.0
package assert

// True stub
func True(t interface{}, value bool, msgAndArgs ...interface{}) bool {
	return value
}
`)), pg)

		const contextName = "gowork-vendor-test"
		spec := &dalec.Spec{
			Name:        "test-gomod-gowork-vendor",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Testing gomod with go.work and vendor",
			Sources: map[string]dalec.Source{
				"src": {
					Context: &dalec.SourceContext{Name: contextName},
					Generate: []*dalec.SourceGenerator{
						{
							Gomod: &dalec.GeneratorGomod{
								Edits: &dalec.GomodEdits{
									Replace: []dalec.GomodReplace{
										{Original: "github.com/stretchr/testify", Update: "github.com/stretchr/testify@v1.8.0"},
									},
								},
							},
						},
					},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					testConfig.GetPackage("golang"): {},
				},
			},
			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					{Command: "grep -F 'replace github.com/stretchr/testify' ./src/go.mod"},
					{Command: "grep -F 'github.com/stretchr/testify v1.8.0' ./src/go.mod"},
					// Verify go.work was patched
					{Command: "test -f ./src/go.work"},
					// Verify it builds (vendor may or may not be complete depending on Go version)
					// Go 1.22+ will have full vendor via 'go work vendor'
					// Go < 1.22 will have partial vendor via 'GOWORK=off go mod vendor'
					{Command: "cd ./src && go build"},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec), withBuildContext(ctx, t, contextName, contextSt))
			solveT(ctx, t, client, req)
		})
	})

	t.Run("gomod replace with go work and vendor syncs workspace transitive deps", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		// 'go work vendor' requires Go 1.22+. On older distros the script falls back
		// to 'GOWORK=off go mod vendor', which does not walk workspace sub-modules.
		// Skip rather than fail on those targets.
		skip.If(t, !testConfig.SupportsGomodVersionUpdate,
			"Test requires Go 1.22+ for 'go work vendor' support")

		// This test specifically covers the case where a replace directive introduces
		// a transitive dependency that is only reachable through a workspace sub-module,
		// not the root module. With the correct 'go work vendor' behaviour, the dep
		// must appear in vendor/. With the broken 'GOWORK=off go mod vendor' fallback
		// it will be missing, causing a GOPROXY=off build failure.
		pg := dalec.ProgressGroup("Setup test context")
		contextSt := llb.Scratch().
			// Root module — no dependencies at all. This is critical: with GOWORK=off
			// go mod vendor, the root has nothing to vendor so testify would be absent.
			// Only 'go work vendor' walks the full workspace and vendors sub-module deps.
			File(llb.Mkfile("/go.mod", 0644, []byte("module example.com/root\n\ngo 1.18\n")), pg).
			File(llb.Mkfile("/go.work", 0644, []byte("go 1.18\n\nuse .\nuse ./sub\n")), pg).
			File(llb.Mkfile("/main.go", 0644, []byte(`package main
func main() {}
`)), pg).
			// Sub-module — requires testify. Only reachable via go.work, not via root go.mod.
			File(llb.Mkdir("/sub", 0755), pg).
			File(llb.Mkfile("/sub/go.mod", 0644, []byte(
				"module example.com/sub\n\ngo 1.18\n\nrequire github.com/stretchr/testify v1.9.0\n",
			)), pg).
			File(llb.Mkfile("/sub/sub.go", 0644, []byte(`package sub
import _ "github.com/stretchr/testify/assert"
`)), pg).
			// Minimal vendor dir — just a marker file so gomod-patch.sh knows to run
			// 'go work vendor'. Contains NO pre-existing testify files, so if testify
			// appears in vendor after patching it proves 'go work vendor' ran (not
			// 'GOWORK=off go mod vendor', which would produce an empty vendor for a
			// root module with no dependencies). Adding files via patch is safe from
			// the dpkg-source --include-removal issue; only deletions are skipped.
			File(llb.Mkdir("/vendor", 0755), pg).
			File(llb.Mkfile("/vendor/modules.txt", 0644, []byte("## workspace\n")), pg)

		const contextName = "gowork-vendor-transitive-test"
		spec := &dalec.Spec{
			Name:        "test-gomod-gowork-vendor-transitive",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Testing that go work vendor syncs workspace sub-module transitive deps",
			Sources: map[string]dalec.Source{
				"src": {
					Context: &dalec.SourceContext{Name: contextName},
					Generate: []*dalec.SourceGenerator{
						{
							Gomod: &dalec.GeneratorGomod{
								Edits: &dalec.GomodEdits{
									Replace: []dalec.GomodReplace{
										// Bump testify — this is only a dep of the sub-module,
										// not the root. GOWORK=off go mod vendor would miss it.
										{Original: "github.com/stretchr/testify", Update: "github.com/stretchr/testify@v1.8.0"},
									},
								},
							},
						},
					},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					testConfig.GetPackage("golang"): {},
				},
			},
			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					// testify/assert must be present in the vendor directory.
					// This is only possible if 'go work vendor' walked the full workspace
					// graph and included the sub-module's dependencies. If the broken
					// 'GOWORK=off go mod vendor' fallback ran instead, only the root module's
					// dependencies would be vendored — and the root module doesn't require
					// testify, so it would be absent.
					{Command: "test -d ./src/vendor/github.com/stretchr/testify/assert"},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Container), withSpec(ctx, t, spec), withBuildContext(ctx, t, contextName, contextSt))
			solveT(ctx, t, client, req)
		})
	})

	t.Run("gomod go work version sync", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		skip.If(t, !testConfig.SupportsGomodVersionUpdate,
			"Test requires Go 1.21+ for automatic toolchain management")

		// Start with go.mod and go.work both at go 1.18
		// Verify that go.work stays in sync with go.mod
		pg := dalec.ProgressGroup("Setup test context")
		contextSt := llb.Scratch().
			File(llb.Mkfile("/go.mod", 0644, []byte("module example.com/test\n\ngo 1.18\n\nrequire go.etcd.io/etcd/client/v3 v3.5.0\n")), pg).
			File(llb.Mkfile("/go.work", 0644, []byte("go 1.18\n\nuse .\n")), pg).
			File(llb.Mkfile("/main.go", 0644, []byte(`package main
import (
	"fmt"
	_ "go.etcd.io/etcd/client/v3"
)
func main() {
	fmt.Println("hello")
}
`)), pg)

		const contextName = "gowork-version-sync-test"
		spec := &dalec.Spec{
			Name:        "test-gomod-gowork-version-sync",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Testing gomod go.work version synchronization",
			Sources: map[string]dalec.Source{
				"src": {
					Context: &dalec.SourceContext{Name: contextName},
					Generate: []*dalec.SourceGenerator{
						{
							Gomod: &dalec.GeneratorGomod{
								Edits: &dalec.GomodEdits{
									Replace: []dalec.GomodReplace{
										// v3.5.14 requires go 1.21, which will bump go.mod from 1.18 to 1.21
										{Original: "go.etcd.io/etcd/client/v3", Update: "go.etcd.io/etcd/client/v3@v3.5.14"},
									},
								},
							},
						},
					},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					testConfig.GetPackage("golang"): {},
				},
			},
			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					{Command: "grep -F 'replace go.etcd.io/etcd/client/v3' ./src/go.mod"},
					{Command: "grep -F 'go.etcd.io/etcd/client/v3 v3.5.14' ./src/go.mod"},
					// Verify go.work exists
					{Command: "test -f ./src/go.work"},
					// Verify the go versions in go.mod and go.work match exactly
					{Command: "test \"$(grep '^go ' ./src/go.mod | head -1)\" = \"$(grep '^go ' ./src/go.work | head -1)\""},
					// Verify it builds without version mismatch errors
					{Command: "cd ./src && go build"},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec), withBuildContext(ctx, t, contextName, contextSt))
			solveT(ctx, t, client, req)
		})
	})

	t.Run("git source with keep git dir and gomod replace", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		// Verifies that sources with a .git directory work with gomod replace.
		opts := dalec.ProgressGroup("keepgitdir-gomod-replace")

		contextSt := llb.Scratch().
			File(llb.Mkfile("/go.mod", 0644, []byte("module example.com/test\n\ngo 1.18\n\nrequire github.com/stretchr/testify v1.9.0\n")), opts).
			File(llb.Mkfile("/main.go", 0644, []byte(`package main
import (
	"fmt"
	"github.com/stretchr/testify/assert"
)
func main() {
	fmt.Println("hello")
	assert.True(nil, true)
}
`)), opts).
			File(llb.Mkdir("/.git", 0755), opts).
			File(llb.Mkfile("/.git/config", 0644, []byte("[core]\nrepositoryformatversion = 0\n")), opts).
			File(llb.Mkfile("/.git/HEAD", 0644, []byte("ref: refs/heads/main\n")), opts)

		const contextName = "keepgitdir-context"
		spec := &dalec.Spec{
			Name:        "test-keepgitdir-gomod-replace",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Testing keepGitDir with gomod replace directive",
			Sources: map[string]dalec.Source{
				"src": {
					Context: &dalec.SourceContext{Name: contextName},
					Generate: []*dalec.SourceGenerator{
						{
							Gomod: &dalec.GeneratorGomod{
								Edits: &dalec.GomodEdits{
									Replace: []dalec.GomodReplace{
										{Original: "github.com/stretchr/testify", Update: "github.com/stretchr/testify@v1.8.0"},
									},
								},
							},
						},
					},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					testConfig.GetPackage("golang"): {},
				},
			},
			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					// Verify go.mod was patched with replace directive
					{Command: "grep -F 'replace github.com/stretchr/testify' ./src/go.mod"},
					{Command: "grep -F 'github.com/stretchr/testify v1.8.0' ./src/go.mod"},
					// Use -buildvcs=false since we have a fake .git directory
					{Command: "cd ./src && go build -buildvcs=false"},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec), withBuildContext(ctx, t, contextName, contextSt))
			req.Evaluate = true
			solveT(ctx, t, client, req)
		})
	})

	t.Run("go module replace", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		pg := dalec.ProgressGroup("Setup gomod replace context")

		contextSt := llb.Scratch().
			File(llb.Mkfile("/go.mod", 0o644, []byte("module example.com/app\n\ngo 1.18\n\nrequire example.com/dep v0.0.0\n")), pg).
			File(llb.Mkfile("/main.go", 0o644, []byte(`package main

import (
	"fmt"

	"example.com/dep"
)

func main() {
	fmt.Println(dep.Value())
}
`)), pg).
			File(llb.Mkdir("/dep", 0o755), pg).
			File(llb.Mkfile("/dep/go.mod", 0o644, []byte("module example.com/dep\n\ngo 1.18\n")), pg).
			File(llb.Mkfile("/dep/dep.go", 0o644, []byte(`package dep

func Value() string {
	return "local dep"
}
`)), pg)

		const contextName = "gomod-replace-package-test"

		spec := &dalec.Spec{
			Name:        "test-build-with-gomod-replace",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Testing package target gomod replace preprocessing",
			Sources: map[string]dalec.Source{
				"src": {
					Context: &dalec.SourceContext{Name: contextName},
					Generate: []*dalec.SourceGenerator{
						{
							Gomod: &dalec.GeneratorGomod{
								Edits: &dalec.GomodEdits{
									Replace: []dalec.GomodReplace{
										{Original: "example.com/dep", Update: "./dep"},
									},
								},
							},
						},
					},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					testConfig.GetPackage("golang"): {},
				},
			},
			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					{Command: "grep -F 'replace example.com/dep => ./dep' ./src/go.mod"},
					{Command: "cd ./src && go build"},
					{Command: "test \"$(cd ./src && go run .)\" = 'local dep'"},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec), withBuildContext(ctx, t, contextName, contextSt))
			solveT(ctx, t, client, req)
		})
	})

	t.Run("go module replace with node modules", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		pg := dalec.ProgressGroup("Setup gomod and nodemod context")

		contextSt := llb.Scratch().
			File(llb.Mkfile("/go.mod", 0o644, []byte("module example.com/app\n\ngo 1.18\n\nrequire example.com/dep v0.0.0\n")), pg).
			File(llb.Mkfile("/main.go", 0o644, []byte(`package main

import (
	"fmt"

	"example.com/dep"
)

func main() {
	fmt.Println(dep.Value())
}
`)), pg).
			File(llb.Mkdir("/dep", 0o755), pg).
			File(llb.Mkfile("/dep/go.mod", 0o644, []byte("module example.com/dep\n\ngo 1.18\n")), pg).
			File(llb.Mkfile("/dep/dep.go", 0o644, []byte(`package dep

func Value() string {
	return "local dep"
}
`)), pg).
			File(llb.Mkfile("/package.json", 0o644, []byte(`{"name":"test-gomod-nodemod","version":"1.0.0","private":true,"dependencies":{"local-dep":"file:./node-dep"}}`)), pg).
			File(llb.Mkdir("/node-dep", 0o755), pg).
			File(llb.Mkfile("/node-dep/package.json", 0o644, []byte(`{"name":"local-dep","version":"1.0.0","main":"index.js"}`)), pg).
			File(llb.Mkfile("/node-dep/index.js", 0o644, []byte(`module.exports = "local node dep";`)), pg)

		const contextName = "gomod-nodemod-package-test"

		// The node module generator must not hand the package build a source
		// which already has the generated go.mod patch applied, otherwise the
		// patch is applied a second time and the build fails.
		spec := &dalec.Spec{
			Name:        "test-build-with-gomod-and-nodemod",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Testing gomod edits and node modules on the same source",
			Sources: map[string]dalec.Source{
				"src": {
					Context: &dalec.SourceContext{Name: contextName},
					Generate: []*dalec.SourceGenerator{
						{
							Gomod: &dalec.GeneratorGomod{
								Edits: &dalec.GomodEdits{
									Replace: []dalec.GomodReplace{
										{Original: "example.com/dep", Update: "./dep"},
									},
								},
							},
						},
						{NodeMod: &dalec.GeneratorNodeMod{}},
					},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					testConfig.GetPackage("golang"): {},
					testConfig.GetPackage("npm"):    {},
				},
			},
			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					{Command: "grep -F 'replace example.com/dep => ./dep' ./src/go.mod"},
					{Command: "cd ./src && go build"},
					{Command: "test \"$(cd ./src && go run .)\" = 'local dep'"},
					{Command: "test -d ./src/node_modules/local-dep"},
					{Command: `cd ./src && test "$(node -p 'require("local-dep")')" = 'local node dep'`},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec), withBuildContext(ctx, t, contextName, contextSt))
			solveT(ctx, t, client, req)
		})
	})

	t.Run("cargo home", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		spec := &dalec.Spec{
			Name:        "test-build-with-cargohome",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Testing container target with Cargo",
			Sources: map[string]dalec.Source{
				"src": {
					Generate: []*dalec.SourceGenerator{
						{
							Cargohome: &dalec.GeneratorCargohome{},
						},
					},
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"Cargo.toml": {Contents: cargoFixtureToml},
								"Cargo.lock": {Contents: cargoFixtureLock},
								"main.rs":    {Contents: cargoFixtureMain},
							},
						},
					},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					testConfig.GetPackage("rust"): {},
				},
			},
			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					{Command: `test -f "$CARGO_HOME"/registry/cache/*/once_cell-1.18.0.crate`},
					{Command: `test ! -e "$CARGO_HOME/registry/src"`},
					{Command: "[ -d ./src ]"},
					{Command: "[ -f ./src/Cargo.toml ]"},
					{Command: "[ -f ./src/Cargo.lock ]"},
					{Command: "[ -f ./src/main.rs ]"},
					{Command: "cd ./src && cargo build --frozen"},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec))
			solveT(ctx, t, client, req)
		})
	})

	t.Run("authenticated cargo home", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		if testConfig.Target.Key == "bookworm" {
			t.Skip("Bookworm ships Cargo 0.66, which predates stable sparse registry support")
		}

		spec := authenticatedCargoSpec()
		spec.Name = "test-build-with-authenticated-cargohome"
		spec.Version = "0.0.1"
		spec.Revision = "1"
		spec.License = "MIT"
		spec.Website = "https://github.com/project-dalec/dalec"
		spec.Vendor = "Dalec"
		spec.Packager = "Dalec"
		spec.Description = "Testing authenticated Cargo through the distro package target"
		spec.Dependencies = &dalec.PackageDependencies{
			Build: map[string]dalec.PackageConstraints{
				testConfig.GetPackage("rust"): {},
			},
		}
		spec.Build = dalec.ArtifactBuild{
			Steps: []dalec.BuildStep{
				{Command: "test -f \"${CARGO_HOME}/config.toml\""},
				{Command: "grep -F 'test-feed' \"${CARGO_HOME}/config.toml\""},
				{Command: `test "${CARGO_NET_OFFLINE:-}" = "true"`},
				{Command: "cd ./src && cargo build"},
				{Command: "test -f ./src/target/debug/libcargo_auth_test.rlib"},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			registry, certPEM := startCargoRegistryFixture(ctx, t, client)
			worker := reqToState(ctx, client, newSolveRequest(
				withBuildTarget(testConfig.Target.Worker),
				withSpec(ctx, t, nil),
			), t)
			worker = withCargoRegistryCA(worker, certPEM)

			req := newSolveRequest(
				withBuildTarget(testConfig.Target.Package),
				withSpec(ctx, t, spec),
				withBuildArg(dalec.BuildArgDalecCargoRegistry, cargoRegistryURL(registry)),
				withBuildArg(dalec.BuildArgDalecCargoRegistryName, cargoAuthRegistryName),
				withBuildContext(ctx, t, testConfig.Worker.ContextName, worker),
				withExtraHost(cargoAuthRegistryHost, registry.IP),
				withIgnoreCache(),
			)
			res := solveT(ctx, t, client, req)
			assertReferenceDoesNotContain(ctx, t, res, cargoAuthRegistryToken)
		}, testenv.WithSecrets(cargoAuthSecretID, cargoAuthRegistryToken))
	})

	t.Run("pip", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		spec := &dalec.Spec{
			Name:        "test-build-with-pip",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Testing container target with pip",
			Sources: map[string]dalec.Source{
				"src": {
					Generate: []*dalec.SourceGenerator{
						{
							Pip: &dalec.GeneratorPip{},
						},
					},
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"main.py":          {Contents: pipFixtureMain},
								"requirements.txt": {Contents: pipFixtureRequirements},
							},
						},
					},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					testConfig.GetPackage("python3"):     {},
					testConfig.GetPackage("python3-pip"): {},
				},
			},
			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					{Command: "[ -d ./src ]"},
					{Command: "[ -f ./src/main.py ]"},
					{Command: "[ -f ./src/requirements.txt ]"},
					{Command: "[ -d ./src/site-packages ]"},
					{Command: "cd ./src; python3 -c \"import sys; sys.path.insert(0, './site-packages'); import certifi; print('certifi imported successfully')\""},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec))
			solveT(ctx, t, client, req)
		})
	})

	t.Run("node npm generator", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		testNodeNpmGenerator(ctx, t, testConfig.Target)
	})

	t.Run("node npm generator with registry", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		testNodeNpmGeneratorRegistry(ctx, t, testConfig.Target)
	})

	t.Run("test directory creation", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)

		spec := &dalec.Spec{
			Name:        "test-directory-creation",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Should Create Specified Directories",
			Dependencies: &dalec.PackageDependencies{
				Runtime: map[string]dalec.PackageConstraints{
					"curl": {},
				},
			},
			Sources: map[string]dalec.Source{
				"src1": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents:    "#!/usr/bin/env bash\necho hello world",
							Permissions: 0o700,
						},
					},
				},
			},
			Build: dalec.ArtifactBuild{},
			Artifacts: dalec.Artifacts{
				Binaries: map[string]dalec.ArtifactConfig{
					"src1": {},
				},
				Directories: &dalec.CreateArtifactDirectories{
					Config: map[string]dalec.ArtifactDirConfig{
						"test": {},
						"testWithPerms": {
							Mode: 0o700,
						},
					},
					State: map[string]dalec.ArtifactDirConfig{
						"one/with/slashes": {},
					},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Container), withSpec(ctx, t, spec))
			res := solveT(ctx, t, client, req)

			ref, err := res.SingleRef()
			if err != nil {
				t.Fatal(err)
			}

			if err := validatePathAndPermissions(ctx, ref, "/etc/test", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := validatePathAndPermissions(ctx, ref, "/etc/testWithPerms", 0o700); err != nil {
				t.Fatal(err)
			}
			// validatePathAndPermissions doesn't work for container-only users because it runs on the host
			// Ownership for /etc/testWithUsers is validated in the PostInstall test above
			if err := validatePathAndPermissions(ctx, ref, "/var/lib/one/with/slashes", 0o755); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("test artifact permissions", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		spec := &dalec.Spec{
			Name:        "test-artifact-permissions",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Should Create Specified Directories",
			Sources: map[string]dalec.Source{
				"src-original-perm": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents:    "#!/usr/bin/env bash\necho hello world",
							Permissions: 0o644,
						},
					},
				},
				"src-change-perm": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents:    "#!/usr/bin/env bash\necho hello world",
							Permissions: 0o700,
						},
					},
				},
				"src-dir": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"another_nested_data_file": {
									Contents:    "Hello World!\n",
									Permissions: 0o644,
								},
							},
						},
					},
				},
			},
			Build: dalec.ArtifactBuild{},
			Artifacts: dalec.Artifacts{
				Binaries: map[string]dalec.ArtifactConfig{
					"src-original-perm": {},
					"src-change-perm": {
						Permissions: 0o755,
					},
					"src-dir/another_nested_data_file": {},
				},
			},
		}
		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Container), withSpec(ctx, t, spec))
			res := solveT(ctx, t, client, req)

			ref, err := res.SingleRef()
			if err != nil {
				t.Fatal(err)
			}

			if err := validatePathAndPermissions(ctx, ref, "/usr/bin/src-original-perm", 0o644); err != nil {
				t.Fatal(err)
			}

			if err := validatePathAndPermissions(ctx, ref, "/usr/bin/src-change-perm", 0o755); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("test data file installation", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		spec := &dalec.Spec{
			Name:        "test-data-file-installation",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Should install specified data files",
			Sources: map[string]dalec.Source{
				"bin": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents:    "#!/usr/bin/env bash\necho hello world",
							Permissions: 0o700,
						},
					},
				},
				"data_dir": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"nested_data_file": {
									Contents:    "this is a file which should end up at the path /usr/share/data_dir/nested_data_file\n",
									Permissions: 0o644,
								},
							},
						},
					},
				},
				"another_data_dir": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"another_nested_data_file": {
									Contents:    "this is a file which should end up at the path /usr/share/data_dir/nested_data_file\n",
									Permissions: 0o644,
								},
							},
						},
					},
				},
				"another_data_dir2": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"another_nested_data_file2": {
									Contents:    "lorem ipsum dolor sit amet\n",
									Permissions: 0o644,
								},
							},
						},
					},
				},
				"data_file": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents:    "This is a data file which should end up at /usr/share/data_file\n",
							Permissions: 0o644,
						},
					},
				},
			},
			Build: dalec.ArtifactBuild{},
			Artifacts: dalec.Artifacts{
				Binaries: map[string]dalec.ArtifactConfig{
					"bin": {},
				},
				DataDirs: map[string]dalec.ArtifactConfig{
					"data_dir": {},
					"another_data_dir": {
						SubPath: "subpath",
					},
					"another_data_dir2": {
						User:        "myuser",
						Group:       "mygroup",
						Permissions: 0o777,
					},
					"data_file": {},
				},
				Users: []dalec.AddUserConfig{
					{Name: "myuser"},
				},
				Groups: []dalec.AddGroupConfig{
					{Name: "mygroup"},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Runtime: map[string]dalec.PackageConstraints{
					"coreutils": {},
				},
				Test: map[string]dalec.PackageConstraints{
					"bash": {},
					"grep": {},
				},
			},
			Tests: []*dalec.TestSpec{
				{
					Name: "Check data directory ownership in post-install",
					Steps: []dalec.TestStep{
						{Command: "/usr/bin/env bash -exc 'ls -ld /usr/share/another_data_dir2 | grep -E \" myuser[[:space:]]+mygroup[[:space:]]\"'"},
						{Command: "/usr/bin/env bash -exc 'ls -l /usr/share/another_data_dir2/another_nested_data_file2 | grep -E \" myuser[[:space:]]+mygroup[[:space:]]\"'"},
					},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Container), withSpec(ctx, t, spec))
			res := solveT(ctx, t, client, req)

			ref, err := res.SingleRef()
			if err != nil {
				t.Fatal(err)
			}

			if err := validatePathAndPermissions(ctx, ref, "/usr/share/data_dir", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := validatePathAndPermissions(ctx, ref, "/usr/share/data_dir/nested_data_file", 0o644); err != nil {
				t.Fatal(err)
			}
			if err := validatePathAndPermissions(ctx, ref, "/usr/share/subpath/another_data_dir/another_nested_data_file", 0o644); err != nil {
				t.Fatal(err)
			}
			// validatePathAndPermissions doesn't work for container-only users because it runs on the host
			// Ownership for another_data_dir2 is validated in the PostInstall test above
			if err := validatePathAndPermissions(ctx, ref, "/usr/share/data_file", 0o644); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("test libexec file installation", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		// %{_libexecdir} is distro-dependent: dnf-based distros (and Tumbleweed)
		// use /usr/libexec, while openSUSE Leap / SLE 15 use /usr/lib.
		libexecDir := testConfig.LibexecDir
		if libexecDir == "" {
			libexecDir = "/usr/libexec"
		}
		testArtifactFileInstallation(ctx, t, testConfig, libexecDir, func(cfg map[string]dalec.ArtifactConfig) dalec.Artifacts {
			return dalec.Artifacts{Libexec: cfg}
		})
	})

	t.Run("test opt file installation", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testArtifactFileInstallation(ctx, t, testConfig, "/opt", func(cfg map[string]dalec.ArtifactConfig) dalec.Artifacts {
			return dalec.Artifacts{Opt: cfg}
		})
	})

	t.Run("test config files handled", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		spec := &dalec.Spec{
			Name:        "test-config-files-work",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Should Create Specified Directories",
			Dependencies: &dalec.PackageDependencies{
				Runtime: map[string]dalec.PackageConstraints{"curl": {}},
			},
			Sources: map[string]dalec.Source{
				"src1": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents:    "message=hello",
							Permissions: 0o700,
						},
					},
				},
				"src2": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents:    "message=goodbye",
							Permissions: 0o700,
						},
					},
				},
				"src3": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"hello": {
									Contents: "world",
								},
							},
						},
					},
				},
				"src4": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"hello": {
									Contents: "world4",
								},
							},
						},
					},
				},
			},
			Build: dalec.ArtifactBuild{},
			Artifacts: dalec.Artifacts{
				ConfigFiles: map[string]dalec.ArtifactConfig{
					"src1": {},
					"src2": {
						SubPath: "sysconfig",
					},
					"src3": {},
					"src4": {
						SubPath: "dirWithSubpath",
					},
				},
			},
			Tests: []*dalec.TestSpec{
				{
					Name: "Config Files Should Be Created in correct place",
					Files: map[string]dalec.FileCheckOutput{
						"/etc/src1":           {},
						"/etc/sysconfig/src2": {},
						"/etc/src3/hello": {
							CheckOutput: dalec.CheckOutput{Equals: "world"},
						},
						"/etc/dirWithSubpath/src4/hello": {
							CheckOutput: dalec.CheckOutput{Equals: "world4"},
						},
					},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			sr := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec))
			sr.Evaluate = true
			solveT(ctx, t, client, sr)
		})
	})

	t.Run("docs and headers and licenses are handled correctly", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		spec := &dalec.Spec{
			Name:        "test-docs-handled",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Docs should be placed",
			Sources: map[string]dalec.Source{
				"src1": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents:    "message=hello",
							Permissions: 0o700,
						},
					},
				},
				"src2": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents:    "message=hello",
							Permissions: 0o700,
						},
					},
				},
				"src3": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents:    "message=hello",
							Permissions: 0o700,
						},
					},
				},
				"src4": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents:    "message=hello",
							Permissions: 0o700,
						},
					},
				},
				"src5": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"header.h": {
									Contents:    "message=hello",
									Permissions: 0o644,
								},
							},
						},
					},
				},
				"src6": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"header.h": {
									Contents:    "message=hello",
									Permissions: 0o644,
								},
							},
						},
					},
				},
			},
			Artifacts: dalec.Artifacts{
				Docs: map[string]dalec.ArtifactConfig{
					"src1": {},
					"src2": {
						SubPath: "subpath",
					},
				},
				Licenses: map[string]dalec.ArtifactConfig{
					"src3": {},
					"src4": {
						SubPath: "license-subpath",
					},
				},
				Headers: map[string]dalec.ArtifactConfig{
					// Files with and without ArtifactConfig
					"src1": {
						Name:    "renamed-src1",
						SubPath: "header-subpath-src1",
					},
					"src2": {},
					// Directories with and without ArtifactConfig
					"src5": {
						Name:    "renamed-src5",
						SubPath: "header-subpath-src5",
					},
					"src6": {},
				},
			},
			Tests: []*dalec.TestSpec{
				{
					Name: "Doc and lib and header files should be created in correct place",
					Files: map[string]dalec.FileCheckOutput{
						"/usr/share/doc/test-docs-handled/src1":                                        {},
						"/usr/share/doc/test-docs-handled/subpath/src2":                                {},
						filepath.Join(testConfig.LicenseDir, "test-docs-handled/src3"):                 {},
						filepath.Join(testConfig.LicenseDir, "test-docs-handled/license-subpath/src4"): {},
						"/usr/include/header-subpath-src1/renamed-src1":                                {},
						"/usr/include/src2": {},
						"/usr/include/header-subpath-src5/renamed-src5": {
							IsDir: true,
						},
						"/usr/include/src6": {
							IsDir: true,
						},
					},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			sr := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec))
			sr.Evaluate = true
			solveT(ctx, t, client, sr)
		})
	})

	t.Run("meta package", func(t *testing.T) {
		// Ensure that packages that just install other packages give the expected output

		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		spec := &dalec.Spec{
			Name:        "some-meta-thing",
			Version:     "0.0.1",
			Revision:    "1",
			Description: "meta test",
			License:     "MIT",
			Dependencies: &dalec.PackageDependencies{
				Runtime: map[string]dalec.PackageConstraints{
					"curl": {},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withBuildTarget(testConfig.Target.Container), withSpec(ctx, t, spec))
			res := solveT(ctx, t, client, req)
			ref, err := res.SingleRef()
			if err != nil {
				t.Fatal(err)
			}

			// We could assert package deps probably instead, but asserting a file is distro agnostic.
			_, err = ref.StatFile(ctx, gwclient.StatRequest{
				Path: "/usr/bin/curl",
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("custom worker", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testCustomLinuxWorker(ctx, t, testConfig.Target, testConfig.Worker)
	})

	t.Run("pinned build dependencies", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testPinnedBuildDeps(ctx, t, testConfig)
	})

	t.Run("the newest version satisfying the build dependency constraints is installed", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testNewestBuildDepWithinBounds(ctx, t, testConfig)
	})

	t.Run("the newest version satisfying the runtime dependency constraints is installed", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testNewestRuntimeDepWithinBounds(ctx, t, testConfig)
	})

	t.Run("custom repo", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testCustomRepo(ctx, t, testConfig.Worker, testConfig.Target)
	})

	t.Run("test library artifacts", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testLinuxLibArtirfacts(ctx, t, testConfig)
	})
	t.Run("test symlink artifacts", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testLinuxSymlinkArtifacts(ctx, t, testConfig)
	})

	t.Run("test package tests cause build to fail", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testLinuxPackageTestsFail(ctx, t, testConfig)
	})

	t.Run("build network mode", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testBuildNetworkMode(ctx, t, testConfig.Target)
	})

	t.Run("package manager proxy network", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testPackageManagerProxyNetwork(ctx, t, testConfig.Target)
	})

	t.Run("sandbox build proxy network", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testSandboxBuildProxyNetwork(ctx, t, testConfig.Target)
	})

	t.Run("user and group creation", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testUserAndGroupCreation(ctx, t, testConfig.Target)
	})

	t.Run("test dalec target arg is set", func(t *testing.T) {
		testDalecTargetArg(ctx, t, testConfig.Target)
	})

	t.Run("inherited dependencies", func(t *testing.T) {
		t.Parallel()
		testMixGlobalTargetDependencies(ctx, t, testConfig)
	})

	t.Run("disable strip", func(t *testing.T) {
		t.Parallel()
		testDisableStrip(ctx, t, testConfig)
	})

	t.Run("cross platform", func(t *testing.T) {
		t.Parallel()
		testTargetPlatform(ctx, t, testConfig)
	})

	t.Run("package provides", func(t *testing.T) {
		t.Parallel()
		testPackageProvidesReplaces(ctx, t, testConfig)
	})

	t.Run("artifact build cache dir", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testArtifactBuildCacheDir(ctx, t, testConfig.Target)
	})

	t.Run("auto gobuild cache", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testAutoGobuildCache(ctx, t, testConfig.Target)
	})

	t.Run("rust cache", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testRustCache(ctx, t, testConfig.Target)
	})

	t.Run("bazel cache", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testBazelCache(ctx, t, testConfig.Target)
	})

	t.Run("disable auto require", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testDisableAutoRequire(ctx, t, testConfig.Target)
	})

	t.Run("artifact capabilities", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testArtifactCapabilities(ctx, t, testConfig)
	})

	t.Run("artifact capabilities on target docs", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)
		testTargetArtifactCapabilitiesOnDocs(ctx, t, testConfig)
	})

	if testConfig.Target.Subpackages != nil {
		t.Run("subpackages", func(t *testing.T) {
			t.Parallel()
			ctx := startTestSpan(baseCtx, t)
			testSubpackages(ctx, t, testConfig.Target, testConfig.Target.Subpackages)
		})
	}
}

func testArtifactFileInstallation(ctx context.Context, t *testing.T, testConfig testLinuxConfig, root string, setArtifacts func(map[string]dalec.ArtifactConfig) dalec.Artifacts) {
	sources := make(map[string]dalec.Source, 5)
	for _, name := range []string{"no_name_no_subpath", "name_only", "name_and_subpath", "subpath_only", "nested_subpath"} {
		sources[name] = dalec.Source{
			Inline: &dalec.SourceInline{
				File: &dalec.SourceInlineFile{
					Contents:    "#!/usr/bin/env bash\necho hello world",
					Permissions: 0o755,
				},
			},
		}
	}

	artifacts := setArtifacts(map[string]dalec.ArtifactConfig{
		"no_name_no_subpath": {},
		"name_only": {
			Name: "this_is_the_name_only",
		},
		"name_and_subpath": {
			SubPath: "subpath",
			Name:    "custom_name",
		},
		"subpath_only": {
			SubPath: "custom",
		},
		"nested_subpath": {
			SubPath: "artifact-test/abcdefg",
		},
	})
	artifacts.Binaries = map[string]dalec.ArtifactConfig{"no_name_no_subpath": {}}

	spec := &dalec.Spec{
		Name:        "artifact-file-installation-test",
		Version:     "0.0.1",
		Revision:    "1",
		License:     "MIT",
		Website:     "https://github.com/project-dalec/dalec",
		Vendor:      "Dalec",
		Packager:    "Dalec",
		Description: "Should install specified artifact files",
		Sources:     sources,
		Build:       dalec.ArtifactBuild{},
		Artifacts:   artifacts,
	}

	testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
		req := newSolveRequest(withBuildTarget(testConfig.Target.Container), withSpec(ctx, t, spec))
		res := solveT(ctx, t, client, req)

		ref, err := res.SingleRef()
		if err != nil {
			t.Fatal(err)
		}

		for _, path := range []string{
			"no_name_no_subpath",
			"this_is_the_name_only",
			"subpath/custom_name",
			"custom/subpath_only",
			"artifact-test/abcdefg/nested_subpath",
		} {
			if err := validatePathAndPermissions(ctx, ref, filepath.Join(root, path), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func testNodeNpmGenerator(ctx context.Context, t *testing.T, targetCfg targetConfig, opts ...srOpt) {
	spec := &dalec.Spec{
		Name:        "test-build-with-nodenpm-generator",
		Version:     "0.0.1",
		Revision:    "1",
		License:     "MIT",
		Website:     "https://github.com/project-dalec/dalec",
		Vendor:      "Dalec",
		Packager:    "Dalec",
		Description: "Testing container target with node npm generator",
		Sources: map[string]dalec.Source{
			"src": {
				Generate: []*dalec.SourceGenerator{
					{
						NodeMod: &dalec.GeneratorNodeMod{},
					},
				},
				Inline: &dalec.SourceInline{
					Dir: &dalec.SourceInlineDir{
						Files: map[string]*dalec.SourceInlineFile{
							"package.json": {Contents: npmPackageJson},
							"npm.lock":     {Contents: npmPackageLockJson},
							"index.js":     {Contents: IndexJS},
						},
					},
				},
			},
		},
		Dependencies: &dalec.PackageDependencies{
			Build: map[string]dalec.PackageConstraints{
				targetCfg.GetPackage("npm"): {},
			},
		},
		Build: dalec.ArtifactBuild{
			Steps: []dalec.BuildStep{
				{Command: "[ -f ./src/package.json ]"},
				{Command: "[ -f ./src/npm.lock ]"},
				{Command: "[ -f ./src/index.js ]"},
				{Command: "cd ./src; npm start > result.txt"},
			},
		},
		Artifacts: dalec.Artifacts{
			Binaries: map[string]dalec.ArtifactConfig{
				"src/result.txt": {},
			},
		},
		Tests: []*dalec.TestSpec{
			{
				Name: "Check npm result",
				Files: map[string]dalec.FileCheckOutput{
					"/usr/bin/result.txt": {
						CheckOutput: dalec.CheckOutput{
							Contains: []string{"Lodash chunk: [ [ 1, 2 ], [ 3, 4 ] ]"},
						},
					},
				},
			},
		},
	}

	testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
		reqOpts := append([]srOpt{withBuildTarget(targetCfg.Package), withSpec(ctx, t, spec)}, opts...)
		req := newSolveRequest(reqOpts...)
		solveT(ctx, t, client, req)
	})
}

// testNodeNpmGeneratorRegistry exercises the nodemod `registry` field end to
// end: the generate-phase prefetch is pointed at an explicit, non-default npm
// registry via `--registry`, and the build must still resolve, install, and
// run the dependency. No package-lock is included so resolution is driven by
// the configured registry rather than a lockfile's pinned `resolved` URL.
//
// registry.yarnpkg.com is a public, no-auth mirror of the npm registry, so it
// is reachable in CI (GitHub Packages would require credentials) while still
// being a different endpoint than the default registry.npmjs.org, so the build
// genuinely connects to the configured registry. That `--registry=<url>` is
// passed as a single literal, shell-free argument is pinned separately by the
// TestNodeModRegistry unit test.
func testNodeNpmGeneratorRegistry(ctx context.Context, t *testing.T, targetCfg targetConfig, opts ...srOpt) {
	spec := &dalec.Spec{
		Name:        "test-build-with-nodenpm-generator-registry",
		Version:     "0.0.1",
		Revision:    "1",
		License:     "MIT",
		Website:     "https://github.com/project-dalec/dalec",
		Vendor:      "Dalec",
		Packager:    "Dalec",
		Description: "Testing container target with node npm generator registry",
		Sources: map[string]dalec.Source{
			"src": {
				Generate: []*dalec.SourceGenerator{
					{
						NodeMod: &dalec.GeneratorNodeMod{
							Registry: "https://registry.yarnpkg.com/",
						},
					},
				},
				Inline: &dalec.SourceInline{
					Dir: &dalec.SourceInlineDir{
						Files: map[string]*dalec.SourceInlineFile{
							"package.json": {Contents: npmPackageJson},
							"index.js":     {Contents: IndexJS},
						},
					},
				},
			},
		},
		Dependencies: &dalec.PackageDependencies{
			Build: map[string]dalec.PackageConstraints{
				targetCfg.GetPackage("npm"): {},
			},
		},
		Build: dalec.ArtifactBuild{
			Steps: []dalec.BuildStep{
				{Command: "[ -f ./src/package.json ]"},
				{Command: "[ -f ./src/index.js ]"},
				{Command: "[ -d ./src/node_modules/lodash ]"},
				{Command: "cd ./src; npm start > result.txt"},
			},
		},
		Artifacts: dalec.Artifacts{
			Binaries: map[string]dalec.ArtifactConfig{
				"src/result.txt": {},
			},
		},
		Tests: []*dalec.TestSpec{
			{
				Name: "Check npm result",
				Files: map[string]dalec.FileCheckOutput{
					"/usr/bin/result.txt": {
						CheckOutput: dalec.CheckOutput{
							Contains: []string{"Lodash chunk: [ [ 1, 2 ], [ 3, 4 ] ]"},
						},
					},
				},
			},
		},
	}

	testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
		reqOpts := append([]srOpt{withBuildTarget(targetCfg.Package), withSpec(ctx, t, spec)}, opts...)
		req := newSolveRequest(reqOpts...)
		solveT(ctx, t, client, req)
	})
}

func testCustomLinuxWorker(ctx context.Context, t *testing.T, targetCfg targetConfig, workerCfg workerConfig) {
	testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
		// base package that will be used as a build dependency of the main package.
		depSpec := &dalec.Spec{
			Name:        "dalec-test-package-custom-worker-dep",
			Version:     "0.0.1",
			Revision:    "1",
			Description: "A basic package for various testing uses",
			License:     "MIT",
			Sources: map[string]dalec.Source{
				"hello.txt": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents: "hello world!",
						},
					},
				},
			},
			Artifacts: dalec.Artifacts{
				Docs: map[string]dalec.ArtifactConfig{
					"hello.txt": {},
				},
			},
		}

		// Main package, this should fail to build without a custom worker that has
		// the base package available.
		spec := &dalec.Spec{
			Name:        "test-dalec-custom-worker",
			Version:     "0.0.1",
			Revision:    "1",
			Description: "Testing allowing custom worker images to be provided",
			License:     "MIT",
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					depSpec.Name: {},
				},
			},
		}

		// Make sure the built-in worker can't build this package
		sr := newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(targetCfg.Package))
		_, err := gwc.Solve(ctx, sr)
		if err == nil {
			t.Fatal("expected solve to fail")
		}

		var xErr *moby_buildkit_v1_frontend.ExitError
		if !errors.As(err, &xErr) {
			t.Fatalf("got unexpected error, expected error type %T: %+v", xErr, stack.Formatter(err))
		}

		// Build the base package
		sr = newSolveRequest(withSpec(ctx, t, depSpec), withBuildTarget(targetCfg.Package))
		pkg := reqToState(ctx, gwc, sr, t)

		// Build the worker target, this will give us the worker image as an output.
		// Note: Currently we need to provide a dalec spec just due to how the router is setup.
		//       The spec can be nil, though, it just needs to be parsable by yaml unmarshaller.
		sr = newSolveRequest(withBuildTarget(targetCfg.Worker), withSpec(ctx, t, nil))
		worker := reqToState(ctx, gwc, sr, t)

		// Add the base package + repo to the worker
		// This should make it so when dalec installs build deps it can use the package
		// we built above.
		repoPath := filepath.Join("/opt/repo", createRepoSuffix())
		worker = worker.With(workerCfg.CreateRepo(pkg, repoPath))

		// Now build again with our custom worker
		// Note, we are solving the main spec, not depSpec here.
		sr = newSolveRequest(withSpec(ctx, t, spec), withBuildContext(ctx, t, workerCfg.ContextName, worker), withBuildTarget(targetCfg.Package))
		solveT(ctx, t, gwc, sr)

		// TODO: we should have a test to make sure this also works with source policies.
		// Unfortunately it seems like there is an issue with the gateway client passing
		// in source policies.
	})
}

func testPinnedBuildDeps(ctx context.Context, t *testing.T, cfg testLinuxConfig) {
	pkgName := "dalec-test-package-pinned"

	getTestPackageSpec := func(version string) *dalec.Spec {
		depSpec := &dalec.Spec{
			Name:        pkgName,
			Version:     version,
			Revision:    "1",
			Description: "A basic package for various testing uses",
			License:     "MIT",
			Sources: map[string]dalec.Source{
				"dalec-test-version": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents:    "#!/usr/bin/env bash\necho version: " + version,
							Permissions: 0o755,
						},
					},
				},
			},
			Artifacts: dalec.Artifacts{
				Binaries: map[string]dalec.ArtifactConfig{
					"dalec-test-version": {},
				},
			},
		}

		return depSpec
	}

	depSpecs := []*dalec.Spec{
		getTestPackageSpec("1.1.1"),
		getTestPackageSpec("1.2.0"),
		getTestPackageSpec("1.3.0"),
	}

	// getTestPinnedSpec returns a spec that has a build dependency on the package with the given constraints.
	// and with an included test in the build steps which ensures that the correct version of the
	// package was used.
	getPinnedTestSpec := func(constraints string, expectVersion string) *dalec.Spec {
		return &dalec.Spec{
			Name:        "dalec-test-pinned-build-deps",
			Version:     "0.0.1",
			Revision:    "1",
			Description: "Testing allowing custom worker images to be provided",
			License:     "MIT",
			Dependencies: &dalec.PackageDependencies{
				Build: map[string]dalec.PackageConstraints{
					pkgName: {
						Version: []string{constraints},
					},
				},
			},

			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					{
						Command: fmt.Sprintf(`set -x; [ "$(dalec-test-version)" = "version: %s" ]`, expectVersion),
					},
				},
			},
		}
	}

	formatEqualForDistro := func(v, rev string) string {
		if cfg.Target.FormatDepEqual == nil {
			return v
		}
		return cfg.Target.FormatDepEqual(v, rev)
	}

	tests := []struct {
		name        string
		constraints string
		want        string
	}{
		{
			name:        "exact dep available",
			constraints: "== " + formatEqualForDistro("1.1.1", "1"),
			want:        "1.1.1",
		},

		{
			name:        "lt dep available",
			constraints: "< 1.3.0",
			want:        "1.2.0",
		},

		{
			name:        "gt dep available",
			constraints: "> 1.2.0",
			want:        "1.3.0",
		},
	}

	getWorker := func(ctx context.Context, t *testing.T, client gwclient.Client) llb.State {
		// Build the worker target, this will give us the worker image as an output.
		// Note: Currently we need to provide a dalec spec just due to how the router is setup.
		//       The spec can be nil, though, it just needs to be parsable by yaml unmarshaller.
		sr := newSolveRequest(withBuildTarget(cfg.Target.Worker), withSpec(ctx, t, nil))
		w := reqToState(ctx, client, sr, t)

		var pkgs []llb.State
		for _, depSpec := range depSpecs {
			sr := newSolveRequest(withSpec(ctx, t, depSpec), withBuildTarget(cfg.Target.Package))
			pkg := reqToState(ctx, client, sr, t)
			pkgs = append(pkgs, pkg)
		}

		pg := dalec.ProgressGroup("Get worker")

		repoPath := filepath.Join("/opt/repo", createRepoSuffix())

		return w.With(cfg.Worker.CreateRepo(llb.Merge(pkgs, pg), repoPath))
	}

	for _, tt := range tests {
		spec := getPinnedTestSpec(tt.constraints, tt.want)

		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := startTestSpan(ctx, t)

			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				worker := getWorker(ctx, t, gwc)

				sr := newSolveRequest(withSpec(ctx, t, spec), withBuildContext(ctx, t, cfg.Worker.ContextName, worker), withBuildTarget(cfg.Target.Container), withPlatformPtr(cfg.Worker.Platform))
				res := solveT(ctx, t, gwc, sr)
				_, err := res.SingleRef()
				if err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func testNewestBuildDepWithinBounds(ctx context.Context, t *testing.T, cfg testLinuxConfig) {
	const pkgName = "dalec-test-package-bounded"

	if strings.HasSuffix(cfg.Target.Package, "/deb") {
		t.Run("newest compatible version does not uninstall conflicting packages", func(t *testing.T) {
			testBuildDepPreservesInstalledPackages(ctx, t, cfg)
		})
	}

	spec := &dalec.Spec{
		Name:        "dalec-test-bounded-build-deps",
		Version:     "0.0.1",
		Revision:    "1",
		Description: "Select the newest build dependency within version bounds",
		License:     "MIT",
		Dependencies: &dalec.PackageDependencies{
			Build: map[string]dalec.PackageConstraints{
				pkgName: {
					Version: []string{">= 1.1.1", "< 1.2.0"},
				},
			},
		},
		Build: dalec.ArtifactBuild{
			Steps: []dalec.BuildStep{
				{
					Command: `set -x; [ "$(dalec-test-version)" = "version: 1.1.9" ]`,
				},
			},
		},
	}

	testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
		worker, pkgs, repoPath := versionedDependencyRepo(ctx, t, client, cfg, pkgName)
		pg := dalec.ProgressGroup("Get worker")
		debRepo := strings.HasSuffix(cfg.Target.Package, "/deb")

		sr := newSolveRequest(withSpec(ctx, t, spec), withBuildContext(ctx, t, cfg.Worker.ContextName, worker), withBuildTarget(cfg.Target.Container), withPlatformPtr(cfg.Worker.Platform))
		res := solveT(ctx, t, client, sr)
		_, err := res.SingleRef()
		assert.NilError(t, err)

		// The shared newest-within-bounds assertion above applies to every
		// distro. These additional cases exercise the Debian build resolver.
		if !debRepo {
			return
		}

		const middleName = "dalec-test-bounded-middle"
		middle := &dalec.Spec{
			Name:        middleName,
			Version:     "1",
			Revision:    "1",
			Description: "A transitive upper bound on the versioned dependency",
			License:     "MIT",
			Dependencies: &dalec.PackageDependencies{
				Runtime: map[string]dalec.PackageConstraints{
					pkgName: {Version: []string{"<= " + cfg.Target.FormatDepEqual("1.1.6", "1")}},
				},
				// Package targets also validate runtime installation. Make the
				// fixture repository available in that separate environment.
				ExtraRepos: []dalec.PackageRepositoryConfig{{
					Envs: []string{"install"},
					Config: map[string]dalec.Source{"bounded.list": {
						Inline: &dalec.SourceInline{File: &dalec.SourceInlineFile{
							Contents: "deb [trusted=yes] copy:" + repoPath + "/ /\n",
						}},
					}},
					Data: []dalec.SourceMount{{
						Dest: repoPath,
						Spec: dalec.Source{Context: &dalec.SourceContext{Name: "bounded-fixture-worker"}, Path: repoPath},
					}},
				}},
			},
		}

		middlePkg := reqToState(ctx, client, newSolveRequest(withSpec(ctx, t, middle), withBuildTarget(cfg.Target.Package), withBuildContext(ctx, t, "bounded-fixture-worker", worker)), t)
		worker = worker.With(cfg.Worker.CreateRepo(llb.Merge(append(pkgs, middlePkg), pg), filepath.Join("/opt/repo", createRepoSuffix())))

		for _, tc := range []struct {
			name       string
			installed  string
			want       string
			upper      string
			transitive bool
			unsat      bool
		}{
			{name: "transitive upper bound", want: "1.1.6", transitive: true},
			{name: "apt success retains satisfying installed", installed: "1.1.1", want: "1.1.1"},
			{name: "downgrade excluded installed", installed: "1.3.0", want: "1.1.9"},
			{name: "already feasible newest", want: "1.3.0", upper: "< 1.4.0"},
			{name: "apt success with older installed and wider bounds", installed: "1.1.1", want: "1.1.1", upper: "< 1.4.0"},
			{name: "unsatisfiable", unsat: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// No parallelism here: this callback owns the gateway client.
				caseWorker := worker
				if tc.installed != "" {
					caseWorker = caseWorker.Run(
						llb.Args([]string{"sh", "-ec", `apt-get update; apt-get install -y "$1"; test "$(dalec-test-version)" = "version: $2"`, "install-fixture",
							pkgName + "=" + cfg.Target.FormatDepEqual(tc.installed, "1"), tc.installed}),
						pg,
					).Root()
				}

				upper := tc.upper
				if upper == "" {
					upper = "< 1.2.0"
				}

				caseSpec := *spec
				caseSpec.Dependencies = &dalec.PackageDependencies{
					Build: map[string]dalec.PackageConstraints{
						pkgName: {Version: []string{">= 1.1.1", upper}},
					},
				}
				if tc.transitive || tc.unsat {
					caseSpec.Dependencies.Build[middleName] = dalec.PackageConstraints{}
				}
				if tc.unsat {
					caseSpec.Dependencies.Build[pkgName] = dalec.PackageConstraints{Version: []string{">= 1.1.9", upper}}
				}

				caseSpec.Build = dalec.ArtifactBuild{Steps: []dalec.BuildStep{{
					Command: fmt.Sprintf(`set -x; [ "$(dalec-test-version)" = "version: %s" ]`, tc.want),
				}}}

				req := newSolveRequest(withSpec(ctx, t, &caseSpec), withBuildContext(ctx, t, cfg.Worker.ContextName, caseWorker), withBuildTarget(cfg.Target.Container), withPlatformPtr(cfg.Worker.Platform))
				if tc.unsat {
					req.Evaluate = true
					_, err := client.Solve(ctx, req)
					assert.ErrorContains(t, err, "install-with-constraints.sh")
					assert.ErrorContains(t, err, "exit code: 1")
					return
				}

				result := solveT(ctx, t, client, req)
				_, err := result.SingleRef()
				assert.NilError(t, err)
			})
		}
	})
}

func testLinuxLibArtirfacts(ctx context.Context, t *testing.T, cfg testLinuxConfig) {
	t.Run("file", func(t *testing.T) {
		t.Parallel()

		ctx := startTestSpan(ctx, t)

		libDir := "/usr/lib"
		if cfg.Libdir != "" {
			libDir = cfg.Libdir
		}

		spec := &dalec.Spec{
			Name:        "test-library-files",
			Version:     "0.0.1",
			Revision:    "42",
			Description: "Testing library files",
			License:     "MIT",
			Sources: map[string]dalec.Source{
				"src": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"lib1": {Contents: "this is lib1"},
								"lib2": {Contents: "this is lib2"},
							},
						},
					},
				},
			},
			Artifacts: dalec.Artifacts{
				Libs: map[string]dalec.ArtifactConfig{
					"src/lib1": {},
					"src/lib2": {},
				},
			},
			Tests: []*dalec.TestSpec{
				{
					Name: "Check that lib files exist under package dir",
					Files: map[string]dalec.FileCheckOutput{
						filepath.Join(libDir, "lib1"): {CheckOutput: dalec.CheckOutput{
							Equals: "this is lib1",
						}},
						filepath.Join(libDir, "lib2"): {CheckOutput: dalec.CheckOutput{
							Equals: "this is lib2",
						}},
					},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
			sr := newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(cfg.Target.Package))
			res := solveT(ctx, t, gwc, sr)
			_, err := res.SingleRef()
			assert.NilError(t, err)
		})
	})

	t.Run("dir", func(t *testing.T) {
		t.Parallel()

		ctx := startTestSpan(ctx, t)
		libDir := "/usr/lib"
		if cfg.Libdir != "" {
			libDir = cfg.Libdir
		}

		spec := &dalec.Spec{
			Name:        "test-library-files",
			Version:     "0.0.1",
			Revision:    "42",
			Description: "Testing library files",
			License:     "MIT",
			Sources: map[string]dalec.Source{
				"src": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"lib1": {Contents: "this is lib1"},
								"lib2": {Contents: "this is lib2"},
							},
						},
					},
				},
			},
			Artifacts: dalec.Artifacts{
				Libs: map[string]dalec.ArtifactConfig{
					"src/*": {},
				},
			},
			Tests: []*dalec.TestSpec{
				{
					Name: "Check that lib files exist under package dir",
					Files: map[string]dalec.FileCheckOutput{
						filepath.Join(libDir, "lib1"): {CheckOutput: dalec.CheckOutput{
							Equals: "this is lib1",
						}},
						filepath.Join(libDir, "lib2"): {CheckOutput: dalec.CheckOutput{
							Equals: "this is lib2",
						}},
					},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
			sr := newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(cfg.Target.Package))
			res := solveT(ctx, t, gwc, sr)
			_, err := res.SingleRef()
			assert.NilError(t, err)
		})
	})

	t.Run("mixed", func(t *testing.T) {
		t.Parallel()

		ctx := startTestSpan(ctx, t)

		libDir := "/usr/lib"
		if cfg.Libdir != "" {
			libDir = cfg.Libdir
		}

		spec := &dalec.Spec{
			Name:        "test-library-files",
			Version:     "0.0.1",
			Revision:    "42",
			Description: "Testing library files",
			License:     "MIT",
			Sources: map[string]dalec.Source{
				"src": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"lib1": {Contents: "this is lib1"},
								"lib2": {Contents: "this is lib2"},
							},
						},
					},
				},
				"lib3": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents: "this is lib3",
						},
					},
				},
			},
			Artifacts: dalec.Artifacts{
				Libs: map[string]dalec.ArtifactConfig{
					"src/*": {},
					"lib3":  {},
				},
			},
			Tests: []*dalec.TestSpec{
				{
					Name: "Check that lib files exist under package dir",
					Files: map[string]dalec.FileCheckOutput{
						filepath.Join(libDir, "lib1"): {CheckOutput: dalec.CheckOutput{
							Equals: "this is lib1",
						}},
						filepath.Join(libDir, "lib2"): {CheckOutput: dalec.CheckOutput{
							Equals: "this is lib2",
						}},
						filepath.Join(libDir, "lib3"): {CheckOutput: dalec.CheckOutput{
							Equals: "this is lib3",
						}},
					},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
			sr := newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(cfg.Target.Package))
			res := solveT(ctx, t, gwc, sr)
			_, err := res.SingleRef()
			assert.NilError(t, err)
		})
	})
}

func testLinuxSymlinkArtifacts(ctx context.Context, t *testing.T, cfg testLinuxConfig) {
	spec := &dalec.Spec{
		Name:        "test-symlinks",
		Version:     "0.0.1",
		Revision:    "42",
		Description: "Testing symlinks",
		License:     "MIT",

		Dependencies: &dalec.PackageDependencies{
			Runtime: map[string]dalec.PackageConstraints{
				"bash": {},
			},
		},

		Artifacts: dalec.Artifacts{
			Links: []dalec.ArtifactSymlinkConfig{
				{
					Source: "/bin/sh",
					Dest:   "/bin/dalecsh",
				},
			},
		},
		Tests: []*dalec.TestSpec{
			{
				Name: "Test symlink works",
				Steps: []dalec.TestStep{
					{
						Command: "/bin/dalecsh -c 'echo -n hello world'",
						Stdout:  dalec.CheckOutput{Equals: "hello world"},
					},
				},
			},
		},
	}

	testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
		sr := newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(cfg.Target.Package))
		res := solveT(ctx, t, client, sr)
		_, err := res.SingleRef()
		assert.NilError(t, err)
	})
}

func testImageConfig(ctx context.Context, t *testing.T, target string, opts ...srOpt) {
	t.Run("source_labels", func(t *testing.T) {
		testImageSourceLabels(ctx, t, target, opts...)
	})

	spec := &dalec.Spec{
		Name:        "test-image-config",
		Version:     "0.0.1",
		Revision:    "42",
		Description: "Test to make sure image configs are copied over",
		License:     "MIT",
		Image: &dalec.ImageConfig{
			Entrypoint: "some-entrypoint",
			Cmd:        "some-cmd",
			Env: []string{
				"ENV1=VAL1",
				"ENV2=VAL2",
			},
			Labels: map[string]string{
				"label.1": "value1",
				"label.2": "value2",
			},
			Volumes: map[string]struct{}{
				"/some/volume": {},
			},
			WorkingDir: "/some/work/dir",
			StopSignal: "SOME-SIG",
			User:       "some-user",
		},
	}

	envToMap := func(envs []string) map[string]string {
		out := make(map[string]string, len(envs))
		for _, env := range envs {
			k, v, _ := strings.Cut(env, "=")
			out[k] = v
		}
		return out
	}

	testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
		opts = append(opts, withSpec(ctx, t, spec))
		opts = append(opts, withBuildTarget(target))
		sr := newSolveRequest(opts...)
		res := solveT(ctx, t, gwc, sr)

		dt, ok := res.Metadata[exptypes.ExporterImageConfigKey]
		assert.Assert(t, ok, "missing image config in result metadata")

		var img dalec.DockerImageSpec
		err := json.Unmarshal(dt, &img)
		assert.NilError(t, err)

		assert.Check(t, cmp.Equal(strings.Join(img.Config.Entrypoint, " "), spec.Image.Entrypoint))
		assert.Check(t, cmp.Equal(strings.Join(img.Config.Cmd, " "), spec.Image.Cmd))

		// Envs are merged together with the base image
		// So we need to validate that the values we've set are what we expect
		// Often there will be at least one other env for `PATH` we won't check
		expectEnv := envToMap(spec.Image.Env)
		actualEnv := envToMap(img.Config.Env)
		for k, v := range expectEnv {
			assert.Check(t, cmp.Equal(actualEnv[k], v))
		}

		// Labels are merged with the base image
		// So we need to check that the labels we've set are added
		for k, v := range spec.Image.Labels {
			assert.Check(t, cmp.Equal(v, img.Config.Labels[k]))
		}

		// Volumes are merged with the base image
		// So we need to check that the volumes we've set are added
		for k := range spec.Image.Volumes {
			_, ok := img.Config.Volumes[k]
			assert.Check(t, ok, k)
		}

		assert.Check(t, cmp.Equal(img.Config.WorkingDir, spec.Image.WorkingDir))
		assert.Check(t, cmp.Equal(img.Config.StopSignal, spec.Image.StopSignal))
		assert.Check(t, cmp.Equal(img.Config.User, spec.Image.User))
	})
}

func testImageSourceLabels(ctx context.Context, t *testing.T, target string, opts ...srOpt) {
	const upstream = "https://github.com/coredns/coredns"
	depsOnly := strings.HasSuffix(target, "/depsonly")
	var inferred map[string]string
	if !depsOnly {
		inferred = map[string]string{ocispecs.AnnotationSource: upstream + ".git"}
	}
	for _, tc := range []struct {
		name     string
		input    string
		buildArg bool
		invalid  bool
		global   *dalec.ImageConfig
		target   *dalec.ImageConfig
		copies   int
		want     map[string]string
	}{
		{name: "disabled_by_default", copies: 1},
		{name: "explicitly_disabled", input: "false", copies: 1},
		{name: "build_arg_cannot_enable", input: "true", buildArg: true, copies: 1},
		{name: "invalid_input", input: "yes", invalid: true},
		{name: "single_git_source_without_image", input: "true", copies: 1, want: inferred},
		{
			name: "global_override", input: "true", copies: 1,
			global: &dalec.ImageConfig{Labels: map[string]string{ocispecs.AnnotationSource: "https://example.com/global"}},
			want:   map[string]string{ocispecs.AnnotationSource: "https://example.com/global"},
		},
		{
			name: "target_override", input: "true", copies: 1,
			global: &dalec.ImageConfig{Labels: map[string]string{ocispecs.AnnotationSource: "https://example.com/global"}},
			target: &dalec.ImageConfig{Labels: map[string]string{ocispecs.AnnotationSource: "https://example.com/target"}},
			want:   map[string]string{ocispecs.AnnotationSource: "https://example.com/target"},
		},
		{
			name: "target_opt_out", input: "true", copies: 1,
			global: &dalec.ImageConfig{Labels: map[string]string{ocispecs.AnnotationSource: upstream}},
			target: &dalec.ImageConfig{Labels: map[string]string{ocispecs.AnnotationSource: ""}},
			want:   map[string]string{ocispecs.AnnotationSource: ""},
		},
		{
			name: "legacy_override", input: "true", copies: 1,
			global: &dalec.ImageConfig{Labels: map[string]string{"org.label-schema.vcs-url": "https://example.com/global"}},
			target: &dalec.ImageConfig{Labels: map[string]string{"org.label-schema.vcs-url": "https://example.com/target"}},
			want:   map[string]string{"org.label-schema.vcs-url": "https://example.com/target"},
		},
		{
			name: "legacy_opt_out", input: "true", copies: 1,
			global: &dalec.ImageConfig{Labels: map[string]string{"org.label-schema.vcs-url": "https://example.com/global"}},
			target: &dalec.ImageConfig{Labels: map[string]string{"org.label-schema.vcs-url": ""}},
			want:   map[string]string{"org.label-schema.vcs-url": ""},
		},
		{
			name: "explicit_revisions", input: "true", copies: 1,
			global: &dalec.ImageConfig{Labels: map[string]string{
				ocispecs.AnnotationSource:   "https://example.com/explicit",
				ocispecs.AnnotationRevision: "explicit-commit",
				"org.label-schema.vcs-ref":  "explicit-ref",
			}},
			want: map[string]string{
				ocispecs.AnnotationSource:   "https://example.com/explicit",
				ocispecs.AnnotationRevision: "explicit-commit",
				"org.label-schema.vcs-ref":  "explicit-ref",
			},
		},
		{name: "ambiguous", input: "true", copies: 2},
		{name: "no_git_source", input: "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := &dalec.Spec{
				Name: "test-image-source", Version: "1.12.0", Revision: "1", License: "Apache-2.0",
				Description: "Image source metadata", Image: tc.global,
				Args:    map[string]string{"UPSTREAM": "https://example.com/must-be-substituted"},
				Sources: make(map[string]dalec.Source),
			}
			if tc.buildArg {
				spec.Args[frontend.KeyImageSourceLabel] = "false"
			}
			for i := range tc.copies {
				spec.Sources[fmt.Sprintf("source%d", i)] = dalec.Source{
					Git: &dalec.SourceGit{URL: "${UPSTREAM}.git", Commit: "v1.12.0"},
				}
			}
			if depsOnly {
				spec.Dependencies = &dalec.PackageDependencies{
					Runtime: map[string]dalec.PackageConstraints{"curl": {}},
				}
			}
			if tc.target != nil {
				key, _, _ := strings.Cut(target, "/")
				spec.Targets = map[string]dalec.Target{key: {Image: tc.target}}
			}
			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				sr := newSolveRequest(append(slices.Clone(opts),
					withSpec(ctx, t, spec), withBuildTarget(target), withBuildArg("UPSTREAM", upstream))...)
				if tc.input != "" {
					key := frontend.KeyImageSourceLabel
					if tc.buildArg {
						key = "build-arg:" + key
					}
					sr.FrontendOpt[key] = tc.input
				}
				if tc.invalid {
					_, err := gwc.Solve(ctx, sr)
					assert.ErrorContains(t, err, "invalid "+frontend.KeyImageSourceLabel)
					return
				}
				res := solveT(ctx, t, gwc, sr)
				data, ok := res.Metadata[exptypes.ExporterImageConfigKey]
				assert.Assert(t, ok, "missing image config")
				var img dalec.DockerImageSpec
				assert.NilError(t, json.Unmarshal(data, &img))
				for _, key := range []string{ocispecs.AnnotationSource, ocispecs.AnnotationRevision, "org.label-schema.vcs-url", "org.label-schema.vcs-ref"} {
					value, present := img.Config.Labels[key]
					want, wantPresent := tc.want[key]
					assert.Check(t, cmp.Equal(value, want), "label %q", key)
					assert.Check(t, cmp.Equal(present, wantPresent), "label %q presence", key)
				}
			})
		})
	}
}

func testLinuxPackageTestsFail(ctx context.Context, t *testing.T, cfg testLinuxConfig) {
	// The test runner wires the "evaluate for validation only" dependency
	// differently depending on whether the buildkit daemon supports the
	// PassthroughOp. Exercise both code paths: the default (PassthroughOp when
	// the daemon supports it) and the legacy fallback forced via
	// DALEC_DISABLE_PASSTHROUGH.
	for _, mode := range []struct {
		name string
		opts []srOpt
	}{
		{name: "passthrough"},
		{name: "passthrough disabled", opts: []srOpt{withBuildArg("DALEC_DISABLE_PASSTHROUGH", "1")}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			testLinuxPackageTestsFailMode(ctx, t, cfg, mode.opts...)
		})
	}
}

func testLinuxPackageTestsFailMode(ctx context.Context, t *testing.T, cfg testLinuxConfig, modeOpts ...srOpt) {
	t.Run("negative test", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)

		newSpec := func() *dalec.Spec {
			return &dalec.Spec{
				Name:        "test-package-tests",
				Version:     "0.0.1",
				Revision:    "42",
				Description: "Testing package tests",
				License:     "MIT",
				Dependencies: &dalec.PackageDependencies{
					Test: map[string]dalec.PackageConstraints{"bash": {}},
				},
				Image: &dalec.ImageConfig{
					Post: &dalec.PostInstall{
						Symlinks: map[string]dalec.SymlinkTarget{
							"/usr/bin/a-thing-for-symlinking": {Paths: []string{"/some_symlink1"}},
						},
					},
				},
				Build: dalec.ArtifactBuild{
					Steps: []dalec.BuildStep{
						{
							Command: "touch a-thing-for-symlinking",
						},
					},
				},
				Artifacts: dalec.Artifacts{
					Binaries: map[string]dalec.ArtifactConfig{
						"a-thing-for-symlinking": {},
					},
					Links: []dalec.ArtifactSymlinkConfig{
						{
							Source: "/usr/bin/a-thing-for-symlinking",
							Dest:   "/some_symlink2",
						},
						{
							Source: "/not-a-real-path3",
							Dest:   "/some_symlink3",
						},
						{
							Source: "/not-a-real-path4",
							Dest:   "/some_symlink4",
						},
					},
				},
			}
		}

		type testCase struct {
			err          error
			test         *dalec.TestSpec
			isBuildError bool
		}

		// Because buildkit solves are fail-fast (the build is cancelled on the first failure), the only way to deterministically test
		// multiple failure cases is to have separate builds for each expected failure.
		expectedErrs := []testCase{
			{
				err: (&dalec.CheckOutputError{Path: "/non-existing-file", Kind: dalec.CheckFileNotExistsKind, Expected: "exists=true", Actual: "exists=false"}),
				test: &dalec.TestSpec{
					Name: "Test that non-existing file with no options fails the build",
					Files: map[string]dalec.FileCheckOutput{
						"/non-existing-file": {},
					},
				},
			},
			{
				err: (&dalec.CheckOutputError{Path: "/", Kind: dalec.CheckFilePermissionsKind, Expected: "-rw-r--r--", Actual: "-rwxr-xr-x"}),
				test: &dalec.TestSpec{
					Name: "Test that permissions check fails the build",
					Files: map[string]dalec.FileCheckOutput{
						"/": {Permissions: 0o644, IsDir: true},
					},
				},
			},
			{
				err: (&dalec.CheckOutputError{Path: "/", Kind: dalec.CheckFileIsDirKind, Expected: "is_dir=false", Actual: "is_dir=true"}),
				test: &dalec.TestSpec{
					Name: "Test that dir check fails the build",
					Files: map[string]dalec.FileCheckOutput{
						"/": {IsDir: false},
					},
				},
			},
			{
				err: (&dalec.CheckOutputError{Path: "/some_symlink1", Kind: dalec.CheckFileLinkTargetPathKind, Expected: "/not-a-real-path1", Actual: "/usr/bin/a-thing-for-symlinking"}),
				test: &dalec.TestSpec{
					Name: "Test that image post symlink target check fails the build",
					Files: map[string]dalec.FileCheckOutput{
						"/some_symlink1": {
							LinkTarget: "/not-a-real-path1",
						},
					},
				},
			},
			{
				err: (&dalec.CheckOutputError{Path: "/some_symlink2", Kind: dalec.CheckFileLinkTargetPathKind, Expected: "/not-a-real-path2", Actual: "/usr/bin/a-thing-for-symlinking"}),
				test: &dalec.TestSpec{
					Name: "Test that artifact symlink target check fails the build",
					Files: map[string]dalec.FileCheckOutput{
						"/some_symlink2": {
							LinkTarget: "/not-a-real-path2",
						},
					},
				},
			},
			{
				err: (&dalec.CheckOutputError{Path: "/some_symlink3", Kind: dalec.CheckFileNotExistsKind, Expected: "exists=true", Actual: "exists=false"}),
				test: &dalec.TestSpec{
					Name: "Test that artifact symlink to non-existing file check fails the build",
					Files: map[string]dalec.FileCheckOutput{
						"/some_symlink3": {},
					},
				},
			},
			{
				err: (&dalec.CheckOutputError{Path: "/some_symlink4", Kind: dalec.CheckFileLinkTargetPathKind, Expected: "/incorrect-target", Actual: "/not-a-real-path4"}),
				test: &dalec.TestSpec{
					Name: "Test that artifact symlink nofollow link target check fails the build",
					Files: map[string]dalec.FileCheckOutput{
						"/some_symlink4": {
							NoFollow:   true,
							LinkTarget: "/incorrect-target",
						},
					},
				},
			},
			{
				err:          &moby_buildkit_v1_frontend.ExitError{ExitCode: 42, Err: fmt.Errorf("step did not complete successfully")},
				isBuildError: true,
				test: &dalec.TestSpec{
					Name: "Test that command exit code check fails the build",
					Steps: []dalec.TestStep{
						{Command: "/bin/sh -ec 'exit 42'"},
					},
				},
			},
			{
				err: (&dalec.CheckOutputError{Path: "stdout", Kind: dalec.CheckOutputEqualsKind, Expected: "stdout not hello", Actual: "hello\n"}),
				test: &dalec.TestSpec{
					Name: "Test that stdout check fails the build",
					Steps: []dalec.TestStep{
						{
							Command: "/bin/sh -ec 'echo hello'",
							Stdout: dalec.CheckOutput{
								Equals: "stdout not hello",
							},
						},
					},
				},
			},
			{
				err: (&dalec.CheckOutputError{Path: "stderr", Kind: dalec.CheckOutputEqualsKind, Expected: "stderr not hello", Actual: "hello\n"}),
				test: &dalec.TestSpec{
					Name: "Test that stderr check fails the build",
					Steps: []dalec.TestStep{
						{
							Command: "/bin/sh -ec 'echo hello >&2'",
							Stderr: dalec.CheckOutput{
								Equals: "stderr not hello",
							},
						},
					},
				},
			},
		}

		newLogFile := func(t *testing.T) *os.File {
			t.Helper()
			dir := t.TempDir()
			f, err := os.OpenFile(filepath.Join(dir, "solve-status-log.txt"), os.O_CREATE|os.O_RDWR, 0o644)
			assert.NilError(t, err)
			t.Cleanup(func() { f.Close() })

			return f
		}

		runTest := func(target string) func(t *testing.T) {
			return func(t *testing.T) {
				t.Parallel()
				ctx := startTestSpan(ctx, t)

				for _, tc := range expectedErrs {
					t.Run(tc.test.Name, func(t *testing.T) {
						t.Parallel()
						ctx := startTestSpan(ctx, t)

						f := newLogFile(t)

						var size int
						solveStatusFn := testenv.WithSolveStatusFn(func(status *client.SolveStatus) {
							if status == nil {
								return
							}

							for _, v := range status.Logs {
								if _, err := f.Write(v.Data); err != nil {
									t.Error(err)
								}
								size += len(v.Data)
							}
						})

						spec := newSpec()
						spec.Tests = []*dalec.TestSpec{tc.test}

						testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
							srOpts := []srOpt{withSpec(ctx, t, spec), withBuildTarget(target), withIgnoreCache(frontend.IgnoreCacheTestsKey)}
							srOpts = append(srOpts, modeOpts...)
							sr := newSolveRequest(srOpts...)
							_, err := client.Solve(ctx, sr)
							assert.Assert(t, err != nil)

							t.Logf("Build Error: %+v", stack.Formatter(err))

							var exErr *moby_buildkit_v1_frontend.ExitError
							assert.Assert(t, errors.As(err, &exErr), "expected exit error, got: %+v", stack.Formatter(err))

							if !tc.isBuildError {
								// the error we are looking for is in the build logs, not the exit error
								return
							}

							assert.Equal(t, exErr.ExitCode, tc.err.(*moby_buildkit_v1_frontend.ExitError).ExitCode)
						}, solveStatusFn)

						if tc.isBuildError {
							return
						}

						_, err := f.Seek(0, io.SeekStart)
						assert.NilError(t, err)

						dt, err := io.ReadAll(f)
						assert.NilError(t, err)

						if !bytes.Contains(dt, []byte(tc.err.Error())) {
							t.Errorf("expected error not found in logs")
							t.Logf("Expected error:\n\t%v", tc.err)
						}
					})
				}
			}
		}

		t.Run(path.Base(cfg.Target.Package), runTest(cfg.Target.Package))
		t.Run(path.Base(cfg.Target.Container), runTest(cfg.Target.Container))
	})

	t.Run("positive test", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(baseCtx, t)

		equalCheck := func(v string) dalec.CheckOutput {
			return dalec.CheckOutput{Equals: v}
		}

		spec := &dalec.Spec{
			Name:        "test-package-tests",
			Version:     "0.0.1",
			Revision:    "42",
			Description: "Testing package tests",
			License:     "MIT",
			Sources: map[string]dalec.Source{
				"test-file": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents: "hello world",
						},
					},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Test: map[string]dalec.PackageConstraints{"bash": {}, "grep": {}},
			},
			Image: &dalec.ImageConfig{
				Post: &dalec.PostInstall{
					Symlinks: map[string]dalec.SymlinkTarget{
						"/usr/share/test-file": {Paths: []string{"/some_symlink1"}},
					},
				},
			},
			Artifacts: dalec.Artifacts{
				DataDirs: map[string]dalec.ArtifactConfig{
					"test-file": {},
				},
				Links: []dalec.ArtifactSymlinkConfig{
					{
						Source: "/usr/share/test-file",
						Dest:   "/some_symlink2",
					},
					{
						Source: "/not-a-real-file",
						Dest:   "/some_symlink3",
					},
				},
			},
			Tests: []*dalec.TestSpec{
				{
					Name: "Test that tests fail the build",
					Files: map[string]dalec.FileCheckOutput{
						"/usr/share/test-file": {},
						// Make sure dir permissions are checked correctly.
						"/usr/share":     {IsDir: true, Permissions: 0o755},
						"/some_symlink1": {LinkTarget: "/usr/share/test-file"},
						"/some_symlink2": {LinkTarget: "/usr/share/test-file"},
						"/some_symlink3": {LinkTarget: "/not-a-real-file", NoFollow: true},
					},
				},
				{
					Name: "Test multiple commands with no fs changes",
					Steps: []dalec.TestStep{
						{Command: "/bin/sh -ec 'echo command one'"},
						{Command: "/bin/sh -ec 'echo command two'"},
						{Command: "/bin/sh -ec 'echo command three'"},
						{Command: "/bin/sh -ec 'echo command four'"},
					},
				},
				{
					Name: "Test multiple commands with stdio checks",
					Steps: []dalec.TestStep{
						{Command: "/bin/sh -ec 'echo command one'", Stdout: equalCheck("command one\n")},
						{Command: "/bin/sh -ec 'echo command two'"},
						{Command: "/bin/sh -ec 'echo command three'", Stdout: equalCheck("command three\n")},
						{Command: "/bin/sh -ec 'echo command four'"},
					},
				},
				{
					Name: "Test that test mounts work",
					Files: map[string]dalec.FileCheckOutput{
						"/tmp/step0": {},
						"/tmp/step1": {},
						"/tmp/step2": {},
						"/tmp/step3": {},
						"/tmp/step4": {},
					},
					Steps: []dalec.TestStep{
						{
							Command: "/bin/sh -ec 'test -f /mount0 > /tmp/step0'",
						},
						{
							Command: "/bin/sh -ec 'test -d /mount1 > /tmp/step1'",
						},
						{
							Command: `/bin/sh -ec 'grep "some file" /mount1/some_file > /tmp/step2'`,
						},
						{
							Command: "/bin/sh -ec 'test -f /mount2 > /tmp/step3'",
						},
						{
							Command: `/bin/sh -ec 'grep "some other file" /mount2 > /tmp/step4'`,
						},
					},
					Mounts: []dalec.SourceMount{
						{
							Dest: "/mount0",
							Spec: dalec.Source{
								Inline: &dalec.SourceInline{
									File: &dalec.SourceInlineFile{
										Contents: "mount0",
									},
								},
							},
						},
						{
							Dest: "/mount1",
							Spec: dalec.Source{
								Inline: &dalec.SourceInline{
									Dir: &dalec.SourceInlineDir{
										Files: map[string]*dalec.SourceInlineFile{
											"some_file": {
												Contents: "some file",
											},
										},
									},
								},
							},
						},
						{
							Dest: "/mount2",
							Spec: dalec.Source{
								Path: "another_file",
								Inline: &dalec.SourceInline{
									Dir: &dalec.SourceInlineDir{
										Files: map[string]*dalec.SourceInlineFile{
											"another_file": {
												Contents: "some other file",
											},
										},
									},
								},
							},
						},
					},
				},
			},
		}

		t.Run(path.Base(cfg.Target.Package), func(t *testing.T) {
			t.Parallel()
			ctx = startTestSpan(baseCtx, t)
			testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
				srOpts := []srOpt{withSpec(ctx, t, spec), withBuildTarget(cfg.Target.Package), withIgnoreCache(frontend.IgnoreCacheTestsKey)}
				srOpts = append(srOpts, modeOpts...)
				sr := newSolveRequest(srOpts...)
				res := solveT(ctx, t, client, sr)
				_, err := res.SingleRef()
				assert.NilError(t, err)
			})
		})

		t.Run(path.Base(cfg.Target.Container), func(t *testing.T) {
			t.Parallel()
			ctx := startTestSpan(baseCtx, t)
			testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
				srOpts := []srOpt{withSpec(ctx, t, spec), withBuildTarget(cfg.Target.Container), withIgnoreCache(frontend.IgnoreCacheTestsKey)}
				srOpts = append(srOpts, modeOpts...)
				sr := newSolveRequest(srOpts...)
				res := solveT(ctx, t, client, sr)
				_, err := res.SingleRef()
				assert.NilError(t, err)
			})
		})
	})
}

func testUserAndGroupCreation(ctx context.Context, t *testing.T, testCfg targetConfig) {
	spec := newSimpleSpec()

	spec.Artifacts.Groups = []dalec.AddGroupConfig{
		{Name: "testgroup"},
	}
	spec.Artifacts.Users = []dalec.AddUserConfig{
		{Name: "testuser"},
	}

	spec.Tests = []*dalec.TestSpec{
		{
			Files: map[string]dalec.FileCheckOutput{
				"/etc/group": {
					CheckOutput: dalec.CheckOutput{
						Contains: []string{
							"testgroup:x:",
							"testuser:x:",
						},
					},
				},
				"/etc/passwd": {
					CheckOutput: dalec.CheckOutput{
						Contains: []string{"testuser:x:"},
					},
				},
			},
		},
	}

	testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
		sr := newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(testCfg.Package))
		res := solveT(ctx, t, client, sr)
		_, err := res.SingleRef()
		assert.NilError(t, err)
	})
}

func testDalecTargetArg(ctx context.Context, t *testing.T, testCfg targetConfig) {
	t.Parallel()
	ctx = startTestSpan(ctx, t)

	spec := newSimpleSpec()
	if spec.Args == nil {
		spec.Args = make(map[string]string)
	}
	spec.Args["DALEC_TARGET"] = ""
	if spec.Build.Env == nil {
		spec.Build.Env = make(map[string]string)
	}
	spec.Build.Env["DALEC_TARGET"] = "$DALEC_TARGET"

	expect, _, _ := strings.Cut(testCfg.Package, "/")
	spec.Build.Steps = []dalec.BuildStep{
		{Command: fmt.Sprintf("[ \"$DALEC_TARGET\" = %q ]", expect)},
	}

	testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
		solveT(ctx, t, client, newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(testCfg.Package)))
	})
}

func testMixGlobalTargetDependencies(ctx context.Context, t *testing.T, cfg testLinuxConfig) {
	t.Run("global target dependencies", func(t *testing.T) {
		distro := strings.Split(cfg.Target.Package, "/")[0]
		spec := newSimpleSpec()
		spec.Dependencies = &dalec.PackageDependencies{
			Runtime: map[string]dalec.PackageConstraints{
				"curl": {},
			},
		}

		spec.Targets = map[string]dalec.Target{
			distro: {
				Dependencies: &dalec.PackageDependencies{
					Build: map[string]dalec.PackageConstraints{
						"golang": {},
					},
				},
			},
		}

		// Spec had target specific build dependency of golang,
		// but the global runtime dependency of curl should still be installed
		spec.Tests = []*dalec.TestSpec{
			{
				Name: "Check that dependencies are installed",
				Files: map[string]dalec.FileCheckOutput{
					"/usr/bin/curl": {
						Permissions: 0o755,
					},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			solveT(ctx, t, client, newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(cfg.Target.Package)))
		})
	})
}

func testDisableStrip(ctx context.Context, t *testing.T, cfg testLinuxConfig) {
	newSpec := func() *dalec.Spec {
		spec := newSimpleSpec()

		spec.Sources = map[string]dalec.Source{
			"src": {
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
		}

		spec.Dependencies = &dalec.PackageDependencies{
			Build: map[string]dalec.PackageConstraints{
				cfg.GetPackage("golang"): {},
			},
			Test: map[string]dalec.PackageConstraints{
				"bash":      {},
				"coreutils": {},
				"binutils":  {},
			},
		}
		spec.Artifacts = dalec.Artifacts{
			Binaries: map[string]dalec.ArtifactConfig{
				"the-executable": {},
			},
		}

		spec.Build.Steps = []dalec.BuildStep{
			{
				Command: "cd src; go build -o ../the-executable main.go",
			},
		}

		return spec
	}

	t.Run("strip enabled", func(t *testing.T) {
		// Make sure that we get a build failure when strip is enabled
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			spec := newSpec()

			spec.Tests = append(spec.Tests, &dalec.TestSpec{
				Name: "Check that binary IS stripped",
				Steps: []dalec.TestStep{
					{
						// dalec test assertions can't handle negative checks directly,
						// so we use exit code 42 to indicate presence of debug info and fail the test
						Command: `/bin/bash -eo pipefail -c "grep -q '\.debug_info' < <(readelf -S /usr/bin/the-executable) && exit 42 || exit 0"`,
					},
				},
			})

			req := newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(cfg.Target.Package))
			solveT(ctx, t, client, req)
		})
	})

	t.Run("strip disabled", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			spec := newSpec()

			spec.Artifacts.DisableStrip = true

			spec.Tests = append(spec.Tests, &dalec.TestSpec{
				Name: "Check that binary is NOT stripped",
				Steps: []dalec.TestStep{
					{
						Command: `/bin/bash -eo pipefail -c "grep -q '\.debug_info' < <(readelf -S /usr/bin/the-executable)"`,
					},
				},
			})

			req := newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(cfg.Target.Package))
			solveT(ctx, t, client, req)
		})
	})
}

// testTargetPlatform verifies that the frontend selects the correct
// platform-specific worker image for a requested build platform.
//
// A shared multi-platform marker image is built once from the real distro worker
// base image, with a /platform-marker file injected per platform naming that
// platform. Two variants then assert the marker matches the requested build
// platform:
//
//   - "worker context": the worker context is overridden to the marker index.
//     Supplying a worker context short-circuits worker building, so this exercises
//     the named-context / oci-layout resolver and just returns the selected image.
//   - "source policy": no context override; a source policy rewrites the worker
//     base image to the same marker index, so the worker builds via the normal
//     llb.Image path. Cross-arch installs run natively via dnf --forcearch (no
//     QEMU) and the marker file is preserved into the result rootfs.
//
// Both variants run natively without QEMU regardless of the runner's
// architecture.
func testTargetPlatform(ctx context.Context, t *testing.T, cfg testLinuxConfig) {
	ctx = startTestSpan(ctx, t)

	if cfg.Worker.BaseImageRef == "" {
		t.Skip("no worker base image ref configured for this target")
	}

	cases := []ocispecs.Platform{
		{OS: "linux", Architecture: "amd64"},
		{OS: "linux", Architecture: "arm64"},
	}

	storeID, idxDgst, store := buildWorkerMarkerStore(ctx, t, cfg.Worker.BaseImageRef, cases...)

	// "worker context" supplies the marker index as the worker build context.
	// Providing a worker context short-circuits worker building, so the worker
	// target returns the selected image as-is. This exercises the named-context /
	// oci-layout resolver: BuildKit performs platform-specific manifest selection
	// against the index for the requested build platform, and we read the marker
	// from the returned image to confirm the right manifest was chosen. Nothing is
	// executed, so this never needs QEMU.
	t.Run("worker context", func(t *testing.T) {
		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			for _, p := range cases {
				t.Run(platforms.Format(p), func(t *testing.T) {
					sr := newSolveRequest(
						withSpec(ctx, t, nil),
						withBuildTarget(cfg.Target.Worker),
						withPlatform(p),
						withOCILayoutContext(cfg.Worker.ContextName, storeID, idxDgst),
					)
					res := solveT(ctx, t, client, sr)

					dt := readFile(ctx, t, platformMarkerPath, res)
					assert.Equal(t, string(dt), platformMarkerString(p),
						"selected worker image does not match requested platform %s", platforms.Format(p))
				})
			}
		}, testenv.WithOCIStore(storeID, store))
	})

	// "source policy" exercises the default worker-resolution path used by real
	// builds, where the worker is built from the distro base image via llb.Image
	// (no context override). A source policy rewrites that base image to the same
	// marker index, so BuildKit resolves and selects the per-platform manifest the
	// same way it would for any image. Because the worker is actually built, the
	// base must be a functional distro image (hence the real base + injected
	// marker). Cross-arch installs run natively via dnf/apt --forcearch into a
	// foreign-arch root, so the marker file is preserved into the result rootfs and
	// no QEMU is required.
	t.Run("source policy", func(t *testing.T) {
		pol := workerRewriteSourcePolicy(cfg.Worker.BaseImageRef, storeID, idxDgst)
		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			for _, p := range cases {
				t.Run(platforms.Format(p), func(t *testing.T) {
					sr := newSolveRequest(
						withSpec(ctx, t, nil),
						withBuildTarget(cfg.Target.Worker),
						withPlatform(p),
					)
					res := solveT(ctx, t, client, sr)

					dt := readFile(ctx, t, platformMarkerPath, res)
					assert.Equal(t, string(dt), platformMarkerString(p),
						"selected worker image does not match requested platform %s", platforms.Format(p))
				})
			}
		}, testenv.WithOCIStore(storeID, store), testenv.WithSourcePolicy(pol))
	})
}

// extractDebControlFile reads the control member from a .deb, which is a Unix
// ar archive: an 8-byte magic followed by entries, each with a 60-byte header
// and payload padded to a 2-byte boundary.
func extractDebControlFile(t *testing.T, f io.Reader) io.ReadCloser {
	t.Helper()

	const arMagic = "!<arch>\n"
	magic := make([]byte, len(arMagic))
	_, err := io.ReadFull(f, magic)
	assert.NilError(t, err)
	assert.Equal(t, string(magic), arMagic, "not an ar archive")

	for {
		var hdr [60]byte
		if _, err := io.ReadFull(f, hdr[:]); err == io.EOF {
			break
		} else {
			assert.NilError(t, err)
		}

		// Name is bytes 0-16 (GNU ar terminates it with a trailing "/");
		// size is the decimal byte count at bytes 48-58.
		name := strings.TrimRight(strings.TrimRight(string(hdr[0:16]), " "), "/")
		size, err := strconv.ParseInt(strings.TrimSpace(string(hdr[48:58])), 10, 64)
		assert.NilError(t, err)

		if !strings.HasPrefix(name, "control.") {
			// Skip the payload plus its odd-size padding byte.
			_, err := io.CopyN(io.Discard, f, size+size%2)
			assert.NilError(t, err)
			continue
		}

		rdr, err := compression.DecompressStream(io.LimitReader(f, size))
		assert.NilError(t, err)
		return rdr
	}
	return nil
}

type mapEnvGetter map[string]string

func (m mapEnvGetter) Get(key string) (string, bool) {
	v, ok := m[key]
	return v, ok
}

func (m mapEnvGetter) Keys() []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func testPackageProvidesReplaces(ctx context.Context, t *testing.T, cfg testLinuxConfig) {
	ctx = startTestSpan(ctx, t)

	spec := newSimpleSpec()
	spec.Args = map[string]string{
		"SOME_VER": "1.0.0",
	}
	spec.Provides = map[string]dalec.PackageConstraints{
		"other-package1": {},
		"other-package2": {
			Version: []string{"= ${SOME_VER}"},
		},
	}

	spec.Replaces = map[string]dalec.PackageConstraints{
		"other-package1": {},
		"other-package2": {
			Version: []string{"= ${SOME_VER}"},
		},
	}

	envGetter := mapEnvGetter(spec.Args)

	testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
		sr := newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(cfg.Target.Package))
		res := solveT(ctx, t, client, sr)

		ref, err := res.SingleRef()
		assert.NilError(t, err)

		pkgfs := bkfs.FromRef(ctx, ref)

		checkRPM := func(path string) {
			// Check that the package provides are in the rpm
			f, err := pkgfs.Open(path)
			assert.NilError(t, err)
			defer f.Close()

			pkg, err := rpm.Read(f)
			if err != nil {
				assert.NilError(t, err)
			}

			var found int
			lex := shell.NewLex('\\')
			for _, p := range pkg.Provides() {
				if p.Name() == spec.Name || strings.HasPrefix(p.Name(), spec.Name+"(") {
					continue
				}

				compare, ok := spec.Provides[p.Name()]
				assert.Assert(t, ok, p.Name())
				found++

				if len(compare.Version) > 0 {
					v := strings.TrimPrefix(compare.Version[0], "= ")
					res, err := lex.ProcessWordWithMatches(v, envGetter)
					assert.NilError(t, err)
					assert.Equal(t, p.Version(), res.Result, "version mismatch for %s", p.Name())
				}
			}

			found = 0
			for _, r := range pkg.Obsoletes() {
				compare, ok := spec.Provides[r.Name()]
				assert.Assert(t, ok, r.Name())
				found++

				if len(compare.Version) > 0 {
					v := strings.TrimPrefix(compare.Version[0], "= ")
					res, err := lex.ProcessWordWithMatches(v, envGetter)
					assert.NilError(t, err)
					assert.Equal(t, r.Version(), res.Result, "version mismatch for %s", r.Name())
				}
			}
			assert.Equal(t, found, len(spec.Provides), "not all provides found in rpm")
		}

		checkDeb := func(path string) {
			f, err := pkgfs.Open(path)
			assert.NilError(t, err)
			defer f.Close()

			cf := extractDebControlFile(t, f)
			assert.Assert(t, cf != nil, "control file not found in deb")
			defer cf.Close()

			scanner := bufio.NewScanner(cf)

			expect := "other-package1, other-package2 (= 1.0.0)"

			var found int
			for scanner.Scan() {
				txt := scanner.Text()

				key, value, ok := strings.Cut(txt, ": ")
				if !ok {
					continue
				}

				switch key {
				case "Replaces", "Provides":
					found++
					assert.Equal(t, value, expect, key+" mismatch")
				default:
				}

				if found == 2 {
					break
				}
			}
			assert.NilError(t, err)
			assert.Equal(t, found, 2, "missing either provides or replaces in deb")
		}

		var found bool
		err = fs.WalkDir(pkgfs, ".", func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}

			if strings.HasSuffix(path, ".rpm") && !strings.HasSuffix(path, ".src.rpm") {
				checkRPM(path)
				found = true
				return nil
			}
			if strings.HasSuffix(path, ".deb") {
				found = true
				checkDeb(path)
			}
			return nil
		})
		assert.NilError(t, err)
		assert.Assert(t, found, "no rpm or deb found in package")
	})
}

func testDisableAutoRequire(ctx context.Context, t *testing.T, cfg targetConfig) {
	var zlibDep string
	switch {
	case strings.HasSuffix(cfg.Package, "rpm"):
		zlibDep = "zlib-devel"
	case strings.HasSuffix(cfg.Package, "deb"):
		zlibDep = "zlib1g-dev"
	default:
		t.Fatalf("unsupported package type: %s", cfg.Package)
	}

	newSpec := func() *dalec.Spec {
		spec := newSimpleSpec()
		spec.Artifacts = dalec.Artifacts{
			Binaries: map[string]dalec.ArtifactConfig{
				"test": {
					SubPath: "dalec",
				},
			},
		}

		spec.Dependencies = &dalec.PackageDependencies{
			Build: map[string]dalec.PackageConstraints{
				"gcc":   {},
				zlibDep: {},
			},
		}

		spec.Build.Steps = []dalec.BuildStep{
			{
				Command: "gcc -o test main.c -lz",
			},
		}

		spec.Sources = map[string]dalec.Source{
			"main.c": {
				Inline: &dalec.SourceInline{
					File: &dalec.SourceInlineFile{
						Contents: `
#include <zlib.h>
#include <stdio.h>

int main() {
    printf("zlib version: %s\n", zlibVersion());
    return 0;
}
`,
						Permissions: 0o755,
					},
				},
			},
		}
		return spec
	}

	checkRPM := func(ctx context.Context, t *testing.T, spec *dalec.Spec) {
		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			sr := newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(cfg.Package))
			res := solveT(ctx, t, client, sr)

			ref, err := res.SingleRef()
			assert.NilError(t, err)

			pkgfs := bkfs.FromRef(ctx, ref)

			var found bool
			err = fs.WalkDir(pkgfs, ".", func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.IsDir() {
					return nil
				}

				if !strings.HasSuffix(path, ".rpm") {
					return nil
				}

				if strings.HasSuffix(path, ".src.rpm") {
					return nil
				}

				found = true
				f, err := pkgfs.Open(path)
				assert.NilError(t, err)
				defer f.Close()

				pkg, err := rpm.Read(f)
				assert.NilError(t, err)

				var found bool
				for _, r := range pkg.Requires() {
					if strings.Contains(r.Name(), "zlib") || strings.Contains(r.Name(), "libz") {
						found = true
						break
					}
				}

				if spec.Artifacts.DisableAutoRequires {
					assert.Check(t, !found, "auto-requires found %v", pkg.Requires())
				} else {
					assert.Check(t, found, "auto-requires not found %v", pkg.Requires())
				}

				return fs.SkipAll
			})
			assert.NilError(t, err)
			assert.Assert(t, found)
		})
	}

	checkDeb := func(ctx context.Context, t *testing.T, spec *dalec.Spec) {
		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			sr := newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(cfg.Package))
			res := solveT(ctx, t, client, sr)
			ref, err := res.SingleRef()
			assert.NilError(t, err)

			pkgfs := bkfs.FromRef(ctx, ref)

			var found bool
			err = fs.WalkDir(pkgfs, ".", func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.IsDir() {
					return nil
				}

				if !strings.HasSuffix(path, ".deb") {
					return nil
				}
				if strings.Contains(path, "dbg") {
					// skip debug packages
					return nil
				}

				found = true
				f, err := pkgfs.Open(path)
				if err != nil {
					return err
				}
				defer f.Close()

				cf := extractDebControlFile(t, f)
				defer cf.Close()

				buf := bytes.NewBuffer(nil)
				scanner := bufio.NewScanner(io.TeeReader(cf, buf))
				var found bool
				for scanner.Scan() {
					txt := scanner.Text()
					key, value, ok := strings.Cut(txt, ": ")
					if !ok {
						continue
					}
					if key != "Depends" {
						continue
					}

					if strings.Contains(value, "zlib") {
						found = true
						break
					}
				}

				assert.NilError(t, scanner.Err())

				if spec.Artifacts.DisableAutoRequires {
					assert.Check(t, !found, "auto-requires found: %s\n%s", path, buf)
				} else {
					assert.Check(t, found, "auto-requires not found: %s \n%s", path, buf)
				}
				return fs.SkipAll
			})

			assert.NilError(t, err)
			assert.Assert(t, found, "no deb found in package")
		})
	}

	check := func(ctx context.Context, t *testing.T, spec *dalec.Spec) {
		switch {
		case strings.HasSuffix(cfg.Package, "rpm"):
			checkRPM(ctx, t, spec)
		case strings.HasSuffix(cfg.Package, "deb"):
			checkDeb(ctx, t, spec)
		default:
			t.Fatalf("unsupported package type: %s", cfg.Package)
		}
	}

	// Test makes sure that when `DisableAutoRequires` is set to false that those requirements are added
	// This ensures that that the actual test where `DisableAutoRequires` is set to true is valid.
	t.Run("disable-auto-requires=false", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		check(ctx, t, newSpec())
	})

	t.Run("disable-auto-requires=true", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)

		spec := newSpec()
		spec.Artifacts.DisableAutoRequires = true
		check(ctx, t, spec)
	})
}

func testPrebuiltPackages(ctx context.Context, t *testing.T, testConfig testLinuxConfig) {
	t.Run("Use pre-built packages from build context", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)

		preBuiltSpec := &dalec.Spec{
			Name:        "test-prebuilt-package",
			Version:     "0.0.1",
			Revision:    "1",
			License:     "MIT",
			Website:     "https://github.com/project-dalec/dalec",
			Vendor:      "Dalec",
			Packager:    "Dalec",
			Description: "Test using pre-built packages",
			Dependencies: &dalec.PackageDependencies{
				Test: dalec.PackageDependencyList{
					"bash": {},
				},
			},
			Sources: map[string]dalec.Source{
				"hello": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents:    "#!/usr/bin/env bash\necho 'Hello from pre-built package'",
							Permissions: 0o755,
						},
					},
				},
			},
			Artifacts: dalec.Artifacts{
				Binaries: map[string]dalec.ArtifactConfig{
					"hello": {},
				},
			},
			Tests: []*dalec.TestSpec{
				{
					Name: "Test that binary from pre-built package works",
					Steps: []dalec.TestStep{
						{
							Command: "/usr/bin/hello",
							Stdout: dalec.CheckOutput{
								Contains: []string{"Hello from pre-built package"},
							},
						},
					},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			// Build the package which does not contain the unique marker file.
			pkgSr := newSolveRequest(withSpec(ctx, t, preBuiltSpec), withBuildTarget(testConfig.Target.Package))
			pkgRes := solveT(ctx, t, client, pkgSr)
			pkgRef, err := pkgRes.SingleRef()
			assert.NilError(t, err)
			pkgSt, _ := pkgRef.ToState()

			// Update the spec to include a unique marker file.
			//
			// If the marker file is present in the later container check,
			// it means the pre-built package was not used and was rebuilt
			// with this updated spec.
			preBuiltSpec.Artifacts.DataDirs = map[string]dalec.ArtifactConfig{
				"/etc/marker.txt": {},
			}

			// Build the container and pass the pre-built package as a dependency.
			containerSr := newSolveRequest(
				withSpec(ctx, t, preBuiltSpec),
				withBuildTarget(testConfig.Target.Container),
				withBuildContext(ctx, t, dalec.GenericPkg, pkgSt),
			)
			containerRes := solveT(ctx, t, client, containerSr)
			containerRef, err := containerRes.SingleRef()
			assert.NilError(t, err)

			// Read the contents of the package to ensure it does not have the marker file.
			contents, err := containerRef.ReadFile(ctx, gwclient.ReadRequest{
				Filename: "/etc/marker.txt",
			})
			// The marker file should not be present in the container,
			// as it was not part of the pre-built package.
			assert.Assert(t, contents == nil, "marker file should not be present in the container")
			assert.ErrorContains(t, err, "open /etc/marker.txt: no such file or directory")
		})
	})
}

func testArtifactCapabilities(ctx context.Context, t *testing.T, testConfig testLinuxConfig) {
	rpmTarget := dalec.Target{
		Dependencies: &dalec.PackageDependencies{
			Runtime: map[string]dalec.PackageConstraints{
				"coreutils": {},
				"libcap":    {},
			},
			Build: map[string]dalec.PackageConstraints{
				"coreutils": {},
				"libcap":    {},
			},
			Test: map[string]dalec.PackageConstraints{
				"coreutils": {},
				"libcap":    {},
			},
		},
	}

	debTarget := dalec.Target{
		Dependencies: &dalec.PackageDependencies{
			Runtime: map[string]dalec.PackageConstraints{
				"libcap2-bin": {},
			},
			Build: map[string]dalec.PackageConstraints{
				"libcap2-bin": {},
			},
		},
	}

	spec := &dalec.Spec{
		Name:        "test-capabilities",
		Version:     "0.0.1",
		Revision:    "1",
		License:     "MIT",
		Description: "Testing file capabilities on artifacts",
		Sources: map[string]dalec.Source{
			"ping": {
				Inline: &dalec.SourceInline{
					File: &dalec.SourceInlineFile{
						Contents: `#!/bin/bash
echo "This is a test binary"
`,
						Permissions: 0o755,
					},
				},
			},
			"ping2": {
				Inline: &dalec.SourceInline{
					File: &dalec.SourceInlineFile{
						Contents: `#!/bin/bash
echo "This is another test binary"
`,
						Permissions: 0o755,
					},
				},
			},
			"ping3": {
				Inline: &dalec.SourceInline{
					File: &dalec.SourceInlineFile{
						Contents: `#!/bin/bash
echo "This is a third test binary"
`,
						Permissions: 0o755,
					},
				},
			},
		},
		Build: dalec.ArtifactBuild{
			Steps: []dalec.BuildStep{
				{
					Command: "cp ping /tmp/ping && cp ping2 /tmp/ping2 && cp ping3 /tmp/ping3",
				},
			},
		},
		Artifacts: dalec.Artifacts{
			Binaries: map[string]dalec.ArtifactConfig{
				"/tmp/ping": {
					Name: "ping",
					LinuxCapabilities: []dalec.ArtifactCapability{
						{
							Name:      "cap_net_raw",
							Effective: true,
							Permitted: true,
						},
						{
							Name:        "cap_net_admin",
							Effective:   true,
							Permitted:   true,
							Inheritable: true,
						},
					},
				},
				"/tmp/ping2": {
					Name: "ping2",
					User: "testuser",
					LinuxCapabilities: []dalec.ArtifactCapability{
						{
							Name:      "cap_net_raw",
							Effective: true,
							Permitted: true,
						},
					},
				},
				"/tmp/ping3": {
					Name:  "ping3",
					Group: "testgroup",
					LinuxCapabilities: []dalec.ArtifactCapability{
						{
							Name:      "cap_net_bind_service",
							Effective: true,
							Permitted: true,
						},
					},
				},
			},
			Opt: map[string]dalec.ArtifactConfig{
				"/tmp/ping2": {
					Name:    "ping-opt",
					SubPath: "test-capabilities",
					User:    "testuser",
					LinuxCapabilities: []dalec.ArtifactCapability{
						{
							Name:      "cap_net_raw",
							Effective: true,
							Permitted: true,
						},
					},
				},
			},
			Users: []dalec.AddUserConfig{
				{
					Name: "testuser",
				},
			},
			Groups: []dalec.AddGroupConfig{
				{
					Name: "testgroup",
				},
			},
		},
		Targets: map[string]dalec.Target{
			"azlinux3":    rpmTarget,
			"azlinux4":    rpmTarget,
			"almalinux8":  rpmTarget,
			"almalinux9":  rpmTarget,
			"rockylinux8": rpmTarget,
			"rockylinux9": rpmTarget,
			"bookworm":    debTarget,
			"focal":       debTarget,
			"jammy":       debTarget,
			"noble":       debTarget,
			"resolute":    debTarget,
			"trixie":      debTarget,
		},
		Tests: []*dalec.TestSpec{
			{
				Name: "Check binary capabilities",
				Steps: []dalec.TestStep{
					{
						Command: "getcap /usr/bin/ping",
						Stdout: dalec.CheckOutput{
							// Different distros list capabilities different ways
							Contains: []string{
								"/usr/bin/ping", "cap_net_admin", "eip", "cap_net_raw", "ep",
							},
						},
					},
					{
						Command: "getcap /usr/bin/ping2",
						Stdout: dalec.CheckOutput{
							// Different distros list capabilities different ways
							Contains: []string{
								"/usr/bin/ping2", "cap_net_raw", "ep",
							},
						},
					},
					{
						Command: "stat -c '%U' /usr/bin/ping2",
						Stdout: dalec.CheckOutput{
							Equals: "testuser\n",
						},
					},
					{
						Command: "getcap /usr/bin/ping3",
						Stdout: dalec.CheckOutput{
							// Different distros list capabilities different ways
							Contains: []string{
								"/usr/bin/ping3", "cap_net_bind_service", "ep",
							},
						},
					},
					{
						Command: "stat -c '%G' /usr/bin/ping3",
						Stdout: dalec.CheckOutput{
							Contains: []string{"testgroup\n"},
						},
					},
					{
						Command: "getcap /opt/test-capabilities/ping-opt",
						Stdout: dalec.CheckOutput{
							Contains: []string{
								"/opt/test-capabilities/ping-opt", "cap_net_raw", "ep",
							},
						},
					},
					{
						Command: "stat -c '%U' /opt/test-capabilities/ping-opt",
						Stdout: dalec.CheckOutput{
							Contains: []string{"testuser\n"},
						},
					},
				},
			},
		},
	}

	testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
		req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec))
		res := solveT(ctx, t, client, req)

		_, err := res.SingleRef()
		if err != nil {
			t.Fatal(err)
		}
	})
}

// testTargetArtifactCapabilitiesOnDocs checks that capabilities set on
// non-executable artifacts under a target are rejected just like they are
// at the root, rather than being silently dropped by the packaging.
func testTargetArtifactCapabilitiesOnDocs(ctx context.Context, t *testing.T, testConfig testLinuxConfig) {
	spec := &dalec.Spec{
		Name:        "test-target-artifact-capabilities-on-docs",
		Version:     "0.0.1",
		Revision:    "1",
		License:     "MIT",
		Description: "Capabilities on target docs should be rejected",
		Sources: map[string]dalec.Source{
			"README.md": {
				Inline: &dalec.SourceInline{
					File: &dalec.SourceInlineFile{
						Contents: "hello world\n",
					},
				},
			},
		},
		Targets: map[string]dalec.Target{
			testConfig.Target.Key: {
				Artifacts: &dalec.Artifacts{
					Docs: map[string]dalec.ArtifactConfig{
						"README.md": {
							LinuxCapabilities: []dalec.ArtifactCapability{
								{Name: "cap_net_raw", Effective: true, Permitted: true},
							},
						},
					},
				},
			},
		},
	}

	testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
		req := newSolveRequest(withBuildTarget(testConfig.Target.Package), withSpec(ctx, t, spec))
		_, err := client.Solve(ctx, req)
		assert.ErrorContains(t, err, "target "+testConfig.Target.Key+": artifacts: capabilities can only be set on executable files")
	})
}

func testDepsOnly(ctx context.Context, t *testing.T, testConfig testLinuxConfig) {
	t.Run("source_labels", func(t *testing.T) {
		testImageSourceLabels(ctx, t, testConfig.Target.DepsOnly)
	})

	t.Run("minimal spec", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)

		spec := &dalec.Spec{
			Dependencies: &dalec.PackageDependencies{
				Runtime: map[string]dalec.PackageConstraints{
					"curl": {},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(testConfig.Target.DepsOnly))
			res := solveT(ctx, t, client, req)

			ref, err := res.SingleRef()
			assert.NilError(t, err)

			_, err = ref.StatFile(ctx, gwclient.StatRequest{Path: "/usr/bin/curl"})
			assert.NilError(t, err)
		})
	})

	t.Run("full spec", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)

		// Full spec includes sources, build steps, and a shell script artifact.
		// The deps-only target should install only runtime deps (curl) and NOT
		// include the built artifact (/usr/bin/my-script) or its implicit dep.
		spec := fillMetadata("test-deps-only-full", &dalec.Spec{
			Sources: map[string]dalec.Source{
				"upstream": {
					Git: &dalec.SourceGit{URL: "https://github.com/coredns/coredns.git", Commit: "v1.12.0"},
				},
				"my-script": {
					Inline: &dalec.SourceInline{
						File: &dalec.SourceInlineFile{
							Contents:    "#!/usr/bin/env bash\necho hello from deps-only test\n",
							Permissions: 0o700,
						},
					},
				},
			},
			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					{Command: "/bin/true"},
				},
			},
			Artifacts: dalec.Artifacts{
				Binaries: map[string]dalec.ArtifactConfig{
					"my-script": {},
				},
			},
			Dependencies: &dalec.PackageDependencies{
				Runtime: map[string]dalec.PackageConstraints{
					"curl": {},
				},
			},
		})

		testEnv.RunTest(ctx, t, func(ctx context.Context, client gwclient.Client) {
			req := newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(testConfig.Target.DepsOnly))
			req.FrontendOpt[frontend.KeyImageSourceLabel] = "true"
			res := solveT(ctx, t, client, req)

			data, ok := res.Metadata[exptypes.ExporterImageConfigKey]
			assert.Assert(t, ok, "missing image config")
			var img dalec.DockerImageSpec
			assert.NilError(t, json.Unmarshal(data, &img))
			_, present := img.Config.Labels[ocispecs.AnnotationSource]
			assert.Check(t, !present, "deps-only image must not infer application provenance")

			ref, err := res.SingleRef()
			assert.NilError(t, err)

			// Runtime dep should be installed.
			_, err = ref.StatFile(ctx, gwclient.StatRequest{Path: "/usr/bin/curl"})
			assert.NilError(t, err)

			// The shell script artifact should NOT be present — deps-only
			// never builds the package, so no artifacts are installed.
			_, err = ref.StatFile(ctx, gwclient.StatRequest{Path: "/usr/bin/my-script"})
			assert.ErrorContains(t, err, "no such file")
		})
	})
}

func testRPMMinimalContainer(ctx context.Context, t *testing.T, testConfig testLinuxConfig) {
	t.Helper()

	target := testConfig.Target.MinimalContainer

	t.Run("minimization_is_opt_in", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)

		spec := testLinuxSpec(t, dalec.Spec{})

		testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
			sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target))
			res := solveT(ctx, t, gwc, sr)

			for _, op := range test.LLBOpsFromState(ctx, t, resultToState(t, res)) {
				assert.Assert(t, op.OpMetadata.ProgressGroup.Name != "Minimize RPM container",
					"RPM minimization must be disabled unless explicitly selected")
			}
		})
	})

	t.Run("rpm_database_remains_queryable", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)

		spec := testLinuxSpec(t, dalec.Spec{})
		spec.Image = &dalec.ImageConfig{MinimizationProfile: dalec.ImageMinimizationProfileDefault}
		spec.Dependencies.Test = map[string]dalec.PackageConstraints{
			"rpm": {},
		}
		spec.Tests = []*dalec.TestSpec{
			{
				Name: "RPM database remains queryable after minimization",
				Steps: []dalec.TestStep{
					{Command: "rpm -qa >/dev/null"},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
			sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target))
			solveT(ctx, t, gwc, sr)
		})
	})

	t.Run("minimization_runs_when_selected", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)

		spec := testLinuxSpec(t, dalec.Spec{})
		spec.Image = &dalec.ImageConfig{MinimizationProfile: dalec.ImageMinimizationProfileDefault}

		testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
			sr := newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target))
			res := solveT(ctx, t, gwc, sr)

			found := false
			squashed := false
			for _, op := range test.LLBOpsFromState(ctx, t, resultToState(t, res)) {
				if op.OpMetadata.ProgressGroup.Name == "Squash RPM container" {
					squashed = true
				}
				if op.OpMetadata.ProgressGroup.Name == "Minimize RPM container" {
					found = true
				}
			}
			assert.Assert(t, found, "expected selected RPM minimization profile to run")
			assert.Assert(t, !squashed, "RPM minimization must not require a separate squash operation")
		})
	})
}

func testContainerTarget(ctx context.Context, t *testing.T, testConfig testLinuxConfig, target string) {
	t.Helper()

	t.Run("image_configs", func(t *testing.T) {
		t.Parallel()
		ctx := startTestSpan(ctx, t)
		testImageConfig(ctx, t, target)
	})

	t.Run("creates_post_install_symlinks", func(t *testing.T) {
		t.Parallel()

		// newSpec returns a fresh spec per run so that each mode gets its own
		// copy. This avoids a data race and prevents the Path->Paths
		// normalization from mutating a spec shared between subtests.
		newSpec := func() *dalec.Spec {
			spec := testLinuxSpec(t, dalec.Spec{
				Sources: map[string]dalec.Source{
					"src1": {
						Inline: &dalec.SourceInline{
							File: &dalec.SourceInlineFile{
								Contents:    "#!/usr/bin/env bash\necho hello world",
								Permissions: 0o700,
							},
						},
					},
					"src3": {
						Inline: &dalec.SourceInline{
							File: &dalec.SourceInlineFile{
								Contents:    "#!/usr/bin/env bash\necho goodbye",
								Permissions: 0o700,
							},
						},
					},
				},
				Artifacts: dalec.Artifacts{
					Binaries: map[string]dalec.ArtifactConfig{
						"src1": {},
						"src3": {},
					},
					Users: []dalec.AddUserConfig{
						{
							Name: "need",
						},
					},
					Groups: []dalec.AddGroupConfig{
						{
							Name: "coffee",
						},
					},
				},
				Image: &dalec.ImageConfig{
					Post: &dalec.PostInstall{
						Symlinks: map[string]dalec.SymlinkTarget{
							// User-only ownership: the group must stay root (gid 0).
							// Uses the singular Path field to exercise its normalization.
							"/usr/bin/src1": {
								Path: "/src1",
								User: "need",
							},
							// Group-only ownership: the user must stay root (uid 0).
							// The link lands in a directory that does not exist yet,
							// exercising parent-directory creation. The target is not
							// installed, so this is a dangling symlink.
							"/usr/bin/src2": {
								Paths: []string{"/non/existing/dir/src2"},
								Group: "coffee",
							},
							// User+group ownership across multiple paths, both of
							// which also land in non-existing directories.
							"/usr/bin/src3": {
								Paths: []string{"/non/existing/dir/src3", "/non/existing/dir2/src3"},
								User:  "need",
								Group: "coffee",
							},
						},
					},
				},
				Tests: []*dalec.TestSpec{
					{
						Name: "Post-install symlinks should be created and have correct ownership",
						Files: map[string]dalec.FileCheckOutput{
							"/src1":                  {},
							"/non/existing/dir/src3": {},
						},
						Steps: []dalec.TestStep{
							{Command: "/usr/bin/env bash -exc 'test -L /src1'"},
							{Command: "/usr/bin/env bash -exc 'test \"$(readlink /src1)\" = \"/usr/bin/src1\"'"},
							{Command: "/usr/bin/env bash -exc 'NEED_UID=$(grep ^need /etc/passwd | cut -d: -f3); COFFEE_GID=0; LINK_OWNER=$(stat -c \"%u:%g\" /src1); [ \"$LINK_OWNER\" = \"$NEED_UID:$COFFEE_GID\" ]'"},
							{Command: "/src1", Stdout: dalec.CheckOutput{Equals: "hello world\n"}, Stderr: dalec.CheckOutput{Empty: true}},

							{Command: "/usr/bin/env bash -exc 'test -L /non/existing/dir/src2'"},
							{Command: "/usr/bin/env bash -exc 'test \"$(readlink /non/existing/dir/src2)\" = \"/usr/bin/src2\"'"},
							{Command: "/usr/bin/env bash -exc 'NEED_UID=0; COFFEE_GID=$(grep ^coffee /etc/group | cut -d: -f3); LINK_OWNER=$(stat -c \"%u:%g\" /non/existing/dir/src2); [ \"$LINK_OWNER\" = \"$NEED_UID:$COFFEE_GID\" ]'"},

							{Command: "/usr/bin/env bash -exc 'test -L /non/existing/dir/src3'"},
							{Command: "/usr/bin/env bash -exc 'test \"$(readlink /non/existing/dir/src3)\" = \"/usr/bin/src3\"'"},
							{Command: "/usr/bin/env bash -exc 'test -L /non/existing/dir2/src3'"},
							{Command: "/usr/bin/env bash -exc 'test \"$(readlink /non/existing/dir2/src3)\" = \"/usr/bin/src3\"'"},
							{Command: "/usr/bin/env bash -exc 'NEED_UID=$(grep ^need /etc/passwd | cut -d: -f3); COFFEE_GID=$(grep ^coffee /etc/group | cut -d: -f3); LINK_OWNER=$(stat -c \"%u:%g\" /non/existing/dir/src3); [ \"$LINK_OWNER\" = \"$NEED_UID:$COFFEE_GID\" ]'"},
							{Command: "/usr/bin/env bash -exc 'NEED_UID=$(grep ^need /etc/passwd | cut -d: -f3); COFFEE_GID=$(grep ^coffee /etc/group | cut -d: -f3); LINK_OWNER=$(stat -c \"%u:%g\" /non/existing/dir2/src3); [ \"$LINK_OWNER\" = \"$NEED_UID:$COFFEE_GID\" ]'"},
							{Command: "/non/existing/dir/src3", Stdout: dalec.CheckOutput{Equals: "goodbye\n"}, Stderr: dalec.CheckOutput{Empty: true}},
							{Command: "/non/existing/dir2/src3", Stdout: dalec.CheckOutput{Equals: "goodbye\n"}, Stderr: dalec.CheckOutput{Empty: true}},
						},
					},
				},
			})
			return &spec
		}

		run := func(t *testing.T, extraOpts ...srOpt) {
			ctx := startTestSpan(ctx, t)
			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				opts := append([]srOpt{
					withSpec(ctx, t, newSpec()),
					withBuildTarget(target),
				}, extraOpts...)
				sr := newSolveRequest(opts...)
				solveT(ctx, t, gwc, sr)
			})
		}

		// Default path: native buildkit symlink file action (when supported).
		t.Run("native_symlink_file_action", func(t *testing.T) {
			t.Parallel()
			run(t)
		})

		// Fallback path: force the legacy shell-exec implementation.
		t.Run("exec_fallback", func(t *testing.T) {
			t.Parallel()
			run(t, withBuildArg("DALEC_DISABLE_SYMLINK", "1"))
		})
	})

	t.Run("contains_etc_os_release_file", func(t *testing.T) {
		t.Parallel()

		ctx := startTestSpan(ctx, t)

		spec := testLinuxSpec(t, dalec.Spec{
			Tests: []*dalec.TestSpec{
				{
					Name: "Check /etc/os-release",
					Files: map[string]dalec.FileCheckOutput{
						"/etc/os-release": {
							CheckOutput: dalec.CheckOutput{
								Matches: []string{
									// Some distros have quotes around the values
									// Regex is to match the values with or without quotes
									// "(?m)" enables multi-line mode so that ^ and $ match the start and end of lines rather than the full document.
									//
									// Due to these values getting processed for build args, quotes are stripped unless they are escaped.
									`(?m)^ID=(\")?` + testConfig.Release.ID + `(\")?`,
									`(?m)^VERSION_ID=(\")?` + testConfig.Release.VersionID + `(\")?`,
								},
							},
						},
					},
				},
			},
		})

		testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
			sr := newSolveRequest(
				withSpec(ctx, t, &spec),
				withBuildTarget(target),
			)
			solveT(ctx, t, gwc, sr)
		})
	})

	t.Run("runs_tests", func(t *testing.T) {
		t.Parallel()

		ctx := startTestSpan(ctx, t)

		// Make sure the test framework was actually executed by the build target.
		// This appends a test case so that is expected to fail and as such cause the build to fail.
		spec := testLinuxSpec(t, dalec.Spec{
			Tests: []*dalec.TestSpec{
				{
					Name: "Test framework should be executed",
					Steps: []dalec.TestStep{
						{Command: "/usr/bin/env bash -c 'echo this command should fail; exit 42'"},
					},
				},
			},
		})

		testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
			sr := newSolveRequest(
				withSpec(ctx, t, &spec),
				withBuildTarget(target),
			)
			sr.Evaluate = true

			_, err := gwc.Solve(ctx, sr)
			if err == nil {
				t.Fatal("Expected test spec to run with error but got none")
			}
		})
	})

	t.Run("has_image_config_available_with_build_time", func(t *testing.T) {
		t.Parallel()

		ctx := startTestSpan(ctx, t)

		spec := testLinuxSpec(t, dalec.Spec{})

		testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
			sr := newSolveRequest(
				withSpec(ctx, t, &spec),
				withBuildTarget(target),
			)
			sr.Evaluate = true

			beforeBuild := time.Now()
			res := solveT(ctx, t, gwc, sr)

			dt, ok := res.Metadata[exptypes.ExporterImageConfigKey]
			assert.Assert(t, ok, "result metadata should contain an image config: available metadata: %s", strings.Join(maps.Keys(res.Metadata), ", "))

			var cfg dalec.DockerImageSpec
			assert.Assert(t, json.Unmarshal(dt, &cfg))
			assert.Check(t, cfg.Created.After(beforeBuild))
			assert.Check(t, cfg.Created.Before(time.Now()))
		})
	})

	t.Run("respects_container_cache_key", func(t *testing.T) {
		t.Parallel()

		ctx := startTestSpan(ctx, t)

		spec := testLinuxSpec(t, dalec.Spec{})

		testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
			sr := newSolveRequest(
				withSpec(ctx, t, &spec),
				withBuildTarget(target),
				withIgnoreCache(targets.IgnoreCacheKeyContainer),
			)

			res := solveT(ctx, t, gwc, sr)

			ops := test.LLBOpsFromState(ctx, t, resultToState(t, res))

			cacheIgnored := 0
			execFound := false

			pgNames := []string{}

			expectedNames := []string{
				"Fetch DEB Packages",
				"Install DEB Packages",
				"Install RPMs",
			}

			for _, op := range ops {
				if op.OpMetadata.IgnoreCache {
					cacheIgnored++
				}

				e := op.Op.GetExec()
				pg := op.OpMetadata.ProgressGroup.Name
				if e == nil {
					continue
				}

				if !slices.Contains(expectedNames, pg) {
					pgNames = append(pgNames, pg)

					continue
				}

				execFound = true

				if !op.OpMetadata.IgnoreCache {
					s, err := test.LLBOpsToJSON([]test.LLBOp{op})
					if err != nil {
						t.Fatalf("Unexpected error converting LLB OP to JSON: %v", err)
					}

					t.Errorf("Expected install step to have cache ignore enabled:\n%s", s)
				}
			}

			if !execFound {
				t.Errorf("No exec ops found in the build with progress group names: %v, got: %v", expectedNames, pgNames)
			}

			if cacheIgnored != 2 && cacheIgnored != 1 {
				t.Fatalf("Expected only one or two operations to have cache ignore enabled, found %d", cacheIgnored)
			}
		})
	})

	t.Run("respects_ignoring_all_caches", func(t *testing.T) {
		t.Parallel()

		ctx := startTestSpan(ctx, t)

		spec := testLinuxSpec(t, dalec.Spec{})

		testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
			sr := newSolveRequest(
				withSpec(ctx, t, &spec),
				withBuildTarget(target),
				withIgnoreCache(),
			)

			res := solveT(ctx, t, gwc, sr)

			ops := test.LLBOpsFromState(ctx, t, resultToState(t, res))

			badOps := []test.LLBOp{}

			for _, op := range ops {
				if op.OpMetadata.IgnoreCache {
					continue
				}

				badOps = append(badOps, op)
			}

			if len(badOps) != 0 {
				opsJSON, err := test.LLBOpsToJSON(badOps)
				if err != nil {
					t.Fatalf("Unexpected error converting bad ops to JSON: %v", err)
				}

				t.Fatalf("Unexpected %d operations without cache ignore:\n%s", len(badOps), opsJSON)
			}
		})
	})

	t.Run("when_installing_spec_package", func(t *testing.T) {
		t.Parallel()

		t.Run("makes_extra_repos_from_spec_available", func(t *testing.T) {
			t.Parallel()

			ctx := startTestSpan(ctx, t)

			// Create repository configurations for different phases
			// This test verifies that repos configured for "install" are properly processed during container build
			// and that repos configured for other phases (like "build") don't interfere
			installRepoConfig := llb.Scratch().File(
				llb.Mkfile("install-repo.list", 0o644, []byte("# Install phase repository config\n")),
				dalec.ProgressGroup("Create install repo config"),
			)

			buildRepoConfig := llb.Scratch().File(
				llb.Mkfile("build-repo.list", 0o644, []byte("# Unexpected repo\n")),
				dalec.ProgressGroup("Create build repo config"),
			)

			spec := testLinuxSpec(t, dalec.Spec{
				Dependencies: &dalec.PackageDependencies{
					ExtraRepos: []dalec.PackageRepositoryConfig{
						{
							Config: map[string]dalec.Source{
								"install-repo.list": {
									Context: &dalec.SourceContext{
										Name: "install-repo-config",
									},
									Path: "install-repo.list",
								},
							},
							Envs: []string{"install"},
						},
						{
							Config: map[string]dalec.Source{
								"build-repo.list": {
									Context: &dalec.SourceContext{
										Name: "build-repo-config",
									},
									Path: "build-repo.list",
								},
							},
							Envs: []string{"build"},
						},
					},
				},
				Build: dalec.ArtifactBuild{
					Steps: []dalec.BuildStep{
						{
							Command: `
# This is not a debian build, skip this.
[ ! -d debian ] && exit 0;

# Inject a custom postinst script to inspect the install environment
[ -f debian/postinst ] || (echo '#!/usr/bin/env bash' > debian/postinst; echo 'set -e' >> debian/postinst)
[ -x debian/postinst ] || chmod +x debian/postinst
cat >> debian/postinst << 'EOF'
cat /etc/apt/sources.list.d/*
grep 'Unexpected repo' /etc/apt/sources.list.d/* && exit 1 || exit 0
EOF
`,
						},
					},
				},
			})

			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				sr := newSolveRequest(
					withSpec(ctx, t, &spec),
					withBuildTarget(target),
					withBuildContext(ctx, t, "install-repo-config", installRepoConfig),
					withBuildContext(ctx, t, "build-repo-config", buildRepoConfig),
				)
				solveT(ctx, t, gwc, sr)
			})
		})

		t.Run("enables_dpkg_debug", func(t *testing.T) {
			t.Parallel()

			ctx := startTestSpan(ctx, t)

			spec := testLinuxSpec(t, dalec.Spec{
				Build: dalec.ArtifactBuild{
					Steps: []dalec.BuildStep{
						{
							Command: `
# This is not a debian build, skip this.
[ ! -d debian ] && exit 0;

# Inject a custom postinst script to inspect the install environment
[ -f debian/postinst ] || (echo '#!/usr/bin/env bash' > debian/postinst; echo 'set -e' >> debian/postinst)
[ -x debian/postinst ] || chmod +x debian/postinst
cat >> debian/postinst << 'EOF'
grep debug=2 /etc/dpkg/dpkg.cfg.d/99-dalec-debug
EOF
`,
						},
					},
				},
			})

			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				sr := newSolveRequest(
					withSpec(ctx, t, &spec),
					withBuildTarget(target),
				)

				solveT(ctx, t, gwc, sr)
			})
		})

		t.Run("handles_ubuntu_dpkg_excludes_config", func(t *testing.T) {
			t.Parallel()

			t.Run("by_masking_when_target_has_docs", func(t *testing.T) {
				t.Parallel()

				ctx := startTestSpan(ctx, t)

				spec := testLinuxSpec(t, dalec.Spec{
					Sources: map[string]dalec.Source{
						"foo": {
							Inline: &dalec.SourceInline{
								File: &dalec.SourceInlineFile{
									Contents: "hello world!",
								},
							},
						},
					},
					Artifacts: dalec.Artifacts{
						Docs: map[string]dalec.ArtifactConfig{
							"foo": {},
						},
					},
					Build: dalec.ArtifactBuild{
						Steps: []dalec.BuildStep{
							{
								Command: `
# This is not a debian build, skip this.
[ ! -d debian ] && exit 0;

# Inject a custom postinst script to inspect the install environment
[ -f debian/postinst ] || (echo '#!/usr/bin/env bash' > debian/postinst; echo 'set -e' >> debian/postinst)
[ -x debian/postinst ] || chmod +x debian/postinst
cat >> debian/postinst << 'EOF'
[ -s /etc/dpkg/dpkg.cfg.d/excludes ] && exit 1
exit 0
EOF
	`,
							},
						},
					},
				})

				testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
					sr := newSolveRequest(
						withSpec(ctx, t, &spec),
						withBuildTarget(target),
					)

					solveT(ctx, t, gwc, sr)
				})
			})

			t.Run("by_not_masking_when_target_has_no_docs", func(t *testing.T) {
				t.Parallel()

				ctx := startTestSpan(ctx, t)

				spec := testLinuxSpec(t, dalec.Spec{
					Build: dalec.ArtifactBuild{
						Steps: []dalec.BuildStep{
							{
								Command: `
# This is not a debian build, skip this.
[ ! -d debian ] && exit 0;

# Inject a custom postinst script to inspect the install environment
[ -f debian/postinst ] || (echo '#!/usr/bin/env bash' > debian/postinst; echo 'set -e' >> debian/postinst)
[ -x debian/postinst ] || chmod +x debian/postinst
cat >> debian/postinst << 'EOF'
set -x

# If file does not exist, all good.
[ ! -f /etc/dpkg/dpkg.cfg.d/excludes ] && exit 0

# if file exists, ensure it is not masked.
if [ ! -s /etc/dpkg/dpkg.cfg.d/excludes ]; then echo "Unexpected masking found"; exit 1; fi
EOF
	`,
							},
						},
					},
				})

				testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
					sr := newSolveRequest(
						withSpec(ctx, t, &spec),
						withBuildTarget(target),
					)

					solveT(ctx, t, gwc, sr)
				})
			})
		})
	})
}

func testLinuxSpec(t *testing.T, userSpec dalec.Spec) dalec.Spec {
	t.Helper()

	result := dalec.Spec{
		Name:        "test-container-build",
		Version:     "0.0.1",
		Revision:    "1",
		License:     "MIT",
		Website:     "https://github.com/project-dalec/dalec",
		Vendor:      "Dalec",
		Packager:    "Dalec",
		Description: "Testing container target",

		Dependencies: &dalec.PackageDependencies{
			Runtime: map[string]dalec.PackageConstraints{
				"coreutils": {},
				"bash":      {},
				"grep":      {},
			},
		},
	}

	userSpecRaw, err := json.Marshal(userSpec)
	assert.NilError(t, err, "marshaling user spec to json")

	assert.NilError(t, json.Unmarshal(userSpecRaw, &result), "unmarshalling user spec into result spec")

	return result
}
