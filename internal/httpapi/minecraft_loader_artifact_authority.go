package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	errMinecraftLoaderArtifactUnavailable          = errors.New("no synchronized Minecraft loader artifact is available")
	errMinecraftLoaderArtifactAuthorityUnavailable = errors.New("Minecraft loader artifact authority is unavailable")
	errMinecraftVersionNotAuthoritative            = errors.New("Minecraft version is not enabled for the selected loader")
)

type minecraftLoaderArtifactSnapshot struct {
	MinecraftVersion string
	Loader           string
	LoaderVersion    string
	SourceURL        string
	ObservedAt       time.Time
}

type minecraftVersionCatalogIdentity struct {
	Loaders []minecraftLoaderCatalogEntry `json:"loaders"`
}

type minecraftLoaderCatalogEntry struct {
	Code     string   `json:"code"`
	Versions []string `json:"versions"`
}

func minecraftVersionCatalogHash(config minecraftVersionConfig) (string, error) {
	normalized, err := normalizeMinecraftVersionConfig(config)
	if err != nil {
		return "", err
	}
	identity := minecraftVersionCatalogIdentity{Loaders: make([]minecraftLoaderCatalogEntry, 0, 3)}
	for _, loader := range normalized.Loaders {
		loaderCode := strings.ToLower(loader.Code)
		if !isMRPackLoader(loaderCode) {
			continue
		}
		versions := append([]string(nil), loader.Versions...)
		sort.Strings(versions)
		identity.Loaders = append(identity.Loaders, minecraftLoaderCatalogEntry{
			Code: loaderCode, Versions: versions,
		})
	}
	sort.Slice(identity.Loaders, func(i, j int) bool { return identity.Loaders[i].Code < identity.Loaders[j].Code })
	raw, err := json.Marshal(identity)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return fmt.Sprintf("%x", digest), nil
}

func normalizedMinecraftVersionCatalog(config minecraftVersionConfig) (minecraftVersionConfig, string, error) {
	normalized, err := normalizeMinecraftVersionConfig(config)
	if err != nil {
		return minecraftVersionConfig{}, "", err
	}
	hash, err := minecraftVersionCatalogHash(normalized)
	return normalized, hash, err
}

func saveManualMinecraftVersionConfig(ctx context.Context, db *pgxpool.Pool, config minecraftVersionConfig) (minecraftVersionConfig, error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return minecraftVersionConfig{}, err
	}
	defer tx.Rollback(ctx)
	// Use the same key as the synchronizer's session lock so an in-flight
	// refresh cannot overwrite a successful manual update with its old snapshot.
	var acquired bool
	if err = tx.QueryRow(ctx, `select pg_try_advisory_xact_lock($1)`, minecraftVersionSyncAdvisoryLockKey).Scan(&acquired); err != nil {
		return minecraftVersionConfig{}, fmt.Errorf("lock Minecraft version configuration: %w", err)
	}
	if !acquired {
		return minecraftVersionConfig{}, errMinecraftVersionSyncInProgress
	}
	current, err := loadMinecraftVersionConfig(ctx, tx)
	if err != nil {
		return minecraftVersionConfig{}, err
	}
	copyMinecraftSyncMetadata(&config, current)
	normalized, hash, err := normalizedMinecraftVersionCatalog(config)
	if err != nil {
		return minecraftVersionConfig{}, err
	}
	old, err := minecraftVersionCatalogHash(current)
	if err != nil {
		return minecraftVersionConfig{}, err
	}
	// Only rebind a verified pair that is in both catalogs. Never resurrect
	// an older generation just because its hash happens to match the new one.
	var loaders, games []string
	for _, l := range normalized.Loaders {
		code := strings.ToLower(l.Code)
		if !isMRPackLoader(code) {
			continue
		}
		for _, game := range l.Versions {
			if minecraftVersionEnabledForLoader(current, game, code) {
				loaders = append(loaders, code)
				games = append(games, game)
			}
		}
	}
	if _, err = tx.Exec(ctx, `delete from minecraft_loader_artifact_versions a where catalog_hash<>$1 or not exists(
 select from unnest($2::text[],$3::text[]) p(loader,game) where a.loader_type=p.loader and a.minecraft_version=p.game)`, old, loaders, games); err != nil {
		return minecraftVersionConfig{}, err
	}
	if old != hash {
		if _, err = tx.Exec(ctx, `update minecraft_loader_artifact_versions set catalog_hash=$1 where catalog_hash=$2`, hash, old); err != nil {
			return minecraftVersionConfig{}, err
		}
	}
	for i := range normalized.LoaderSyncs {
		status := &normalized.LoaderSyncs[i]
		loader := normalized.Loaders[findMinecraftLoader(normalized.Loaders, status.Code)]
		if !isMRPackLoader(status.Code) {
			previous := findMinecraftLoader(current.Loaders, status.Code)
			if previous >= 0 && slices.Equal(current.Loaders[previous].Versions, loader.Versions) {
				continue
			}
			status.VersionCount = 0
		} else {
			if err = tx.QueryRow(ctx, `select count(*) from minecraft_loader_artifact_versions where catalog_hash=$1 and loader_type=$2`, hash, strings.ToLower(status.Code)).Scan(&status.VersionCount); err != nil {
				return minecraftVersionConfig{}, err
			}
			if status.VersionCount == len(loader.Versions) {
				if status.Status == "pending" && status.VersionCount > 0 {
					status.Status = "synced"
				}
				continue
			}
		}
		status.Status = "pending"
		status.Error = ""
		status.LastSyncedAt = ""
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		return minecraftVersionConfig{}, err
	}
	if err = upsertMinecraftVersionConfig(ctx, tx, string(raw)); err != nil {
		return minecraftVersionConfig{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return minecraftVersionConfig{}, err
	}
	return normalized, nil
}

type minecraftVersionTransactionStarter interface {
	Begin(context.Context) (pgx.Tx, error)
}

func saveSynchronizedMinecraftVersionConfig(ctx context.Context, db minecraftVersionTransactionStarter, config minecraftVersionConfig, artifacts []minecraftLoaderArtifactSnapshot) error {
	return saveMinecraftSyncResult(ctx, db, &config, artifacts, nil)
}
func saveMinecraftSyncResult(ctx context.Context, db minecraftVersionTransactionStarter, config *minecraftVersionConfig, artifacts []minecraftLoaderArtifactSnapshot, expected *int64) error {
	normalized, catalogHash, err := normalizedMinecraftVersionCatalog(*config)
	if err != nil {
		return err
	}
	validated, err := validateMinecraftLoaderArtifactSnapshots(normalized, artifacts)
	if err != nil {
		return err
	}
	// A complete, validated artifact set also verifies catalogs supplied without
	// discovery metadata. Preserve any actual discovery failures.
	for i, status := range normalized.LoaderSyncs {
		if loader, ok := pendingArtifactLoader(normalized, status); ok {
			normalized.LoaderSyncs[i].Status = "synced"
			normalized.LoaderSyncs[i].VersionCount = len(loader.Versions)
			normalized.LoaderSyncs[i].LastSyncedAt = normalized.LastSyncedAt
		}
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		return err
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockMinecraftSyncResult(ctx, tx, expected); err != nil {
		return err
	}
	if err = upsertMinecraftVersionConfig(ctx, tx, string(raw)); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `delete from minecraft_loader_artifact_versions where catalog_hash<>$1`, catalogHash); err != nil {
		return err
	}
	if err = storeLoaderArtifacts(ctx, tx, catalogHash, validated); err != nil {
		return err
	}
	if err = tx.QueryRow(ctx, `select revision from system_settings where key=$1`, minecraftVersionsSettingKey).Scan(&normalized.Revision); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	*config = normalized
	return nil
}

func lockMinecraftSyncResult(ctx context.Context, tx pgx.Tx, expected *int64) error {
	var locked bool
	if err := tx.QueryRow(ctx, `select pg_try_advisory_xact_lock($1)`, minecraftVersionSyncAdvisoryLockKey).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		return errMinecraftVersionSyncInProgress
	}
	if expected == nil {
		return nil
	}
	var rev int64
	if err := tx.QueryRow(ctx, `select coalesce((select revision from system_settings where key=$1),0)`, minecraftVersionsSettingKey).Scan(&rev); err != nil {
		return err
	}
	if rev != *expected {
		return errMinecraftVersionSyncInProgress
	}
	return nil
}

func storeLoaderArtifacts(ctx context.Context, tx pgx.Tx, hash string, items []minecraftLoaderArtifactSnapshot) error {
	if len(items) == 0 {
		return nil
	}
	var loaders, games, releases, sources []string
	var observed []time.Time
	for _, a := range items {
		loaders = append(loaders, a.Loader)
		games = append(games, a.MinecraftVersion)
		releases = append(releases, a.LoaderVersion)
		sources = append(sources, a.SourceURL)
		observed = append(observed, a.ObservedAt)
	}
	_, err := tx.Exec(ctx, `insert into minecraft_loader_artifact_versions as a(catalog_hash,loader_type,minecraft_version,loader_version,source_url,observed_at)
 select $1,p.* from unnest($2::text[],$3::text[],$4::text[],$5::text[],$6::timestamptz[]) p
 on conflict(catalog_hash,minecraft_version,loader_type) do update set loader_version=excluded.loader_version,source_url=excluded.source_url,observed_at=excluded.observed_at
 where (a.loader_version,a.source_url) is distinct from (excluded.loader_version,excluded.source_url)`, hash, loaders, games, releases, sources, observed)
	return err
}

// A pending source with no selected versions needs discovery, not an artifact
// refresh. In particular a fresh installation has no system_settings row.
func pendingArtifactLoader(config minecraftVersionConfig, status minecraftLoaderSyncStatus) (minecraftLoaderOption, bool) {
	if status.Status == "pending" && isMRPackLoader(status.Code) {
		if i := findMinecraftLoader(config.Loaders, status.Code); i >= 0 && len(config.Loaders[i].Versions) > 0 {
			return config.Loaders[i], true
		}
	}
	return minecraftLoaderOption{}, false
}

// Pending artifact statuses are the durable work queue. Run under the same
// session lease as discovery but never change an administrator's selections.
func refreshPendingArtifacts(ctx context.Context, db interface {
	minecraftVersionTransactionStarter
	minecraftVersionConfigQueryRower
}, config minecraftVersionConfig, baseline int64) (minecraftVersionConfig, error) {
	hash, err := minecraftVersionCatalogHash(config)
	if err != nil {
		return config, err
	}
	var items []minecraftLoaderArtifactSnapshot
	var failures error
	for i, status := range config.LoaderSyncs {
		loader, ok := pendingArtifactLoader(config, status)
		if !ok {
			continue
		}
		code := strings.ToLower(loader.Code)
		var missing []string
		if err = db.QueryRow(ctx, `select array(select game from unnest($3::text[]) game where not exists(
 select from minecraft_loader_artifact_versions a where a.catalog_hash=$1 and a.loader_type=$2 and a.minecraft_version=game))`, hash, code, loader.Versions).Scan(&missing); err != nil {
			return config, err
		}
		var resolved []minecraftLoaderArtifactSnapshot
		if len(missing) > 0 {
			var e error
			resolved, e = fetchSynchronizedLoaderArtifactVersions(ctx, code, missing, time.Now().UTC())
			if e != nil {
				failures = errors.Join(failures, e)
			}
		}
		items = append(items, resolved...)
		status.VersionCount = len(loader.Versions) - len(missing) + len(resolved)
		if status.VersionCount == len(loader.Versions) {
			status.Status = "synced"
			status.LastSyncedAt = time.Now().UTC().Format(time.RFC3339)
			status.Error = ""
		} else {
			failures = errors.Join(failures, fmt.Errorf("%s has %d unverified loader versions", loader.Code, len(loader.Versions)-status.VersionCount))
		}
		for _, a := range resolved {
			status.SourceURLs = append(status.SourceURLs, a.SourceURL)
			if a.SourceURL == bmclForgeMavenURL || a.SourceURL == bmclNeoForgeMetadataURL || a.SourceURL == bmclNeoForgeLegacyURL {
				status.UsedFallback = true
			}
		}
		status.SourceURLs = uniqueTrimmed(status.SourceURLs, 8)
		if len(status.SourceURLs) > 0 {
			status.SourceURL = status.SourceURLs[0]
		}
		config.LoaderSyncs[i] = status
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return config, err
	}
	defer tx.Rollback(ctx)
	if err = lockMinecraftSyncResult(ctx, tx, &baseline); err != nil {
		return config, err
	}
	if err = storeLoaderArtifacts(ctx, tx, hash, items); err != nil {
		return config, err
	}
	raw, err := json.Marshal(config)
	if err != nil {
		return config, err
	}
	if err = upsertMinecraftVersionConfig(ctx, tx, string(raw)); err != nil {
		return config, err
	}
	return config, errors.Join(tx.Commit(ctx), failures)
}

func upsertMinecraftVersionConfig(ctx context.Context, tx pgx.Tx, raw string) error {
	_, err := tx.Exec(ctx, `insert into system_settings (key,value,updated_at) values ($1,$2::jsonb,now())
		on conflict (key) do update set value=excluded.value,updated_at=now() where system_settings.value is distinct from excluded.value`, minecraftVersionsSettingKey, raw)
	if err != nil {
		return fmt.Errorf("save Minecraft version configuration: %w", err)
	}
	return nil
}

func validateMinecraftLoaderArtifactSnapshots(config minecraftVersionConfig, artifacts []minecraftLoaderArtifactSnapshot) ([]minecraftLoaderArtifactSnapshot, error) {
	required := make(map[string]bool)
	for _, loader := range config.Loaders {
		loaderCode := strings.ToLower(strings.TrimSpace(loader.Code))
		if !isMRPackLoader(loaderCode) {
			continue
		}
		for _, version := range loader.Versions {
			required[loaderCode+"\x00"+version] = false
		}
	}
	validated := make([]minecraftLoaderArtifactSnapshot, 0, len(artifacts))
	for _, artifact := range artifacts {
		artifact.MinecraftVersion = strings.TrimSpace(artifact.MinecraftVersion)
		artifact.Loader = strings.ToLower(strings.TrimSpace(artifact.Loader))
		artifact.LoaderVersion = strings.TrimSpace(artifact.LoaderVersion)
		artifact.SourceURL = strings.TrimSpace(artifact.SourceURL)
		key := artifact.Loader + "\x00" + artifact.MinecraftVersion
		seen, exists := required[key]
		if !exists {
			return nil, fmt.Errorf("loader artifact %s/%s is outside the synchronized catalog", artifact.Loader, artifact.MinecraftVersion)
		}
		if seen {
			return nil, fmt.Errorf("duplicate loader artifact %s/%s", artifact.Loader, artifact.MinecraftVersion)
		}
		if artifact.LoaderVersion == "" || len(artifact.LoaderVersion) > 160 || artifact.SourceURL == "" || len(artifact.SourceURL) > 2000 || artifact.ObservedAt.IsZero() {
			return nil, fmt.Errorf("loader artifact %s/%s has incomplete provenance", artifact.Loader, artifact.MinecraftVersion)
		}
		required[key] = true
		validated = append(validated, artifact)
	}
	for key, present := range required {
		if !present {
			parts := strings.SplitN(key, "\x00", 2)
			return nil, fmt.Errorf("synchronized catalog has no loader artifact for %s/%s", parts[0], parts[1])
		}
	}
	return validated, nil
}

func isMRPackLoader(loader string) bool {
	switch strings.ToLower(strings.TrimSpace(loader)) {
	case "neoforge", "fabric", "forge":
		return true
	default:
		return false
	}
}

func resolveSynchronizedMRPackLoaderVersion(ctx context.Context, db *pgxpool.Pool, minecraftVersion, loader string) (string, error) {
	minecraftVersion = strings.TrimSpace(minecraftVersion)
	loader = strings.ToLower(strings.TrimSpace(loader))
	if minecraftVersion == "" || !isMRPackLoader(loader) {
		return "", errMinecraftLoaderArtifactUnavailable
	}
	config, err := loadMinecraftVersionConfig(ctx, db)
	if err != nil {
		return "", err
	}
	if !minecraftVersionEnabledForLoader(config, minecraftVersion, loader) {
		return "", fmt.Errorf("%w: %w for %s/%s", errMinecraftVersionNotAuthoritative,
			errMinecraftLoaderArtifactUnavailable, loader, minecraftVersion)
	}
	catalogHash, err := minecraftVersionCatalogHash(config)
	if err != nil {
		return "", fmt.Errorf("%w: hash current catalog: %v", errMinecraftLoaderArtifactAuthorityUnavailable, err)
	}
	var loaderVersion string
	err = db.QueryRow(ctx, `select loader_version from minecraft_loader_artifact_versions
		where catalog_hash=$1 and minecraft_version=$2 and loader_type=$3`, catalogHash, minecraftVersion, loader).Scan(&loaderVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("%w for %s/%s", errMinecraftLoaderArtifactUnavailable, loader, minecraftVersion)
	}
	if err != nil {
		return "", fmt.Errorf("%w: read %s/%s: %v", errMinecraftLoaderArtifactAuthorityUnavailable, loader, minecraftVersion, err)
	}
	if loaderVersion = strings.TrimSpace(loaderVersion); loaderVersion == "" {
		return "", fmt.Errorf("%w: empty version for %s/%s", errMinecraftLoaderArtifactAuthorityUnavailable, loader, minecraftVersion)
	}
	return loaderVersion, nil
}

func minecraftVersionEnabledForLoader(config minecraftVersionConfig, minecraftVersion, loader string) bool {
	if !validMinecraftVersionCode(minecraftVersion) {
		return false
	}
	registered := false
	for _, version := range config.Versions {
		if version.Code == minecraftVersion {
			registered = true
			break
		}
	}
	if !registered {
		return false
	}
	for _, option := range config.Loaders {
		if !strings.EqualFold(option.Code, loader) {
			continue
		}
		for _, enabledVersion := range option.Versions {
			if enabledVersion == minecraftVersion {
				return true
			}
		}
		return false
	}
	return false
}
