package manager

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"

	"github.com/cockroachdb/errors"
	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/genesissecret"
	"github.com/pepabo/tazuna/pkg/manifest"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"sigs.k8s.io/yaml"

	corev1 "k8s.io/api/core/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// GenesisSecret managerはGenesisSecretのapplyに関する諸々をやります。
// SecretProvider の解決は registry 経由で manifest の .spec.provider を
// name として動的に lookup します。
type GenesisSecret struct {
	client   client.Client
	registry *genesissecret.ProviderRegistry
	// stdout は GenesisSecretOutputStdout の書き出し先。
	// 未設定なら os.Stdout を使う。テストで差し替えるためのフィールド。
	stdout io.Writer
}

// NewGenesisSecret は GenesisSecret manager を生成します。
// registry には少なくとも組み込みの "default-op" provider が登録されている想定です。
// GenesisSecret の .spec.provider が空文字の manifest は "default-op" にフォールバック
// されることで後方互換性が保たれます。
func NewGenesisSecret(
	c client.Client,
	registry *genesissecret.ProviderRegistry,
) *GenesisSecret {
	return &GenesisSecret{
		client:   c,
		registry: registry,
		stdout:   os.Stdout,
	}
}

// WithStdout は stdout 出力先を上書きします。テスト用。
func (g *GenesisSecret) WithStdout(w io.Writer) *GenesisSecret {
	g.stdout = w
	return g
}

// classifyOutput は GenesisSecretOutput がどの出力種別を要求しているかを判別します。
// 両方nil or 両方非nil はエラーとして扱います。
func classifyOutput(o v1.GenesisSecretOutput) (string, error) {
	hasStdout := o.Stdout != nil
	hasK8s := o.KubernetesSecret != nil
	switch {
	case hasStdout && hasK8s:
		return "", fmt.Errorf("output cannot specify both stdout and kubernetesSecret")
	case hasStdout:
		return "stdout", nil
	case hasK8s:
		return "kubernetesSecret", nil
	default:
		return "", fmt.Errorf("output must specify either stdout or kubernetesSecret")
	}
}

// writeItemsToStdout は items を sorted KEY=VALUE 形式で stdout writer に書き出します。
func (g *GenesisSecret) writeItemsToStdout(items map[string]string) error {
	w := g.stdout
	if w == nil {
		w = os.Stdout
	}
	keys := make([]string, 0, len(items))
	for k := range items {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, err := fmt.Fprintf(w, "%s=%s\n", k, items[k]); err != nil {
			return errors.WithStack(err)
		}
	}
	return nil
}

// resolveProvider は GenesisSecret manifest の .spec.provider 値から
// SecretProvider を取得します。空文字の場合は組み込みの "default-op" に
// フォールバックすることで、既存 fixture との後方互換を維持します。
func (g *GenesisSecret) resolveProvider(name string) (genesissecret.SecretProvider, error) {
	if g.registry == nil {
		return nil, fmt.Errorf("provider registry is not initialized")
	}
	if name == "" {
		name = v1.DefaultOnePasswordProviderName
	}
	return g.registry.Get(name)
}

// Apply implements Manager.
//
// 戻り値の objects は state hash 計算用に Build() と同一の経路 (outputs[0] の Secret を
// yaml.Marshal -> ConvertManifestsToObjects) で生成したものを返します。これにより
// apply 後に Build() を再度呼んで render し直す二重 render を回避しつつ、state diff/sync
// 側 (Build 経由) とのハッシュ整合性を保ちます。
func (g *GenesisSecret) Apply(ctx context.Context, logger *slog.Logger, m v1.Manifest) (objects []client.Object, retErr error) {
	ctx, span := otel.Tracer(managerTracerName).Start(ctx, "GenesisSecret.Apply",
		trace.WithAttributes(manifestSpanAttrs(m)...))
	defer func() {
		recordSpanError(span, retErr)
		span.End()
	}()

	genesisSecret, err := loadGenesisSecret(m.Path)
	if err != nil {
		return nil, errors.WithStack(err)
	}

	provider, err := g.resolveProvider(genesisSecret.Spec.Provider)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	span.SetAttributes(attribute.String("genesissecret.provider", genesisSecret.Spec.Provider))

	// provider からの fetch は 1 度だけ行い、side-effect と state object 生成の双方で
	// 同じ items を使う。
	items := map[string]string{}
	for _, s := range genesisSecret.Spec.Secrets {
		i, err := provider.Fetch(ctx, s)
		if err != nil {
			return nil, errors.WithStack(err)
		}
		items = merge(items, i)
	}
	items = merge(items, genesisSecret.Spec.Static)

	for _, o := range genesisSecret.Spec.Outputs {
		kind, err := classifyOutput(o)
		if err != nil {
			return nil, errors.WithStack(err)
		}

		switch kind {
		case "stdout":
			if err := g.writeItemsToStdout(items); err != nil {
				return nil, errors.WithStack(err)
			}
		case "kubernetesSecret":
			secret := corev1.Secret{
				TypeMeta: metav1.TypeMeta{
					Kind:       "Secret",
					APIVersion: "v1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: o.KubernetesSecret.Namespace,
					Name:      o.KubernetesSecret.Name,
				},
			}

			_, err := controllerutil.CreateOrUpdate(ctx, g.client, &secret, func() error {
				applySecretFields(&secret, o, items)
				// StringData は既存の data にマージされるだけなので、GenesisSecret から
				// 消したキーが Secret に残り続ける。data を丸ごと置き換えて、
				// Secret の内容を GenesisSecret の宣言と一致させる。
				secret.Data = secretDataFromItems(items)
				secret.StringData = nil
				return nil
			})
			if err != nil {
				return nil, errors.WithStack(err)
			}
		}
	}

	// state hash 用のオブジェクトを Build() と同一経路で生成して返す。
	objects, err = g.stateObjects(items, genesisSecret)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	return objects, nil
}

// applySecretFields は KubernetesSecret 出力の設定値を corev1.Secret に反映します。
// Apply (controllerutil 経由) と Build/stateObjects (Secret 構築) で共通利用し、
// 生成される Secret が一致することを保証します。
// 値は StringData に入れます。Apply はこの後で Data に移し替えて既存の data を
// 置き換えますが、Build / state hash は従来どおり StringData のままにして、
// 保存済みの state と hash が変わらないようにしています。
func applySecretFields(secret *corev1.Secret, o v1.GenesisSecretOutput, items map[string]string) {
	secret.SetLabels(o.KubernetesSecret.Labels)
	secret.SetAnnotations(o.KubernetesSecret.Annotations)
	secret.StringData = items
	if o.KubernetesSecret.Type == "" {
		secret.Type = corev1.SecretTypeOpaque
	} else {
		secret.Type = corev1.SecretType(o.KubernetesSecret.Type)
	}
}

// renderKubernetesSecretOutputs は全 outputs のうち kubernetesSecret 出力を
// multi-document YAML として render します。stdout 出力にはクラスタリソースが
// 対応しないためスキップされます。Build() と stateObjects() の双方がこの関数を
// 使うことで、state hash の整合性を保ちます。
func renderKubernetesSecretOutputs(genesisSecret v1.GenesisSecret, items map[string]string) (string, error) {
	docs := make([]string, 0, len(genesisSecret.Spec.Outputs))
	for _, o := range genesisSecret.Spec.Outputs {
		kind, err := classifyOutput(o)
		if err != nil {
			return "", errors.WithStack(err)
		}
		if kind != "kubernetesSecret" {
			continue
		}

		secret := newSecretForOutput(o, items)
		out, err := yaml.Marshal(secret)
		if err != nil {
			return "", errors.WithStack(err)
		}
		docs = append(docs, string(out))
	}
	return strings.Join(docs, "---\n"), nil
}

// stateObjects は Build() と完全に同一の経路で state hash 用の client.Object 群を返します。
// stdout 出力のみの場合は空を返します。
func (g *GenesisSecret) stateObjects(items map[string]string, genesisSecret v1.GenesisSecret) ([]client.Object, error) {
	out, err := renderKubernetesSecretOutputs(genesisSecret, items)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	if out == "" {
		// stdout 出力にはクラスタリソースが対応しないため state object も無し。
		return nil, nil
	}
	// getDefaultNamespace(genesissecret) は "" を返すため、namespace は補完しない。
	return manifest.ConvertManifestsToObjects([]byte(out), "")
}

// newSecretForOutput は KubernetesSecret 出力から corev1.Secret を構築します。
func newSecretForOutput(o v1.GenesisSecretOutput, items map[string]string) corev1.Secret {
	secret := corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: o.KubernetesSecret.Namespace,
			Name:      o.KubernetesSecret.Name,
		},
	}
	applySecretFields(&secret, o, items)
	return secret
}

// Destroy implements Manager.
func (g *GenesisSecret) Destroy(ctx context.Context, logger *slog.Logger, m v1.Manifest) (retErr error) {
	ctx, span := otel.Tracer(managerTracerName).Start(ctx, "GenesisSecret.Destroy",
		trace.WithAttributes(manifestSpanAttrs(m)...))
	defer func() {
		recordSpanError(span, retErr)
		span.End()
	}()

	genesisSecret, err := loadGenesisSecret(m.Path)
	if err != nil {
		return errors.WithStack(err)
	}

	// Destroy は Secret を削除するだけで秘匿情報の値を必要としないため、
	// provider からの Fetch は行わない (1Password 不達時でも destroy できる)。
	for _, o := range genesisSecret.Spec.Outputs {
		kind, err := classifyOutput(o)
		if err != nil {
			return errors.WithStack(err)
		}

		switch kind {
		case "stdout":
			// stdout 出力にはクラスタリソースが対応しないため Destroy では何もしない
			continue
		case "kubernetesSecret":
			secret := corev1.Secret{
				TypeMeta: metav1.TypeMeta{
					Kind:       "Secret",
					APIVersion: "v1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: o.KubernetesSecret.Namespace,
					Name:      o.KubernetesSecret.Name,
				},
			}

			if err := g.client.Delete(ctx, &secret); err != nil {
				if client.IgnoreNotFound(err) != nil {
					return errors.WithStack(err)
				}
			}
		}
	}

	return nil
}

var _ Manager = &GenesisSecret{}

// Build implements Manager.
func (g *GenesisSecret) Build(ctx context.Context, logger *slog.Logger, m v1.Manifest) (result string, retErr error) {
	ctx, span := otel.Tracer(managerTracerName).Start(ctx, "GenesisSecret.Build",
		trace.WithAttributes(manifestSpanAttrs(m)...))
	defer func() {
		recordSpanError(span, retErr)
		span.End()
	}()

	genesisSecret, err := loadGenesisSecret(m.Path)
	if err != nil {
		return "", errors.WithStack(err)
	}

	provider, err := g.resolveProvider(genesisSecret.Spec.Provider)
	if err != nil {
		return "", errors.WithStack(err)
	}

	items := map[string]string{}
	for _, s := range genesisSecret.Spec.Secrets {
		i, err := provider.Fetch(ctx, s)
		if err != nil {
			return "", errors.WithStack(err)
		}
		items = merge(items, i)
	}
	items = merge(items, genesisSecret.Spec.Static)

	if len(genesisSecret.Spec.Outputs) == 0 {
		return "", fmt.Errorf("no outputs defined")
	}

	// 全 kubernetesSecret outputs を render する。stdout 出力のみの場合は
	// 空文字を返し、state save 経路でも 0 entries となり state が書き込まれない。
	return renderKubernetesSecretOutputs(genesisSecret, items)
}

// loadGenesisSecret は path の GenesisSecret YAML を strict にパースします。
// 未知フィールド (typo や削除済みの outputs[].kubernetesSecret.context) を
// 黙って無視すると、効いたつもりの設定が反映されないためエラーにします。
func loadGenesisSecret(path string) (v1.GenesisSecret, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return v1.GenesisSecret{}, errors.WithStack(err)
	}

	genesisSecret := v1.GenesisSecret{}
	if err := yaml.UnmarshalStrict(data, &genesisSecret); err != nil {
		return v1.GenesisSecret{}, errors.Wrapf(err, "failed to parse GenesisSecret %s", path)
	}
	return genesisSecret, nil
}

// secretDataFromItems は items を corev1.Secret の Data 形式に変換します。
func secretDataFromItems(items map[string]string) map[string][]byte {
	data := make(map[string][]byte, len(items))
	for k, v := range items {
		data[k] = []byte(v)
	}
	return data
}

func merge(m1, m2 map[string]string) map[string]string {
	for k, v := range m2 {
		m1[k] = v
	}
	return m1
}
