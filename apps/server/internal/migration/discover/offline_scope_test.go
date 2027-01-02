package discover_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wcpe/jianartifact/apps/server/internal/migration/discover"
)

func TestOfflineDeploymentBoundary(t *testing.T) {
	approved := t.TempDir()
	other := t.TempDir()
	mustWrite(t, filepath.Join(other, "manifest.json"), []byte("{}"))
	mustWrite(t, filepath.Join(other, "repositories", "test", "content", "readme"), []byte("fixture"))
	for _, source := range []discover.Source{discover.OfflineBundle{}, discover.OfflineDir{}} {
		for _, base := range []string{"", approved} {
			t.Setenv("JIAN_MIGRATION_OFFLINE_ROOT", base)
			_, err := source.Discover(context.Background(), discover.Config{Path: other})
			if err == nil || strings.Contains(err.Error(), other) {
				t.Errorf("未授权的来源必须被拒绝并隐藏路径，得到 %T", err)
			}
		}
	}
}

func TestOfflineRejectInvalidManifestNames(t *testing.T) {
	root := t.TempDir()
	t.Setenv("JIAN_MIGRATION_OFFLINE_ROOT", root)
	for _, name := range []string{"", "..", "one/two", "."} {
		mustWrite(t, filepath.Join(root, "manifest.json"), []byte(`{"repositories":[{"name":"`+name+`","format":"raw"}]}`))
		if _, err := (discover.OfflineBundle{}).Discover(t.Context(), discover.Config{Path: root}); err == nil {
			t.Errorf("接受了无效仓名 %q", name)
		}
	}
}
