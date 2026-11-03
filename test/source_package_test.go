package test

import (
	"context"
	"strings"
	"testing"

	"github.com/moby/buildkit/client/llb"
	gwclient "github.com/moby/buildkit/frontend/gateway/client"
	"github.com/project-dalec/dalec"
	"gotest.tools/v3/assert"
)

// testSourceOutputBuilds is a regression test for a nil image-config panic in
// the "output-only" targets that emit the package source form (deb "/dsc",
// rpm "/rpm/debug/sources"). The deb handler returned a nil image config, which
// buildkit dereferenced when assembling the export platform. Building the
// target is enough to exercise that path across distros.
func testSourceOutputBuilds(ctx context.Context, t *testing.T, targetCfg targetConfig) {
	var sourceTarget string
	switch {
	case strings.HasSuffix(targetCfg.Package, "/deb"):
		sourceTarget = strings.TrimSuffix(targetCfg.Package, "/deb") + "/dsc"
	case strings.HasSuffix(targetCfg.Package, "/rpm"):
		sourceTarget = targetCfg.Package + "/debug/sources"
	default:
		t.Skipf("no source-output target known for package target %q", targetCfg.Package)
	}

	spec := &dalec.Spec{
		Name:        "test-dalec-source-output",
		Version:     "0.0.1",
		Revision:    "1",
		Description: "Testing source output target builds",
		License:     "MIT",
		Sources: map[string]dalec.Source{
			"src": {
				Inline: &dalec.SourceInline{
					File: &dalec.SourceInlineFile{Contents: "hello world"},
				},
			},
		},
		Artifacts: dalec.Artifacts{
			Binaries: map[string]dalec.ArtifactConfig{
				"src": {},
			},
		},
		Build: dalec.ArtifactBuild{
			Steps: []dalec.BuildStep{
				{Command: "true"},
			},
		},
	}

	testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
		sr := newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(sourceTarget))
		solveT(ctx, t, gwc, sr)
	})
}

func testPatchesFromSameSource(ctx context.Context, t *testing.T, targetCfg targetConfig) {
	strip := 1
	spec := &dalec.Spec{
		Name:        "test-patches-from-same-source",
		Version:     "0.0.1",
		Revision:    "1",
		Description: "Testing distinct patches from one directory source",
		License:     "MIT",
		Sources: map[string]dalec.Source{
			"src": {
				Inline: &dalec.SourceInline{
					Dir: &dalec.SourceInlineDir{
						Files: map[string]*dalec.SourceInlineFile{
							"first.txt":  {Contents: "original first\n"},
							"second.txt": {Contents: "original second\n"},
						},
					},
				},
			},
			"patches": {
				Inline: &dalec.SourceInline{
					Dir: &dalec.SourceInlineDir{
						Files: map[string]*dalec.SourceInlineFile{
							"first.patch": {Contents: `--- a/first.txt
+++ b/first.txt
@@ -1 +1 @@
-original first
+patched first
`},
							"second.patch": {Contents: `--- a/second.txt
+++ b/second.txt
@@ -1 +1 @@
-original second
+patched second
`},
						},
					},
				},
			},
		},
		Patches: map[string][]dalec.PatchSpec{
			"src": {
				{
					Source: "patches",
					Path:   "first.patch",
					Strip:  &strip,
				},
				{
					Source: "patches",
					Path:   "second.patch",
					Strip:  &strip,
				},
			},
		},
		Build: dalec.ArtifactBuild{
			Steps: []dalec.BuildStep{
				{Command: "grep -qx 'patched first' src/first.txt"},
				{Command: "grep -qx 'patched second' src/second.txt"},
			},
		},
	}

	testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
		solveT(ctx, t, gwc, newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(targetCfg.Package)))
	})

	t.Run("shell-literal-paths", func(t *testing.T) {
		t.Parallel()

		strip := 1
		spec := &dalec.Spec{
			Name:        "test-patches-shell-literal-paths",
			Version:     "0.0.1",
			Revision:    "1",
			Description: "Testing literal shell metacharacters in patch paths",
			License:     "MIT",
			Args: map[string]string{
				"PATCH_ONE": "fix`printf expanded`'\".patch",
				"PATCH_TWO": "fix$(printf expanded)$HOME.patch",
			},
			Sources: map[string]dalec.Source{
				"src": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"first.txt":  {Contents: "original first\n"},
								"second.txt": {Contents: "original second\n"},
							},
						},
					},
				},
				"patches": {
					Inline: &dalec.SourceInline{
						Dir: &dalec.SourceInlineDir{
							Files: map[string]*dalec.SourceInlineFile{
								"fix`printf expanded`'\".patch": {Contents: `--- a/first.txt
+++ b/first.txt
@@ -1 +1 @@
-original first
+patched first
`},
								"fix$(printf expanded)$HOME.patch": {Contents: `--- a/second.txt
+++ b/second.txt
@@ -1 +1 @@
-original second
+patched second
`},
							},
						},
					},
				},
			},
			Patches: map[string][]dalec.PatchSpec{
				"src": {
					{
						Source: "patches",
						Path:   "${PATCH_ONE}",
						Strip:  &strip,
					},
					{
						Source: "patches",
						Path:   "${PATCH_TWO}",
						Strip:  &strip,
					},
				},
			},
			Build: dalec.ArtifactBuild{
				Steps: []dalec.BuildStep{
					{Command: "grep -qx 'patched first' src/first.txt"},
					{Command: "grep -qx 'patched second' src/second.txt"},
				},
			},
		}

		testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
			solveT(ctx, t, gwc, newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(targetCfg.Package)))
		})
	})
}

// testSourceOutputAppliesGomodEdits verifies that spec preprocessing (gomod
// replace directives) is applied when producing the deb source package output.
// The handler previously skipped Preprocess, silently emitting a source package
// missing the generated gomod patch.
func testSourceOutputAppliesGomodEdits(ctx context.Context, t *testing.T, targetCfg targetConfig) {
	if !strings.HasSuffix(targetCfg.Package, "/deb") {
		t.Skip("source-package preprocessing check only implemented for deb /dsc")
	}
	sourceTarget := strings.TrimSuffix(targetCfg.Package, "/deb") + "/dsc"

	spec := &dalec.Spec{
		Name:        "test-dalec-dsc-preprocess",
		Version:     "0.0.1",
		Revision:    "1",
		License:     "MIT",
		Description: "gomod edits must be preprocessed into the source package",
		Sources: map[string]dalec.Source{
			"src": {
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
							// go 1.18 so `go mod tidy` (run by Preprocess) works on
							// distros shipping older Go toolchains (e.g. Jammy's 1.18).
							"go.mod": {Contents: "module testgomodsource\n\ngo 1.18\n\nrequire github.com/cpuguy83/tar2go v0.3.1\n"},
							"go.sum": {Contents: gomodFixtureSum},
						},
					},
				},
			},
		},
		Dependencies: &dalec.PackageDependencies{
			Build: map[string]dalec.PackageConstraints{
				targetCfg.GetPackage("golang"): {},
			},
		},
	}

	testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
		res := solveT(ctx, t, gwc, newSolveRequest(withSpec(ctx, t, spec), withBuildTarget(sourceTarget)))

		// Pull dalec-changes.patch out of the source package and confirm the
		// gomod replace directive made it in (i.e. Preprocess ran).
		st := llb.Image("alpine:latest").
			Run(dalec.ShArgs("apk add --no-cache tar xz")).Root().
			Run(
				dalec.ShArgs(`set -e; mkdir -p /out /x; for f in /src/*.debian.tar.xz; do tar -xJf "$f" -C /x; done; cp /x/debian/patches/dalec-changes.patch /out/patch`),
				llb.AddMount("/src", resultToState(t, res), llb.Readonly),
			).AddMount("/out", llb.Scratch())

		def, err := st.Marshal(ctx)
		assert.NilError(t, err)
		out, err := gwc.Solve(ctx, gwclient.SolveRequest{Definition: def.ToPB(), Evaluate: true})
		assert.NilError(t, err)

		patch := string(readFile(ctx, t, "patch", out))
		assert.Check(t, strings.Contains(patch, "replace github.com/cpuguy83/tar2go"),
			"source package patch must contain the gomod replace directive (Preprocess must run for source packages), got:\n%s", patch)
	})
}
