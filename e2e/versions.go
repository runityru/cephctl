//go:build e2e

// Package e2e contains end-to-end tests for cephctl that run against a real
// Ceph cluster started in a Docker container.
//
// The whole package is compiled only when the "e2e" build tag is set
// (go test -tags e2e ./e2e/...), so the isolated unit tests (make test) are
// never affected. The tests use the in-process service (no cephctl binary):
// a service.Service is built over ceph.New("docker exec <cid> ceph") and driven
// directly, plus the commands/apply and commands/diff presentation layer.
//
// The container is managed by the ready-made applications/ceph from
// go-docker-testsuite (not a hand-rolled harness): it binds the container to
// the test, sets up the image's env/ports and waits for the cluster to come
// up.
package e2e

// cephVersion describes a single Ceph release under test. Add new releases to
// the versions slice to extend the e2e matrix; one container is started per
// entry and all tests run against it sequentially.
type cephVersion struct {
	// Release is the Ceph release codename (e.g. "squid"). It names the
	// per-version subtest and the container label.
	Release string
	// Version is the exact Ceph point release (e.g. "19.2.6"). Informational.
	Version string
	// Image is the container image reference for this release.
	//
	// The applications/ceph app is hard-wired to the ceph-container demo image
	// contract (it waits for the "SUCCESS" log line emitted once the RGW/admin
	// user is up and probes S3 with the CEPH_DEMO_* credentials it injects), so
	// the image must be from the ghcr.io/teran/ceph-container train.
	//
	// ghcr.io/teran/ceph-container currently publishes only the squid and
	// tentacle release trains (19.2.x / 20.2.x) — there is no reef (18.2.x)
	// image yet. Once a reef image is published, add it here (and it can always
	// be overridden via CEPHCTL_E2E_IMAGE).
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
	// release and lower-or-equal to it (lowering is always allowed). "luminous"
	// is valid for reef, squid and tentacle alike.
	DivergentRequireMinCompat string
}

// versions is the central e2e matrix. Images come from the
// ghcr.io/teran/ceph-container demo train (the only train applications/ceph
// supports). Reef is not yet published there; squid is the closest supported
// release and is used as the runnable default.
var versions = []cephVersion{
	{
		Release:                   "squid",
		Version:                   "19.2.6",
		Image:                     "ghcr.io/teran/ceph-container/ceph:v19.2.6",
		DivergentRequireMinCompat: "luminous",
	},
}

// imageOverrideEnv is the environment variable used to override the container
// image reference (e.g. to pin a reef image once one is published in the
// ceph-container train, or to run against a different release).
const imageOverrideEnv = "CEPHCTL_E2E_IMAGE"
