package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestRejectsUnsafeRequests 確認沒有權杖、其他映像或其他工作區的資料卷都在接觸 Docker 之前被拒絕。
func TestRejectsUnsafeRequests(t *testing.T) {
	token := strings.Repeat("t", 32)
	s, err := New(Config{Socket: "/nonexistent", Token: token, Repository: "t8y2/dbx"})
	if err != nil {
		t.Fatal(err)
	}
	sum := strings.Repeat("a", 64)
	body := func(image, volume string) string {
		return `{"image":"` + image + `","volume":"` + volume + `","subnet":1,"password":"` + strings.Repeat("p", 32) + `"}`
	}
	for _, c := range []struct {
		name, auth, path, body string
		want                   int
	}{
		{"无权杖", "", "/v1/workspaces/wabcd/ensure", "{}", 401},
		{"其他镜像", token, "/v1/workspaces/wabcd/ensure", body("evil/x@sha256:"+sum, "dbxgw-data-wabcd-g1"), 400},
		{"其他工作区数据", token, "/v1/workspaces/wabcd/ensure", body("t8y2/dbx@sha256:"+sum, "dbxgw-data-wother-g1"), 400},
		{"外部数据卷", token, "/v1/workspaces/wabcd/ensure", body("t8y2/dbx@sha256:"+sum, "mock-pgvector-data"), 400},
		{"非正式版本", token, "/v1/images/pull", `{"version":"latest"}`, 400},
	} {
		r := httptest.NewRequest(http.MethodPost, c.path, strings.NewReader(c.body))
		if c.auth != "" {
			r.Header.Set("Authorization", "Bearer "+c.auth)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%s：得到 %d，预期 %d", c.name, w.Code, c.want)
		}
	}
}
