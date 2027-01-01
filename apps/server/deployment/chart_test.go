// Package deployment 校验编排默认值与实际发布版本，渲染检查由部署质量门启用。
package deployment

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
)

func read(t *testing.T, p string) string {
	t.Helper()
	b, e := os.ReadFile("../../../" + p)
	if e != nil {
		t.Fatal(e)
	}
	return string(b)
}

func requireFields(t *testing.T, body string, fields ...string) {
	t.Helper()
	for _, field := range fields {
		if !strings.Contains(body, field) {
			t.Errorf("缺少配置 %s", field)
		}
	}
}

func TestDeploymentVersion(t *testing.T) {
	version := strings.TrimSpace(read(t, "VERSION"))
	var meta struct {
		Version    string `yaml:"version"`
		AppVersion string `yaml:"appVersion"`
	}
	if err := yaml.Unmarshal([]byte(read(t, "deploy/helm/Chart.yaml")), &meta); err != nil {
		t.Fatal(err)
	}
	if meta.Version != version || meta.AppVersion != version {
		t.Errorf("Chart 与应用版本应为 %s", version)
	}
	text := read(t, "deploy/k8s/jianartifact.yaml")
	requireFields(t, text, "ghcr.io/wcpe/jianartifact:"+version, "0.0.0.0:8080", "JIAN_ENABLED_FORMATS", "ReadWriteOnce", "Recreate", "startupProbe:", "/readyz", "/healthz", "mountPath: /tmp")
	for _, part := range strings.Split(text, "\n---\n") {
		if err := yaml.Unmarshal([]byte(part), new(map[string]any)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHelmDeployment(t *testing.T) {
	if os.Getenv("TEST_HELM") != "1" {
		t.Skip("通过 task gate:deployment 启用 Helm 渲染")
	}
	render := func(ok bool, args ...string) string {
		t.Helper()
		b, err := exec.Command("helm", append([]string{"template", "dev", "../../../deploy/helm"}, args...)...).CombinedOutput()
		if (err == nil) != ok {
			t.Fatalf("Helm 渲染结果异常 %v %s", err, b)
		}
		return string(b)
	}
	text := render(true)
	requireFields(t, text, "ghcr.io/wcpe/jianartifact:"+strings.TrimSpace(read(t, "VERSION")), "0.0.0.0:8080", "ReadWriteOnce", "Recreate", "/readyz", "/healthz", "mountPath: /tmp")
	opts := render(true, "--set", "image.tag=dev,tls.enabled=true,tls.secret-name=dev-cert,enabled-formats=raw,persistence.mountPath=/mnt/assets,persistence.existing-claim=data,existing-secret=creds")
	requireFields(t, opts, ":dev", "dev-cert", "JIAN_TLS_CERT", "JIAN_TLS_KEY", "JIAN_TLS_ADDR", "/mnt/assets", "claimName: data", "name: creds", "JIAN_ENABLED_FORMATS: \"raw\"")
	if strings.Contains(opts, "kind: Secret") || strings.Contains(opts, "kind: PersistentVolumeClaim") {
		t.Fatal("不应重建外部资源")
	}
	render(false, "--set", "replicaCount=2")
	render(false, "--set", "tls.enabled=true")
}
