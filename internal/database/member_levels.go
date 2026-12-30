package database

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

const memberTrackCode = "member_levels"

// The numeric resolver takes the largest allowed leaf in each family. Keep
// the baseline on registered and materialize only the current upgrades.
type memberQuotas struct {
	singleMiB, dailyMiB, totalMiB                    int
	tokens, draftDays, assets, profiles, ratePercent int
}

func (q memberQuotas) permissions() []seedPermission {
	node := func(prefix string, value int, name, description string) seedPermission {
		module, _, _ := strings.Cut(prefix, ".")
		kind := "read"
		if module == "security" {
			kind = "security"
		}
		return seedPermission{Code: prefix + "." + strconv.Itoa(value), Module: module, Name: name, Description: description, AccessType: kind}
	}
	return []seedPermission{
		node("user.file.single_limit", q.singleMiB, fmt.Sprintf("File size · %d MiB", q.singleMiB),
			fmt.Sprintf("Upload files up to %d MiB each.", q.singleMiB)),
		node("user.file.daily_limit", q.dailyMiB, fmt.Sprintf("Daily uploads · %d MiB", q.dailyMiB),
			fmt.Sprintf("Upload up to %d MiB of files per day.", q.dailyMiB)),
		node("user.file.total_limit", q.totalMiB, fmt.Sprintf("File storage · %d MiB", q.totalMiB),
			fmt.Sprintf("Store up to %d MiB of uploaded files.", q.totalMiB)),
		node("user.ai.daily_token_limit", q.tokens, fmt.Sprintf("Daily AI tokens · %d", q.tokens),
			fmt.Sprintf("Use up to %d AI tokens per day for translation.", q.tokens)),
		node("user.draft.retention_seconds", q.draftDays*86400, fmt.Sprintf("Draft retention · %d days", q.draftDays),
			fmt.Sprintf("Keep autosaved drafts for %d days.", q.draftDays)),
		node("skin.library.limit", q.assets, fmt.Sprintf("Skin library · %d items", q.assets),
			fmt.Sprintf("Keep up to %d active skins and capes in your library.", q.assets)),
		node("skin.profile.limit", q.profiles, fmt.Sprintf("Player profiles · %d", q.profiles),
			fmt.Sprintf("Create up to %d player profiles.", q.profiles)),
		node("security.anti-abuse.rate_multiplier", q.ratePercent, fmt.Sprintf("Request allowance · %d%%", q.ratePercent),
			fmt.Sprintf("Use %d%% of the standard request count allowance.", q.ratePercent)),
	}
}

type memberLevel struct {
	xp                 int64
	quotas             memberQuotas
	title, description string
	unlocks            []string
}

// Ordered by track position. The XP thresholds are inclusive. Each row
// lists single/daily/total MiB, daily AI tokens, draft days, skin assets,
// player profiles and request allowance as a percentage of the normal rate.
var memberLevels = []memberLevel{
	{0, memberQuotas{16, 64, 256, 20000, 30, 50, 2, 100}, "Oak Sapling", "Submit projects for review and join the community.", nil},
	{10, memberQuotas{16, 80, 320, 20000, 30, 50, 2, 100}, "Birch Grove", "Translate notifications using your daily AI allowance.", []string{"notification.translate"}},
	{30, memberQuotas{20, 96, 384, 25000, 30, 75, 2, 100}, "Workbench", "Submit author and team profiles for review.", []string{"creator.create"}},
	{60, memberQuotas{20, 96, 512, 25000, 45, 75, 3, 100}, "Stone Pickaxe", "Keep draft build guides for 45 days while you test your designs.", nil},
	{100, memberQuotas{24, 128, 640, 30000, 45, 100, 3, 110}, "Coal Seam", "Transfer eligible currencies to other members.", []string{"economy.transfer"}},
	{150, memberQuotas{24, 128, 768, 30000, 60, 100, 3, 110}, "Copper Lantern", "Submit server listings for review.", []string{"server.create"}},
	{210, memberQuotas{32, 160, 896, 35000, 60, 125, 4, 110}, "Iron Anvil", "Upload a build archive of up to 32 MiB in one file.", nil},
	{280, memberQuotas{32, 160, 1024, 35000, 60, 125, 4, 120}, "Lapis Mosaic", "Buy and apply profile backgrounds.", []string{"shop.profile_background.purchase", "shop.profile_background.use"}},
	{360, memberQuotas{32, 192, 1280, 40000, 75, 150, 4, 120}, "Golden Rail", "Take your projects to new audiences with 40000 AI translation tokens per day.", nil},
	{450, memberQuotas{40, 192, 1536, 40000, 75, 150, 5, 125}, "Redstone Circuit", "Switch between five player profiles for your redstone experiments.", nil},
	{560, memberQuotas{40, 224, 1792, 45000, 90, 200, 5, 125}, "Amethyst Geode", "Collect up to 200 skins and capes in your library.", nil},
	{690, memberQuotas{48, 256, 2048, 45000, 90, 200, 5, 130}, "Slime Piston", "Use animated avatars on your profile.", []string{"user.avatar.animated"}},
	{840, memberQuotas{48, 256, 2304, 50000, 105, 250, 6, 130}, "Emerald Village", "Document your village with up to 256 MiB of uploads each day.", nil},
	{1010, memberQuotas{64, 320, 2560, 50000, 105, 250, 6, 140}, "Diamond Vein", "Share detailed cave maps in files up to 64 MiB each.", nil},
	{1200, memberQuotas{64, 320, 3072, 60000, 120, 300, 7, 140}, "Enchanted Library", "Keep unfinished enchantment guides in drafts for 120 days.", nil},
	{1420, memberQuotas{64, 384, 3584, 60000, 120, 300, 7, 150}, "Village Herald", "Submit community news for review.", []string{"community.news.create"}},
	{1670, memberQuotas{80, 384, 4096, 70000, 135, 350, 8, 150}, "Prismarine Reef", "Store up to 4 GiB of files, from reef photos to underwater builds.", nil},
	{1950, memberQuotas{80, 448, 4608, 70000, 135, 350, 8, 160}, "Ocean Monument", "Upload up to 448 MiB a day to document your ocean expeditions.", nil},
	{2260, memberQuotas{96, 448, 5120, 80000, 150, 400, 9, 160}, "Heart of the Sea", "Keep up to nine player profiles for adventures on land and at sea.", nil},
	{2600, memberQuotas{96, 512, 5632, 80000, 150, 400, 9, 175}, "Obsidian Gateway", "Bring back up to 512 MiB of files a day from your travels through the portal.", nil},
	{2980, memberQuotas{112, 512, 6144, 90000, 180, 500, 10, 175}, "Crimson Forest", "Keep drafts of Nether survival guides for 180 days.", nil},
	{3400, memberQuotas{112, 640, 7168, 90000, 180, 500, 10, 185}, "Quartz Spire", "Upload up to 640 MiB of tower plans and other files each day.", nil},
	{3860, memberQuotas{128, 640, 8192, 100000, 210, 600, 12, 185}, "Blaze Forge", "Share forge designs in files up to 128 MiB each.", nil},
	{4360, memberQuotas{128, 768, 9216, 100000, 210, 600, 12, 200}, "Netherite Citadel", "Store up to 9 GiB of files for your citadels and other projects.", nil},
	{4900, memberQuotas{160, 768, 10240, 110000, 240, 700, 14, 200}, "Beacon Summit", "Collect up to 700 skins and capes for your next summit expedition.", nil},
	{5500, memberQuotas{160, 896, 11264, 110000, 240, 700, 14, 210}, "Stronghold Library", "Archive your stronghold discoveries with 11 GiB of storage.", nil},
	{6160, memberQuotas{192, 896, 12288, 120000, 270, 800, 16, 220}, "Eye of Ender", "Keep expedition journals in drafts for 270 days while you search for the End portal.", nil},
	{6880, memberQuotas{192, 1024, 13312, 120000, 300, 800, 16, 230}, "Chorus Garden", "Share up to 1 GiB a day from your gardens in the End.", nil},
	{7660, memberQuotas{224, 1024, 14336, 140000, 330, 900, 18, 240}, "Elytra Flight", "Share aerial maps in files up to 224 MiB each.", nil},
	{8500, memberQuotas{256, 1280, 16384, 150000, 365, 1000, 20, 250}, "Dragon’s Legacy", "Preserve a year of drafts and store up to 16 GiB of files from your worlds.", nil},
}

func withMemberQuotas(base []seedPermission) []seedPermission {
	seen := make(map[string]bool)
	for _, p := range base {
		seen[p.Code] = true
	}
	for _, level := range memberLevels {
		for _, p := range level.quotas.permissions() {
			if !seen[p.Code] {
				base = append(base, p)
				seen[p.Code] = true
			}
		}
	}
	return base
}

// Preserve the exact pre-roadmap policy for the opt-in operator upgrade.
var previousRegisteredGrants = []string{
	"comment.create", "comment.edit.own", "comment.delete.own", "comment.react", "comment.watch",
	"report.create", "report.view_own", "content.translate", "rating.create", "rating.read",
	"shop.read", "shop.purchase", "shop.use",
	"shop.project_heat_boost.purchase", "shop.project_heat_boost.use", "shop.server_heat_boost.purchase", "shop.server_heat_boost.use",
	"user.ai.daily_token_limit.20000", "user.draft.retention_seconds.2592000", "security.anti-abuse.rate_multiplier.100",
	"community.tutorial.create", "community.issue.create", "community.discussion.create", "modpack.create",
	"favorite.modpack_export", "favorite.modpack_export.view_own", "sticker.view",
	"project.follow", "project.follow.view_own", "creator.claim", "project.editor.apply",
}

var additionalRegisteredGrants = []string{
	"project.create", "project.create.plugin", "project.create.map",
	"project.create.resource_pack", "project.create.shader_pack", "project.create.datapack", "project.create.addon",
	"user.avatar.update", "user.follow.create", "user.follow.receive",
	"user.message.send", "user.message.receive", "economy.checkin",
	"skin.library.upload", "skin.profile.create", "skin.profile.write", "skin.launcher.login",
	"user.file.single_limit.16", "user.file.daily_limit.64", "user.file.total_limit.256",
	"skin.library.limit.50", "skin.profile.limit.2",
}

var memberRoles = memberLevelRoles()

func memberLevelRoles() []seedRole {
	roles := make([]seedRole, len(memberLevels))
	starter := memberLevels[0].quotas.permissions()
	var unlocked []string
	for i, l := range memberLevels {
		unlocked = append(unlocked, l.unlocks...)
		grants := slices.Clone(unlocked)
		for j, node := range l.quotas.permissions() {
			if node.Code != starter[j].Code {
				grants = append(grants, node.Code)
			}
		}
		roles[i] = seedRole{
			Code: fmt.Sprintf("level_%d", i+1), Name: fmt.Sprintf("Lv.%d · %s", i+1, l.title),
			Description: l.description, Weight: 11 + i, Parent: "registered", Permissions: grants,
		}
	}
	return roles
}
