package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/pepabo/tazuna/cmd/internal/cliutil"
	"github.com/spf13/cobra"
)

// rootCmd represents the base command when called without any subcommands
var rootCmd = &cobra.Command{
	Use:   "tazuna",
	Short: "Tame your multi-cluster fleet!!!",
	Long: `Owns cluster bootstrap and handles everything required to reach Production Ready.

Main subcommands:
  init                     Generate a starter tazuna.yaml
  apply                    Apply manifests defined in tazuna.yaml to the cluster
  build                    Generate the manifests that would be applied and print them to stdout
  check                    Validate tazuna.yaml
  destroy                  Delete tazuna-managed resources from the cluster
  chart                    Manage helm charts referenced by helmfile manifests
  plan                     Show per-field diffs between manifests and the live cluster
  status                   Show readiness of resources managed by tazuna
  tags                     List the tags defined in tazuna.yaml
  secret-to-genesissecret  Save existing Secrets to 1Password and generate GenesisSecret
  version                  Print version, commit, and build date`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return cmd.Help()
	},
	SilenceUsage:  true,
	SilenceErrors: true,
}

// ExecuteContext adds all child commands to the root command and sets flags appropriately.
// This is called by main.main(). It only needs to happen once to the rootCmd.
// ctx は SIGINT/SIGTERM でキャンセルされる context を渡すことで、各コマンドの
// cmd.Context() を通じて graceful shutdown を可能にする。
func ExecuteContext(ctx context.Context) {
	err := rootCmd.ExecuteContext(ctx)
	code, report := resolveExitCode(err)
	if report {
		// 通常はメッセージのみ、--log-level debug のときだけフルスタックトレース
		// (%+v) を出す。常に %+v だとユーザー向けエラーが読みにくいため。
		format := "error: %v\n"
		if lvl, ferr := rootCmd.PersistentFlags().GetString("log-level"); ferr == nil &&
			cliutil.ParseLogLevel(lvl) == slog.LevelDebug {
			format = "error: %+v\n"
		}
		fmt.Fprintf(os.Stderr, format, err)
	}
	if code != 0 {
		os.Exit(code)
	}
}

func init() {
	rootCmd.PersistentFlags().StringP("file-path", "f", "tazuna.yaml", "Path to tazuna.yaml")
	rootCmd.PersistentFlags().StringP("log-level", "l", "info", "log level(debug/info/warn/error)")
	// --environment はtazuna.yamlを描画する {{ .Environment }} の値になり、かつ
	// spec.environments.<name> の context_matches を選択する。空 (default) のときは
	// ルート直下の context_matches が使われ、{{ .Environment }} は空文字列に展開される。
	rootCmd.PersistentFlags().StringP("environment", "e", "", "Environment name; selects spec.environments.<name> and is exposed to tazuna.yaml as {{ .Environment }}")
	// OpenTelemetry tracing は短命 CLI 向けに opt-in 設計。
	// --otlp-endpoint が空文字 (default) のときは no-op tracer を使うため外部依存ゼロ。
	// 例: --otlp-endpoint=localhost:4317 --otlp-insecure で平文のローカル collector に出力する。
	rootCmd.PersistentFlags().String("otlp-endpoint", "", "OTLP/gRPC endpoint to send traces to (e.g. localhost:4317). Empty disables tracing.")
	// span にはエラーメッセージが載り、OTEL_EXPORTER_OTLP_HEADERS で API キーを渡す
	// こともあるため、デフォルトは TLS (ホストのルート CA で検証) にする。平文にするのは
	// ローカルの collector などに向けて --otlp-insecure を明示したときだけ。
	// --otlp-insecure を付けなければ OTEL_EXPORTER_OTLP_INSECURE 等の環境変数も効く。
	rootCmd.PersistentFlags().Bool("otlp-insecure", false, "Use plaintext gRPC for the OTLP exporter (no TLS). Defaults to TLS; set this for a local plaintext collector such as localhost:4317")
}
