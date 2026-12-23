package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	maxModpackArchiveBytes = int64(1 << 30)
	maxModpackIndexBytes   = int64(32 << 20)
	maxModpackArchiveFiles = 4096
	maxModpackIndexFiles   = 2000
	maxModpackCentralBytes = uint64(8 << 20)
	externalModpackLocale  = "und"
)

type modrinthVersionFile struct {
	URL      string `json:"url"`
	Filename string `json:"filename"`
	Primary  bool   `json:"primary"`
	Size     int64  `json:"size"`
}

type modrinthVersion struct {
	ID            string                `json:"id"`
	Name          string                `json:"name"`
	VersionNumber string                `json:"version_number"`
	VersionType   string                `json:"version_type"`
	Status        string                `json:"status"`
	DatePublished time.Time             `json:"date_published"`
	GameVersions  []string              `json:"game_versions"`
	Loaders       []string              `json:"loaders"`
	Files         []modrinthVersionFile `json:"files"`
}

type curseForgePackFile struct {
	ID                  int64     `json:"id"`
	DisplayName         string    `json:"displayName"`
	FileName            string    `json:"fileName"`
	DownloadURL         string    `json:"downloadUrl"`
	GameVersions        []string  `json:"gameVersions"`
	ReleaseType         int       `json:"releaseType"`
	FileStatus          int       `json:"fileStatus"`
	IsAvailable         bool      `json:"isAvailable"`
	IsServerPack        bool      `json:"isServerPack"`
	ExposeAsAlternative bool      `json:"exposeAsAlternative"`
	ParentProjectFileID int64     `json:"parentProjectFileId"`
	FileDate            time.Time `json:"fileDate"`
}

type modrinthPackIndex struct {
	FormatVersion int                `json:"formatVersion"`
	Game          string             `json:"game"`
	VersionID     string             `json:"versionId"`
	Name          string             `json:"name"`
	Dependencies  map[string]string  `json:"dependencies"`
	Files         []modrinthPackFile `json:"files"`
}

type modrinthPackFile struct {
	Path      string   `json:"path"`
	Downloads []string `json:"downloads"`
	Env       *struct {
		Client string `json:"client"`
		Server string `json:"server"`
	} `json:"env"`
}

type curseForgePackManifest struct {
	Minecraft struct {
		Version    string `json:"version"`
		ModLoaders []struct {
			ID      string `json:"id"`
			Primary bool   `json:"primary"`
		} `json:"modLoaders"`
	} `json:"minecraft"`
	ManifestType    string                `json:"manifestType"`
	ManifestVersion int                   `json:"manifestVersion"`
	Name            string                `json:"name"`
	Version         string                `json:"version"`
	Files           []curseForgePackEntry `json:"files"`
}
type curseForgePackEntry struct {
	ProjectID int64 `json:"projectID"`
	FileID    int64 `json:"fileID"`
	Required  bool  `json:"required"`
}

// Archive requests remain separate from credentialed metadata API requests.
// Production callers always supply newProviderDownloadHTTPClient; the private
// dependency permits complete Worker tests against an owned verified TLS peer.
type modpackArchiveHTTPClientFactory func(time.Duration, string, ...string) (*http.Client, error)

func importModrinthModpack(ctx context.Context, client *http.Client, cfg modImportConfig, reference string) (createModpackRequest, error) {
	return importModrinthModpackWithArchiveClientFactory(ctx, client, cfg, reference, newProviderDownloadHTTPClient)
}

func importModrinthModpackWithArchiveClientFactory(ctx context.Context, client *http.Client, cfg modImportConfig, reference string, archiveClient modpackArchiveHTTPClientFactory) (createModpackRequest, error) {
	snapshot, err := loadModrinthProviderSnapshot(ctx, client, cfg, reference)
	if err != nil {
		return createModpackRequest{}, err
	}
	project := snapshot.Project
	if project.ProjectType != "modpack" {
		return createModpackRequest{}, errors.New("该 Modrinth 项目不是整合包")
	}
	version, archive, err := selectModrinthPackArchive(snapshot.Versions)
	if err != nil {
		return createModpackRequest{}, err
	}
	var index modrinthPackIndex
	if err = readProviderPack(ctx, archive.URL, cfg.RequestTimeoutSeconds, archiveClient, cfg.Modrinth.BaseURL, "modrinth.index.json", &index); err != nil {
		return createModpackRequest{}, fmt.Errorf("读取 modrinth.index.json 失败: %w", err)
	}
	if index.Game != "minecraft" || index.FormatVersion != 1 {
		return createModpackRequest{}, errors.New("unsupported Modrinth pack game or format version (expected minecraft version 1)")
	}
	if len(index.Files) > maxModpackIndexFiles {
		return createModpackRequest{}, fmt.Errorf("modrinth.index.json contains more than %d files", maxModpackIndexFiles)
	}
	categoryValues := append(append([]string{}, project.Categories...), project.AdditionalCategories...)
	loaders, minecraftVersions, err := modrinthPackCompatibility(version, index)
	if err != nil {
		return createModpackRequest{}, err
	}
	var suggested []string
	if len(loaders) == 0 {
		suggested = normalizeLoaders(project.Loaders)
	}
	return createModpackRequest{
		SiteID:          modSiteIDBase(project.Slug),
		PrimaryName:     project.Title,
		Summary:         project.Description,
		DefaultLocale:   externalModpackLocale,
		Environment:     modpackEnvironmentFromSides(project.ClientSide, project.ServerSide),
		PrimaryCategory: primaryModpackCategoryFromExternal(categoryValues),
		PackType:        modpackTypeFromExternal(categoryValues),
		PackagingMethod: "modrinth",
		Compatibilities: compatibilitiesForLoaders(loaders, minecraftVersions),
		Tags:            modpackCategoriesFromExternal(categoryValues),
		SearchKeywords:  uniqueTrimmed([]string{project.Slug, index.Name, index.VersionID}, 80),
		Authors:         snapshot.Authors,
		OfficialStatus:  statusFromExternal(project.Status, false),
		SourceStatus:    sourceStatusFromLicense(project.License.ID),
		OriginalLicense: originalExternalLicense(project.License.ID), License: normalizeExternalLicense(project.License.ID),
		ModrinthProjectID: project.ID,
		IconURL:           project.IconURL,
		BodyMarkdown:      project.Body,
		SubmissionMethod:  "modrinth",
		Mods:              modrinthIndexMods(index),
		ImportSelection: &modpackImportSelection{
			SuggestedLoaders: suggested, Provider: "modrinth", ProjectID: project.ID, VersionID: version.ID, VersionName: firstNonEmpty(version.Name, version.VersionNumber),
			FileName: archive.Filename, ReleaseType: "release", PublishedAt: version.DatePublished.UTC().Format(time.RFC3339),
		},
		Links: compactLinks([]modLinkPayload{
			{Type: "modrinth", URL: "https://modrinth.com/modpack/" + project.Slug},
			externalSourceLink(project.SourceURL),
			{Type: "wiki", URL: project.WikiURL},
			{Type: "issue", URL: project.IssuesURL},
			{Type: "discord", URL: project.DiscordURL},
		}),
	}, nil
}

func selectModrinthPackArchive(versions []modrinthVersion) (modrinthVersion, modrinthVersionFile, error) {
	type candidate struct {
		version modrinthVersion
		file    modrinthVersionFile
	}
	candidates := make([]candidate, 0)
	for _, version := range versions {
		if !strings.EqualFold(version.VersionType, "release") || !strings.EqualFold(version.Status, "listed") || version.DatePublished.IsZero() {
			continue
		}
		for _, file := range version.Files {
			if !file.Primary || !strings.EqualFold(filepath.Ext(file.Filename), ".mrpack") || !validProviderDownloadURL(file.URL) {
				continue
			}
			candidates = append(candidates, candidate{version: version, file: file})
		}
	}
	sort.Slice(candidates, func(left, right int) bool {
		if !candidates[left].version.DatePublished.Equal(candidates[right].version.DatePublished) {
			return candidates[left].version.DatePublished.After(candidates[right].version.DatePublished)
		}
		if candidates[left].version.ID != candidates[right].version.ID {
			return candidates[left].version.ID > candidates[right].version.ID
		}
		if candidates[left].file.Filename != candidates[right].file.Filename {
			return candidates[left].file.Filename < candidates[right].file.Filename
		}
		return candidates[left].file.URL < candidates[right].file.URL
	})
	if len(candidates) == 0 {
		return modrinthVersion{}, modrinthVersionFile{}, errors.New("没有已列出的正式 Modrinth 主 mrpack 文件")
	}
	return candidates[0].version, candidates[0].file, nil
}

func modrinthPackCompatibility(version modrinthVersion, index modrinthPackIndex) ([]string, []string, error) {
	var loaders []string
	metadata := normalizeLoaders(version.Loaders)
	for _, dep := range slices.Sorted(maps.Keys(index.Dependencies)) {
		if strings.TrimSpace(index.Dependencies[dep]) == "" {
			continue
		}
		for _, loader := range normalizeLoaders([]string{strings.TrimSuffix(dep, "-loader")}) {
			if len(metadata) > 0 && !slices.Contains(metadata, loader) {
				return nil, nil, fmt.Errorf("archive loader %s conflicts with version loaders %v", loader, metadata)
			}
			loaders = append(loaders, loader)
		}
	}
	if len(loaders) == 0 {
		loaders = metadata
	}
	versions := uniqueTrimmed(version.GameVersions, 500)
	if mc := strings.TrimSpace(index.Dependencies["minecraft"]); mc != "" {
		if len(versions) > 0 && !slices.Contains(versions, mc) {
			return nil, nil, fmt.Errorf("archive Minecraft %s conflicts with version metadata", mc)
		}
		versions = []string{mc}
	}
	return uniqueTrimmed(loaders, 30), versions, nil
}

func modrinthIndexMods(index modrinthPackIndex) []modpackModPayload {
	mods := make([]modpackModPayload, 0, len(index.Files))
	for _, file := range index.Files {
		archivePath := strings.ReplaceAll(file.Path, "\\", "/")
		if !strings.HasPrefix(archivePath, "mods/") {
			continue
		}
		name := path.Base(archivePath)
		projectID, versionID, trustedIdentity := consistentModrinthDownloadIdentity(file.Downloads)
		identifier := ""
		if !trustedIdentity {
			projectID, versionID = "", ""
			identifier = strings.TrimSuffix(name, path.Ext(name))
		}
		// The format uses env overrides only for files with a side restriction.
		clientRequired, serverRequired := true, true
		if file.Env != nil {
			clientRequired, serverRequired = sideRequired(file.Env.Client), sideRequired(file.Env.Server)
		}
		mods = append(mods, modpackModPayload{
			ModName: name, Provider: "modrinth", ProviderProjectID: projectID,
			ProviderVersionID: versionID, Identifier: identifier, FileName: name,
			ClientRequired: clientRequired, ServerRequired: serverRequired,
		})
	}
	return mods
}

func importCurseForgeModpack(ctx context.Context, client *http.Client, cfg modImportConfig, reference string) (createModpackRequest, error) {
	return importCurseForgeModpackWithArchiveClientFactory(ctx, client, cfg, reference, newProviderDownloadHTTPClient)
}

func importCurseForgeModpackWithArchiveClientFactory(ctx context.Context, client *http.Client, cfg modImportConfig, reference string, archiveClient modpackArchiveHTTPClientFactory) (createModpackRequest, error) {
	headers := providerCredentialHeaders(cfg.UserAgent, "curseforge", cfg.CurseForge.BaseURL, "", cfg.CurseForge.APIKey)
	snapshot, err := loadCurseForgeProviderSnapshot(ctx, client, cfg, headers, 4471, reference)
	if err != nil {
		return createModpackRequest{}, err
	}
	project := snapshot.Project
	selected, err := loadCurseForgePackFile(ctx, client, cfg, project.ID, headers)
	if err != nil {
		return createModpackRequest{}, err
	}
	if selected.DownloadURL == "" {
		selected.DownloadURL, err = sCurseForgeDownloadURL(ctx, client, cfg, project.ID, selected.ID, headers)
		if err != nil {
			return createModpackRequest{}, fmt.Errorf("读取 CurseForge 整合包下载地址失败: %w", err)
		}
	}
	if !validProviderDownloadURL(selected.DownloadURL) {
		return createModpackRequest{}, errors.New("CurseForge 未返回安全的整合包下载地址")
	}
	var manifest curseForgePackManifest
	if err = readProviderPack(ctx, selected.DownloadURL, cfg.RequestTimeoutSeconds, archiveClient, cfg.CurseForge.BaseURL, "manifest.json", &manifest); err != nil {
		return createModpackRequest{}, fmt.Errorf("读取 CurseForge manifest.json 失败: %w", err)
	}
	if err = validateCurseForgePackManifest(manifest); err != nil {
		return createModpackRequest{}, err
	}
	if len(manifest.Files) > maxModpackIndexFiles {
		return createModpackRequest{}, fmt.Errorf("CurseForge manifest contains more than %d files", maxModpackIndexFiles)
	}
	compatibilities := curseForgePackCompatibilities(manifest, selected.GameVersions)
	categoryValues := make([]string, 0, len(project.Categories)*2)
	for _, category := range project.Categories {
		categoryValues = append(categoryValues, category.Name, category.Slug)
	}
	mods := make([]modpackModPayload, 0, len(manifest.Files))
	for _, file := range manifest.Files {
		mods = append(mods, modpackModPayload{Provider: "curseforge", ProviderProjectID: strconv.FormatInt(file.ProjectID, 10),
			ProviderVersionID: strconv.FormatInt(file.FileID, 10), ClientRequired: file.Required, ServerRequired: file.Required})
	}
	return createModpackRequest{
		SiteID: modSiteIDBase(project.Slug), PrimaryName: project.Name, Summary: project.Summary, DefaultLocale: externalModpackLocale,
		Environment: "bothRequired", PrimaryCategory: primaryModpackCategoryFromExternal(categoryValues),
		PackType: modpackTypeFromExternal(categoryValues), PackagingMethod: "curseforge", Compatibilities: compatibilities,
		Tags: modpackCategoriesFromExternal(categoryValues), SearchKeywords: uniqueTrimmed([]string{project.Slug, manifest.Name, manifest.Version}, 80),
		Authors: curseForgeAuthors(project), OfficialStatus: statusFromExternal("active", !project.IsAvailable), SourceStatus: "unknown", License: "Custom",
		CurseForgeProjectID: strconv.FormatInt(project.ID, 10), IconURL: project.Logo.ThumbnailURL,
		BodyMarkdown: htmlToMarkdown(snapshot.DescriptionHTML), SubmissionMethod: "curseforge", Mods: mods,
		ImportSelection: &modpackImportSelection{
			Provider: "curseforge", ProjectID: strconv.FormatInt(project.ID, 10), VersionID: strconv.FormatInt(selected.ID, 10),
			VersionName: selected.DisplayName, FileID: strconv.FormatInt(selected.ID, 10), FileName: selected.FileName,
			ReleaseType: "release", PublishedAt: selected.FileDate.UTC().Format(time.RFC3339),
		},
		Links: compactLinks([]modLinkPayload{{Type: "curseforge", URL: project.Links.WebsiteURL}, externalSourceLink(project.Links.SourceURL),
			{Type: "wiki", URL: project.Links.WikiURL}, {Type: "issue", URL: project.Links.IssuesURL}}),
	}, nil
}

func selectCurseForgePackFile(files []curseForgePackFile) (curseForgePackFile, error) {
	candidates := make([]curseForgePackFile, 0, len(files))
	for _, file := range files {
		if file.ID <= 0 || file.ReleaseType != 1 || file.FileStatus != 4 || !file.IsAvailable || file.IsServerPack ||
			file.ExposeAsAlternative || file.ParentProjectFileID != 0 || file.FileDate.IsZero() || !strings.EqualFold(filepath.Ext(file.FileName), ".zip") {
			continue
		}
		candidates = append(candidates, file)
	}
	sort.Slice(candidates, func(left, right int) bool {
		if !candidates[left].FileDate.Equal(candidates[right].FileDate) {
			return candidates[left].FileDate.After(candidates[right].FileDate)
		}
		if candidates[left].ID != candidates[right].ID {
			return candidates[left].ID > candidates[right].ID
		}
		return candidates[left].FileName < candidates[right].FileName
	})
	if len(candidates) == 0 {
		return curseForgePackFile{}, errors.New("CurseForge 整合包没有已批准的正式主文件")
	}
	return candidates[0], nil
}

func modpackCategoriesFromExternal(values []string) []string {
	joined := strings.ToLower(strings.Join(values, " "))
	mapping := map[string][]string{
		"technology":   {"technology", "tech", "automation"},
		"magic":        {"magic"},
		"adventure":    {"adventure", "exploration"},
		"building":     {"building", "decoration"},
		"map":          {"map-based", "map based"},
		"quests":       {"quest"},
		"optimization": {"optimization", "performance"},
		"hardcore":     {"hardcore", "expert"},
		"casual":       {"casual"},
		"large":        {"large", "kitchen sink"},
		"lightweight":  {"lightweight", "light pack", "vanilla+"},
		"story":        {"story", "storyline"},
		"kitchen_sink": {"kitchen sink", "kitchen-sink"},
		"skyblock":     {"skyblock", "sky block"},
		"pvp":          {"pvp"},
		"chinese":      {"chinese", "国创"},
	}
	result := make([]string, 0, len(mapping))
	for category, words := range mapping {
		for _, word := range words {
			if strings.Contains(joined, word) {
				result = append(result, category)
				break
			}
		}
	}
	sort.Strings(result)
	return result
}

func modpackTypeFromExternal(values []string) string {
	joined := strings.ToLower(strings.Join(values, " "))
	for _, marker := range []string{"expert", "hardcore", "questing", "progression", "customized", "overhauled"} {
		if strings.Contains(joined, marker) {
			return "customized"
		}
	}
	return "native"
}

func sCurseForgeDownloadURL(ctx context.Context, client *http.Client, cfg modImportConfig, projectID, fileID int64, headers http.Header) (string, error) {
	var result struct {
		Data string `json:"data"`
	}
	endpoint := fmt.Sprintf("%s/mods/%d/files/%d/download-url", cfg.CurseForge.BaseURL, projectID, fileID)
	if err := getProviderJSON(ctx, client, endpoint, headers, &result); err != nil {
		return "", err
	}
	return result.Data, nil
}

func curseForgePackCompatibilities(manifest curseForgePackManifest, fallbackVersions []string) []modLoaderCompatibilityPayload {
	loaders := make([]string, 0, len(manifest.Minecraft.ModLoaders))
	for _, loader := range manifest.Minecraft.ModLoaders {
		name := strings.SplitN(loader.ID, "-", 2)[0]
		loaders = append(loaders, normalizeLoaders([]string{name})...)
	}
	versions := []string{manifest.Minecraft.Version}
	if manifest.Minecraft.Version == "" {
		versions = fallbackVersions
	}
	return compatibilitiesForLoaders(uniqueTrimmed(loaders, 30), versions)
}

func downloadProviderArchive(ctx context.Context, rawURL, destination string, timeoutSeconds int, trustedBaseURLs ...string) error {
	var budget packDiskBudget
	defer budget.release()
	return budget.download(ctx, rawURL, destination, timeoutSeconds, newProviderDownloadHTTPClient, trustedBaseURLs...)
}

func readProviderPack(ctx context.Context, url string, timeout int, client modpackArchiveHTTPClientFactory, base, name string, target any) error {
	var budget packDiskBudget
	defer budget.release()
	root, err := budget.reserve(1)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(root, "mcmods-modpack-import-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	archive := filepath.Join(dir, "download.zip")
	if err = budget.download(ctx, url, archive, timeout, client, base); err != nil {
		return fmt.Errorf("下载整合包失败: %w", err)
	}
	return readJSONFromArchive(archive, []string{name}, target)
}

type packDiskBudget struct {
	reserved int64
	releases []func()
}

func (b *packDiskBudget) reserve(total int64) (string, error) {
	if total <= b.reserved {
		return "", nil
	}
	if total > maxModpackArchiveBytes {
		return "", errors.New("modpack archive is too large")
	}
	root, release, err := reserveTemp(total - b.reserved)
	if err != nil {
		return "", err
	}
	b.releases = append(b.releases, release)
	b.reserved = total
	return root, nil
}
func (b *packDiskBudget) release() {
	for _, release := range b.releases {
		release()
	}
}

func (b *packDiskBudget) download(ctx context.Context, rawURL, destination string, timeoutSeconds int, newClient modpackArchiveHTTPClientFactory, trustedBaseURLs ...string) error {
	if !validProviderDownloadURL(rawURL) {
		return errors.New("provider archive URL is not allowed")
	}
	if newClient == nil {
		return errors.New("provider archive client factory is required")
	}
	client, err := newClient(time.Duration(timeoutSeconds)*time.Second, rawURL, trustedBaseURLs...)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	response, err := doProviderRequest(client, request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("archive download returned HTTP %d", response.StatusCode)
	}
	if response.ContentLength > maxModpackArchiveBytes {
		return errors.New("modpack archive is too large")
	}
	if response.ContentLength > 0 {
		if _, err = b.reserve(response.ContentLength); err != nil {
			return err
		}
	}
	output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			output.Close()
			os.Remove(destination)
		}
	}()
	buf := make([]byte, 128<<10)
	var written int64
	limited := io.LimitReader(response.Body, maxModpackArchiveBytes+1)
	for {
		n, readErr := limited.Read(buf)
		if n > 0 {
			written += int64(n)
			if written > maxModpackArchiveBytes {
				return errors.New("modpack archive is too large")
			}
			if written > b.reserved {
				// Reserve before writing and bound bookkeeping even for chunked,
				// one-byte reads. Avoid rounding a known small file up.
				chunk := int64(len(buf))
				target := min((written+chunk-1)/chunk*chunk, int64(maxModpackArchiveBytes))
				if _, err = b.reserve(target); err != nil {
					return err
				}
			}
			if _, err = output.Write(buf[:n]); err != nil {
				return err
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	if response.ContentLength > 0 && written != response.ContentLength {
		return io.ErrUnexpectedEOF
	}
	if err = output.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}

func readJSONFromArchive(archivePath string, candidateNames []string, target any) error {
	if err := validateModpackArchiveCentralDirectory(archivePath); err != nil {
		return err
	}
	archive, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer archive.Close()
	if err = checkArchiveExpansion(archive.File); err != nil {
		return err
	}
	if len(archive.File) > maxModpackArchiveFiles {
		return fmt.Errorf("modpack archive central directory contains more than %d entries", maxModpackArchiveFiles)
	}
	candidates := make(map[string]bool, len(candidateNames))
	for _, name := range candidateNames {
		candidates[strings.ToLower(strings.TrimLeft(filepath.ToSlash(name), "/"))] = true
	}
	seen := make(map[string]bool, len(archive.File))
	for _, file := range archive.File {
		name, ok := portableArchiveEntryName(file.Name, 64)
		key := portableArchiveKey(name)
		if !ok || seen[key] || (candidates[key] && !file.Mode().IsRegular()) {
			return errors.New("unsafe or duplicate modpack archive entry")
		}
		seen[key] = true
	}
	for _, file := range archive.File {
		if !candidates[strings.ToLower(file.Name)] {
			continue
		}
		if file.UncompressedSize64 > uint64(maxModpackIndexBytes) {
			return errors.New("modpack index is too large")
		}
		reader, openErr := file.Open()
		if openErr != nil {
			return openErr
		}
		limited := &io.LimitedReader{R: reader, N: maxModpackIndexBytes + 1}
		readErr := decodePackIndex(limited, target)
		closeErr := reader.Close()
		if limited.N <= 0 {
			return errors.New("modpack index is too large")
		}
		if readErr != nil {
			return readErr
		}
		return closeErr
	}
	return errors.New("modpack index file is missing")
}

func validateModpackArchiveCentralDirectory(archivePath string) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if info.Size() > maxModpackArchiveBytes {
		return errors.New("modpack archive is too large")
	}
	const (
		endOfCentralDirectorySize = int64(22)
		maximumZIPCommentBytes    = int64(1<<16 - 1)
	)
	if info.Size() < endOfCentralDirectorySize {
		return errors.New("modpack archive central directory is missing")
	}
	tailSize := min(info.Size(), endOfCentralDirectorySize+maximumZIPCommentBytes)
	tail := make([]byte, int(tailSize))
	if _, err = file.ReadAt(tail, info.Size()-tailSize); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	signature := []byte{'P', 'K', 0x05, 0x06}
	recordOffset := bytes.LastIndex(tail, signature)
	if recordOffset < 0 || recordOffset+int(endOfCentralDirectorySize) > len(tail) {
		return errors.New("modpack archive central directory is missing")
	}
	record := tail[recordOffset:]
	commentLength := int(binary.LittleEndian.Uint16(record[20:22]))
	if recordOffset+int(endOfCentralDirectorySize)+commentLength != len(tail) {
		return errors.New("modpack archive central directory terminator is invalid")
	}
	diskNumber := binary.LittleEndian.Uint16(record[4:6])
	centralDisk := binary.LittleEndian.Uint16(record[6:8])
	entriesOnDisk := binary.LittleEndian.Uint16(record[8:10])
	totalEntries := binary.LittleEndian.Uint16(record[10:12])
	if diskNumber != 0 || centralDisk != 0 || entriesOnDisk != totalEntries {
		return errors.New("multi-disk modpack archive central directory is not supported")
	}
	if int(totalEntries) > maxModpackArchiveFiles {
		return fmt.Errorf("modpack archive central directory contains more than %d entries", maxModpackArchiveFiles)
	}
	centralSize := uint64(binary.LittleEndian.Uint32(record[12:16]))
	centralOffset := uint64(binary.LittleEndian.Uint32(record[16:20]))
	if centralSize > maxModpackCentralBytes {
		return fmt.Errorf("modpack archive central directory exceeds %d bytes", maxModpackCentralBytes)
	}
	if centralOffset > uint64(info.Size()) || centralSize > uint64(info.Size())-centralOffset {
		return errors.New("modpack archive central directory points outside the file")
	}
	return nil
}

func safeTemporaryArchiveName(name, fallbackExtension string) string {
	name = path.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
	if !filepath.IsLocal(name) || name == "." || strings.ContainsAny(name, ":\x00") {
		return "modpack" + fallbackExtension
	}
	return name
}

func sideRequired(value string) bool {
	return strings.EqualFold(value, "required")
}

func modpackEnvironmentFromSides(clientSide, serverSide string) string {
	clientSide = strings.ToLower(clientSide)
	serverSide = strings.ToLower(serverSide)
	switch {
	case clientSide == "required" && serverSide == "unsupported":
		return "clientOnly"
	case serverSide == "required" && clientSide == "unsupported":
		return "serverOnly"
	default:
		return "bothRequired"
	}
}

func primaryModpackCategoryFromExternal(values []string) string {
	categories := modpackCategoriesFromExternal(values)
	if len(categories) == 0 {
		return "adventure"
	}
	return categories[0]
}

func validateCurseForgePackManifest(manifest curseForgePackManifest) error {
	if manifest.ManifestType != "minecraftModpack" || manifest.ManifestVersion != 1 {
		return errors.New("unsupported CurseForge manifest type or version (expected minecraftModpack version 1)")
	}
	if !isMinecraftVersionLabel(manifest.Minecraft.Version) || len(manifest.Minecraft.ModLoaders) == 0 {
		return errors.New("CurseForge manifest requires a Minecraft version and mod loader")
	}
	for _, loader := range manifest.Minecraft.ModLoaders {
		if strings.TrimSpace(loader.ID) == "" {
			return errors.New("CurseForge manifest contains an empty mod loader")
		}
	}
	seen := make(map[int64]int64)
	for _, file := range manifest.Files {
		if file.ProjectID <= 0 || file.FileID <= 0 {
			return errors.New("CurseForge manifest contains an invalid project or file reference")
		}
		if previous, ok := seen[file.ProjectID]; ok && previous != file.FileID {
			return errors.New("CurseForge manifest contains conflicting project references")
		}
		seen[file.ProjectID] = file.FileID
	}
	return nil
}

// Bound API work independently of provider-supplied totals. A missing pagination
// object is only conclusive for a short page; a full page requires another read.
func loadCurseForgePackFile(ctx context.Context, client *http.Client, cfg modImportConfig, projectID int64, headers http.Header) (curseForgePackFile, error) {
	const pageSize, maxPages = 50, 20
	budget := time.Duration(cfg.RequestTimeoutSeconds) * time.Second
	if budget <= 0 {
		budget = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	var candidates []curseForgePackFile
	seen := make(map[int64]bool)
	nextIndex := 0
	for page := 0; page < maxPages; page++ {
		var response struct {
			Data       []curseForgePackFile `json:"data"`
			Pagination *struct {
				Index       int `json:"index"`
				ResultCount int `json:"resultCount"`
				TotalCount  int `json:"totalCount"`
			} `json:"pagination"`
		}
		endpoint := fmt.Sprintf("%s/mods/%d/files?pageSize=%d&index=%d", cfg.CurseForge.BaseURL, projectID, pageSize, nextIndex)
		if err := getProviderJSON(ctx, client, endpoint, headers, &response); err != nil {
			return curseForgePackFile{}, fmt.Errorf("CurseForge file pagination failed: %w", err)
		}
		if len(response.Data) > pageSize {
			return curseForgePackFile{}, errors.New("CurseForge file pagination returned an oversized page")
		}
		for _, file := range response.Data {
			if seen[file.ID] {
				return curseForgePackFile{}, errors.New("CurseForge file pagination repeated a file")
			}
			seen[file.ID] = true
			candidates = append(candidates, file)
		}
		complete := len(response.Data) < pageSize
		if p := response.Pagination; p != nil {
			if p.Index != nextIndex || p.ResultCount != len(response.Data) || p.TotalCount < p.Index+p.ResultCount {
				return curseForgePackFile{}, errors.New("CurseForge file pagination metadata is inconsistent")
			}
			complete = p.Index+p.ResultCount >= p.TotalCount
			if !complete && len(response.Data) == 0 {
				return curseForgePackFile{}, errors.New("CurseForge file pagination did not advance")
			}
		}
		if complete {
			return selectCurseForgePackFile(candidates)
		}
		nextIndex += len(response.Data)
	}
	return curseForgePackFile{}, errors.New("CurseForge file pagination budget exhausted (1000 files)")
}
