package cmd

import (
	"slices"
	"strings"
	"testing"

	"github.com/deepak-science/kestrel/internal/config"
)

func hostFixture() *config.Config {
	return &config.Config{
		Targets: map[string]config.TargetConfig{
			"app-vm": {Host: "myapp-vm", AWSAccount: "111122223333"},
			"dev":    {Cluster: "my-cluster"},
		},
		AWS: config.AWSConfig{Accounts: map[string]config.AWSAccountConfig{"111122223333": {AwsProfile: "vm-admin"}}},
	}
}

// A profile selects a cluster, so the picker never offers a host target.
func TestPickerTargets_LeavesOutHosts(t *testing.T) {
	clusters, hosts := pickerTargets(hostFixture())
	if !slices.Equal(clusters, []string{"dev"}) || !slices.Equal(hosts, []string{"app-vm"}) {
		t.Errorf("clusters %v, hosts %v", clusters, hosts)
	}
}

func TestTargetLines_Host(t *testing.T) {
	lines := targetLines(hostFixture())
	if len(lines) != 2 || lines[0] != "app-vm  host=myapp-vm  aws=vm-admin" {
		t.Errorf("lines = %q", lines)
	}
	if strings.Contains(lines[0], "not fully configured") {
		t.Error("a host target reads as misconfigured")
	}
}
