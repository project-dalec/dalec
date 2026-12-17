package dalec

import (
	_ "embed"
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/mod/module"

	"github.com/moby/buildkit/client/llb"
	"github.com/pkg/errors"
)

//go:embed scripts/gomod-patch.sh
var gomodPatchScript string

const (
	// Gomod preprocessing constants
	gomodPatchSourcePrefix = "__gomod_patch_"
	gomodPatchFilename     = "gomod.patch"
	gomodFilename          = "go.mod"
	gosumFilename          = "go.sum"
	defaultGitUsername     = "git"
	gomodWorkDir           = "/work/src"
	gomodPatchOutputDir    = "/tmp/patch-work"
)

// Preprocess performs preprocessing on the spec after loading.
// This includes generating patches for gomod edits and potentially other
// generator-based transformations in the future.
//
// Preprocessing generates LLB states for patches and registers them as context sources
// that can be retrieved later when sources are fetched.
func (s *Spec) Preprocess(sOpt SourceOpts, worker llb.State, opts ...llb.ConstraintsOpt) error {
	for name, source := range SortedMapIter(s.Sources) {
		if err := preprocessGomodMounts(&source, sOpt, worker, opts); err != nil {
			return errors.Wrapf(err, "preprocess mounts for source %q", name)
		}
	}

	if err := s.preprocessGomodEdits(sOpt, worker, opts...); err != nil {
		return errors.Wrap(err, "failed to preprocess gomod edits")
	}

	return nil
}

// Visit nested sources before preparing their parent mount so the parent sees
// the edited contents of any mounts used to generate that source.
func preprocessGomodMounts(source *Source, sOpt SourceOpts, worker llb.State, opts []llb.ConstraintsOpt) error {
	if source.Build != nil {
		return preprocessGomodMounts(&source.Build.Source, sOpt, worker, opts)
	}
	if source.DockerImage == nil || source.DockerImage.Cmd == nil {
		return nil
	}

	cmd := source.DockerImage.Cmd
	if err := preprocessGomodMountList(cmd.Mounts, sOpt, worker, opts); err != nil {
		return err
	}
	for _, step := range cmd.Steps {
		if err := preprocessGomodMountList(step.Mounts, sOpt, worker, opts); err != nil {
			return err
		}
	}

	return nil
}

func preprocessGomodMountList(mounts []SourceMount, sOpt SourceOpts, worker llb.State, opts []llb.ConstraintsOpt) error {
	for i := range mounts {
		mount := &mounts[i]
		if err := preprocessGomodMounts(&mount.Spec, sOpt, worker, opts); err != nil {
			return errors.Wrapf(err, "mount %q", mount.Dest)
		}
		if err := mount.preprocessGomodEdits(sOpt, worker, opts); err != nil {
			return errors.Wrapf(err, "apply gomod edits to mount %q", mount.Dest)
		}
	}

	return nil
}

func (m *SourceMount) preprocessGomodEdits(sOpt SourceOpts, worker llb.State, opts []llb.ConstraintsOpt) error {
	if m.preparedGomod != nil {
		return nil
	}

	var prepared *llb.State
	var credHelper llb.RunOption
	for _, gen := range m.Spec.Generate {
		if gen == nil {
			continue
		}
		editArgs, err := gomodEditArgs(gen.Gomod)
		if err != nil {
			return err
		}
		if editArgs == "" {
			continue
		}

		if prepared == nil {
			if !m.Spec.IsDir() {
				return errors.New("gomod edits require a directory source")
			}
			if sOpt.GitCredHelperOpt != nil {
				credHelper, err = sOpt.GitCredHelperOpt()
				if err != nil {
					return errors.Wrap(err, "get git credential helper")
				}
			}
			// Materialize the selected path and filters as the root of the
			// checkout. Module paths are relative to this root.
			state := m.Spec.ToState("", sOpt, withConstraints(opts), ProgressGroup("Prepare gomod mount: "+m.Dest))
			prepared = &state
		}

		run, err := runGomodEdits(gomodGeneratorOpts{
			sourceName:  m.Dest,
			gen:         gen,
			sourceState: *prepared,
			worker:      worker,
			credHelper:  credHelper,
			extraEnvs:   sOpt.ExtraEnvs,
			constraints: opts,
		}, editArgs, false)
		if err != nil {
			return err
		}
		state := run.GetMount(gomodWorkDir)
		prepared = &state
	}

	m.preparedGomod = prepared
	return nil
}

// preprocessGomodEdits generates patch LLB states for all gomod replace directives
// and registers them as context sources that can be retrieved later.
func (s *Spec) preprocessGomodEdits(sOpt SourceOpts, worker llb.State, opts ...llb.ConstraintsOpt) error {
	gomodSources := s.gomodSources()
	if len(gomodSources) == 0 {
		return nil
	}

	// Get sources with base patches applied
	baseSources := s.getPatchedSources(sOpt, worker, func(name string) bool {
		_, ok := gomodSources[name]
		return ok
	}, opts...)

	credHelper, err := sOpt.GitCredHelperOpt()
	if err != nil {
		return errors.Wrap(err, "failed to get git credential helper")
	}

	// Generate patch states for each source with gomod generators
	for sourceName, src := range gomodSources {
		baseState, ok := baseSources[sourceName]
		if !ok {
			continue
		}

		for _, gen := range src.Generate {
			if gen == nil || gen.Gomod == nil {
				continue
			}

			// Generate patch state (LLB state, not solved bytes)
			patchSt, err := s.generateGomodPatchStateForSource(gomodGeneratorOpts{
				sourceName:  sourceName,
				gen:         gen,
				sourceState: baseState,
				worker:      worker,
				credHelper:  credHelper,
				extraEnvs:   sOpt.ExtraEnvs,
				constraints: opts,
			})
			if err != nil {
				return errors.Wrapf(err, "failed to generate gomod patch state for source %s", sourceName)
			}

			if patchSt == nil {
				// No changes needed
				continue
			}

			// Create internal LLB source with the patch state
			patchSourceName := fmt.Sprintf(gomodPatchSourcePrefix+"%s", sourceName)
			s.Sources[patchSourceName] = Source{
				LLB: newSourceLLB(*patchSt),
			}

			// Inject patch reference into spec.Patches
			// Don't set Path - the patch file is the entire source (single file)
			if s.Patches == nil {
				s.Patches = make(map[string][]PatchSpec)
			}

			strip := 1
			s.Patches[sourceName] = append(s.Patches[sourceName], PatchSpec{
				Source: patchSourceName,
				// Path is empty - the entire source is the patch file
				Strip: &strip,
			})
		}
	}

	return nil
}

// gomodEditArgs generates the list of go mod edit arguments from gomod edits.
// Returns a newline-separated list of arguments that can be safely passed to go mod edit.
func gomodEditArgs(g *GeneratorGomod) (string, error) {
	if g == nil || g.Edits == nil {
		return "", nil
	}

	var args []string

	// Process replace directives
	for _, r := range g.Edits.Replace {
		arg, err := r.goModEditArg()
		if err != nil {
			return "", err
		}
		args = append(args, "-replace="+arg)
	}

	// Process drop-require directives
	for _, mod := range g.Edits.Drop {
		mod = strings.TrimSpace(mod)
		if mod == "" {
			return "", errors.New("invalid gomod drop: module path must be non-empty")
		}
		if err := module.CheckPath(mod); err != nil {
			return "", errors.Errorf("invalid gomod drop %q: %v", mod, err)
		}
		args = append(args, "-droprequire="+mod)
	}

	// Process godebug directives
	for _, d := range g.Edits.Godebug {
		d = strings.TrimSpace(d)
		key, value, ok := strings.Cut(d, "=")
		if !ok || key == "" || value == "" || strings.ContainsAny(d, " \t\r\n\"`',") {
			return "", errors.Errorf("invalid gomod godebug %q: expected key=value", d)
		}
		args = append(args, "-godebug="+d)
	}

	if len(args) == 0 {
		return "", nil
	}

	// Return as newline-separated list for safe parsing in shell
	return strings.Join(args, "\n"), nil
}

// buildGomodPatchEnv generates environment variables for the gomod patch script
func buildGomodPatchEnv(editArgs string, paths []string, gen *SourceGenerator, sourceName string, patchOutputDir string, origWorkDir string) (map[string]string, error) {
	joinedWorkDir := filepath.Join(gomodWorkDir, sourceName, gen.Subpath)

	// Build git config section
	gitConfig := &strings.Builder{}
	var goPrivate string

	sortedHosts := SortMapKeys(gen.Gomod.Auth)
	if len(sortedHosts) > 0 {
		goPrivateHosts := make([]string, 0, len(sortedHosts))
		for _, host := range sortedHosts {
			auth := gen.Gomod.Auth[host]
			gpHost, _, _ := strings.Cut(host, ":")
			goPrivateHosts = append(goPrivateHosts, gpHost)

			if sshConfig := auth.SSH; sshConfig != nil {
				username := defaultGitUsername
				if sshConfig.Username != "" {
					username = sshConfig.Username
				}
				fmt.Fprintf(gitConfig, "git config --global url.\"ssh://%[1]s@%[2]s/\".insteadOf https://%[3]s/\n", username, host, gpHost)
				continue
			}

			var kind string
			switch {
			case auth.Token != "":
				kind = "token"
			case auth.Header != "":
				kind = "header"
			default:
				kind = ""
			}

			if kind != "" {
				fmt.Fprintf(gitConfig, "git config --global credential.\"https://%[1]s.helper\" \"/usr/local/bin/frontend credential-helper --kind=%[2]s\"\n", host, kind)
			}
		}

		goPrivate = strings.Join(goPrivateHosts, ",")
	}

	// Build module info for each path
	// Format: rel_module_path|gomod_path|gosum_path|module_dir|rel_gomod_path|rel_gosum_path|orig_module_dir
	joinedOrigWorkDir := filepath.Join(origWorkDir, sourceName, gen.Subpath)
	var modulePaths []string
	for _, relPath := range paths {
		moduleDir := filepath.Clean(filepath.Join(joinedWorkDir, relPath))
		origModuleDir := filepath.Clean(filepath.Join(joinedOrigWorkDir, relPath))
		relModulePath := filepath.Clean(filepath.Join(gen.Subpath, relPath))
		if relModulePath == "." {
			relModulePath = ""
		}

		relGoModPath := filepath.ToSlash(filepath.Join(relModulePath, gomodFilename))
		relGoSumPath := filepath.ToSlash(filepath.Join(relModulePath, gosumFilename))

		goModPath := filepath.Join(moduleDir, gomodFilename)
		goSumPath := filepath.Join(moduleDir, gosumFilename)

		moduleInfo := fmt.Sprintf("%s|%s|%s|%s|%s|%s|%s",
			relModulePath, goModPath, goSumPath, moduleDir, relGoModPath, relGoSumPath, origModuleDir)
		modulePaths = append(modulePaths, moduleInfo)
	}

	env := map[string]string{
		"EDIT_ARGS":      editArgs,
		"GOMOD_FILENAME": gomodFilename,
		"GOSUM_FILENAME": gosumFilename,
		"MODULE_PATHS":   strings.Join(modulePaths, ":"),
	}

	if patchOutputDir != "" {
		env["PATCH_PATH"] = filepath.Join(patchOutputDir, gomodPatchFilename)
	}
	if gitConfig.Len() > 0 {
		env["GIT_CONFIG_SCRIPT"] = gitConfig.String()
	}
	if goPrivate != "" {
		env["GOPRIVATE"] = goPrivate
	}

	return env, nil
}

// generateGomodPatchStateForSource generates a single merged patch LLB state for all paths
// in a gomod generator by running go mod edit + tidy and capturing the diff.
// Returns the LLB state containing the patch file, or nil if no changes are needed.
func (s *Spec) generateGomodPatchStateForSource(gomodOpts gomodGeneratorOpts) (*llb.State, error) {
	editArgs, err := gomodEditArgs(gomodOpts.gen.Gomod)
	if err != nil || editArgs == "" {
		return nil, err
	}

	run, err := runGomodEdits(gomodOpts, editArgs, true)
	if err != nil {
		return nil, err
	}
	patchMount := run.GetMount(gomodPatchOutputDir)
	patchSt := llb.Scratch().File(
		llb.Copy(patchMount, "/"+gomodPatchFilename, "/patch"),
		WithConstraints(gomodOpts.constraints...),
		ProgressGroup("Prepare gomod patch for source: "+gomodOpts.sourceName),
	)
	return &patchSt, nil
}

func runGomodEdits(gomodOpts gomodGeneratorOpts, editArgs string, emitPatch bool) (llb.ExecState, error) {
	gen := gomodOpts.gen
	opts := gomodOpts.constraints
	paths := gen.Gomod.Paths
	if len(paths) == 0 {
		paths = []string{"."}
	}

	const (
		origWorkDir = "/work/src-orig" // Read-only mount of original state for diffing
		proxyPath   = "/go/pkg/mod"    // Standard Go module cache path
	)

	// Named sources occupy a subdirectory of the work mount. Source mounts
	// occupy the work directory itself and use the edited tree directly.
	var sourceDir, patchDir string
	if emitPatch {
		sourceDir = gomodOpts.sourceName
		patchDir = gomodPatchOutputDir
	}
	envVars, err := buildGomodPatchEnv(editArgs, paths, gen, sourceDir, patchDir, origWorkDir)
	if err != nil {
		return llb.ExecState{}, err
	}

	opts = append(opts, ProgressGroup("Apply gomod edits for source: "+gomodOpts.sourceName))

	// Create a state with the script file
	scriptState := llb.Scratch().File(
		llb.Mkfile("/gomod-patch.sh", 0755, []byte(gomodPatchScript)),
		WithConstraints(opts...),
	)

	runOpts := []llb.RunOption{
		llb.Args([]string{"/gomod-patch.sh"}),
		llb.AddMount("/gomod-patch.sh", scriptState, llb.SourcePath("/gomod-patch.sh")),
		llb.AddMount(gomodWorkDir, gomodOpts.sourceState),
		llb.AddMount(origWorkDir, gomodOpts.sourceState, llb.Readonly), // Read-only mount for diffing
		llb.AddMount(proxyPath, llb.Scratch(), llb.AsPersistentCacheDir(GomodCacheKey, llb.CacheMountShared)),
		llb.AddEnv("GOPATH", "/go"),
		llb.AddEnv("TMP_GOMODCACHE", proxyPath),
		llb.AddEnv("GIT_SSH_COMMAND", "ssh -o UserKnownHostsFile=/dev/null -o StrictHostKeyChecking=no"),
		WithConstraints(opts...),
	}

	if emitPatch {
		runOpts = append(runOpts, llb.AddMount(gomodPatchOutputDir, llb.Scratch()))
	}

	if gomodProxy := gomodOpts.gomodProxy(); gomodProxy != "" {
		runOpts = append(runOpts, llb.AddEnv("GOPROXY", gomodProxy))
	}

	// Add environment variables from the script
	for key, value := range SortedMapIter(envVars) {
		runOpts = append(runOpts, llb.AddEnv(key, value))
	}

	if gomodOpts.credHelper != nil {
		runOpts = append(runOpts, gomodOpts.credHelper)
	}
	if secretOpt := gen.withGomodSecretsAndSockets(); secretOpt != nil {
		runOpts = append(runOpts, secretOpt)
	}

	return gomodOpts.worker.Run(runOpts...), nil
}
