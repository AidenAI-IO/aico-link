package ota

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestGatewayFirmwareRequests(t *testing.T) {
	env := newUpdaterTestEnv(t)
	env.version = "dev-v1.0.0"
	env.config.Channel = "dev"
	env.config.GitHubToken = "device-token"
	images := map[string][]byte{"boot_a.img": []byte("a"), "boot_b.img": []byte("b"), "rootfs.img": []byte("new-root")}
	archives := map[string][]byte{}
	for name, data := range images {
		archives[name+".tar.gz"] = testTarGzImage(t, name, data)
	}
	manifest := env.signedManifest(images, func(m *Manifest) {
		m.Channel = "dev"
		for _, a := range []*ManifestAsset{m.Parts[0].AssetA, m.Parts[0].AssetB, m.Parts[1].Asset} {
			name := a.Name + ".tar.gz"
			*a = *testCompressedManifestAsset(name, archives[name], images[a.Name])
			a.URL = "https://github.com/AidenAI-IO/aico-link/releases/download/" + env.version + "/" + name
		}
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("device credential sent to gateway")
		}
		if r.URL.Path == "/v1/firmware/dev/manifest.json" {
			w.Write(manifest)
			return
		}
		if data, ok := archives[strings.TrimPrefix(r.URL.Path, "/v1/firmware/dev-v1.0.0/")]; ok {
			w.Write(data)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	env.config.GatewayURL = server.URL
	if result, err := env.updater().CheckOnce(context.Background()); err != nil || !result.Updated {
		t.Fatalf("update=%+v err=%v", result, err)
	}
	assertFileContent(t, filepath.Join(env.blockDir, "rootfs_b"), "new-root")
}

func TestIsGitHubURL(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want bool
	}{
		{"github.com", "https://github.com/owner/repo", true},
		{"api.github.com", "https://api.github.com/repos/owner/repo", true},
		{"raw.githubusercontent.com", "https://raw.githubusercontent.com/owner/repo/main/file", true},
		{"objects.githubusercontent.com", "https://objects.githubusercontent.com/asset/file", true},
		{"non-GitHub", "https://example.com/file", false},
		{"HTTP github", "http://github.com/repo", false}, // Only HTTPS
		{"case insensitive", "HTTPS://GITHUB.COM/repo", true},
		{"gitlab", "https://gitlab.com/owner/repo", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isGitHubURL(tt.url)
			if got != tt.want {
				t.Errorf("isGitHubURL(%q) = %v, want %v", tt.url, got, tt.want)
			}
		})
	}
}
