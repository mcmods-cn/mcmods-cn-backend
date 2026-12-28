package httpapi

import (
	"context"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/querycache"
	"mcmods-cn-backend/internal/security"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSimpleProjectCacheAndGalleryTrustIntegration(t *testing.T) {
	ctx := t.Context()
	pool := newOCT02IsolatedDatabase(t, ctx)
	cache := querycache.New(config.RedisConfig{})
	t.Cleanup(func() { _ = cache.Close() })
	server := &Server{db: pool, cfg: config.Load(), cache: cache}
	var ownerID, addonID, fileID int64
	addonSlug := "gallery-trust"
	exec := func(t *testing.T, sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := pool.QueryRow(ctx, `insert into users(username,email,password_hash) values('gallery-owner','gallery@example.invalid','fixture') returning id`).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `insert into simple_projects(project_type,slug,primary_name,review_status,submitted_by) values('addon',$1,'Gallery','approved',$2) returning id`, addonSlug, ownerID).Scan(&addonID); err != nil {
		t.Fatal(err)
	}
	t.Run("authenticated-cache-privacy", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(context.WithValue(ctx, claimsContextKey, security.Claims{Subject: ownerID}))
		request.SetPathValue("projectType", "addon")
		request.SetPathValue("siteId", addonSlug)
		recorder := httptest.NewRecorder()
		server.simpleProjectItem(recorder, request)
		if recorder.Code != http.StatusOK {
			t.Fatalf("authenticated detail status=%d", recorder.Code)
		}
		if recorder.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatal("viewer-specific response may enter shared cache")
		}
	})
	if err := pool.QueryRow(ctx, `insert into oss_files(stored_sha256,raster_digest,endpoint,bucket,object_key,original_name,content_type,size_bytes,uploader_id,status,scan_status) values(repeat('a',64),repeat('a',64),'https://storage.invalid','fixture','audit/parent.png','audit.png','image/png',1,$1,'active','clean') returning id`, ownerID).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	var galleryID string
	if err := pool.QueryRow(ctx, `insert into simple_project_gallery_images(project_id,oss_file_id) values($1,$2) returning public_id`, addonID, fileID).Scan(&galleryID); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"pending", "rejected", "clean", "trusted_generated"} {
		t.Run("gallery/"+status, func(t *testing.T) {
			exec(t, `update oss_files set scan_status=$2 where id=$1`, fileID, status)
			item, err := simpleProjectBySiteID(ctx, pool, "addon", addonSlug, 0, false)
			if err != nil {
				t.Fatal(err)
			}
			trusted := status == "clean" || status == "trusted_generated"
			if (len(item.GalleryImages) > 0) != trusted {
				t.Fatalf("gallery visible=%v for scan=%s", len(item.GalleryImages) > 0, status)
			}
			if !trusted {
				request := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
				request.SetPathValue("projectType", "addon")
				request.SetPathValue("siteId", addonSlug)
				request.SetPathValue("publicId", galleryID)
				recorder := httptest.NewRecorder()
				server.simpleProjectGalleryImage(recorder, request)
				if recorder.Code != http.StatusNotFound {
					t.Fatalf("untrusted gallery route status=%d wanted404", recorder.Code)
				}
			}
		})
	}
	exec(t, `update oss_files set scan_status='clean' where id=$1`, fileID)
	t.Run("gallery/reject-svg", func(t *testing.T) {
		exec(t, `update oss_files set content_type='image/svg+xml' where id=$1`, fileID)
		item, err := simpleProjectBySiteID(ctx, pool, "addon", addonSlug, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(item.GalleryImages) != 0 {
			t.Fatal("non-raster gallery file remains visible")
		}
		request := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
		request.SetPathValue("projectType", "addon")
		request.SetPathValue("siteId", addonSlug)
		request.SetPathValue("publicId", galleryID)
		recorder := httptest.NewRecorder()
		server.simpleProjectGalleryImage(recorder, request)
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("SVG route status=%d wanted404", recorder.Code)
		}

	})
}
