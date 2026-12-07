package v1

// ORASDelegateType はORAS managerが委譲する先のmanager種別を表します
type ORASDelegateType string

const (
	// ORASDelegateTypeHelmfile はhelmfile managerに委譲します
	ORASDelegateTypeHelmfile ORASDelegateType = "helmfile"
	// ORASDelegateTypeKustomize はkustomize managerに委譲します
	ORASDelegateTypeKustomize ORASDelegateType = "kustomize"
)

// ManifestORAS はOCI registry (ORAS) からpullするmanifestの設定を表します。
type ManifestORAS struct {
	// Reference はOCI artifactのreferenceを指定します。
	// tag形式 (`ghcr.io/example/foo:v1.0.0`) と digest形式
	// (`ghcr.io/example/foo@sha256:...`) の両方を受け付けます。
	Reference string `json:"reference"`
	// Target はartifact展開後のルートからの相対サブパスを指定します。
	// 省略時はrootを指します。
	Target string `json:"target,omitempty"`
	// PlainHTTP はregistryへの接続にHTTP (非TLS) を使うかどうかを指定します。
	PlainHTTP bool `json:"plainHTTP,omitempty"`
	// InsecureSkipVerify はregistry接続時のTLS証明書検証をスキップします。
	InsecureSkipVerify bool `json:"insecureSkipVerify,omitempty"`
	// Auth はregistryの認証情報をoverrideします。省略時は docker config.json を使用します。
	Auth *ORASAuth `json:"auth,omitempty"`
	// Delegate はpull後の委譲先managerの設定を指定します。
	Delegate ORASDelegate `json:"delegate"`
}

// ORASAuth はORAS pull時の認証情報のoverrideを表します。
//
// 資格情報をリポジトリに平文で書かないよう、password は PasswordFrom で
// helmfile vars と同じ形式 (`from: env|op|tfstate`) の参照として指定します。
type ORASAuth struct {
	// Username は registry のユーザ名を平文で指定します。UsernameFrom と同時には指定できません。
	Username string `json:"username,omitempty"`
	// UsernameFrom は registry のユーザ名を env / op / tfstate から取得します。
	UsernameFrom *HelmFileVar `json:"usernameFrom,omitempty"`
	// Password は平文のパスワードです。資格情報がリポジトリに載るため指定すると
	// validation エラーになります。PasswordFrom を使ってください。
	Password string `json:"password,omitempty"`
	// PasswordFrom は registry のパスワード (token) を env / op / tfstate から取得します。
	PasswordFrom *HelmFileVar `json:"passwordFrom,omitempty"`
}

// ORASDelegate はORAS managerが委譲する先のmanager設定を表します。
type ORASDelegate struct {
	// Type は委譲先managerの種別 (helmfile / kustomize) を指定します。
	Type ORASDelegateType `json:"type"`
	// Helmfile は Type が helmfile の場合に委譲先に渡す設定です。
	Helmfile *ManifestHelmfile `json:"helmfile,omitempty"`
	// Kustomize は Type が kustomize の場合に委譲先に渡す設定です。
	Kustomize *ManifestKustomize `json:"kustomize,omitempty"`
}
