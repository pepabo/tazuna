package manager

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDiscoveryCacheDir(t *testing.T) {
	root := filepath.Join("/cache", "tazuna")
	tests := []struct {
		name string
		host string
		want string
	}{
		{name: "https with port", host: "https://10.0.0.1:6443", want: "10.0.0.1_6443"},
		{name: "http", host: "http://localhost:8080", want: "localhost_8080"},
		{name: "proxy path is flattened", host: "https://rancher.example.com/k8s/clusters/c-abc", want: "rancher.example.com_k8s_clusters_c-abc"},
		{name: "parent dir is not escaped", host: "https://../..", want: ".._.."},
		{name: "dots only", host: "..", want: "_.."},
		{name: "empty", host: "", want: "_"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := discoveryCacheDir(root, tt.host)
			assert.Equal(t, filepath.Join(root, "discovery", tt.want), got)
			// root/discovery の直下に収まる。
			assert.Equal(t, filepath.Join(root, "discovery"), filepath.Dir(got))
		})
	}
}
