//go:build unit

package routes

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/handler/admin"
)

// 指纹测试不可用时各端点都已注册：测试与换库返回 503，巡测状态照常返回。
func TestKongFingerprintRoutesWithoutTester(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	h := &handler.Handlers{Admin: &handler.AdminHandlers{KongFingerprint: admin.NewKongFingerprintHandler(nil)}}
	registerKongFingerprintRoutes(r.Group("/api/v1/admin"), h)

	for _, c := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/api/v1/admin/kong/fingerprint/targets", http.StatusServiceUnavailable},
		{http.MethodPost, "/api/v1/admin/kong/fingerprint/bank/reload", http.StatusServiceUnavailable},
		{http.MethodGet, "/api/v1/admin/kong/fingerprint/monitor", http.StatusOK},
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(c.method, c.path, nil))
		require.Equal(t, c.want, w.Code, "%s %s", c.method, c.path)
	}
}
