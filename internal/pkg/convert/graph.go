// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package convert

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/moby/buildkit/client/llb"

	"github.com/siderolabs/bldr/internal/pkg/constants"
	"github.com/siderolabs/bldr/internal/pkg/environment"
	"github.com/siderolabs/bldr/internal/pkg/solver"
	"github.com/siderolabs/bldr/internal/pkg/types/v1alpha2"
)

// GraphLLB wraps PackageGraph to provide LLB conversion.
//
// GraphLLB caches common images used in the build.
type GraphLLB struct {
	*solver.PackageGraph
	solverFn SolverFunc

	Options *environment.Options

	BaseImages   map[v1alpha2.Variant]llb.State
	Checksummer  llb.State
	LocalContext llb.State

	baseImageProcessor llbProcessor
	cache              map[*solver.PackageNode]llb.State

	commonRunOptions []llb.RunOption
}

type llbProcessor func(llb.State) llb.State

// NewGraphLLB creates new GraphLLB and initializes shared images.
func NewGraphLLB(graph *solver.PackageGraph, solverFn SolverFunc, options *environment.Options) *GraphLLB {
	result := &GraphLLB{
		PackageGraph: graph,
		Options:      options,
		solverFn:     solverFn,
		cache:        make(map[*solver.PackageNode]llb.State),
	}

	if options.ProxyEnv != nil {
		result.commonRunOptions = append(result.commonRunOptions, llb.WithProxy(*options.ProxyEnv))
	}

	result.buildBaseImages()
	result.buildChecksummer()
	result.buildLocalContext()

	return result
}

// jobsRunOption exposes the optional build parallelism cap secret to the step scripts.
//
// The exec op only records the secret ID and the environment variable name, the value
// is fetched from the client at the execution time, so it doesn't affect the cache key.
func jobsRunOption() llb.RunOption {
	// no destination: expose the secret only as an environment variable, not as a file mount
	return llb.AddSecretWithDest(
		constants.JobsSecretID,
		nil,
		llb.SecretAsEnvName(constants.JobsEnvVar),
		llb.SecretOptional,
	)
}

// jobsPreamble is prepended to the step scripts to apply the build parallelism cap.
//
// If the cap is set, it:
//
//   - exports constants.JobsCappedEnvVars capped to the value of the cap;
//   - defines `nproc` shell function which caps the output of the `nproc` command, as BusyBox `nproc`
//     ignores OMP_THREAD_LIMIT (the function applies only to the step script itself, not to the processes
//     it runs).
//
// Without the cap nothing is changed: BuildKit sets the environment variable of a missing optional
// secret to an empty string, and e.g. OpenMP runtimes warn about an empty value.
//
// The preamble runs before `set -eou pipefail` of the step script, and it should be POSIX shell compatible.
var jobsPreamble = buildJobsPreamble()

func buildJobsPreamble() string {
	var sb strings.Builder

	fmt.Fprintf(&sb, `if [ -n "${%[1]s:-}" ]; then
case "${%[1]s}" in *[!0-9]*|0*) echo "%[1]s should be a positive integer, got '${%[1]s}'" >&2; exit 1;; esac
_bldr_jobs_cap() { case "$1" in ''|*[!0-9]*) echo "$1";; *) if [ "$1" -gt "${%[1]s}" ]; then echo "${%[1]s}"; else echo "$1"; fi;; esac; }
nproc() { _bldr_nproc=$(command nproc "$@") && _bldr_jobs_cap "${_bldr_nproc}"; }
`, constants.JobsEnvVar)

	for _, name := range constants.JobsCappedEnvVars {
		fmt.Fprintf(&sb, "export %[2]s=\"$(_bldr_jobs_cap \"${%[2]s:-${%[1]s}}\")\"\n", constants.JobsEnvVar, name)
	}

	sb.WriteString("fi\n")

	return sb.String()
}

func (graph *GraphLLB) buildBaseImages() {
	graph.BaseImages = make(map[v1alpha2.Variant]llb.State)

	addPkg := func(root llb.State) llb.State {
		return root.File(
			llb.Mkdir(pkgDir, constants.DefaultDirMode),
			llb.WithCustomNamef("%smkdir %s", graph.Options.CommonPrefix, pkgDir),
		).Dir(pkgDir)
	}

	addEnv := func(root llb.State) llb.State {
		vars := graph.Options.GetVariables()
		keys := make([]string, 0, len(vars))

		for key := range vars {
			keys = append(keys, key)
		}

		sort.Strings(keys)

		for _, key := range keys {
			root = root.AddEnv(key, vars[key])
		}

		return root
	}

	graph.baseImageProcessor = func(root llb.State) llb.State {
		return addEnv(addPkg(root))
	}

	// Pin the base image to the build platform, like `FROM --platform=$BUILDPLATFORM`.
	// This stamps the build platform onto every op derived from the base (RUN,
	// COPY, …) so buildkit schedules them on the build-platform worker/node — the
	// basis for cross-compilation. For a native build, build == target, so this is
	// a no-op; for a cross build it keeps the heavy work on the build platform
	// while dependencies pinned to the target platform are pulled as-is.
	buildPlatform := graph.Options.BuildPlatform.PlatformSpec

	graph.BaseImages[v1alpha2.Alpine] = graph.baseImageProcessor(llb.Image(
		constants.DefaultBaseImage,
		llb.WithCustomName(graph.Options.CommonPrefix+"base"),
	).Platform(buildPlatform).Run(
		append(
			graph.commonRunOptions,
			llb.Shlex("apk --no-cache --update add bash"),
			llb.WithCustomName(graph.Options.CommonPrefix+"base-apkinstall"),
		)...,
	).Run(
		append(
			graph.commonRunOptions,
			llb.Args([]string{"ln", "-svf", "/bin/bash", "/bin/sh"}),
			llb.WithCustomName(graph.Options.CommonPrefix+"base-symlink"),
		)...,
	).Root())

	graph.BaseImages[v1alpha2.Scratch] = graph.baseImageProcessor(llb.Scratch().Platform(buildPlatform))
}

func (graph *GraphLLB) buildChecksummer() {
	// Pin to the build platform: the checksum step runs `sha512sum` (an exec), so
	// it must run on the build-platform worker rather than be emulated on the
	// target one.
	graph.Checksummer = llb.Image(
		constants.StageXBusyboxImage,
		llb.WithCustomName(graph.Options.CommonPrefix+"cksum"),
	).Platform(graph.Options.BuildPlatform.PlatformSpec)
}

func (graph *GraphLLB) buildLocalContext() {
	graph.LocalContext = llb.Local(
		"context",
		llb.ExcludePatterns(
			[]string{
				"**/.*",
				"**/" + constants.PkgYaml,
				"**/" + constants.VarsYaml,
			},
		),
		llb.ExcludePatterns([]string{
			"_out/",
		}),
		llb.WithCustomName(graph.Options.CommonPrefix+"context"),
	)
}

// Build converts package graph to LLB.
func (graph *GraphLLB) Build(ctx context.Context) (llb.State, error) {
	return NewNodeLLB(graph.Root, graph).Build(ctx)
}

// Marshal returns marshaled LLB.
func (graph *GraphLLB) Marshal(ctx context.Context) (*llb.Definition, error) {
	out, err := graph.Build(ctx)
	if err != nil {
		return nil, err
	}

	out = out.SetMarshalDefaults(graph.Options.BuildPlatform.LLBPlatform)

	return out.Marshal(ctx)
}
