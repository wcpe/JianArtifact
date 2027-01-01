// Package mirror 按已锁定的相对路径和摘要构建可离线携带的制品包。
package mirror

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode"
)

const lockName = "mirror.lock.json"
const maxManifest = 16 << 20
const usage = "用法：mirror fetch --lock <清单> --base <源仓库> --dir <包目录> | verify --dir <包目录> | sync --base <目标仓库> --dir <包目录>"

type artifact struct {
	Path string `json:"path"`
	Size *int64 `json:"size"`
	Hash string `json:"sha256"`
}
type manifest struct {
	Version   int        `json:"version"`
	Artifacts []artifact `json:"artifacts"`
}

func readLock(f *os.File) (manifest, error) {
	defer f.Close()
	var m manifest
	data, err := io.ReadAll(io.LimitReader(f, maxManifest+1))
	if err != nil {
		return m, err
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if len(data) > maxManifest || d.Decode(&m) != nil || d.Decode(new(any)) != io.EOF || m.Version != 1 || len(m.Artifacts) == 0 {
		return m, errors.New("锁文件应为不超过 16 MiB 的版本 1 非空清单")
	}
	paths := map[string]bool{}
	sizes := map[string]int64{}
	for i, a := range m.Artifacts {
		_, err := hex.DecodeString(a.Hash)
		old, ok := sizes[a.Hash]
		if !fs.ValidPath(a.Path) || a.Path == "." || strings.ContainsAny(a.Path, `\:?#%`) || strings.IndexFunc(a.Path, unicode.IsControl) >= 0 || paths[a.Path] ||
			len(a.Hash) != 64 || strings.ToLower(a.Hash) != a.Hash || err != nil || a.Size == nil || *a.Size < 0 || *a.Size >= 1<<62 || ok && old != *a.Size {
			return m, fmt.Errorf("清单第 %d 项的路径、大小或摘要无效或冲突", i+1)
		}
		paths[a.Path] = true
		sizes[a.Hash] = *a.Size
	}
	return m, nil
}

func copyObject(dst io.Writer, src io.Reader, a artifact) error {
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(src, *a.Size+1))
	if err != nil {
		return err
	}
	if n != *a.Size || hex.EncodeToString(h.Sum(nil)) != a.Hash {
		return errors.New("长度或 SHA-256 不匹配")
	}
	return nil
}

func atomicWrite(root *os.Root, name string, write func(io.Writer) error) error {
	temp := ".part-" + rand.Text()
	f, err := root.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(temp) }()
	err = write(f)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return root.Rename(temp, name)
}

func checked(root *os.Root, a artifact) (*os.File, error) {
	stat, err := root.Lstat(a.Hash)
	if err != nil {
		return nil, err
	}
	if !stat.Mode().IsRegular() {
		return nil, errors.New("对象必须是普通文件")
	}
	f, err := root.Open(a.Hash)
	if err != nil {
		return nil, err
	}
	if err = copyObject(io.Discard, f, a); err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func request(client *http.Client, base *url.URL, a artifact, upload *os.File) (io.ReadCloser, error) {
	u := *base
	u.Path = strings.TrimSuffix(u.Path, "/") + "/" + a.Path
	method := http.MethodGet
	var body io.Reader
	if upload != nil {
		method = http.MethodPut
		body = upload
		if *a.Size == 0 {
			body = http.NoBody
		}
	}
	req, err := http.NewRequest(method, u.String(), body)
	if err != nil {
		return nil, errors.New("无法构造镜像请求")
	}
	if upload != nil {
		req.ContentLength = *a.Size
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	if token := os.Getenv("JIAN_TOKEN"); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("访问仓库失败，请核对连接与超时")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || resp.StatusCode == http.StatusPartialContent || resp.StatusCode == http.StatusAccepted {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("仓库返回 HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}

// Run 仅在联网操作中构造请求，离线复验不依赖实例配置。
func Run(args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	mode := args[0]
	flags := flag.NewFlagSet("mirror", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	dir := flags.String("dir", "", "包目录")
	raw := flags.String("base", "", "仓库端点")
	lock := flags.String("lock", "", "锁文件")
	if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || *dir == "" || (mode != "fetch" && mode != "sync" && mode != "verify") || (mode == "fetch") != (*lock != "") || (mode == "verify") != (*raw == "") {
		return errors.New(usage)
	}
	base, err := url.Parse(*raw)
	if mode != "verify" && (err != nil || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || base.RawPath != "" || base.ForceQuery ||
		(base.Scheme != "https" && !(base.Scheme == "http" && net.ParseIP(base.Hostname()).IsLoopback()))) {
		return errors.New("请提供 HTTPS 仓库地址，明文仅限回环 IP，地址不得含凭据或查询参数")
	}
	if mode == "fetch" {
		if err = os.MkdirAll(*dir, 0700); err != nil {
			return err
		}
	}
	root, err := os.OpenRoot(*dir)
	if err != nil {
		return err
	}
	defer root.Close()
	var f *os.File
	if mode == "fetch" {
		f, err = os.Open(*lock)
	} else {
		f, err = root.Open(lockName)
	}
	if err != nil {
		return err
	}
	m, err := readLock(f)
	if err != nil {
		return err
	}
	if mode == "fetch" {
		if err = root.Mkdir("objects", 0700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	objects, err := root.OpenRoot("objects")
	if err != nil {
		return err
	}
	defer objects.Close()
	client := &http.Client{Timeout: time.Hour, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	seen := map[string]bool{}
	for _, a := range m.Artifacts {
		if seen[a.Hash] {
			continue
		}
		seen[a.Hash] = true
		cached, e := checked(objects, a)
		if e == nil {
			_ = cached.Close()
			continue
		}
		if mode != "fetch" {
			return fmt.Errorf("%s：%w", a.Path, e)
		}
		stream, e := request(client, base, a, nil)
		if e != nil {
			return fmt.Errorf("%s：%w", a.Path, e)
		}
		e = atomicWrite(objects, a.Hash, func(w io.Writer) error { return copyObject(w, stream, a) })
		_ = stream.Close()
		if e != nil {
			return fmt.Errorf("%s：%w", a.Path, e)
		}
	}
	if mode == "fetch" {
		err = atomicWrite(root, lockName, func(w io.Writer) error { return json.NewEncoder(w).Encode(m) })
		if err != nil {
			return err
		}
	}
	if mode == "sync" {
		// 全包验证后才允许首次写入。上传时重新验证实际使用的文件句柄。
		for _, a := range m.Artifacts {
			src, e := checked(objects, a)
			if e != nil {
				return e
			}
			resp, e := request(client, base, a, src)
			_ = src.Close()
			if e != nil {
				return fmt.Errorf("%s：%w", a.Path, e)
			}
			_ = resp.Close()
		}
	}
	fmt.Printf("镜像 %s 完成，共 %d 条路径、%d 个对象\n", mode, len(m.Artifacts), len(seen))
	return nil
}
