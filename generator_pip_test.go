package dalec

import (
	"context"
	"strings"
	"testing"

	"github.com/moby/buildkit/client/llb"
)

func TestPipDepsDownloadFlags(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		gen     GeneratorPip
		want    []string
		notWant []string
	}{
		{
			name:    "source distributions only by default",
			gen:     GeneratorPip{},
			want:    []string{"--no-binary=:all:", " setuptools wheel"},
			notWant: []string{"--require-hashes"},
		},
		{
			name:    "required hashes fetch only what the requirements file pins",
			gen:     GeneratorPip{RequireHashes: true},
			want:    []string{"--no-binary=:all:", "--require-hashes"},
			notWant: []string{"setuptools"},
		},
		{
			name:    "wheels with required hashes",
			gen:     GeneratorPip{AllowWheels: true, RequireHashes: true},
			want:    []string{"--require-hashes"},
			notWant: []string{"--no-binary", "setuptools"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			gen := tc.gen
			spec := &Spec{
				Sources: map[string]Source{
					"src": {
						Inline: &SourceInline{
							Dir: &SourceInlineDir{
								Files: map[string]*SourceInlineFile{
									"requirements.txt": {Contents: "certifi==2024.8.30\n"},
								},
							},
						},
						Generate: []*SourceGenerator{{Pip: &gen}},
					},
				},
			}

			st := spec.PipDeps(SourceOpts{}, llb.Scratch())
			if st == nil {
				t.Fatal("pip generator returned nil state")
			}

			cmd := pipDownloadCommand(context.Background(), t, *st)
			for _, s := range tc.want {
				if !strings.Contains(cmd, s) {
					t.Errorf("expected pip command to contain %q, got %q", s, cmd)
				}
			}
			for _, s := range tc.notWant {
				if strings.Contains(cmd, s) {
					t.Errorf("expected pip command not to contain %q, got %q", s, cmd)
				}
			}
		})
	}
}

func pipDownloadCommand(ctx context.Context, t *testing.T, st llb.State) string {
	t.Helper()

	for _, op := range sourceOpsFromState(ctx, t, st) {
		exec := op.GetExec()
		if exec == nil {
			continue
		}
		if cmd := strings.Join(exec.Meta.Args, " "); strings.Contains(cmd, "--requirement=") {
			return cmd
		}
	}

	t.Fatal("expected pip download exec")
	return ""
}
