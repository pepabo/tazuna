// Package cliutil collects boilerplate shared across cobra commands in cmd/.
// Each helper here is deliberately small and orthogonal so that RunE bodies can
// focus on command-specific orchestration rather than plumbing.
package cliutil

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/cockroachdb/errors"
	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/kubecontext"
	"github.com/pepabo/tazuna/pkg/tfstate"
	"github.com/pepabo/tazuna/pkg/tmpl"
	"github.com/spf13/cobra"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// currentVersion は実行中の tazuna バイナリのバージョンです。
// main から SetVersionInfo 経由で SetCurrentVersion により注入されます。
// 注入されない場合（go test / go run など）はデフォルトの "dev" のままとなり、
// minimumSupportedTazunaVersion との比較はスキップされます。
var currentVersion = "dev"

// SetCurrentVersion は実行中の tazuna のバージョンを記録します。
// cmd.SetVersionInfo から呼ばれることを想定しています。
func SetCurrentVersion(v string) {
	if v != "" {
		currentVersion = v
	}
}

// ParseLogLevel maps the textual log level used by Tazuna's --log-level flag to
// a slog.Level. Unknown values fall back to slog.LevelInfo.
func ParseLogLevel(s string) slog.Level {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// NewLogger reads the persistent --log-level flag and returns a slog.Logger
// that writes to stderr.
func NewLogger(cmd *cobra.Command) (*slog.Logger, error) {
	logLevelS, err := cmd.Flags().GetString("log-level")
	if err != nil {
		return nil, errors.WithStack(err)
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: ParseLogLevel(logLevelS)})), nil
}

// LoadTazunaYAML reads path, renders it as a Go template, and decodes it as a
// v1.Tazuna document.
//
// environment は -e/--environment フラグの値で、テンプレート内の {{ .Environment }}
// に注入されます。フラグが渡されていない場合は空文字列を渡してください。
//
// tfstate 参照 (spec.tfstates[] と template 関数 tfstate / tfstateJSON) に対応する
// ため、描画は 2 パスで行います。
//
//  1. template 関数を stub (backend に触れず空値を返す) にして描画・デコードし、
//     spec.tfstates[] を取り出して tfstate.Resolver を構築する。
//  2. Resolver の template 関数で本描画・デコードする。
//
// spec.tfstates[] 自体は tfstate の値に依存できません (1 パス目は stub 値になるため)。
// backend へのアクセスは template 関数が実際に呼ばれたときだけ発生します。
// 返す Resolver は runner.WithTFStateResolver で runner に渡すことで、helmfile vars /
// Secret provider / include ファイルの描画と state のキャッシュを共有できます。
// logger が nil の場合はログを破棄します。
func LoadTazunaYAML(ctx context.Context, path, environment string, logger *slog.Logger) (*v1.Tazuna, *tfstate.Resolver, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, errors.WithStack(err)
	}
	tmplData := tmpl.Data{Environment: environment}

	// pass 1: spec.tfstates を得るための stub 描画
	firstPass, err := tmpl.Render(path, data, tmplData)
	if err != nil {
		return nil, nil, errors.WithStack(err)
	}
	// pass 1 はあえて非 strict でデコードする。新しい tazuna 向けのフィールドを含む
	// tazuna.yaml を古い tazuna で読んだとき、unknown field ではなく
	// minimumSupportedTazunaVersion による分かりやすいエラーを先に返すため。
	var pre v1.Tazuna
	if err := yaml.Unmarshal(firstPass, &pre); err != nil {
		return nil, nil, errors.WithStack(err)
	}
	if err := CheckMinimumSupportedVersion(&pre, currentVersion); err != nil {
		return nil, nil, errors.WithStack(err)
	}

	resolver, err := tfstate.NewResolver(logger, pre.Spec.TFStates, filepath.Dir(path), nil)
	if err != nil {
		return nil, nil, errors.Wrapf(err, "invalid spec.tfstates in %s", path)
	}

	// pass 2: 本描画
	rendered, err := tmpl.RenderWithFuncs(path, data, tmplData, resolver.TemplateFuncs(ctx))
	if err != nil {
		return nil, nil, errors.WithStack(err)
	}
	// pass 2 は strict にデコードし、未知フィールド (typo) や重複キーをエラーにする。
	// camelCase に改名した旧キーは、unknown field より分かりやすいエラーを先に返す。
	if err := v1.CheckRenamedTazunaKeys(rendered); err != nil {
		return nil, nil, errors.Wrapf(err, "failed to parse %s", path)
	}
	tazuna := v1.Tazuna{}
	if err := yaml.UnmarshalStrict(rendered, &tazuna); err != nil {
		return nil, nil, errors.Wrapf(err, "failed to parse %s", path)
	}
	return &tazuna, resolver, nil
}

// ResolveClusterGuard は environment に応じて有効な接続先の制限 (contextMatches /
// contextMatchMode / serverMatches / clusterUID) を返します。
//
//   - environment が空文字列の場合、ルート直下の値をそのまま返します。
//   - environment が指定された場合、spec.environments[environment] の値を使います。
//     該当する環境が宣言されていなければエラーになります。環境の値はルート直下の値を
//     完全に置き換えます。ただし contextMatchMode だけは、環境側が空ならルート直下の
//     値を継承します。
func ResolveClusterGuard(spec v1.TazunaSpec, environment string) (kubecontext.Guard, error) {
	if environment == "" {
		return kubecontext.Guard{
			ContextMatches:   spec.ContextMatches,
			ContextMatchMode: spec.ContextMatchMode,
			ServerMatches:    spec.ServerMatches,
			ClusterUID:       spec.ClusterUID,
		}, nil
	}

	env, ok := spec.Environments[environment]
	if !ok {
		return kubecontext.Guard{}, errors.Errorf(
			"environment %q is not declared under spec.environments", environment)
	}

	mode := env.ContextMatchMode
	if mode == "" {
		mode = spec.ContextMatchMode
	}
	return kubecontext.Guard{
		ContextMatches:   env.ContextMatches,
		ContextMatchMode: mode,
		ServerMatches:    env.ServerMatches,
		ClusterUID:       env.ClusterUID,
	}, nil
}

// GuardCluster は environment に応じた接続先の制限を解決し、target がそれを満たすかを
// 検証します。制限が何も設定されていなければ何もしません。plan / apply / destroy の
// ようにクラスタを読み書きするコマンドが、クラスタに触れる前に呼びます。
//
// target は reader (クラスタへのクライアント) を組み立てたのと同じ
// NewK8sClientAndConfig の戻り値を渡してください。
func GuardCluster(ctx context.Context, spec v1.TazunaSpec, environment string, target kubecontext.Target, reader client.Reader) error {
	guard, err := ResolveClusterGuard(spec, environment)
	if err != nil {
		return err
	}
	if !guard.Enabled() {
		return nil
	}
	return errors.WithStack(kubecontext.Validate(ctx, guard, target, reader))
}

// Environment は永続フラグ -e/--environment の値を読み取ります。フラグが未登録の
// サブコマンドでは空文字列を返します。
func Environment(cmd *cobra.Command) string {
	env, err := cmd.Flags().GetString("environment")
	if err != nil {
		return ""
	}
	return env
}

// CheckMinimumSupportedVersion は spec.minimumSupportedTazunaVersion と実行中の
// tazuna バージョン current を比較します。current が制約を満たさない場合はエラーを
// 返します。
//
//   - minimumSupportedTazunaVersion が未指定なら制約なしとして nil を返します。
//   - minimumSupportedTazunaVersion が semver として不正なら設定エラーを返します。
//   - current が semver としてパースできない場合（"dev" などのローカルビルド）は
//     比較をスキップして nil を返します。これによりローカル開発がブロックされません。
func CheckMinimumSupportedVersion(tazuna *v1.Tazuna, current string) error {
	if tazuna == nil {
		return errors.New("tazuna is nil")
	}

	minRaw := strings.TrimSpace(tazuna.Spec.MinimumSupportedTazunaVersion)
	if minRaw == "" {
		return nil
	}

	minVersion, err := semver.NewVersion(minRaw)
	if err != nil {
		return errors.Errorf("spec.minimumSupportedTazunaVersion %q is not a valid semver: %v", minRaw, err)
	}

	curVersion, err := semver.NewVersion(strings.TrimSpace(current))
	if err != nil {
		// dev ビルドなど semver でないバージョンは比較できないためゲートをスキップする
		return nil
	}

	if curVersion.LessThan(minVersion) {
		return errors.Errorf(
			"this tazuna.yaml requires tazuna >= %s, but the running tazuna is %s; please upgrade tazuna",
			minVersion, current,
		)
	}

	return nil
}

// NewK8sClient builds a controller-runtime client from the ambient kubeconfig.
func NewK8sClient() (client.Client, error) {
	c, _, _, err := NewK8sClientAndConfig()
	return c, err
}

// NewK8sClientAndConfig は controller-runtime client と、それを組み立てた
// *rest.Config、および接続先を表す kubecontext.Target を同時に返します。
// helmfile manager が cluster から Capabilities (KubeVersion / APIVersions) を
// discover するために rest.Config を要求し、contextMatches などの検証
// (GuardCluster) が接続先の情報を要求するため、plan/apply/destroy/build のように
// 実 cluster を触るコマンドではこちらを使います。
//
// rest.Config と Target は kubecontext.LoadConfig で同じ読み込みから作るので、
// 検証したコンテキストと実際の接続先はずれません。
func NewK8sClientAndConfig() (client.Client, *rest.Config, kubecontext.Target, error) {
	restConfig, target, err := kubecontext.LoadConfig()
	if err != nil {
		return nil, nil, kubecontext.Target{}, errors.WithStack(err)
	}
	c, err := client.New(restConfig, client.Options{})
	if err != nil {
		return nil, nil, kubecontext.Target{}, errors.WithStack(err)
	}
	return c, restConfig, target, nil
}
