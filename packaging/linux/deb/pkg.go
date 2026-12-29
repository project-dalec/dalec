package deb

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/moby/buildkit/client/llb"
	"github.com/pkg/errors"
	"github.com/project-dalec/dalec"
)

const (
	// Unique name that would not normally be in the spec
	gomodsName             = "xxxdalecGomodsInternal"
	revisionSourcesArchive = "debian/dalec/revision-sources.tar.gz"
	// Unique name that would not normally be in the spec
	// This will get used to create the source tar for cargo deps
	cargohomeName = "xxxdalecCargoHomeInternal"
	// Unique name that would not normally be in the spec
	// This will get used to create the source tar for pip deps
	pipDepsName = "xxxdalecPipDepsInternal"
)

func mountSources(sources map[string]llb.State, dir string, mod func(string) string) llb.RunOption {
	return dalec.RunOptFunc(func(ei *llb.ExecInfo) {
		for key, src := range dalec.SortedMapIter(sources) {
			if mod != nil {
				key = mod(key)
			}
			llb.AddMount(filepath.Join(dir, key), src, llb.SourcePath(key)).SetRunOption(ei)
		}
	})
}

var errMissingRequiredField = fmt.Errorf("missing required field")

func validateSpec(spec *dalec.Spec) error {
	if spec.Packager == "" {
		return errors.Wrap(errMissingRequiredField, "packager")
	}
	return nil
}

// Dalec patches apply directly to each individual source tree, e.g. `cd <src>; patch ...`
// Debian applies patches from 1 directory up from the source tree (e.g. no `cd` as above).
// As such the patch files are not formatted correctly for Debian's build tooling.
// Here we generate a single patch file that generates the correct format.
//
// This way dpkg-source can automatically apply patches for us, and informs
// the caller of the patches applied and is generally just more inline with
// a typical deb build.
//
// This is using git instead of raw `diff` or other standalone tooling because only git appears to preserve permissions for new files.
// As an example, if patch adds a new file with mode +x, `diff` will not see the permissions for that new file.
func createPatches(spec *dalec.Spec, sources map[string]llb.State, worker llb.State, dr llb.State, opts ...llb.ConstraintsOpt) llb.State {
	patches := llb.Scratch()
	if len(spec.Patches) > 0 {
		patchesMountInput := llb.Scratch().
			File(llb.Mkfile("dalec-changes.patch", 0o600, patchHeader), opts...)

		patches = worker.
			Run(
				dalec.ShArgs("set -e; git config --global user.email phony; git config --global user.name Dalec"),
				dalec.WithConstraints(opts...),
			).
			Run(
				// Remove any .git directories to prevent git from treating them as submodules.
				// Use -prune to avoid descending into .git directories, which is more efficient
				// and avoids errors when nested .git directories (e.g., submodules) exist.
				// `git diff --text` emits textual hunks for files git heuristically flags as
				// binary (e.g. generated *.pb.go, or files a source marks `-diff` in
				// .gitattributes), which patch/dpkg-source can apply; otherwise they are
				// dropped as "Binary files differ" and never updated.
				dalec.ShArgs("set -e; find . -name .git -type d -prune -exec rm -rf {} +; git init .; git add --all; git commit -m 'Initial commit'; \"${DEBIAN_DIR}/dalec/patch.sh\"; git add --all; git commit -m 'With patch'; git diff --text HEAD~1 >> /work/out/dalec-changes.patch; echo 'dalec-changes.patch' > /work/out/series"),
				llb.Dir("/work/sources"),
				mountSources(sources, "/work/sources", nil),
				// DEBIAN_DIR is used by the patch script to find the debian directory where we actually have the patches
				llb.AddEnv("DEBIAN_DIR", "/work/debian"),
				llb.AddMount("/work/debian", dr, llb.SourcePath("debian"), llb.Readonly),
				dalec.WithConstraints(opts...),
			).AddMount("/work/out", patchesMountInput)
	}

	return patches
}

func nestState(dest string, opts ...llb.ConstraintsOpt) llb.StateOption {
	return func(in llb.State) llb.State {
		return llb.Scratch().File(
			llb.Mkdir(dest, 0o755, llb.WithParents(true)), opts...,
		).File(
			llb.Copy(in, "/", dest, dalec.WithDirContentsOnly()), opts...,
		)
	}
}

func SourcePackage(ctx context.Context, sOpt dalec.SourceOpts, worker llb.State, spec *dalec.Spec, targetKey, distroVersionID string, cfg SourcePkgConfig, opts ...llb.ConstraintsOpt) llb.State {
	if err := validateSpec(spec); err != nil {
		return dalec.ErrorState(llb.Scratch(), err)
	}

	dr := Debroot(ctx, sOpt, spec, worker, llb.Scratch(), targetKey, "", distroVersionID, cfg, opts...)

	sources := dalec.Sources(spec, sOpt, opts...)

	gomodSt := spec.GomodDeps(sOpt, worker, opts...)
	if gomodSt != nil {
		dr = addGomodRevisionSources(spec, sources, worker, dr, *gomodSt, opts...)
	}

	cargohomeSt := spec.CargohomeDeps(sOpt, worker, opts...)
	if cargohomeSt != nil {
		st := cargohomeSt.With(nestState(cargohomeName, opts...))
		cargohomeSt = &st
	}

	pipDepsSt := spec.PipDeps(sOpt, worker, opts...)
	if pipDepsSt != nil {
		st := pipDepsSt.With(nestState(pipDepsName, opts...))
		pipDepsSt = &st
	}

	srcsWithNodeMods := spec.NodeModDeps(sOpt, worker, opts...)
	sorted := dalec.SortMapKeys(srcsWithNodeMods)

	for _, key := range sorted {
		sources[key] = srcsWithNodeMods[key]
	}

	if cargohomeSt != nil {
		sources[cargohomeName] = *cargohomeSt
	}

	if pipDepsSt != nil {
		sources[pipDepsName] = *pipDepsSt
	}

	patches := createPatches(spec, sources, worker, dr, opts...)

	work := worker.Run(
		dalec.ShArgs("set -e; dpkg-buildpackage -S -us -uc; mkdir -p /tmp/out; cp -r /work/"+spec.Name+"_"+spec.Version+"* /tmp/out"),
		llb.Dir("/work/pkg"),
		llb.AddMount("/work/pkg/debian", dr, llb.SourcePath("debian")), // This cannot be readonly because the debian directory gets modified by dpkg-buildpackage
		llb.AddMount("/work/pkg/debian/patches", patches, llb.Readonly),
		dalec.RunOptFunc(func(ei *llb.ExecInfo) {
			debSources := TarDebSources(worker, spec, sources, "src.tar.gz", sOpt, opts...)
			llb.AddMount("/work/"+spec.Name+"_"+spec.Version+".orig.tar.gz", debSources, llb.SourcePath("src.tar.gz")).SetRunOption(ei)
		}),
		dalec.WithConstraints(opts...),
	)

	return work.AddMount("/tmp/out", llb.Scratch())
}

func addGomodRevisionSources(spec *dalec.Spec, sources map[string]llb.State, worker, dr, gomods llb.State, opts ...llb.ConstraintsOpt) llb.State {
	// Go dependencies are generated from patched sources and can change with a
	// Debian revision. Keep them and patch inputs out of the shared orig tarball.
	revisionSources := map[string]llb.State{gomodsName: gomods.With(nestState(gomodsName, opts...))}
	for _, patches := range spec.Patches {
		for _, patch := range patches {
			// A patch source can also be an upstream source that has its own
			// patches or generators. It must still be available in the orig tarball.
			if len(spec.Patches[patch.Source]) > 0 || len(spec.Sources[patch.Source].Generate) > 0 {
				continue
			}
			if src, ok := sources[patch.Source]; ok {
				revisionSources[patch.Source] = src
				delete(sources, patch.Source)
			}
		}
	}

	var states []llb.State
	var names []string
	for name, st := range dalec.SortedMapIter(revisionSources) {
		states = append(states, st)
		names = append(names, strings.ReplaceAll(regexp.QuoteMeta(name), "\n", `\n`))
	}
	archive := dalec.Tar(worker, dalec.MergeAtPath(llb.Scratch(), states, "/", opts...), revisionSourcesArchive, opts...)
	// A binary build restores these inputs at their usual paths. Ignore them
	// if dpkg-source is run again in that tree.
	ignore := `extend-diff-ignore = "^(?:` + strings.Join(names, "|") + `)(?:/|$)"` + "\n"
	dr = dr.File(llb.Mkfile("debian/source/options", 0o640, []byte(ignore)), opts...).
		File(llb.Mkfile("debian/source/include-binaries", 0o640, []byte("dalec\n"+revisionSourcesArchive+"\n")), opts...)
	return dr.File(llb.Copy(archive, revisionSourcesArchive, revisionSourcesArchive), opts...)
}

func BuildDebBinaryOnly(worker llb.State, spec *dalec.Spec, debroot llb.State, distroVersionID string, opts ...llb.ConstraintsOpt) llb.State {
	dirName := filepath.Join("/work", spec.Name+"_"+spec.Version+"-"+spec.Revision)
	st := worker.
		Run(
			dalec.ShArgs("set -e; dpkg-buildpackage -b -uc -us; mkdir -p /tmp/out; cp ../*.deb /tmp/out"),
			llb.Dir(dirName),
			llb.AddMount(dirName, debroot),
			dalec.WithConstraints(opts...),
		).AddMount("/tmp/out", llb.Scratch())

	return st
}

func BuildDeb(worker llb.State, spec *dalec.Spec, srcPkg llb.State, cacheIdentity string, opts ...llb.ConstraintsOpt) llb.State {
	dirName := filepath.Join("/work", spec.Name+"_"+spec.Version+"-"+spec.Revision)
	buildRootRel := spec.Name + "-" + spec.Version
	st := worker.
		Run(
			dalec.ShArgs("set -e; dpkg-source -x ./*.dsc; cd "+buildRootRel+"; dpkg-buildpackage -b -uc -us; mkdir -p /tmp/out; cp ../*.deb /tmp/out"),
			llb.Dir(dirName),
			llb.AddMount(dirName, srcPkg),
			dalec.WithConstraints(opts...),
			dalec.RunOptFunc(func(ei *llb.ExecInfo) {
				opts := []dalec.CacheConfigOption{
					dalec.WithCacheDirConstraints(opts...),
				}
				for _, cache := range spec.Build.Caches {
					cache.ToRunOption(worker, cacheIdentity, opts...).SetRunOption(ei)
				}
			}),
		).AddMount("/tmp/out", llb.Scratch())

	return dalec.MergeAtPath(llb.Scratch(), []llb.State{st, srcPkg}, "/", opts...)
}

func TarDebSources(work llb.State, spec *dalec.Spec, srcStates map[string]llb.State, dest string, sOpts dalec.SourceOpts, opts ...llb.ConstraintsOpt) llb.State {
	opts = append(opts, dalec.ProgressGroup("Prepare debian sources"))
	states := make([]llb.State, 0, len(srcStates))
	for key, state := range dalec.SortedMapIter(srcStates) {
		src, ok := spec.Sources[key]

		// If the source is not explicitly listed in the spec sources, assume it is a directory (e.g., for gomod dependencies)
		isDir := true
		if ok {
			isDir = src.IsDir()
		}

		// If the tar contains only a single directory, dpkg will extract its contents directly into the root directory.
		// So nest it an extra step
		if len(srcStates) == 1 && isDir {
			state = state.With(nestState(key, opts...))
		}
		states = append(states, state)
	}

	st := dalec.MergeAtPath(llb.Scratch(), states, "/", opts...)
	return dalec.Tar(work, st, dest, opts...)
}
