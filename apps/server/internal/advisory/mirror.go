// Package advisory 维护独立于业务库的可重建 OSV 镜像。按生态整批替换，查询不联网。
package advisory

import (
	"archive/zip"
	"bufio"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"deps.dev/util/semver"
	_ "modernc.org/sqlite"
)

type affected struct {
	Package struct {
		Ecosystem string
		Name      string
	}
	Versions []string
	Ranges   []interval
}
type interval struct {
	Type   string
	Events []map[string]string
}
type record struct {
	ID        string
	Withdrawn string
	Affected  []affected
}

type Status struct {
	Ecosystem string    `json:"ecosystem"`
	Source    string    `json:"source"`
	Imported  time.Time `json:"imported"`
	Entries   int       `json:"entries"`
}
type Result struct {
	Status
	Name    string   `json:"name"`
	Version string   `json:"version"`
	IDs     []string `json:"ids"`
}

var systems = map[string]semver.System{"Maven": semver.Maven, "npm": semver.NPM, "crates.io": semver.Cargo, "PyPI": semver.PyPI, "NuGet": semver.NuGet}
var separators = regexp.MustCompile("[-_.]+")

func Ecosystem(name string) string {
	switch strings.ToLower(name) {
	case "maven":
		return "Maven"
	case "npm":
		return "npm"
	case "cargo", "crates.io":
		return "crates.io"
	case "pypi":
		return "PyPI"
	case "nuget":
		return "NuGet"
	}
	return ""
}
func normalize(eco, name string) string {
	switch eco {
	case "PyPI":
		return separators.ReplaceAllString(strings.ToLower(name), "-")
	case "NuGet", "npm", "crates.io":
		return strings.ToLower(name)
	}
	return name
}

func open(dir string, write bool) (*sql.DB, error) {
	if dir == "" {
		return nil, errors.New("请指定 JIAN_DATA_DIR")
	}
	file, err := filepath.Abs(filepath.Join(dir, "advisories.db"))
	if err != nil {
		return nil, err
	}
	if write {
		if err = os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	}
	path := filepath.ToSlash(file)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	mode := "ro"
	if write {
		mode = "rwc"
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "mode=" + mode + "&_pragma=busy_timeout(3000)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func load(file string, apply func(record) error) error {
	const maxRecord = 16 << 20
	var total int64
	read := func(r io.Reader) error {
		b, err := io.ReadAll(io.LimitReader(r, maxRecord+1))
		total += int64(len(b))
		if err != nil || len(b) > maxRecord || total > 2<<30 {
			return errors.New("OSV 快照超限或损坏")
		}
		var records []record
		if strings.HasPrefix(strings.TrimSpace(string(b)), "[") {
			if err = json.Unmarshal(b, &records); err != nil {
				return err
			}
		} else {
			records = make([]record, 1)
			if err = json.Unmarshal(b, &records[0]); err != nil {
				return err
			}
		}
		for _, item := range records {
			if item.ID == "" || len(item.ID) > 256 {
				return errors.New("公告 ID 无效")
			}
			if err = apply(item); err != nil {
				return err
			}
		}
		return nil
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<30 {
		return errors.New("需要不超过 1 GiB 的快照文件")
	}
	reader := bufio.NewReader(f)
	if sig, _ := reader.Peek(2); string(sig) != "PK" {
		return read(reader)
	}
	z, err := zip.NewReader(f, info.Size())
	if err != nil {
		return err
	}
	if len(z.File) > 250000 {
		return errors.New("快照包含过多文件")
	}
	for _, part := range z.File {
		if part.FileInfo().IsDir() {
			continue
		}
		if !strings.HasSuffix(part.Name, ".json") {
			return errors.New("镜像 ZIP 只能包含 JSON")
		}
		rc, err := part.Open()
		if err != nil {
			return err
		}
		err = read(rc)
		_ = rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// Import 每个输入都是所含生态的完整快照，失败回滚该次全部变化。
func Import(dir, file string) ([]Status, error) {
	db, err := open(dir, true)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.Exec(`CREATE TABLE IF NOT EXISTS snapshot(eco TEXT PRIMARY KEY,source TEXT,updated INTEGER,entries INTEGER);
 CREATE TABLE IF NOT EXISTS advisory(eco TEXT,name TEXT,id TEXT,body BLOB);
 CREATE INDEX IF NOT EXISTS by_package ON advisory(eco,name);`)
	if err != nil {
		return nil, err
	}
	stmt, err := tx.Prepare("INSERT INTO advisory VALUES(?,?,?,?)")
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	counts := map[string]int{}
	err = load(file, func(r record) error {
		for _, a := range r.Affected {
			eco := Ecosystem(a.Package.Ecosystem)
			if eco == "" {
				continue
			}
			if _, seen := counts[eco]; !seen {
				if _, e := tx.Exec("DELETE FROM advisory WHERE eco=?", eco); e != nil {
					return e
				}
				counts[eco] = 0
			}
			if r.Withdrawn != "" {
				continue
			}
			if a.Package.Name == "" || len(a.Package.Name) > 2048 {
				return errors.New("公告缺少包名")
			}
			data, e := json.Marshal(a)
			if e != nil {
				return e
			}
			if _, e = stmt.Exec(eco, normalize(eco, a.Package.Name), r.ID, data); e != nil {
				return e
			}
			counts[eco]++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(counts) == 0 {
		return nil, errors.New("快照没有受支持的生态")
	}
	for eco, n := range counts {
		if _, err = tx.Exec("INSERT OR REPLACE INTO snapshot VALUES(?,?,?,?)", eco, filepath.Base(file), time.Now().Unix(), n); err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return State(dir)
}
func State(dir string) ([]Status, error) {
	db, err := open(dir, false)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query("SELECT eco,source,updated,entries FROM snapshot ORDER BY eco")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Status
	for rows.Next() {
		var s Status
		var unix int64
		if err = rows.Scan(&s.Ecosystem, &s.Source, &unix, &s.Entries); err != nil {
			return nil, err
		}
		s.Imported = time.Unix(unix, 0).UTC()
		out = append(out, s)
	}
	return out, rows.Err()
}

var ErrCoverage = errors.New("漏洞库缺失、过期或版本覆盖不足")

func Query(dir, eco, name, version string, age time.Duration) (Result, error) {
	eco = Ecosystem(eco)
	name = normalize(eco, name)
	result := Result{Name: name, Version: version, IDs: []string{}, Status: Status{Ecosystem: eco}}
	if eco == "" || name == "" || age <= 0 || strings.TrimSpace(version) == "" {
		return result, ErrCoverage
	}
	v, err := systems[eco].Parse(version)
	if err != nil || v.IsWildcard() {
		return result, ErrCoverage
	}
	db, err := open(dir, false)
	if err != nil {
		return result, err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback() }()
	var stamp int64
	if err = tx.QueryRow("SELECT source,updated,entries FROM snapshot WHERE eco=?", eco).Scan(&result.Source, &stamp, &result.Entries); err != nil {
		return result, ErrCoverage
	}
	result.Imported = time.Unix(stamp, 0).UTC()
	if elapsed := time.Since(result.Imported); elapsed < 0 || elapsed > age {
		return result, ErrCoverage
	}
	rows, err := tx.Query("SELECT id,body FROM advisory WHERE eco=? AND name=?", eco, name)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	hits := map[string]bool{}
	unknown := false
	for rows.Next() {
		var id string
		var data []byte
		if err = rows.Scan(&id, &data); err != nil {
			return result, err
		}
		var a affected
		if err = json.Unmarshal(data, &a); err != nil {
			return result, err
		}
		ok, e := matches(eco, v, version, a)
		if e != nil {
			unknown = true
		}
		if ok {
			hits[id] = true
		}
	}
	for id := range hits {
		result.IDs = append(result.IDs, id)
	}
	sort.Strings(result.IDs)
	if err = rows.Err(); err != nil {
		return result, err
	}
	if unknown {
		return result, ErrCoverage
	}
	return result, nil
}

func matches(eco string, v *semver.Version, raw string, a affected) (bool, error) {
	for _, val := range a.Versions {
		if val == raw {
			return true, nil
		}
		if parsed, e := systems[eco].Parse(val); e == nil && v.Compare(parsed) == 0 {
			return true, nil
		}
	}
	unknown := len(a.Versions) == 0 && len(a.Ranges) == 0
	for _, r := range a.Ranges {
		if r.Type == "GIT" && len(a.Versions) > 0 {
			continue
		}
		if r.Type != "SEMVER" && r.Type != "ECOSYSTEM" || len(r.Events) == 0 {
			unknown = true
			continue
		}
		if ok, e := within(systems[eco], v, r); e != nil {
			unknown = true
		} else if ok {
			return true, nil
		}
	}
	if unknown {
		return false, ErrCoverage
	}
	return false, nil
}
func within(sys semver.System, v *semver.Version, r interval) (bool, error) {
	active, low := false, false
	var previous *semver.Version
	for _, e := range r.Events {
		if len(e) != 1 {
			return false, ErrCoverage
		}
		for k, value := range e {
			if k == "introduced" && value == "0" && !active && previous == nil {
				active = true
				low = true
				continue
			}
			p, err := sys.Parse(value)
			if err != nil || p.IsWildcard() || previous != nil && previous.Compare(p) > 0 {
				return false, ErrCoverage
			}
			previous = p
			diff := v.Compare(p)
			switch k {
			case "introduced":
				if active {
					return false, ErrCoverage
				}
				active = true
				low = diff >= 0
			case "fixed", "last_affected", "limit":
				if !active {
					return false, ErrCoverage
				}
				if low && (diff < 0 || diff == 0 && k == "last_affected") {
					return true, nil
				}
				active = false
			default:
				return false, ErrCoverage
			}
		}
	}
	return active && low, nil
}
