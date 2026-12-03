// Package resolve owns all "given X, figure out Y" resolution logic.
// Swoop, helm, terraform commands call into this package rather than
// implementing their own resolution.
package resolve

import "github.com/deepak-science/kestrel/internal/config"

// AWSProfileForRoot determines the AWS_PROFILE for a terraform root by
// checking, in order:
//  1. Explicit directory→account ID mapping in cfg.Directories
//  2. Account ID from auto-discovery (e.g. allowed_account_ids in .tf files)
//  3. Active target's resolved AWS profile as a fallback
//
// Account IDs are resolved to AWS profile names via cfg.AWS.Accounts.
func AWSProfileForRoot(cfg *config.Config, rootDir string, rootAccountID string, activeTarget string) string {
	if cfg == nil {
		return ""
	}

	// 1. Explicit directory mapping.
	if accountID, ok := cfg.Directories[rootDir]; ok {
		if p := cfg.ResolveAccountProfile(accountID); p != "" {
			return p
		}
	}

	// 2. Auto-discovered account ID on the root.
	if rootAccountID != "" {
		if p := cfg.ResolveAccountProfile(rootAccountID); p != "" {
			return p
		}
	}

	// 3. Active target fallback.
	if acct := targetAccountID(cfg, activeTarget); acct != "" {
		return cfg.ResolveAccountProfile(acct)
	}

	return ""
}

// targetAccountID is AccountForTarget for a target by name; empty for an unknown target.
func targetAccountID(cfg *config.Config, name string) string {
	t, ok := cfg.Targets[name]
	if name == "" || !ok {
		return ""
	}
	return AccountForTarget(t, KubeForTarget(cfg, t))
}

// Kube is the cluster access a target resolves to.
type Kube struct {
	// Context is the kube context; empty when the target names no cluster.
	Context string
	// Kubeconfig is the target's explicit kubeconfig, resolved against the project dir; empty for the ambient one.
	Kubeconfig string
}

// KubeForTarget resolves a target's cluster to a kube context via the user's contexts map.
// An unmapped cluster name is used as the context directly, so CI needs no global config.
func KubeForTarget(cfg *config.Config, target config.TargetConfig) Kube {
	var k Kube
	if target.Cluster != "" {
		k.Context = cfg.ResolveClusterContext(target.Cluster)
		if k.Context == "" {
			k.Context = target.Cluster
		}
	}
	k.Kubeconfig = cfg.ProjectPath(target.Kubeconfig)
	return k
}

// AccountForTarget returns a target's AWS account: its aws_account, else the account in an EKS ARN kube context.
// It needs no contexts mapping, unlike cfg.ResolveTarget, so an unmapped cluster doesn't silently drop the account.
func AccountForTarget(target config.TargetConfig, kube Kube) string {
	if target.AWSAccount != "" {
		return target.AWSAccount
	}
	return config.ExtractAccountIDFromARN(kube.Context)
}

// AccountIDForRoot returns the raw AWS account ID for a terraform root,
// using the same priority as AWSProfileForRoot but returning the account ID
// instead of the profile name.
func AccountIDForRoot(cfg *config.Config, rootDir string, rootAccountID string, activeTarget string) string {
	if cfg == nil {
		return ""
	}

	if accountID, ok := cfg.Directories[rootDir]; ok {
		return accountID
	}

	if rootAccountID != "" {
		return rootAccountID
	}

	return targetAccountID(cfg, activeTarget)
}
