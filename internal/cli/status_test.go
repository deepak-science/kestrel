package cli

import (
	"testing"

	"github.com/deepak-science/kestrel/internal/drift"
)

func TestNarrowKinds(t *testing.T) {
	for _, c := range []struct {
		in   drift.Filter
		only string
	}{
		{drift.Filter{}, ""},
		{drift.Filter{Target: "dev"}, "deploys"},
		{drift.Filter{Dir: "live"}, "terraform"},
		{drift.Filter{Dir: "live", Target: "dev"}, ""},
		{drift.Filter{Only: "deploys"}, "deploys"},
	} {
		f := c.in
		if err := narrowKinds(&f); err != nil || f.Only != c.only {
			t.Errorf("narrowKinds(%+v) = %q, %v; want %q", c.in, f.Only, err, c.only)
		}
	}
	if err := narrowKinds(&drift.Filter{Only: "terraform", Target: "dev"}); err == nil {
		t.Error("want an error for --only terraform --target")
	}
}
