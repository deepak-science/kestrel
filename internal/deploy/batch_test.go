package deploy

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
)

type batchLog struct{ ran []string }

func (l *batchLog) step(name string, err error) BatchStep {
	return BatchStep{Name: name, Run: func() error {
		l.ran = append(l.ran, name)
		return err
	}}
}

func TestRunBatchKeepsGoingPastAFailure(t *testing.T) {
	var log batchLog
	var out bytes.Buffer
	deploys := []BatchStep{
		log.step("alpha", nil),
		log.step("beta", errors.New("deploy script migrate.sh failed: exit status 1\nmore detail")),
		log.step("gamma", nil),
	}
	removals := []BatchStep{log.step("docs from dev", nil)}

	outcomes, err := RunBatch(&out, deploys, removals)
	if err == nil {
		t.Fatal("want an error for a batch with a failure")
	}
	if want := "1 of 4 failed: beta"; err.Error() != want {
		t.Errorf("err = %q, want %q", err, want)
	}
	if got := strings.Join(log.ran, ","); got != "alpha,beta,gamma" {
		t.Errorf("ran %s; the deploy after the failure must run and the removal must not", got)
	}
	want := []BatchOutcome{
		{Name: "alpha", Status: BatchSucceeded},
		{Name: "beta", Status: BatchFailed, Detail: "deploy script migrate.sh failed: exit status 1\nmore detail"},
		{Name: "gamma", Status: BatchSucceeded},
		{Name: "remove docs from dev", Status: BatchSkipped, Detail: "a deploy in this batch failed"},
	}
	if fmt.Sprint(outcomes) != fmt.Sprint(want) {
		t.Errorf("outcomes = %+v\nwant %+v", outcomes, want)
	}
	for _, line := range []string{
		"error: beta: deploy script migrate.sh failed: exit status 1\nmore detail\n",
		"summary: 2 succeeded, 1 failed, 1 skipped\n",
		"  succeeded alpha\n",
		"  failed    beta: deploy script migrate.sh failed: exit status 1\n",
		"  succeeded gamma\n",
		"  skipped   remove docs from dev: a deploy in this batch failed\n",
	} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("output lacks %q:\n%s", line, out.String())
		}
	}
	if i, j := strings.Index(out.String(), "error: beta"), strings.Index(out.String(), "summary:"); i > j {
		t.Errorf("the failure should be reported before the summary:\n%s", out.String())
	}
}

func TestRunBatchAllSucceed(t *testing.T) {
	var log batchLog
	var out bytes.Buffer
	_, err := RunBatch(&out, []BatchStep{log.step("alpha", nil), log.step("beta", nil)}, []BatchStep{log.step("docs from dev", nil)})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if got := strings.Join(log.ran, ","); got != "alpha,beta,docs from dev" {
		t.Errorf("ran %s", got)
	}
	if !strings.Contains(out.String(), "summary: 3 succeeded, 0 failed, 0 skipped") {
		t.Errorf("output:\n%s", out.String())
	}
}

func TestRunBatchSkipIsNotAFailure(t *testing.T) {
	var log batchLog
	var out bytes.Buffer
	outcomes, err := RunBatch(&out, []BatchStep{log.step("alpha", Skip("not applied")), log.step("beta", nil)}, []BatchStep{log.step("docs from dev", nil)})
	if err != nil {
		t.Fatalf("a skipped deploy must not fail the batch: %v", err)
	}
	if outcomes[0].Status != BatchSkipped || outcomes[0].Detail != "not applied" {
		t.Errorf("outcome = %+v", outcomes[0])
	}
	if got := strings.Join(log.ran, ","); got != "alpha,beta,docs from dev" {
		t.Errorf("a skip must not hold back the removals; ran %s", got)
	}
	if !strings.Contains(out.String(), "  skipped   alpha: not applied\n") {
		t.Errorf("output:\n%s", out.String())
	}
}

func TestRunBatchFailedRemovalKeepsGoing(t *testing.T) {
	var log batchLog
	var out bytes.Buffer
	_, err := RunBatch(&out, nil, []BatchStep{log.step("a from dev", errors.New("forbidden")), log.step("b from dev", nil)})
	if err == nil || err.Error() != "1 of 2 failed: remove a from dev" {
		t.Errorf("err = %v", err)
	}
	if got := strings.Join(log.ran, ","); got != "a from dev,b from dev" {
		t.Errorf("ran %s", got)
	}
}

func TestRunBatchEmpty(t *testing.T) {
	var out bytes.Buffer
	if _, err := RunBatch(&out, nil, nil); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Errorf("an empty batch prints nothing, got %q", out.String())
	}
}

func TestBatchStepBuilders(t *testing.T) {
	var ran []string
	deploys := DeploySteps([]string{"alpha", "beta"}, func(name string) error {
		ran = append(ran, name)
		return nil
	})
	removals := RemovalSteps([]config.Removed{{Deploy: "docs", Target: "dev"}}, func(e config.Removed) error {
		ran = append(ran, e.Deploy+"@"+e.Target)
		return nil
	})
	var out bytes.Buffer
	outcomes, err := RunBatch(&out, deploys, removals)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(ran, ","); got != "alpha,beta,docs@dev" {
		t.Errorf("ran %s", got)
	}
	if got := outcomes[2].Name; got != "remove docs from dev" {
		t.Errorf("removal outcome name = %q", got)
	}
}

func TestIsSkipWrapped(t *testing.T) {
	if !IsSkip(fmt.Errorf("x: %w", Skip("no changes"))) {
		t.Error("a wrapped skip is a skip")
	}
	if IsSkip(errors.New("no changes")) || IsSkip(nil) {
		t.Error("only a SkipError is a skip")
	}
}
