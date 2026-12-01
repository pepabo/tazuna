//go:build integration

package runner_test

import (
	"k8s.io/apimachinery/pkg/api/meta/testrestmapper"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// newFakeClientBuilder は組み込み型のスコープと preferred version を知っている
// RESTMapper 付きの fake client builder を返す。
//
// fake.NewClientBuilder() の既定の RESTMapper は空で、どの GroupKind も NoMatch になる。
// state key の生成や prune / drift / status での取得は RESTMapper でスコープと
// version を解決するため、実クラスタ (client.New の DynamicRESTMapper) に近い mapper を与える。
func newFakeClientBuilder() *fake.ClientBuilder {
	return fake.NewClientBuilder().
		WithRESTMapper(testrestmapper.TestOnlyStaticRESTMapper(clientgoscheme.Scheme))
}
