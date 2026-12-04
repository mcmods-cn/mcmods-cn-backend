package httpapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"mcmods-cn-backend/internal/security"
)

func TestMalformedNotificationTemplateReadsNeverOverwriteStoredDocumentIntegration(t *testing.T) {
	ctx := t.Context()
	pool := newOCT02IsolatedDatabase(t, ctx)
	s := &Server{db: pool}
	var uid int64
	if err := pool.QueryRow(ctx, `insert into users(username,email,password_hash) values('template-test','template@example.invalid','fixture') returning id`).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(defaultNotificationTemplateConfig())
	if err != nil {
		t.Fatal(err)
	}
	save := func() int {
		r := httptest.NewRequest("PUT", "/admin/templates", strings.NewReader(string(raw)))
		w := httptest.NewRecorder()
		s.updateNotificationTemplates(w, r.WithContext(context.WithValue(ctx, claimsContextKey, security.Claims{Subject: uid})))
		return w.Code
	}
	for _, invalid := range []string{"null", "[]", `{"templates":42}`} {
		var before string
		if err = pool.QueryRow(ctx, `insert into system_settings(key,value,updated_by) values($1,$2,$3) on conflict(key) do update set value=excluded.value,updated_by=excluded.updated_by returning to_jsonb(system_settings)::text`, notificationTemplatesSettingKey, invalid, uid).Scan(&before); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		s.getNotificationTemplates(w, httptest.NewRequest("GET", "/admin/templates", nil))
		if w.Code < 500 || save() < 500 {
			t.Fatalf("template %s did not fail closed", invalid)
		}
		var after string
		if err = pool.QueryRow(ctx, "select to_jsonb(system_settings)::text from system_settings where key=$1", notificationTemplatesSettingKey).Scan(&after); err != nil || before != after {
			t.Fatalf("invalid document changed %v", err)
		}
	}
	if _, err = pool.Exec(ctx, `update system_settings set value=$2 where key=$1`, notificationTemplatesSettingKey, raw); err != nil {
		t.Fatal(err)
	}
	if got := save(); got != 200 {
		t.Fatalf("repaired settings save status %d", got)
	}
	pool.Close()
	w := httptest.NewRecorder()
	s.getNotificationTemplates(w, httptest.NewRequest("GET", "/admin/templates", nil))
	if w.Code < 500 || save() < 500 {
		t.Fatal("closed pool was accepted")
	}
}
