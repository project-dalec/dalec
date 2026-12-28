package debug

import (
	"github.com/moby/buildkit/client/llb"
	bktargets "github.com/moby/buildkit/frontend/subrequests/targets"
	"github.com/project-dalec/dalec/frontend"
)

const DebugRoute = "debug"

// depsOrScratch returns the state pointed to by deps, or an empty state if deps
// is nil. The spec's *Deps methods return nil when no source in the spec uses
// the corresponding generator.
func depsOrScratch(deps *llb.State) llb.State {
	if deps == nil {
		return llb.Scratch()
	}
	return *deps
}

// Routes returns the flat routes for the debug handler, prefixed with the given prefix.
// Debug routes are never spec-defined since no spec would have a "debug" target key.
func Routes(prefix string) []frontend.Route {
	return []frontend.Route{
		{
			FullPath: prefix + "/resolve",
			Handler:  Resolve,
			Info: frontend.Target{
				Target: bktargets.Target{
					Name:        prefix + "/resolve",
					Description: "Outputs the resolved dalec spec file with build args applied.",
				},
			},
		},
		{
			FullPath: prefix + "/sources",
			Handler:  Sources,
			Info: frontend.Target{
				Target: bktargets.Target{
					Name:        prefix + "/sources",
					Description: "Outputs all sources from a dalec spec file.",
				},
			},
		},
		{
			FullPath: prefix + "/patched-sources",
			Handler:  PatchedSources,
			Info: frontend.Target{
				Target: bktargets.Target{
					Name:        prefix + "/patched-sources",
					Description: "Outputs all patched sources from a dalec spec file.",
				},
			},
		},
		{
			FullPath: prefix + "/gomods",
			Handler:  Gomods,
			Info: frontend.Target{
				Target: bktargets.Target{
					Name:        prefix + "/gomods",
					Description: "Outputs all the gomodule dependencies for the spec",
				},
			},
		},
		{
			FullPath: prefix + "/cargohome",
			Handler:  Cargohome,
			Info: frontend.Target{
				Target: bktargets.Target{
					Name:        prefix + "/cargohome",
					Description: "Outputs all the Cargo dependencies for the spec",
				},
			},
		},
		{
			FullPath: prefix + "/pip",
			Handler:  Pip,
			Info: frontend.Target{
				Target: bktargets.Target{
					Name:        prefix + "/pip",
					Description: "Outputs all the pip dependencies for the spec",
				},
			},
		},
		{
			FullPath: prefix + "/maven",
			Handler:  Maven,
			Info: frontend.Target{
				Target: bktargets.Target{
					Name:        prefix + "/maven",
					Description: "Outputs the Maven repository generated for the spec",
				},
			},
		},
	}
}
