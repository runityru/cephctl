//go:build e2e

// Package e2e contains end-to-end tests for cephctl that run against a real
// Ceph cluster started in a Docker container.
//
// The whole package is compiled only when the "e2e" build tag is set
// (go test -tags e2e ./e2e/...), so the isolated unit tests (make test) are
// never affected. The tests use the in-process service (no cephctl binary):
// a service.Service is built over ceph.New("docker exec <cid> ceph") and driven
// directly, plus the commands/apply and commands/diff presentation layer.
package e2e

// cephVersion describes a single Ceph release under test. Add new releases to
// the versions slice to extend the e2e matrix; one container is started per
// entry and all tests run against it sequentially.
type cephVersion struct {
	// Release is the Ceph release codename (e.g. "reef"). It names the
	// per-version subtest and the container label.
	Release string
	// Version is the exact Ceph point release (e.g. "18.2.8"). Informational.
	Version string
	// Image is the container image reference for this release. Prefer an
	// immutable (dated) tag for reproducibility; CEPHCTL_E2E_IMAGE overrides it.
	Image string
	// DivergentRequireMinCompat is a value for `osd set-require-min-compat-client`
	// that DIFFERS from the fresh cluster's min_compat_client. This makes the
	// §11.2 read-back tests red-first: cephctl's DumpOSDConfig currently reads
	// min_compat_client instead of require_min_compat_client, so after applying
	// this value the dump must reflect it (and must match the raw
	// osdmap.require_min_compat_client). On a fresh single-node cluster
	// min_compat_client stays at the release of the connected clients while
	// require_min_compat_client is lowered, so the two diverge.
	//
	// The value must be legal for `osd set-require-min-compat-client` on this
	// release and lower-or-equal to it (lowering is always allowed). For reef
	// (18.2.8) that is "luminous".
	DivergentRequireMinCompat string
}

// versions is the central e2e matrix. The image is quay.io/benjamin_holmes/
// ceph-aio, a ready single-node mon+mgr+osd dev cluster (NOT the bare
// quay.io/ceph/ceph which is cephadm-based).
var versions = []cephVersion{
	{
		Release:                   "reef",
		Version:                   "18.2.8",
		Image:                     "quay.io/benjamin_holmes/ceph-aio:v18",
		DivergentRequireMinCompat: "luminous",
	},
}

// imageOverrideEnv is the environment variable used to override the container
// image reference (e.g. to pin an immutable dated tag such as
// quay.io/benjamin_holmes/ceph-aio:v18-YYYYMMDD in CI).
const imageOverrideEnv = "CEPHCTL_E2E_IMAGE"
