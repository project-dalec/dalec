package dalec

import (
	"context"
	goerrors "errors"
	"net/url"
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

	// mavenFetchArgv0 is the name the fetch script runs as ($0).
	mavenFetchArgv0 = "dalec-maven-fetch"

	defaultMavenLockFile      = "maven.lock"
	defaultMavenRepositoryURL = "https://repo1.maven.org/maven2"
)

// mavenFetchScript downloads every file listed in a lock file into a Maven
// local repository and checks each file against its sha256 in the lock file.
// Arguments: the lock file, the repository directory and the base URL of the
// remote repository. See [GeneratorMaven] for the lock file format.
const mavenFetchScript = `set -eu
lock="$1" repo="$2" url="${3%/}"
command -v curl >/dev/null 2>&1 || {
    echo "maven: curl is required to fetch the files listed in $lock; add curl to the build dependencies" >&2
    exit 1
}
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fail() {
    echo "maven lock file $lock: $*" >&2
    exit 1
}
n=0
while read -r sum path rest || [ -n "$sum" ]; do
    case "$sum" in "" | "#"*) continue ;; esac
    [ -z "$rest" ] || fail "invalid line: $sum $path $rest"
    case "$sum" in *[!0-9a-fA-F]*) fail "invalid sha256: $sum" ;; esac
    [ "${#sum}" -eq 64 ] || fail "invalid sha256: $sum"
    case "/$path/" in
    //* | *//* | */./* | */../* | *[!A-Za-z0-9._+~/-]*) fail "invalid path: $path" ;;
    esac
    printf '%s  %s\n' "$sum" "$path" >>"$tmp/sha256sums"
    printf 'url = "%s/%s"\noutput = "%s/%s"\n' "$url" "$path" "$repo" "$path" >>"$tmp/curl.conf"
    n=$((n + 1))
done <"$lock"
[ "$n" -gt 0 ] || fail "no files listed"
mkdir -p "$repo"
# --parallel needs curl 7.66 and --retry-all-errors 7.71; older curl fetches one file at a time.
set -- --retry 5
if curl --disable --parallel --retry-all-errors --version >/dev/null 2>&1; then
    set -- "$@" --retry-all-errors --parallel --parallel-max 8
fi
curl --disable --fail --fail-early --silent --show-error --location --create-dirs "$@" --config "$tmp/curl.conf"
cd "$repo"
if ! sha256sum -c "$tmp/sha256sums" >"$tmp/check.log" 2>&1; then
    grep -v ': OK$' "$tmp/check.log" >&2 || true
    fail "checksum mismatch"
fi
echo "maven: fetched $n files listed in $lock"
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

func (g *GeneratorMaven) lockFile() string {
	if g.LockFile == "" {
		return defaultMavenLockFile
	}
	return g.LockFile
}

func (g *GeneratorMaven) repositoryURL() string {
	if g.RepositoryURL == "" {
		return defaultMavenRepositoryURL
	}
	return g.RepositoryURL
}

func (g *GeneratorMaven) validate() error {
	if g == nil {
		return nil
	}

	var errs []error
	if g.LockFile != "" && !filepath.IsLocal(g.LockFile) {
		errs = append(errs, errors.Errorf("lock_file must be a relative path inside the source: %q", g.LockFile))
	}
	if g.RepositoryURL != "" {
		if err := validateMavenRepositoryURL(g.RepositoryURL); err != nil {
			errs = append(errs, errors.Wrap(err, "repository_url"))
		}
	}
	return goerrors.Join(errs...)
}

func validateMavenRepositoryURL(s string) error {
	// The URL is written to a curl config file, so keep it to plain characters.
	if strings.ContainsAny(s, "\"\\ \t\r\n") {
		return errors.Errorf("invalid character in %q", s)
	}
	u, err := url.Parse(s)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.Errorf("must be an http or https URL: %q", s)
	}
	return nil
}

// withMaven downloads the files listed in the generator's lock file into the
// Maven repository held by the input state.
func withMaven(g *SourceGenerator, srcSt, worker llb.State, subPath string, opts ...llb.ConstraintsOpt) func(llb.State) llb.State {
	return func(in llb.State) llb.State {
		const workDir = "/work/src"
		lockFile := filepath.Join(workDir, subPath, g.Subpath, g.Maven.lockFile())

		return worker.Run(
			llb.Args([]string{"/bin/sh", "-c", mavenFetchScript, mavenFetchArgv0, lockFile, mavenRepoDir, g.Maven.repositoryURL()}),
			llb.AddMount(workDir, srcSt, llb.Readonly),
			WithConstraints(opts...),
			g.Maven._sourceMap.GetLocation(in),
		).AddMount(mavenRepoDir, in)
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
// every file listed in the lock files of the spec's maven generators.
// If there are no sources with a maven generator, this will return a nil state.
func (s *Spec) MavenDeps(sOpt SourceOpts, worker llb.State, opts ...llb.ConstraintsOpt) *llb.State {
	sources := s.mavenSources()
	if len(sources) == 0 {
		return nil
	}

	// Use the patched sources in case a patch changes a lock file.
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
