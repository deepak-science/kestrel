package cli

import "github.com/spf13/cobra"

// SavedPlanFlags registers plan --save/--summary and apply --saved, with --out and --plan kept as hidden aliases.
func SavedPlanFlags(plan, apply *cobra.Command, save, summary, saved *bool) {
	pf := plan.Flags()
	pf.BoolVar(save, "save", false, "save the plan to .terraform/kest.tfplan for apply --saved")
	pf.BoolVar(summary, "summary", false, "print a resource-level summary instead of the full plan (implies --save)")
	pf.BoolVar(save, "out", false, "save the plan to .terraform/kest.tfplan for apply --saved")
	_ = pf.MarkDeprecated("out", "use --save instead")

	af := apply.Flags()
	af.BoolVar(saved, "saved", false, "apply the plan saved by plan --save instead of re-planning")
	af.BoolVar(saved, "plan", false, "apply the plan saved by plan --save instead of re-planning")
	_ = af.MarkDeprecated("plan", "use --saved instead")
}
