package deb

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/project-dalec/dalec"
)

// The build script must point MAVEN_REPO_LOCAL at the repository and add the
// Maven options after the spec env, so that MAVEN_ARGS set in the spec does not
// replace them.
func TestBuildScriptMavenArgs(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is required to run the build script")
	}

	for _, tc := range []struct {
		name  string
		env   map[string]string
		extra string
	}{
		{name: "no spec env"},
		{name: "spec env", env: map[string]string{"MAVEN_ARGS": "-DskipTests -Dfoo=bar"}, extra: " -DskipTests -Dfoo=bar"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := &dalec.Spec{
				Sources: map[string]dalec.Source{
					"src": {Generate: []*dalec.SourceGenerator{{Maven: &dalec.GeneratorMaven{}}}},
				},
				Build: dalec.ArtifactBuild{
					Env:   tc.env,
					Steps: []dalec.BuildStep{{Command: `printf '%s\n' "$MAVEN_REPO_LOCAL" "$MAVEN_ARGS"`}},
				},
			}

			cmd := exec.Command("sh", "-c", string(createBuildScript(spec, nil)))
			cmd.Dir = t.TempDir()
			cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("build script failed: %v", err)
			}

			lines := strings.Split(strings.TrimSpace(string(out)), "\n")
			if len(lines) != 2 {
				t.Fatalf("unexpected output: %q", out)
			}
			repo, args := lines[0], lines[1]
			if !strings.HasPrefix(repo, "/") || !strings.HasSuffix(repo, "/"+mavenRepoName) {
				t.Fatalf("MAVEN_REPO_LOCAL = %q, want BUILD_DIR/%s", repo, mavenRepoName)
			}
			if want := "--offline -Dmaven.repo.local=" + repo + tc.extra; args != want {
				t.Fatalf("MAVEN_ARGS = %q, want %q", args, want)
			}
		})
	}
}
