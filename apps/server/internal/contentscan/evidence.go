package contentscan

import (
	"bufio"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"path"
	"slices"
	"strings"
)

var ErrReview = errors.New("pending_review")

// Evidence 只携带固定规则名。文件名、脚本、凭据和原始命中片段不回传。
type Evidence struct {
	Rules  []string
	Review bool
}

var allowed = []string{"sensitive_material", "sensitive_filename", "npm_manifest", "npm_install_declared", "jar_manifest", "jar_main_class", "jar_agent", "maven_coordinates", "wheel_metadata", "nuget_metadata", "cargo_manifest", "executable", "no_previous_version"}

func (e *Evidence) mark(rule string) {
	if !slices.Contains(e.Rules, rule) {
		e.Rules = append(e.Rules, rule)
	}
	if rule == "sensitive_material" || rule == "sensitive_filename" {
		e.Review = true
	}
}

func (e *Evidence) inspectName(name string) {
	base := strings.ToLower(path.Base(name))
	switch base {
	case ".env", ".npmrc", ".pypirc", "id_rsa", "id_ed25519", "credentials.json":
		e.mark("sensitive_filename")
	}
}

// sensitiveReader 仅做固定特征匹配，分块保留有限尾部以覆盖跨块命中。
type sensitiveReader struct {
	r    io.Reader
	e    *Evidence
	tail []byte
}

func (r *sensitiveReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.tail = append(r.tail, p[:n]...)
		for _, marker := range []string{"BEGIN PRIVATE KEY", "BEGIN RSA PRIVATE KEY", "BEGIN EC PRIVATE KEY", "BEGIN OPENSSH PRIVATE KEY", "_authToken="} {
			if bytes.Contains(r.tail, []byte(marker)) {
				r.e.mark("sensitive_material")
				break
			}
		}
		if len(r.tail) > 40 {
			r.tail = append(r.tail[:0], r.tail[len(r.tail)-40:]...)
		}
	}
	return n, err
}

func manifestKind(name string) string {
	switch {
	case name == "package/package.json" || name == "package.json":
		return "npm"
	case strings.EqualFold(name, "META-INF/MANIFEST.MF"):
		return "jar"
	case strings.HasPrefix(name, "META-INF/maven/") && strings.HasSuffix(name, "/pom.properties"):
		return "maven"
	case strings.HasSuffix(name, ".dist-info/METADATA"):
		return "wheel"
	case path.Dir(name) == "." && strings.HasSuffix(strings.ToLower(name), ".nuspec"):
		return "nuget"
	case strings.HasSuffix(name, "/Cargo.toml") || name == "Cargo.toml":
		return "cargo"
	}
	return ""
}

func (e *Evidence) manifest(kind string, data []byte) error {
	if len(data) > 2<<20 {
		return ErrInvalid
	}
	switch kind {
	case "npm":
		var m struct {
			Name    string
			Version string
			Scripts map[string]json.RawMessage
		}
		if json.Unmarshal(data, &m) != nil {
			return ErrInvalid
		}
		e.mark("npm_manifest")
		for _, key := range []string{"preinstall", "install", "postinstall", "prepare"} {
			if _, ok := m.Scripts[key]; ok {
				e.mark("npm_install_declared")
			}
		}
	case "jar":
		e.mark("jar_manifest")
		s := bufio.NewScanner(bytes.NewReader(data))
		for s.Scan() {
			k, _, found := strings.Cut(s.Text(), ":")
			if found {
				switch strings.ToLower(k) {
				case "main-class":
					e.mark("jar_main_class")
				case "agent-class", "premain-class", "launcher-agent-class":
					e.mark("jar_agent")
				}
			}
		}
		if s.Err() != nil {
			return ErrInvalid
		}
	case "maven":
		if bytes.Contains(data, []byte("artifactId=")) && bytes.Contains(data, []byte("groupId=")) {
			e.mark("maven_coordinates")
		}
	case "wheel":
		if !bytes.Contains(data, []byte("Name:")) || !bytes.Contains(data, []byte("Version:")) {
			return ErrInvalid
		}
		e.mark("wheel_metadata")
	case "nuget":
		var m struct {
			ID      string `xml:"metadata>id"`
			Version string `xml:"metadata>version"`
		}
		if xml.Unmarshal(data, &m) != nil || m.ID == "" || m.Version == "" {
			return ErrInvalid
		}
		e.mark("nuget_metadata")
	case "cargo":
		if bytes.Contains(data, []byte("[package]")) {
			e.mark("cargo_manifest")
		}
	}
	return nil
}
