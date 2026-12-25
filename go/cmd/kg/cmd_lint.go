package main

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/spf13/cobra"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/lint"
)

func init() {
	RegisterSubcommand("lint", newLintCmd)
}

func newLintCmd(opts *RootOptions) *cobra.Command {
	var (
		asJSON    bool
		noFail    bool
		strict    bool
		noSecrets bool
	)

	cmd := &cobra.Command{
		Use:   "lint",
		Short: "Validate vault markdown frontmatter schema, links, and secret hygiene",
		RunE: func(cmd *cobra.Command, _ []string) error {
			vaultRoot, err := core.DiscoverVault(opts.Vault)
			if err != nil {
				return err
			}
			checkSecrets := !noSecrets
			report, err := lint.LintVault(vaultRoot, lint.Options{
				CheckSecrets: &checkSecrets,
			})
			if err != nil {
				return err
			}

			if asJSON || opts.JSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetEscapeHTML(false)
				enc.SetIndent("", "  ")
				if err := enc.Encode(report); err != nil {
					return err
				}
			} else {
				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "检查完成: %d 个文件，%d 个错误，%d 个警告\n",
					report.Checked, report.Errors, report.Warnings)
				for _, sev := range []struct {
					level lint.Severity
					label string
				}{
					{lint.SeverityError, "错误"},
					{lint.SeverityWarning, "警告"},
				} {
					byCode := make(map[string][]lint.Issue)
					for _, issue := range report.Issues {
						if issue.Severity == sev.level {
							byCode[issue.Code] = append(byCode[issue.Code], issue)
						}
					}
					codes := make([]string, 0, len(byCode))
					for c := range byCode {
						codes = append(codes, c)
					}
					sort.Strings(codes)
					for _, code := range codes {
						fmt.Fprintf(out, "\n%s / %s (%d)\n", sev.label, code, len(byCode[code]))
						for _, issue := range byCode[code] {
							fmt.Fprintf(out, "  %s: %s\n", issue.Path, issue.Message)
						}
					}
				}
			}

			if !noFail {
				if report.Errors > 0 {
					return fmt.Errorf("lint found %d error(s)", report.Errors)
				}
				if strict && report.Warnings > 0 {
					return fmt.Errorf("lint strict mode found %d warning(s)", report.Warnings)
				}
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit machine-readable JSON report")
	cmd.Flags().BoolVar(&noFail, "no-fail", false, "Exit 0 even when lint errors are reported")
	cmd.Flags().BoolVar(&strict, "strict", false, "Also fail non-zero on warnings")
	cmd.Flags().BoolVar(&noSecrets, "no-secrets", false, "Skip core.Scrubber secret and company-domain checks")
	return cmd
}
