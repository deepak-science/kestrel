package deploy

import (
	"encoding/json"
	"fmt"

	"github.com/deepak-science/kestrel/internal/config"
)

func notYetReason(what string) string {
	return what + " on a nixos deploy: not implemented yet"
}

// NotYet refuses a command on a nixos deploy that kest can't run on one yet. what names the command, such as "diff and deploy".
func NotYet(name, what string) error {
	return fmt.Errorf("%s: %s", name, notYetReason(what))
}

// SkipNotYet is a batch's skip of a nixos deploy that a command can't run on yet, or nil for any other deploy.
// The reason leaves out the name, which RunBatch prints beside it.
func SkipNotYet(cfg *config.Config, name, what string) error {
	if cfg.Deploys[name].Kind() != config.DeployNixos {
		return nil
	}
	return Skip(notYetReason(what))
}

func noSnapshotReason() string {
	nixos, _ := config.DeployAccepts(config.DeployNixos)
	return "kest snapshot does not apply to a nixos deploy; " + nixos.Why["snapshot"]
}

// NoSnapshot refuses kest snapshot on a nixos deploy.
func NoSnapshot(name string) error {
	return fmt.Errorf("%s: %s", name, noSnapshotReason())
}

// HostOwner reads the owner a host's record names and reports whether that is deploy name in this project.
// A project left empty on either side matches anything, as for a ConfigMap record.
func HostOwner(cfg *config.Config, name string, content []byte) (owner Record, mine bool, err error) {
	if err := json.Unmarshal(content, &owner); err != nil {
		return Record{}, false, fmt.Errorf("unreadable record: %w", err)
	}
	if owner.Deploy == "" {
		return owner, false, fmt.Errorf("record names no deploy")
	}
	project := recordProject(cfg)
	sameProject := owner.Project == project || owner.Project == "" || project == ""
	return owner, owner.Deploy == name && sameProject, nil
}

// SkipNoSnapshot is a batch's skip of a nixos deploy for kest snapshot, without the name.
func SkipNoSnapshot() error { return Skip(noSnapshotReason()) }
