package blobstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/s3utils"
)

// S3Options 只用于装配，禁止将含凭据的结构写入日志。
type S3Options struct {
	Endpoint, Region, Bucket, Prefix, AccessKey, SecretKey string
}

type objectStore struct {
	client         *minio.Client
	bucket, prefix string
}

var validPrefix = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9._-]*(/[a-zA-Z0-9_-][a-zA-Z0-9._-]*)*$`)

// NewS3Store 仅切换活动对象。临时文件、隔离区和回滚日志仍使用本机持久卷。
func NewS3Store(root string, o S3Options) (*Store, error) {
	u, err := url.Parse(o.Endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		(u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback())) {
		return nil, errors.New("S3 端点应为不含路径或凭据的 HTTPS 地址，明文仅限回环 IP")
	}
	if s3utils.CheckValidBucketNameStrict(o.Bucket) != nil || !validPrefix.MatchString(o.Prefix) || len(o.Prefix) > 900 || o.Region == "" || o.AccessKey == "" || o.SecretKey == "" {
		return nil, errors.New("请指定有效的 S3 桶、独占前缀、区域和访问凭据")
	}
	transport, err := minio.DefaultTransport(u.Scheme == "https")
	if err != nil {
		return nil, errors.New("创建 S3 传输失败")
	}
	transport.Proxy = nil
	transport.ResponseHeaderTimeout = 30 * time.Second
	client, err := minio.New(u.Host, &minio.Options{
		Secure: u.Scheme == "https", Region: o.Region, Creds: credentials.NewStaticV4(o.AccessKey, o.SecretKey, ""),
		BucketLookup: minio.BucketLookupPath, Transport: transport, MaxRetries: 2,
	})
	if err != nil {
		return nil, errors.New("创建 S3 客户端失败，请核对端点和区域")
	}
	s := NewStore(root)
	s.remote = &objectStore{client: client, bucket: o.Bucket, prefix: o.Prefix + "/"}
	return s, nil
}

func (r *objectStore) key(hash string) string {
	return r.prefix + hash[:2] + "/" + hash[2:4] + "/" + hash
}

func objectError(err error) error {
	if err == nil {
		return nil
	}
	e := minio.ToErrorResponse(err)
	switch e.Code {
	case "NoSuchKey", "NoSuchObject", "NotFound":
		return os.ErrNotExist
	}
	// 不输出 SDK 原始响应、凭据、请求头或 URL。
	if e.StatusCode != 0 {
		return fmt.Errorf("S3 请求失败，HTTP %d", e.StatusCode)
	}
	return errors.New("S3 连接或传输失败")
}

func (r *objectStore) stat(hash string) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	info, err := r.client.StatObject(ctx, r.bucket, r.key(hash), minio.StatObjectOptions{})
	return info.Size, objectError(err)
}

// Probe 核对独占前缀的列举权限。就绪检查不制造测试对象。
func (s *Store) Probe() error {
	if s == nil || s.remote == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	r := s.remote
	for item := range r.client.ListObjects(ctx, r.bucket, minio.ListObjectsOptions{Prefix: r.prefix, MaxKeys: 1, Recursive: true}) {
		return objectError(item.Err)
	}
	return ctx.Err()
}

func (r *objectStore) walk(fn func(string) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	for obj := range r.client.ListObjects(ctx, r.bucket, minio.ListObjectsOptions{Prefix: r.prefix, Recursive: true}) {
		if obj.Err != nil {
			return objectError(obj.Err)
		}
		hash := path.Base(obj.Key)
		if hashPattern.MatchString(hash) && obj.Key == r.key(hash) {
			if err := fn(hash); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

type objectReader struct {
	*minio.Object
	cancel context.CancelFunc
}

func (b *objectReader) Close() error { defer b.cancel(); return b.Object.Close() }

func (r *objectStore) open(hash string) (io.ReadCloser, int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	body, err := r.client.GetObject(ctx, r.bucket, r.key(hash), minio.GetObjectOptions{})
	if err != nil {
		cancel()
		return nil, 0, objectError(err)
	}
	// 先取元数据，避免把缺失或拒绝访问推迟到协议响应头写出之后。
	info, err := body.Stat()
	if err != nil {
		_ = body.Close()
		cancel()
		return nil, 0, objectError(err)
	}
	return &objectReader{body, cancel}, info.Size, nil
}

func (r *objectStore) publish(hash, filename string, size int64) error {
	old, err := r.stat(hash)
	if err == nil {
		if old != size {
			return errors.New("同名 S3 对象长度不符")
		}
		return r.verify(hash, io.Discard)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer f.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	if size <= 5<<30 {
		_, err = (minio.Core{Client: r.client}).PutObject(ctx, r.bucket, r.key(hash), f, size, "", hash, minio.PutObjectOptions{})
	} else {
		_, err = r.client.PutObject(ctx, r.bucket, r.key(hash), f, size, minio.PutObjectOptions{NumThreads: 1})
	}
	if err != nil {
		return objectError(err)
	}
	return r.verify(hash, io.Discard)
}

func (r *objectStore) verify(hash string, dst io.Writer) error {
	f, size, err := r.open(hash)
	if err != nil {
		return err
	}
	defer f.Close()
	return copyChecked(dst, f, hash, size)
}

func copyChecked(dst io.Writer, src io.Reader, hash string, size int64) error {
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, sum), src)
	if err != nil {
		return err
	}
	if n != size || hex.EncodeToString(sum.Sum(nil)) != hash {
		return errors.New("制品大小或 SHA-256 与寻址键不符")
	}
	return nil
}

func (r *objectStore) remove(hash string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := r.client.RemoveObject(ctx, r.bucket, r.key(hash), minio.RemoveObjectOptions{})
	if err != nil {
		return objectError(err)
	}
	_, err = r.stat(hash)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil {
		return errors.New("S3 删除后对象仍存在，请核对对象锁和保留策略")
	}
	return err
}

// stage 先保留已校验副本。等操作日志和回滚快照就绪后，才由 Finalize 删除远端原件。
func (r *objectStore) stage(entry QuarantineEntry) (QuarantineEntry, error) {
	f, err := os.CreateTemp(filepath.Dir(entry.Path), "stage-*")
	if err != nil {
		return QuarantineEntry{}, err
	}
	defer os.Remove(f.Name())
	err = r.verify(entry.Hash, f)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(f.Name(), entry.Path)
	}
	return entry, err
}

// restore 用已知键校验后再上传，损坏的快照不能写成另一个可见对象。
func (s *Store) restore(src io.Reader, hash string, size int64) error {
	f, err := os.CreateTemp(s.root, "restore-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = copyChecked(f, src, hash, size)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return s.remote.publish(hash, f.Name(), size)
}
