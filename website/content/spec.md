---
title: Dalec Specification
weight: 11
---

Dalec YAML specification is a declarative format for building system packages and containers from those packages.

This section provides a high level overview of the Dalec YAML specification. For more detailed information, please see the applicable sections.

{{< callout type="info" >}}
All Dalec spec YAMLs must start with `# syntax=ghcr.io/project-dalec/dalec/frontend:latest`.
{{< /callout >}}

Dalec spec YAMLs are composed of the following sections:
- [Args section](#args-section)
- [Metadata section](#metadata-section)
- [Targets section](#targets-section)
  - [Image section](#image-section)
  - [Package Config section](#package-config-section)
- [Sources section](#sources-section)
- [Dependencies section](#dependencies-section)
- [Build section](#build-section)
- [Artifacts section](#artifacts-section)
- [Tests section](#tests-section)
- [ Changelog section](#changelog-section)

## Args section

Args section is an optional section that is used to define the arguments that can be passed to the spec. These arguments can be used in the spec to define the version, commit, or any other fields.

```yaml
args:
  VERSION: 1.0.0
  COMMIT: 55019c83b0fd51ef4ced8c29eec2c4847f896e74
  REVISION: 1
```

There are a few built-in arguments which, if present, Dalec will substitute values for. They are listed as examples in the following block:

```yaml
args:
  TARGETOS:
  TARGETARCH:
  TARGETPLATFORM:
  TARGETVARIANT:
  DALEC_TARGET:
```

These arguments are set based on the default docker platform for the machine, *unless* the platform is overridden explicitly in the docker build with `--platform`. For example, upon invoking `docker build` on a Linux amd64 machine, we would have `TARGETOS=linux`, `TARGETARCH=amd64`, `TARGETPLATFORM=linux/amd64`.

`DALEC_TARGET` is set to the target name, such as `azlinux3` or `windowscross`.

{{< callout type="info" >}}
No default value should be included for these build args. These args are opt-in. If you haven't listed them in the args section as shown above, Dalec will **not** substitute values for them.
{{< /callout >}}

`DALEC_DISABLE_PROXY_CONFIG=1` can be passed as a frontend build arg to disable DALEC-managed proxy configuration for tools that need explicit proxy or CA setup. It does not need to be listed under `args`, and it does not disable BuildKit proxy networking itself.

### Escaping literal values

In fields that support build args, Dalec processes quotes and backslashes
even when the value contains no argument references. For example, to match
`what's new` in a test, escape the apostrophe so it doesn't start a quoted
string.

These examples show what to write under `stdout` in a [test step](testing.md#capture-stdio-streams)
and what Dalec compares against after expanding build args. Assume `VERSION` is `1.2.3`.

| YAML under `stdout` | Value after expansion |
| --- | --- |
| `equals: what\'s new` | `what's new` |
| `equals: C:\\tmp\\logs` | `C:\tmp\logs` |
| `matches: ['\\d+$']` | `\d+$` |
| `equals: '${VERSION}'` | `1.2.3` |
| `equals: \${VERSION}` | `${VERSION}` |
| `equals: "'${VERSION}'"` | `${VERSION}` |
| `equals: \${VERSION} isn\'t set` | `${VERSION} isn't set` |

YAML removes the outer quotes before Dalec expands build args. To keep
`${VERSION}` literal, escape the dollar sign or use an inner pair of single
quotes that survives YAML parsing.

### Frontend build args

The following build args configure the Dalec frontend itself rather than the spec.
They are passed with `--build-arg` and do not need to be listed in the args section.

| Build arg | Description |
| --- | --- |
| `DALEC_SKIP_TESTS` | Set to `1` or `true` to skip the [tests](testing.md) defined in the spec. Dalec prints a warning when tests are skipped. The value must be a boolean, otherwise the build fails. |
| `DALEC_SKIP_SIGNING` | Set to `1` or `true` to skip [package signing](signing.md), even when a signer is configured. |
| `DALEC_SIGNING_CONFIG_PATH`, `DALEC_SIGNING_CONFIG_CONTEXT_NAME` | Provide the signing config from a build context instead of the spec. See [signing](signing.md). |
| `DALEC_SOURCE_FILTER_CONFIG_PATH`, `DALEC_SOURCE_FILTER_CONFIG_CONTEXT_NAME` | Provide a config which filters content out of source packages. See [build-time source filters](sources.md#build-time-source-filters). |
| `DALEC_GOMOD_PROXY` | Sets `GOPROXY` when Dalec downloads Go module dependencies for the [gomod generator](sources.md#gomod) and applies gomod edits. It is not set for build steps. |
| `DALEC_DISABLE_PROXY_CONFIG` | Set to `1` to disable DALEC-managed proxy configuration, as described above. |
| `DALEC_DISABLE_DIFF_MERGE` | Set to `1` to use copies instead of BuildKit's diff and merge operations, even when BuildKit reports support for them. This is needed with storage backends that don't support these operations, such as dockerd with the graphdriver backend. |
| `DALEC_DISABLE_SYMLINK` | Set to `1` to create the image's post-install symlinks with a command in a worker container instead of BuildKit's native symlink file operation. |
| `DALEC_DISABLE_PASSTHROUGH` | Set to `1` to stop Dalec from using BuildKit's passthrough operation (BuildKit v0.31.0 and later) when running tests. |

### `SOURCE_DATE_EPOCH`

`SOURCE_DATE_EPOCH` is the [standard environment variable](https://reproducible-builds.org/docs/source-date-epoch/)
for passing a fixed timestamp, as seconds since the Unix epoch, to tools that
support reproducible builds.
It is passed to Dalec as a build arg:

```console
$ docker build \
  --build-arg SOURCE_DATE_EPOCH="$(git log -1 --pretty=%ct)" \
  -f my-spec.yml \
  --target=azlinux3 \
  .
```

Unlike other build args, `SOURCE_DATE_EPOCH` does not need to be listed in the
args section when it is passed, and it can be referenced anywhere in the spec
where build args are substituted, e.g. `${SOURCE_DATE_EPOCH}`.

When `SOURCE_DATE_EPOCH` is set, Dalec adds it to the
[build environment](#build-section) (`build.env`) so that build steps and the
tools they run can use it.
If the spec sets `SOURCE_DATE_EPOCH` in `build.env` itself, that value is used
instead.

A spec which references `SOURCE_DATE_EPOCH` but may be built without the build
arg should list it in the args section with a default value. The default is
used, including in the build environment, when the build arg is not passed:

```yaml
args:
  SOURCE_DATE_EPOCH: "1704067200"
```

BuildKit also uses the `SOURCE_DATE_EPOCH` build arg for the timestamps of
the exported image. See BuildKit's
[build reproducibility](https://github.com/moby/buildkit/blob/master/docs/build-repro.md)
documentation for details.

## Metadata section

Metadata section is used to define the metadata of the spec. This metadata includes the name, packager, vendor, license, website, and description of the spec.

```yaml
name: My-Package
license: Apache-2.0
description: This is a sample package
version: ${VERSION}
revision: ${REVISION}
packager: Dalec Authors
vendor: Dalec Authors
website: https://github.com/foo/bar
```

- `name`: The name of the package.
- `license`: The license of the package.
- `description`: The description of the package.
- `version`: The version of the package.
- `revision`: The revision of the package.
- `packager`: The packager of the package. This is an optional field.
- `vendor`: The vendor of the package. This is an optional field.
- `website`: The website of the package. This is an optional field.

{{< callout type="default" >}}
Any field at the top-level that begins with `x-` will be ignored by Dalec. This allows for custom fields to be added to the spec. For example, `x-foo: bar`. Any other field that is not recognized by Dalec will result in a validation error.
{{< /callout >}}

### Additional metadata

#### conflicts

The `conflicts` field is used to define the packages that conflict with this package. This is an optional field.
This is required when this package provides one or more files that are provided by another package.
This helps the package manager know when two packages cannot be installed at the same time.

```yaml
conflicts:
  foo:
  bar:
    # Add version constraints to the conflicting package
    version:
      - ">=1.0.0"
      - "<2.0.0"
```

#### provides

The `provides` field is used to define the packages that are provided by this package. This is an optional field.
This is useful when the package name may not align with a more common name for the package or when the package is a
replacement for another package.

```yaml
  provides:
    foo:
    bar:
      # With version constraints
      version:
        - = 1.0.0
```

#### replaces

The `replaces` field is used to define the packages that are replaced by this package. This is an optional field.
This is useful when this package should be chosen over another package with a different name and can be combined with
`conflicts` to ensure that the other package is removed when this package is installed.

```yaml
  replaces:
    foo:
    bar:
      # With version constraints
      version:
        - < 1.0.0
```

## Targets section

Targets section is used to define configuration per target. Each target can have its own configuration.

```yaml
targets:
  azlinux3:
    # same fields as above
  windowscross:
    # same fields as above
```

Targets can either be built-in or reference an external image reference that
handles the target build.

For more information, please see [Targets](targets.md).

### Image section

Image section is used to define the base image and post processing for the image.

Example:

```yaml
image:
  base: mcr.microsoft.com/azurelinux/distroless/minimal:3.0
  post:
    symlinks:
      /usr/bin/my-binary:
       paths:
         - /my-binary
  entrypoint: /my-binary
```

For more information, please see [Images](image.md).

### Package Config section

Package Config section is used to define the package configuration for the target.

- `signer`: The signer configuration for the package. This is used to sign the package. For more information, please see [Signing Packages](signing.md).

## Sources section

Sources section is used to define the sources for the spec. These sources can be used to define the source code, patches, or any other files needed for the spec.

```yaml
sources:
  foo:
    git:
      url: https://github.com/foo/bar.git
      commit: ${TAG}
      checksum: ${COMMIT}
      keepGitDir: true
    generate:
    - gomod: {}
  foo-patch:
    http:
      url: https://example.com/foo.patch
  foo-inline:
    inline:
      - name: my-script
        content: |
          #!/bin/sh
          echo "Hello, World!"
  foo-context:
    context: {}
```

For more information, please see [Sources](sources.md).

## Dependencies section

The dependencies section is used to define the dependencies for the spec. These dependencies can be used to define the build dependencies, runtime dependencies, or any other dependencies needed for the package.

{{< callout type="default" >}}
Dependencies can be defined at the root level or under a target. If defined under a target, the dependencies will only be used for that target. Dependencies under a target will override dependencies at the root level. For more information, please see [Targets](targets.md).
{{< /callout >}}

```yaml
dependencies:
  build:
    - golang
    - gcc
  runtime:
    - libfoo
    - libbar
  recommends:
    - libcafe
  test:
    - kind
  extra_repos:
    - libdecaf
```

`Build` dependencies are the list of packages required to build the package.

`Runtime` dependencies are the list of packages required to install/run the package.

`Recommends` dependencies are the list of packages recommended to install with the generated package.

`Test` dependencies list packages required for running tests. These packages are only installed for tests which have steps that require running a command in the built container.

See [dependencies](dependencies.md) for more details on dependency options.

Sometimes you may need to add extra repositories in order to fulfill the
specified dependencies.
You can do this by adding these to the `extra_repos` field.
The `extra_repos` field takes a list of repository configurations with optional
public key data and optional repo data (e.g. the actual data of a repository).
See [repositories](repositories.md) for more details on repository configs

## Build section

Build section is used to define the build steps for the spec. These build steps can be used to define the build commands, environment variables, or any other build configuration needed for the package.

```yaml
build:
  env:
    TAG: v${VERSION}
    GOPROXY: direct
    CGO_ENABLED: "0"
    GOOS: ${TARGETOS}
  caches:
    - gobuild:
    - dir:
      key: my_key
      dest: /my/cache/dir
  steps:
    - command: |
        go build -ldflags "-s -w -X github.com/foo/bar/version.Version=${TAG}" -o /out/my-binary ./cmd/my-binary
```

- `env`: The environment variables for the build. These are set for every step unless a step overrides them with its own `env`.
- `steps`: The build steps for the package. Each step is a `BuildStep` with the following fields:
  - `command` (required): The command to run. Dalec wraps this as `/bin/sh -c "<command>"`, or the equivalent for the target distro.
  - `env` (optional): Environment variables to set for this step only. These are merged with (and override) the build-level `env`.
  - `mounts` (optional): Additional sources to mount into this step. Each mount has:
    - `dest` (required): The destination directory in the step's filesystem. Must not be `/`.
    - `spec` (required): A [source](#sources-section) describing what to mount.
- `network_mode`: Set the network mode to use for build steps (accepts: empty, `none`, `sandbox`)
- `cache`: Configure caches which persist between builds. See [caches](caches.md) for more details.

{{< callout type="default" >}}
TARGETOS is a built-in argument that Dalec will substitute with the target OS value. For more information, please see [Args section](#args-section).
{{< /callout >}}

{{< callout type="default" >}}
Set `network_mode` to `sandbox` to allow internet access during build
{{< /callout >}}

{{< callout type="info" >}}
BuildKit proxy mode is a solve-level setting supplied by the BuildKit client or daemon. It is not a Dalec `network_mode` value and cannot be selected for only one build step. When proxy mode is enabled, network-enabled DALEC exec steps use the proxy path provided by BuildKit. APT-based targets configure apt/aptitude from the injected proxy environment and CA bundle, DNF/TDNF-based targets configure the package manager CA bundle while using the injected proxy environment, and npm dependency generation configures npm/Node with the injected proxy and CA bundle. Go, pip, and Cargo dependency generation use their standard proxy environment and system trust behavior. `network_mode: none` remains offline. Use `DALEC_DISABLE_PROXY_CONFIG=1` only when a tool must manage its own proxy or CA configuration; this disables DALEC's helper configuration, not BuildKit proxy networking.
{{< /callout >}}

The input of a build is a directory with all [sources](#sources-section) laid out based on their source name.
The output of a build is the content of the input with all the provided steps executed against it.
A spec is not required to define a build section, in which case the output is the same as the input.
This feeds directly into the [artifacts section](#artifacts-section).

## Artifacts section

Artifacts section is used to define the artifacts for the spec. These artifacts can be used to define the output of the build, such as the package or container image.

```yaml
artifacts:
  binaries:
     foo/my-binary: {}
  manpages:
    src/man/man8/*:
      subpath: man8
```

For more information, please see [Artifacts](artifacts.md)

## Tests section

Tests section is used to define the tests for the spec. These tests can be used to define the test cases, steps, or any other tests needed for the package.

```yaml
tests:
  - name: check permissions
    files:
      /usr/bin/my-binary:
        permissions: 0755
  - name: version reporting
    steps:
      - command: my-binary --version
        stdout:
          starts_with: "my-binary version ${VERSION}"
          contains:
            - "libseccomp: "
        stderr:
          empty: true
```

For more information, please see [Testing](testing.md).

## Changelog section

Changelog section is used to define the changelog for the spec. This changelog can be used to define the changes made to the package which may include patches,
updating source versions, triggering rebuilds to update dependencies, or basically any change to the spec that will trigger a new revision of the package.

The channgelog is stored in the package metadata, where supported, and as such can be viewed by the package manager tooling.

List entries newest first and add new entries to the top of the list. Package formats that only record a single entry, such as the Debian changelog, use the first entry in the list.

```yaml
changelog:
  - author: John Doe <john.doe@example.com>
    date: 2025-04-24
    changes:
      - "Update build dependency on libfoo to version 2.0"
      - Update upstream source to version 1.1.0
```
