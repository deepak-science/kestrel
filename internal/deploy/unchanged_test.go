package deploy

import (
	"bytes"
	"testing"

	"github.com/deepak-science/kestrel/internal/runner"
	"github.com/deepak-science/kestrel/internal/testutil"
)

// fakeDiffBin exits with $FAKE_DIFF_CODE, after printing a diff line when that is 1.
const fakeDiffBin = `if [ "${FAKE_DIFF_CODE:-0}" = 1 ]; then echo "diff -u -N /tmp/LIVE-1/apps.v1.Deployment.web.web /tmp/MERGED-2/apps.v1.Deployment.web.web"; fi
exit "${FAKE_DIFF_CODE:-0}"
`

func diffUnchanged(t *testing.T, prune bool) *ExecResult {
	t.Helper()
	cfg, f := recordFixture(t)
	if prune {
		cfg, f = pruneFixture(t, ref("v1", "Service", "web", "web"))
	}
	orig := pruneKubectl
	pruneKubectl = func(runner.Options) kubectlFunc { return f.kubectl }
	t.Cleanup(func() { pruneKubectl = orig })
	var out, stdout bytes.Buffer
	res, err := Execute(cfg, "web", cfg.Deploys["web"], Resolution{}, ActionDiff, Policy{Out: &out, Stdout: &stdout}, nil)
	if err != nil {
		t.Fatalf("Execute: %v\n%s", err, out.String())
	}
	return res
}

// Unchanged is what lets deploy --confirm skip the apply, so only a diff that is sure of no change sets it.
func TestExecuteDiff_Unchanged(t *testing.T) {
	testutil.FakeBin(t, "kubectl", fakeDiffBin)
	testutil.FakeBin(t, "helm", fakeDiffBin)

	t.Run("manifest, no differences, nothing to prune", func(t *testing.T) {
		t.Setenv("FAKE_DIFF_CODE", "0")
		if res := diffUnchanged(t, false); !res.Unchanged {
			t.Errorf("result %+v", res)
		}
	})
	t.Run("manifest with differences", func(t *testing.T) {
		t.Setenv("FAKE_DIFF_CODE", "1")
		if res := diffUnchanged(t, false); res.Unchanged {
			t.Errorf("result %+v", res)
		}
	})
	t.Run("manifest with a pending prune", func(t *testing.T) {
		t.Setenv("FAKE_DIFF_CODE", "0")
		res := diffUnchanged(t, true)
		if res.Prune.Pending() != 1 || res.Unchanged {
			t.Errorf("result %+v", res)
		}
	})
	t.Run("helm, which can't tell", func(t *testing.T) {
		t.Setenv("FAKE_DIFF_CODE", "0")
		cfg, _ := recordFixture(t)
		d := cfg.Deploys["web"]
		d.Manifests, d.Chart, d.Namespace = "", "charts/app", "web"
		var out, stdout bytes.Buffer
		res, err := Execute(cfg, "web", d, Resolution{}, ActionDiff, Policy{Out: &out, Stdout: &stdout}, nil)
		if err != nil {
			t.Fatalf("Execute: %v\n%s", err, out.String())
		}
		if res.Unchanged {
			t.Errorf("result %+v", res)
		}
	})
}
