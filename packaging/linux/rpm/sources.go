package rpm

import (
	"fmt"
	"strings"

	"github.com/moby/buildkit/client/llb"
	"github.com/project-dalec/dalec"
)

func buildScriptSourceState(spec *dalec.Spec, opts ...llb.ConstraintsOpt) *llb.State {
	if len(spec.Build.Steps) == 0 {
		return nil
	}

	script := buildScript(spec)
	st := llb.Scratch().File(llb.Mkfile("build.sh", 0755, []byte(script)), opts...)
	return &st
}

func buildScript(spec *dalec.Spec) string {
	b := &strings.Builder{}

	t := spec.Build
	if len(t.Steps) == 0 {
		return ""
	}

	fmt.Fprintln(b, "#!/bin/sh")
	fmt.Fprintln(b, "set -e")

	if spec.HasGomods() {
		// Older go versions did not have support for the `GOMODCACHE` var
		// This is a hack to try and make the build work by linking the go modules
		// we've already fetched into to module dir under $GOPATH
		// The default GOMODCACHE value is ${GOPATH}/pkg/mod.
		fmt.Fprintf(b, `test -n "$(go env GOMODCACHE)" || (GOPATH="$(go env GOPATH)"; mkdir -p "${GOPATH}/pkg" && ln -s "$(pwd)/%s" "${GOPATH}/pkg/mod")`, gomodsName)
		// Above command does not have a newline due to quoting issues, so add that here.
		fmt.Fprint(b, "\n")

		fmt.Fprintln(b, "export GOMODCACHE=\"$(pwd)/"+gomodsName+"\"")
	}

	if spec.HasCargohomes() {
		// Set CARGO_HOME to point to our prepared cargo cache
		fmt.Fprintln(b, "export CARGO_HOME=\"$(pwd)/"+cargohomeName+"\"")
	}

	if spec.HasPips() {
		// Set up pip environment and install dependencies during build
		fmt.Fprintln(b, "# Set up pip environment")
		fmt.Fprintln(b, "export PIP_CACHE_DIR=\"$(pwd)/"+pipDepsName+"\"")
		fmt.Fprintln(b, "")
		fmt.Fprintln(b, "# Install pip dependencies from cache")
		fmt.Fprintln(b, "for reqfile in $(find . -name 'requirements*.txt' -o -name 'pyproject.toml' -o -name 'setup.py'); do")
		fmt.Fprintln(b, "  if [ -f \"$reqfile\" ]; then")
		fmt.Fprintln(b, "    reqdir=$(dirname \"$reqfile\")")
		fmt.Fprintln(b, "    mkdir -p \"$reqdir/site-packages\"")
		fmt.Fprintln(b, "    case \"$reqfile\" in")
		fmt.Fprintln(b, "      *.txt) python3 -m pip install --target=\"$reqdir/site-packages\" --find-links=\"${PIP_CACHE_DIR}\" --no-index --requirement=\"$reqfile\" 2>/dev/null || python3 -m pip install --target=\"$reqdir/site-packages\" --find-links=\"${PIP_CACHE_DIR}\" --no-index --requirement=\"$reqfile\" ;;")
		fmt.Fprintln(b, "      *) (cd \"$reqdir\" && python3 -m pip install --target=site-packages --find-links=\"${PIP_CACHE_DIR}\" --no-index . 2>/dev/null || python3 -m pip install --target=site-packages --find-links=\"${PIP_CACHE_DIR}\" --no-index .) ;;")
		fmt.Fprintln(b, "    esac")
		fmt.Fprintln(b, "    export PYTHONPATH=\"$reqdir/site-packages:${PYTHONPATH}\"")
		fmt.Fprintln(b, "  fi")
		fmt.Fprintln(b, "done")
		fmt.Fprintln(b, "")
	}

	envKeys := dalec.SortMapKeys(t.Env)
	for _, k := range envKeys {
		v := t.Env[k]
		fmt.Fprintf(b, "export %s=\"%s\"\n", k, v)
	}

	if spec.HasMavens() {
		// Use the generated Maven repository offline (Maven 3.9 and later read MAVEN_ARGS),
		// and tell the build steps where it is, so that they can add files to it.
		// This comes after the spec env so that MAVEN_ARGS set there are kept.
		fmt.Fprintln(b, `export MAVEN_REPO_LOCAL="$(pwd)/`+mavenRepoName+`"`)
		fmt.Fprintln(b, `export MAVEN_ARGS="--offline -Dmaven.repo.local=${MAVEN_REPO_LOCAL}${MAVEN_ARGS:+ ${MAVEN_ARGS}}"`)
	}

	for _, step := range t.Steps {
		writeStep(b, step)
	}

	b.WriteString("\n")
	return b.String()
}

func Sources(worker llb.State, spec *dalec.Spec, sOpt dalec.SourceOpts, opts ...llb.ConstraintsOpt) []llb.State {
	sources := dalec.Sources(spec, sOpt)
	out := make([]llb.State, 0, len(sources))

	withPG := func(s string) []llb.ConstraintsOpt {
		return append(opts, dalec.ProgressGroup(s))
	}

	gomodSt := spec.GomodDeps(sOpt, worker, withPG("Add gomod sources")...)
	cargohomeSt := spec.CargohomeDeps(sOpt, worker, withPG("Add cargohome sources")...)
	pipDepsSt := spec.PipDeps(sOpt, worker, withPG("Add pip sources")...)
	mavenSt := spec.MavenDeps(sOpt, worker, withPG("Add maven sources")...)

	if gomodSt != nil {
		out = append(out, gomodSt.With(sourceTar(worker, gomodsName, withPG("Tar gomod deps")...)))
	}

	if cargohomeSt != nil {
		out = append(out, cargohomeSt.With(sourceTar(worker, cargohomeName, withPG("Tar cargohome deps")...)))
	}

	if pipDepsSt != nil {
		out = append(out, pipDepsSt.With(sourceTar(worker, pipDepsName, withPG("Tar pip deps")...)))
	}

	if mavenSt != nil {
		out = append(out, mavenSt.With(sourceTar(worker, mavenRepoName, withPG("Tar maven deps")...)))
	}

	srcsWithNodeMods := spec.NodeModDeps(sOpt, worker, opts...)

	sorted := dalec.SortMapKeys(sources)
	for _, k := range sorted {
		st := sources[k]
		if _, ok := srcsWithNodeMods[k]; ok {
			st = srcsWithNodeMods[k]
		}
		if dalec.SourceIsDir(spec.Sources[k]) {
			st = st.With(sourceTar(worker, k, withPG("Tar source: "+k)...))
		}
		out = append(out, st)
	}

	scriptSt := buildScriptSourceState(spec, opts...)
	if scriptSt != nil {
		out = append(out, *scriptSt)
	}

	return out
}

func sourceTar(worker llb.State, key string, opts ...llb.ConstraintsOpt) llb.StateOption {
	return dalec.AsTar(worker, key+".tar.gz", opts...)
}
