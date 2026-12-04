package kubecontext

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/cockroachdb/errors"
	v1 "github.com/pepabo/tazuna/api/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// clusterUIDNamespace は cluster_uid の照合に使う Namespace です。kube-system は
// どのクラスタにも存在し、クラスタを作り直さない限り UID が変わりません。
const clusterUIDNamespace = "kube-system"

// Target はクライアントが実際に接続する先を表します。クライアントを組み立てたのと
// 同じ設定の読み込みから作る必要があります (kubeconfig を読み直すと、検証した
// コンテキストと接続先がずれうるため)。
type Target struct {
	// ContextName は kubeconfig の current-context 名です。InCluster のときは空です。
	ContextName string
	// InCluster は in-cluster config (ServiceAccount) で接続することを表します。
	InCluster bool
	// Server は接続先の API サーバ URL (rest.Config.Host) です。
	Server string
}

// Guard は接続先クラスタを限定する設定です。いずれも空なら何も検証しません。
type Guard struct {
	ContextMatches   []string
	ContextMatchMode v1.ContextMatchMode
	ServerMatches    []string
	ClusterUID       string
}

// Enabled は検証する項目が 1 つでもあるかを返します。
func (g Guard) Enabled() bool {
	return len(g.ContextMatches) > 0 || len(g.ServerMatches) > 0 || g.ClusterUID != ""
}

// Validate は target が guard の条件をすべて満たすかを検証します。
//
//   - context_matches: target.ContextName を評価します。in-cluster config には
//     コンテキスト名が無いため、指定されていればエラーにします。
//   - server_matches: target.Server がいずれかのパターンに完全一致するかを見ます。
//   - cluster_uid: reader で kube-system Namespace を取得し、metadata.uid と比べます。
//     取得に失敗した場合もエラーにします (照合できないまま進めない)。
//
// ローカルで完結する検証を先に行い、API サーバへの問い合わせは最後に行います。
func Validate(ctx context.Context, guard Guard, target Target, reader client.Reader) error {
	if len(guard.ContextMatches) > 0 {
		if target.InCluster {
			return errors.New("context_matches is set, but the client uses the in-cluster config, which has no context name; " +
				"use server_matches or cluster_uid to pin the target cluster instead")
		}
		if err := matchContext(target.ContextName, guard.ContextMatches, guard.ContextMatchMode); err != nil {
			return err
		}
	}

	if len(guard.ServerMatches) > 0 {
		if err := matchServer(target.Server, guard.ServerMatches); err != nil {
			return err
		}
	}

	if guard.ClusterUID != "" {
		if err := matchClusterUID(ctx, reader, guard.ClusterUID); err != nil {
			return err
		}
	}
	return nil
}

func matchServer(server string, patterns []string) error {
	for _, pattern := range patterns {
		matched, err := matchFull(pattern, server)
		if err != nil {
			return errors.Errorf("failed to match server_matches pattern %q: %s", pattern, err)
		}
		if matched {
			return nil
		}
	}
	return errors.Errorf("API server %q does not match any of server_matches patterns [%s]",
		server, joinPatterns(patterns))
}

func matchClusterUID(ctx context.Context, reader client.Reader, want string) error {
	if reader == nil {
		return errors.New("cluster_uid is set, but no cluster client is available")
	}
	ns := &corev1.Namespace{}
	if err := reader.Get(ctx, client.ObjectKey{Name: clusterUIDNamespace}, ns); err != nil {
		return errors.Wrapf(err, "failed to get namespace %s to verify cluster_uid", clusterUIDNamespace)
	}
	if got := string(ns.UID); got != want {
		return errors.Errorf("cluster UID %q (uid of namespace %s) does not match cluster_uid %q; "+
			"check the target cluster with `kubectl get namespace %s -o jsonpath='{.metadata.uid}'`",
			got, clusterUIDNamespace, want, clusterUIDNamespace)
	}
	return nil
}

func matchContext(currentContext string, patterns []string, mode v1.ContextMatchMode) error {
	if mode == "" {
		mode = v1.ContextMatchModeOR
	}

	switch mode {
	case v1.ContextMatchModeOR:
		for _, pattern := range patterns {
			matched, err := matchContextPattern(pattern, currentContext)
			if err != nil {
				return err
			}
			if matched {
				return nil
			}
		}
		return errors.Errorf("current context %q does not match any of context_matches patterns [%s]",
			currentContext, joinPatterns(patterns))
	case v1.ContextMatchModeAND:
		var unmatched []string
		for _, pattern := range patterns {
			matched, err := matchContextPattern(pattern, currentContext)
			if err != nil {
				return err
			}
			if !matched {
				unmatched = append(unmatched, pattern)
			}
		}
		if len(unmatched) > 0 {
			return errors.Errorf("current context %q does not match context_matches patterns [%s]",
				currentContext, joinPatterns(unmatched))
		}
		return nil
	default:
		return errors.Errorf("unsupported context_match_mode: %s", mode)
	}
}

// matchContextPattern はコンテキスト名がパターンに完全一致するかを返す。
// regexp.MatchString は部分一致のため、"prod" が "preprod-cluster" にも
// マッチしてしまう。安全ガードの意図に対しマッチ範囲が広すぎるので、
// パターンを ^(?:...)$ で包んで完全一致とする。
func matchContextPattern(pattern, currentContext string) (bool, error) {
	matched, err := matchFull(pattern, currentContext)
	if err != nil {
		return false, errors.Errorf("failed to match context_matches pattern %q: %s", pattern, err)
	}
	return matched, nil
}

// matchFull は s が pattern に完全一致するかを返します。
func matchFull(pattern, s string) (bool, error) {
	return regexp.MatchString("^(?:"+pattern+")$", s)
}

func joinPatterns(patterns []string) string {
	quoted := make([]string, len(patterns))
	for i, p := range patterns {
		quoted[i] = fmt.Sprintf("%q", p)
	}
	return strings.Join(quoted, ", ")
}
