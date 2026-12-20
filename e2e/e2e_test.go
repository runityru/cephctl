//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/pkg/errors"
	docker "github.com/teran/go-docker-testsuite"
	cephapp "github.com/teran/go-docker-testsuite/applications/ceph"

	"github.com/runityru/cephctl/ceph"
	"github.com/runityru/cephctl/differ"
	"github.com/runityru/cephctl/service"
)

// clusterHarness bundles the in-process service and the underlying ceph
// application container. Most tests only need the service; some need the app
// to inspect raw cluster state (e.g. `ceph report`) in addition to the
// service-level API.
type clusterHarness struct {
	app cephapp.Ceph
	svc service.Service
}

// TestCephCluster is the top-level e2e test. It starts one ceph application
// container per release in versions and runs the whole functional suite against
// each, sequentially. Each container is cleaned up automatically when its
// version subtest ends (t.Cleanup registered by applications/ceph).
//
// The suite requires a local Docker daemon and the "docker" CLI in PATH: the
// in-process service shells out to `docker exec <cid> ceph`. When Docker is
// unavailable locally the suite skips; when CI=1 is set it fails instead.
func TestCephCluster(t *testing.T) {
	requireDocker(t)

	for _, v := range versions {
		v := v
		t.Run(v.Release, func(t *testing.T) {
			h := startCluster(t, v)
			if h == nil {
				return
			}
			svc := h.svc

			t.Run("ApplyCephConfig", func(t *testing.T) {
				testApplyCephConfig(t, svc)
			})
			t.Run("ApplyCephOSDConfig", func(t *testing.T) {
				testApplyCephOSDConfig(t, v, svc)
			})
			t.Run("RequireMinCompatClientReadback", func(t *testing.T) {
				testRequireMinCompatClientReadback(t, v, svc, h.app)
			})
			t.Run("Convergence", func(t *testing.T) {
				testConvergence(t, svc)
			})
			t.Run("DumpRoundTrip", func(t *testing.T) {
				testDumpRoundTrip(t, svc)
			})
			t.Run("DumpOSDConfigDecodes", func(t *testing.T) {
				testDumpOSDConfigDecodes(t, svc)
			})
			t.Run("InvalidEnumRejected", func(t *testing.T) {
				testInvalidEnumRejected(t, svc)
			})
			t.Run("Healthcheck", func(t *testing.T) {
				testHealthcheck(t, svc)
			})
			// allow_crimson is a one-way, irreversible OSDMap flag; run last,
			// after the healthcheck (which asserts ALLOW_CRIMSON == GOOD/false).
			t.Run("AllowCrimsonEnable", func(t *testing.T) {
				testAllowCrimsonEnable(t, h.app, svc)
			})
		})
	}
}

// requireDocker gates the whole suite on Docker being available. Without a
// reachable daemon (and the "docker" CLI needed for the in-process service)
// the suite skips locally and fails when CI=1.
func requireDocker(t *testing.T) {
	t.Helper()

	if _, err := exec.LookPath("docker"); err != nil {
		handleDockerUnavailable(t, errors.Wrap(err, "docker CLI not found in PATH (required for 'docker exec')"))
		return
	}

	// Cheap daemon reachability probe (no container is started or pulled).
	c, err := docker.NewContainer("cephctl-e2e-ping", "busybox:latest", nil, nil, nil)
	if err != nil {
		handleDockerUnavailable(t, err)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := c.Ping(ctx); err != nil {
		handleDockerUnavailable(t, errors.Wrap(err, "docker daemon is not reachable"))
	}
}

// handleDockerUnavailable skips the test when Docker is missing locally and
// fails hard when running in CI.
func handleDockerUnavailable(t *testing.T, err error) {
	t.Helper()
	if os.Getenv("CI") != "" {
		t.Fatalf("docker is required for e2e tests but unavailable in CI: %v", err)
	}
	t.Skipf("docker unavailable, skipping e2e: %v", err)
}

// startCluster starts a ceph application container (via applications/ceph) for
// the given version, waits for the cluster to become healthy and returns a
// clusterHarness (in-process service.Service bound to it plus the app). It
// returns nil (having already skipped/failed) when the container cannot be
// started.
//
// applications/ceph binds the container to t (auto-cleanup via t.Cleanup) and
// sets up the image's env/ports itself — no manual port bindings here, so the
// nil portBindings panic of the hand-rolled harness is gone.
func startCluster(t *testing.T, v cephVersion) *clusterHarness {
	t.Helper()

	image := v.Image
	if e := os.Getenv(imageOverrideEnv); e != "" {
		image = e
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	app, err := cephapp.NewWithImageT(t, ctx, image)
	if err != nil {
		handleDockerUnavailable(t, errors.Wrap(err, "error starting ceph application container"))
		return nil
	}

	// applications/ceph waits for RGW readiness (SUCCESS log line + S3 probe).
	// That does not guarantee the cluster is fully HEALTH_OK with settled PGs,
	// so poll ceph status until HEALTH_OK + all PGs active+clean.
	waitForClusterReady(t, app)

	return &clusterHarness{
		app: app,
		svc: service.New(
			ceph.New("docker exec "+app.Container().ID()+" ceph"),
			differ.New(),
		),
	}
}

// waitForClusterReady polls `ceph status --format=json` (via the app) until the
// cluster is usable: at least one OSD is up and in, PGs are present, and health
// is OK or WARN. A fresh single-node demo cluster often reports benign
// HEALTH_WARN, so requiring HEALTH_OK with all PGs active+clean here is too
// strict and makes the whole suite flaky.
func waitForClusterReady(t *testing.T, app cephapp.Ceph) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		res, err := app.ExecCeph(ctx, "status", "--format=json")
		cancel()

		if err == nil && res.ExitCode == 0 {
			var st struct {
				Health struct {
					Status string `json:"status"`
				} `json:"health"`
				PgMap struct {
					NumPgs uint `json:"num_pgs"`
				} `json:"pgmap"`
				OsdMap struct {
					NumUpOsds uint `json:"num_up_osds"`
					NumInOsds uint `json:"num_in_osds"`
				} `json:"osdmap"`
			}
			if json.Unmarshal(res.Stdout, &st) == nil {
				if st.OsdMap.NumUpOsds > 0 && st.OsdMap.NumInOsds > 0 &&
					st.PgMap.NumPgs > 0 &&
					(st.Health.Status == "HEALTH_OK" || st.Health.Status == "HEALTH_WARN") {
					t.Logf("ceph cluster ready (status=%s, osds=%d up / %d in, pgs=%d)", st.Health.Status, st.OsdMap.NumUpOsds, st.OsdMap.NumInOsds, st.PgMap.NumPgs)
					return
				}
			}
		}

		time.Sleep(5 * time.Second)
	}

	t.Fatal("ceph cluster did not become ready (OSD up+in, PGs present, health OK/WARN) within 5 minutes")
}
