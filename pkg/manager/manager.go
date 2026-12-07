package manager

import (
	"context"
	"log/slog"

	v1 "github.com/pepabo/tazuna/api/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Manager interface {
	// Apply はマニフェストをレンダリングしてクラスタへ適用し、適用対象となった
	// render 済みオブジェクト群を返します。呼び出し側 (runner) はこの戻り値を
	// state hash 計算・保存に再利用することで、apply 後の再レンダリング (二重 render)
	// を避けられます。
	//
	// 返すオブジェクトは、同一マニフェストに対する Render() の戻り値と同一になることを
	// 各実装が保証します (state diff/sync/plan との整合性のため)。組み込み実装は
	// Apply / Render / DestroyTargets / Build を 1 本の描画関数 (renderedManifest を返す)
	// に通すことでこれを守り、render_test.go のテストで確かめています。
	Apply(ctx context.Context, logger *slog.Logger, m v1.Manifest) ([]client.Object, error)
	// Render は Apply が適用するのと同じオブジェクト群を、クラスタを変更せずに返します。
	// default namespace の補完などオブジェクト化の詳細は manager だけが知っており、
	// runner (plan / state diff / apply --sync) はこの戻り値から state key を作ります。
	// 返すオブジェクトは hash 計算のため *unstructured.Unstructured です。
	Render(ctx context.Context, logger *slog.Logger, m v1.Manifest) ([]client.Object, error)
	// DestroyTargets は destroy で削除するオブジェクト (Apply で作るもの) を列挙して返します。
	// 削除そのものは行いません。削除順の決定・state との突き合わせ・削除待ちは
	// runner が manifest をまたいで行います。
	DestroyTargets(ctx context.Context, logger *slog.Logger, m v1.Manifest) ([]client.Object, error)
	// Build は `tazuna build` 向けに描画結果を YAML テキストで返します。
	// 戻り値を manifest.ConvertManifestsToObjects に manifest の default namespace と
	// 渡してオブジェクト化したものは、Render() の戻り値と同一になる必要があります
	// (build の出力が apply で適用されるものと食い違わないようにするため)。
	// namespace の補完は YAML には行いません。
	Build(ctx context.Context, logger *slog.Logger, m v1.Manifest) (string, error)
}
