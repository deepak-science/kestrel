package cmd

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/deepak-science/kestrel/internal/config"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

var configCmd = &cobra.Command{
	Use:     "config",
	Short:   "Show and set up configuration",
	GroupID: "config",
}

var configPathsCmd = &cobra.Command{
	Use:   "paths",
	Short: "Show config file locations and which ones are loaded",
	RunE: func(cmd *cobra.Command, args []string) error {
		globalPath := config.GlobalConfigPath()

		fmt.Println("Config file locations:")
		fmt.Println()

		if cfg.Sources.Global != "" {
			fmt.Printf("  global:  %s (loaded)\n", cfg.Sources.Global)
		} else {
			fmt.Printf("  global:  %s (not found)\n", globalPath)
		}

		if cfg.Sources.Project != "" {
			fmt.Printf("  project: %s (loaded)\n", cfg.Sources.Project)
		} else {
			fmt.Println("  project: (none found)")
		}

		fmt.Println()
		fmt.Println("Merge order: global -> project (project overrides global)")

		return nil
	},
}

var configShowCmd = &cobra.Command{
	Use:   "show",
	Short: "Show the merged configuration, resolved targets and account mappings",
	RunE: func(cmd *cobra.Command, args []string) error {
		return showConfig(os.Stdout, cfg)
	},
}

var configTargetsCmd = &cobra.Command{
	Use:        "targets",
	Aliases:    []string{"envs"},
	Short:      "List configured targets",
	Deprecated: "use 'kest config show'",
	RunE: func(cmd *cobra.Command, args []string) error {
		writeLines(os.Stdout, "", targetLines(cfg))
		return nil
	},
}

var configAccountsCmd = &cobra.Command{
	Use:        "accounts",
	Short:      "List configured AWS account mappings",
	Deprecated: "use 'kest config show'",
	RunE: func(cmd *cobra.Command, args []string) error {
		writeLines(os.Stdout, "", accountLines(cfg))
		return nil
	},
}

// showConfig writes the merged YAML, then the target and account summaries as YAML comments so the output still parses.
func showConfig(w io.Writer, c *config.Config) error {
	out, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("marshalling config: %w", err)
	}
	var b bytes.Buffer
	b.Write(out)
	b.WriteString("\n# Targets:\n")
	writeLines(&b, "#   ", targetLines(c))
	b.WriteString("# Accounts:\n")
	writeLines(&b, "#   ", accountLines(c))
	_, err = b.WriteTo(w)
	return err
}

func writeLines(w io.Writer, prefix string, lines []string) {
	for _, l := range lines {
		_, _ = fmt.Fprintln(w, prefix+l)
	}
}

func targetLines(c *config.Config) []string {
	if len(c.Targets) == 0 {
		return []string{"No targets configured."}
	}
	var lines []string
	for _, name := range c.TargetNames() {
		parts := []string{name}
		if cluster := c.Targets[name].Cluster; cluster != "" {
			parts = append(parts, "cluster="+cluster)
		}
		if t := c.Targets[name]; t.IsHost() {
			parts = append(parts, "host="+t.Host)
			if t.AWSAccount != "" {
				if p := c.ResolveAccountProfile(t.AWSAccount); p != "" {
					parts = append(parts, "aws="+p)
				}
			}
		} else if resolved, err := c.ResolveTarget(name); err == nil {
			if resolved.KubeContext != "" {
				parts = append(parts, "context="+resolved.KubeContext)
			}
			if resolved.AwsProfile != "" {
				parts = append(parts, "aws="+resolved.AwsProfile)
			}
		} else {
			parts = append(parts, "(not fully configured)")
		}
		lines = append(lines, strings.Join(parts, "  "))
	}
	return lines
}

func accountLines(c *config.Config) []string {
	if len(c.AWS.Accounts) == 0 {
		return []string{"No accounts configured."}
	}
	ids := make([]string, 0, len(c.AWS.Accounts))
	for id := range c.AWS.Accounts {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	lines := make([]string, 0, len(ids))
	for _, id := range ids {
		lines = append(lines, fmt.Sprintf("%s  aws_profile=%s", id, c.AWS.Accounts[id].AwsProfile))
	}
	return lines
}

func init() {
	configCmd.AddCommand(configPathsCmd)
	configCmd.AddCommand(configShowCmd)
	configCmd.AddCommand(configTargetsCmd)
	configCmd.AddCommand(configAccountsCmd)
	rootCmd.AddCommand(configCmd)
}
