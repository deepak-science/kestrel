package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/deepak-science/kestrel/internal/deploy"
	"github.com/deepak-science/kestrel/internal/swoop"
	"github.com/spf13/cobra"
)

// versionsSchema is bumped when the top-level JSON document changes incompatibly; each half carries its own schema too.
const versionsSchema = 1

type versionsDocument struct {
	Schema  int                   `json:"schema"`
	Roots   *swoop.VersionReport  `json:"roots,omitempty"`
	Deploys *deploy.VersionReport `json:"deploys,omitempty"`
}

const versionsLong = `Print one row per version in use, for roots and then for deploys.

Roots: the version-pin file (.opentofu-version or .terraform-version) and the
providers in .terraform.lock.hcl. Deploys: a helm deploy's chart version
(version: in .kestconfig, or Chart.yaml for a chart in this repo) and a
manifest deploy's container images.

Anything held at more than one version is skew, and its row names the roots
or deploys off the most common version. A row names at most five; --json has
them all. Roots with no pin or no lock file, and remote charts with no
version:, get rows of their own.

Read from config and files alone: nothing is initialised or rendered, no
cluster is contacted and no registry is asked what is newest. So a helm
deploy's images aren't listed, and the report says which deploys that leaves
out.

A nixos deploy is the exception: kest reads the NixOS release and nixpkgs
revision its host runs over SSH, and evaluates the flake (no build) for the
ones it would deploy.

A name narrows to the roots or deploys it matches, --target to the roots and
deploys on a target, and --changed to those whose inputs changed.

--check exits 1 when roots skew. terraform.version_checks in config picks
what it fails on, from skew, pin (a root with no pin) and lock (no lock file).
Deploys never fail it.`

// NewVersionsCmd builds `versions`.
func NewVersionsCmd(p Posture) *cobra.Command {
	var sel Selector
	var asJSON, check bool
	c := &cobra.Command{
		Use:               "versions [name]",
		Short:             "Show what terraform roots and deploys pin, with skew",
		Long:              versionsLong,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: p.completeNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := p.preflight(); err != nil {
				return err
			}
			sel.SetName(args)
			// Discovery without enrichment: the report reads pin and lock files only.
			pk, err := p.Pick(sel, swoop.Discover)
			if err != nil {
				return err
			}
			if check && !pk.WantRoots {
				return errors.New("--check is about terraform roots; it can't be combined with a deploys-only report")
			}
			for _, note := range pk.Notes {
				fmt.Fprintln(os.Stderr, note)
			}
			cfg := p.Config()
			doc := versionsDocument{Schema: versionsSchema}
			if pk.WantRoots {
				report, err := swoop.Versions(pk.Roots, cfg.TerraformCommand())
				if err != nil {
					return err
				}
				doc.Roots = &report
			}
			if pk.WantDeploys {
				report, err := deploy.Versions(cfg, pk.Deploys)
				if err != nil {
					return err
				}
				doc.Deploys = &report
			}

			if asJSON {
				if doc.Roots != nil && doc.Roots.Entries == nil {
					doc.Roots.Entries = []swoop.VersionEntry{}
				}
				if doc.Deploys != nil && doc.Deploys.Entries == nil {
					doc.Deploys.Entries = []deploy.VersionEntry{}
				}
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				if err := enc.Encode(doc); err != nil {
					return err
				}
			} else {
				if doc.Roots != nil {
					PrintRootVersions(*doc.Roots)
				}
				if doc.Deploys != nil && doc.Deploys.Deploys > 0 {
					if doc.Roots != nil {
						fmt.Println()
					}
					deploy.PrintVersions(os.Stdout, *doc.Deploys)
					if notes := deploy.VersionNotes(*doc.Deploys); len(notes) > 0 {
						fmt.Fprintln(os.Stderr, "\n"+strings.Join(notes, "\n"))
					}
				}
			}
			if check {
				return CheckRootVersions(cmd, cfg, *doc.Roots)
			}
			return nil
		},
	}
	p.SelectorFlags(c, &sel, KindBoth, AliasDir, AliasOnly)
	c.Flags().BoolVar(&asJSON, "json", false, "print the report as a JSON document")
	c.Flags().BoolVar(&check, "check", false, "exit 1 on a failed root check: skew, unless terraform.version_checks says otherwise")
	return c
}

// versionsKinds decides which kinds a selection reaches from --only and whether a filter on one kind was given.
// A filter for one kind leaves the other out, unless that one is filtered too.
func versionsKinds(only string, rootFilter, deployFilter bool) (roots, deploys bool, err error) {
	switch only {
	case "":
		return rootFilter || !deployFilter, deployFilter || !rootFilter, nil
	case "terraform":
		if deployFilter {
			return false, false, errors.New("--target selects deploys; it can't be combined with --only terraform")
		}
		return true, false, nil
	case "deploys":
		if rootFilter {
			return false, false, errors.New("a root argument or --dir selects terraform roots; it can't be combined with --only deploys")
		}
		return false, true, nil
	}
	return false, false, fmt.Errorf("--only must be terraform or deploys, not %q", only)
}

// RootVersions reports on the discovered roots, narrowed by a root target and a top-level directory.
func (p Posture) RootVersions(target, dir string) (swoop.VersionReport, error) {
	baseDir, err := p.BaseDir()
	if err != nil {
		return swoop.VersionReport{}, err
	}
	roots, err := swoop.Discover(baseDir)
	if err != nil {
		return swoop.VersionReport{}, fmt.Errorf("discovering roots: %w", err)
	}
	if dir != "" {
		roots = swoop.ResolveByDir(roots, dir)
	}
	if target != "" {
		roots = swoop.Resolve(roots, target)
	}
	return swoop.Versions(roots, p.Config().TerraformCommand())
}

// PrintRootVersions prints the roots half of the report, with its notes on stderr.
func PrintRootVersions(report swoop.VersionReport) {
	if report.Roots == 0 {
		fmt.Fprintln(os.Stderr, "No matching roots found.")
		return
	}
	swoop.PrintVersions(os.Stdout, report)
	if notes := swoop.VersionNotes(report); len(notes) > 0 {
		fmt.Fprintln(os.Stderr, "\n"+strings.Join(notes, "\n"))
	}
}

// CheckRootVersions is --check: an error naming each terraform.version_checks check the report fails.
func CheckRootVersions(cmd *cobra.Command, cfg *config.Config, report swoop.VersionReport) error {
	failed, err := report.Failed(cfg.Terraform.VersionChecks)
	if err != nil {
		return err
	}
	if len(failed) > 0 {
		cmd.SilenceUsage = true
		return errors.New(strings.Join(failed, "; "))
	}
	return nil
}
