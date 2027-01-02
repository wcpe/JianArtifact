// Package offline 把迁移操作限定在部署者指定的只读来源内。
package offline

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const EnvRoot = "JIAN_MIGRATION_OFFLINE_ROOT"

var (
	ErrRoot   = errors.New("离线迁移需要配置专用的 JIAN_MIGRATION_OFFLINE_ROOT 绝对目录")
	ErrSource = errors.New("离线来源无效、不可读或不在允许目录内")
	ErrFile   = errors.New("离线来源包含不可读或不支持的文件")
)

// Source 的绝对路径只用作索引键。实际访问始终以打开的目录为边界。
type Source struct {
	root *os.Root
	Key  string
}

// Resolve 同时兼容原有绝对路径和相对部署目录的路径。路径解析本身不授予读取权限。
func Resolve(request string) (base, rel string, err error) {
	base = filepath.Clean(os.Getenv(EnvRoot))
	if !filepath.IsAbs(base) || filepath.Dir(base) == base {
		return "", "", ErrRoot
	}
	if strings.TrimSpace(request) == "" || strings.ContainsRune(request, 0) {
		return "", "", ErrSource
	}
	rel = request
	if filepath.IsAbs(request) {
		rel, err = filepath.Rel(base, request)
	}
	if err != nil || !filepath.IsLocal(rel) || strings.ContainsAny(filepath.ToSlash(rel), ":\\") {
		return "", "", ErrSource
	}
	for _, part := range strings.Split(filepath.ToSlash(request), "/") {
		if part == ".." {
			return "", "", ErrSource
		}
	}
	return base, filepath.Clean(rel), nil
}

func Open(request string) (*Source, error) {
	base, rel, err := Resolve(request)
	if err != nil {
		return nil, err
	}
	allowed, err := os.OpenRoot(base)
	if err != nil {
		return nil, ErrRoot
	}
	defer func() { _ = allowed.Close() }()
	// 不从请求路径重新打开原生文件。OpenRoot 在解析各级路径时仍检查链接边界。
	selected, err := allowed.OpenRoot(rel)
	if err != nil {
		return nil, ErrSource
	}
	return &Source{root: selected, Key: filepath.Join(base, rel)}, nil
}

func (s *Source) Close() { _ = s.root.Close() }

// Segment 检查仓库名等单个文件名，不对无效名称做清洗或截断。
func Segment(name string) bool {
	return name != "." && name != ".." && strings.TrimSpace(name) != "" && fs.ValidPath(name) && !strings.ContainsAny(name, "/\\:\x00") && filepath.IsLocal(name)
}

func local(name string) (string, error) {
	if strings.ContainsAny(name, "\\:\x00") {
		return "", ErrFile
	}
	result, err := filepath.Localize(name)
	if err != nil {
		return "", ErrFile
	}
	return result, nil
}

// Relative 把旧索引中的绝对路径转换成当前任务内的相对名称，不能作为独立路径使用。
func (s *Source) Relative(full string) (string, error) {
	rel, err := filepath.Rel(s.Key, full)
	if err != nil || !filepath.IsLocal(rel) {
		return "", ErrFile
	}
	name := filepath.ToSlash(rel)
	if _, err = local(name); err != nil {
		return "", err
	}
	return name, nil
}

func (s *Source) stat(name string) (fs.FileInfo, error) {
	key, err := local(name)
	if err != nil {
		return nil, err
	}
	info, err := s.root.Lstat(key)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fs.ErrNotExist
	}
	if err != nil || (!info.IsDir() && !info.Mode().IsRegular()) {
		return nil, ErrFile
	}
	return info, nil
}

// Dir 只在目录确实不存在时允许调用方改用另一种布局。
func (s *Source) Dir(name string) (bool, error) {
	st, err := s.stat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil || !st.IsDir() {
		return false, ErrFile
	}
	return true, nil
}

func (s *Source) Entries(name string) ([]fs.DirEntry, error) {
	if ok, err := s.Dir(name); err != nil || !ok {
		return nil, ErrFile
	}
	entries, err := fs.ReadDir(s.root.FS(), name)
	if err != nil {
		return nil, ErrFile
	}
	return entries, nil
}

func (s *Source) File(name string) (*os.File, error) {
	info, err := s.stat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrFile
	}
	f, err := s.root.Open(filepath.FromSlash(name))
	if err != nil {
		return nil, ErrFile
	}
	actual, err := f.Stat()
	if err != nil || !actual.Mode().IsRegular() || !os.SameFile(info, actual) {
		_ = f.Close()
		return nil, ErrFile
	}
	return f, nil
}

func (s *Source) Metadata(name string) ([]byte, error) {
	f, err := s.File(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, ErrFile
	}
	return data, nil
}

func (s *Source) Walk(ctx context.Context, dir string, fn func(string) error) error {
	if ok, err := s.Dir(dir); err != nil || !ok {
		return ErrFile
	}
	return fs.WalkDir(s.root.FS(), dir, func(name string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || (!d.IsDir() && !d.Type().IsRegular()) {
			return ErrFile
		}
		if d.IsDir() {
			return nil
		}
		if _, err := local(name); err != nil {
			return err
		}
		return fn(name)
	})
}

// BlobDir 支持指向 blob store 或直接指向其 content 目录。
func (s *Source) BlobDir() (string, bool, error) {
	for _, dir := range []string{"content", "."} {
		exists, err := s.Dir(dir)
		if err != nil {
			return "", false, err
		}
		if !exists {
			continue
		}
		entries, err := s.Entries(dir)
		if err != nil {
			return "", false, err
		}
		for _, entry := range entries {
			if entry.IsDir() && strings.HasPrefix(entry.Name(), "vol-") {
				return dir, true, nil
			}
		}
	}
	return "", false, nil
}

// Repositories 允许直接指定夹具仓库所在目录。
func (s *Source) Repositories() (string, error) {
	ok, err := s.Dir("repositories")
	if err != nil {
		return "", err
	}
	if ok {
		return "repositories", nil
	}
	return ".", nil
}

func (s *Source) Content(repos, name string) (string, error) {
	if !Segment(name) {
		return "", ErrFile
	}
	dir := path.Join(repos, name)
	if ok, err := s.Dir(dir); err != nil || !ok {
		return "", ErrFile
	}
	child := path.Join(dir, "content")
	if ok, err := s.Dir(child); err != nil {
		return "", err
	} else if ok {
		return child, nil
	}
	return dir, nil
}
