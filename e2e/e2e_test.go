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

	"github.com/runityru/cephctl/ceph"
	"github.com/runityru/cephctl/differ"
	"github.com/runityru/cephctl/service"
)

// clusterHarness bundles the in-process service and the underlying container.
// Most tests only need the service; some need the container to inspect raw
// cluster state (e.g. `ceph report`) in addition to the service-level API.
type clusterHarness struct {
	svc service.Service
	c   docker.Container
}

// TestCephCluster is the top-level e2e test. It starts one ceph-aio container
// per release in versions and runs the whole functional suite against each,
// sequentially. Each container is cleaned up when its version subtest ends.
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
			t.Run("AllowCrimsonToggle", func(t *testing.T) {
				testAllowCrimsonToggle(t, svc)
			})
			t.Run("RequireMinCompatClientReadback", func(t *testing.T) {
				testRequireMinCompatClientReadback(t, v, svc, h.c)
			})
			t.Run("Convergence", func(t *testing.T) {
				testConvergence(t, svc)
			})
			t.Run("DumpRoundTrip", func(t *testing.T) {
				testDumpRoundTrip(t, svc)
			})
			t.Run("InvalidEnumRejected", func(t *testing.T) {
				testInvalidEnumRejected(t, svc)
			})
			t.Run("Healthcheck", func(t *testing.T) {
				testHealthcheck(t, svc)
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

// startCluster starts a ceph-aio container for the given version, waits for the
// cluster to become healthy and returns a clusterHarness (in-process
// service.Service bound to it plus the underlying container). It returns nil
// (having already skipped/failed) when the container cannot be started.
func startCluster(t *testing.T, v cephVersion) *clusterHarness {
	t.Helper()

	image := v.Image
	if e := os.Getenv(imageOverrideEnv); e != "" {
		image = e
	}

	env := docker.NewEnvironment().
		// Avoid HEALTH_WARN from monitor disk space warnings so the cluster
		// reaches HEALTH_OK on the small file-backed OSDs.
		StringVar("DISABLE_MON_DISK_WARNINGS", "true")

	c, err := docker.NewContainerWithT(
		t,
		"cephctl-e2e-"+v.Release,
		image,
		nil, // image default entrypoint
		env,
		docker.NewPortBindings(), // no port bindings required (in-process via docker exec); must be non-nil
		docker.WithMemoryLimit(4*1024*1024*1024), // 4 GiB
		docker.WithCPUs(2),
		docker.WithUlimit("nofile", 65535, 65535),
	)
	if err != nil {
		handleDockerUnavailable(t, err)
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	if err := c.Run(ctx); err != nil {
		handleDockerUnavailable(t, errors.Wrap(err, "error starting ceph container (image pull / docker)"))
		return nil
	}

	waitForHealthyCluster(t, c)

	return &clusterHarness{
		svc: service.New(
			ceph.New("docker exec "+c.ID()+" ceph"),
			differ.New(),
		),
		c: c,
	}
}

// waitForHealthyCluster polls `ceph status --format=json` until the cluster
// reports HEALTH_OK with all PGs active+clean, or the deadline elapses.
func waitForHealthyCluster(t *testing.T, c docker.Container) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		res, err := c.Exec(ctx, []string{"ceph", "status", "--format=json"})
		cancel()

		if err == nil && res.ExitCode == 0 {
			var st struct {
				Health struct {
					Status string `json:"status"`
				} `json:"health"`
				PgMap struct {
					NumPgs        uint            `json:"num_pgs"`
					NumPgsByState map[string]uint `json:"num_pgs_by_state"`
				} `json:"pgmap"`
			}
			if json.Unmarshal(res.Stdout, &st) == nil {
				activeClean := st.PgMap.NumPgsByState["active+clean"]
				if st.Health.Status == "HEALTH_OK" && st.PgMap.NumPgs > 0 && activeClean == st.PgMap.NumPgs {
					t.Logf("ceph cluster healthy (status=%s, pgs=%d active+clean)", st.Health.Status, st.PgMap.NumPgs)
					return
				}
			}
		}

		time.Sleep(5 * time.Second)
	}

	t.Fatal("ceph cluster did not reach HEALTH_OK with all PGs active+clean within 5 minutes")
}
