package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

func importModrinthSimpleProject(ctx context.Context, client *http.Client, cfg modImportConfig, projectType, sourceURL, reference string) (simpleProjectSnapshot, error) {
	snapshot, err := loadModrinthProviderSnapshot(ctx, client, cfg, reference)
	if err != nil {
		return simpleProjectSnapshot{}, err
	}
	project := snapshot.Project
	gameVersions := append([]string(nil), project.GameVersions...)
	externalLoaders := append([]string(nil), project.Loaders...)
	for _, version := range snapshot.Versions {
		gameVersions = append(gameVersions, version.GameVersions...)
		externalLoaders = append(externalLoaders, version.Loaders...)
	}
	if !modrinthProjectMatchesSimpleType(projectType, project.ProjectType, externalLoaders) {
		return simpleProjectSnapshot{}, fmt.Errorf("the Modrinth project is not a %s", projectImportDisplayName(projectType))
	}
	externalValues := append(append([]string{}, project.Categories...), project.AdditionalCategories...)
	externalValues = append(externalValues, externalLoaders...)
	return simpleProjectDraftFromExternal(simpleProjectImportData{
		ProjectType: projectType, Provider: "modrinth", ProviderURL: sourceURL, ProviderProjectID: project.ID,
		Slug: project.Slug, Name: project.Title, Summary: project.Description, BodyMarkdown: project.Body,
		IconURL: project.IconURL, MinecraftVersions: gameVersions, StructuredValues: externalValues,
		Status: project.Status, Archived: strings.EqualFold(project.Status, "archived"), License: project.License.ID,
		Authors: snapshot.Authors, SourceCodeURL: project.SourceURL, IssuesURL: project.IssuesURL, WikiURL: project.WikiURL,
		DiscordURL: project.DiscordURL,
	}), nil
}

func importCurseForgeSimpleProject(ctx context.Context, client *http.Client, cfg modImportConfig, projectType, sourceURL, reference string) (simpleProjectSnapshot, error) {
	headers := providerCredentialHeaders(cfg.UserAgent, "curseforge", cfg.CurseForge.BaseURL, "", cfg.CurseForge.APIKey)
	section := curseForgeSectionFromURL(sourceURL)
	classID, err := curseForgeClassID(ctx, client, cfg, headers, section)
	if err != nil {
		return simpleProjectSnapshot{}, err
	}
	snapshot, err := loadCurseForgeProviderSnapshot(ctx, client, cfg, headers, classID, reference)
	if err != nil {
		return simpleProjectSnapshot{}, err
	}
	project := snapshot.Project
	externalValues := []string{section}
	gameVersions := make([]string, 0, len(project.LatestFilesIndexes))
	for _, category := range project.Categories {
		externalValues = append(externalValues, category.Name, category.Slug)
	}
	for _, index := range project.LatestFilesIndexes {
		gameVersions = append(gameVersions, index.GameVersion)
		if loader := curseForgeLoader(index.ModLoader); loader != "" {
			externalValues = append(externalValues, loader)
		}
	}
	for _, file := range project.LatestFiles {
		for _, value := range file.GameVersions {
			externalValues = append(externalValues, value)
			if isMinecraftVersionLabel(value) {
				gameVersions = append(gameVersions, value)
			}
		}
	}
	return simpleProjectDraftFromExternal(simpleProjectImportData{
		ProjectType: projectType, Provider: "curseforge", ProviderURL: sourceURL,
		ProviderProjectID: strconv.FormatInt(project.ID, 10), Slug: project.Slug, Name: project.Name,
		Summary: project.Summary, BodyMarkdown: htmlToMarkdown(snapshot.DescriptionHTML), IconURL: project.Logo.ThumbnailURL,
		MinecraftVersions: gameVersions, StructuredValues: externalValues, Status: "active", Archived: !project.IsAvailable,
		Authors: curseForgeAuthors(project), SourceCodeURL: project.Links.SourceURL, IssuesURL: project.Links.IssuesURL, WikiURL: project.Links.WikiURL,
	}), nil
}

type simpleProjectImportData struct {
	ProjectType, Provider, ProviderProjectID, Slug, Name, Summary, BodyMarkdown, IconURL string
	MinecraftVersions, StructuredValues                                                  []string
	Status                                                                               string
	Archived                                                                             bool
	License                                                                              string
	Authors                                                                              []modAuthorPayload
	ProviderURL, SourceCodeURL, IssuesURL, WikiURL, DiscordURL                           string
}

func simpleProjectDraftFromExternal(data simpleProjectImportData) simpleProjectSnapshot {
	loaders := simpleProjectLoadersFromExternal(data.ProjectType, data.StructuredValues)
	categories := simpleProjectCategoriesFromExternal(data.ProjectType, data.StructuredValues)
	features := simpleProjectFeaturesFromExternal(data.ProjectType, data.StructuredValues)
	draft := simpleProjectSnapshot{
		ProjectType: data.ProjectType, SiteID: modSiteIDBase(data.Slug), DefaultLocale: "en-US",
		Localizations:     []simpleProjectLocalization{{Locale: "en-US", Name: strings.TrimSpace(data.Name), Summary: strings.TrimSpace(data.Summary), BodyMarkdown: strings.TrimSpace(data.BodyMarkdown)}},
		MinecraftVersions: uniqueMinecraftVersions(data.MinecraftVersions), Loaders: loaders, Categories: categories, Features: features,
		OfficialStatus: statusFromExternal(data.Status, data.Archived), SourceStatus: sourceStatusFromLicense(data.License),
		OriginalLicense: originalExternalLicense(data.License), License: normalizeExternalLicense(data.License), IconURL: strings.TrimSpace(data.IconURL), SearchKeywords: uniqueTrimmed([]string{data.Slug}, 80),
		SubmissionMethod: data.Provider, Authors: append([]modAuthorPayload{}, data.Authors...),
		GalleryImages: []modGalleryImagePayload{}, ParentProjects: []simpleProjectParent{},
		Links: compactLinks([]modLinkPayload{{Type: data.Provider, URL: data.ProviderURL}, externalSourceLink(data.SourceCodeURL),
			{Type: "wiki", URL: data.WikiURL}, {Type: "issue", URL: data.IssuesURL}, {Type: "discord", URL: data.DiscordURL}}),
	}
	if len(draft.Loaders) > 0 {
		draft.LoaderEvidence = "provider"
	} else {
		suggested := map[string]string{"shader_pack": "optifine", "datapack": "vanilla"}[data.ProjectType]
		if suggested != "" {
			draft.SuggestedLoaders = []string{suggested}
			draft.LoaderEvidence = "suggestion"
		}
	}
	if data.Provider == "modrinth" {
		draft.ModrinthProjectID = data.ProviderProjectID
	} else {
		draft.CurseForgeProjectID = data.ProviderProjectID
	}
	switch data.ProjectType {
	case "resource_pack":
		draft.Resolution = simpleProjectResolutionFromExternal(data.StructuredValues)
	case "shader_pack":
		draft.Performance = simpleProjectPerformanceFromExternal(data.StructuredValues)
	}
	return draft
}

func modrinthProjectMatchesSimpleType(projectType, providerType string, loaders []string) bool {
	providerType = strings.ToLower(strings.TrimSpace(providerType))
	switch projectType {
	case "resource_pack":
		return providerType == "resourcepack"
	case "shader_pack":
		return providerType == "shader"
	case "plugin":
		return providerType == "plugin" || providerType == "mod" && containsExternalValue(loaders,
			"bukkit", "spigot", "paper", "purpur", "folia", "sponge", "bungeecord", "waterfall", "velocity")
	case "datapack":
		return providerType == "datapack" || providerType == "mod" && containsExternalValue(loaders, "datapack", "data pack")
	case "addon":
		return providerType == "mod" || providerType == "plugin" || providerType == "datapack" ||
			providerType == "resourcepack" || providerType == "shader"
	default:
		return false
	}
}

func curseForgeSectionFromURL(sourceURL string) string {
	parsed, err := url.Parse(sourceURL)
	if err != nil {
		return ""
	}
	segments := splitURLPath(parsed.Path)
	if len(segments) >= 2 && segments[0] == "minecraft" {
		return segments[1]
	}
	return ""
}

type forgeClassCacheEntry struct {
	ready   chan struct{}
	until   time.Time
	classes map[string]int64
	err     error
}

var forgeClassCache = struct {
	sync.Mutex
	entries map[string]*forgeClassCacheEntry
}{entries: make(map[string]*forgeClassCacheEntry)}

func curseForgeClassID(ctx context.Context, client *http.Client, cfg modImportConfig, headers http.Header, section string) (int64, error) {
	key := projectFileProviderCacheKey("curseforge", "classes", "432", cfg)
	section = strings.ToLower(section)
	for attempt := 0; attempt < 2; attempt++ {
		forgeClassCache.Lock()
		entry := forgeClassCache.entries[key]
		load := entry == nil || time.Now().After(entry.until)
		if load {
			for k, e := range forgeClassCache.entries {
				if time.Now().After(e.until) {
					delete(forgeClassCache.entries, k)
				}
			}
			entry = &forgeClassCacheEntry{ready: make(chan struct{}), until: time.Now().Add(10 * time.Minute)}
			forgeClassCache.entries[key] = entry
		}
		forgeClassCache.Unlock()
		if load {
			shared, stop := context.WithTimeout(context.WithoutCancel(ctx), min(max(client.Timeout, 10*time.Second), 2*time.Minute))
			hdr := headers.Clone()
			go func() {
				defer stop()
				classes, err := loadForgeClasses(shared, client, cfg, hdr)
				forgeClassCache.Lock()
				entry.classes, entry.err = classes, err
				if err != nil && forgeClassCache.entries[key] == entry {
					delete(forgeClassCache.entries, key)
				}
				close(entry.ready)
				forgeClassCache.Unlock()
			}()
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-entry.ready:
		}
		if id := entry.classes[section]; id > 0 {
			return id, nil
		}
		forgeClassCache.Lock()
		if forgeClassCache.entries[key] == entry && (entry.err != nil || attempt == 0) {
			delete(forgeClassCache.entries, key)
		}
		forgeClassCache.Unlock()
		if entry.err != nil {
			return 0, entry.err
		}
	}
	return 0, fmt.Errorf("CurseForge project section %q is unavailable", section)
}

func loadForgeClasses(ctx context.Context, client *http.Client, cfg modImportConfig, headers http.Header) (map[string]int64, error) {
	endpoint, err := url.Parse(cfg.CurseForge.BaseURL + "/categories")
	if err != nil {
		return nil, fmt.Errorf("invalid CurseForge categories URL: %w", err)
	}
	query := endpoint.Query()
	query.Set("gameId", "432")
	query.Set("classesOnly", "true")
	endpoint.RawQuery = query.Encode()
	var response struct {
		Data []struct {
			ID      int64  `json:"id"`
			Slug    string `json:"slug"`
			IsClass *bool  `json:"isClass"`
		} `json:"data"`
	}
	if err := getProviderJSON(ctx, client, endpoint.String(), headers, &response); err != nil {
		return nil, fmt.Errorf("read CurseForge project sections: %w", err)
	}
	classes := map[string]int64{}
	for _, c := range response.Data {
		if c.IsClass == nil || *c.IsClass {
			classes[strings.ToLower(c.Slug)] = c.ID
		}
	}
	return classes, nil
}

func uniqueMinecraftVersions(values []string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" && isMinecraftVersionLabel(value) {
			result = append(result, value)
		}
	}
	return uniqueTrimmed(result, 500)
}

func isMinecraftVersionLabel(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 64 {
		return false
	}
	hasDigit := false
	for _, character := range value {
		if character >= '0' && character <= '9' {
			hasDigit = true
			continue
		}
		if character != '.' && character != '-' && character != '+' && character != '_' &&
			(character < 'a' || character > 'z') && (character < 'A' || character > 'Z') {
			return false
		}
	}
	return hasDigit
}

func simpleProjectLoadersFromExternal(projectType string, values []string) []string {
	joined := externalClassificationText(values)
	allowed := map[string][]string{
		"plugin":      {"bukkit", "spigot", "paper", "purpur", "folia", "sponge", "bungeecord", "waterfall", "velocity"},
		"shader_pack": {"optifine", "iris", "oculus", "canvas"},
		"datapack":    {"vanilla", "fabric", "forge", "neoforge", "quilt"},
		"addon":       {"vanilla", "fabric", "forge", "neoforge", "quilt", "bukkit", "spigot", "paper"},
	}[projectType]
	result := make([]string, 0, len(allowed))
	for _, loader := range allowed {
		markers := []string{loader}
		if loader == "vanilla" {
			markers = []string{"vanilla"}
		}
		if containsJoinedMarker(joined, markers...) {
			result = append(result, loader)
		}
	}
	if projectType == "plugin" && len(result) == 0 && containsJoinedMarker(joined, "bukkit plugins") {
		result = append(result, "bukkit")
	}
	return result
}

var simpleProjectCategoryLabels = map[string]map[string][]string{
	"plugin": {
		"administration": {"administration", "admin tools"}, "chat": {"chat"}, "economy": {"economy"}, "gameplay": {"gameplay", "mechanics"},
		"minigame": {"minigame", "mini game"}, "permissions": {"permission"}, "protection": {"protection", "anti grief"},
		"roleplay": {"roleplay", "role play"}, "utility": {"utility", "tools"}, "world_management": {"world management", "world manager"},
	},
	"map": {
		"puzzle": {"puzzle"}, "parkour": {"parkour"}, "survival": {"survival"}, "redstone": {"redstone"}, "city": {"city"},
		"rpg": {"rpg", "role playing"}, "adventure": {"adventure"}, "pvp": {"pvp"}, "minigame": {"minigame", "mini game"},
		"horror": {"horror"}, "creation": {"creation", "creative"}, "story": {"story"}, "education": {"education"},
	},
	"resource_pack": {
		"combat": {"combat"}, "cursed": {"cursed"}, "decoration": {"decoration", "decorative"}, "modded": {"modded", "mod support"},
		"realistic": {"realistic", "photo realism"}, "simplistic": {"simplistic", "simple"}, "themed": {"themed", "medieval", "fantasy"},
		"tweaks": {"tweaks"}, "utility": {"utility"}, "vanilla_like": {"vanilla like", "traditional"},
	},
	"shader_pack": {
		"cartoon": {"cartoon", "stylized"}, "semi_realistic": {"semi realistic"}, "realistic": {"realistic", "photo realistic"},
		"vanilla": {"vanilla"}, "functional": {"functional", "utility"},
	},
	"datapack": {
		"adventure": {"adventure"}, "building": {"building"}, "decoration": {"decoration"}, "game_mechanics": {"game mechanics", "mechanics"},
		"magic": {"magic", "fantasy"}, "technology": {"technology", "tech"}, "utility": {"utility", "miscellaneous"},
		"world_generation": {"world generation", "worldgen", "structures"}, "challenge": {"challenge", "hardcore"},
		"optimization": {"optimization", "performance"},
	},
}

func simpleProjectCategoriesFromExternal(projectType string, values []string) []string {
	return mappedExternalOptions(values, simpleProjectCategoryLabels[projectType])
}

var simpleProjectFeatureLabels = map[string]map[string][]string{
	"resource_pack": {
		"audio": {"audio", "sound"}, "blocks": {"blocks"}, "core_shaders": {"core shaders"}, "entities": {"entities", "mobs"},
		"environment": {"environment"}, "equipment": {"equipment", "armor", "weapons"}, "fonts": {"fonts"}, "gui": {"gui", "interface"},
		"items": {"items"}, "locale": {"locale", "language"}, "models": {"models", "3d"},
	},
	"shader_pack": {
		"ambient_light": {"ambient light", "ambient occlusion"}, "bloom": {"bloom", "glow"},
		"colored_lighting": {"colored lighting", "colour lighting", "multicolored lighting"}, "pbr": {"pbr", "physically based"},
		"reflection": {"reflection", "ssr"}, "shadows": {"shadow"},
	},
}

func simpleProjectFeaturesFromExternal(projectType string, values []string) []string {
	return mappedExternalOptions(values, simpleProjectFeatureLabels[projectType])
}

func simpleProjectResolutionFromExternal(values []string) string {
	joined := externalClassificationText(values)
	for _, option := range []struct {
		code    string
		markers []string
	}{
		{"512x_or_higher", []string{"512x", "1024x", "2048x"}}, {"256x", []string{"256x"}}, {"128x", []string{"128x"}},
		{"64x", []string{"64x"}}, {"48x", []string{"48x"}}, {"32x", []string{"32x"}}, {"16x", []string{"16x"}}, {"8x_or_lower", []string{"8x", "4x"}},
	} {
		if containsJoinedMarker(joined, option.markers...) {
			return option.code
		}
	}
	return ""
}

func simpleProjectPerformanceFromExternal(values []string) string {
	joined := externalClassificationText(values)
	for _, option := range []struct {
		code    string
		markers []string
	}{
		{"supercomputer", []string{"path tracing", "ray tracing", "extreme"}}, {"cinematic", []string{"cinematic", "filmic"}},
		{"high", []string{"high performance cost", "high end"}}, {"low", []string{"low end", "lightweight"}}, {"potato", []string{"potato"}},
	} {
		if containsJoinedMarker(joined, option.markers...) {
			return option.code
		}
	}
	return ""
}

func mappedExternalOptions(values []string, mapping map[string][]string) []string {
	found := map[string]bool{}
	for _, value := range values {
		text := externalClassificationText([]string{value})
		canonical := strings.ReplaceAll(text, " ", "_")
		if _, ok := mapping[canonical]; ok {
			found[canonical] = true
			continue
		}
		// Consume longest phrases first. A distinct second label can still
		// select the shorter option.
		for text != "" {
			best, key := "", ""
			for option, markers := range mapping {
				for _, marker := range append([]string{option}, markers...) {
					word := externalClassificationText([]string{marker})
					if strings.HasPrefix(text+" ", word+" ") && (len(word) > len(best) || len(word) == len(best) && option < key) {
						best, key = word, option
					}
				}
			}
			if best != "" {
				found[key] = true
				text = strings.TrimSpace(text[len(best):])
			} else {
				_, text, _ = strings.Cut(text, " ")
			}
		}
	}
	result := mapKeys(found)
	sort.Strings(result)
	return result
}

func externalClassificationText(values []string) string {
	joined := strings.ToLower(strings.Join(values, " "))
	fields := strings.FieldsFunc(joined, func(character rune) bool {
		return !unicode.IsLetter(character) && !unicode.IsDigit(character)
	})
	return strings.Join(fields, " ")
}

func containsJoinedMarker(joined string, markers ...string) bool {
	haystack := " " + strings.TrimSpace(joined) + " "
	for _, marker := range markers {
		marker = externalClassificationText([]string{marker})
		if marker != "" && strings.Contains(haystack, " "+marker+" ") {
			return true
		}
	}
	return false
}

func containsExternalValue(values []string, markers ...string) bool {
	return containsJoinedMarker(externalClassificationText(values), markers...)
}

// Preserve existing nonempty fields and unknown registered extensions while
// bringing stored pre-fix results onto the same array contract as new imports.
func normalizeSimpleProjectImportResultCollections(raw []byte) ([]byte, error) {
	var result map[string]json.RawMessage
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	if result == nil {
		return nil, errors.New("invalid simple project import result")
	}
	for _, key := range []string{"localizations", "minecraftVersions", "loaders", "categories", "features", "searchKeywords", "authors", "links", "galleryImages", "parentProjects"} {
		value := result[key]
		if len(value) == 0 || string(value) == "null" {
			result[key] = json.RawMessage("[]")
			continue
		}
		var entries []json.RawMessage
		if err := json.Unmarshal(value, &entries); err != nil {
			return nil, errors.New("invalid simple project import collection")
		}
	}
	return json.Marshal(result)
}
