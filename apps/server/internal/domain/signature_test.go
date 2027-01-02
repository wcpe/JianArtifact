package domain_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"github.com/wcpe/jianartifact/apps/server/internal/guard"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSignatureDeniesUnknown(t *testing.T) {
	svc, repos := newAssetService(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("unsigned")) }))
	defer srv.Close()
	if _, e := repos.Create("signed", "raw", "proxy", "private", proxyConfigJSON(t, srv.URL)); e != nil {
		t.Fatal(e)
	}
	if err := svc.SetSupplyPolicy(guard.Policy{Cosign: "absent", Signatures: []guard.Signature{{Repository: "signed", Directory: t.TempDir(), PublicKey: "missing"}}}, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if _, f, e := svc.Resolve(context.Background(), "signed", "a.bin"); e == nil || f != nil {
		t.Fatal("放行未验签内容")
	}
	if err := svc.SetSupplyPolicy(guard.Policy{}, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if _, f, e := svc.Get("signed", "a.bin"); e == nil || f != nil {
		t.Fatal("拒绝后缓存仍存在")
	}
}
func TestCosignInterop(t *testing.T) {
	bin := os.Getenv("TEST_COSIGN_BIN")
	if bin == "" {
		t.Skip("需要指定本机 cosign v3 绝对路径")
	}
	if !filepath.IsAbs(bin) {
		t.Fatal("仅允许绝对路径")
	}
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	password := rand.Text()
	run := func(args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Dir = root
		cmd.Env = []string{"HOME=" + root, "TMPDIR=" + root, "TEMP=" + root, "TMP=" + root, "COSIGN_PASSWORD=" + password}
		out, e := cmd.Output()
		if e != nil {
			t.Fatalf("离线签名夹具 %s 失败：%v", args[0], e)
		}
		return out
	}
	write := func(name string, b []byte) {
		t.Helper()
		if e := os.WriteFile(filepath.Join(root, name), b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	data := []byte("offline artifact")
	image := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:%x","size":%d},"layers":[]}`, sha256.Sum256(data), len(data)))
	run("generate-key-pair")
	run("generate-key-pair", "--output-key-prefix", "wrong")
	write("offline.json", []byte(`{"mediaType":"application/vnd.dev.sigstore.signingconfig.v0.2+json"}`))
	write("blob", data)
	write("other", []byte("different"))
	write("claims", run("generate", fmt.Sprintf("example.org/project/demo@sha256:%x", sha256.Sum256(image))))
	for name, bundle := range map[string]string{"blob": "blob.json", "other": "other.json", "claims": "image.json"} {
		run("sign-blob", "--key", "cosign.key", "--signing-config", "offline.json", "--yes", "--bundle", bundle, name)
	}
	imageHash := fmt.Sprintf("%x", sha256.Sum256(image))
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/manifests/") {
			_, _ = w.Write(image)
		} else {
			_, _ = w.Write(data)
		}
	}))
	defer srv.Close()
	svc, repos := newAssetService(t)
	id, err := repos.Create("signed", "raw", "proxy", "private", proxyConfigJSON(t, srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	p := guard.Policy{Cosign: bin, Signatures: []guard.Signature{{Repository: "signed", Directory: root, PublicKey: filepath.Join(root, "cosign.pub")}}}
	if err := svc.SetSupplyPolicy(p, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	prefix := guard.EvidenceName("signed", "artifact.bin", digest)
	copyFile := func(a, b string) {
		bts, e := os.ReadFile(filepath.Join(root, a))
		if e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(filepath.Join(root, b), bts, 0600); e != nil {
			t.Fatal(e)
		}
	}
	copyFile("blob.json", prefix+".sigstore.json")
	for range 2 {
		_, rc, e := svc.Resolve(context.Background(), "signed", "artifact.bin")
		if e != nil {
			t.Fatal(id, e)
		}
		if string(readClose(t, rc)) != string(data) {
			t.Fatal("制品内容不符")
		}
	}
	copyFile("other.json", prefix+".sigstore.json")
	if _, rc, e := svc.Resolve(context.Background(), "signed", "artifact.bin"); e == nil || rc != nil {
		t.Fatal("缓存未复核")
	}
	copyFile("blob.json", prefix+".sigstore.json")
	p.Signatures[0].PublicKey = filepath.Join(root, "wrong.pub")
	if err := svc.SetSupplyPolicy(p, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if _, rc, e := svc.Resolve(context.Background(), "signed", "artifact.bin"); e == nil || rc != nil {
		t.Fatal("错误公钥被接受")
	}
	if _, e := repos.Create("images", "docker", "proxy", "private", proxyConfigJSON(t, srv.URL)); e != nil {
		t.Fatal(e)
	}
	p.Signatures[0] = guard.Signature{Repository: "images", PublicKey: filepath.Join(root, "cosign.pub"), Directory: root, Registry: "example.org"}
	if err := svc.SetSupplyPolicy(p, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	mp := "v2/project/demo/manifests/v1"
	prefix = guard.EvidenceName("images", mp, imageHash)
	copyFile("image.json", prefix+".sigstore.json")
	copyFile("claims", prefix+".payload")
	_, rc, e := svc.ResolveOCIProxy(context.Background(), "images", mp, "repository:project/demo:pull", "")
	if e != nil {
		t.Fatal(e)
	}
	if string(readClose(t, rc)) != string(image) {
		t.Fatal()
	}
	_, rc, e = svc.ResolveOCIProxy(context.Background(), "images", "v2/project/demo/blobs/sha256:"+digest, "repository:project/demo:pull", "sha256:"+digest)
	if e != nil {
		t.Fatal(e)
	}
	if string(readClose(t, rc)) != string(data) {
		t.Fatal()
	}
	p.Signatures[0].Registry = "other.example.org"
	if err := svc.SetSupplyPolicy(p, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if _, rc, e = svc.ResolveOCIProxy(context.Background(), "images", mp, "repository:project/demo:pull", ""); e == nil || rc != nil {
		t.Fatal("跨镜像绑定")
	}
	if strings.Contains(prefix, "/") {
		t.Fatal("证据路径非法")
	}
}
