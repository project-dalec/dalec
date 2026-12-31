package dalec

import (
	"context"
	goerrors "errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/goccy/go-yaml/ast"
	"github.com/moby/buildkit/client/llb"
	"github.com/pkg/errors"
)

const (
	// mavenRepoDir is where the maven generator assembles the Maven local repository.
	mavenRepoDir = "/maven/repository"

	// mavenResolveArgv0 is the name the resolve script runs as ($0).
	mavenResolveArgv0 = "dalec-maven-resolve"

	defaultMavenGoal = "dependency:go-offline"
)

// mavenResolveScript runs mvn with the Maven local repository given as its
// first argument and the rest of its arguments, so that the goals resolve the
// project's dependencies and plugins into that repository.
//
// It then deletes the files Maven writes to track where each file came from and
// when it last checked for updates. They hold timestamps, and in offline mode
// Maven refuses a file that its tracking says came from a repository the build
// does not use, even though the file is there.
const mavenResolveScript = `set -eu
repo="$1"
shift
command -v mvn >/dev/null 2>&1 || {
    echo "maven: mvn is required to resolve dependencies; add maven and a JDK to the build dependencies" >&2
    exit 1
}
mvn --batch-mode "-Dmaven.repo.local=$repo" "$@"
find "$repo" -type f \( -name _remote.repositories -o -name '*.lastUpdated' -o -name resolver-status.properties \) -exec rm -f {} +
`

func (s *Source) isMaven() bool {
	for _, gen := range s.Generate {
		if gen.Maven != nil {
			return true
		}
	}
	return false
}

// HasMavens returns true if any of the sources in the spec have a maven generator.
func (s *Spec) HasMavens() bool {
	for _, src := range s.Sources {
		if src.isMaven() {
			return true
		}
	}
	return false
}

func (g *GeneratorMaven) paths() []string {
	if len(g.Paths) == 0 {
		return []string{"."}
	}
	return g.Paths
}

func (g *GeneratorMaven) goals() []string {
	if len(g.Goals) == 0 {
		return []string{defaultMavenGoal}
	}
	return g.Goals
}

func (g *GeneratorMaven) validate() error {
	if g == nil {
		return nil
	}

	var errs []error
	for i, p := range g.Paths {
		if !filepath.IsLocal(p) {
			errs = append(errs, errors.Errorf("paths[%d] must be a relative path inside the source: %q", i, p))
		}
	}
	for i, goal := range g.Goals {
		if goal == "" || strings.HasPrefix(goal, "-") {
			errs = append(errs, errors.Errorf("goals[%d] must be a Maven goal, not %q; put options in args", i, goal))
		}
	}
	return goerrors.Join(errs...)
}

// withMaven runs the generator's goals in each of its paths, adding what they
// resolve to the Maven local repository held by the input state.
func withMaven(g *SourceGenerator, srcSt, worker llb.State, sourceName string, opts ...llb.ConstraintsOpt) func(llb.State) llb.State {
	return func(in llb.State) llb.State {
		const workDir = "/work/src"

		args := []string{"/bin/sh", "-c", mavenResolveScript, mavenResolveArgv0, mavenRepoDir}
		args = append(args, g.Maven.Args...)
		args = append(args, g.Maven.goals()...)

		for _, p := range g.Maven.paths() {
			in = worker.Run(
				llb.Args(args),
				llb.Dir(filepath.Join(workDir, sourceName, g.Subpath, p)),
				// Not read-only: Maven may write to the project directory. Those changes are dropped.
				llb.AddMount(workDir, srcSt),
				WithConstraints(opts...),
				g.Maven._sourceMap.GetLocation(in),
			).AddMount(mavenRepoDir, in)
		}
		return in
	}
}

func (s *Spec) mavenSources() map[string]Source {
	sources := map[string]Source{}
	for name, src := range s.Sources {
		if src.isMaven() {
			sources[name] = src
		}
	}
	return sources
}

// MavenDeps returns an [llb.State] containing a Maven local repository with
// what the spec's maven generators resolve. The worker needs mvn and a JDK.
// If there are no sources with a maven generator, this will return a nil state.
func (s *Spec) MavenDeps(sOpt SourceOpts, worker llb.State, opts ...llb.ConstraintsOpt) *llb.State {
	sources := s.mavenSources()
	if len(sources) == 0 {
		return nil
	}

	// Use the patched sources in case a patch changes a pom.xml.
	patched := s.getPatchedSources(sOpt, worker, func(name string) bool {
		_, ok := sources[name]
		return ok
	}, opts...)

	deps := llb.Scratch()
	for _, key := range SortMapKeys(patched) {
		genOpts := append(slices.Clip(opts), ProgressGroup("Fetch Maven dependencies for source: "+key))
		for _, gen := range s.Sources[key].Generate {
			if gen.Maven != nil {
				deps = deps.With(withMaven(gen, patched[key], worker, key, genOpts...))
			}
		}
	}

	deps = deps.With(sourceFilter(sOpt, opts...))
	return &deps
}

func (gen *GeneratorMaven) UnmarshalYAML(ctx context.Context, node ast.Node) error {
	type internal GeneratorMaven
	var i internal

	dec := getDecoder(ctx)
	if err := dec.DecodeFromNodeContext(ctx, node, &i); err != nil {
		return errors.Wrap(err, "failed to decode maven generator")
	}

	*gen = GeneratorMaven(i)
	gen._sourceMap = newSourceMap(ctx, node)
	return nil
}
