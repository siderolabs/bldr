// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package convert

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestJobsPreamble runs the jobs preamble in the POSIX shells available on the host.
func TestJobsPreamble(t *testing.T) {
	// fake nproc which ignores OMP_THREAD_LIMIT (like BusyBox nproc) and reports 8 CPUs
	binDir := t.TempDir()

	require.NoError(t, os.WriteFile(filepath.Join(binDir, "nproc"), []byte(`#!/bin/sh
if [ $# -gt 0 ]; then echo "usage: nproc"; else echo 8; fi
`), 0o755))

	// the step script part, run after the preamble the same way as the step scripts
	const script = `set -eou pipefail
echo "nproc=$(nproc) help=$(nproc --help) child=$(sh -c nproc)" \
	"omp=${OMP_THREAD_LIMIT-unset} cmake=${CMAKE_BUILD_PARALLEL_LEVEL-unset} cargo=${CARGO_BUILD_JOBS-unset}"
`

	for _, test := range []struct {
		name      string
		expected  string
		wantError string

		env []string
	}{
		{
			name: "no secret",
			env:  []string{"BLDR_JOBS="},

			expected: "nproc=8 help=usage: nproc child=8 omp=unset cmake=unset cargo=unset",
		},
		{
			name: "cap",
			env:  []string{"BLDR_JOBS=2"},

			// child processes see the real nproc, only the env vars are passed down
			expected: "nproc=2 help=usage: nproc child=8 omp=2 cmake=2 cargo=2",
		},
		{
			name: "cap above nproc",
			env:  []string{"BLDR_JOBS=16"},

			// nproc is never raised
			expected: "nproc=8 help=usage: nproc child=8 omp=16 cmake=16 cargo=16",
		},
		{
			name: "existing values",
			env:  []string{"BLDR_JOBS=4", "CMAKE_BUILD_PARALLEL_LEVEL=1", "CARGO_BUILD_JOBS=10"},

			// lower values are kept, higher values are capped
			expected: "nproc=4 help=usage: nproc child=8 omp=4 cmake=1 cargo=4",
		},
		{
			name: "invalid",
			env:  []string{"BLDR_JOBS=two"},

			wantError: "BLDR_JOBS should be a positive integer, got 'two'",
		},
		{
			name: "zero",
			env:  []string{"BLDR_JOBS=0"},

			wantError: "BLDR_JOBS should be a positive integer, got '0'",
		},
	} {
		for _, shell := range [][]string{{"sh"}, {"bash"}, {"dash"}, {"busybox", "sh"}} {
			t.Run(test.name+"/"+strings.Join(shell, "-"), func(t *testing.T) {
				if _, err := exec.LookPath(shell[0]); err != nil {
					t.Skipf("%s is not available", shell[0])
				}

				cmd := exec.CommandContext(t.Context(), shell[0], append(shell[1:], "-c", jobsPreamble+script)...) //nolint:gosec
				cmd.Env = append([]string{"PATH=" + binDir + ":" + os.Getenv("PATH")}, test.env...)

				out, err := cmd.CombinedOutput()

				if test.wantError != "" {
					require.Error(t, err)
					assert.Contains(t, string(out), test.wantError)

					return
				}

				require.NoError(t, err, string(out))
				assert.Equal(t, test.expected, strings.TrimSpace(string(out)))
			})
		}
	}
}
