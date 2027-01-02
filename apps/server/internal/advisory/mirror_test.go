package advisory

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRangeCoverage(t *testing.T) {
	d := t.TempDir()
	path := filepath.Join(d, "data.json")
	write := func(data string) {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, e := Import(d, path); e != nil {
			t.Fatal(e)
		}
	}
	write(`[{"id":"A","affected":[{"package":{"name":"abc","ecosystem":"npm"},"ranges":[{"type":"SEMVER","events":[{"introduced":"0"},{"last_affected":"2.0.0"},{"introduced":"3.0.0"},{"limit":"4.0.0"}]}]}]},{"id":"B","withdrawn":"2021-01-01T00:00:00Z","affected":[{"package":{"name":"abc","ecosystem":"npm"},"versions":["2.0.0"]}]}]`)
	for v, n := range map[string]int{"2.0.0": 1, "2.1.0": 0, "3.5.0": 1, "4.0.0": 0} {
		r, e := Query(d, "npm", "abc", v, time.Hour)
		if e != nil || len(r.IDs) != n {
			t.Fatal(r, e)
		}
	}
	write(`{"id":"C","affected":[{"package":{"name":"abc","ecosystem":"npm"},"ranges":[{"type":"GIT","events":[{"introduced":"0"}]}]}]}`)
	if _, e := Query(d, "npm", "abc", "2.0.0", time.Hour); e == nil {
		t.Fatal("范围不可判定时不得视为安全")
	}
}
func TestMirror(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "snapshot.json")
	for _, pair := range [][2]string{{"Maven", "org.example:app"}, {"npm", "@example/abc"}, {"crates.io", "sample"}, {"PyPI", "Demo_Test"}, {"NuGet", "Sample.A"}} {
		data := fmt.Sprintf(`{"id":"OSV-TEST","affected":[{"package":{"ecosystem":%q,"name":%q},"ranges":[{"type":"ECOSYSTEM","events":[{"introduced":"1.0.0"},{"fixed":"2.0.0"}]}]}]}`, pair[0], pair[1])
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Import(dir, file); err != nil {
			t.Fatal(err)
		}
		name := pair[1]
		if pair[0] == "PyPI" {
			name = "demo-test"
		}
		if pair[0] == "NuGet" {
			name = "sample.a"
		}
		for _, v := range []string{"1.0.0", "1.9.3", "2.0.0", "0.8.0"} {
			r, err := Query(dir, pair[0], name, v, 24*time.Hour)
			if err != nil || len(r.IDs) > 0 != (v[0] == '1') {
				t.Fatal(pair, v, r, err)
			}
		}
	}
	if err := os.WriteFile(file, []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Import(dir, file); err == nil {
		t.Fatal("坏库被采纳")
	}
	if r, err := Query(dir, "NuGet", "Sample.A", "1.1.0", time.Hour); err != nil || len(r.IDs) != 1 {
		t.Fatal(r, err)
	}
	if _, err := Query(t.TempDir(), "Maven", "a:b", "1", time.Hour); err == nil {
		t.Fatal("无覆盖的生态")
	}
}
