package dalec

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/solver/pb"
	"gotest.tools/v3/assert"
	is "gotest.tools/v3/assert/cmp"
)

func newMavenTestSpec(gens ...*SourceGenerator) *Spec {
	spec := &Spec{
		Sources: map[string]Source{
			"app": {
				Inline: &SourceInline{Dir: &SourceInlineDir{Files: map[string]*SourceInlineFile{
					"pom.xml": {Contents: "<project/>\n"},
				}}},
				Generate: gens,
			},
		},
	}
	spec.FillDefaults()
	return spec
}

// mavenExecs returns the mvn execs in the spec's Maven repository state.
func mavenExecs(t *testing.T, spec *Spec) []*pb.ExecOp {
	t.Helper()

	sOpt := SourceOpts{SourceFilter: func() (SourceFilterConfig, error) {
		return SourceFilterConfig{}, nil
	}}
	st := spec.MavenDeps(sOpt, llb.Scratch())
	assert.Assert(t, st != nil, "expected a maven repository state")

	def, err := st.Marshal(t.Context())
	assert.NilError(t, err)

	var execs []*pb.ExecOp
	for _, dt := range def.Def {
		var op pb.Op
		assert.NilError(t, op.UnmarshalVT(dt))
		e := op.GetExec()
		if args := e.GetMeta().GetArgs(); len(args) > 3 && args[3] == mavenResolveArgv0 {
			execs = append(execs, e)
		}
	}
	return execs
}

func TestMavenDeps(t *testing.T) {
	t.Parallel()

	t.Run("no maven generator", func(t *testing.T) {
		t.Parallel()
		spec := newMavenTestSpec(&SourceGenerator{Gomod: &GeneratorGomod{}})
		assert.Check(t, !spec.HasMavens())
		assert.Check(t, spec.MavenDeps(SourceOpts{}, llb.Scratch()) == nil)
	})

	t.Run("defaults", func(t *testing.T) {
		t.Parallel()
		spec := newMavenTestSpec(&SourceGenerator{Maven: &GeneratorMaven{}})
		assert.Check(t, spec.HasMavens())

		execs := mavenExecs(t, spec)
		assert.Assert(t, is.Len(execs, 1))
		meta := execs[0].GetMeta()
		assert.Check(t, is.DeepEqual(meta.GetArgs(), []string{
			"/bin/sh", "-c", mavenResolveScript, mavenResolveArgv0, mavenRepoDir, defaultMavenGoal,
		}))
		assert.Check(t, is.Equal(meta.GetCwd(), "/work/src/app"))

		var repoIsOutput, srcIsWritable bool
		for _, m := range execs[0].GetMounts() {
			switch m.GetDest() {
			case mavenRepoDir:
				repoIsOutput = m.GetOutput() != int64(pb.SkipOutput)
			case "/work/src":
				srcIsWritable = !m.GetReadonly()
			}
		}
		assert.Check(t, repoIsOutput, "the repository mount should be an output")
		assert.Check(t, srcIsWritable, "mvn may write to the project directory")
	})

	t.Run("subpath, paths, args and goals", func(t *testing.T) {
		t.Parallel()
		spec := newMavenTestSpec(
			&SourceGenerator{Subpath: "sub", Maven: &GeneratorMaven{Paths: []string{"a", "b"}, Args: []string{"-Pdist", "-Dx=a b"}}},
			&SourceGenerator{Maven: &GeneratorMaven{Goals: []string{"dependency:resolve", "dependency:resolve-plugins"}}},
		)

		got := map[string][]string{}
		for _, e := range mavenExecs(t, spec) {
			got[e.GetMeta().GetCwd()] = e.GetMeta().GetArgs()[4:]
		}
		assert.Check(t, is.DeepEqual(got, map[string][]string{
			"/work/src/app/sub/a": {mavenRepoDir, "-Pdist", "-Dx=a b", defaultMavenGoal},
			"/work/src/app/sub/b": {mavenRepoDir, "-Pdist", "-Dx=a b", defaultMavenGoal},
			"/work/src/app":       {mavenRepoDir, "dependency:resolve", "dependency:resolve-plugins"},
		}))
	})
}

func TestGeneratorMavenValidate(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		gen     GeneratorMaven
		wantErr string
	}{
		{name: "defaults"},
		{name: "paths, args and goals", gen: GeneratorMaven{Paths: []string{".", "sub/dir"}, Args: []string{"-Pdist", "-Dx=y"}, Goals: []string{"dependency:resolve", "dependency:resolve-plugins"}}},
		{name: "absolute path", gen: GeneratorMaven{Paths: []string{"/app"}}, wantErr: "paths[0]"},
		{name: "path outside the source", gen: GeneratorMaven{Paths: []string{".", "../app"}}, wantErr: "paths[1]"},
		{name: "empty path", gen: GeneratorMaven{Paths: []string{""}}, wantErr: "paths[0]"},
		{name: "option as a goal", gen: GeneratorMaven{Goals: []string{"-Pdist"}}, wantErr: "goals[0]"},
		{name: "empty goal", gen: GeneratorMaven{Goals: []string{"dependency:go-offline", ""}}, wantErr: "goals[1]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := (&SourceGenerator{Maven: &tc.gen}).Validate()
			if tc.wantErr == "" {
				assert.NilError(t, err)
				return
			}
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// fakeMvn records its arguments and writes what Maven writes to a local repository.
const fakeMvn = `#!/bin/sh
set -eu
printf '%s\n' "$@" >"$FAKE_MVN_ARGS"
for arg in "$@"; do
    case "$arg" in -Dmaven.repo.local=*) repo="${arg#*=}" ;; esac
done
mkdir -p "$repo/org/example/lib/1.0"
cd "$repo/org/example/lib"
touch 1.0/lib-1.0.jar 1.0/lib-1.0.pom 1.0/_remote.repositories 1.0/lib-1.0.jar.lastUpdated maven-metadata-central.xml resolver-status.properties
`

func TestMavenResolveScript(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is required to run the script")
	}

	bin := t.TempDir()
	assert.NilError(t, os.WriteFile(filepath.Join(bin, "mvn"), []byte(fakeMvn), 0o755))

	t.Run("resolves and removes tracking files", func(t *testing.T) {
		t.Parallel()
		repo := filepath.Join(t.TempDir(), "repository")
		argsFile := filepath.Join(t.TempDir(), "args")

		cmd := exec.Command("sh", "-c", mavenResolveScript, mavenResolveArgv0, repo, "-Pdist", "-Dx=a b", defaultMavenGoal)
		cmd.Env = []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "FAKE_MVN_ARGS=" + argsFile}
		out, err := cmd.CombinedOutput()
		assert.NilError(t, err, string(out))

		args, err := os.ReadFile(argsFile)
		assert.NilError(t, err)
		assert.Check(t, is.DeepEqual(strings.Split(strings.TrimSuffix(string(args), "\n"), "\n"), []string{
			"--batch-mode", "-Dmaven.repo.local=" + repo, "-Pdist", "-Dx=a b", defaultMavenGoal,
		}))

		var files []string
		err = filepath.WalkDir(repo, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, err := filepath.Rel(repo, p)
			files = append(files, filepath.ToSlash(rel))
			return err
		})
		assert.NilError(t, err)
		assert.Check(t, is.DeepEqual(files, []string{
			"org/example/lib/1.0/lib-1.0.jar",
			"org/example/lib/1.0/lib-1.0.pom",
			"org/example/lib/maven-metadata-central.xml",
		}))
	})

	t.Run("no mvn", func(t *testing.T) {
		t.Parallel()
		cmd := exec.Command("sh", "-c", mavenResolveScript, mavenResolveArgv0, t.TempDir(), defaultMavenGoal)
		cmd.Env = []string{"PATH=" + t.TempDir()}
		out, err := cmd.CombinedOutput()
		assert.Check(t, err != nil, "expected the script to fail without mvn")
		assert.Check(t, is.Contains(string(out), "mvn is required"))
	})
}
