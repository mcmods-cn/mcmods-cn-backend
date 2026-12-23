package httpapi

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func normalizeAndValidateModRequest(req *createModRequest) error {
	req.SiteID = normalizeModSiteID(req.SiteID)
	req.PrimaryName = strings.TrimSpace(req.PrimaryName)
	req.SecondaryName = strings.TrimSpace(req.SecondaryName)
	req.Abbreviation = strings.TrimSpace(req.Abbreviation)
	req.Summary = strings.TrimSpace(req.Summary)
	localizations := req.Localizations
	if len(localizations) == 0 {
		locale := req.DefaultLocale
		if strings.TrimSpace(locale) == "" {
			locale = "en-US"
		}
		localizedName := req.SecondaryName
		if localizedName == "" {
			localizedName = req.PrimaryName
		}
		localizations = []catalogLocalizationEdit{{Locale: locale, Name: localizedName, Summary: req.Summary, ContentMarkdown: req.BodyMarkdown}}
	}
	// Other translations can already contain names within the catalog byte
	// budget. The editor also accepts up to 160 Unicode characters.
	defaultLocale, localizations, localizationErr := normalizeLocalizations(req.DefaultLocale, localizations, func(name string) bool {
		return catalogLocalizationNameFits(name) || utf8.RuneCountInString(name) <= 160
	})
	if localizationErr != nil {
		return errors.New("localized mod content is invalid")
	}
	if err := requireCatalogCreateDefaultLocalization(defaultLocale, localizations); err != nil {
		return errors.New("the default language must have a localized mod name")
	}
	req.DefaultLocale, req.Localizations = defaultLocale, localizations
	for _, localization := range localizations {
		if localization.Locale == defaultLocale {
			req.SecondaryName = localization.Name
			req.Summary = localization.Summary
			req.BodyMarkdown = localization.ContentMarkdown
			break
		}
	}
	req.Environment = strings.TrimSpace(req.Environment)
	req.PrimaryCategory = strings.TrimSpace(req.PrimaryCategory)
	req.OfficialStatus = strings.TrimSpace(req.OfficialStatus)
	req.SourceStatus = strings.TrimSpace(req.SourceStatus)
	req.License = strings.TrimSpace(req.License)
	req.CurseForgeProjectID = strings.TrimSpace(req.CurseForgeProjectID)
	req.ModrinthProjectID = strings.TrimSpace(req.ModrinthProjectID)
	req.GitHubProjectPath = normalizeGitHubProjectPath(req.GitHubProjectPath)
	req.IconURL = strings.TrimSpace(req.IconURL)
	req.BodyMarkdown = strings.TrimSpace(req.BodyMarkdown)
	req.SubmissionMethod = strings.TrimSpace(req.SubmissionMethod)
	if req.SubmissionMethod == "" {
		req.SubmissionMethod = "manual"
	}

	if req.PrimaryName == "" {
		return errors.New("主要名称不能为空")
	}
	if req.SiteID != "" && !validModSiteID(req.SiteID) {
		return errors.New("模组站内 ID 只能包含小写字母、数字、下划线或连字符，且必须以字母或数字开头和结尾")
	}
	if utf8.RuneCountInString(req.PrimaryName) > 160 || utf8.RuneCountInString(req.SecondaryName) > 160 {
		return errors.New("模组名称不能超过 160 个字符")
	}
	if !validModAbbreviation(req.Abbreviation) {
		return errors.New("简写名称只能包含 ASCII 字母、数字或符号，且不能超过 32 个字符")
	}
	if utf8.RuneCountInString(req.Summary) > 500 {
		return errors.New("简介不能超过 500 个字符")
	}
	if len(req.CurseForgeProjectID) > 128 || len(req.ModrinthProjectID) > 128 || len(req.GitHubProjectPath) > 201 {
		return errors.New("项目标识不能超过 128 个字符")
	}
	if req.GitHubProjectPath != "" && !validGitHubProjectPath(req.GitHubProjectPath) {
		return errors.New("GitHub 项目地址必须使用 owner/repository 格式")
	}
	identifiers, err := normalizeModIdentifiers(req.ModIDs)
	if err != nil {
		return err
	}
	req.ModIDs = identifiers
	if len(req.GalleryImages) > 32 {
		return errors.New("a mod gallery can contain at most 32 images")
	}
	seenGalleryFiles := map[string]bool{}
	seenGalleryIDs := map[string]bool{}
	cleanGallery := make([]modGalleryImagePayload, 0, len(req.GalleryImages))
	for _, image := range req.GalleryImages {
		image.PublicID = strings.ToLower(strings.TrimSpace(image.PublicID))
		image.FileID = strings.ToLower(strings.TrimSpace(image.FileID))
		if !validCatalogPublicID(image.FileID) || seenGalleryFiles[image.FileID] || (image.PublicID != "" && (!validCatalogPublicID(image.PublicID) || seenGalleryIDs[image.PublicID])) {
			return errors.New("mod gallery contains an invalid or duplicate image")
		}
		seenGalleryFiles[image.FileID] = true
		if image.PublicID != "" {
			seenGalleryIDs[image.PublicID] = true
		}
		cleanGallery = append(cleanGallery, modGalleryImagePayload{PublicID: image.PublicID, FileID: image.FileID})
	}
	req.GalleryImages = cleanGallery
	if len(req.BodyMarkdown) > 2*1024*1024 {
		return errors.New("正文内容过长")
	}
	if !allowedModEnvironments[req.Environment] || !allowedModCategories[req.PrimaryCategory] || !allowedModStatuses[req.OfficialStatus] || !allowedModSourceStatuses[req.SourceStatus] || !allowedModLicenses[req.License] || !allowedModSubmissionMethods[req.SubmissionMethod] {
		return errors.New("模组分类或状态字段无效")
	}
	if req.IconURL != "" && !validHTTPURL(req.IconURL) {
		return errors.New("模组图标链接无效")
	}

	req.Tags = uniqueTrimmed(req.Tags, 40)
	for _, tag := range req.Tags {
		if !allowedModTags[tag] {
			return fmt.Errorf("不支持的模组标签：%s", tag)
		}
	}
	req.SearchKeywords = uniqueTrimmed(req.SearchKeywords, 40)
	for _, keyword := range req.SearchKeywords {
		if len(keyword) > 80 {
			return errors.New("单个搜索关键词不能超过 80 个字符")
		}
	}
	compat, compatErr := normalizeProjectCompatibility(req.Compatibilities)
	if compatErr != nil {
		return compatErr
	}
	req.Compatibilities = compat
	supportedVersions := make([]string, 0)
	for _, compatibility := range req.Compatibilities {
		supportedVersions = append(supportedVersions, compatibility.Versions...)
	}
	supportedVersionSet := stringSet(supportedVersions...)
	for index := range req.ModIDs {
		for _, version := range req.ModIDs[index].MinecraftVersions {
			if len(version) > 80 || (len(supportedVersionSet) > 0 && !supportedVersionSet[version]) {
				return errors.New("mod ID 的适用版本必须来自该模组支持的 Minecraft 版本")
			}
		}
	}
	if len(req.Links) > 64 || len(req.Authors) > 64 || len(req.RelationshipGroups) > 50 {
		return errors.New("关联资料数量过多")
	}

	cleanLinks, linkErr := normalizeProjectLinks(req.Links)
	if linkErr != nil {
		return linkErr
	}
	req.GitHubProjectPath, req.Links = synchronizeGitHubProjectLink(req.GitHubProjectPath, cleanLinks)

	cleanAuthors := make([]modAuthorPayload, 0, len(req.Authors))
	for _, item := range req.Authors {
		item.CreatorID = strings.ToLower(strings.TrimSpace(item.CreatorID))
		item.Kind = strings.ToLower(strings.TrimSpace(item.Kind))
		item.Name = strings.TrimSpace(item.Name)
		item.AvatarURL = strings.TrimSpace(item.AvatarURL)
		item.Role = strings.TrimSpace(item.Role)
		if item.CreatorID == "" && item.Name == "" {
			continue
		}
		if item.CreatorID != "" && len(item.CreatorID) != 9 {
			return errors.New("作者或团队 ID 无效")
		}
		if item.Kind != "" && item.Kind != "author" && item.Kind != "team" {
			return errors.New("作者资料类型无效")
		}
		if item.AvatarURL != "" && !validHTTPURL(item.AvatarURL) {
			return errors.New("author avatar URL must use HTTP or HTTPS")
		}
		if len(item.Name) > 160 || len(item.Role) > 80 {
			return errors.New("作者或团队信息过长")
		}
		cleanAuthors = append(cleanAuthors, item)
	}
	req.Authors = cleanAuthors

	cleanGroups := make([]modRelationshipGroupPayload, 0, len(req.RelationshipGroups))
	relationshipCount := 0
	matrix := map[string]map[string]bool{}
	for _, c := range req.Compatibilities {
		matrix[strings.ToLower(c.Loader)] = stringSet(c.Versions...)
	}
	for gi, group := range req.RelationshipGroups {
		path := fmt.Sprintf("relationshipGroups[%d]", gi)
		group.Direction = strings.ToLower(strings.TrimSpace(group.Direction))
		if group.Direction == "" {
			group.Direction = "outgoing"
		}
		if group.Direction != "outgoing" && group.Direction != "incoming" {
			return errors.New("invalid mod relationship direction")
		}
		if group.Direction == "incoming" {
			continue
		}
		group.Label = strings.TrimSpace(group.Label)
		group.Loader = strings.TrimSpace(group.Loader)
		group.MinecraftVersions = uniqueTrimmed(group.MinecraftVersions, 101)
		if len(group.MinecraftVersions) > 100 {
			return fieldError(path+".minecraftVersions", "too many versions")
		}
		group.ModVersion = strings.TrimSpace(group.ModVersion)
		if len(group.Label) > 160 || len(group.Loader) > 80 || len(group.ModVersion) > 160 {
			return fieldError(path, "模组关系条件字段过长")
		}
		if group.Loader != "" && matrix[strings.ToLower(group.Loader)] == nil {
			return fieldError(path+".loader", "unsupported loader")
		}
		for i, v := range group.MinecraftVersions {
			field := fmt.Sprintf("%s.minecraftVersions[%d]", path, i)
			if len(v) > 80 {
				return fieldError(field, "version exceeds 80 bytes")
			}
			if !supportedVersionSet[v] {
				return fieldError(field, "unsupported version")
			}
			if group.Loader != "" && !matrix[strings.ToLower(group.Loader)][v] {
				return fieldError(field, "unsupported loader/version pair")
			}
		}
		cleanRelationships := make([]modRelationshipPayload, 0, len(group.Relationships))
		for ri, item := range group.Relationships {
			item.Type = strings.TrimSpace(item.Type)
			item.RelatedModPublicID = strings.ToLower(strings.TrimSpace(item.RelatedModPublicID))
			item.RelatedModName = strings.TrimSpace(item.RelatedModName)
			item.RelatedModIdentifier = strings.TrimSpace(item.RelatedModIdentifier)
			if item.Type == "" && item.RelatedModName == "" && item.RelatedModPublicID == "" && item.RelatedModIdentifier == "" {
				continue
			}
			if !allowedModRelationshipTypes[item.Type] || (item.RelatedModPublicID == "" && item.RelatedModIdentifier == "") || (item.RelatedModPublicID != "" && !validCatalogPublicID(item.RelatedModPublicID)) || (item.RelatedModIdentifier != "" && !validModIdentifier(item.RelatedModIdentifier)) {
				return fieldError(fmt.Sprintf("%s.relationships[%d]", path, ri), "a valid relationship type and project ID or Mod ID are required")
			}
			if len(item.RelatedModName) > 160 {
				return fieldError(fmt.Sprintf("%s.relationships[%d]", path, ri), "模组关系字段过长")
			}
			cleanRelationships = append(cleanRelationships, item)
			relationshipCount++
		}
		if relationshipCount > 200 {
			return errors.New("模组关系数量过多")
		}
		if len(cleanRelationships) == 0 {
			continue
		}
		group.Relationships = cleanRelationships
		cleanGroups = append(cleanGroups, group)
	}
	req.RelationshipGroups = cleanGroups
	return nil
}

func normalizeModIdentifiers(values []modIdentifierPayload) ([]modIdentifierPayload, error) {
	if len(values) > 32 {
		return nil, errors.New("a mod can have at most 32 Mod IDs")
	}
	result := make([]modIdentifierPayload, 0, len(values))
	seen := map[string]bool{}
	primaryCount := 0
	for _, value := range values {
		value.Identifier = strings.TrimSpace(value.Identifier)
		value.MinecraftVersionMin = strings.TrimSpace(value.MinecraftVersionMin)
		value.MinecraftVersionMax = strings.TrimSpace(value.MinecraftVersionMax)
		value.MinecraftVersions = uniqueTrimmed(value.MinecraftVersions, 501)
		if len(value.MinecraftVersions) > 500 {
			return nil, errors.New("too many Mod ID versions")
		}
		if value.Identifier == "" {
			continue
		}
		if !validModIdentifier(value.Identifier) {
			return nil, errors.New("mod ID may only contain ASCII letters, numbers, underscores, dots and hyphens")
		}
		key := strings.ToLower(value.Identifier)
		if seen[key] {
			return nil, errors.New("duplicate Mod ID")
		}
		seen[key] = true
		if value.Primary {
			primaryCount++
		}
		result = append(result, value)
	}
	if len(result) > 0 && primaryCount == 0 {
		result[0].Primary = true
		primaryCount = 1
	}
	if primaryCount > 1 {
		return nil, errors.New("only one Mod ID can be primary")
	}
	return result, nil
}

func validModIdentifier(value string) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}
	for index := 0; index < len(value); index++ {
		character := value[index]
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || (index > 0 && (character == '_' || character == '.' || character == '-')) {
			continue
		}
		return false
	}
	return true
}

func normalizeGitHubProjectPath(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if parsed, err := url.Parse(value); err == nil && strings.EqualFold(parsed.Hostname(), "github.com") {
		value = parsed.Path
	}
	value = strings.Trim(strings.TrimSpace(value), "/")
	value = strings.TrimSuffix(value, ".git")
	parts := strings.Split(value, "/")
	if len(parts) >= 2 {
		return parts[0] + "/" + parts[1]
	}
	return value
}

func validGitHubProjectPath(value string) bool {
	parts := strings.Split(value, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || len(parts[0]) > 100 || len(parts[1]) > 100 {
		return false
	}
	for partIndex, part := range parts {
		for index, character := range part {
			valid := character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || character == '-'
			if partIndex == 1 {
				valid = valid || character == '_' || character == '.'
			}
			if !valid || (partIndex == 0 && (index == 0 || index == len(part)-1) && character == '-') {
				return false
			}
		}
	}
	return true
}

func synchronizeGitHubProjectLink(projectPath string, links []modLinkPayload) (string, []modLinkPayload) {
	if projectPath == "" {
		for _, link := range links {
			if link.Type == "github" {
				candidate := normalizeGitHubProjectPath(link.URL)
				if validGitHubProjectPath(candidate) {
					projectPath = candidate
					break
				}
			}
		}
	}
	if projectPath == "" {
		return "", links
	}
	canonicalURL := "https://github.com/" + projectPath
	for index := range links {
		if links[index].Type == "github" {
			links[index].URL = canonicalURL
			return projectPath, links
		}
	}
	return projectPath, append(links, modLinkPayload{Type: "github", URL: canonicalURL})
}

func validateModGalleryFilesTx(ctx context.Context, tx pgx.Tx, modID, actorID int64, images []modGalleryImagePayload) error {
	if err := lockProjectGallery(ctx, tx, "mod", modID, images); err != nil {
		return err
	}
	seenFileIDs := make(map[string]struct{}, len(images))
	for _, image := range images {
		if _, duplicate := seenFileIDs[image.FileID]; duplicate {
			return errors.New("mod gallery cannot contain the same uploaded file more than once")
		}
		seenFileIDs[image.FileID] = struct{}{}
		allowExistingBinding := false
		if image.PublicID != "" {
			var existingModID int64
			var existingFileID string
			err := tx.QueryRow(ctx, `select gallery.mod_id,file.public_id from mod_gallery_images gallery join oss_files file on file.id=gallery.oss_file_id where gallery.public_id=$1`, image.PublicID).
				Scan(&existingModID, &existingFileID)
			if err == nil && existingModID == modID && existingFileID == image.FileID {
				allowExistingBinding = true
			} else if err == nil || !errors.Is(err, pgx.ErrNoRows) {
				return errors.New("mod gallery contains an invalid image reference")
			}
		}
		file, err := resolveTrustedRasterOSSFilePublicID(ctx, tx, image.FileID, ossRasterBindingScope{
			UploaderID: actorID, AllowAnyUploader: allowExistingBinding,
		})
		if err != nil {
			return errors.New("a gallery image does not exist, is not an image, or is not owned by the editor")
		}
		var boundToAnotherMod bool
		if err = tx.QueryRow(ctx, `select exists(select 1 from mod_gallery_images where oss_file_id=$1 and mod_id<>$2)`,
			file.ID, modID).Scan(&boundToAnotherMod); err != nil {
			return err
		}
		if boundToAnotherMod {
			return errors.New("a gallery image does not exist, is not an image, or is not owned by the editor")
		}
	}
	return nil
}

func replaceModGalleryImagesTx(ctx context.Context, tx pgx.Tx, modID, revisionID, actorID int64, images []modGalleryImagePayload) error {
	return syncProjectGalleryTx(ctx, tx, "mod", modID, revisionID, actorID, images)
}

func resolvePendingModReferencesTx(ctx context.Context, tx pgx.Tx, modID int64) error {
	var name, reviewStatus string
	if err := tx.QueryRow(ctx, `select primary_name,review_status from mods where id=$1`, modID).Scan(&name, &reviewStatus); err != nil {
		return err
	}
	if reviewStatus != "approved" {
		return nil
	}
	// Relationship deletion also locks the source row before removing its
	// unresolved record. Only acknowledge a reference bound to this target.
	_, err := tx.Exec(ctx, `with pending as materialized (
		select unresolved.id as reference_id, relationship.id as relationship_id, relationship.related_mod_id
		from mod_relationships relationship
		join unresolved_references unresolved on unresolved.source_type='mod_relationship' and unresolved.source_id=relationship.id
		where unresolved.status='pending' and unresolved.reference_type='mod' and relationship.mod_id<>$1
		  and (relationship.related_mod_id is null or relationship.related_mod_id=$1)
		  and exists(select 1 from mod_identifiers identifier
			where identifier.mod_id=$1 and lower(identifier.identifier)=unresolved.normalized_identifier)
		order by relationship.id,unresolved.id for no key update of relationship
	), attached as (
		update mod_relationships relationship set related_mod_id=$1,related_mod_name=$2
		from pending where relationship.id=pending.relationship_id and relationship.related_mod_id is null
		returning relationship.id
	)
	update unresolved_references unresolved
	set status='resolved',resolved_type='mod',resolved_id=$1,resolved_at=now(),updated_at=now()
	from pending where unresolved.id=pending.reference_id and unresolved.status='pending'
	  and (pending.related_mod_id=$1 or exists(select 1 from attached where attached.id=pending.relationship_id))`, modID, name)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `update minecraft_server_mods server_mod
		set mod_id=$1
		from unresolved_references unresolved
		where unresolved.source_type='minecraft_server_mod'
		  and unresolved.source_id=server_mod.id
		  and unresolved.status='pending'
		  and unresolved.reference_type='mod'
		  and server_mod.mod_id is null
		  and exists(select 1 from mod_identifiers identifier
			where identifier.mod_id=$1
			  and lower(identifier.identifier)=unresolved.normalized_identifier)`, modID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `update unresolved_references unresolved
		set status='resolved',resolved_type='mod',resolved_id=$1,resolved_at=now(),updated_at=now()
		where unresolved.source_type='minecraft_server_mod'
		  and unresolved.status='pending'
		  and unresolved.reference_type='mod'
		  and exists(select 1 from minecraft_server_mods server_mod
			join mod_identifiers identifier on identifier.mod_id=$1
			where server_mod.id=unresolved.source_id and server_mod.mod_id=$1
			  and lower(identifier.identifier)=unresolved.normalized_identifier)`, modID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `update community_post_project_refs reference
		set target_id=$1,raw_identifier=''
		from unresolved_references unresolved
		where unresolved.source_type='community_post_project' and unresolved.source_id=reference.id
		  and unresolved.status='pending' and unresolved.reference_type='mod' and reference.target_id is null
		  and exists(select 1 from mod_identifiers identifier where identifier.mod_id=$1
		    and lower(identifier.identifier)=unresolved.normalized_identifier)`, modID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `update unresolved_references unresolved
		set status='resolved',resolved_type='mod',resolved_id=$1,resolved_at=now(),updated_at=now()
		where unresolved.source_type='community_post_project' and unresolved.status='pending'
		  and unresolved.reference_type='mod'
		  and exists(select 1 from community_post_project_refs reference
		    join mod_identifiers identifier on identifier.mod_id=$1
		    where reference.id=unresolved.source_id and reference.target_id=$1
			  and lower(identifier.identifier)=unresolved.normalized_identifier)`, modID); err != nil {
		return err
	}
	return attachPendingMembers(ctx, tx, modID)
}

func validModAbbreviation(value string) bool {
	if len(value) > 32 {
		return false
	}
	for _, character := range value {
		if character < 33 || character > 126 {
			return false
		}
	}
	return true
}

func validHTTPURL(value string) bool {
	if len(value) > 2048 {
		return false
	}
	parsed, err := url.ParseRequestURI(value)
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
}

func uniqueTrimmed(values []string, maximum int) []string {
	result := make([]string, 0, min(len(values), maximum))
	seen := map[string]bool{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] || len(result) >= maximum {
			continue
		}
		seen[value] = true
		result = append(result, value)
	}
	return result
}

func stringSet(values ...string) map[string]bool {
	result := make(map[string]bool, len(values))
	for _, value := range values {
		result[value] = true
	}
	return result
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func resolveProjectAuthorForCreateTx(ctx context.Context, tx pgx.Tx, author modAuthorPayload, actorID int64, r *http.Request) (int64, string, string, error) {
	var creatorID int64
	var creatorName string
	if author.CreatorID != "" {
		err := tx.QueryRow(ctx, `select id,name from creators where public_id=$1`, author.CreatorID).Scan(&creatorID, &creatorName)
		if err != nil {
			return 0, "", "", errors.New("selected author or team does not exist")
		}
	} else {
		kind := author.Kind
		if kind == "" {
			kind = "author"
		}
		var err error
		creatorID, _, _, err = ensureNamedCreatorSnapshotTx(ctx, tx, creatorSnapshot{
			Kind: kind, Name: author.Name, AvatarURL: author.AvatarURL,
			AvatarFileID: author.AvatarFileID, AvatarInternalID: author.AvatarInternalID,
		}, actorID, "pending", r)
		if err != nil {
			return 0, "", "", err
		}
		creatorName, err = creatorNameTx(ctx, tx, creatorID)
		if err != nil {
			return 0, "", "", err
		}
	}
	roleName, err := creatorRoleNameTx(ctx, tx, author.RoleID)
	if err != nil {
		return 0, "", "", errors.New("selected creator role does not exist")
	}
	if roleName == "" {
		roleName = author.Role
	}
	return creatorID, creatorName, roleName, nil
}

type databaseQuery interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func availableModUniqueID(ctx context.Context, query databaseQuery) (string, error) {
	for attempt := 0; attempt < 100; attempt++ {
		code, err := newModUniqueID()
		if err != nil {
			return "", err
		}
		var exists bool
		if err := query.QueryRow(ctx, `select exists(select 1 from public_routes where public_id = $1)`, code).Scan(&exists); err != nil {
			return "", err
		}
		if !exists {
			return code, nil
		}
	}
	return "", errors.New("unable to allocate mod unique ID")
}

func newModUniqueID() (string, error) {
	const letters = "abcdefghjkmnpqrstuvwxyz"
	const digits = "23456789"
	const alphabet = letters + digits
	candidate := make([]byte, 9)
	for index, characters := range []string{letters, digits, alphabet, alphabet, alphabet, alphabet, alphabet, alphabet, alphabet} {
		value, err := rand.Int(rand.Reader, big.NewInt(int64(len(characters))))
		if err != nil {
			return "", err
		}
		candidate[index] = characters[value.Int64()]
	}
	return string(candidate), nil
}

func availableModSiteID(ctx context.Context, query databaseQuery, name string) (string, error) {
	return availableProjectSiteID(modSiteIDBase(name), errModSiteIDTaken, func(candidate string) error {
		return ensureModSiteIDAvailable(ctx, query, candidate, 0)
	})
}

const maxProjectSiteIDLength = 100

func availableProjectSiteID(base string, occupied error, check func(string) error) (string, error) {
	for number := 1; number <= 6; number++ {
		candidate := base
		if number > 1 {
			suffix := "_2"
			if number > 2 {
				token, err := newModUniqueID()
				if err != nil {
					return "", err
				}
				suffix = "_" + strings.ToLower(token)
			}
			prefix := base[:min(len(base), maxProjectSiteIDLength-len(suffix))]
			candidate = strings.TrimRight(prefix, "_") + suffix
		}
		err := check(candidate)
		if err == nil {
			return candidate, nil
		}
		if !errors.Is(err, occupied) {
			return "", err
		}
	}
	return "", fmt.Errorf("unable to allocate project site ID: %w", occupied)
}

func ensureModSiteIDAvailable(ctx context.Context, query databaseQuery, siteID string, excludeModID int64) error {
	var exists bool
	if err := query.QueryRow(ctx, `select exists(select 1 from mods where slug = $1 and id <> $2)`, siteID, excludeModID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return errModSiteIDTaken
	}
	return nil
}

func normalizeModSiteID(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func validModSiteID(value string) bool {
	if len(value) == 0 || len(value) > maxProjectSiteIDLength || !isASCIIAlphaNumeric(value[0]) || !isASCIIAlphaNumeric(value[len(value)-1]) {
		return false
	}
	for index := 1; index < len(value)-1; index++ {
		character := value[index]
		if !isASCIIAlphaNumeric(character) && character != '_' && character != '-' {
			return false
		}
	}
	return true
}

func isASCIIAlphaNumeric(character byte) bool {
	return (character >= 'a' && character <= 'z') || (character >= '0' && character <= '9')
}

func modSiteIDBase(value string) string {
	var builder strings.Builder
	previousSeparator := false
	for _, character := range strings.ToLower(strings.TrimSpace(value)) {
		isASCIIAlphanumeric := (character >= 'a' && character <= 'z') || (character >= '0' && character <= '9')
		if isASCIIAlphanumeric {
			builder.WriteRune(character)
			previousSeparator = false
			continue
		}
		if !previousSeparator && builder.Len() > 0 {
			builder.WriteByte('_')
			previousSeparator = true
		}
	}
	siteID := strings.Trim(builder.String(), "_")
	if siteID == "" {
		return "mod"
	}
	if len(siteID) > maxProjectSiteIDLength {
		siteID = strings.Trim(siteID[:maxProjectSiteIDLength], "_")
	}
	return siteID
}
