package kubecontext

import (
	"os"
	"os/user"
	"path/filepath"

	"github.com/cockroachdb/errors"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// LoadConfig はクラスタへ接続する rest.Config と、その接続先を表す Target を
// 同じ設定の読み込みから作ります。
//
// 優先順位は controller-runtime の ctrl.GetConfig と同じです。
//  1. 環境変数 KUBECONFIG が未設定で、in-cluster config (ServiceAccount) が使えれば
//     それを使います。Target.InCluster が true になり、ContextName は空です。
//  2. それ以外は clientcmd の既定のルール (KUBECONFIG、なければ ~/.kube/config) で
//     kubeconfig を 1 度だけ読み、その current-context から rest.Config を作ります。
//     HOME が未設定なら、OS のユーザー情報のホームディレクトリも探します。
//
// ctrl.GetConfig が見る --kubeconfig フラグは、tazuna の cobra コマンドに go の
// flag を繋いでいないので、もともと効いていません。そのため扱いません。
//
// context_matches の判定に使うコンテキスト名を、接続に使う rest.Config と同じ
// 読み込みから取ることで、検証したコンテキストと実際の接続先がずれないようにします。
func LoadConfig() (*rest.Config, Target, error) {
	return loadConfig(rest.InClusterConfig)
}

func loadConfig(inClusterConfig func() (*rest.Config, error)) (*rest.Config, Target, error) {
	if os.Getenv(clientcmd.RecommendedConfigPathEnvVar) == "" {
		if cfg, err := inClusterConfig(); err == nil {
			setDefaultQPS(cfg)
			return cfg, Target{InCluster: true, Server: cfg.Host}, nil
		}
	}

	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if _, ok := os.LookupEnv("HOME"); !ok {
		u, err := user.Current()
		if err != nil {
			return nil, Target{}, errors.Wrap(err, "could not get current user")
		}
		rules.Precedence = append(rules.Precedence, filepath.Join(u.HomeDir, clientcmd.RecommendedHomeDir, clientcmd.RecommendedFileName))
	}

	raw, err := rules.Load()
	if err != nil {
		return nil, Target{}, errors.Wrap(err, "failed to load kubeconfig")
	}
	cfg, err := clientcmd.NewNonInteractiveClientConfig(*raw, raw.CurrentContext, &clientcmd.ConfigOverrides{}, rules).ClientConfig()
	if err != nil {
		return nil, Target{}, errors.Wrap(err, "failed to build client config from kubeconfig")
	}
	setDefaultQPS(cfg)
	return cfg, Target{ContextName: raw.CurrentContext, Server: cfg.Host}, nil
}

// setDefaultQPS は controller-runtime の ctrl.GetConfig と同じく、QPS が未設定なら
// クライアント側のレート制限を無効にします (API Priority and Fairness に任せる)。
func setDefaultQPS(cfg *rest.Config) {
	if cfg.QPS == 0.0 {
		cfg.QPS = -1
	}
}
