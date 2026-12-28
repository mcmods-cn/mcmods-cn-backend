package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type automationCheckpoint struct {
	GitHubPage int               `json:"githubPage,omitempty"`
	Receipts   map[string]string `json:"receipts,omitempty"`
	Failed     []string          `json:"failed,omitempty"`
	Summary    map[string]any    `json:"summary,omitempty"`
	Offset     int               `json:"offset,omitempty"`
	Anchor     string            `json:"anchor,omitempty"`
	Revisit    bool              `json:"revisit,omitempty"`
}

func (p automationCheckpoint) more() bool {
	return p.GitHubPage > 0 || p.Offset > 0 || p.Anchor != "" || p.Revisit
}

// Workers without an HTTP response cache still enforce the same response limits.
func (s *Server) providerPayload(ctx context.Context, key string, load func(context.Context) ([]byte, error)) ([]byte, error) {
	if s.cache == nil {
		return load(ctx)
	}
	return s.cache.GetOrLoad(ctx, key, load)
}

func (worker *ProjectAutomationWorker) loadModrinthBatch(ctx context.Context, job projectAutomationJob, cfg modImportConfig) ([]modrinthProjectVersion, error) {
	m := job.Manifest
	if m.Versions == nil {
		client, err := newProviderHTTPClient(time.Duration(cfg.RequestTimeoutSeconds)*time.Second, cfg.Modrinth.BaseURL)
		if err != nil {
			return nil, err
		}
		var raw []modrinthProjectVersion
		if err = getProviderJSONLimited(ctx, client, cfg.Modrinth.BaseURL+"/project/"+url.PathEscape(job.ExternalID)+"/version", publicProviderHeaders(cfg.UserAgent), projectFileProviderJSONLimit, &raw); err != nil {
			return nil, err
		}
		if len(raw) > projectFileMaximumModrinthVersions {
			return nil, errModrinthBulkLimit
		}
		m.Versions = make([]string, len(raw))
		for i, v := range raw {
			m.Versions[len(raw)-1-i] = v.ID
		}
		if err = validateModrinthProjectFileManifest(m); err != nil {
			return nil, err
		}
		return worker.modrinthPage(ctx, job, cfg, m, raw)
	}
	return worker.modrinthPage(ctx, job, cfg, m, nil)
}

func (worker *ProjectAutomationWorker) modrinthPage(ctx context.Context, job projectAutomationJob, cfg modImportConfig, m modrinthProjectFileManifest, raw []modrinthProjectVersion) ([]modrinthProjectVersion, error) {
	if m.ID != job.ExternalID {
		return nil, errInvalidAutomationSource
	}
	start := 0
	if job.Checkpoint.Anchor != "" {
		start = modrinthManifestPosition(m, job.Checkpoint.Anchor)
		// A removed anchor invalidates the old offset. Restart idempotently.
		if start < 0 {
			start = 0
		}
	}
	if start >= len(m.Versions) {
		return nil, nil
	}
	end := min(start+projectFileMaximumBatchFiles/projectFileMaximumFilesPerVersion, len(m.Versions))
	ids := slices.Clone(m.Versions[len(m.Versions)-end : len(m.Versions)-start])
	slices.Reverse(ids)
	var err error
	var page []modrinthProjectVersion
	if raw == nil {
		for {
			page, err = worker.server.cachedModrinthProjectVersions(ctx, ids, cfg)
			if !errors.Is(err, errProviderResponseTooLarge) || len(ids) == 1 {
				break
			}
			ids = ids[:len(ids)/2]
			end = start + len(ids)
		}
	} else {
		page = raw[start:end]
		err = validateModrinthProjectVersionBatch(page, ids)
	}
	if err != nil {
		return nil, err
	}
	byID := make(map[string]modrinthProjectVersion, len(page))
	for _, v := range page {
		if v.ProjectID != job.ExternalID && (raw == nil || v.ProjectID != "") {
			return nil, errInvalidAutomationSource
		}
		byID[v.ID] = v
	}
	ordered := make([]modrinthProjectVersion, 0, len(page))
	for _, id := range ids {
		if v, ok := byID[id]; ok {
			ordered = append(ordered, v)
		}
	}
	if job.Next != nil && end < len(m.Versions) {
		job.Next.Anchor = m.Versions[len(m.Versions)-end-1]
	}
	return ordered, nil
}

func (s *Server) findModrinthExportFiles(ctx context.Context, id, game, loader string, cfg modImportConfig) ([]providerProjectFile, error) {
	m, err := s.cachedModrinthProjectFileManifest(ctx, id, cfg)
	if err != nil {
		return nil, err
	}
	if m.ID != id {
		return nil, errInvalidAutomationSource
	}
	var best *providerProjectFile
	var evidence []providerProjectFile
	for end := len(m.Versions); end > 0; {
		start := max(0, end-projectFileMaximumBatchFiles/projectFileMaximumFilesPerVersion)
		page, err := s.cachedModrinthProjectVersions(ctx, m.Versions[start:end], cfg)
		for errors.Is(err, errProviderResponseTooLarge) && end-start > 1 {
			start = end - (end-start)/2
			page, err = s.cachedModrinthProjectVersions(ctx, m.Versions[start:end], cfg)
		}
		if err != nil {
			return nil, err
		}
		for _, v := range page {
			if v.ProjectID != id || !publicModrinthVersionStatus(v.Status) || !containsFold(v.GameVersions, game) {
				continue
			}
			for _, file := range modrinthVersionProjectFiles(v, id) {
				if !containsFold(file.Loaders, loader) {
					if len(evidence) == 0 {
						evidence = []providerProjectFile{file}
					}
					continue
				}
				_, badPath := portableMRPackFilePathKey("mods/" + file.FileName)
				if badPath != nil || file.SHA1 == "" || file.SHA512 == "" || file.SizeBytes <= 0 || !verifiedModrinthDownloadURL(file.DirectURL, id, file.ProviderVersionID) {
					evidence = []providerProjectFile{file}
					continue
				}
				if best == nil || favoriteFilePreferred(file, *best) {
					best = &file
				}
			}
		}
		if best != nil && best.Primary && best.ReleaseChannel == "release" {
			break
		}
		end = start
	}
	if best != nil {
		return []providerProjectFile{*best}, nil
	}
	return evidence, nil
}

func forgeFileBatch(ctx context.Context, job projectAutomationJob, cfg modImportConfig) ([]providerProjectFile, error) {
	id, err := strconv.ParseInt(job.ExternalID, 10, 64)
	if err != nil || id <= 0 {
		return nil, errInvalidAutomationSource
	}
	client, err := newProviderHTTPClient(time.Duration(cfg.RequestTimeoutSeconds)*time.Second, cfg.CurseForge.BaseURL)
	if err != nil {
		return nil, err
	}
	headers := providerCredentialHeaders(cfg.UserAgent, "curseforge", cfg.CurseForge.BaseURL, "", cfg.CurseForge.APIKey)
	offset := max(job.Checkpoint.Offset, 0)
	const size = projectAutomationMaxFilesPerRun
	var response struct {
		Data       []curseForgeProjectFile         `json:"data"`
		Pagination struct{ Index, TotalCount int } `json:"pagination"`
	}
	endpoint := fmt.Sprintf("%s/mods/%d/files?index=%d&pageSize=%d", cfg.CurseForge.BaseURL, id, offset, size+1)
	if err = getProviderJSONLimited(ctx, client, endpoint, headers, projectFileProviderJSONLimit, &response); err != nil {
		return nil, err
	}
	n := len(response.Data)
	if n > size+1 || response.Pagination.TotalCount > 0 && response.Pagination.Index != offset || n == 0 && response.Pagination.TotalCount > offset {
		return nil, errors.New("inconsistent CurseForge page")
	}
	if job.Checkpoint.Anchor != "" && (n == 0 || strconv.FormatInt(response.Data[0].ID, 10) != job.Checkpoint.Anchor) {
		if job.Next != nil {
			job.Next.Revisit = true
		}
		return nil, nil
	}
	files := make([]providerProjectFile, 0, min(n, size))
	seen := map[int64]bool{}
	for i, f := range response.Data {
		if f.ModID != id || f.ID <= 0 || seen[f.ID] {
			return nil, errInvalidAutomationSource
		}
		seen[f.ID] = true
		if i == size {
			if job.Next != nil {
				job.Next.Offset = offset + i
				job.Next.Anchor = strconv.FormatInt(f.ID, 10)
			}
			break
		}
		files = append(files, curseForgeProviderProjectFile(f, job.ProjectType))
	}
	if job.Next != nil && n <= size && response.Pagination.TotalCount > offset+n {
		job.Next.Offset = offset + n
	}
	return files, nil
}

func (worker *ProjectAutomationWorker) forgeReleases(ctx context.Context, job projectAutomationJob, cfg modImportConfig, files []providerProjectFile) ([]projectAutomationRelease, error) {
	key := projectFileProviderCacheKey("curseforge", "releases", job.ExternalID, cfg)
	result := make([]projectAutomationRelease, len(files))
	ids, stamps := make([]string, len(files)), make([]string, len(files))
	index := map[string]int{}
	for i, f := range files {
		ids[i], index[f.ID] = f.ID, i
		data, _ := json.Marshal([]any{f.ProviderVersionID, f.PublishedAt, f.VersionName, f.SHA1, f.SizeBytes, f.GameVersions, f.Loaders})
		stamps[i] = fmt.Sprintf("%x", sha256.Sum256(data))
		result[i] = projectAutomationRelease{ID: f.ID, Version: firstNonEmpty(f.VersionName, f.FileName), PublishedAt: f.PublishedAt, GameVersions: f.GameVersions, Loaders: f.Loaders, Files: []providerProjectFile{f}, URL: strings.TrimRight(job.SourceURL, "/") + "/files/" + f.ID}
	}
	rows, err := worker.server.db.Query(ctx, `select file_id,coalesce(body,''),last_error from project_release_cache
 join unnest($2::text[],$3::text[]) as input(file_id,source_version) using(file_id,source_version)
 where source_key=$1 and next_check_at>now() and last_error=''`, key, ids, stamps)
	if err != nil {
		return nil, err
	}
	hit := make([]bool, len(files))
	for rows.Next() {
		var id, body, issue string
		if err = rows.Scan(&id, &body, &issue); err != nil {
			rows.Close()
			return nil, err
		}
		i := index[id]
		hit[i], result[i].Body, result[i].Issue = true, body, issue
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	client, err := newProviderHTTPClient(time.Duration(cfg.RequestTimeoutSeconds)*time.Second, cfg.CurseForge.BaseURL)
	if err != nil {
		return nil, err
	}
	headers := providerCredentialHeaders(cfg.UserAgent, "curseforge", cfg.CurseForge.BaseURL, "", cfg.CurseForge.APIKey)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	requests := make(chan int)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range requests {
				var response struct {
					Data *string `json:"data"`
				}
				endpoint := cfg.CurseForge.BaseURL + "/mods/" + job.ExternalID + "/files/" + ids[i] + "/changelog"
				if e := getProviderJSONLimited(ctx, client, endpoint, headers, projectFileProviderJSONLimit, &response); e != nil {
					result[i].Issue = "changelog fetch failed"
				} else if response.Data == nil || utf8.RuneCountInString(*response.Data) > 200000 || strings.ContainsRune(*response.Data, 0) {
					result[i].Issue = "invalid changelog"
				} else {
					result[i].Body = *response.Data
				}
			}
		}()
	}
	var pending []int
	for i := range files {
		if !hit[i] {
			pending = append(pending, i)
		}
	}
	for pos, i := range pending {
		if pos > 0 {
			select {
			case <-ctx.Done():
				close(requests)
				wg.Wait()
				return nil, ctx.Err()
			case <-ticker.C:
			}
		}
		select {
		case requests <- i:
		case <-ctx.Done():
			close(requests)
			wg.Wait()
			return nil, ctx.Err()
		}
	}
	close(requests)
	wg.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if len(pending) > 0 {
		var batchIDs, versions, bodies, issues []string
		for _, i := range pending {
			batchIDs = append(batchIDs, ids[i])
			versions = append(versions, stamps[i])
			bodies = append(bodies, result[i].Body)
			issues = append(issues, result[i].Issue)
		}
		_, err = worker.server.db.Exec(ctx, `insert into project_release_cache as old(source_key,file_id,source_version,body,last_error,next_check_at,failures)
  select $1,id,stamp,body,issue,now()+case when issue='' then interval '24 hours' else interval '5 minutes' end,(issue<>'')::int
  from unnest($2::text[],$3::text[],$4::text[],$5::text[]) q(id,stamp,body,issue)
  on conflict(source_key,file_id) do update set source_version=excluded.source_version,body=excluded.body,last_error=excluded.last_error,
  failures=case when excluded.failures=0 then 0 else least(12,old.failures+1) end,
  next_check_at=case when excluded.failures=0 then excluded.next_check_at else now()+interval '5 minutes'*(1+least(12,old.failures)) end`,
			key, batchIDs, versions, bodies, issues)
	}
	return result, err
}

// Store cumulative progress only when the page checkpoint commits. A retry
// after an interrupted batch never adds its counters twice.
func accumulateAutomationResult(previous, current map[string]any) map[string]any {
	if current == nil {
		current = map[string]any{}
	}
	number := func(value any) int64 {
		switch v := value.(type) {
		case float64:
			return int64(v)
		case int:
			return int64(v)
		case int64:
			return v
		}
		return 0
	}
	for _, key := range []string{"relationsAdded", "created", "updated", "unchanged", "manualOverrideConflicts", "skippedUnknownMinecraftVersions", "queuedForScan", "scanFailures", "needsReview", "existing", "awaitingScan"} {
		if value, exists := previous[key]; exists {
			current[key] = number(value) + number(current[key])
		}
	}
	if previous["partial"] == true {
		current["partial"] = true
	}
	for _, key := range []string{"unmappedVersions", "unmappedLoaders", "versionsSeen", "loadersSeen"} {
		if previous[key] == nil {
			continue
		}
		var merged []string
		for _, values := range []any{previous[key], current[key]} {
			switch v := values.(type) {
			case []string:
				merged = append(merged, v...)
			case []any:
				for _, item := range v {
					if str, ok := item.(string); ok {
						merged = append(merged, str)
					}
				}
			}
		}
		current[key] = uniqueTrimmed(merged, 500)
	}
	if issues, ok := current["releaseIssues"].(map[string]string); ok {
		current["failedReleases"] = number(previous["failedReleases"]) + int64(len(issues))
		if prior, ok := previous["releaseIssues"].(map[string]any); ok {
			for id, issue := range prior {
				if len(issues) >= 100 {
					break
				}
				if msg, ok := issue.(string); ok {
					issues[id] = msg
				}
			}
		}
	}
	return current
}
