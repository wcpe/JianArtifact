package runner

import (
	"io"
	"strings"
	"testing"

	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

func TestMigrationAdmissionIncompleteWiring(t *testing.T) {
	r := &Runner{admission: &domain.AdmissionService{}}
	var row repository.AdmissionCandidateRow
	var p *auth.Principal
	body, err := r.admissionWrap(t.Context(), sourceItem{Format: "raw", Repo: "local", Path: "a"}, &repository.MigrationTask{}, io.NopCloser(strings.NewReader("input")), &row, &p)
	if err == nil || body != nil {
		t.Fatal("已开启准入时，缺失主体解析器不能返回原始上传流")
	}
}
