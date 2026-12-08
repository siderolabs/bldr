// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package convert

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"sort"

	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/frontend/gateway/client"
	"github.com/moby/buildkit/solver/pb"
	"github.com/opencontainers/go-digest"
	"github.com/siderolabs/gen/xslices"

	"github.com/siderolabs/bldr/internal/pkg/constants"
	"github.com/siderolabs/bldr/internal/pkg/environment"
	"github.com/siderolabs/bldr/internal/pkg/sbom"
	"github.com/siderolabs/bldr/internal/pkg/solver"
	"github.com/siderolabs/bldr/internal/pkg/types/v1alpha2"
	"github.com/siderolabs/bldr/internal/version"
)

const (
	tmpDir = "/tmp/build"
	pkgDir = "/pkg"

	// verifyMount is where the download stage is mounted into the checksummer container
	// (see stepDownload).
	verifyMount = "/.bldr/verify"
)

func defaultCopyOptions(options *environment.Options, reproducible bool) *llb.CopyInfo {
	copyOptions := &llb.CopyInfo{
		CopyDirContentsOnly: true,
		CreateDestPath:      true,
		FollowSymlinks:      true,
	}

	if reproducible {
		copyOptions.ChownOpt = &llb.ChownOpt{
			User: &llb.UserOpt{
				UID: 0,
			},
			Group: &llb.UserOpt{
				UID: 0,
			},
		}

		if !options.SourceDateEpoch.IsZero() {
			copyOptions.CreatedTime = &options.SourceDateEpoch
		}
	}

	return copyOptions
}

// NodeLLB wraps PackageNode to provide LLB conversion.
type NodeLLB struct {
	*solver.PackageNode

	Graph  *GraphLLB
	Prefix string
}

// NewNodeLLB wraps PackageNode for LLB conversion.
func NewNodeLLB(node *solver.PackageNode, graph *GraphLLB) *NodeLLB {
	return &NodeLLB{
		PackageNode: node,

		Graph:  graph,
		Prefix: graph.Options.CommonPrefix + node.Name + ":",
	}
}

func (node *NodeLLB) base() llb.State {
	return node.Graph.BaseImages[node.Pkg.Variant]
}

func (node *NodeLLB) install(root llb.State) llb.State {
	if len(node.Pkg.Install) > 0 {
		root = root.Run(
			append(
				node.Graph.commonRunOptions,
				llb.Args(
					append([]string{"/sbin/apk", "add", "--no-cache"}, node.Pkg.Install...),
				),
				llb.WithCustomName(node.Prefix+"apk-install"),
			)...,
		).Root()
	}

	return root
}

func (node *NodeLLB) context(root llb.State) llb.State {
	relPath := node.Pkg.BaseDir

	root = root.File(
		llb.Copy(node.Graph.LocalContext, filepath.Join("/", relPath), pkgDir, defaultCopyOptions(node.Graph.Options, false)),
		llb.WithCustomNamef(node.Prefix+"context %s -> %s", relPath, pkgDir),
	)

	for _, extraFile := range node.Pkg.GetTemplatedFiles() {
		directory := filepath.Dir(extraFile.Path)

		if directory != "." {
			root = root.File(
				llb.Mkdir(filepath.Join(pkgDir, directory), constants.DefaultDirMode, llb.WithParents(true)),
				llb.WithCustomNamef(node.Prefix+"mkdir %s", filepath.Join(pkgDir, directory)),
			)
		}

		root = root.File(
			llb.Mkfile(filepath.Join(pkgDir, extraFile.Path), 0o644, extraFile.Content),
			llb.WithCustomNamef(node.Prefix+"mkfile %s", filepath.Join(pkgDir, extraFile.Path)),
		)
	}

	return root
}

func (node *NodeLLB) convertDependency(ctx context.Context, dep solver.PackageDependency) (depState llb.State, srcName string, err error) {
	if dep.IsInternal() {
		// A dependency is a build input consumed on the platform this build
		// executes on (BuildPlatform), unless it explicitly overrides its
		// platform (e.g. a target-arch sysroot). It must be built in a clean
		// single-platform (build == target) context at that platform.
		depPlatform := node.Graph.Options.BuildPlatform.ID
		if dep.Platform != "" {
			depPlatform = dep.Platform
		}

		// Building inline shares the current graph's options, which is only
		// correct when this is not a cross build (BuildPlatform == TargetPlatform)
		// and the dependency wants that same platform. Otherwise (cross build, or
		// a platform override) re-solve the dependency at its own platform so it
		// builds natively there rather than inheriting the parent's target arch.
		crossBuild := node.Graph.Options.BuildPlatform.ID != node.Graph.Options.TargetPlatform.ID

		if !crossBuild && depPlatform == node.Graph.Options.BuildPlatform.ID {
			depState, err = NewNodeLLB(dep.Node, node.Graph).Build(ctx)
			if err != nil {
				return llb.Scratch(), "", err
			}
		} else {
			platform, ok := environment.Platforms[depPlatform]
			if !ok {
				return llb.Scratch(), "", fmt.Errorf("platform %q not supported", depPlatform)
			}

			var res *client.Result

			res, err = node.Graph.solverFn(ctx, platform, dep.Node.Name)
			if err != nil {
				return llb.Scratch(), "", err
			}

			var ref client.Reference

			ref, err = res.SingleRef()
			if err != nil {
				return llb.Scratch(), "", err
			}

			depState, err = ref.ToState()
			if err != nil {
				return llb.Scratch(), "", err
			}
		}

		srcName = dep.Node.Name
	} else {
		depState = llb.Image(dep.Image)
		srcName = dep.Image

		if dep.Platform != "" {
			platform, ok := environment.Platforms[dep.Platform]
			if !ok {
				return llb.Scratch(), "", fmt.Errorf("platform %q not supported", dep.Platform)
			}

			depState = llb.Image(dep.Image, platform.LLBPlatform)
		}
	}

	return depState, srcName, nil
}

func (node *NodeLLB) dependencies(ctx context.Context, root llb.State) (llb.State, error) {
	deps := make([]solver.PackageDependency, 0, len(node.Dependencies))

	// collect all the dependencies including transitive runtime dependencies
	// into a list, and then build LLB deduplicating dependencies on the fly

	// order is preserved in general with runtime dependencies following direct dependency,
	// but due to deduplication all the duplicates are removed (only first appearance
	// stays in the list)

	for _, dep := range node.Dependencies {
		deps = append(deps, dep)
		if dep.Node != nil {
			deps = append(deps, dep.Node.RuntimeDependencies()...)
		}
	}

	seen := map[string]struct{}{}

	stages := []llb.State{root}

	for _, dep := range deps {
		if _, alreadyProcessed := seen[dep.ID()]; alreadyProcessed {
			continue
		}

		seen[dep.ID()] = struct{}{}

		depState, srcName, err := node.convertDependency(ctx, dep)
		if err != nil {
			return llb.Scratch(), err
		}

		if dep.Src() == "/" && dep.Dest() == "/" {
			// skip copying if the source and destination are "/"
			stages = append(stages, depState)
		} else {
			stages = append(
				stages,
				llb.Scratch().File(
					llb.Copy(depState, dep.Src(), dep.Dest(), defaultCopyOptions(node.Graph.Options, false)),
					llb.WithCustomNamef(node.Prefix+"copy --from %s %s -> %s", srcName, dep.Src(), dep.Dest()),
				),
			)
		}
	}

	if len(stages) == 1 {
		return root, nil
	}

	return root.WithOutput(llb.Merge(stages, llb.WithCustomName(node.Prefix+"copy")).Output()), nil
}

func (node *NodeLLB) stepTmpDir(root llb.State, step *v1alpha2.Step) llb.State {
	if step.TmpDir == "" {
		step.TmpDir = tmpDir
	}

	return root.File(
		llb.Mkdir(step.TmpDir, constants.DefaultDirMode, llb.WithParents(true)),
		llb.WithCustomName(node.Prefix+"mkdir "+step.TmpDir),
	).Dir(step.TmpDir)
}

func (node *NodeLLB) stepDownload(root llb.State, step v1alpha2.Step) llb.State {
	if len(step.Sources) == 0 {
		return root
	}

	stages := []llb.State{root}

	for _, source := range step.Sources {
		download := llb.HTTP(
			source.URL,
			llb.Header(llb.HTTPHeader{Accept: "*/*", UserAgent: fmt.Sprintf("BLDR/%s", version.Tag)}),
			llb.Filename(filepath.Join("/", source.Destination)),
			llb.Checksum(digest.NewDigestFromEncoded(digest.SHA256, source.SHA256)),
			llb.WithCustomNamef(node.Prefix+"download %s -> %s", source.URL, source.Destination),
		)

		stage := llb.Scratch().File(
			llb.Copy(download, "/", step.TmpDir, defaultCopyOptions(node.Graph.Options, false)),
			llb.WithCustomName(node.Prefix+"download finalize"),
		)

		// Verify the checksum with the download stage mounted into the checksummer container,
		// and take the mount (not the container rootfs) as the result. The command writes
		// nothing, so the result is the download stage itself, but it now depends on the
		// verification having succeeded.
		//
		// This has to be an exec rather than a copy from a marker directory: a copy gets a
		// content-based cache key for its source, and that key is identical across all
		// packages and builds, so every historical result links to it and BuildKit spends
		// one synchronous cache DB write per such result on each lookup. An exec is keyed by
		// its definition only.
		verify := node.Graph.Checksummer.File(
			llb.Mkfile("/checksums", 0o644, source.ToSHA512Sum()),
			llb.WithCustomName(node.Prefix+"cksum-prepare"),
		).Run(
			append(
				node.Graph.commonRunOptions,
				llb.Shlex("sha512sum -c -w /checksums"),
				llb.Dir(path.Join(verifyMount, step.TmpDir)),
				llb.WithCustomName(node.Prefix+"cksum-verify"),
				llb.Network(pb.NetMode_NONE),
			)...,
		)

		stages = append(stages, verify.AddMount(verifyMount, stage))
	}

	return root.WithOutput(llb.Merge(stages, llb.WithCustomName(node.Prefix+"download")).Output())
}

func (node *NodeLLB) stepEnvironment(root llb.State, step v1alpha2.Step) llb.State {
	vars := step.Env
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

func (node *NodeLLB) stepScripts(root llb.State, i int, step v1alpha2.Step) llb.State {
	for _, script := range []struct {
		Desc         string
		Instructions v1alpha2.Instructions
		// Detached script modifications to the files are  not propagated to the next steps.
		Detached bool
	}{
		{"prepare", step.Prepare, false},
		{"build", step.Build, false},
		{"install", step.Install, false},
		{"test", step.Test, true},
	} {
		if len(script.Instructions) == 0 {
			continue
		}

		scriptRoot := root

		for _, instruction := range script.Instructions {
			runOptions := append([]llb.RunOption(nil), node.Graph.commonRunOptions...)
			runOptions = append(runOptions, jobsRunOption())

			switch step.Network {
			case v1alpha2.NetworkModeNone:
				runOptions = append(runOptions, llb.Network(pb.NetMode_NONE))
			case v1alpha2.NetworkModeHost:
				runOptions = append(runOptions, llb.Network(pb.NetMode_HOST))
			case v1alpha2.NetworkModeDefault: // do nothing
			}

			runOptions = append(runOptions, xslices.Map(step.CachePaths, func(p string) llb.RunOption {
				return llb.AddMount(
					p,
					llb.Scratch(),
					llb.AsPersistentCacheDir(
						path.Clean(node.Graph.Options.CacheIDNamespace+"/"+p),
						llb.CacheMountShared,
					),
				)
			})...)

			runOptions = append(
				runOptions,
				llb.Args([]string{
					node.Pkg.Shell.Get(),
					"-c",
					jobsPreamble + instruction.Script(),
				}),
				llb.WithCustomName(fmt.Sprintf("%s%s-%d", node.Prefix, script.Desc, i)),
				llb.AddEnv("PKG_NAME", node.Pkg.Name),
			)

			if node.Graph.Options.NoCache {
				runOptions = append(runOptions, llb.IgnoreCache)
			}

			scriptRoot = scriptRoot.Run(runOptions...).Root()
		}

		if script.Detached {
			// Discard the detached result, but keep the dependency on it, by running a no-op
			// with the result mounted read-only. The mount target is the step's tmp dir, which
			// already exists, so the exec leaves no new directory behind in the step root.
			//
			// An exec is keyed by its definition only. A copy from a marker directory would get
			// a content-based cache key which is identical across all packages and builds, and
			// BuildKit links every historical result to such a key on each lookup (see
			// stepDownload).
			runOptions := append([]llb.RunOption(nil), node.Graph.commonRunOptions...)

			runOptions = append(
				runOptions,
				llb.Args([]string{node.Pkg.Shell.Get(), "-c", "true"}),
				llb.AddMount(step.TmpDir, scriptRoot, llb.Readonly),
				llb.Network(pb.NetMode_NONE),
				llb.WithCustomNamef("%s%s-%d-discard", node.Prefix, script.Desc, i),
			)

			if node.Graph.Options.NoCache {
				runOptions = append(runOptions, llb.IgnoreCache)
			}

			root = root.Run(runOptions...).Root()
		} else {
			root = scriptRoot
		}
	}

	return root
}

func (node *NodeLLB) stepSBOM(root llb.State, step v1alpha2.Step) (llb.State, error) {
	if step.SBOM.OutputPath == "" {
		return root, nil
	}

	sbomDoc, err := sbom.CreatePackageSBOM(node.Pkg, step.SBOM)
	if err != nil {
		return llb.Scratch(), fmt.Errorf("creating SBOM: %w", err)
	}

	sbomJSON, err := sbom.ToSpdxJSON(*sbomDoc, node.Graph.Options.SourceDateEpoch)
	if err != nil {
		return llb.Scratch(), fmt.Errorf("encoding SBOM: %w", err)
	}

	root = root.File(
		llb.Mkdir(filepath.Dir(step.SBOM.OutputPath), constants.DefaultDirMode, llb.WithParents(true)),
	)

	root = root.File(
		llb.Mkfile(step.SBOM.OutputPath, 0o644, []byte(sbomJSON)),
	)

	return root, nil
}

func (node *NodeLLB) step(root llb.State, i int, step v1alpha2.Step) (llb.State, error) {
	root = node.stepTmpDir(root, &step)
	root = node.stepDownload(root, step)
	root = node.stepEnvironment(root, step)
	root = node.stepScripts(root, i, step)

	return node.stepSBOM(root, step)
}

func (node *NodeLLB) finalize(root llb.State) llb.State {
	stages := make([]llb.State, 0, len(node.Pkg.Finalize))

	for _, fin := range node.Pkg.Finalize {
		stages = append(
			stages,
			llb.Scratch().File(
				llb.Copy(root, fin.From, fin.To, defaultCopyOptions(node.Graph.Options, true)),
				llb.WithCustomNamef(node.Prefix+"finalize %s -> %s", fin.From, fin.To),
			),
		)
	}

	return llb.Merge(stages, llb.WithCustomName(node.Prefix+"finalize"))
}

// Build converts PackageNode to buildkit LLB.
func (node *NodeLLB) Build(ctx context.Context) (llb.State, error) {
	if state, ok := node.Graph.cache[node.PackageNode]; ok {
		return state, nil
	}

	root := node.base()

	root, err := node.dependencies(ctx, root)
	if err != nil {
		return llb.Scratch(), err
	}

	root = node.install(root)
	root = node.context(root)

	for i, step := range node.Pkg.Steps {
		root, err = node.step(root, i, step)
		if err != nil {
			return llb.Scratch(), fmt.Errorf("package %q step %d: %w", node.Name, i, err)
		}
	}

	root = node.finalize(root)

	node.Graph.cache[node.PackageNode] = root

	return root, nil
}
