// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package convert_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/moby/buildkit/solver/pb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/siderolabs/bldr/internal/pkg/constants"
	"github.com/siderolabs/bldr/internal/pkg/convert"
	"github.com/siderolabs/bldr/internal/pkg/environment"
	"github.com/siderolabs/bldr/internal/pkg/solver"
	"github.com/siderolabs/bldr/internal/pkg/types/v1alpha2"
)

func TestJobsSecret(t *testing.T) {
	const script = "make -j $(nproc)"

	var platform environment.Platform

	require.NoError(t, platform.Set("linux/amd64"))

	def, err := convert.MarshalLLB(t.Context(), &solver.PackageGraph{Root: &solver.PackageNode{
		Name: "example",
		Pkg: &v1alpha2.Pkg{
			Name:     "example",
			Variant:  v1alpha2.Alpine,
			Steps:    []v1alpha2.Step{{Build: v1alpha2.Instructions{script}}},
			Finalize: []v1alpha2.Finalize{{From: "/rootfs", To: "/"}},
		},
	}}, nil, &environment.Options{BuildPlatform: platform, TargetPlatform: platform})
	require.NoError(t, err)

	var stepExecs, otherExecs int

	for _, dt := range def.Def {
		var op pb.Op

		require.NoError(t, op.UnmarshalVT(dt))

		exec := op.GetExec()
		if exec == nil {
			continue
		}

		for _, mount := range exec.Mounts {
			assert.NotEqual(t, pb.MountType_SECRET, mount.MountType, "jobs secret should not be mounted as a file")
		}

		if !slices.ContainsFunc(exec.Meta.Args, func(arg string) bool { return strings.Contains(arg, script) }) {
			// execs which do not run step scripts (e.g. base image setup) don't get the secret
			otherExecs++

			assert.Empty(t, exec.Secretenv)

			continue
		}

		stepExecs++

		require.Len(t, exec.Secretenv, 1)

		assert.Equal(t, constants.JobsSecretID, exec.Secretenv[0].ID)
		assert.Equal(t, constants.JobsEnvVar, exec.Secretenv[0].Name)
		assert.True(t, exec.Secretenv[0].Optional)

		// the cap is applied by the script preamble (see TestJobsPreamble), only if the cap is set
		require.NotEmpty(t, exec.Meta.Args)

		stepScript := exec.Meta.Args[len(exec.Meta.Args)-1]

		assert.True(t, strings.HasPrefix(stepScript, `if [ -n "${BLDR_JOBS:-}" ]; then`), stepScript)
		assert.Contains(t, stepScript, "nproc() {")

		for _, name := range constants.JobsCappedEnvVars {
			assert.Contains(t, stepScript, "export "+name+"=")
		}

		assert.True(t, strings.HasSuffix(stepScript, script), stepScript)
	}

	assert.Equal(t, 1, stepExecs)
	assert.Positive(t, otherExecs)
}
