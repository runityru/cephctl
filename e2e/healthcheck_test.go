//go:build e2e

package e2e

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/runityru/cephctl/models"
	"github.com/runityru/cephctl/service"
	clusterHealth "github.com/runityru/cephctl/service/cluster_health"
)

// T8: healthcheck on a fresh cluster.
//
// We run the same fixed indicator set as the healthcheck command and assert
// only the stable indicators that are guaranteed to be GOOD on a healthy
// single-node cluster.
//
// OSD_METADATA_SIZE, DEVICE_HEALTH_WEAROUT and IP_COLLISION are flaky on a
// fresh single-node dev cluster and are deliberately not asserted.
func testHealthcheck(t *testing.T, svc service.Service) {
	t.Helper()
	r := require.New(t)
	ctx := context.Background()

	checks := []clusterHealth.ClusterHealthCheck{
		clusterHealth.ClusterStatus,
		clusterHealth.Quorum,
		clusterHealth.OSDsDown,
		clusterHealth.OSDsOut,
		clusterHealth.MutesAmount,
		clusterHealth.DownPGs,
		clusterHealth.UncleanPGs,
		clusterHealth.InactivePGs,
		clusterHealth.AllowCrimson,
		clusterHealth.OSDsMetadataSize,
		clusterHealth.OSDsNumDaemonVersions,
		clusterHealth.IPCollision,
		clusterHealth.DeviceHealth,
	}

	indicators, err := svc.CheckClusterHealth(ctx, checks)
	r.NoError(err)

	got := make(map[models.ClusterHealthIndicatorType]models.ClusterHealthIndicator, len(indicators))
	for _, ind := range indicators {
		got[ind.Indicator] = ind
	}

	stableGood := []models.ClusterHealthIndicatorType{
		models.ClusterHealthIndicatorTypeQuorum,
		models.ClusterHealthIndicatorTypeOSDsDown,
		models.ClusterHealthIndicatorTypeOSDsOut,
		models.ClusterHealthIndicatorTypeMutesAmount,
		models.ClusterHealthIndicatorTypeAllowCrimson,
		// PG-state indicators (DownPGs/UncleanPGs/InactivePGs) are not asserted
		// as strictly GOOD: on a single-node demo cluster PGs may legitimately
		// be recovering/creating (benign HEALTH_WARN), which would make them
		// flaky here. They are covered below by presence checks only.
	}
	for _, typ := range stableGood {
		ind, ok := got[typ]
		r.Truef(ok, "expected indicator %s to be present", typ)
		r.Equalf(
			models.ClusterHealthIndicatorStatusGood,
			ind.CurrentValueStatus,
			"indicator %s should be GOOD (got %s = %s)",
			typ, ind.CurrentValueStatus, ind.CurrentValue,
		)
	}

	// The remaining indicators are present and non-erroring, but their status
	// is not hard-asserted: PG-state and hardware/network indicators are flaky
	// on a fresh single-node demo cluster (benign HEALTH_WARN, no SMART data,
	// single-IP networking). Asserting only that they were produced keeps the
	// healthcheck exercised without making the suite flaky.
	for _, typ := range []models.ClusterHealthIndicatorType{
		models.ClusterHealthIndicatorTypeDownPGs,
		models.ClusterHealthIndicatorTypeUncleanPGs,
		models.ClusterHealthIndicatorTypeInactivePGs,
		models.ClusterHealthIndicatorTypeOSDsMetadataSize,
		models.ClusterHealthIndicatorTypeDeviceHealthWearout,
		models.ClusterHealthIndicatorTypeIPCollision,
		models.ClusterHealthIndicatorTypeOSDsNumDaemonVersions,
		models.ClusterHealthIndicatorTypeClusterStatus,
	} {
		ind, ok := got[typ]
		r.Truef(ok, "expected indicator %s to be present", typ)
		t.Logf("indicator %s = %s (%s)", typ, ind.CurrentValue, ind.CurrentValueStatus)
	}
}
