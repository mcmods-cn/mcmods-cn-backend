package database

import (
	"context"
	_ "embed"
	"errors"
	"net/mail"
	"os"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/security"
	"mcmods-cn-backend/internal/systemactor"
)

// The English columns are the source for en-US. Keep the other seven
// translations keyed by stable codes, independent of insertion order.
//
//go:embed translations/permissions.json
var permissionTranslations string

//go:embed translations/roles.json
var roleTranslations string

//go:embed translations/creator_role_definitions.json
var creatorRoleTranslations string

//go:embed translations/currencies.json
var currencyTranslations string

//go:embed translations/shop_items.json
var shopItemTranslations string

type seedPermission struct {
	Code        string
	Module      string
	Name        string
	Description string
	AccessType  string
}

type seedUser struct {
	Username    string
	Email       string
	Status      string
	Permissions []string
}

type seedRole struct {
	Code        string
	Parent      string
	Name        string
	Description string
	Weight      int
	Permissions []string
	Denials     []string
}

const defaultRolesSettingKey = "permission.default_roles"

var seedPermissions = withMemberQuotas([]seedPermission{
	{Code: "*", Module: "security", Name: "All permissions", Description: "Internal wildcard used by fail-closed security roles.", AccessType: "security"},
	{Code: "admin.*", Module: "admin", Name: "All administration permissions", Description: "Grants access to every administration capability.", AccessType: "administration"},
	{Code: "admin.access", Module: "admin", Name: "Access administration", Description: "Allows access to the administration console.", AccessType: "administration"},
	{Code: "admin.config.read", Module: "settings", Name: "Read system configuration", Description: "Allows reading system configuration.", AccessType: "read"},
	{Code: "admin.config.write", Module: "settings", Name: "Write system configuration", Description: "Allows modifying system configuration.", AccessType: "write"},
	{Code: "security.anti-abuse.read", Module: "security", Name: "Read anti-abuse events", Description: "Allows viewing anti-abuse summaries, rules and redacted events.", AccessType: "security"},
	{Code: "security.anti-abuse.write", Module: "security", Name: "Manage anti-abuse controls", Description: "Allows changing anti-abuse rules and restrictions.", AccessType: "security"},
	{Code: "security.anti-abuse.sensitive", Module: "security", Name: "Read sensitive anti-abuse identifiers", Description: "Allows viewing complete hashed network and device identifiers.", AccessType: "security"},
	{Code: "security.anti-abuse.rate_multiplier.<num>", Module: "security", Name: "Anti-abuse rate limit allowance", Description: "Numeric permission; replace <num> with the percentage of the normal request-count allowance.", AccessType: "security"},
	{Code: "security.anti-abuse.rate_multiplier.100", Module: "security", Name: "Anti-abuse rate limit allowance: 100%", Description: "Default request-count allowance for registered users.", AccessType: "security"},
	{Code: "security.anti-abuse.rate_multiplier.1000", Module: "security", Name: "Anti-abuse rate limit allowance: 1000%", Description: "High request-count allowance reserved for trusted internal automation.", AccessType: "security"},
	{Code: "security.anti-abuse.rate_multiplier.review_submit.<num>", Module: "security", Name: "Review submission rate limit allowance", Description: "Numeric permission; replace <num> with the percentage allowance for review.submit requests.", AccessType: "security"},
	{Code: "security.anti-abuse.rate_multiplier.review_submit.1000", Module: "security", Name: "Review submission rate limit allowance: 1000%", Description: "High review submission allowance reserved for trusted internal automation.", AccessType: "security"},

	{Code: "user.diagnostics.read", Module: "user", Name: "Read account diagnostics", Description: "Read private login and registration details for an audited purpose.", AccessType: "security"},
	{Code: "user.read", Module: "user", Name: "Read users", Description: "Allows reading user accounts and login information.", AccessType: "read"},
	{Code: "user.write", Module: "user", Name: "Manage users", Description: "Allows modifying user accounts, status and security settings.", AccessType: "write"},
	{Code: "user.follow.create", Module: "user", Name: "Follow users", Description: "Allows following another user.", AccessType: "write"},
	{Code: "user.follow.receive", Module: "user", Name: "Receive followers", Description: "Allows the account to be followed.", AccessType: "read"},
	{Code: "user.message.send", Module: "user", Name: "Send direct messages", Description: "Allows sending direct messages.", AccessType: "write"},
	{Code: "user.message.receive", Module: "user", Name: "Receive direct messages", Description: "Allows receiving direct messages.", AccessType: "read"},
	{Code: "user.avatar.update", Module: "user", Name: "Update avatar", Description: "Allows changing the account avatar.", AccessType: "write"},
	{Code: "user.avatar.animated", Module: "user", Name: "Use animated avatar", Description: "Allows GIF or APNG avatars.", AccessType: "read"},
	{Code: "user.ai.daily_token_limit.<num>", Module: "user", Name: "Daily AI token limit", Description: "Numeric permission; replace <num> with the daily token allowance.", AccessType: "read"},
	{Code: "user.ai.daily_token_limit.20000", Module: "user", Name: "Daily AI token limit: 20,000", Description: "Default daily AI translation allowance for registered users.", AccessType: "read"},
	{Code: "user.file.daily_limit.<num>", Module: "user", Name: "Daily upload limit", Description: "Numeric permission; replace <num> with MiB allowed per day.", AccessType: "read"},
	{Code: "user.file.total_limit.<num>", Module: "user", Name: "Total upload limit", Description: "Numeric permission; replace <num> with the total stored MiB.", AccessType: "read"},
	{Code: "user.file.single_limit.<num>", Module: "user", Name: "Single file limit", Description: "Numeric permission; replace <num> with maximum MiB per file.", AccessType: "read"},
	{Code: "user.draft.retention_seconds.<num>", Module: "user", Name: "Draft retention period", Description: "Numeric permission; replace <num> with the number of seconds that each autosaved draft remains available.", AccessType: "read"},
	{Code: "user.draft.retention_seconds.2592000", Module: "user", Name: "Draft retention: 30 days", Description: "Keeps registered users' autosaved drafts for 2,592,000 seconds.", AccessType: "read"},

	{Code: "skin.library.upload", Module: "skin", Name: "Upload skin library assets", Description: "Allows uploading skins and capes to the user's library.", AccessType: "write"},
	{Code: "skin.library.limit.<num>", Module: "skin", Name: "Skin library asset limit", Description: "Numeric permission; replace <num> with the maximum number of active skin library assets.", AccessType: "read"},
	{Code: "skin.profile.create", Module: "skin", Name: "Create player profiles", Description: "Allows creating Minecraft player profiles.", AccessType: "write"},
	{Code: "skin.profile.write", Module: "skin", Name: "Manage player profiles", Description: "Allows editing owned Minecraft player profiles and their textures.", AccessType: "write"},
	{Code: "skin.launcher.login", Module: "skin", Name: "Use launcher login", Description: "Allows authenticating through the third-party Yggdrasil service.", AccessType: "read"},
	{Code: "skin.profile.limit.<num>", Module: "skin", Name: "Player profile limit", Description: "Numeric permission; replace <num> with the maximum number of player profiles.", AccessType: "read"},
	{Code: "skin.admin", Module: "skin", Name: "Manage the skin service", Description: "Allows moderating skin assets, player profiles and launcher sessions.", AccessType: "administration"},

	{Code: "permission.read", Module: "permission", Name: "Read permissions", Description: "Allows reading permission groups, nodes and assignments.", AccessType: "read"},
	{Code: "permission.write", Module: "permission", Name: "Manage permissions", Description: "Allows changing permission groups, nodes and assignments.", AccessType: "administration"},

	{Code: "creator.create", Module: "creator", Name: "Create authors and teams", Description: "Allows creating author or team profiles.", AccessType: "write"},
	{Code: "creator.edit", Module: "creator", Name: "Edit authors and teams", Description: "Allows administrative changes to author or team profiles.", AccessType: "write"},
	{Code: "creator.claim", Module: "creator", Name: "Claim personal authors", Description: "Allows submitting a personal-author identity claim.", AccessType: "write"},
	{Code: "creator.claim.review", Module: "creator", Name: "Review author claims", Description: "Allows approving or rejecting personal-author claims.", AccessType: "moderation"},
	{Code: "project.editor.apply", Module: "project", Name: "Apply as project editor", Description: "Allows applying for a project-scoped site editor assignment.", AccessType: "write"},
	{Code: "project.editor.review", Module: "project", Name: "Review project editor applications", Description: "Allows approving and revoking project-scoped editor assignments.", AccessType: "moderation"},
	{Code: "project.authorship.manage", Module: "project", Name: "Manage project authorship", Description: "Allows changing permission-granting project author relations.", AccessType: "administration"},
	{Code: "project.team_relation.manage", Module: "project", Name: "Manage project team relations", Description: "Allows changing permission-granting project team relations.", AccessType: "administration"},
	{Code: "team.members.manage", Module: "creator", Name: "Manage team authors", Description: "Allows changing the authors contained in a team.", AccessType: "administration"},
	{Code: "team.members.review", Module: "creator", Name: "Review team author changes", Description: "Allows approving permission-sensitive team membership changes.", AccessType: "moderation"},
	{Code: "creator.role.write", Module: "creator", Name: "Manage team roles", Description: "Allows creating custom team role definitions.", AccessType: "write"},

	{Code: "activity.read", Module: "activity", Name: "Read user activity", Description: "Allows searching the batched user operation log.", AccessType: "read"},

	{Code: "economy.read", Module: "economy", Name: "Read economy settings", Description: "Allows reading currencies, balances and economy configuration.", AccessType: "read"},
	{Code: "economy.write", Module: "economy", Name: "Manage economy settings", Description: "Allows modifying currencies and economy configuration.", AccessType: "write"},
	{Code: "economy.balance.write", Module: "economy", Name: "Adjust user balances", Description: "Allows changing a user's currency balance while recording an immutable ledger entry.", AccessType: "write"},
	{Code: "economy.checkin", Module: "economy", Name: "Check in", Description: "Allows claiming the configured daily check-in reward.", AccessType: "write"},
	{Code: "economy.transfer", Module: "economy", Name: "Transfer currency", Description: "Allows transferring currency to another user.", AccessType: "write"},

	{Code: "shop.read", Module: "shop", Name: "Read shop settings", Description: "Allows reading all shop items and configuration.", AccessType: "read"},
	{Code: "shop.write", Module: "shop", Name: "Manage shop settings", Description: "Allows creating and modifying shop items.", AccessType: "write"},
	{Code: "shop.purchase", Module: "shop", Name: "Purchase shop items", Description: "Allows purchasing an item from the site shop.", AccessType: "write"},
	{Code: "shop.use", Module: "shop", Name: "Use shop items", Description: "Allows using an owned shop item.", AccessType: "write"},
	{Code: "shop.profile_background.purchase", Module: "shop", Name: "Purchase profile background", Description: "Allows purchasing the profile background item.", AccessType: "write"},
	{Code: "shop.profile_background.use", Module: "shop", Name: "Use profile background", Description: "Allows applying a custom profile background.", AccessType: "write"},
	{Code: "shop.project_heat_boost.purchase", Module: "shop", Name: "Purchase project heat boost", Description: "Allows purchasing a project heat boost item.", AccessType: "write"},
	{Code: "shop.project_heat_boost.use", Module: "shop", Name: "Use project heat boost", Description: "Allows applying an owned heat boost to an editable project.", AccessType: "write"},
	{Code: "shop.server_heat_boost.purchase", Module: "shop", Name: "Purchase server heat boost", Description: "Allows purchasing a server heat boost item.", AccessType: "write"},
	{Code: "shop.server_heat_boost.use", Module: "shop", Name: "Use server heat boost", Description: "Allows applying an owned heat boost to an editable server.", AccessType: "write"},

	{Code: "level.read", Module: "level", Name: "Read level settings", Description: "Allows reading level thresholds and role-track binding.", AccessType: "read"},
	{Code: "level.write", Module: "level", Name: "Manage level settings", Description: "Allows modifying level thresholds and role-track binding.", AccessType: "write"},
	{Code: "task.read", Module: "task", Name: "Read task settings", Description: "Allows reading all task definitions and progress rules.", AccessType: "read"},
	{Code: "task.write", Module: "task", Name: "Manage task settings", Description: "Allows creating and modifying task definitions.", AccessType: "write"},

	{Code: "mail.read", Module: "mail", Name: "Read mail configuration", Description: "Allows reading mail service configuration and templates.", AccessType: "read"},
	{Code: "mail.write", Module: "mail", Name: "Manage mail configuration", Description: "Allows modifying SMTP settings, templates and sending tests.", AccessType: "write"},
	{Code: "oss.read", Module: "oss", Name: "Read OSS", Description: "Allows reading OSS settings, files, scans and statistics.", AccessType: "read"},
	{Code: "oss.write", Module: "oss", Name: "Manage OSS", Description: "Allows modifying OSS settings and managing private objects.", AccessType: "write"},
	{Code: "log.read", Module: "log", Name: "Read logs", Description: "Allows searching system, user, security, API and task logs.", AccessType: "read"},
	{Code: "log.write", Module: "log", Name: "Manage logs", Description: "Allows modifying log retention and cleanup policies.", AccessType: "write"},
	{Code: "ai.read", Module: "ai", Name: "Read AI system", Description: "Allows reading AI providers, models, tasks and usage.", AccessType: "read"},
	{Code: "ai.write", Module: "ai", Name: "Manage AI system", Description: "Allows modifying AI providers, models and task bindings.", AccessType: "write"},
	{Code: "ai.task.enqueue", Module: "ai", Name: "Enqueue AI tasks", Description: "Allows enqueueing asynchronous AI work.", AccessType: "write"},
	{Code: "ai.task.consume", Module: "ai", Name: "Consume AI tasks", Description: "Allows workers to consume asynchronous AI work.", AccessType: "write"},
	{Code: "notification.system.publish", Module: "notification", Name: "Publish system notifications", Description: "Allows publishing a system notification to users.", AccessType: "write"},
	{Code: "notification.translate", Module: "notification", Name: "Translate notifications", Description: "Allows AI translation of received notifications.", AccessType: "write"},
	{Code: "notification.template.manage", Module: "notification", Name: "Manage notification templates", Description: "Allows editing localized system notification templates.", AccessType: "write"},
	{Code: "favorite.modpack_export", Module: "favorite", Name: "Export favorite collection", Description: "Allows exporting compatible favorite Mods as a Modrinth modpack.", AccessType: "write"},
	{Code: "favorite.modpack_export.view_own", Module: "favorite", Name: "View own export reports", Description: "Allows reading the account's own collection export tasks and reports.", AccessType: "read"},
	{Code: "sticker.view", Module: "sticker", Name: "View stickers", Description: "Allows resolving enabled system sticker metadata.", AccessType: "read"},
	{Code: "sticker.manage", Module: "sticker", Name: "Manage stickers", Description: "Allows managing sticker packs, translations and publication state.", AccessType: "write"},
	{Code: "sticker.upload", Module: "sticker", Name: "Upload sticker images", Description: "Allows attaching validated PNG and GIF assets to system stickers.", AccessType: "write"},
	{Code: "project.follow", Module: "project", Name: "Follow projects", Description: "Allows subscribing to public project updates.", AccessType: "write"},
	{Code: "project.follow.view_own", Module: "project", Name: "View own project follows", Description: "Allows reading and managing the account's own project subscriptions.", AccessType: "read"},
	{Code: "content.review", Module: "review", Name: "Review content", Description: "Allows reviewing content changes, files and reports.", AccessType: "moderation"},
	{Code: "content.write", Module: "content", Name: "Manage content", Description: "Allows creating and editing site content.", AccessType: "write"},
	{Code: "content.no-review", Module: "content", Name: "Bypass content review", Description: "Allows catalog and localized content changes to publish without review.", AccessType: "read"},
	{Code: "content.translate", Module: "content", Name: "Translate content", Description: "Allows requesting quota-backed AI translations for unsupported content languages.", AccessType: "write"},
	{Code: "global_resource.list", Module: "content", Name: "List global resources", Description: "Allows browsing the administration-only global resource directory.", AccessType: "read"},
	{Code: "global_resource.view", Module: "content", Name: "View global resources", Description: "Allows reading administration-only global resource technical details.", AccessType: "read"},
	{Code: "global_resource.binding.view", Module: "content", Name: "View global resource bindings", Description: "Allows reading the projects and data versions bound to a global resource.", AccessType: "read"},
	{Code: "log_share.list", Module: "log_share", Name: "List log shares", Description: "Allows administrators to list sanitized log shares.", AccessType: "read"},
	{Code: "log_share.view", Module: "log_share", Name: "View log shares", Description: "Allows administrators to inspect sanitized log-share metadata and content.", AccessType: "read"},
	{Code: "log_share.moderate", Module: "log_share", Name: "Moderate log shares", Description: "Allows administrators to moderate sanitized log shares.", AccessType: "moderation"},
	{Code: "log_share.delete", Module: "log_share", Name: "Delete log shares", Description: "Allows administrators to invalidate another user's log share.", AccessType: "write"},
	{Code: "log_share.redaction_reprocess", Module: "log_share", Name: "Reprocess log redaction", Description: "Allows administrators to request redaction with the current rule version.", AccessType: "write"},
	{Code: "rating.create", Module: "rating", Name: "Rate projects", Description: "Allows submitting, updating and removing the account's own project and server ratings.", AccessType: "write"},
	{Code: "rating.read", Module: "rating", Name: "Read rating details", Description: "Allows opening the individual ratings and messages submitted by other users.", AccessType: "read"},
	{Code: "community.tutorial.create", Module: "community", Name: "Publish tutorials", Description: "Allows submitting tutorials.", AccessType: "write"},
	{Code: "community.issue.create", Module: "community", Name: "Publish issue reports", Description: "Allows submitting bug and feature reports.", AccessType: "write"},
	{Code: "community.news.create", Module: "community", Name: "Publish news", Description: "Allows submitting news articles.", AccessType: "write"},
	{Code: "community.discussion.create", Module: "community", Name: "Publish questions", Description: "Allows submitting questions and discussion posts.", AccessType: "write"},
	{Code: "community.edit", Module: "community", Name: "Edit community posts", Description: "Allows editing all community publications.", AccessType: "write"},
	{Code: "community.no-review", Module: "community", Name: "Bypass community review", Description: "Allows publishing community posts without review.", AccessType: "read"},
	{Code: "modpack.create", Module: "modpack", Name: "Submit modpacks", Description: "Allows creating modpack projects.", AccessType: "write"},
	{Code: "reference.unresolved.read", Module: "content", Name: "Read unresolved references", Description: "Allows viewing the site-wide list of referenced projects and resources that have not been collected yet.", AccessType: "read"},

	{Code: "server.create", Module: "server", Name: "Submit servers", Description: "Allows submitting a reachable Minecraft server for review.", AccessType: "write"},
	{Code: "server.create.no-review", Module: "server", Name: "Publish servers without review", Description: "Allows submitted Minecraft servers to be published immediately.", AccessType: "write"},
	{Code: "server.review", Module: "server", Name: "Review servers", Description: "Allows reviewing server submissions and their proof files.", AccessType: "moderation"},
	{Code: "server.edit.<serverID>", Module: "server", Name: "Edit one server", Description: "Variable permission; replace <serverID> with a server public ID.", AccessType: "write"},

	{Code: "project.create", Module: "project", Name: "Create projects", Description: "Allows creating mods and other projects.", AccessType: "write"},
	{Code: "project.create.plugin", Module: "project", Name: "Submit plugins", Description: "Allows creating plugin projects.", AccessType: "write"},
	{Code: "project.create.map", Module: "project", Name: "Submit maps", Description: "Allows creating map projects.", AccessType: "write"},
	{Code: "project.create.resource_pack", Module: "project", Name: "Submit resource packs", Description: "Allows creating resource-pack projects.", AccessType: "write"},
	{Code: "project.create.shader_pack", Module: "project", Name: "Submit shader packs", Description: "Allows creating shader-pack projects.", AccessType: "write"},
	{Code: "project.create.datapack", Module: "project", Name: "Submit data packs", Description: "Allows creating data-pack projects.", AccessType: "write"},
	{Code: "project.create.addon", Module: "project", Name: "Submit add-on resources", Description: "Allows creating add-on resource projects.", AccessType: "write"},
	{Code: "project.edit", Module: "project", Name: "Edit projects and project content", Description: "Allows editing every project and all content scoped to those projects.", AccessType: "write"},
	{Code: "project.review", Module: "project", Name: "Review projects", Description: "Allows reviewing project changes.", AccessType: "moderation"},
	{Code: "project.no-review", Module: "project", Name: "Bypass project review", Description: "Allows project changes to publish without review.", AccessType: "read"},
	{Code: "project.edit.<projectID>", Module: "project", Name: "Edit one project and its content", Description: "Variable permission; replace <projectID> with a project unique ID to edit that project and all content scoped to it.", AccessType: "write"},
	{Code: "project.review.<projectID>", Module: "project", Name: "Project review template", Description: "Variable permission; replace <projectID> with a project unique ID.", AccessType: "moderation"},
	{Code: "project.delete.<projectID>", Module: "project", Name: "Project delete template", Description: "Variable permission; replace <projectID> with a project unique ID.", AccessType: "write"},
	{Code: "project.no-review.<projectID>", Module: "project", Name: "Project review bypass template", Description: "Variable permission; replace <projectID> with a project unique ID.", AccessType: "read"},
	{Code: "project.download.upload.<projectID>", Module: "project", Name: "Project file upload template", Description: "Variable permission; replace <projectID> with a project unique ID to upload and manage on-site download files.", AccessType: "write"},

	{Code: "comment.create", Module: "comment", Name: "Publish comments", Description: "Allows publishing comments and replies.", AccessType: "write"},
	{Code: "comment.edit.own", Module: "comment", Name: "Edit own comments", Description: "Allows editing comments authored by the current user.", AccessType: "write"},
	{Code: "comment.delete.own", Module: "comment", Name: "Delete own comments", Description: "Allows deleting comments authored by the current user.", AccessType: "write"},
	{Code: "comment.react", Module: "comment", Name: "React to comments", Description: "Allows adding and removing reactions on comments.", AccessType: "write"},
	{Code: "report.create", Module: "moderation", Name: "Create reports", Description: "Allows reporting supported site content, comments and profiles.", AccessType: "write"},
	{Code: "report.view_own", Module: "moderation", Name: "View own reports", Description: "Allows reading reports created by the current user.", AccessType: "read"},
	{Code: "report.review", Module: "moderation", Name: "Review reports", Description: "Allows claiming and resolving the report queue.", AccessType: "moderation"},
	{Code: "report.snapshot.view", Module: "moderation", Name: "View report snapshots", Description: "Allows viewing immutable reported-content snapshots.", AccessType: "moderation"},
	{Code: "report.evidence.view", Module: "moderation", Name: "View report evidence", Description: "Allows issuing short-lived access to private evidence.", AccessType: "security"},
	{Code: "report.action.delete", Module: "moderation", Name: "Delete reported content", Description: "Allows applying the normal deletion flow from a report.", AccessType: "moderation"},
	{Code: "report.action.ban", Module: "moderation", Name: "Ban reported users", Description: "Allows creating ban records from a valid report.", AccessType: "moderation"},
	{Code: "report.action.reopen", Module: "moderation", Name: "Reopen reports", Description: "Allows reopening a resolved report.", AccessType: "moderation"},
	{Code: "report.action.takeover", Module: "moderation", Name: "Take over reports", Description: "Allows taking responsibility for another reviewer's claimed report with an audited reason.", AccessType: "administration"},
	{Code: "ban.create", Module: "moderation", Name: "Create bans", Description: "Allows temporary and permanent account bans.", AccessType: "moderation"},
	{Code: "ban.revoke", Module: "moderation", Name: "Revoke bans", Description: "Allows ending an active account ban.", AccessType: "moderation"},
	{Code: "ban.view_internal", Module: "moderation", Name: "View internal ban notes", Description: "Allows reading non-public moderation notes.", AccessType: "security"},
	{Code: "account.banned", Module: "security", Name: "Account is banned", Description: "Marker permission used by the mutation firewall.", AccessType: "security"},
	{Code: "site_affairs.about.manage", Module: "site_affairs", Name: "Manage about page", Description: "Allows editing localized about-site content.", AccessType: "administration"},
	{Code: "site_affairs.changelog.manage", Module: "site_affairs", Name: "Manage site changelog", Description: "Allows publishing localized site changelog entries.", AccessType: "administration"},
	{Code: "seed_crawler.view", Module: "automation", Name: "View seed crawler", Description: "Allows viewing crawler configuration and runs.", AccessType: "read"},
	{Code: "seed_crawler.configure", Module: "automation", Name: "Configure seed crawler", Description: "Allows changing seed crawler policy.", AccessType: "administration"},
	{Code: "seed_crawler.run", Module: "automation", Name: "Run seed crawler", Description: "Allows dry-running or scheduling the seed crawler.", AccessType: "administration"},
	{Code: "project.auto_update.view", Module: "automation", Name: "View project auto update", Description: "Allows viewing update settings and runs.", AccessType: "read"},
	{Code: "project.auto_update.configure", Module: "automation", Name: "Configure project auto update", Description: "Allows configuring updates for an authorized project.", AccessType: "write"},
	{Code: "project.auto_update.run", Module: "automation", Name: "Run project auto update", Description: "Allows checking an authorized project immediately.", AccessType: "write"},
	{Code: "project.auto_update.view_logs", Module: "automation", Name: "View project update logs", Description: "Allows reading update execution logs.", AccessType: "read"},
	{Code: "project.auto_update.redistribution_override", Module: "automation", Name: "Override redistribution policy", Description: "Allows documented license overrides.", AccessType: "administration"},
	{Code: "project.external_source.bind", Module: "automation", Name: "Bind external project source", Description: "Allows binding a verified external source.", AccessType: "write"},
	{Code: "comment.watch", Module: "comment", Name: "Watch comments", Description: "Allows watching comment branches for replies.", AccessType: "write"},
	{Code: "comment.moderate", Module: "comment", Name: "Moderate all comments", Description: "Allows editing and deleting comments on every target.", AccessType: "moderation"},
	{Code: "comment.pin", Module: "comment", Name: "Pin all comments", Description: "Allows pinning root comments on every target.", AccessType: "moderation"},
	{Code: "project.comment.moderate.<projectID>", Module: "comment", Name: "Moderate project comments", Description: "Variable permission; replace <projectID> with a project unique ID to moderate its comments.", AccessType: "moderation"},
	{Code: "project.comment.pin.<projectID>", Module: "comment", Name: "Pin project comments", Description: "Variable permission; replace <projectID> with a project unique ID to pin its root comments.", AccessType: "moderation"},
	{Code: "project.comment.role.developer.<projectID>", Module: "comment", Name: "Show verified project developer badge", Description: "Variable permission; controls the verified developer badge beside this project's comments.", AccessType: "read"},
	{Code: "project.comment.role.editor.<projectID>", Module: "comment", Name: "Show project editor badge", Description: "Variable permission; controls the project editor badge beside this project's comments.", AccessType: "read"},
})

var seedRoles = append([]seedRole{
	{
		Code: "registered", Name: "Registered user", Description: "Default permissions granted to a registered account.", Weight: 10,
		Permissions: slices.Concat(previousRegisteredGrants, additionalRegisteredGrants),
	},
	{
		Code: "project_developer.[ProjectID]", Name: "Verified project developer", Description: "Project access normally derived from verified authorship; administrators may bind it explicitly for exceptional cases.", Weight: 100,
		Permissions: []string{"project.edit.<projectID>", "project.review.<projectID>", "project.download.upload.<projectID>", "project.comment.moderate.<projectID>", "project.comment.pin.<projectID>", "project.comment.role.developer.<projectID>"},
	},
	{
		Code: "project_editor.[ProjectID]", Name: "Project editor", Description: "Project-scoped editor access normally approved through an application; administrators may bind it explicitly for exceptional cases.", Weight: 50,
		Permissions: []string{"project.edit.<projectID>", "project.review.<projectID>", "project.comment.role.editor.<projectID>"},
	},
	{Code: "banned", Name: "Banned account", Description: "High-priority fail-closed denial role applied without removing existing roles.", Weight: 2_000_000_000, Permissions: []string{"account.banned"}, Denials: []string{"*"}},
}, memberRoles...)

var administratorSeed = seedUser{
	Username: "admin",
	Status:   "active",
	Permissions: []string{
		"admin.*", "admin.access", "admin.config.read", "admin.config.write",
		"user.read", "user.diagnostics.read", "user.write", "permission.read", "permission.write",
		"creator.create", "creator.edit", "creator.claim", "creator.claim.review", "creator.role.write",
		"project.editor.apply", "project.editor.review", "project.authorship.manage", "project.team_relation.manage", "team.members.manage", "team.members.review",
		"activity.read", "economy.read", "economy.write", "economy.balance.write", "economy.checkin", "economy.transfer",
		"shop.read", "shop.write", "shop.purchase", "shop.use",
		"shop.profile_background.purchase", "shop.profile_background.use",
		"shop.project_heat_boost.purchase", "shop.project_heat_boost.use",
		"shop.server_heat_boost.purchase", "shop.server_heat_boost.use",
		"level.read", "level.write", "task.read", "task.write",
		"mail.read", "mail.write", "oss.read", "oss.write", "log.read", "log.write",
		"ai.read", "ai.write", "ai.task.enqueue", "ai.task.consume",
		"notification.system.publish", "notification.translate", "notification.template.manage",
		"favorite.modpack_export", "favorite.modpack_export.view_own", "sticker.view", "sticker.manage", "sticker.upload", "project.follow", "project.follow.view_own",
		"content.review", "content.write", "content.no-review", "content.translate",
		"global_resource.list", "global_resource.view", "global_resource.binding.view",
		"log_share.list", "log_share.view", "log_share.moderate", "log_share.delete", "log_share.redaction_reprocess",
		"reference.unresolved.read",
		"server.create", "server.create.no-review", "server.review",
		"project.create", "project.edit", "project.review",
		"report.review", "report.snapshot.view", "report.evidence.view", "report.action.delete", "report.action.ban", "report.action.reopen", "report.action.takeover",
		"ban.create", "ban.revoke", "ban.view_internal", "site_affairs.about.manage", "site_affairs.changelog.manage",
		"seed_crawler.view", "seed_crawler.configure", "seed_crawler.run",
		"project.auto_update.view", "project.auto_update.configure", "project.auto_update.run", "project.auto_update.view_logs", "project.auto_update.redistribution_override", "project.external_source.bind",
	},
}

var autobotSeed = seedUser{
	Username: systemactor.AutobotUsername,
	Email:    systemactor.AutobotEmail,
	Status:   systemactor.AutobotStatus,
	Permissions: []string{
		"project.create", "project.create.plugin", "project.create.map", "project.create.resource_pack",
		"project.create.shader_pack", "project.create.datapack", "project.create.addon",
		"project.edit", "project.no-review", "content.no-review",
		"security.anti-abuse.rate_multiplier.1000",
		"security.anti-abuse.rate_multiplier.review_submit.1000",
	},
}

func insertSeedPermissions(ctx context.Context, tx pgx.Tx, permissions []seedPermission) error {
	var codes, modules, names, descriptions, kinds []string
	for _, p := range permissions {
		if p.AccessType == "" {
			return errors.New("missing permission type for " + p.Code)
		}
		codes = append(codes, p.Code)
		modules = append(modules, p.Module)
		names = append(names, p.Name)
		descriptions = append(descriptions, p.Description)
		kinds = append(kinds, seedPermissionAccessType(p))
	}
	if _, err := tx.Exec(ctx, `insert into permissions(code,module,name,description,access_type,translations)
 select p.*, ($6::jsonb->p.code) || jsonb_build_object('en-US',jsonb_build_object('name',p.name,'description',p.description))
 from unnest($1::text[],$2::text[],$3::text[],$4::text[],$5::text[]) p(code,module,name,description,access_type)
 on conflict(code) do nothing`,
		codes, modules, names, descriptions, kinds, permissionTranslations); err != nil {
		return err
	}
	return nil
}

func insertSeedRoles(ctx context.Context, tx pgx.Tx, definitions []seedRole) error {
	var roles, titles, details, parents []string
	var weights []int
	for _, r := range definitions {
		roles = append(roles, r.Code)
		titles = append(titles, r.Name)
		details = append(details, r.Description)
		weights = append(weights, r.Weight)
		parents = append(parents, r.Parent)
	}
	if _, err := tx.Exec(ctx, `insert into roles(code,name,description,weight,parents,status,translations)
 select r.code,r.name,r.description,r.weight,case when r.parent='' then '{}'::text[] else array[r.parent] end,
 'active', ($5::jsonb->r.code) || jsonb_build_object('en-US',jsonb_build_object('name',r.name,'description',r.description))
 from unnest($1::text[],$2::text[],$3::text[],$4::int[],$6::text[]) r(code,name,description,weight,parent)`,
		roles, titles, details, weights, roleTranslations, parents); err != nil {
		return err
	}
	return insertSeedRoleGrants(ctx, tx, definitions)
}

func insertSeedRoleGrants(ctx context.Context, tx pgx.Tx, definitions []seedRole) error {
	var roleCodes, nodes []string
	var grants []bool
	for _, r := range definitions {
		for i, set := range [][]string{r.Permissions, r.Denials} {
			for _, node := range set {
				roleCodes = append(roleCodes, r.Code)
				nodes = append(nodes, node)
				grants = append(grants, i == 0)
			}
		}
	}
	tag, err := tx.Exec(ctx, `insert into role_permissions(role_id,permission_id,allow)
 select r.id,p.id,b.allowed from unnest($1::text[],$2::text[],$3::boolean[]) b(role_code,node,allowed)
 join roles r on r.code=b.role_code join permissions p on p.code=b.node`, roleCodes, nodes, grants)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != int64(len(nodes)) {
		return errors.New("incomplete seed role bindings")
	}
	return nil
}

// seedNewDatabase runs inside Initialize's schema transaction. A later boot
// never re-applies account, role, permission or policy defaults.
func seedNewDatabase(ctx context.Context, tx pgx.Tx) error {
	if err := insertSeedPermissions(ctx, tx, seedPermissions); err != nil {
		return err
	}
	if err := insertSeedRoles(ctx, tx, seedRoles); err != nil {
		return err
	}
	if err := installMemberTrack(ctx, tx, false); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `insert into system_settings(key,value,updated_at)
		values($1,'{"registeredRole":"registered"}'::jsonb,now())`, defaultRolesSettingKey); err != nil {
		return err
	}
	if err := seedGovernanceAutomationDefaults(ctx, tx); err != nil {
		return err
	}
	// These rows originate in fingerprinted installation statements. Complete
	// their localized metadata here without changing the generation-180 DDL.
	for _, catalog := range []struct{ table, labels string }{
		{"creator_role_definitions", creatorRoleTranslations},
		{"currencies", currencyTranslations},
		{"shop_items", shopItemTranslations},
	} {
		if _, err := tx.Exec(ctx, `update `+pgx.Identifier{catalog.table}.Sanitize()+` t
            set translations = ($1::jsonb->t.code) ||
                jsonb_build_object('en-US',jsonb_build_object('name',t.name,'description',t.description)) ||
                t.translations`, catalog.labels); err != nil {
			return err
		}
	}
	if err := explainTeamAccess(ctx, tx); err != nil {
		return err
	}
	if err := seedContentTranslations(ctx, tx); err != nil {
		return err
	}
	return insertSeedUser(ctx, tx, autobotSeed, "password-login-disabled", false)
}

func seedBootstrapAdmin(ctx context.Context, tx pgx.Tx) error {
	password := os.Getenv("SEED_ADMIN_PASSWORD")
	if !security.ValidPasswordLength(password) {
		return errors.New("SEED_ADMIN_PASSWORD must contain 8 to 1024 bytes")
	}
	admin := administratorSeed
	admin.Email = strings.ToLower(strings.TrimSpace(os.Getenv("SEED_ADMIN_EMAIL")))
	emailVerified := admin.Email != ""
	if emailVerified {
		address, err := mail.ParseAddress(admin.Email)
		if err != nil || address.Address != admin.Email || len(admin.Email) > 320 {
			return errors.New("SEED_ADMIN_EMAIL must contain one email address")
		}
	} else {
		admin.Email = "admin@mcmods.invalid"
	}
	hash, err := security.HashPassword(password)
	if err != nil {
		return err
	}
	return insertSeedUser(ctx, tx, admin, hash, emailVerified)
}

func insertSeedUser(ctx context.Context, tx pgx.Tx, user seedUser, passwordHash string, emailVerified bool) error {
	var userID int64
	if err := tx.QueryRow(ctx, `insert into users(username,email,password_hash,email_verified,status)
		values($1,$2,$3,$4,$5) returning id`, user.Username, user.Email, passwordHash, emailVerified, user.Status).Scan(&userID); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `insert into user_permissions(user_id,permission_id,allow,source,source_key,updated_at)
 select $1,id,true,'system_seed','default_users',now() from permissions where code=any($2)`, userID, user.Permissions)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != int64(len(user.Permissions)) {
		return errors.New("incomplete user seed bindings")
	}
	return nil
}

// Change only the shipped descriptions. Preserve custom translations, names
// and the distinction between a credit role and inherited team authority.
func explainTeamAccess(ctx context.Context, tx pgx.Tx) error {
	const oldDescriptions = `{"zh-CN": "参与一般贡献，不获得项目访问权限", "zh-TW": "參與一般貢獻，未授予專案存取權", "ja-JP": "一般的な貢献を行います。プロジェクトのアクセス権は付与されません。", "fr-FR": "Contribution générale sans droit d’accès au projet", "de-DE": "Allgemeine Mitarbeit ohne Projektzugriff", "es-ES": "Contribución general sin acceso al proyecto", "ru-RU": "Общий вклад без предоставления доступа к проекту", "en-US": "General contribution without project access"}`
	const description = "General contribution. Approved members can inherit their team's project access."
	_, err := tx.Exec(ctx, `update creator_role_definitions r set
 description=case when description=$1::jsonb->>'en-US' then $2 else description end,
 translations=coalesce((select jsonb_object_agg(lang,
 case when value->>'description'=$1::jsonb->>lang then
 jsonb_set(value,'{description}',case when lang='en-US' then to_jsonb($2::text) else $3::jsonb->'contributor'->lang->'description' end)
 else value end) from jsonb_each(r.translations) l(lang,value)),r.translations)
 where code='contributor' and not is_custom`, oldDescriptions, description, creatorRoleTranslations)
	return err
}
