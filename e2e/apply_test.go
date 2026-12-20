//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	cephapp "github.com/teran/go-docker-testsuite/applications/ceph"

	"github.com/runityru/cephctl/ceph/config/spec"
	"github.com/runityru/cephctl/ceph/config/spec/cephosdconfig"
	applyCmd "github.com/runityru/cephctl/commands/apply"
	diffCmd "github.com/runityru/cephctl/commands/diff"
	"github.com/runityru/cephctl/models"
	"github.com/runityru/cephctl/printer"
	"github.com/runityru/cephctl/service"
)

// T1: Apply CephConfig + idempotency (set/rm).
//
// Mutating one key on top of the current dump keeps the rest of the cluster's
// config untouched and lets us assert exact diff emptiness afterwards.
func testApplyCephConfig(t *testing.T, svc service.Service) {
	t.Helper()
	r := require.New(t)
	ctx := context.Background()

	base, err := svc.DumpConfig(ctx)
	r.NoError(err)

	const (
		section = "global"
		key     = "mon_allow_pool_delete"
		value   = "true"
	)

	// desired = baseline + our key
	desired := cloneConfig(base)
	if desired[section] == nil {
		desired[section] = map[string]string{}
	}
	desired[section][key] = value

	// apply -> diff empty (idempotent)
	r.NoError(svc.ApplyCephConfig(ctx, desired))
	changes, err := svc.DiffCephConfig(ctx, desired)
	r.NoError(err)
	r.Empty(changes, "diff should be empty right after apply")

	// dump reflects the applied key
	dump, err := svc.DumpConfig(ctx)
	r.NoError(err)
	r.Equal(value, dump[section][key])

	// rm-path: applying a config without our key removes it
	cleaned := cloneConfig(base)
	delete(cleaned[section], key)

	r.NoError(svc.ApplyCephConfig(ctx, cleaned))

	dump2, err := svc.DumpConfig(ctx)
	r.NoError(err)
	_, present := dump2[section][key]
	r.False(present, "key should be removed after applying a config without it")

	// re-apply cleaned -> no drift
	changes, err = svc.DiffCephConfig(ctx, cleaned)
	r.NoError(err)
	r.Empty(changes)
}

// T2: Apply CephOSDConfig across all five fields.
//
// RequireMinCompatClient is set to v.DivergentRequireMinCompat (a value that
// differs from the fresh cluster's min_compat_client). This makes the read-back
// assertion red on the buggy §11.2 code, which reads min_compat_client instead
// of require_min_compat_client.
//
// The desired state is derived from the current dump so only the fields of
// interest differ; this avoids stomping the full/backfillfull/nearfull ratios
// to zero. After apply there must be no drift.
func testApplyCephOSDConfig(t *testing.T, v cephVersion, svc service.Service) {
	t.Helper()
	r := require.New(t)
	ctx := context.Background()

	base, err := svc.DumpOSDConfig(ctx)
	r.NoError(err)
	origMinCompat := base.RequireMinCompatClient

	desired := base
	desired.AllowCrimson = false
	desired.BackfillfullRatio = 0.9
	desired.FullRatio = 0.95
	desired.NearfullRatio = 0.85
	desired.RequireMinCompatClient = v.DivergentRequireMinCompat

	// Restore the original require_min_compat_client so later tests (T5 spec
	// uses "reef", T7) start from a consistent state.
	t.Cleanup(func() {
		restore := base
		restore.RequireMinCompatClient = origMinCompat
		if err := svc.ApplyCephOSDConfig(context.Background(), restore); err != nil {
			t.Logf("warning: failed to restore require_min_compat_client=%q: %v", origMinCompat, err)
		}
	})

	r.NoError(svc.ApplyCephOSDConfig(ctx, desired))

	// read-back via dump (§11.2: dump currently surfaces min_compat_client,
	// which diverges from the applied require_min_compat_client).
	dump, err := svc.DumpOSDConfig(ctx)
	r.NoError(err)
	r.Equal(v.DivergentRequireMinCompat, dump.RequireMinCompatClient)

	// no drift
	changes, err := svc.DiffCephOSDConfig(ctx, desired)
	r.NoError(err)
	r.Empty(changes)
}

// T3: allow_crimson enable (one-way, irreversible).
//
// allow_crimson is an experimental, one-way OSDMap flag: enabling it requires
// turning on the experimental feature first, and there is no CLI command to
// disable it. So this test only enables and verifies the flag. Because the
// change is permanent, it runs AFTER the healthcheck (which asserts
// ALLOW_CRIMSON == GOOD/false) — the cluster is torn down afterwards.
func testAllowCrimsonEnable(t *testing.T, app cephapp.Ceph, svc service.Service) {
	t.Helper()
	r := require.New(t)
	ctx := context.Background()

	// 1. Enable the experimental feature required by set-allow-crimson
	//    (a setup step, done directly via ceph rather than cephctl reconcile).
	res, err := app.ExecCeph(ctx, "config", "set", "global",
		"enable_experimental_unrecoverable_data_corrupting_features", "crimson")
	r.NoError(err)
	r.Zerof(res.ExitCode, "ceph config set experimental feature failed: %s", res.Stderr)

	// 2. Enable allow_crimson (derive from current dump to avoid touching ratios).
	base, err := svc.DumpOSDConfig(ctx)
	r.NoError(err)

	on := base
	on.AllowCrimson = true
	r.NoError(svc.ApplyCephOSDConfig(ctx, on))

	// 3. Verify the flag is set.
	dump, err := svc.DumpOSDConfig(ctx)
	r.NoError(err)
	r.True(dump.AllowCrimson, "allow_crimson should read back as true after enabling")
}

// T4: require_min_compat_client read-back (§11.2).
//
// Uses v.DivergentRequireMinCompat (differs from the fresh cluster's
// min_compat_client) and additionally cross-checks the service-level dump
// against the raw osdmap.require_min_compat_client ground truth from
// `ceph report`. This is red on the buggy code, which reads min_compat_client
// instead of require_min_compat_client.
func testRequireMinCompatClientReadback(t *testing.T, v cephVersion, svc service.Service, app cephapp.Ceph) {
	t.Helper()
	r := require.New(t)
	ctx := context.Background()

	base, err := svc.DumpOSDConfig(ctx)
	r.NoError(err)
	origMinCompat := base.RequireMinCompatClient

	desired := base
	desired.RequireMinCompatClient = v.DivergentRequireMinCompat

	// Restore the original require_min_compat_client so later tests (T5 spec
	// uses "reef", T7) start from a consistent state.
	t.Cleanup(func() {
		restore := base
		restore.RequireMinCompatClient = origMinCompat
		if err := svc.ApplyCephOSDConfig(context.Background(), restore); err != nil {
			t.Logf("warning: failed to restore require_min_compat_client=%q: %v", origMinCompat, err)
		}
	})

	r.NoError(svc.ApplyCephOSDConfig(ctx, desired))

	dump, err := svc.DumpOSDConfig(ctx)
	r.NoError(err)
	r.Equal(v.DivergentRequireMinCompat, dump.RequireMinCompatClient)

	// Cross-check against raw cluster state: DumpOSDConfig().RequireMinCompatClient
	// must equal the ground-truth osdmap.require_min_compat_client, not the
	// min_compat_client value the buggy code reads.
	raw := rawRequireMinCompatClient(t, app)
	r.Equalf(
		raw,
		dump.RequireMinCompatClient,
		"DumpOSDConfig().RequireMinCompatClient must match osdmap.require_min_compat_client",
	)

	changes, err := svc.DiffCephOSDConfig(ctx, desired)
	r.NoError(err)
	r.Empty(changes)
}

// rawRequireMinCompatClient runs `ceph report --format=json` inside the app's
// container (via ExecCeph) and returns the ground-truth
// osdmap.require_min_compat_client.
func rawRequireMinCompatClient(t *testing.T, app cephapp.Ceph) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := app.ExecCeph(ctx, "report", "--format=json")
	require.NoError(t, err, "error executing ceph report")
	require.Equal(t, 0, res.ExitCode, "ceph report failed: %s", res.Stderr)

	var rep struct {
		OSDMap struct {
			RequireMinCompatClient string `json:"require_min_compat_client"`
		} `json:"osdmap"`
	}
	require.NoError(t, json.Unmarshal(res.Stdout, &rep), "error decoding ceph report")

	return rep.OSDMap.RequireMinCompatClient
}

// T5: convergence — the diff is non-empty before apply and empty after apply.
//
// Exercises the presentation layer (commands/diff + commands/apply) against a
// CephOSDConfig spec that differs from the live cluster (nearfull_ratio is
// non-default).
func testConvergence(t *testing.T, svc service.Service) {
	t.Helper()
	r := require.New(t)
	ctx := context.Background()

	specFile := "testdata/cephosdconfig.yaml"
	descs, err := spec.NewFromDescription(specFile)
	r.NoError(err)
	r.Len(descs, 1)
	r.Equal("cephosdconfig", strings.ToLower(descs[0].Kind))
	specCfg, err := cephosdconfig.New(descs[0].Spec)
	r.NoError(err)

	p := printer.New(false)

	// Before apply the desired spec differs from the live cluster.
	before, err := svc.DiffCephOSDConfig(ctx, specCfg)
	r.NoError(err)
	r.NotEmpty(before, "diff should be non-empty before apply")

	// Presentation layer: commands/diff must not error.
	r.NoError(diffCmd.Diff(ctx, diffCmd.DiffConfig{Service: svc, Printer: p, SpecFile: specFile}))

	// Presentation layer: commands/apply applies the spec.
	r.NoError(applyCmd.Apply(ctx, applyCmd.ApplyConfig{Service: svc, SpecFile: specFile}))

	// After apply the cluster has converged: diff is empty.
	after, err := svc.DiffCephOSDConfig(ctx, specCfg)
	r.NoError(err)
	r.Empty(after, "diff should be empty after apply")
}

// T6: dump round-trip — apply a config, dump it, re-apply the dump, no drift.
func testDumpRoundTrip(t *testing.T, svc service.Service) {
	t.Helper()
	r := require.New(t)
	ctx := context.Background()

	base, err := svc.DumpConfig(ctx)
	r.NoError(err)

	desired := cloneConfig(base)
	if desired["global"] == nil {
		desired["global"] = map[string]string{}
	}
	const (
		key   = "mon_allow_pool_delete"
		value = "true"
	)
	desired["global"][key] = value

	r.NoError(svc.ApplyCephConfig(ctx, desired))

	// dump what we just applied
	dumped, err := svc.DumpConfig(ctx)
	r.NoError(err)
	r.Equal(value, dumped["global"][key])

	// re-apply the dump -> no changes
	r.NoError(svc.ApplyCephConfig(ctx, dumped))

	changes, err := svc.DiffCephConfig(ctx, dumped)
	r.NoError(err)
	r.Empty(changes)
}

// T6b: DumpOSDConfig decodes the full real `ceph report`.
//
// This is the explicit regression guard for the Squid 19.2.6 crush_location
// bug: on Squid, `ceph report` emits `monmap.mons[].crush_location` as an
// array, while the DTO field `CrushLocation` was originally typed `string`
// (ceph/models/report.go), so json.Unmarshal panicked with
// "cannot unmarshal array into Go struct field ... crush_location of type
// string". svc.DumpOSDConfig -> ClusterReport -> json.Unmarshal is exactly the
// path that blew up. If CrushLocation ever regresses to string, decoding the
// real report here errors and this test goes RED. The NotEmpty assertion proves
// real decode (not silent zeroing) — on a fresh Squid cluster
// require_min_compat_client is a non-empty release name.
func testDumpOSDConfigDecodes(t *testing.T, svc service.Service) {
	t.Helper()
	r := require.New(t)
	ctx := context.Background()

	cfg, err := svc.DumpOSDConfig(ctx)
	r.NoError(err,
		"DumpOSDConfig must decode the real ceph report; regressing CrushLocation to string makes this fail")

	// Prove real decode (not silent zeroing): a fresh Squid cluster reports a
	// non-empty require_min_compat_client release name.
	r.NotEmpty(cfg.RequireMinCompatClient,
		"DumpOSDConfig should surface a populated require_min_compat_client")
}

// T7: enum validation — applying an invalid require_min_compat_client must
// fail and leave the cluster unchanged.
//
// cephctl itself does not validate the value locally (it passes it through to
// ceph, which rejects unknown release names).
func testInvalidEnumRejected(t *testing.T, svc service.Service) {
	t.Helper()
	r := require.New(t)
	ctx := context.Background()

	base, err := svc.DumpOSDConfig(ctx)
	r.NoError(err)
	prev := base.RequireMinCompatClient

	bad := base
	bad.RequireMinCompatClient = "foo"

	err = svc.ApplyCephOSDConfig(ctx, bad)
	r.Error(err, "applying an invalid require_min_compat_client should fail")

	// state unchanged
	dump, err := svc.DumpOSDConfig(ctx)
	r.NoError(err)
	r.Equal(prev, dump.RequireMinCompatClient)
}

// cloneConfig returns a deep copy of a CephConfig.
func cloneConfig(in models.CephConfig) models.CephConfig {
	out := make(models.CephConfig, len(in))
	for section, kvs := range in {
		m := make(map[string]string, len(kvs))
		for k, v := range kvs {
			m[k] = v
		}
		out[section] = m
	}
	return out
}
