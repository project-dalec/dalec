package dalec

import (
	"bytes"
	"crypto/sha256"
	"fmt"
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
			"deps": {
				Inline: &SourceInline{Dir: &SourceInlineDir{Files: map[string]*SourceInlineFile{
					"maven.lock": {Contents: "# no files\n"},
				}}},
				Generate: gens,
			},
		},
	}
	spec.FillDefaults()
	return spec
}

// mavenFetchExecs returns the fetch execs in the spec's Maven repository state.
func mavenFetchExecs(t *testing.T, spec *Spec) []*pb.ExecOp {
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
		if args := e.GetMeta().GetArgs(); len(args) > 3 && args[3] == mavenFetchArgv0 {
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

		execs := mavenFetchExecs(t, spec)
		assert.Assert(t, is.Len(execs, 1))
		assert.Check(t, is.DeepEqual(execs[0].GetMeta().GetArgs(), []string{
			"/bin/sh", "-c", mavenFetchScript, mavenFetchArgv0,
			"/work/src/deps/maven.lock", mavenRepoDir, defaultMavenRepositoryURL,
		}))

		var repoIsOutput, srcIsReadonly bool
		for _, m := range execs[0].GetMounts() {
			switch m.GetDest() {
			case mavenRepoDir:
				repoIsOutput = m.GetOutput() != int64(pb.SkipOutput)
			case "/work/src":
				srcIsReadonly = m.GetReadonly()
			}
		}
		assert.Check(t, repoIsOutput, "the repository mount should be an output")
		assert.Check(t, srcIsReadonly, "the source mount should be read-only")
	})

	t.Run("subpath, lock file and repository URL", func(t *testing.T) {
		t.Parallel()
		spec := newMavenTestSpec(
			&SourceGenerator{Subpath: "sub", Maven: &GeneratorMaven{LockFile: "m2.lock"}},
			&SourceGenerator{Maven: &GeneratorMaven{RepositoryURL: "https://maven.example.test/maven2/"}},
		)

		got := map[string]string{}
		for _, e := range mavenFetchExecs(t, spec) {
			args := e.GetMeta().GetArgs()
			got[args[4]] = args[6]
		}
		assert.Check(t, is.DeepEqual(got, map[string]string{
			"/work/src/deps/sub/m2.lock": defaultMavenRepositoryURL,
			"/work/src/deps/maven.lock":  "https://maven.example.test/maven2/",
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
		{name: "lock file in a subdirectory", gen: GeneratorMaven{LockFile: "locks/maven.lock"}},
		{name: "https repository", gen: GeneratorMaven{RepositoryURL: "https://maven.example.test/maven2"}},
		{name: "absolute lock file", gen: GeneratorMaven{LockFile: "/maven.lock"}, wantErr: "lock_file"},
		{name: "lock file outside the source", gen: GeneratorMaven{LockFile: "../maven.lock"}, wantErr: "lock_file"},
		{name: "repository without a scheme", gen: GeneratorMaven{RepositoryURL: "maven.example.test/maven2"}, wantErr: "repository_url"},
		{name: "unsupported scheme", gen: GeneratorMaven{RepositoryURL: "ftp://maven.example.test/maven2"}, wantErr: "repository_url"},
		{name: "quote in repository", gen: GeneratorMaven{RepositoryURL: `https://maven.example.test/"maven2`}, wantErr: "repository_url"},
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

func TestMavenFetchScript(t *testing.T) {
	t.Parallel()

	for _, tool := range []string{"sh", "curl", "sha256sum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required for this test: %v", tool, err)
		}
	}

	sum := func(s string) string {
		return fmt.Sprintf("%x", sha256.Sum256([]byte(s)))
	}

	// A file:// URL stands in for the remote Maven repository.
	remote := t.TempDir()
	files := map[string]string{
		"org/example/lib/1.0/lib-1.0.jar": "jar contents",
		"org/example/lib/1.0/lib-1.0.pom": "pom contents",
	}
	var lock strings.Builder
	lock.WriteString("# org.example:lib:1.0\n\n")
	for _, p := range SortMapKeys(files) {
		assert.NilError(t, os.MkdirAll(filepath.Join(remote, filepath.Dir(p)), 0o755))
		assert.NilError(t, os.WriteFile(filepath.Join(remote, p), []byte(files[p]), 0o644))
		fmt.Fprintf(&lock, "%s  %s\n", sum(files[p]), p)
	}

	fetch := func(t *testing.T, lockContents string, env ...string) (string, string, error) {
		t.Helper()
		dir := t.TempDir()
		lockFile := filepath.Join(dir, "maven.lock")
		assert.NilError(t, os.WriteFile(lockFile, []byte(lockContents), 0o644))
		repo := filepath.Join(dir, "repository")

		var stderr bytes.Buffer
		cmd := exec.Command("sh", "-c", mavenFetchScript, mavenFetchArgv0, lockFile, repo, "file://"+remote+"/")
		cmd.Env = append(os.Environ(), env...)
		cmd.Stderr = &stderr
		err := cmd.Run()
		return repo, stderr.String(), err
	}

	checkRepo := func(t *testing.T, repo string) {
		t.Helper()
		for p, contents := range files {
			dt, err := os.ReadFile(filepath.Join(repo, p))
			assert.NilError(t, err)
			assert.Check(t, is.Equal(string(dt), contents))
		}
	}

	t.Run("curl without --parallel", func(t *testing.T) {
		t.Parallel()
		curl, err := exec.LookPath("curl")
		assert.NilError(t, err)

		// Stand in for curl older than 7.66, which rejects --parallel.
		bin := t.TempDir()
		shim := fmt.Sprintf("#!/bin/sh\nfor arg; do [ \"$arg\" != --parallel ] || exit 2; done\nexec %q \"$@\"\n", curl)
		assert.NilError(t, os.WriteFile(filepath.Join(bin, "curl"), []byte(shim), 0o755))

		repo, stderr, err := fetch(t, lock.String(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		assert.NilError(t, err, stderr)
		checkRepo(t, repo)
	})

	t.Run("fetches and verifies every file", func(t *testing.T) {
		t.Parallel()
		// Leave out the final newline: the last line must still be read.
		repo, stderr, err := fetch(t, strings.TrimSuffix(lock.String(), "\n"))
		assert.NilError(t, err, stderr)
		checkRepo(t, repo)
	})

	t.Run("no curl", func(t *testing.T) {
		t.Parallel()
		_, stderr, err := fetch(t, lock.String(), "PATH="+t.TempDir())
		assert.Check(t, err != nil, "expected the fetch to fail")
		assert.Check(t, is.Contains(stderr, "curl is required"))
	})

	for _, tc := range []struct {
		name, lock, wantErr string
	}{
		{name: "checksum mismatch", lock: sum("other") + "  org/example/lib/1.0/lib-1.0.jar\n", wantErr: "checksum mismatch"},
		{name: "parent directory", lock: sum("x") + "  org/../../outside.jar\n", wantErr: "invalid path"},
		{name: "absolute path", lock: sum("x") + "  /tmp/outside.jar\n", wantErr: "invalid path"},
		{name: "short sha256", lock: "0123abcd  org/example/lib/1.0/lib-1.0.jar\n", wantErr: "invalid sha256"},
		{name: "extra field", lock: sum("x") + "  a.jar b.jar\n", wantErr: "invalid line"},
		{name: "no files", lock: "# nothing to fetch\n", wantErr: "no files listed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, stderr, err := fetch(t, tc.lock)
			assert.Check(t, err != nil, "expected the fetch to fail")
			assert.Check(t, is.Contains(stderr, tc.wantErr))
		})
	}
}
