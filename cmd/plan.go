package cmd

import (
	"os"
	"path/filepath"

	"github.com/cockroachdb/errors"
	"github.com/pepabo/tazuna/cmd/internal/cliutil"
	"github.com/pepabo/tazuna/pkg/op"
	"github.com/pepabo/tazuna/pkg/runner"
	"github.com/pepabo/tazuna/pkg/validator"
	"github.com/spf13/cobra"
)

// planCmd represents the plan command
var planCmd = &cobra.Command{
	Use:   "plan",
	Short: "Show what would change if apply were run",
	Long: `Build manifests, compare them against the live cluster, and display per-field diffs.

Each manifest's Render() output is compared with the live cluster. Existing objects
are sent to the API server as a server-side apply dry-run (field manager "tazuna",
the same request apply sends), and the result is diffed against the live object, so
server-side defaults and fields owned by other managers do not show up as changes.
Jobs and Pods are not dry-run; they are reported as "to be recreated" when apply
would delete and recreate them.

Resources that do not yet exist on the cluster are reported as "to be created".
GenesisSecret manifests are skipped because they are always-sync by design.

With --output json, the result is written to stdout as a single JSON object
instead of the text diff.

By default the exit status does not depend on whether changes were found.
With --exit-code, the command exits with:
  0  no changes detected
  1  an error occurred
  2  changes were detected

Examples:
  tazuna plan -f tazuna.yaml
  tazuna plan -f tazuna.yaml --tags web,batch
  tazuna plan -f tazuna.yaml --exit-code
  tazuna plan -f tazuna.yaml --output json
  tazuna plan -f tazuna.yaml --log-level debug
  tazuna plan -f tazuna.yaml --color on
  tazuna plan -f tazuna.yaml --otlp-endpoint=localhost:4317 --otlp-insecure`,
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

		logger, err := cliutil.NewLogger(cmd)
		if err != nil {
			return err
		}

		tags := getTags(cmd)

		colorFlag, err := cmd.Flags().GetString("color")
		if err != nil {
			return errors.WithStack(err)
		}
		colorMode, err := runner.ParseColorMode(colorFlag)
		if err != nil {
			return errors.WithStack(err)
		}
		outputFormat, err := getOutputFormat(cmd)
		if err != nil {
			return err
		}
		exitCode, err := cmd.Flags().GetBool("exit-code")
		if err != nil {
			return errors.WithStack(err)
		}

		k8sClient, restConfig, target, err := cliutil.NewK8sClientAndConfig()
		if err != nil {
			return err
		}

		orasOpts, err := buildORASPullOptions(cmd)
		if err != nil {
			return err
		}

		environment := cliutil.Environment(cmd)
		tazuna, tfstates, err := cliutil.LoadTazunaYAML(ctx, path, environment, logger)
		if err != nil {
			return err
		}
		r := runner.NewTazunaRunner(
			logger,
			k8sClient,
			&op.CommandClient{},
			runner.WithTags(tags),
			runner.WithORASPullOptions(orasOpts),
			runner.WithEnvironment(environment),
			runner.WithRESTConfig(restConfig),
			runner.WithColorMode(colorMode),
			runner.WithOutputFormat(outputFormat),
			runner.WithTFStateResolver(tfstates),
		)

		// tazuna.yamlのvalidation（include展開前のバリデーション）
		if err := validator.ValidateTazunaWithBasePath(tazuna, filepath.Dir(path)); err != nil {
			return errors.Wrapf(err, "validation failed for tazuna.yaml at %s", path)
		}

		// plan はライブクラスタへ GET / dry-run を行うため、apply / destroy と同様に
		// contextMatches / serverMatches / clusterUID で意図しないクラスタへの実行を防ぐ。
		if err := cliutil.GuardCluster(ctx, tazuna.Spec, environment, target, k8sClient); err != nil {
			return err
		}

		hasChanges, err := r.Plan(ctx, *tazuna, path, os.Stdout)
		if err != nil {
			return errors.WithStack(err)
		}
		if exitCode && hasChanges {
			return &exitCodeError{code: exitCodeChangesDetected}
		}
		return nil
	},
}

func init() {
	addTagsFlag(planCmd, "Filter manifests by tag; only matching tags are planned")
	addORASPullFlags(planCmd)
	planCmd.Flags().String("color", "auto", "Colorize diff output: auto|on|off (auto = on when stdout is a TTY); ignored with --output json")
	planCmd.Flags().Bool("exit-code", false, "Exit with status 2 when changes are detected (0 = no changes, 1 = error, 2 = changes)")
	addOutputFlag(planCmd)
	rootCmd.AddCommand(planCmd)
}
