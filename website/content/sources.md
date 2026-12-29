---
title: Sources
weight: 12
---

A "source" in Dalec is an abstraction for fetching dependencies of a build.
Usually this is source code but technically it could be anything.
The source abstraction enables fetching build sources over various protocols.

Some sources are considered as inherently file-based sources, like HTTP URLs or local directories.
Other sources are considered as inherently directory-based sources, like git repositories.
Depending on the source type, the behavior of certain things may be different, depending on the target implementation (e.g. azlinux3, jammy, windows, etc).
Sources are injected into the root path of the build environment using the name of the source.

Ideally the content of a source is platform agnostic (e.g. no platform specific binaries).
These sources are used to create source packages for the target platform, such as an srpm or a debian dsc.
However, some source types may allow you to mount another source type in or are wrappers for other source types, like docker images or build sources respectively.
Only the output of a top-level source is included in the build environment.
These wrapper types (docker image, build) are useful for more advanced use-cases where you need to generate content or utilize other tooling in order to create the source.

## Top-level source configuration

For all source types, you can specify the following top-level configuration:

- `path`: The path to extract from the source type
- `includes`: A list of glob patterns to include from the source
- `excludes`: A list of glob patterns to exclude from the source
- `generate`: See [Generators](#generators)

The below example uses a [`context`](#build-context) source type.
The root of the source is the `path/in/source` directory.
The source will include all `.txt` files within `path/in/source` except for `secret.txt`.

```yaml
sources:
  someSource:
    path: path/in/source
    includes:
      - "*.txt"
    excludes:
      - "secret.txt"
    context: {}
```

## Source Types

### Git

Git sources fetch a git repository at a specific commit, branch, or tag ref.
You can use either an SSH style git URL or an HTTPS style git URL.

For SSH style git URLs, if the client (such as the docker CLI) has provided
access to an SSH agent, that agent will be used to authenticate with the git
server.

```yaml
sources:
  someSource1:
    git:
      # This uses an SSH style git URL.
      url: git@github.com:myOrg/myRepo.git
      commit: 1234567890abcdef
  someSource2:
    git:
      # This uses an HTTPS style git URL.
      url: https://github.com/myOrg/myRepo.git
      commit: v1.2.3
      checksum: 1234567890abcdef # [Optional] Verify the ref resolves to this commit.
      keepGitDir: true # [Optional] Keep the .git directory when fetching the git source. Default: false
```

By default, Dalec will discard the `.git` directory when fetching a git source.
You can override this behavior by setting `keepGitDir: true` in the git configuration.

When `commit` is a branch or tag, `checksum` can be used to verify that the ref
resolves to the expected commit. This lets you fetch a tag while still pinning
the content to a known commit. BuildKit accepts a full or short hex commit hash
for `checksum`.

`checksum` requires BuildKit v0.22.0 or later. When using Docker's embedded
BuildKit backend, use Docker Engine v28.2.0 or later.

Fetching by tag can be useful when tools inspect git metadata during the build.
For example, Go build metadata and Kubernetes-style version tooling can use tag
information from `.git` when `keepGitDir: true` is set, while `checksum` still
ensures the tag resolves to the expected commit.

Git repositories are considered to be "directory" sources.

Authentication will be handled using some default secret names which are fetched
from the client:

1. Default SSH agent
2. Providing a build secret called `GIT_AUTH_HEADER` for header based auth
3. Providing a build secret called `GIT_AUTH_TOKEN` for token based auth

You can customize each of these by setting the appropriate field in the
git auth section (shown below with default values):

```yaml
  someSource1:
    git:
      # This uses an SSH style git URL.
      url: git@github.com:myOrg/myRepo.git
      commit: 1234567890abcdef
      auth:
        header: GIT_AUTH_HEADER # Default header secret used
        token: GIT_AUTH_TOKEN # Default token secret used
        ssh: default # Default SSH secret used
```

Note: These are secret names which are used to reference the secrets provided
by the client, not the actual secret values.

### HTTP

HTTP sources fetch a file from an HTTP URL. The HTTP source type is considered to be a "file" source.

The fetched file can be verified against a digest
if one is supplied. There is also a `permissions` field that can set the octal permissions
of the fetched file.

```yaml
sources:
  someSource1:
    http:
      url: https://example.com/someFile.txt
      # optional digest field
      digest: sha256:1234567890abcdef
      # optional permissions field
      permissions: 0644
```


### Build context

Clients provide a build context to Dalec.
As an example, here is how the Docker client provides a build context to Dalec:

```shell
docker build <some args> .
```

In this case the `.`, or current directory, is the build context.
Dalec is able to use the build context as a source:

```yaml
sources:
  someSource:
    context: {}
```

Note the empty brackets.
This is an unfortunate syntax requirement to not have `context` considered as a nil value.
This is the equivalent of the following:

```yaml
sources:
  someSource:
    context:
      name: "context"
```


Where `name: "context"`, not to be confused with the source type `context`, is named by convention by the docker CLI.
Additionally contexts can be passed in from the docker cli: `docker build --build-context <name>=<path>`.
Example, for `--build-context myContext=./someDir`:

```yaml
sources:
  someSource:
    context:
      name: "myContext"
```

{{< callout type="info" >}}
Note the "name" field in the context source type has nothing to do with the name
of the source in the sources mapping (e.g. `someSource` in the above example).
It is used to tell Dalec the name the *client* has provided the content as in
the build request.
{{< /callout >}}

This could also be written as below, since the `name: context` is the default and is the main build context passed in by the client:

```yaml
sources:
  someSource:
    context: {}
```

The `context` source type is considered to be a "directory" source.

### Inline

Inline sources are sources that are defined inline in the Dalec configuration.
You can only specify one of `file` or `dir` in an inline source.
Directories cannot be nested in inline sources.
Filenames must not contain a path separator (`/`).

```yaml
sources:
  someInlineFile:
    inline:
      # This is the content of the source.
      file:
        uid: 0
        gid: 0
        permissions: 0644
        contents: |
          some content
          some more content

  someInlineDir:
    inline:
      dir:
        uid: 0
        gid: 0
        permissions: 0755
        files:
          # This is the content of the source.
          file1:
            contents: |
              some content
              some more content
            permissions: 0644
            uid: 0
            gid: 0
          file2:
            contents: |
              some content
              some more content
            permissions: 0644
            uid: 0
            gid: 0
```

Inline sources with `file` are considered to be "file" sources.
Inline sources with `dir` are considered to be "directory" sources.

### Docker Image

Docker image sources fetch a docker image from a registry.
The output of this source is a directory containing the contents of the image.

```yaml
sources:
  someDockerImage:
    image:
      ref: docker.io/library/alpine:3.14
```

You can also run commands in the image before fetching the contents.
This is especially useful for generating content.

```yaml
sources:
  someDockerImage:
    image:
      ref: docker.io/library/alpine:3.14
      cmd:
        dir: / # Default path that command steps are executed in
        steps:
          - command: echo ${FOO} ${BAR}
            env: # Environment variables to set for the step
              FOO: foo
              BAR: bar
```

You can mount any other source type into the image as well.
Here's an example mounting an inline source, modifying it, and extracting the result:

```yaml
sources:
  someDockerImage:
    path: /bar # Extract `/bar` from he result of running the command in the docker image below
    image:
      ref: docker.io/library/alpine:3.14
      cmd:
        mounts: # Mount other sources into each command step
          - dest: /foo
            spec:
              inline:
                file:
                  uid: 0
                  gid: 0
                  permissions: 0644
                  contents: |
                    some content
                    some more content
        steps:
          - command: echo add some extra stuff >> /foo; mkdir /bar; cp /foo /bar

```

You can also mount other sources in individual steps:

```yaml
sources:
  someDockerImage:
    path: /bar # Extract `/bar` from he result of running the command in the docker image below
    image:
      ref: docker.io/library/alpine:3.14
      cmd:
        steps:
          - command: echo add some extra stuff >> /foo; mkdir /bar; cp /foo /bar
            mounts: # Mount other sources into each command step
              - dest: /foo
                spec:
                  inline:
                    file:
                      uid: 0
                      gid: 0
                      permissions: 0644
                      contents: |
                        some content
                        some more content
```

Each entry in `cmd.steps` is a build step with these fields:

- `command` (required): The command to run. It is wrapped as `/bin/sh -c "<command>"`, or the equivalent for the target distro.
- `env` (optional): Environment variables for this step.
- `mounts` (optional): Other sources to mount into this step. Each mount requires `dest` (the mount point; must not be `/`) and `spec` (a source).

`cmd` may also set `dir` (the working directory for the steps, default `/`) and `mounts` (mounts applied to every step).

You can use the docker image source to produce any kind of content for your build.

Docker image sources are considered to be "directory" sources.

### Build

Build sources allow you to build a dockerfile and use the resulting image as a source.
It takes as input another source which must include the dockerfile to build.
The default dockerfile path is `Dockerfile` just like a normal docker build.

```yaml
sources:
  someBuild:
    build:
      source: # Specify another source to use as the build context of this build operation
        git:
          url: https://github.com/project-dalec/dalec.git
          commit: v0.1.0
```

The above example will fetch the git repo and build the dockerfile at the root of the repo.

Here's another example using an inline source as the build source:

```yaml
  someBuild:
    path: /hello.txt
    build:
      dockerfile_path: other.Dockerfile # [Optional] Change dockerfile path. Default value: "Dockerfile"
      source:
        inline:
          dir:
            uid: 0
            gid: 0
            permissions: 0755
            files:
              Dockerfile:
                contents: |
                  FROM alpine:3.14 AS base
                  RUN echo "hello world" > /hello.txt

                  FROM scratch
                  COPY --from=base /hello.txt /hello.txt
```

You can also specify a `target` which is the name of the build stage to execute.
Build args can be specified as well as `args` which is a map of key value pairs.

Build sources are considered to be "directory" sources.

## Generators

Generators are used to generate a source from another source.
Currently the generators supported are `gomod`, `cargohome`, `pip`, `nodemod`, and `maven`.

## Build-time source filters

Dalec can load a build-time source filter configuration from a build context.
This is useful when a packaging or signing environment must reject specific
source files, but the package spec should not be changed.

The filter config is a YAML file with a `global_excludes` list:

```yaml
global_excludes:
  - "testdata/large-fixture.zip"
  - "vendor/**/examples/**"
```

Pass the config path with `DALEC_SOURCE_FILTER_CONFIG_PATH`. The file is read
from the `dalec-source-options` build context unless
`DALEC_SOURCE_FILTER_CONFIG_CONTEXT_NAME` names a different build context.

Example with Docker Buildx:

```console
$ docker buildx build \
  --build-arg DALEC_SOURCE_FILTER_CONFIG_PATH=source-filter.yml \
  --build-context dalec-source-options=./ci/dalec \
  ...
```

`global_excludes` patterns are evaluated relative to each source root. For
normal directory sources this uses the same filtering path as `sources.*.excludes`;
local context filters are pushed into BuildKit context loading. For generated
aggregate sources such as `gomod`, patterns are relative to the generated cache
root and are applied after generation.

### Gomod

The `gomod` generator manages a single go module cache for all sources that
specify it in the spec. It is expected that the build dependencies include a
go toolchain suitable for fetching go module dependencies.

Adding a gomod generator to 1 or more sources causes the following to occur automatically:

1. Fetch all go module dependencies for *all* sources in the spec that specify the generator
2. Keeps a single go module cache directory for all go module deps.
3. Adds the go module cache directory a source which gets included in source packages like a normal source.
4. Adds the `GOMODCACHE` environment variable to the build environment.

```yaml
sources:
  md2man:
    git:
        url: https://github.com/cpuguy83/go-md2man.git
        commit: v2.1.0
    generate:
      - subpath: "" # path inside the source to use as the root for the generator
        gomod: {} # Generates a go module cache to cache dependencies
```

The `gomod` generator also supports generating multiple modules in a single source. The `paths` field is a list of paths where the generator should fetch the dependencies. Assuming `src` looks like this:

```
.
├── module1
│   ├── go.mod
│   ├── go.sum
│   └── main.go
└── module2
    ├── go.mod
    ├── go.sum
    └── main.go
```

The dalec spec will look like this:

```yaml
sources:
  src:
    path: ./
    context: {}
    generate:
      - gomod:
          paths:
            - module1
            - module2
```

The `gomod` generator supports private go modules. The following example illustrates this:

```yaml
sources:
  src:
    path: ./
    git:
      url: https://github.com/project-dalec/dalec.git
      commit: main
      auth:
        token: GIT_AUTH_TOKEN
    generate:
      - gomod:
          auth:
            gitlab.com:
              header: GITLAB_GIT_AUTH_HEADER
            dev.azure.com:
              token: AZURE_GIT_AUTH_TOKEN
            anotherhost.com:
              ssh:
                id: default
                username: william_james_spode
```

In the above example, there are 4 hosts that have git authorization configured. The auth configuration for the host `github.com` (from the `git` source) will automatically be applied to the gomod auth configuration (no need to repeat it). In the `gomod` generator, `gitlab.com` is configured to use the build secret `GITLAB_GIT_AUTH_HEADER`, and `dev.azure.com` will use the build secret `AZURE_GIT_AUTH_TOKEN`. Finally, `anotherhost.com` is configured to use the ssh auth socket with id `default`, and ssh username `william_james_spode`. These build secrets and/or auth sockets must be supplied at build time. See [Git](#git) for more information on git auth in general.

#### Gomod Replace Directives

The `gomod` generator supports modifying go.mod files using `replace` directives. This is useful for:
- Replacing dependencies with local paths or forks
- Working with multi-module repositories that have inter-module dependencies

When replace directives are specified, Dalec automatically:
1. Applies the edits using `go mod edit`
2. Runs `go mod tidy` to update go.sum
3. Generates a unified diff patch
4. Applies the patch to the source before building

**Example using replace directive:**

```yaml
sources:
  myapp:
    git:
      url: https://github.com/example/myapp.git
      commit: v1.0.0
    generate:
      - gomod:
          edits:
            replace:
              # String format using Go's native syntax: "old => new"
              - "github.com/old/pkg@v1.0.0 => github.com/new/pkg@v2.0.0"
              # Struct format for more complex replacements
              - old: github.com/another/pkg
                new: ../local/path  # Can use local paths
```

**Example with multiple modules and replace directives:**

```yaml
sources:
  monorepo:
    git:
      url: https://github.com/example/monorepo.git
      commit: main
    generate:
      - gomod:
          paths:
            - module1
            - module2
          edits:
            replace:
              - "example.com/internal/shared@v0.0.0 => ../../shared"
```

The edits are applied to all modules specified in the `paths` field (or the root module if no paths are specified). This allows you to make consistent changes across a multi-module repository.

{{< callout type="info" >}}
The generated patches are created during preprocessing and are treated as internal sources. You don't need to manually create or maintain these patch files - Dalec handles this automatically based on your replace directives.
{{< /callout >}}

#### Drop require directives

The `gomod` generator also supports removing module requirements from `go.mod` using `drop` directives. This is useful when:
- A sub-module has been absorbed into its parent module in a newer version
- An upstream `go.mod` still requires a module that no longer exists as a separate package
- A replace directive upgrades a module to a version where a previously-separate sub-module was merged back

When drop directives are specified, Dalec runs `go mod edit -droprequire=<module>` before downloading dependencies.

**Example using drop directive:**

```yaml
sources:
  myapp:
    git:
      url: https://github.com/example/myapp.git
      commit: v1.0.0
    generate:
      - gomod:
          edits:
            replace:
              - "google.golang.org/grpc => google.golang.org/grpc@v1.79.3"
            drop:
              - google.golang.org/grpc/stats/opentelemetry
```

In this example, `grpc/stats/opentelemetry` was merged into the main `grpc` module at v1.79.0. The replace directive upgrades grpc, and the drop directive removes the now-orphaned sub-module requirement that would otherwise cause `go mod tidy` to fail.

#### Godebug directives

The `gomod` generator can also set [`godebug` directives](https://go.dev/doc/godebug) in `go.mod`. These change the default `GODEBUG` settings of binaries built from the module, for example to turn off a behavior introduced by a newer Go release, without having to patch the source by hand.

When godebug directives are specified, Dalec runs `go mod edit -godebug=<key>=<value>` for each entry. Each entry must be in `key=value` form. Setting godebug directives with `go mod edit` requires Go 1.23 or newer.

**Example using godebug directives:**

```yaml
sources:
  myapp:
    git:
      url: https://github.com/example/myapp.git
      commit: v1.0.0
    generate:
      - gomod:
          edits:
            godebug:
              - tlsmlkem=0
              - tlssecpmlkem=0
```

### Cargohome

The `cargohome` generator keeps registry dependencies as `.crate` archives without
their unpacked copies in `registry/src`. Cargo unpacks them during the build without network access.

```yaml
sources:
  md2man:
    git:
        url: https://github.com/cpuguy83/go-md2man.git
        commit: v2.1.0
    generate:
      - subpath: "" # path inside the source to use as the root for the generator
        cargohome: {} # Generates a cargo home cache to cache dependencies
```

### Pip

The `pip` generator manages a single pip cache for all sources that specify it in the spec. It is expected that the build dependencies include a Python toolchain with pip suitable for fetching Python package dependencies.

Adding a pip generator to 1 or more sources causes the following to occur automatically:

1. Fetch all pip dependencies for *all* sources in the spec that specify the generator
2. Installs pip dependencies for each specified path within the source
3. Makes the installed dependencies available during the build process

```yaml
sources:
  python-app:
    git:
        url: https://github.com/example/python-app.git
        commit: v1.0.0
    generate:
      - subpath: "" # path inside the source to use as the root for the generator
        pip: {} # Generates a pip cache to cache dependencies
```

The `pip` generator supports the following configuration options:

- `requirements_file`: Specify a custom requirements file name (default: "requirements.txt")
- `index_url`: Specify a custom PyPI index URL
- `extra_index_urls`: Specify additional PyPI index URLs

The pip generator always uses `--no-binary=:all:` to force source builds for all packages, ensuring architecture independence and reproducible builds.

```yaml
sources:
  python-app:
    git:
        url: https://github.com/example/python-app.git
        commit: v1.0.0
    generate:
        pip:
          requirements_file: "requirements.txt"
          index_url: "https://pypi.org/simple/"
          extra_index_urls:
            - "https://custom-pypi.example.com/simple/"
```

The `pip` generator also supports generating dependencies from multiple requirements files in a single source using the `paths` field:

```yaml
sources:
  python-monorepo:
    path: ./
    context: {}
    generate:
      - pip:
          paths:
            - app1
            - app2
```

### NodeMod

Similar to that of the `gomod` generator, we can generate `node_modules` dependencies for javascript projects. The `nodemod` generator manages node module dependencies for all sources that specify it in the spec. It is expected that the build dependencies include npm and Node.js suitable for fetching node module dependencies.

Adding a nodemod generator to 1 or more sources causes the following to occur automatically:

1. Fetch all node module dependencies for *all* sources in the spec that specify the generator
2. Installs node_modules for each specified path within the source
3. Makes the installed dependencies available during the build process

```yaml
sources:
  my-node-app:
    git:
        url: https://github.com/<fake-org>/my-node-app.git
        commit: v1.0.0
    generate:
      - subpath: "" # path inside the source to use as the root for the generator
        nodemod: {} # Generates node_modules to cache dependencies
```

The `nodemod` generator also supports generating dependencies for multiple package.json files in a single source. The `paths` field is a list of paths where the generator should run `npm install`. Assuming `src` looks like this:

```
.
├── frontend
│   ├── package.json
│   ├── package-lock.json
│   └── src/
└── backend
    ├── package.json
    ├── package-lock.json
    └── server.js
```

The dalec spec will look like this:

```yaml
sources:
  src:
    path: ./
    context: {}
    generate:
      - nodemod:
          paths:
            - frontend
            - backend
```

This will run `npm install` in both the `frontend` and `backend` directories, ensuring that each has its dependencies installed in the appropriate `node_modules` directory.

{{< callout type="info" >}}
The `nodemod` generator uses `npm` under the hood to fetch dependencies.
Depending on the dependencies being fetched, this may result in platform-specific binaries being included in the source
which makes the produced source packages impure and not portable across different CPU architectures.
{{< /callout >}}

### Maven

The `maven` generator fills a Maven local repository with the dependencies of a Maven project, so that Maven can build without network access.
It runs `mvn dependency:go-offline` in the source with network access, using the `mvn` from the build dependencies, so add Maven and a JDK to the build dependencies.

Adding a maven generator to 1 or more sources causes the following to occur automatically:

1. Run `mvn dependency:go-offline` (or the configured goals) in the source, after its patches are applied
2. Put everything Maven downloads in a single Maven local repository
3. During the build, set `MAVEN_REPO_LOCAL` to the repository and `MAVEN_ARGS` to `--offline -Dmaven.repo.local=$MAVEN_REPO_LOCAL`, keeping any `MAVEN_ARGS` from `build.env`

```yaml
sources:
  java-app:
    git:
      url: https://github.com/example/java-app.git
      commit: v1.0.0
    generate:
      - maven:
          # The profiles and properties the build uses, so that the same dependencies are resolved
          args: ["-Pdist", "-Dnetty.version=4.2.21.Final"]

dependencies:
  build:
    maven: {}
    msopenjdk-21: {}
```

The `maven` generator supports the following configuration options:

- `paths`: The directories to run `mvn` in, relative to the generator subpath (default: `["."]`)
- `args`: Extra arguments for `mvn`, such as profiles (`-P`), properties (`-D`) or a settings file (`-s`)
- `goals`: The goals that resolve the dependencies (default: `["dependency:go-offline"]`)

Maven runs each goal with the project's configuration of its plugin, including the plugin version that the project pins and any `default-cli` execution configuration, which applies to goals run from the command line and can leave out dependencies (for example `<includeScope>runtime</includeScope>`).
To run another version without that configuration, give the full plugin coordinates and an execution id that the project doesn't define, for example `org.apache.maven.plugins:maven-dependency-plugin:3.11.0:go-offline@dalec`.

`dependency:go-offline` resolves the project's dependencies and plugins, but not the artifacts that some plugins resolve only while they run, such as a compiler bridge or a `protoc` binary.
Add each file that the offline build reports missing as an `http` source with a digest, and copy it into the repository before running Maven:

```yaml
sources:
  protoc:
    http:
      url: https://repo1.maven.org/maven2/com/google/protobuf/protoc/4.33.5/protoc-4.33.5-linux-x86_64.exe
      digest: sha256:<digest of the file>

build:
  steps:
    - command: |
        install -D -m 0755 protoc "$MAVEN_REPO_LOCAL/com/google/protobuf/protoc/4.33.5/protoc-4.33.5-linux-x86_64.exe"
        cd java-app && mvn package
```

{{< callout type="info" >}}
Maven 3.9 and later read `MAVEN_ARGS`. With older versions, pass it on the command line, for example `mvn $MAVEN_ARGS package`.
The repository can hold platform-specific files, such as native libraries or binaries for the build platform.
{{< /callout >}}

## Patches

Dalec supports applying patches to sources. Patches must be specified in the
sources section just like any other type of source.
To apply a source as a patch to another source there is a patches section that
is a mapping of the source name you want to apply a patch to, to an ordered list
of sources that are the patch to apply.

```yaml
sources:
  md2man:
    git:
      url: https://github.com/cpuguy83/go-md2man.git
        commit: v2.0.3
    generate:
      gomod: {} # Generates a go module cache to cache dependencies
  md2man-patch:
    http:
      url: https://github.com/cpuguy83/go-md2man/commit/fd6bc094ed445b6954a67df55e75d7db95fa8879.patch

patches:
  m2dman: # Name of the source we want to patch.
      # Each entry is a patch spec and points to a source listed in the `sources` section
    - source: md2man-patch # The name of the source that contains the patch
      path: "" # Path inside the patch source where the patch file is located.
    # Add more patches to the list (After adding them to the sources section) if needed
```

Each patch in the list of patch sources MUST be pointing to a file. When the
patch source is a file-based source, such as `http`, the `path` parameter in the
patch spec must not be set. When the patch is a directory-based source, such as
`context`, the `path` parameter in the patch spec must be set AND referencing a file
in the source.
See the source type definitions for if a source type is directory or file based.

Here is another example using a directory-backed source for patches. In the
example we'll also sow using multiple patch files from the same source.

```yaml
sources:
  md2man:
    git:
      url: https://github.com/cpuguy83/go-md2man.git
      commit: v2.0.3
  localPatches:
    context: {}


patches:
  md2man:
    - source: localPatches
      path: patches/some0.patch
    - source: localPatches
      path: patches/some2.patch
```

Note: If you want to optimize the above example you can use the `includes`
feature on the context source so that only the needed files are fetched during
the build.

```yaml
sources:
  md2man:
    git:
      url: https://github.com/cpuguy83/go-md2man.git
      commit: v2.0.3
  localPatches:
    context: {}
    includes:
      - patches/some0.patch
      - patches/some1.patch

patches:
  md2man:
    - source: localPatches
      path: patches/some0.patch
    - source: localPatches
      path: patches/some2.patch
```

Here is another example where we have a directory-based source with a subpath
defined on the source. Note that even if the subpath is pointing to a file, it
is still considered a directory-based source and still requires specifying a path
in the patch spec.

```yaml
sources:
  md2man:
    git:
      url: https://github.com/cpuguy83/go-md2man.git
      commit: v2.0.3
  localPatches:
    context: {}
    path: patches/some0.patch

patches:
  md2man:
    - source: localPatches
      path: some0.patch
```

## Advanced Source Configurations

You can see more advanced configurations in our [test fixtures](https://github.com/project-dalec/dalec/tree/main/test/fixtures).
These are in here to test lots of different edge cases and are only mentioned to provide examples of what might be possible
when these simple configurations are not enough.
The examples in that directory are not exhaustive and are not guaranteed to work in all cases or with all inputs and are
there strictly for testing purposes.
