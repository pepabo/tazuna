package cmd

import (
	"github.com/cockroachdb/errors"
	"github.com/pepabo/tazuna/pkg/runner"
	"github.com/spf13/cobra"
)

// addOutputFlag attaches the --output / -o flag that selects between the
// human-readable text output and machine-readable JSON.
func addOutputFlag(cmd *cobra.Command) {
	cmd.Flags().StringP("output", "o", string(runner.OutputFormatText), "Output format: text|json")
}

// getOutputFormat reads and validates the --output flag.
func getOutputFormat(cmd *cobra.Command) (runner.OutputFormat, error) {
	s, err := cmd.Flags().GetString("output")
	if err != nil {
		return "", errors.WithStack(err)
	}
	format, err := runner.ParseOutputFormat(s)
	if err != nil {
		return "", errors.WithStack(err)
	}
	return format, nil
}
