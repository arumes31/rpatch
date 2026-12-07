package containers

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestRegistryAuth(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", dir)
	if registryAuth("nginx:1") != "" {
		t.Fatal("auth without a config file")
	}
	cfg := `{"auths":{
		"https://index.docker.io/v1/":{"auth":"` + base64.StdEncoding.EncodeToString([]byte("hubuser:hub:pass")) + `"},
		"ghcr.io":{"auth":"` + base64.StdEncoding.EncodeToString([]byte("gh:token")) + `"},
		"helper.example":{}}}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	for ref, want := range map[string]string{
		"nginx:1":                  "hubuser/hub:pass", // the password may contain a colon
		"library/nginx":            "hubuser/hub:pass",
		"ghcr.io/owner/app:latest": "gh/token",
		"registry.example:5000/a":  "",
		"REGISTRY/team/app":        "", // an uppercase first part is a host, not Docker Hub
		"helper.example/a":         "", // a credential helper entry holds no login
	} {
		got := ""
		if h := registryAuth(ref); h != "" {
			raw, err := base64.URLEncoding.DecodeString(h)
			var login map[string]string
			if err != nil || json.Unmarshal(raw, &login) != nil {
				t.Fatalf("%s: header %q", ref, h)
			}
			got = login["username"] + "/" + login["password"]
		}
		if got != want {
			t.Errorf("%s: %q want %q", ref, got, want)
		}
	}
}
