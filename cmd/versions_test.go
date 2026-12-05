package cmd

import "testing"

func TestVersionsKinds(t *testing.T) {
	cases := []struct {
		only                     string
		rootFilter, deployFilter bool
		roots, deploys, wantErr  bool
	}{
		{"", false, false, true, true, false},
		{"", true, false, true, false, false},
		{"", false, true, false, true, false},
		{"", true, true, true, true, false},
		{"terraform", true, false, true, false, false},
		{"terraform", false, true, false, false, true},
		{"deploys", false, true, false, true, false},
		{"deploys", true, false, false, false, true},
		{"roots", false, false, false, false, true},
	}
	for _, c := range cases {
		roots, deploys, err := versionsKinds(c.only, c.rootFilter, c.deployFilter)
		if roots != c.roots || deploys != c.deploys || (err != nil) != c.wantErr {
			t.Errorf("versionsKinds(%q, %v, %v) = %v, %v, %v", c.only, c.rootFilter, c.deployFilter, roots, deploys, err)
		}
	}
}
