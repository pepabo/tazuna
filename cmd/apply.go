package cmd

import (
	"path/filepath"

	"github.com/cockroachdb/errors"
	"github.com/pepabo/tazuna/cmd/internal/cliutil"
	"github.com/pepabo/tazuna/pkg/op"
	"github.com/pepabo/tazuna/pkg/runner"
	"github.com/pepabo/tazuna/pkg/validator"
	"github.com/spf13/cobra"
)

// applyCmd represents the apply command
var applyCmd = &cobra.Command{
	Use:   "apply",
	Short: "Bootstrap the cluster",
	Long: `Apply the manifests defined in tazuna.yaml to the cluster in order.

Each manifest is processed in declaration order, and tests are run after the apply
when test plugins are configured. The --tags flag limits processing to manifests
that carry the specified tags.

With --sync, apply switches to differential mode: each manager's Build() output is
diffed against the saved state, and only added/modified resources are applied.
Resources whose hash has not changed are skipped.

With --prune (requires --sync), resources that exist in the state but not in the
current manifest output are deleted from the cluster. --max-prune N (requires --prune)
limits how many resources a single manifest may prune; a manifest that would prune more
is not changed at all and apply fails. Resources whose live object carries the
annotation tazuna.pepabo.com/prevent-deletion: "true" are never pruned; a manifest that
would prune one is not changed at all and apply fails.

With --atomic (requires --sync), state is saved only after all manifests have been
processed successfully; if any error occurs, the previously stored state is left
untouched. If saving fails partway through, the state of the manifests already saved
is rolled back. Resources already applied to the cluster are not rolled back.

The target cluster is determined by the kubeconfig context.
When contextMatches is configured, the current context name is validated.

With -e/--environment <name>, spec.environments.<name>.contextMatches is used
instead of the root contextMatches, and {{ .Environment }} in tazuna.yaml is
rendered to <name>.

Examples:
  tazuna apply -f tazuna.yaml
  tazuna apply -f tazuna.yaml --tags web,batch
  tazuna apply -f tazuna.yaml -e production
  tazuna apply -f tazuna.yaml --log-level debug
  tazuna apply -f tazuna.yaml --sync
  tazuna apply -f tazuna.yaml --sync --prune
  tazuna apply -f tazuna.yaml --sync --prune --max-prune 5
  tazuna apply -f tazuna.yaml --sync --atomic
  tazuna apply -f tazuna.yaml --otlp-endpoint=localhost:4317 --otlp-insecure`,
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

		applyOpts, err := applyOptionsFromFlags(cmd)
		if err != nil {
			return err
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
			runner.WithApplyOptions(applyOpts),
			runner.WithEnvironment(environment),
			runner.WithRESTConfig(restConfig),
			runner.WithTFStateResolver(tfstates),
		)

		// tazuna.yamlのvalidation（include展開前のバリデーション）
		if err := validator.ValidateTazunaWithBasePath(tazuna, filepath.Dir(path)); err != nil {
			return errors.Wrapf(err, "validation failed for tazuna.yaml at %s", path)
		}

		if err := cliutil.GuardCluster(ctx, tazuna.Spec, environment, target, k8sClient); err != nil {
			return err
		}

		if err := r.Apply(ctx, *tazuna, path); err != nil {
			return errors.WithStack(err)
		}
		return nil
	},
}

// applyOptionsFromFlags は apply のフラグから runner.ApplyOptions を組み立てる。
// フラグの組み合わせの誤りは、クラスタに接続する前にここで弾く。
func applyOptionsFromFlags(cmd *cobra.Command) (runner.ApplyOptions, error) {
	flags := cmd.Flags()
	sync, err := flags.GetBool("sync")
	if err != nil {
		return runner.ApplyOptions{}, errors.WithStack(err)
	}
	prune, err := flags.GetBool("prune")
	if err != nil {
		return runner.ApplyOptions{}, errors.WithStack(err)
	}
	maxPrune, err := flags.GetInt("max-prune")
	if err != nil {
		return runner.ApplyOptions{}, errors.WithStack(err)
	}
	atomic, err := flags.GetBool("atomic")
	if err != nil {
		return runner.ApplyOptions{}, errors.WithStack(err)
	}
	parallelism, err := flags.GetInt("parallelism")
	if err != nil {
		return runner.ApplyOptions{}, errors.WithStack(err)
	}

	if parallelism < 1 {
		return runner.ApplyOptions{}, errors.Newf("--parallelism must be at least 1, got %d", parallelism)
	}
	// --prune / --atomic は --sync 必須、--max-prune は --prune 必須。
	if prune && !sync {
		return runner.ApplyOptions{}, errors.New("--prune requires --sync")
	}
	if atomic && !sync {
		return runner.ApplyOptions{}, errors.New("--atomic requires --sync")
	}
	if maxPrune < 0 {
		return runner.ApplyOptions{}, errors.Newf("--max-prune must not be negative, got %d", maxPrune)
	}
	if flags.Changed("max-prune") && !prune {
		return runner.ApplyOptions{}, errors.New("--max-prune requires --prune")
	}

	return runner.ApplyOptions{
		Sync:        sync,
		Prune:       prune,
		MaxPrune:    maxPrune,
		Atomic:      atomic,
		Parallelism: parallelism,
	}, nil
}

// addApplyFlags は apply 固有のフラグを cmd に登録する。
func addApplyFlags(cmd *cobra.Command) {
	cmd.Flags().Bool("sync", false, "Enable differential apply: only added/modified resources are applied based on the saved state")
	cmd.Flags().Bool("prune", false, "Delete resources that exist in the state but not in the current manifest output (requires --sync)")
	cmd.Flags().Int("max-prune", 0, "Maximum number of resources a single manifest may prune; a manifest exceeding it is left unchanged and apply fails (0 means unlimited, requires --prune)")
	cmd.Flags().Bool("atomic", false, "Save state only after all manifests succeed; leaves the state untouched on error, but does not roll back applied resources (requires --sync)")
	cmd.Flags().Int("parallelism", 10, "Maximum number of manifests applied concurrently within a dependsOn layer")
}

func init() {
	addTagsFlag(applyCmd, "Filter manifests by tag; only matching tags are applied")
	addORASPullFlags(applyCmd)
	addApplyFlags(applyCmd)
	rootCmd.AddCommand(applyCmd)

}
