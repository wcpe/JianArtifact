//go:build !linux || (!amd64 && !arm64)

package contentscan

// RestrictContainerWorker 在未经验证的系统上拒绝容器专用请求。
func RestrictContainerWorker() error { return ErrBlocked }
