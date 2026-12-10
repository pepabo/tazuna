package cmd

import (
	"os"

	"github.com/cockroachdb/errors"
	"github.com/pepabo/tazuna/cmd/internal/cliutil"
	"github.com/pepabo/tazuna/pkg/runner"
	"github.com/spf13/cobra"
)

var stateDiffCmd = &cobra.Command{
	Use:   "diff",
	Short: "Show the diff between manifests and the cluster state",
	Long: `Compare the manifests produced by each manager's Build() with the state stored in
the cluster, and display added, modified, or removed resources.

GenesisSecret resources are always shown as "always-sync" since they must be synced every time.

By default the exit status does not depend on whether differences were found.
With --exit-code, the command exits with:
  0  no changes detected
  1  an error occurred
  2  differences were detected

With --output json, the result is written to stdout as a single JSON object
instead of the text table.

Examples:
  tazuna state diff
  tazuna state diff -f tazuna.yaml
  tazuna state diff -f tazuna.yaml --exit-code
  tazuna state diff -f tazuna.yaml --output json
  tazuna state diff -f tazuna.yaml --otlp-endpoint=localhost:4317 --otlp-insecure`,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		_, shutdownTracer, err := cliutil.SetupTracerFromCmd(ctx, cmd)
		if err != nil {
			return err
		}
		defer cliutil.ShutdownTracerWithWarn(shutdownTracer)

		path, err := cmd.Flags().GetString("file-path")
		if err != nil {
			return errors.WithStack(err)
		}
		exitCode, err := cmd.Flags().GetBool("exit-code")
		if err != nil {
			return errors.WithStack(err)
		}
		outputFormat, err := getOutputFormat(cmd)
		if err != nil {
			return err
		}

		logger, err := cliutil.NewLogger(cmd)
		if err != nil {
			return err
		}

		k8sClient, restConfig, _, err := cliutil.NewK8sClientAndConfig()
		if err != nil {
			return err
		}
		tazuna, tfstates, err := cliutil.LoadTazunaYAML(ctx, path, cliutil.Environment(cmd), logger)
		if err != nil {
			return err
		}
		r := runner.NewTazunaRunner(logger, k8sClient, nil, runner.WithEnvironment(cliutil.Environment(cmd)), runner.WithOutputFormat(outputFormat), runner.WithRESTConfig(restConfig), runner.WithTFStateResolver(tfstates))

		hasDiff, err := r.StateDiff(ctx, *tazuna, path, os.Stdout)
		if err != nil {
			return errors.WithStack(err)
		}
		if exitCode && hasDiff {
			return &exitCodeError{code: exitCodeChangesDetected}
		}
		return nil
	},
}

func init() {
	stateDiffCmd.Flags().Bool("exit-code", false, "Exit with status 2 when differences are detected (0 = no changes, 1 = error, 2 = changes)")
	addOutputFlag(stateDiffCmd)
	stateCmd.AddCommand(stateDiffCmd)
}
