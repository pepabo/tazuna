package cmd

import (
	"fmt"
	"path/filepath"

	"github.com/cockroachdb/errors"
	"github.com/pepabo/tazuna/cmd/internal/cliutil"
	"github.com/pepabo/tazuna/pkg/op"
	"github.com/pepabo/tazuna/pkg/runner"
	"github.com/pepabo/tazuna/pkg/validator"
	"github.com/spf13/cobra"
)

// buildCmd represents the build command
var buildCmd = &cobra.Command{
	Use:   "build",
	Short: "Generate the manifests that tazuna would apply",
	Long: `Build the manifests defined in tazuna.yaml and print them to stdout.
The cluster is not actually modified. Useful for previewing or debugging before apply.

Use the --tags flag to target only manifests with the specified tags.

Secret values (data / stringData and the last-applied-configuration annotation)
are masked by default, because the output often ends up in CI logs. The masked
output is rejected by kubectl on purpose, so pass --show-secrets when piping the
output to another tool such as kubectl diff.

Examples:
  tazuna build -f tazuna.yaml
  tazuna build -f tazuna.yaml --tags web
  tazuna build -f tazuna.yaml --tags web --show-secrets | kubectl diff -f -
  tazuna build -f tazuna.yaml --otlp-endpoint=localhost:4317 --otlp-insecure`,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		_, shutdownTracer, err := cliutil.SetupTracerFromCmd(ctx, cmd)
		if err != nil {
			return err
		}
		defer cliutil.ShutdownTracerWithWarn(shutdownTracer)

		path, err := cmd.Flags().GetString("file-path")
		if err != nil {
			return err
		}

		logger, err := cliutil.NewLogger(cmd)
		if err != nil {
			return err
		}

		tags := getTags(cmd)

		showSecrets, err := cmd.Flags().GetBool("show-secrets")
		if err != nil {
			return err
		}

		// build はクラスタを変更しないため、kubeconfig がなくても実行できる
		// ように client の構築失敗は警告に留めて nil のまま進める
		// (kubeconfig のない CI 環境でのオフライン build 用)。同じ理由で、
		// cluster からの Capabilities discovery に失敗しても WithCapabilitiesFallback
		// により警告を出して helm の DefaultCapabilities で render を続ける
		// (plan/apply/destroy/state diff ではエラーになる)。
		k8sClient, restConfig, _, err := cliutil.NewK8sClientAndConfig()
		if err != nil {
			logger.Warn("kubeconfig is not available; continuing without a cluster client (build does not touch the cluster)",
				"error", err.Error())
			k8sClient = nil
			restConfig = nil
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
		opts := []runner.RunnerOption{runner.WithTags(tags), runner.WithORASPullOptions(orasOpts), runner.WithEnvironment(environment), runner.WithRESTConfig(restConfig), runner.WithDiscoveryCacheRoot(discoveryCacheRoot(cmd)), runner.WithCapabilitiesFallback(), runner.WithTFStateResolver(tfstates)}
		if showSecrets {
			opts = append(opts, runner.WithShowSecrets())
		}
		r := runner.NewTazunaRunner(logger, k8sClient, &op.CommandClient{}, opts...)

		// tazuna.yamlのvalidation（include展開前のバリデーション）
		if err := validator.ValidateTazunaWithBasePath(tazuna, filepath.Dir(path)); err != nil {
			return errors.Wrapf(err, "validation failed for tazuna.yaml at %s", path)
		}

		out, err := r.Build(ctx, *tazuna, path)
		if err != nil {
			return errors.WithStack(err)
		}

		fmt.Println(out)
		return nil
	},
}

func init() {
	addTagsFlag(buildCmd, "Filter manifests by tag; only matching tags are built")
	addORASPullFlags(buildCmd)
	buildCmd.Flags().Bool("show-secrets", false, "Print Secret values in plain text instead of masking them (required when piping the output to kubectl)")
	rootCmd.AddCommand(buildCmd)
}
