// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package constants

import "os"

// DefaultBaseImage for non-scratch builds.
// renovate: datasource=docker versioning=docker depName=alpine
const DefaultBaseImage = "docker.io/alpine:3.21@sha256:a8560b36e8b8210634f77d9f7f9efd7ffa463e380b75e2e74aff4511df3ef88c"

// DefaultDirMode is UNIX file mode for mkdir.
const DefaultDirMode os.FileMode = 0o755

// DefaultPath is default value for PATH environment variable.
const DefaultPath = "/bin:/usr/bin:/sbin:/usr/sbin"

// PkgYaml is the filename of 'pkg.yaml'.
const PkgYaml = "pkg.yaml"

// VarsYaml is the filename of 'vars.yaml'.
const VarsYaml = "vars.yaml"

// Pkgfile is the filename of 'Pkgfile'.
const Pkgfile = "Pkgfile"

// TemplateExt extension.
const TemplateExt = ".tmpl"

// StageXBusyboxImage is the image name for busybox from stageX.
// renovate: datasource=docker versioning=docker depName=siderolabs/stagex/core-busybox
const StageXBusyboxImage = "ghcr.io/siderolabs/stagex/core-busybox:1.36.1@sha256:c0b551b47d8f1ac2fd5f4712eafddb8717e6e563a47203e02f94f944f64c18b2"

// JobsSecretID is the ID of the optional BuildKit secret which caps build parallelism.
//
// The value is a number of jobs, exposed to step scripts as environment variables
// (see JobsEnvVar and JobsNprocEnvVar). It is passed as a secret rather than a plain
// environment variable, as secret values are not part of the BuildKit cache key: builds
// with different caps (or no cap at all) share the cache.
const JobsSecretID = "BLDR_JOBS"

// JobsEnvVar is the environment variable the JobsSecretID secret is exposed as in step scripts.
//
// It can be used explicitly, e.g. `make -j ${BLDR_JOBS:-$(nproc)}`.
//
// If the secret is not provided, the variable is set to an empty string.
const JobsEnvVar = "BLDR_JOBS"

// JobsCappedEnvVars are the environment variables step scripts export with the value of JobsEnvVar.
//
// They make common build tools respect the cap without changes in the step scripts:
//
//   - OMP_THREAD_LIMIT caps the output of GNU coreutils `nproc` (including `nproc` run from Makefiles, etc.);
//   - CMAKE_BUILD_PARALLEL_LEVEL caps `cmake --build` (e.g. with Ninja, which otherwise uses all CPUs);
//   - CARGO_BUILD_JOBS caps `cargo build`.
//
// If a variable is already set (e.g. in the step `env`), it is capped, but never raised.
//
// If the secret is not provided, the variables are left as is (unset normally), as e.g. OpenMP
// runtimes warn about an empty value.
var JobsCappedEnvVars = []string{"OMP_THREAD_LIMIT", "CMAKE_BUILD_PARALLEL_LEVEL", "CARGO_BUILD_JOBS"}
