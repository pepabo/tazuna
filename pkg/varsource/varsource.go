// Package varsource は helmfile vars と同じ `from: env|static|op|tfstate` 形式の
// 値参照 (v1.HelmFileVar) を解決します。helmfile vars と ORAS の auth
// (usernameFrom / passwordFrom) で同じ解決処理を共有するために切り出しています。
package varsource

import (
	"context"
	"os"

	"github.com/cockroachdb/errors"
	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/op"
	"github.com/pepabo/tazuna/pkg/tfstate"
)

// Resolver は v1.HelmFileVar を値に解決します。
// Op / TFStates は nil でもよく、その場合 `from: op` / `from: tfstate` の参照はエラーになります。
type Resolver struct {
	Op       op.Client
	TFStates tfstate.Lookuper
}

// IsSecretSource は from が秘匿値の参照元 (env / op / tfstate) かどうかを返します。
// static は tazuna.yaml に値を直書きするため秘匿値の参照元とはみなしません。
func IsSecretSource(from string) bool {
	switch from {
	case v1.HelmFileVarFromEnv, v1.HelmFileVarFromOp, v1.HelmFileVarFromTFState:
		return true
	default:
		return false
	}
}

// Resolve は name という名前の参照 v を解決した値を返します。
// static は string / []string / map[string]string、tfstate は tfstate 内の値をそのまま返します。
func (r Resolver) Resolve(ctx context.Context, name string, v v1.HelmFileVar) (any, error) {
	switch v.From {
	case "":
		return nil, errors.Errorf("helmfile var %s has no From field, supported From is 'env/static/op/tfstate'", name)
	case v1.HelmFileVarFromEnv:
		if v.Env == nil {
			return nil, errors.Errorf("helmfile var %s has From env but no env field", name)
		}
		env, ok := os.LookupEnv(*v.Env)
		if !ok {
			return nil, errors.Errorf("helmfile var %s has From env but environment variable %s is not set", name, *v.Env)
		}
		return env, nil
	case v1.HelmFileVarFromStatic:
		// 実行時の安全性のためのvalidation（通常は ValidateTazuna() で防がれる）
		count := 0
		if v.Static != nil {
			count++
		}
		if v.StaticSlice != nil {
			count++
		}
		if v.StaticMap != nil {
			count++
		}
		if count == 0 {
			return nil, errors.Errorf("helmfile var %s has From static but no static/staticSlice/staticMap field", name)
		}
		if count > 1 {
			return nil, errors.Errorf("helmfile var %s has From static but multiple static fields are set", name)
		}
		switch {
		case v.Static != nil:
			return *v.Static, nil
		case v.StaticSlice != nil:
			return v.StaticSlice, nil
		default:
			return v.StaticMap, nil
		}
	case v1.HelmFileVarFromOp:
		if r.Op == nil {
			return nil, errors.New("helmfile var has From op but OnePassword client is not set")
		}
		if v.Op == nil {
			return nil, errors.Errorf("helmfile var %s has From op but no op field", name)
		}
		if v.Op.Key == "" || v.Op.Vault == "" || v.Op.Item == "" || v.Op.Field == "" {
			return nil, errors.Errorf("helmfile var %s has From op but op field is not set properly", name)
		}
		item, err := r.Op.GetVaultItem(ctx, v.Op.Vault, v.Op.Item)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get vault item %s from %s", v.Op.Item, v.Op.Vault)
		}
		for _, field := range item.Fields {
			switch v.Op.Key {
			case v1.HelmFileVarOpKeyID:
				if field.ID == v.Op.Field {
					return field.Value, nil
				}
			case v1.HelmFileVarOpKeyLabel:
				if field.Label == v.Op.Field {
					return field.Value, nil
				}
			}
		}
		return nil, errors.Errorf("helmfile var %s has From op but op field %s not found in item %s", name, v.Op.Field, v.Op.Item)
	case v1.HelmFileVarFromTFState:
		if v.TFState == nil || v.TFState.Source == "" || v.TFState.Address == "" {
			return nil, errors.Errorf("helmfile var %s has From tfstate but tfstate.source / tfstate.address is not set", name)
		}
		if r.TFStates == nil {
			return nil, errors.Errorf("helmfile var %s has From tfstate but tfstate resolver is not set", name)
		}
		val, err := r.TFStates.Lookup(ctx, v.TFState.Source, v.TFState.Address)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to resolve helmfile var %s from tfstate", name)
		}
		if val == nil {
			return nil, errors.Errorf("helmfile var %s: tfstate value %q in source %q is null", name, v.TFState.Address, v.TFState.Source)
		}
		return val, nil
	default:
		// typo等の未知のFromを黙って無視するとvarが欠落し、テンプレート側で
		// 原因の分かりにくい未定義キーエラーになるため、ここで明示的にエラーにする
		return nil, errors.Errorf("helmfile var %s has unsupported From field: %s, supported From is 'env/static/op/tfstate'", name, v.From)
	}
}

// ResolveSecret は資格情報などの秘匿値の参照 v を文字列に解決します。
// 値を tazuna.yaml に直書きすることになる `from: static` は拒否し、
// 解決結果が文字列でない (tfstate の object / list など) 場合もエラーにします。
// エラーメッセージに解決した値は含めません。
func (r Resolver) ResolveSecret(ctx context.Context, name string, v v1.HelmFileVar) (string, error) {
	if !IsSecretSource(v.From) {
		return "", errors.Errorf("%s must use from: env, op or tfstate (got %q)", name, v.From)
	}
	val, err := r.Resolve(ctx, name, v)
	if err != nil {
		return "", err
	}
	s, ok := val.(string)
	if !ok {
		return "", errors.Errorf("%s must resolve to a string, got %T", name, val)
	}
	return s, nil
}
