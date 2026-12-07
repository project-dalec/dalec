package test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/moby/buildkit/exporter/containerimage/exptypes"
	gwclient "github.com/moby/buildkit/frontend/gateway/client"
	"github.com/project-dalec/dalec"
	"github.com/project-dalec/dalec/frontend"
	"github.com/project-dalec/dalec/targets/linux/deb/ubuntu"
	"gotest.tools/v3/assert"
)

func TestNamedImages(t *testing.T) {
	for _, distro := range []string{"azlinux3", "jammy"} {
		t.Run(distro, func(t *testing.T) {
			for _, name := range []string{"primary", "tools", "dependent", "custom-base", "custom-base-dependent", "all", ""} {
				t.Run("image="+name, func(t *testing.T) {
					ctx := startTestSpan(baseCtx, t)
					spec := namedImagesSpec(t, distro)
					target := distro + "/container"
					if name != "" {
						target += "/" + name
					}
					testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
						res := solveT(ctx, t, gwc, newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target)))
						var img dalec.DockerImageSpec
						assert.NilError(t, json.Unmarshal(res.Metadata[exptypes.ExporterImageConfigKey], &img))
						if name == "" {
							assert.DeepEqual(t, img.Config.Entrypoint, []string{"/default"})
						} else {
							assert.DeepEqual(t, img.Config.Entrypoint, []string{"/" + name})
							_, inherited := img.Config.Labels["default-only"]
							assert.Assert(t, !inherited)
						}
					})
				})
			}
		})
	}
}

func TestNamedDebImageDefaultBase(t *testing.T) {
	ctx := startTestSpan(baseCtx, t)
	spec := namedImagesSpec(t, "jammy")
	testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
		packages := reqToState(ctx, gwc, newSolveRequest(
			withSpec(ctx, t, &spec), withBuildTarget("jammy/deb"),
		), t)
		selected, err := spec.WithNamedImage("jammy", "dependent")
		assert.NilError(t, err)
		sOpt, err := frontend.SourceOptFromClient(ctx, gwc, nil)
		assert.NilError(t, err)
		cfg := *ubuntu.JammyConfig
		cfg.BasePackages = nil
		state := cfg.BuildContainer(ctx, gwc, sOpt, selected, "jammy", packages)
		def, err := state.Marshal(ctx)
		assert.NilError(t, err)
		res := solveT(ctx, t, gwc, gwclient.SolveRequest{Definition: def.ToPB(), Evaluate: true})
		assert.Equal(t, string(readFile(ctx, t, "/usr/bin/primary", res)), "primary")
		assert.Equal(t, string(readFile(ctx, t, "/usr/bin/extra", res)), "extra")
		ref, err := res.SingleRef()
		assert.NilError(t, err)
		_, err = ref.StatFile(ctx, gwclient.StatRequest{Path: "/usr/bin/tools"})
		assert.Assert(t, err != nil, "the unselected unrelated package must not be installed")
	})
}

func TestNamedImageUnknownTargets(t *testing.T) {
	for _, distro := range []string{"azlinux3", "jammy", "windowscross"} {
		t.Run(distro, func(t *testing.T) {
			ctx := startTestSpan(baseCtx, t)
			spec := namedImagesSpec(t, distro)
			if distro == "windowscross" {
				spec.Tests = nil
				spec.Dependencies = nil
				target := spec.Targets[distro]
				target.Tests = nil
				target.Images = map[string]dalec.NamedImage{"primary": {}}
				spec.Targets[distro] = target
			}
			for _, suffix := range []string{"missing", "primary/typo"} {
				t.Run(suffix, func(t *testing.T) {
					target := distro + "/container/" + suffix
					testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
						_, err := gwc.Solve(ctx, newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(target)))
						assert.ErrorContains(t, err, "no such handler")
					})
				})
			}
		})
	}
}

func namedImagesSpec(t *testing.T, distro string) dalec.Spec {
	base := "docker.io/library/ubuntu:jammy"
	if distro == "azlinux3" {
		base = "mcr.microsoft.com/azurelinux/base/core:3.0"
	}
	spec := testLinuxSpec(t, dalec.Spec{
		Name: "named-image-test",
		Sources: map[string]dalec.Source{
			"primary": {Inline: &dalec.SourceInline{File: &dalec.SourceInlineFile{Contents: "primary"}}},
			"tools":   {Inline: &dalec.SourceInline{File: &dalec.SourceInlineFile{Contents: "tools"}}},
			"extra":   {Inline: &dalec.SourceInline{File: &dalec.SourceInlineFile{Contents: "extra"}}},
		},
		Artifacts: dalec.Artifacts{Binaries: map[string]dalec.ArtifactConfig{"primary": {}}},
		Image: &dalec.ImageConfig{
			Entrypoint: "/default",
			Labels:     map[string]string{"default-only": "yes"},
		},
		Tests: []*dalec.TestSpec{{
			Name:  "root baseline",
			Files: map[string]dalec.FileCheckOutput{"/etc/os-release": {}},
		}},
	})
	files := func(primary, tools, extra bool) []*dalec.TestSpec {
		return []*dalec.TestSpec{{
			Name: "image package selection",
			Files: map[string]dalec.FileCheckOutput{
				"/usr/bin/primary": {NotExist: !primary},
				"/usr/bin/tools":   {NotExist: !tools},
				"/usr/bin/extra":   {NotExist: !extra},
			},
		}}
	}
	spec.Targets = map[string]dalec.Target{distro: {
		Packages: map[string]dalec.SubPackage{
			"tools": {
				Name:        "custom-tools",
				Description: "Standalone tools",
				Artifacts:   &dalec.Artifacts{Binaries: map[string]dalec.ArtifactConfig{"tools": {}}},
			},
			"extra": {
				Description: "Extra with primary dependency",
				Artifacts:   &dalec.Artifacts{Binaries: map[string]dalec.ArtifactConfig{"extra": {}}},
				Dependencies: &dalec.SubPackageDependencies{Runtime: dalec.PackageDependencyList{
					spec.Name: {},
				}},
			},
		},
		Tests: []*dalec.TestSpec{{
			Name:  "target baseline",
			Files: map[string]dalec.FileCheckOutput{"/etc/os-release": {}},
		}},
		Images: map[string]dalec.NamedImage{
			"primary": {
				ImageConfig: dalec.ImageConfig{Entrypoint: "/primary"},
				Packages:    []string{spec.Name},
				Tests:       files(true, false, false),
			},
			"tools": {
				ImageConfig: dalec.ImageConfig{Entrypoint: "/tools"},
				Packages:    []string{"custom-tools"},
				Tests:       files(false, true, false),
			},
			"dependent": {
				ImageConfig: dalec.ImageConfig{Entrypoint: "/dependent"},
				Packages:    []string{spec.Name + "-extra"},
				Tests:       files(true, false, true),
			},
			"custom-base": {
				ImageConfig: dalec.ImageConfig{
					Entrypoint: "/custom-base",
					Base:       base,
					Post: &dalec.PostInstall{Symlinks: map[string]dalec.SymlinkTarget{
						"/usr/bin/tools": {Paths: []string{"/tools-link"}},
					}},
				},
				Packages: []string{"custom-tools"},
				Tests: append(files(false, true, false), &dalec.TestSpec{
					Name: "image post-install configuration",
					Files: map[string]dalec.FileCheckOutput{
						"/tools-link": {CheckOutput: dalec.CheckOutput{Equals: "tools"}},
					},
				}),
			},
			"custom-base-dependent": {
				ImageConfig: dalec.ImageConfig{Entrypoint: "/custom-base-dependent", Base: base},
				Packages:    []string{spec.Name + "-extra"},
				Tests:       files(true, false, true),
			},
			"all": {
				ImageConfig: dalec.ImageConfig{Entrypoint: "/all"},
				Tests:       files(true, true, true),
			},
		},
	}}
	return spec
}

func TestNamedWindowsEmptyPackageBuild(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("build-fails=%t", fail), func(t *testing.T) {
			ctx := startTestSpan(baseCtx, t)
			spec := namedImagesSpec(t, "windowscross")
			spec.Dependencies = nil
			spec.Tests = nil
			spec.Targets = map[string]dalec.Target{"windowscross": {
				Packages: map[string]dalec.SubPackage{
					"empty": {Description: "No binary artifacts"},
				},
				Images: map[string]dalec.NamedImage{
					"empty": {Packages: []string{spec.Name + "-empty"}},
				},
			}}
			if fail {
				spec.Build.Steps = []dalec.BuildStep{{Command: "exit 42"}}
			}
			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				sr := newSolveRequest(
					withSpec(ctx, t, &spec),
					withBuildTarget("windowscross/container/empty"),
					withWindowsAmd64,
				)
				sr.Evaluate = true
				res, err := gwc.Solve(ctx, sr)
				if fail {
					assert.ErrorContains(t, err, "exit code: 42")
					return
				}
				assert.NilError(t, err)
				ref, err := res.SingleRef()
				assert.NilError(t, err)
				_, err = ref.StatFile(ctx, gwclient.StatRequest{Path: "/Windows/System32/primary"})
				assert.Assert(t, err != nil, "the unselected primary binary must not be copied")
			})
		})
	}
}

func TestNamedWindowsImages(t *testing.T) {
	for _, name := range []string{"tools", "all", ""} {
		t.Run("image="+name, func(t *testing.T) {
			ctx := startTestSpan(baseCtx, t)
			spec := namedImagesSpec(t, "windowscross")
			spec.Dependencies = nil
			spec.Tests = nil
			target := spec.Targets["windowscross"]
			target.Tests = nil
			delete(target.Packages, "extra")
			target.Images = map[string]dalec.NamedImage{
				"tools": {
					ImageConfig: dalec.ImageConfig{Entrypoint: "/tools"},
					Packages:    []string{"custom-tools"},
				},
				"all": {ImageConfig: dalec.ImageConfig{Entrypoint: "/all"}},
			}
			spec.Targets["windowscross"] = target
			buildTarget := "windowscross/container"
			if name != "" {
				buildTarget += "/" + name
			}
			testEnv.RunTest(ctx, t, func(ctx context.Context, gwc gwclient.Client) {
				res := solveT(ctx, t, gwc, newSolveRequest(withSpec(ctx, t, &spec), withBuildTarget(buildTarget), withWindowsAmd64))
				ref, err := res.SingleRef()
				assert.NilError(t, err)
				data, err := ref.ReadFile(ctx, gwclient.ReadRequest{Filename: "/Windows/System32/tools"})
				assert.NilError(t, err)
				assert.Equal(t, string(data), "tools")
				var img dalec.DockerImageSpec
				assert.NilError(t, json.Unmarshal(res.Metadata[exptypes.ExporterImageConfigKey], &img))
				if name != "" {
					assert.DeepEqual(t, img.Config.Entrypoint, []string{"/" + name})
					_, inherited := img.Config.Labels["default-only"]
					assert.Assert(t, !inherited)
				}
				_, err = ref.StatFile(ctx, gwclient.StatRequest{Path: "/Windows/System32/primary"})
				if name == "tools" {
					assert.Assert(t, err != nil)
				} else {
					assert.NilError(t, err)
				}
			})
		})
	}
}
