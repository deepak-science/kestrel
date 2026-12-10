package deploy

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/deepak-science/kestrel/internal/config"
)

// SkipError is returned by a batch step that chose not to act, such as a --confirm answered no.
type SkipError struct{ Reason string }

func (e *SkipError) Error() string { return e.Reason }

// Skip returns a SkipError with the given reason.
func Skip(reason string) error { return &SkipError{Reason: reason} }

// IsSkip reports whether err is a SkipError.
func IsSkip(err error) bool {
	var s *SkipError
	return errors.As(err, &s)
}

// BatchStep is one deploy or removal in a batch.
type BatchStep struct {
	Name string
	Run  func() error
}

// DeploySteps makes a step per deploy name.
func DeploySteps(names []string, deployOne func(string) error) []BatchStep {
	steps := make([]BatchStep, 0, len(names))
	for _, name := range names {
		steps = append(steps, BatchStep{Name: name, Run: func() error { return deployOne(name) }})
	}
	return steps
}

// RemovalSteps makes a step per removed: entry, named "<deploy> from <target>".
func RemovalSteps(entries []config.Removed, remove func(config.Removed) error) []BatchStep {
	steps := make([]BatchStep, 0, len(entries))
	for _, entry := range entries {
		steps = append(steps, BatchStep{Name: entry.Deploy + " from " + entry.Target, Run: func() error { return remove(entry) }})
	}
	return steps
}

// BatchStatus is how a batch step ended.
type BatchStatus string

const (
	BatchSucceeded BatchStatus = "succeeded"
	BatchFailed    BatchStatus = "failed"
	BatchSkipped   BatchStatus = "skipped"
)

// BatchOutcome is one step's result; Detail is the error or skip reason. A removal's Name is "remove <deploy>".
type BatchOutcome struct {
	Name   string
	Status BatchStatus
	Detail string
}

// RunBatch runs every deploy, keeping going past failures, then the removals, then writes a summary to w.
// Removals are skipped when a deploy failed: a removal leaves what a deploy has taken over, which a failed deploy may not have.
// The error names the failed steps, so a batch with any failure exits non-zero.
func RunBatch(w io.Writer, deploys, removals []BatchStep) ([]BatchOutcome, error) {
	var outcomes []BatchOutcome
	failed := 0
	run := func(name string, s BatchStep) {
		o := BatchOutcome{Name: name, Status: BatchSucceeded}
		if err := s.Run(); IsSkip(err) {
			o.Status, o.Detail = BatchSkipped, err.Error()
		} else if err != nil {
			o.Status, o.Detail = BatchFailed, err.Error()
			failed++
			_, _ = fmt.Fprintf(w, "error: %s: %v\n", name, err)
		}
		outcomes = append(outcomes, o)
	}
	for _, s := range deploys {
		run(s.Name, s)
	}
	deployFailed := failed > 0
	for _, s := range removals {
		// A deploy moved to another target has its name in both lists.
		name := "remove " + s.Name
		if deployFailed {
			outcomes = append(outcomes, BatchOutcome{Name: name, Status: BatchSkipped, Detail: "a deploy in this batch failed"})
			continue
		}
		run(name, s)
	}
	if len(outcomes) == 0 {
		return nil, nil
	}
	writeSummary(w, outcomes)
	if failed > 0 {
		var names []string
		for _, o := range outcomes {
			if o.Status == BatchFailed {
				names = append(names, o.Name)
			}
		}
		return outcomes, fmt.Errorf("%d of %d failed: %s", failed, len(outcomes), strings.Join(names, ", "))
	}
	return outcomes, nil
}

func writeSummary(w io.Writer, outcomes []BatchOutcome) {
	counts := map[BatchStatus]int{}
	for _, o := range outcomes {
		counts[o.Status]++
	}
	_, _ = fmt.Fprintf(w, "\nsummary: %d succeeded, %d failed, %d skipped\n", counts[BatchSucceeded], counts[BatchFailed], counts[BatchSkipped])
	for _, o := range outcomes {
		line := fmt.Sprintf("  %-9s %s", o.Status, o.Name)
		if o.Detail != "" {
			// The full error was printed when the step failed; one line is enough here.
			detail, _, _ := strings.Cut(o.Detail, "\n")
			line += ": " + detail
		}
		_, _ = fmt.Fprintln(w, line)
	}
}
