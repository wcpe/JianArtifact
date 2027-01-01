package acceptance

import (
	"bytes"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const repos = api + "/repositories"

func TestSmoke(t *testing.T) {
	if *checksums != "" {
		if *external || *binary == "" {
			t.Fatal("发布校验需要独立的 -binary")
		}
		exe, err := filepath.Abs(*binary)
		if err != nil {
			t.Fatal(err)
		}
		if err = verifyReleaseAsset(exe, *checksums); err != nil {
			t.Fatal(err)
		}
		t.Logf("已核验 %s，原生平台 %s/%s", filepath.Base(exe), runtime.GOOS, runtime.GOARCH)
		if err = exec.CommandContext(t.Context(), exe, "help").Run(); err != nil {
			t.Fatal(err)
		}
	}
	if *binary == "" && !*external {
		t.Skip("通过 task smoke 验证真实二进制")
	}
	var c client
	if *external {
		if *binary != "" {
			t.Fatal("启动二进制和指定实例不能同时使用")
		}
		base := os.Getenv("SMOKE_BASE")
		if base == "" {
			base = "http://127.0.0.1:8099"
		}
		c = newClient(t, base)
	} else {
		c = start(t, *binary)
	}
	c.publicChecks(t)
	c.initialized(t, false, 0)
	admin := object{"username": "root", "password": rand.Text() + "!7a"}
	bootstrap := decode[loginResult](t, c.call(t, "POST", api+"/auth/bootstrap", "", admin, 201))
	if bootstrap.Token == "" || bootstrap.User.ID <= 0 || bootstrap.User.Role != "admin" {
		t.Fatal("首次自举缺少管理员身份或会话")
	}
	c.call(t, "POST", api+"/auth/bootstrap", "", admin, 409)
	c.initialized(t, true, 1)
	c.call(t, "GET", api+"/users", "", nil, 401)
	c.call(t, "POST", api+"/auth/login", "", object{"username": "root", "password": rand.Text()}, 401)
	session := c.login(t, "root", admin["password"].(string), "")
	// 登录会话仅访问管理接口，原生协议使用签发的 API Token。
	t.Run("用户与权限", func(t *testing.T) { c.users(t, session, bootstrap.User.ID) })
	plain := decode[struct{ Token string }](t, c.call(t, "POST", api+"/tokens", session, object{"name": "ci"}, 201)).Token
	if !strings.HasPrefix(plain, "jat_") {
		t.Fatal("API Token 格式不符")
	}
	if bytes.Contains(c.get(t, api+"/tokens", session), []byte(plain)) {
		t.Fatal("令牌列表回显了明文")
	}
	t.Run("Raw", func(t *testing.T) { c.raw(t, session, plain) })
	t.Run("Maven", func(t *testing.T) { c.maven(t, session, plain) })
	t.Run("npm", func(t *testing.T) { c.npm(t, session, plain) })
	for _, cmd := range []string{"mvn", "npm"} {
		if _, err := exec.LookPath(cmd); err == nil {
			t.Logf("检测到原生客户端 %s，可对 %s 单独执行客户端验收", cmd, c.base)
		} else {
			t.Logf("未检测到原生客户端 %s", cmd)
		}
	}
	t.Run("部署抽查", func(t *testing.T) { c.adminChecks(t, session) })
	c.call(t, "POST", api+"/auth/logout", session, nil, 200, 204)
	c.call(t, "GET", api+"/users", session, nil, 401)
}

func (c client) initialized(t *testing.T, initialized bool, count int) {
	t.Helper()
	state := decode[struct {
		Initialized *bool
		UserCount   *int
	}](t, c.get(t, api+"/status", ""))
	if state.Initialized == nil || *state.Initialized != initialized || state.UserCount == nil || *state.UserCount != count {
		t.Fatalf("实例状态不符合预期，要求 initialized=%t、用户数=%d", initialized, count)
	}
}

func (c client) hosted(t *testing.T, session, name, format, visibility string) {
	t.Helper()
	c.call(t, "POST", repos, session, object{"name": name, "type": "hosted", "format": format, "visibility": visibility}, 201)
}

func (c client) users(t *testing.T, session string, adminID int64) {
	if decode[struct{ Total int }](t, c.get(t, api+"/users", session)).Total < 1 {
		t.Fatal("管理员用户列表为空")
	}
	password := rand.Text() + "!7a"
	b := c.call(t, "POST", api+"/users", session, object{"username": "alice", "role": "user", "password": password}, 201)
	u := decode[struct {
		ID   int64
		Role string
	}](t, b)
	if u.ID <= 0 || u.Role != "user" || bytes.Contains(bytes.ToLower(b), []byte("password")) || bytes.Contains(bytes.ToLower(b), []byte("argon2")) {
		t.Fatal("用户身份异常或响应包含口令材料")
	}
	alice := c.login(t, "alice", password, "")
	c.call(t, "GET", api+"/users", alice, nil, 403)
	change := func(id int64) string { return fmt.Sprintf("%s/users/%d/password", api, id) }
	newPassword := rand.Text() + "!9b"
	c.call(t, "POST", change(adminID), alice, object{"password": newPassword}, 403)
	c.call(t, "POST", change(u.ID), alice, object{"password": newPassword}, 200, 204)
	alice = c.login(t, "alice", newPassword, "")
	c.hosted(t, session, "maven-releases", "maven", "private")
	verify := func(want int) {
		view := decode[struct{ Total *int }](t, c.get(t, repos, alice))
		if view.Total == nil || *view.Total != want {
			t.Fatalf("应能看到 %d 个仓库", want)
		}
	}
	verify(0)
	const acl = repos + "/maven-releases/acl"
	c.call(t, "PUT", acl, session, object{"items": []object{{"subjectId": u.ID, "action": "read"}}}, 200, 204)
	verify(1)
	c.call(t, "GET", acl, alice, nil, 403)
	if decode[struct{ Format string }](t, c.get(t, repos+"/maven-releases/usage", alice)).Format != "maven" {
		t.Fatal("缺少 Maven 成员使用说明")
	}
}

func (c client) roundtrip(t *testing.T, path, write, read string, p payload) {
	t.Helper()
	c.call(t, "PUT", path, write, p, 201)
	if got := c.get(t, path, read); string(got) != p.data {
		t.Fatalf("制品内容不同 %s", path)
	}
}

func (c client) raw(t *testing.T, session, token string) {
	c.hosted(t, session, "raw-hosted", "raw", "private")
	const root = "/repository/raw-hosted/"
	c.roundtrip(t, root+"dir/app.txt", token, token, payload{"raw hosted smoke payload", "text/plain"})
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("token:"+token))
	c.roundtrip(t, root+"dir/via-basic.bin", basic, basic, payload{"basic auth payload", "application/octet-stream"})
	c.call(t, "GET", root+"dir/app.txt", "", nil, 401)
	c.call(t, "GET", root+"missing/none", token, nil, 404)
	c.hosted(t, session, "raw-public", "raw", "public")
	c.roundtrip(t, "/repository/raw-public/hello.txt", token, "", payload{"public payload", "text/plain"})
	const pub = repos + "/raw-public/"
	list := decode[struct{ Items []struct{ Path string } }](t, c.get(t, pub+"assets", session))
	if len(list.Items) != 1 || list.Items[0].Path != "hello.txt" {
		t.Error("文件列表与实际上传不符")
	}
	if n := decode[struct{ Total *int }](t, c.get(t, pub+"assets?prefix=none/", session)).Total; n == nil || *n != 0 {
		t.Error("空前缀筛选结果错误")
	}
	u := decode[struct {
		Format   string
		Snippets []json.RawMessage
	}](t, c.get(t, pub+"usage", session))
	if u.Format != "raw" || len(u.Snippets) == 0 {
		t.Error("缺少 Raw 使用片段")
	}
	c.get(t, pub+"usage", "")
	c.call(t, "GET", repos+"/ghost-none/usage", session, nil, 404)
}

func (c client) maven(t *testing.T, session, token string) {
	c.hosted(t, session, "mvn-hosted", "maven", "public")
	const path = "/repository/mvn-hosted/com/example/app/1.0.0/app-1.0.0"
	const pom = "<project><modelVersion>4.0.0</modelVersion><groupId>com.example</groupId><artifactId>app</artifactId><version>1.0.0</version></project>"
	const jar = "PK-fake-jar-bytes-0.3.0"
	c.roundtrip(t, path+".pom", token, "", payload{pom, "application/xml"})
	c.roundtrip(t, path+".jar", token, "", payload{jar, "application/java-archive"})
	if got := strings.TrimSpace(string(c.get(t, path+".jar.sha1", ""))); got != fmt.Sprintf("%x", sha1.Sum([]byte(jar))) {
		t.Fatal("Maven SHA-1 与实际内容不符")
	}
}

func (c client) npm(t *testing.T, session, token string) {
	c.hosted(t, session, "npm-hosted", "npm", "public")
	const pkg = "demo-pkg"
	const file = pkg + "-1.0.0.tgz"
	const path = "/npm/npm-hosted/" + pkg
	const archive = path + "/-/" + file
	const tar = "npm-fake-tarball-0.3.0"
	doc := object{"_id": pkg, "name": pkg, "dist-tags": object{"latest": "1.0.0"},
		"versions":     object{"1.0.0": object{"name": pkg, "version": "1.0.0", "dist": object{"tarball": "https://example.invalid/" + file}}},
		"_attachments": object{file: object{"content_type": "application/octet-stream", "data": base64.StdEncoding.EncodeToString([]byte(tar)), "length": len(tar)}}}
	c.call(t, "PUT", path, token, doc, 200, 201)
	type packument struct {
		Tags     map[string]string `json:"dist-tags"`
		Versions map[string]struct{ Dist struct{ Tarball string } }
	}
	p := decode[packument](t, c.get(t, path, ""))
	if p.Tags["latest"] != "1.0.0" || p.Versions["1.0.0"].Dist.Tarball != c.base+archive {
		t.Error("npm latest 或 tarball 地址重写不符")
	}
	if string(c.get(t, archive, "")) != tar {
		t.Error("npm 包内容不符")
	}
	if !*proxy {
		return
	}
	c.call(t, "POST", repos, session, object{"name": "npm-proxy", "type": "proxy", "visibility": "public", "format": "npm", "remoteUrl": "https://registry.npmjs.org"}, 201)
	if decode[struct{ Name string }](t, c.get(t, "/npm/npm-proxy/left-pad", "")).Name != "left-pad" {
		t.Error("npm 回源响应错误")
	}
	c.call(t, "POST", repos, session, object{"name": "npm-group", "type": "group", "visibility": "public", "format": "npm", "members": []string{"npm-hosted", "npm-proxy"}}, 201)
	if decode[packument](t, c.get(t, "/npm/npm-group/"+pkg, "")).Tags["latest"] != "1.0.0" {
		t.Error("npm group 未命中本地成员")
	}
}
