package deploy

import (
	"fmt"

	"github.com/deepak-science/kestrel/internal/config"
)

// NotYet refuses a command on a nixos deploy that kest can't run on one yet. what names the command, such as "deploy".
func NotYet(name, what string) error {
	return fmt.Errorf("%s: %s on a nixos deploy: not implemented yet", name, what)
}

// NoSnapshot refuses kest snapshot on a nixos deploy.
func NoSnapshot(name string) error {
	nixos, _ := config.DeployAccepts(config.DeployNixos)
	return fmt.Errorf("%s: kest snapshot does not apply to a nixos deploy; %s", name, nixos.Why["snapshot"])
}
