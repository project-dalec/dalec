package deb

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/project-dalec/dalec"
)

// The build script must add the Maven options after the spec env,
// so that MAVEN_ARGS set in the spec does not replace them.
func TestBuildScriptMavenArgs(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is required to run the build script")
	}

	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{name: "no spec env", want: "/" + mavenRepoName},
		{name: "spec env", env: map[string]string{"MAVEN_ARGS": "-DskipTests -Dfoo=bar"}, want: "/" + mavenRepoName + " -DskipTests -Dfoo=bar"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := &dalec.Spec{
				Sources: map[string]dalec.Source{
					"src": {Generate: []*dalec.SourceGenerator{{Maven: &dalec.GeneratorMaven{}}}},
				},
				Build: dalec.ArtifactBuild{
					Env:   tc.env,
					Steps: []dalec.BuildStep{{Command: `printf '%s\n' "$MAVEN_ARGS"`}},
				},
			}

			cmd := exec.Command("sh", "-c", string(createBuildScript(spec, nil)))
			cmd.Dir = t.TempDir()
			cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("build script failed: %v", err)
			}

			got := strings.TrimSpace(string(out))
			if !strings.HasPrefix(got, "--offline -Dmaven.repo.local=/") || !strings.HasSuffix(got, tc.want) || strings.Count(got, "--offline") != 1 {
				t.Fatalf("MAVEN_ARGS = %q, want --offline -Dmaven.repo.local=BUILD_DIR%s", got, tc.want)
			}
		})
	}
}
