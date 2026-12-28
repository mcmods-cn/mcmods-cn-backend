package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var redisPublicSettingKeys = map[string]bool{
	markdownConfigSettingKey: true,
	profileConfigSettingKey:  true,
}

func settingsCacheKey(version int64, key string) string {
	return "settings:v" + strconv.FormatInt(version, 10) + ":" + strings.ReplaceAll(key, " ", "_")
}

func (s *Server) loadCachedPublicSetting(ctx context.Context, key string) ([]byte, error) {
	direct := func() ([]byte, error) {
		var raw []byte
		err := s.db.QueryRow(ctx, `select value from system_settings where key=$1`, key).Scan(&raw)
		return raw, err
	}
	if !redisPublicSettingKeys[key] || !s.cache.Config().SettingsCacheEnabled {
		return direct()
	}
	return readVersionedSetting(func() ([]byte, error) {
		version, err := s.cache.SettingsVersion(ctx, func(ctx context.Context) (int64, error) {
			var version int64
			err := s.db.QueryRow(ctx, "select version from runtime_versions where name='settings'").Scan(&version)
			return version, err
		})
		if err != nil {
			return nil, err
		}
		if version < 1 {
			return nil, errors.New("invalid settings version")
		}
		raw, err := s.cache.GetOrLoadTTL(ctx, settingsCacheKey(version, key), time.Minute, func(loadCtx context.Context) ([]byte, error) {
			var raw []byte
			err := s.db.QueryRow(loadCtx, "select value from system_settings where key=$1 and exists(select 1 from runtime_versions where name='settings' and version=$2)", key, version).Scan(&raw)
			return raw, err
		})
		return raw, err
	}, direct)
}

// A version-qualified miss may be an invalidation. Only the direct lookup
// can confirm absence after two such misses.
func readVersionedSetting(versioned, direct func() ([]byte, error)) ([]byte, error) {
	for range 2 {
		raw, err := versioned()
		if !errors.Is(err, pgx.ErrNoRows) {
			return raw, err
		}
	}
	return direct()
}

func (s *Server) invalidateSettingsCache(context.Context) { s.cache.ForgetSettingsVersion() }

// Existing installations can omit a setting or individual fields. A stored
// value of the wrong type or a database error cannot supply an editable form.
func decodeOptionalSetting(raw []byte, readErr error, key string, defaults any) error {
	if errors.Is(readErr, pgx.ErrNoRows) {
		return nil
	}
	if readErr != nil {
		return readErr
	}
	fields, err := decodeStoredJSONObject(raw, key)
	if err != nil {
		return err
	}
	// The three editable settings use flat JSON objects. encoding/json
	// otherwise accepts null for a scalar and leaves the prefilled value.
	for name, value := range fields {
		if value == nil && nonNullableSettingField(defaults, name) {
			return fmt.Errorf("%s.%s cannot be null", key, name)
		}
	}
	return json.Unmarshal(raw, defaults)
}

func nonNullableSettingField(config any, name string) bool {
	t := reflect.TypeOf(config).Elem()
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		tag, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if !field.IsExported() || tag == "-" {
			continue
		}
		if tag == "" {
			tag = field.Name
		}
		if !strings.EqualFold(tag, name) {
			continue
		}
		switch field.Type.Kind() {
		case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Interface:
			return false
		default:
			return true
		}
	}
	return false
}

func (s *Server) readEditableSetting(ctx context.Context, key string, defaults any) error {
	var raw []byte
	err := s.db.QueryRow(ctx, `select value from system_settings where key=$1`, key).Scan(&raw)
	return decodeOptionalSetting(raw, err, key, defaults)
}

func checkEditableSettingTx(ctx context.Context, tx pgx.Tx, key string, defaults any) error {
	var raw []byte
	err := tx.QueryRow(ctx, `select value from system_settings where key=$1 for update`, key).Scan(&raw)
	return decodeOptionalSetting(raw, err, key, defaults)
}

// The revision is server metadata, never part of the stored JSON. Zero means
// the editor saw defaults and may only create the row.
func revisionedSetting(value any, revision int64) map[string]any {
	fields := map[string]any{}
	raw, _ := json.Marshal(value)
	_ = decodeExactJSON(raw, &fields)
	fields["revision"] = revision
	return fields
}
func readRevisionedSetting(ctx context.Context, db revisionQuery, key string, defaults any) (int64, error) {
	var raw []byte
	var rev int64
	err := db.QueryRow(ctx, `select value,revision from system_settings where key=$1`, key).Scan(&raw, &rev)
	return rev, decodeOptionalSetting(raw, err, key, defaults)
}

func (s *Server) saveEditedSetting(w http.ResponseWriter, r *http.Request, tx pgx.Tx, key string, expected *int64, value, defaults any) {
	if expected == nil || *expected < 0 {
		writeError(w, 400, "expectedRevision is required")
		return
	}
	if key != permissionDefaultsSettingKey {
		if _, ok := requireCurrentWritePermission(w, r, tx, "admin.config.write"); !ok {
			return
		}
	}
	ctx := r.Context()
	fail := func(err error) {
		logCatalogEditorReadFailure("save "+key, err)
		writeAPIError(w, 503, "SETTINGS_UNAVAILABLE", "settings temporarily unavailable", 0, nil)
	}
	current, err := readRevisionedSetting(ctx, tx, key, defaults)
	if err != nil {
		fail(err)
		return
	}
	var next int64
	if current == *expected {
		sql := `update system_settings set value=$2::jsonb,updated_by=$3,updated_at=now() where key=$1 and revision=$4 returning revision`
		args := []any{key, value, currentClaims(r).Subject, current}
		if current == 0 {
			sql = `insert into system_settings(key,value,updated_by) values($1,$2::jsonb,$3) on conflict(key) do nothing returning revision`
			args = args[:3]
		}
		err = tx.QueryRow(ctx, sql, args...).Scan(&next)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			fail(err)
			return
		}
	}
	if next == 0 {
		current, err = readRevisionedSetting(ctx, tx, key, defaults)
		if err != nil {
			fail(err)
			return
		}
		writeAPIError(w, 409, "SETTINGS_CHANGED", "settings changed, reload before saving", 0, map[string]any{"current": revisionedSetting(defaults, current)})
		return
	}
	if err = recordAdminOperation(r, tx, "settings.update", key, 200, map[string]any{"revision": next}); err == nil {
		err = enqueueRequestActivityTx(r, tx)
		if err != nil && key == profileConfigSettingKey {
			writeError(w, 500, "failed to persist profile activity")
			return
		}
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		fail(err)
		return
	}
	s.invalidateSettingsCache(ctx)
	writeJSON(w, 200, revisionedSetting(value, next))
}
