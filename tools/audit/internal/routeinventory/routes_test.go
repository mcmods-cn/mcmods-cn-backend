package routeinventory

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestServerRegistrationsIncludeProtocolRoutesAndDedicatedGuards(t *testing.T) {
	fset, files, err := ParsePackage(filepath.Join("..", "..", "..", "..", "internal", "httpapi"))
	if err != nil {
		t.Fatal(err)
	}
	byPattern := make(map[string]Route)
	protocolRoutes := 0
	for _, route := range Routes(fset, files) {
		pattern := route.Method + " " + route.Path
		if _, exists := byPattern[pattern]; exists {
			t.Fatalf("duplicate registration for %s", pattern)
		}
		byPattern[pattern] = route
		if strings.HasPrefix(route.Path, "/api/yggdrasil/") {
			protocolRoutes++
		}
	}
	if protocolRoutes < 14 {
		t.Fatalf("found only %d Yggdrasil routes", protocolRoutes)
	}
	for _, want := range []struct{ pattern, guard, permission, handler, file string }{
		{"DELETE /api/yggdrasil/api/user/profile/{uuid}/{textureType}", "requireYggdrasilService", "", "yggdrasilDeleteTexture", "yggdrasil_service.go"},
		{"GET /api/yggdrasil/textures/{hash}", "optionalAuth", "", "yggdrasilTextureContent", "yggdrasil_service.go"},
		{"POST /api/v1/admin/config/general/logo", "requireSiteLogoUploadPermission", "", "uploadSiteLogo", "server.go"},
		{"GET /api/v1/admin/config/general/logo-upload-access", "requireSiteLogoUploadPermission", "", "siteLogoUploadAccess", "server.go"},
		{"POST /api/v1/reports", "requirePermission", "report.create", "createUnifiedReport", "server.go"},
		{"POST /api/v1/comment-targets/{targetType}/{targetKey}/comments", "requireAuth", "", "commentsForTarget", "server.go"},
		{"PUT /api/v1/creators/{publicId}", "requireAuth", "", "updateCreator", "server.go"},
		{"GET /live", "public", "", "live", "server.go"},
	} {
		got := byPattern[want.pattern]
		if got.Guard != want.guard || got.Permission != want.permission || got.Handler != want.handler ||
			filepath.Base(got.Position.Filename) != want.file || got.Position.Line <= 0 {
			t.Errorf("%s: %+v", want.pattern, got)
		}
	}
}
