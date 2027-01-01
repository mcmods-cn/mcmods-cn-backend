package httpapi

import (
	"context"
	"errors"
	"mcmods-cn-backend/internal/observability"
	"net"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/activity"
	"mcmods-cn-backend/internal/antiabuse"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/querycache"
	"mcmods-cn-backend/internal/queue"
	"mcmods-cn-backend/internal/searchindex"
)

type Server struct {
	Metrics                        *observability.Metrics
	probeOnce                      sync.Once
	probeMux                       *http.ServeMux
	cfg                            config.Config
	db                             *pgxpool.Pool
	queue                          *queue.Client
	cache                          *querycache.Cache
	localeBundles                  exportLocaleCache
	activity                       *activity.Monitor
	antiAbuse                      *antiabuse.Service
	search                         *searchindex.Client
	mux                            *http.ServeMux
	routePermissions               []string
	referenceBudgets               referenceBudgetCache
	permissionCatalogMissing       atomic.Int64
	permissionCatalogFailures      atomic.Uint64
	stopRegistration               context.CancelFunc
	registrationDone               chan struct{}
	handler                        http.Handler
	ygg                            *yggdrasilService
	searchCandidates               searchCandidateCache
	yggMu                          sync.RWMutex
	yggPersisted                   *yggdrasilRuntime
	natsConfigMu                   sync.Mutex
	natsApplied, natsInstance      string
	trustedProxies                 []*net.IPNet
	serverProbe                    minecraftServerProbeFunc
	realtime                       *realtimeHub
	realtimeAdmission              realtimeLeaseCoordinator
	sessionChecks                  sessionBatcher
	realtimeOriginOnce             sync.Once
	realtimeOrigin                 string
	accessLogs                     *accessLogIngestor
	coverFailures                  atomic.Uint64
	appLogFailures                 atomic.Uint64
	liveRequests                   atomic.Uint64
	readyRequests                  atomic.Uint64
	health                         dependencyHealth
	draining                       atomic.Bool
	monitorDone                    chan struct{}
	stopMonitor                    context.CancelFunc
	securityVersionRefreshFailures atomic.Uint64
	ossWrites                      ossWriteFailureCounters
	logShareBodyReads              chan struct{}
}

const corsAllowedHeaders = "Authorization, Content-Type, Accept-Language, Idempotency-Key, X-Request-ID, X-Client-ID, X-Upload-Ticket, X-Anti-Abuse-Form, X-Anti-Abuse-Trap, X-Anti-Abuse-Challenge, X-MCMods-Bot-Token, X-MCMods-Locale"
const corsExposedHeaders = "X-Request-ID, Retry-After, Link, X-Texture-Visibility, X-Has-More, X-Next-Cursor, X-Recipe-Layout-Version, " + backendResponseHeader + ", " + authStateHeader + ", " + permissionVersionHeader + ", " + rbacVersionHeader + ", " + projectACLVersionHeader

// NewWorkerServices provides business operations without HTTP middleware,
// permission registration, realtime subscriptions or request log queues.
func NewWorkerServices(cfg config.Config, db *pgxpool.Pool, q *queue.Client, cache *querycache.Cache, monitor *activity.Monitor, search *searchindex.Client) *Server {
	return &Server{cfg: cfg, db: db, queue: q, cache: cache, activity: monitor, search: search,
		logShareBodyReads: make(chan struct{}, maxConcurrentLogShareBodyReads)}
}

func NewServer(ctx context.Context, cfg config.Config, db *pgxpool.Pool, queueClient *queue.Client, sharedCache *querycache.Cache, activityMonitor *activity.Monitor, searchClient *searchindex.Client) *Server {
	if sharedCache == nil {
		sharedCache = querycache.New(cfg.Redis)
	}
	server := NewWorkerServices(cfg, db, queueClient, sharedCache, activityMonitor, searchClient)
	server.mux = http.NewServeMux()
	server.trustedProxies = parseTrustedProxyNetworks(cfg.TrustedProxyCIDRs)
	server.realtime = newRealtimeHub()
	server.realtimeAdmission = &postgresRealtimeLeaseCoordinator{db: db}
	server.accessLogs = newDefaultAccessLogIngestor(db)
	server.antiAbuse = antiabuse.New(ctx, cfg.AntiAbuse, db, server.cache)
	permissions := server.routes()
	if db != nil {
		server.startPermissionRegistration(ctx, permissions)
	}
	server.subscribeRealtimeBroadcast()
	server.handler = server.securityHeaders(server.cors(server.cookieRequestOrigin(server.yggdrasilALI(server.compression(server.logAccess(server.botTraffic(server.mux)))))))
	if db != nil {
		server.StartMonitoring(ctx)
	}
	return server
}

// The probe mux is never wrapped in authentication, crawler detection,
// request logging, compression or quota middleware.
func (s *Server) probeRoutes() *http.ServeMux {
	s.probeOnce.Do(func() {
		s.probeMux = http.NewServeMux()
		s.probeMux.HandleFunc("GET /live", s.live)
		s.probeMux.HandleFunc("GET /ready", s.ready)
	})
	return s.probeMux
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if IsProbe(r) {
		s.ServeProbe(w, r, nil)
		return
	}
	if s.handler == nil {
		http.NotFound(w, r)
		return
	}
	s.handler.ServeHTTP(w, r)
}

func (s *Server) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.BeginDrain()
	s.searchCandidates.group.Close()
	var shutdownErrors []error
	if s.stopRegistration != nil {
		s.stopRegistration()
		select {
		case <-s.registrationDone:
		case <-ctx.Done():
			shutdownErrors = append(shutdownErrors, ctx.Err())
		}
	}
	if s.realtime != nil {
		done := make(chan struct{})
		go func() { s.realtime.streams.Wait(); close(done) }()
		select {
		case <-done:
		case <-ctx.Done():
			shutdownErrors = append(shutdownErrors, ctx.Err())
		}
	}
	if s.stopMonitor != nil {
		s.stopMonitor()
		select {
		case <-s.monitorDone:
		case <-ctx.Done():
			shutdownErrors = append(shutdownErrors, ctx.Err())
		}
	}
	if s.antiAbuse != nil {
		shutdownErrors = append(shutdownErrors, s.antiAbuse.Close(ctx))
	}
	if s.accessLogs != nil {
		shutdownErrors = append(shutdownErrors, s.accessLogs.Close(ctx))
	}
	return errors.Join(shutdownErrors...)
}

func (s *Server) routes() []string {
	s.routePermissions = []string{}
	s.reportsAndLogSharesRoutes()
	s.authenticationRoutes()
	s.publicSiteRoutes()
	s.serversAndAccountRoutes()
	s.catalogRoutes()
	s.skinsAndLaunchersRoutes()
	s.creatorsAndContentRoutes()
	s.projectFilesAndImportsRoutes()
	s.catalogImportsRoutes()
	s.communityRoutes()
	s.personalLibraryRoutes()
	s.socialRoutes()
	s.adminSettingsRoutes()
	s.adminPermissionsRoutes()
	s.adminReviewsRoutes()
	s.adminOperationsRoutes()
	s.adminAssetsAndTasksRoutes()
	s.adminDiagnosticsRoutes()
	permissions := normalizeCodes(s.routePermissions)
	s.routePermissions = nil
	return permissions
}

func (s *Server) reportsAndLogSharesRoutes() {
	s.mux.HandleFunc("GET /api/v1/reports/reasons", reportReasons)
	s.mux.HandleFunc("POST /api/v1/reports", s.requirePermission("report.create", s.createUnifiedReport))
	s.mux.HandleFunc("POST /api/v1/reports/evidence/uploads", s.requiresStorage(s.requirePermission("report.create", s.createReportEvidenceUpload)))
	s.mux.HandleFunc("POST /api/v1/reports/evidence/uploads/complete", s.requiresStorage(s.requirePermission("report.create", s.completeReportEvidenceUpload)))
	s.mux.HandleFunc("POST /api/v1/reports/evidence/{id}/access", s.requireAuth(s.reportEvidenceAccess))
	s.mux.HandleFunc("GET /api/v1/reports/me", s.requirePermission("report.view_own", s.ownReports))
	s.mux.HandleFunc("GET /api/v1/site-affairs/blackroom", s.publicBlackroom)
	s.mux.HandleFunc("GET /api/v1/site-affairs/blackroom/{id}", s.blackroomDetail)
	s.mux.HandleFunc("POST /api/v1/log-shares/paste", s.optionalAuth(s.createPasteLogShare))
	s.mux.HandleFunc("POST /api/v1/log-shares/files", s.requireAuth(s.createFileLogShares))
	s.mux.HandleFunc("GET /api/v1/log-shares/me", s.requireAuth(s.myLogShares))
	s.mux.HandleFunc("PUT /api/v1/log-shares/{code}/expiry", s.requireAuth(s.changeLogExpiry))
	s.mux.HandleFunc("DELETE /api/v1/log-shares/{code}", s.requireAuth(s.deleteLogShare))
	s.mux.HandleFunc("GET /api/v1/log-shares/s/{code}", s.optionalAuth(s.publicLogShare))
	s.mux.HandleFunc("GET /api/v1/log-shares/s/{code}/entries/{entryIndex}/content", s.optionalAuth(s.publicLogShareEntryContent))
	s.mux.HandleFunc("GET /api/v1/log-shares/s/{code}/download", s.optionalAuth(s.downloadLogShare))

}

func (s *Server) authenticationRoutes() {
	s.yggdrasilRoutes()
	s.mux.HandleFunc("POST /api/v1/auth/register", s.register)
	s.mux.HandleFunc("POST /api/v1/auth/login", s.login)
	s.mux.HandleFunc("POST /api/v1/auth/password/forgot", s.requestEmailCode)
	s.mux.HandleFunc("POST /api/v1/auth/password/reset", s.resetPassword)
	s.mux.HandleFunc("POST /api/v1/auth/email-code", s.requestEmailCode)
	s.mux.HandleFunc("POST /api/v1/auth/email-login", s.emailLogin)
	s.mux.HandleFunc("GET /api/v1/auth/oauth/providers", s.publicOAuthProviders)
	s.mux.HandleFunc("GET /api/v1/auth/oauth/bindings", s.requireAuth(s.oauthBindings))
	s.mux.HandleFunc("GET /api/v1/users/me/oauth-identities", s.requireAuth(s.myOAuthIdentities))
	s.mux.HandleFunc("DELETE /api/v1/users/me/oauth-identities/{provider}", s.requireAuth(s.unbindOAuthIdentity))
	s.mux.HandleFunc("POST /api/v1/auth/oauth/{provider}/create", s.finishOAuthChoice)
	s.mux.HandleFunc("POST /api/v1/auth/oauth/{provider}/link", s.requireAuth(s.finishOAuthChoice))
	s.mux.HandleFunc("GET /api/v1/auth/oauth/{provider}/start", s.oauthStart)
	s.mux.HandleFunc("GET /api/v1/auth/oauth/{provider}/callback", s.oauthCallback)
	s.mux.HandleFunc("GET /api/v1/auth/permissions/evaluate", s.requireAuth(s.evaluatePermission))
	s.mux.HandleFunc("GET /api/v1/permissions/compare/options", s.requireAuth(s.permissionComparisonOptions))
	s.mux.HandleFunc("POST /api/v1/permissions/compare", s.requireAuth(s.comparePermissions))
	s.mux.HandleFunc("GET /api/v1/auth/me", allowGuestBootstrap(s.requireAuth(s.me)))
	s.mux.HandleFunc("GET /api/v1/realtime/events", s.requireAuth(s.realtimeEvents))
	s.mux.HandleFunc("GET /api/v1/anti-abuse/form-token", s.requireAuth(s.antiAbuseFormToken))
	s.mux.HandleFunc("GET /api/v1/review-locks/{entityType}/{publicId}", s.requireAuth(s.reviewLock))
	s.mux.HandleFunc("POST /api/v1/review-locks/{entityType}/{publicId}/subscribe", s.requireAuth(s.subscribeReviewCompletion))
	s.mux.HandleFunc("POST /api/v1/auth/logout", s.requireAuth(s.logout))

}

func (s *Server) publicSiteRoutes() {
	s.mux.HandleFunc("POST /api/v1/auth/logout/if-current", s.requireAuth(s.logoutIfCurrent))
	s.mux.HandleFunc("GET /api/v1/location", s.visitorLocation)
	s.mux.HandleFunc("GET /api/v1/markdown/config", s.markdownConfig)
	s.mux.HandleFunc("GET /api/v1/site/config", s.publicSiteGeneralConfig)
	s.mux.HandleFunc("GET /api/v1/site/logo/{id}", s.publicSiteLogo)
	s.mux.HandleFunc("GET /api/v1/site-affairs/about", s.publicAboutPage)
	for _, code := range []string{"terms", "privacy"} {
		s.mux.HandleFunc("GET /api/v1/site-affairs/"+code, func(w http.ResponseWriter, r *http.Request) { s.publicSitePage(w, r, code) })
	}
	s.mux.HandleFunc("GET /api/v1/site-affairs/changelogs", s.publicSiteChangelogs)
	s.mux.HandleFunc("GET /api/v1/site-affairs/changelogs/{id}", s.publicSiteChangelogDetail)
	s.mux.HandleFunc("POST /api/v1/site/presence", s.optionalAuth(s.touchSitePresence))
	s.mux.HandleFunc("GET /api/v1/ratings/{targetType}/{publicId}", s.optionalAuth(s.ratingSummary))
	s.mux.HandleFunc("PUT /api/v1/ratings/{targetType}/{publicId}", s.requirePermission("rating.create", s.ratingItem))
	s.mux.HandleFunc("DELETE /api/v1/ratings/{targetType}/{publicId}", s.requirePermission("rating.create", s.ratingItem))
	s.mux.HandleFunc("GET /api/v1/ratings/{targetType}/{publicId}/reviews", s.requirePermission("rating.read", s.ratingReviews))
	s.mux.HandleFunc("GET /api/v1/content-metrics/{publicId}", s.optionalAuth(s.contentMetrics))
	s.mux.HandleFunc("POST /api/v1/content-metrics/{publicId}/view", s.optionalAuth(s.recordMetricView))
	s.mux.HandleFunc("GET /api/v1/projects/{publicId}/follow", s.requirePermission("project.follow.view_own", s.projectFollowStatus))
	s.mux.HandleFunc("PUT /api/v1/projects/{publicId}/follow", s.requirePermission("project.follow", s.followProject))
	s.mux.HandleFunc("PATCH /api/v1/projects/{publicId}/follow", s.requirePermission("project.follow", s.updateProjectFollowNotifications))
	s.mux.HandleFunc("DELETE /api/v1/projects/{publicId}/follow", s.requirePermission("project.follow", s.unfollowProject))
	s.mux.HandleFunc("GET /api/v1/oss/files/{publicId}/content", s.requiresStorage(s.publicInlineOSSFile))
	s.mux.HandleFunc("GET /api/v1/stickers", s.publicStickerCatalog)
	s.mux.HandleFunc("GET /api/v1/minecraft/versions", s.publicMinecraftVersions)
	s.mux.HandleFunc("GET /api/v1/server-icons/{digest}", s.serverIcon)
	s.mux.HandleFunc("GET /api/v1/servers/{serverId}/profiles/{version}", s.requireAuth(s.serverProfileRevision))
	s.mux.HandleFunc("GET /api/v1/servers/settings", s.optionalAuth(s.publicServerSettings))
	s.mux.HandleFunc("GET /api/v1/servers", s.optionalAuth(s.publicMinecraftServers))
	s.mux.HandleFunc("POST /api/v1/servers/probe", s.requirePermission("server.create", s.probeMinecraftServer))

}

func (s *Server) serversAndAccountRoutes() {
	s.mux.HandleFunc("POST /api/v1/servers", s.requirePermission("server.create", s.createMinecraftServer))
	s.mux.HandleFunc("GET /api/v1/servers/{serverId}", s.optionalAuth(s.publicMinecraftServerDetail))
	s.mux.HandleFunc("PATCH /api/v1/servers/{serverId}", s.requireAuth(s.updateMinecraftServer))
	s.mux.HandleFunc("GET /api/v1/servers/{serverId}/history", s.optionalAuth(s.minecraftServerHistory))
	s.mux.HandleFunc("GET /api/v1/mod-imports/providers", s.publicModImportProviders)
	s.mux.HandleFunc("GET /api/v1/mods", s.optionalAuth(s.publicMods))
	s.mux.HandleFunc("GET /api/v1/modpacks", s.optionalAuth(s.modpacks))
	s.mux.HandleFunc("GET /api/v1/content-projects/{projectType}", s.optionalAuth(s.simpleProjects))
	s.mux.HandleFunc("POST /api/v1/content-projects/{projectType}", s.requireAuth(s.simpleProjects))
	s.mux.HandleFunc("GET /api/v1/content-projects/{projectType}/facets/parents", s.optionalAuth(s.simpleProjectParentFacets))
	s.mux.HandleFunc("GET /api/v1/catalog/resource-presentation", s.catalogResourcePresentation)
	s.mux.HandleFunc("POST /api/v1/catalog/resource-presentations", s.optionalAuth(s.catalogResourcePresentations))
	s.mux.HandleFunc("GET /api/v1/catalog/resources", s.requirePermission("global_resource.list", s.catalogResources))
	s.mux.HandleFunc("POST /api/v1/catalog/resources", s.requirePermission("content.write", s.createCatalogResource))
	s.mux.HandleFunc("GET /api/v1/catalog/resources/{publicId}", s.requirePermission("global_resource.view", s.catalogResourceDetail))
	s.mux.HandleFunc("GET /api/v1/admin/global-resources", s.requirePermission("global_resource.list", s.catalogResources))
	s.mux.HandleFunc("GET /api/v1/admin/global-resources/{publicId}", s.requirePermission("global_resource.view", s.catalogResourceDetail))
	s.mux.HandleFunc("GET /api/v1/admin/global-resources/{publicId}/bindings", s.requirePermission("global_resource.binding.view", s.adminGlobalResourceBindings))
	s.mux.HandleFunc("GET /api/v1/catalog/resources/{publicId}/{assetKind}", s.optionalAuth(s.catalogResourceAsset))
	s.mux.HandleFunc("GET /api/v1/content/{publicId}", s.optionalAuth(s.catalogEntityContent))
	s.mux.HandleFunc("PUT /api/v1/content/{publicId}", s.requirePermission("content.write", s.updateCatalogEntityContent))
	s.mux.HandleFunc("POST /api/v1/content/{publicId}/translations", s.requirePermission("content.translate", s.requestCatalogContentTranslation))
	s.mux.HandleFunc("GET /api/v1/content/translations/{taskId}", s.requirePermission("content.translate", s.catalogContentTranslationResult))
	s.mux.HandleFunc("GET /api/v1/users/me/content-languages", s.requireAuth(s.contentLanguageSettings))
	s.mux.HandleFunc("PUT /api/v1/users/me/content-languages", s.requireAuth(s.contentLanguageSettings))
	s.mux.HandleFunc("GET /api/v1/users/me/drafts", s.requireAuth(s.userDrafts))
	s.mux.HandleFunc("POST /api/v1/users/me/drafts", s.requireAuth(s.userDrafts))
	s.mux.HandleFunc("POST /api/v1/users/me/drafts/complete", s.requireAuth(s.completeUserDraft))
	s.mux.HandleFunc("GET /api/v1/users/me/drafts/{draftId}", s.requireAuth(s.userDraftItem))
	s.mux.HandleFunc("DELETE /api/v1/users/me/drafts/{draftId}", s.requireAuth(s.userDraftItem))
	s.mux.HandleFunc("GET /api/v1/tags", s.optionalAuth(s.catalogTags))
	s.mux.HandleFunc("POST /api/v1/tags", s.requirePermission("content.write", s.catalogTags))

}

func (s *Server) catalogRoutes() {
	s.mux.HandleFunc("GET /api/v1/tags/{publicId}/edit", s.requirePermission("content.write", s.catalogTagEditMembers))
	s.mux.HandleFunc("GET /api/v1/catalog/resources/{publicId}/versions", s.optionalAuth(s.catalogResourceVersions))
	s.mux.HandleFunc("GET /api/v1/tags/{publicId}", s.optionalAuth(s.catalogTagDetail))
	s.mux.HandleFunc("PUT /api/v1/tags/{publicId}", s.requirePermission("content.write", s.catalogTagDetail))
	s.mux.HandleFunc("DELETE /api/v1/tags/{publicId}", s.requirePermission("content.write", s.catalogTagDetail))
	s.mux.HandleFunc("GET /api/v1/recipe-types", s.optionalAuth(s.globalRecipeTypes))
	s.mux.HandleFunc("POST /api/v1/recipe-types", s.requirePermission("content.write", s.createCatalogRecipeType))
	s.mux.HandleFunc("GET /api/v1/recipe-types/{publicId}", s.optionalAuth(s.catalogRecipeTypeDetail))
	s.mux.HandleFunc("GET /api/v1/recipe-types/{publicId}/catalog", s.optionalAuth(s.globalRecipeTypeCatalog))
	s.mux.HandleFunc("PUT /api/v1/recipe-types/{publicId}", s.requirePermission("content.write", s.catalogRecipeTypeDetail))
	s.mux.HandleFunc("DELETE /api/v1/recipe-types/{publicId}", s.requirePermission("content.write", s.catalogRecipeTypeDetail))
	s.mux.HandleFunc("GET /api/v1/recipe-types/{typePublicId}/templates", s.optionalAuth(s.catalogRecipeTemplates))
	s.mux.HandleFunc("POST /api/v1/recipe-types/{typePublicId}/templates", s.requirePermission("content.write", s.catalogRecipeTemplates))
	s.mux.HandleFunc("POST /api/v1/recipe-types/{typePublicId}/recipes", s.requirePermission("content.write", s.createCatalogRecipe))
	s.mux.HandleFunc("GET /api/v1/recipe-types/{typePublicId}/recipes", s.optionalAuth(s.catalogRecipes))
	s.mux.HandleFunc("POST /api/v1/catalog/recipes", s.requirePermission("content.write", s.createCatalogRecipe))
	s.mux.HandleFunc("GET /api/v1/catalog/recipe-source-versions", s.optionalAuth(s.catalogRecipeSourceVersions))
	s.mux.HandleFunc("GET /api/v1/recipe-templates/{publicId}", s.optionalAuth(s.catalogRecipeTemplateDetail))
	s.mux.HandleFunc("PUT /api/v1/recipe-templates/{publicId}", s.requirePermission("content.write", s.catalogRecipeTemplateDetail))
	s.mux.HandleFunc("DELETE /api/v1/recipe-templates/{publicId}", s.requirePermission("content.write", s.catalogRecipeTemplateDetail))
	s.mux.HandleFunc("GET /api/v1/recipe-templates/{publicId}/background", s.optionalAuth(s.catalogRecipeTemplateBackground))
	s.mux.HandleFunc("GET /api/v1/catalog/recipes/{publicId}", s.optionalAuth(s.catalogRecipeDetail))
	s.mux.HandleFunc("GET /api/v1/catalog/recipes/{publicId}/render", s.optionalAuth(s.globalRecipeRender))
	s.mux.HandleFunc("PUT /api/v1/catalog/recipes/{publicId}", s.requirePermission("content.write", s.catalogRecipeDetail))
	s.mux.HandleFunc("DELETE /api/v1/catalog/recipes/{publicId}", s.requirePermission("content.write", s.catalogRecipeDetail))
	s.mux.HandleFunc("GET /api/v1/public-links/{publicId}", s.optionalAuth(s.resolvePublicLink))

}

func (s *Server) skinsAndLaunchersRoutes() {
	s.mux.HandleFunc("GET /api/v1/skin-service", s.optionalAuth(s.skinService))
	s.mux.HandleFunc("GET /api/v1/skins", s.optionalAuth(s.skins))
	s.mux.HandleFunc("POST /api/v1/skins", s.requiresStorage(s.requirePermission("skin.library.upload", s.skins)))
	s.mux.HandleFunc("GET /api/v1/skins/{publicId}", s.optionalAuth(s.skinDetail))
	s.mux.HandleFunc("PUT /api/v1/skins/{publicId}", s.requireAuth(s.skinDetail))
	s.mux.HandleFunc("GET /api/v1/skins/{publicId}/content", s.requireAuth(s.ownedSkinContent))
	s.mux.HandleFunc("PUT /api/v1/skins/{publicId}/content", s.requireAuth(s.ownedSkinContent))
	s.mux.HandleFunc("DELETE /api/v1/skins/{publicId}", s.requireAuth(s.skinDetail))
	s.mux.HandleFunc("GET /api/v1/users/me/skin-wardrobe", s.requireAuth(s.skinWardrobe))
	s.mux.HandleFunc("PUT /api/v1/users/me/skin-wardrobe/{publicId}", s.requireAuth(s.skinWardrobeItem))
	s.mux.HandleFunc("DELETE /api/v1/users/me/skin-wardrobe/{publicId}", s.requireAuth(s.skinWardrobeItem))
	s.mux.HandleFunc("GET /api/v1/users/me/player-profiles", s.requireAuth(s.myPlayerProfiles))
	s.mux.HandleFunc("POST /api/v1/users/me/player-profiles", s.requirePermission("skin.profile.create", s.myPlayerProfiles))
	s.mux.HandleFunc("PUT /api/v1/users/me/player-profiles/{publicId}", s.requirePermission("skin.profile.write", s.myPlayerProfile))
	s.mux.HandleFunc("DELETE /api/v1/users/me/player-profiles/{publicId}", s.requirePermission("skin.profile.write", s.myPlayerProfile))
	s.mux.HandleFunc("PUT /api/v1/users/me/player-profiles/{publicId}/textures", s.requirePermission("skin.profile.write", s.setPlayerProfileTexture))
	s.mux.HandleFunc("GET /api/v1/users/{id}/player-profiles", s.optionalAuth(s.publicUserPlayerProfiles))
	s.mux.HandleFunc("GET /api/v1/player-profiles/{publicId}", s.optionalAuth(s.playerProfileDetail))
	s.mux.HandleFunc("PUT /api/v1/users/me/launcher-credential", s.requirePermission("skin.launcher.login", s.launcherCredential))
	s.mux.HandleFunc("DELETE /api/v1/users/me/launcher-credential", s.requireAuth(s.launcherCredential))
	s.mux.HandleFunc("GET /api/v1/users/me/launcher-sessions", s.requireAuth(s.launcherSessions))
	s.mux.HandleFunc("DELETE /api/v1/users/me/launcher-sessions/{sessionId}", s.requireAuth(s.launcherSession))
	s.mux.HandleFunc("GET /api/v1/creators", s.optionalAuth(s.creators))

}

func (s *Server) creatorsAndContentRoutes() {
	s.mux.HandleFunc("POST /api/v1/creators", s.requirePermission("creator.create", s.createCreator))
	s.mux.HandleFunc("POST /api/v1/creator-imports", s.requirePermission("creator.create", s.importCreator))
	s.mux.HandleFunc("GET /api/v1/creators/{publicId}", s.optionalAuth(s.creatorDetail))
	s.mux.HandleFunc(updateCreatorRoute, s.requireAuth(s.updateCreator))
	s.mux.HandleFunc("PUT /api/v1/creators/{publicId}/members", s.requireAuth(s.updateCreatorMembers))
	s.mux.HandleFunc("POST /api/v1/creators/{publicId}/claims", s.requirePermission("creator.claim", s.claimCreator))
	s.mux.HandleFunc("GET /api/v1/creator-roles", s.optionalAuth(s.creatorRoles))
	s.mux.HandleFunc("POST /api/v1/creator-roles", s.requirePermission("creator.role.write", s.createCreatorRole))
	s.mux.HandleFunc("GET /api/v1/economy/currencies", s.optionalAuth(s.publicCurrencies))
	s.mux.HandleFunc("GET /api/v1/shop/items", s.optionalAuth(s.publicShopItems))
	s.mux.HandleFunc("PUT /api/v1/blueprints/uploads/content", s.requiresStorage(s.requireAuth(s.relayBlueprintUpload)))
	s.mux.HandleFunc("GET /api/v1/blueprints", s.optionalAuth(s.blueprints))
	s.mux.HandleFunc("GET /api/v1/blueprints/{publicId}", s.optionalAuth(s.blueprintDetail))
	s.mux.HandleFunc("GET /api/v1/blueprints/{publicId}/render", s.optionalAuth(s.blueprintRenderData))
	s.mux.HandleFunc("GET /api/v1/blueprints/{publicId}/cover", s.optionalAuth(s.blueprintCover))
	s.mux.HandleFunc("PUT /api/v1/blueprints/{publicId}", s.requireAuth(s.updateBlueprint))
	s.mux.HandleFunc("GET /api/v1/blueprints/{publicId}/content", s.requireAuth(s.ownedBlueprintContent))
	s.mux.HandleFunc("PUT /api/v1/blueprints/{publicId}/content", s.requireAuth(s.ownedBlueprintContent))
	s.mux.HandleFunc("POST /api/v1/blueprints/{publicId}/convert", s.requireAuth(s.convertBlueprint))
	s.mux.HandleFunc("POST /api/v1/blueprints/{publicId}/retry", s.requireAuth(s.retryBlueprint))
	s.mux.HandleFunc("POST /api/v1/blueprints/{publicId}/variants/{variantId}/download", s.optionalAuth(s.downloadBlueprintVariant))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}", s.optionalAuth(s.publicModDetail))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/icon", s.optionalAuth(s.publicModIcon))
	s.mux.HandleFunc("GET /api/v1/modpacks/{siteId}", s.optionalAuth(s.modpackItem))
	s.mux.HandleFunc("GET /api/v1/modpacks/{siteId}/icon", s.optionalAuth(s.modpackIcon))
	s.mux.HandleFunc("GET /api/v1/modpacks/{siteId}/editor", s.requireAuth(s.modpackEditor))
	s.mux.HandleFunc("PUT /api/v1/modpacks/{siteId}", s.requireAuth(s.modpackItem))
	s.mux.HandleFunc("GET /api/v1/modpacks/{siteId}/history", s.optionalAuth(s.modpackHistory))
	s.mux.HandleFunc("GET /api/v1/modpacks/{siteId}/gallery/{publicId}", s.optionalAuth(s.modpackGalleryImage))
	s.mux.HandleFunc("GET /api/v1/content-projects/{projectType}/{siteId}", s.optionalAuth(s.simpleProjectItem))
	s.mux.HandleFunc("GET /api/v1/content-projects/{projectType}/{siteId}/icon", s.optionalAuth(s.simpleProjectIcon))
	s.mux.HandleFunc("PUT /api/v1/content-projects/{projectType}/{siteId}", s.requireAuth(s.simpleProjectItem))
	s.mux.HandleFunc("GET /api/v1/content-projects/{projectType}/{siteId}/editor", s.requireAuth(s.simpleProjectEditor))
	s.mux.HandleFunc("GET /api/v1/content-projects/{projectType}/{siteId}/history", s.optionalAuth(s.simpleProjectHistory))
	s.mux.HandleFunc("GET /api/v1/content-projects/{projectType}/{siteId}/gallery/{publicId}", s.optionalAuth(s.simpleProjectGalleryImage))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/editor", s.requireAuth(s.modEditorDetail))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/content-versions", s.optionalAuth(s.modContentVersions))
	s.mux.HandleFunc("POST /api/v1/mods/{siteId}/content-versions", s.requireAuth(s.modContentVersions))
	s.mux.HandleFunc("PUT /api/v1/mods/{siteId}/content-versions/{versionId}", s.requireAuth(s.modContentVersion))
	s.mux.HandleFunc("DELETE /api/v1/mods/{siteId}/content-versions/{versionId}", s.requireAuth(s.modContentVersion))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/content-templates", s.optionalAuth(s.modContentTemplates))
	s.mux.HandleFunc("POST /api/v1/mods/{siteId}/content-templates", s.requireAuth(s.modContentTemplates))
	s.mux.HandleFunc("PUT /api/v1/mods/{siteId}/content-templates/{templateId}", s.requireAuth(s.modContentTemplate))
	s.mux.HandleFunc("DELETE /api/v1/mods/{siteId}/content-templates/{templateId}", s.requireAuth(s.modContentTemplate))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/content-sections", s.optionalAuth(s.modContentSections))
	s.mux.HandleFunc("POST /api/v1/mods/{siteId}/content-sections", s.requireAuth(s.modContentSections))
	s.mux.HandleFunc("DELETE /api/v1/mods/{siteId}/content-sections/{sectionId}", s.requireAuth(s.deleteModContentSection))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/content-sections/{sectionId}/resources", s.optionalAuth(s.modContentSectionResources))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/content-sections/{sectionId}/resource-graph", s.optionalAuth(s.modContentAdvancementGraph))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/content-sections/{sectionId}/layout", s.requireAuth(s.modContentSectionLayoutSnapshot))

}

func (s *Server) projectFilesAndImportsRoutes() {
	s.mux.HandleFunc(modContentLayoutPatchRoute, s.requireAuth(s.modContentSectionLayout))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/content-resources", s.optionalAuth(s.modContentResources))
	s.mux.HandleFunc("POST /api/v1/mods/{siteId}/content-resources", s.requireAuth(s.modContentResources))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/content-resources/{resourceId}/similar", s.optionalAuth(s.modContentSimilarResources))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/content-resources/{resourceId}/history", s.optionalAuth(s.modContentResourceHistory))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/content-resources/{resourceId}", s.optionalAuth(s.modContentResource))
	s.mux.HandleFunc("PUT /api/v1/mods/{siteId}/content-resources/{resourceId}", s.requireAuth(s.modContentResource))
	s.mux.HandleFunc("DELETE /api/v1/mods/{siteId}/content-resources/{resourceId}", s.requireAuth(s.modContentResource))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/gallery/{publicId}", s.optionalAuth(s.modGalleryImage))
	s.mux.HandleFunc("GET /api/v1/my/manageable-file-projects", s.requireAuth(s.manageableFileProjects))
	s.mux.HandleFunc("PATCH /api/v1/projects/{projectType}/{projectId}/files/{fileId}/metadata", s.requireAuth(s.updateProjectFileMetadata))
	s.mux.HandleFunc("GET /api/v1/projects/{projectType}/{projectId}/files", s.optionalAuth(s.projectFiles))
	s.mux.HandleFunc("POST /api/v1/projects/{projectType}/{projectId}/files", s.requireAuth(s.projectFiles))
	s.mux.HandleFunc("GET /api/v1/projects/{projectType}/{projectId}/files/{fileId}", s.requireAuth(s.projectFile))
	s.mux.HandleFunc("PATCH /api/v1/projects/{projectType}/{projectId}/files/{fileId}", s.requireAuth(s.projectFile))
	s.mux.HandleFunc("DELETE /api/v1/projects/{projectType}/{projectId}/files/{fileId}", s.requireAuth(s.projectFile))
	s.mux.HandleFunc("POST /api/v1/projects/{projectType}/{projectId}/files/{source}/{fileId}/download", s.optionalAuth(s.downloadProjectFile))
	s.mux.HandleFunc("POST /api/v1/projects/{projectType}/{projectId}/files/uploads/presign", s.requiresStorage(s.requireAuth(s.createProjectFileUpload)))
	s.mux.HandleFunc("POST /api/v1/projects/{projectType}/{projectId}/files/uploads/complete", s.requiresStorage(s.requireAuth(s.completeProjectFileUpload)))
	s.mux.HandleFunc("GET /api/v1/projects/{projectType}/{projectId}/automation", s.requireAuth(s.projectAutomation))
	s.mux.HandleFunc("PUT /api/v1/projects/{projectType}/{projectId}/automation", s.requireAuth(s.projectAutomation))
	s.mux.HandleFunc("POST /api/v1/projects/{projectType}/{projectId}/automation/sources", s.requireAuth(s.bindProjectAutomationSource))
	s.mux.HandleFunc("POST /api/v1/projects/{projectType}/{projectId}/automation/runs", s.requireAuth(s.runProjectAutomation))
	s.mux.HandleFunc("GET /api/v1/projects/{projectType}/{projectId}/automation/runs", s.requireAuth(s.projectAutomationRuns))
	s.mux.HandleFunc("POST /api/v1/mods", s.requirePermission("project.create", s.createMod))
	s.mux.HandleFunc("POST /api/v1/modpacks", s.requirePermission("modpack.create", s.createModpack))
	s.mux.HandleFunc("POST /api/v1/mod-imports", s.requirePermission("project.create", s.createModMetadataImport))
	s.mux.HandleFunc("GET /api/v1/mod-imports/{jobId}", s.requirePermission("project.create", s.getModMetadataImport))
	s.mux.HandleFunc("POST /api/v1/modpack-imports", s.requirePermission("modpack.create", s.createModpackMetadataImport))
	s.mux.HandleFunc("GET /api/v1/modpack-imports/{jobId}", s.requirePermission("modpack.create", s.getModpackMetadataImport))
	s.mux.HandleFunc("POST /api/v1/content-project-imports/{projectType}", s.requireAuth(s.createSimpleProjectMetadataImport))
	s.mux.HandleFunc("GET /api/v1/content-project-imports/{projectType}/{jobId}", s.requireAuth(s.getSimpleProjectMetadataImport))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/revisions", s.optionalAuth(s.modRevisionHistory))
	s.mux.HandleFunc("POST /api/v1/mods/{siteId}/revisions", s.requireAuth(s.submitModRevision))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/revisions/compare", s.optionalAuth(s.compareModRevisions))
	s.mux.HandleFunc("PATCH /api/v1/mods/{siteId}/revisions/{revisionId}", s.requireAuth(s.reviewModRevision))
	s.mux.HandleFunc("GET /api/v1/content-revisions/{revisionId}", s.requireAuth(s.projectRevisionPreview))
	s.mux.HandleFunc("PATCH /api/v1/content-revisions/{revisionId}", s.requireAuth(s.reviewContentRevision))
	s.mux.HandleFunc("GET /api/v1/reviews/content", s.requireAuth(s.adminModContentReviews))

}

func (s *Server) catalogImportsRoutes() {
	s.mux.HandleFunc("POST /api/v1/mods/{siteId}/export-imports/uploads/presign", s.requiresStorage(s.requireAuth(s.createModExportUpload)))
	s.mux.HandleFunc("POST /api/v1/mods/{siteId}/export-imports/uploads/resume", s.requiresStorage(s.requireAuth(s.resumeModExportUpload)))
	s.mux.HandleFunc("POST /api/v1/mods/{siteId}/export-imports/uploads/complete", s.requiresStorage(s.requireAuth(s.completeModExportUpload)))
	s.mux.HandleFunc("POST /api/v1/mods/{siteId}/export-imports", s.requireAuth(s.createModExportJob))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/export-imports/active", s.requireAuth(s.getActiveModExportJob))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/export-imports/{jobId}", s.requireAuth(s.getModExportJob))
	s.mux.HandleFunc("POST /api/v1/mods/{siteId}/export-imports/{jobId}/retry", s.requireAuth(s.retryModExportJob))
	s.mux.HandleFunc("POST /api/v1/mods/{siteId}/export-imports/{jobId}/confirm-modid", s.requireAuth(s.confirmModExportMODIDMismatch))
	s.mux.HandleFunc("POST /api/v1/mods/{siteId}/export-imports/{jobId}/cancel", s.requireAuth(s.cancelModExportJob))
	s.mux.HandleFunc("PUT /api/v1/mods/{siteId}/catalog-imports/uploads/content", s.requiresStorage(s.requireAuth(s.relayIconExporterUpload)))
	s.mux.HandleFunc("POST /api/v1/mods/{siteId}/catalog-imports/uploads/presign", s.requiresStorage(s.requireAuth(s.createEmbeddedIconImportUpload)))
	s.mux.HandleFunc("POST /api/v1/mods/{siteId}/catalog-imports/uploads/complete", s.requiresStorage(s.requireAuth(s.completeEmbeddedIconImportUpload)))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/catalog-imports/active", s.requireAuth(s.getActiveModExportJob))
	s.mux.HandleFunc("POST /api/v1/mods/{siteId}/catalog-imports", s.requireAuth(s.createEmbeddedIconImportJob))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/catalog-imports/{jobId}", s.requireAuth(s.getModExportJob))
	s.mux.HandleFunc("POST /api/v1/mods/{siteId}/catalog-imports/{jobId}/retry", s.requireAuth(s.retryModExportJob))
	s.mux.HandleFunc("POST /api/v1/mods/{siteId}/catalog-imports/{jobId}/cancel", s.requireAuth(s.cancelModExportJob))
	s.mux.HandleFunc("GET /api/v1/mods/{siteId}/export-data", s.optionalAuth(s.modExportDataSummary))
	s.mux.HandleFunc("GET /api/v1/export-revisions/{revisionId}/registries/{registry}", s.optionalAuth(s.modExportRegistry))
	s.mux.HandleFunc("GET /api/v1/export-revisions/{revisionId}", s.optionalAuth(s.modExportRevisionDetail))
	s.mux.HandleFunc("GET /api/v1/admin/comments/pending", s.requireAuth(s.pendingComments))
	s.mux.HandleFunc("PATCH /api/v1/comments/{commentId}/review", s.requireAuth(s.reviewPendingComment))
	s.mux.HandleFunc("GET /api/v1/export-revisions/{revisionId}/registry-entries", s.optionalAuth(s.modExportRegistryEntries))
	s.mux.HandleFunc("GET /api/v1/export-revisions/{revisionId}/document-entries", s.optionalAuth(s.modExportDocumentEntries))
	s.mux.HandleFunc("GET /api/v1/export-revisions/{revisionId}/tags", s.optionalAuth(s.modExportTags))
	s.mux.HandleFunc("GET /api/v1/export-revisions/{revisionId}/tag-detail", s.optionalAuth(s.modExportTagDetail))
	s.mux.HandleFunc("GET /api/v1/export-revisions/{revisionId}/entry-detail", s.optionalAuth(s.modExportEntryDetail))
	s.mux.HandleFunc("GET /api/v1/export-revisions/{revisionId}/meshes/{digest}", s.optionalAuth(s.modExportMesh))
	s.mux.HandleFunc("GET /api/v1/export-revisions/{revisionId}/assets", s.optionalAuth(s.modExportAssetIndex))
	s.mux.HandleFunc("GET /api/v1/export-revisions/{revisionId}/assets/content", s.optionalAuth(s.modExportAssetContent))
	s.mux.HandleFunc("GET /api/v1/export-revisions/{revisionId}/structures", s.optionalAuth(s.modExportStructures))
	s.mux.HandleFunc("GET /api/v1/export-revisions/{revisionId}/structures/{structureId}/template", s.optionalAuth(s.modExportStructureTemplate))
	s.mux.HandleFunc("GET /api/v1/projects/{projectType}/{projectId}/editor-applications", s.requirePermission("project.editor.apply", s.projectEditorApplications))
	s.mux.HandleFunc("POST /api/v1/projects/{projectType}/{projectId}/editor-applications", s.requirePermission("project.editor.apply", s.projectEditorApplications))
	s.mux.HandleFunc("PATCH /api/v1/projects/{projectType}/{projectId}/editor-applications/{id}", s.requirePermission("project.editor.apply", s.projectEditorApplications))

}

func (s *Server) communityRoutes() {
	s.mux.HandleFunc("GET /api/v1/comment-targets/{targetType}/{targetKey}/comments", s.optionalAuth(s.commentsForTarget))
	s.mux.HandleFunc("GET /api/v1/comment-targets/{targetType}/{targetKey}/comments/floors/{floor}", s.optionalAuth(s.commentFloor))
	s.mux.HandleFunc(createCommentRoute, s.requireAuth(s.commentsForTarget))
	s.mux.HandleFunc("GET /api/v1/comments/{commentId}/replies", s.optionalAuth(s.commentReplies))
	s.mux.HandleFunc("GET /api/v1/comments/{commentId}/thread", s.optionalAuth(s.commentThread))
	s.mux.HandleFunc("GET /api/v1/comments/{commentId}/attachments/{fileId}/download", s.requiresStorage(s.optionalAuth(s.downloadCommentAttachment)))
	s.mux.HandleFunc("PATCH /api/v1/comments/{commentId}", s.requireAuth(s.commentItem))
	s.mux.HandleFunc("DELETE /api/v1/comments/{commentId}", s.requireAuth(s.commentItem))
	s.mux.HandleFunc("PUT /api/v1/comments/{commentId}/pin", s.requireAuth(s.commentPin))
	s.mux.HandleFunc("DELETE /api/v1/comments/{commentId}/pin", s.requireAuth(s.commentPin))
	s.mux.HandleFunc("PUT /api/v1/comments/{commentId}/reaction", s.requireAuth(s.commentReaction))
	s.mux.HandleFunc("DELETE /api/v1/comments/{commentId}/reaction", s.requireAuth(s.commentReaction))
	s.mux.HandleFunc("GET /api/v1/comments/{commentId}/watch", s.requireAuth(s.commentWatch))
	s.mux.HandleFunc("PUT /api/v1/comments/{commentId}/watch", s.requireAuth(s.commentWatch))
	s.mux.HandleFunc("DELETE /api/v1/comments/{commentId}/watch", s.requireAuth(s.commentWatch))
	s.mux.HandleFunc("GET /api/v1/community/posts", s.optionalAuth(s.communityPosts))
	s.mux.HandleFunc("GET /api/v1/community/post-categories", s.optionalAuth(s.communityPostCategoryOptions))
	s.mux.HandleFunc("POST /api/v1/community/posts", s.requireAuth(s.communityPosts))
	s.mux.HandleFunc("GET /api/v1/community/posts/{id}", s.optionalAuth(s.communityPostItem))
	s.mux.HandleFunc("PUT /api/v1/community/posts/{id}", s.requireAuth(s.communityPostItem))
	s.mux.HandleFunc("GET /api/v1/community/posts/{id}/history", s.optionalAuth(s.communityPostHistory))
	s.mux.HandleFunc("POST /api/v1/community/posts/{id}/answers/{commentId}", s.requireAuth(s.acceptCommunityPostAnswer))
	s.mux.HandleFunc("POST /api/v1/community/posts/{id}/self-solved", s.requireAuth(s.selfSolveCommunityPost))
	s.mux.HandleFunc("POST /api/v1/community/posts/{id}/translations", s.requirePermission("content.translate", s.requestCommunityPostTranslation))
	s.mux.HandleFunc("GET /api/v1/changelogs", s.optionalAuth(s.projectChangelogs))
	s.mux.HandleFunc("GET /api/v1/changelogs/categories", s.optionalAuth(s.projectChangelogCategories))
	s.mux.HandleFunc("POST /api/v1/changelogs", s.requireAuth(s.projectChangelogs))
	s.mux.HandleFunc("GET /api/v1/changelogs/{id}", s.optionalAuth(s.projectChangelogItem))
	s.mux.HandleFunc("PUT /api/v1/changelogs/{id}", s.requireAuth(s.projectChangelogItem))
	s.mux.HandleFunc("GET /api/v1/changelogs/{id}/history", s.optionalAuth(s.projectChangelogHistory))
	s.mux.HandleFunc("GET /api/v1/community/translations/{taskId}", s.requirePermission("content.translate", s.communityPostTranslationResult))
	s.mux.HandleFunc("GET /api/v1/users/me/markdown-playground", s.requireAuth(s.getMarkdownPlaygroundDraft))
	s.mux.HandleFunc("PUT /api/v1/users/me/markdown-playground", s.requireAuth(s.saveMarkdownPlaygroundDraft))

}

func (s *Server) personalLibraryRoutes() {
	s.mux.HandleFunc("POST /api/v1/users/me/oss/uploads/presign", s.requiresStorage(s.requireAuth(s.createUserOSSDirectUpload)))
	s.mux.HandleFunc("POST /api/v1/users/me/oss/uploads/complete", s.requiresStorage(s.requireAuth(s.completeUserOSSDirectUpload)))
	s.mux.HandleFunc("GET /api/v1/users/me/files", s.requireAuth(s.userOSSFiles))
	s.mux.HandleFunc("GET /api/v1/users/me/files/quota", s.requireAuth(s.userOSSFileQuota))
	s.mux.HandleFunc("POST /api/v1/users/me/files/presign", s.requiresStorage(s.requireAuth(s.presignUserOSSFile)))
	s.mux.HandleFunc("DELETE /api/v1/users/me/files", s.requireAuth(s.deleteUserOSSFile))
	s.mux.HandleFunc("GET /api/v1/users/me/notification-settings", s.requireAuth(s.getNotificationSettings))
	s.mux.HandleFunc("PUT /api/v1/users/me/notification-settings", s.requireAuth(s.updateNotificationSettings))
	s.mux.HandleFunc("GET /api/v1/users/me/profile-settings", s.requireAuth(s.getUserProfileSettings))
	s.mux.HandleFunc("PUT /api/v1/users/me/profile-settings", s.requireAuth(s.updateUserProfileSettings))
	s.mux.HandleFunc("GET /api/v1/users/me/overview", s.requireAuth(s.userOverview))
	s.mux.HandleFunc("GET /api/v1/users/me/project-follows", s.requirePermission("project.follow.view_own", s.myProjectFollows))
	s.mux.HandleFunc("GET /api/v1/users/me/comment-watches", s.requireAuth(s.myCommentWatches))
	s.mux.HandleFunc("POST /api/v1/comment-watches/{watchId}/read", s.requireAuth(s.commentWatchItem))
	s.mux.HandleFunc("DELETE /api/v1/comment-watches/{watchId}", s.requireAuth(s.cancelCommentWatches))
	s.mux.HandleFunc("POST /api/v1/users/me/comment-watches/cancel", s.requireAuth(s.cancelCommentWatches))
	s.mux.HandleFunc("PATCH /api/v1/comment-watches/{watchId}", s.requireAuth(s.commentWatchItem))
	s.mux.HandleFunc("GET /api/v1/users/me/economy", s.requireAuth(s.userEconomyOverview))
	s.mux.HandleFunc("GET /api/v1/users/me/economy/transactions", s.requireAuth(s.userCurrencyTransactions))
	s.mux.HandleFunc("GET /api/v1/users/me/experience/transactions", s.requireAuth(s.userExperienceTransactions))
	s.mux.HandleFunc("POST /api/v1/users/me/economy/checkin", s.requirePermission("economy.checkin", s.checkIn))
	s.mux.HandleFunc("POST /api/v1/users/me/economy/transfer", s.requirePermission("economy.transfer", s.transferCurrency))
	s.mux.HandleFunc("POST /api/v1/users/me/shop/purchase", s.requirePermission("shop.purchase", s.purchaseShopItem))
	s.mux.HandleFunc("POST /api/v1/users/me/shop/use", s.requirePermission("shop.use", s.useShopItem))
	s.mux.HandleFunc("GET /api/v1/users/me/tasks", s.requireAuth(s.userTasks))
	s.mux.HandleFunc("GET /api/v1/users/me/favorite-collections", s.requireAuth(s.favoriteCollections))
	s.mux.HandleFunc("POST /api/v1/users/me/favorite-collections", s.requireAuth(s.createFavoriteCollection))
	s.mux.HandleFunc("PUT /api/v1/users/me/favorite-collections/{id}", s.requireAuth(s.updateFavoriteCollection))
	s.mux.HandleFunc("DELETE /api/v1/users/me/favorite-collections/{id}", s.requireAuth(s.deleteFavoriteCollection))
	s.mux.HandleFunc("GET /api/v1/users/me/favorite-collections/{id}/unavailable", s.requireAuth(s.unavailableFavorites))
	s.mux.HandleFunc("DELETE /api/v1/users/me/favorite-collections/{id}/unavailable", s.requireAuth(s.unavailableFavorites))
	s.mux.HandleFunc("GET /api/v1/users/me/favorite-collections/{id}/items", s.requireAuth(s.favoriteCollectionItems))
	s.mux.HandleFunc("POST /api/v1/users/me/favorite-collections/{id}/modpack-exports/preflight", s.requirePermission("favorite.modpack_export", s.preflightFavoriteModpackExport))
	s.mux.HandleFunc("POST /api/v1/users/me/favorite-collections/{id}/modpack-exports", s.requirePermission("favorite.modpack_export", s.createFavoriteModpackExport))
	s.mux.HandleFunc("GET /api/v1/users/me/modpack-exports", s.requirePermission("favorite.modpack_export.view_own", s.favoriteModpackExports))
	s.mux.HandleFunc("GET /api/v1/users/me/modpack-exports/{taskId}", s.requirePermission("favorite.modpack_export.view_own", s.favoriteModpackExportDetail))
	s.mux.HandleFunc("POST /api/v1/users/me/modpack-exports/{taskId}/rebuild-preflight", s.requirePermission("favorite.modpack_export", s.rebuildFavoriteModpackExportPreview))
	s.mux.HandleFunc("GET /api/v1/users/me/modpack-exports/{taskId}/download", s.requiresStorage(s.requirePermission("favorite.modpack_export.view_own", s.downloadFavoriteModpackExport)))
	s.mux.HandleFunc("PUT /api/v1/users/me/favorites", s.requireAuth(s.setFavoriteMembership))
	s.mux.HandleFunc("PATCH /api/v1/users/me/favorites", s.requireAuth(s.patchFavoriteMembership))

}

func (s *Server) socialRoutes() {
	s.mux.HandleFunc("POST /api/v1/users/me/favorites/summary", s.requireAuth(s.favoriteMembershipSummary))
	s.mux.HandleFunc("GET /api/v1/users/{id}/profile", s.optionalAuth(s.userProfile))
	s.mux.HandleFunc("GET /api/v1/users/{id}/card", s.optionalAuth(s.userCard))
	s.mux.HandleFunc("GET /api/v1/users/me/statistics", s.requireAuth(s.myUserStatistics))
	s.mux.HandleFunc("GET /api/v1/users/{id}/statistics", s.optionalAuth(s.publicUserStatistics))
	s.mux.HandleFunc("GET /api/v1/users/{id}/followers", s.optionalAuth(s.userFollowers))
	s.mux.HandleFunc("GET /api/v1/users/{id}/following", s.optionalAuth(s.userFollowing))
	s.mux.HandleFunc("GET /api/v1/users/me/blocks", s.requireAuth(s.userBlockList))
	s.mux.HandleFunc("GET /api/v1/users/{id}/showcase", s.optionalAuth(s.userShowcase))
	s.mux.HandleFunc("GET /api/v1/users/{id}/contributions", s.optionalAuth(s.userContributions))
	s.mux.HandleFunc("GET /api/v1/users/{id}/favorite-collections", s.optionalAuth(s.publicFavoriteCollections))
	s.mux.HandleFunc("GET /api/v1/users/{id}/favorite-collections/{collectionId}/items", s.optionalAuth(s.publicFavoriteCollectionItems))
	s.mux.HandleFunc("POST /api/v1/users/{id}/follow", s.requirePermission("user.follow.create", s.followUser))
	s.mux.HandleFunc("DELETE /api/v1/users/{id}/follow", s.requireAuth(s.unfollowUser))
	s.mux.HandleFunc("PUT /api/v1/users/{id}/block", s.requireAuth(s.userBlock))
	s.mux.HandleFunc("DELETE /api/v1/users/{id}/block", s.requireAuth(s.userBlock))
	s.mux.HandleFunc("GET /api/v1/messages/conversations", s.requireAuth(s.conversations))
	s.mux.HandleFunc("POST /api/v1/messages/conversations", s.requirePermission("user.message.send", s.startConversation))
	s.mux.HandleFunc("POST /api/v1/messages/conversations/{id}/read", s.requireAuth(s.acknowledgeMessages))
	s.mux.HandleFunc("GET /api/v1/messages/conversations/{id}", s.requireAuth(s.conversationMessages))
	s.mux.HandleFunc("POST /api/v1/messages/conversations/{id}", s.requirePermission("user.message.send", s.sendConversationMessage))
	s.mux.HandleFunc("PUT /api/v1/messages/conversations/{id}/presence", s.requireAuth(s.updateConversationPresence))
	s.mux.HandleFunc("GET /api/v1/notifications", s.requireAuth(s.notifications))
	s.mux.HandleFunc("GET /api/v1/me/unread-summary", s.requireAuth(s.unreadSummary))
	s.mux.HandleFunc("POST /api/v1/notifications/read-all", s.requireAuth(s.markAllNotificationsRead))
	s.mux.HandleFunc("POST /api/v1/notifications/{id}/read", s.requireAuth(s.markNotificationRead))
	s.mux.HandleFunc("GET /api/v1/notifications/ai-balance", s.requireAuth(s.aiDailyBalance))
	s.mux.HandleFunc("POST /api/v1/notifications/{id}/translate", s.requirePermission("notification.translate", s.translateNotification))
	s.mux.HandleFunc("GET /api/v1/notifications/translations/{id}", s.requirePermission("notification.translate", s.notificationTranslationResult))

	s.mux.HandleFunc("GET /api/v1/admin/dashboard", s.requirePermission("admin.access", s.loadAdminDashboard))
	s.mux.HandleFunc("GET /api/v1/admin/dashboard/projects", s.requirePermission("admin.access", s.adminDashboardProjects))

}

func (s *Server) adminSettingsRoutes() {
	s.mux.HandleFunc("GET /api/v1/admin/dashboard/projects/{publicId}", s.requirePermission("admin.access", s.adminDashboardProject))
	s.mux.HandleFunc("GET /api/v1/admin/config", s.requirePermission("admin.config.read", s.adminConfig))
	s.mux.HandleFunc("POST /api/v1/admin/config/general/logo-upload-authorization", s.requirePermission("admin.config.write", s.issueSiteLogoUploadAuthorization))
	s.mux.HandleFunc("GET /api/v1/admin/config/general/logo-upload-access", s.requireSiteLogoUploadPermission(s.siteLogoUploadAccess))
	s.mux.HandleFunc("GET /api/v1/admin/config/general/logo/{id}", s.requirePermission("admin.config.write", s.previewSiteLogo))
	s.mux.HandleFunc("POST /api/v1/admin/config/general/logo", s.requireSiteLogoUploadPermission(s.uploadSiteLogo))
	s.mux.HandleFunc("PUT /api/v1/admin/config/general", s.requirePermission("admin.config.write", s.updateSiteGeneralConfig))
	s.mux.HandleFunc("GET /api/v1/admin/config/yggdrasil", s.requirePermission("admin.config.read", s.getYggdrasilConfig))
	s.mux.HandleFunc("PUT /api/v1/admin/config/yggdrasil", s.requirePermission("admin.config.write", s.updateYggdrasilConfig))
	s.mux.HandleFunc("GET /api/v1/admin/config/markdown", s.requirePermission("admin.config.read", s.adminMarkdownConfig))
	s.mux.HandleFunc("GET /api/v1/admin/config/profile", s.requirePermission("admin.config.read", s.adminProfileConfig))
	s.mux.HandleFunc("GET /api/v1/admin/config/features", s.requirePermission("admin.config.read", s.adminFeatureConfig))
	s.mux.HandleFunc("GET /api/v1/admin/config/auth", s.requirePermission("admin.config.read", s.adminAuthConfig))
	s.mux.HandleFunc("GET /api/v1/admin/config/mail", s.requirePermission("admin.config.read", s.adminMailConfig))
	s.mux.HandleFunc("PUT /api/v1/admin/config/markdown", s.requirePermission("admin.config.write", s.updateMarkdownConfig))
	s.mux.HandleFunc("PUT /api/v1/admin/config/profile", s.requirePermission("admin.config.write", s.updateProfileConfig))
	s.mux.HandleFunc("GET /api/v1/admin/config/minecraft-versions", s.requirePermission("admin.config.read", s.adminMinecraftVersions))
	s.mux.HandleFunc("PUT /api/v1/admin/config/minecraft-versions", s.requirePermission("admin.config.write", s.updateMinecraftVersions))
	s.mux.HandleFunc("POST /api/v1/admin/config/minecraft-versions/sync", s.requirePermission("admin.config.write", s.syncMinecraftVersions))
	s.mux.HandleFunc("PUT /api/v1/admin/config/mail", s.requirePermission("mail.write", s.updateMailConfig))
	s.mux.HandleFunc("PUT /api/v1/admin/config/oauth", s.requirePermission("admin.config.write", s.updateOAuthConfig))
	s.mux.HandleFunc("PATCH /api/v1/admin/config/oauth", s.requirePermission("admin.config.write", s.updateOAuthConfig))
	s.mux.HandleFunc("GET /api/v1/admin/config/nats", s.requirePermission("admin.config.read", s.getNATSConfig))
	s.mux.HandleFunc("PUT /api/v1/admin/config/nats", s.requirePermission("admin.config.write", s.updateNATSConfig))
	s.mux.HandleFunc("GET /api/v1/admin/config/mod-imports", s.requirePermission("admin.config.read", s.getModImportConfig))
	s.mux.HandleFunc("PUT /api/v1/admin/config/mod-imports", s.requirePermission("admin.config.write", s.updateModImportConfig))
	s.mux.HandleFunc("GET /api/v1/admin/mod-content-attribute-templates", s.requirePermission("admin.config.read", s.adminModContentAttributeTemplates))
	s.mux.HandleFunc("PUT /api/v1/admin/mod-content-attribute-templates/{templateId}", s.requirePermission("admin.config.write", s.adminModContentAttributeTemplate))
	s.mux.HandleFunc("GET /api/v1/admin/config/notifications", s.requirePermission("notification.template.manage", s.getNotificationTemplates))
	s.mux.HandleFunc("PUT /api/v1/admin/config/notifications", s.requirePermission("notification.template.manage", s.updateNotificationTemplates))
	s.mux.HandleFunc("GET /api/v1/admin/config/reviews", s.requirePermission("admin.config.read", s.getReviewConfig))
	s.mux.HandleFunc("PUT /api/v1/admin/config/reviews", s.requirePermission("admin.config.write", s.updateReviewConfig))
	s.mux.HandleFunc("GET /api/v1/admin/config/oss", s.requirePermission("oss.read", s.getOSSConfig))
	s.mux.HandleFunc("PUT /api/v1/admin/config/oss", s.requirePermission("oss.write", s.updateOSSConfig))
	s.mux.HandleFunc("POST /api/v1/admin/config/oss/lifecycle", s.requirePermission("oss.write", s.adminBucketLifecycle))
	s.mux.HandleFunc("POST /api/v1/admin/mail/test", s.requirePermission("mail.write", s.sendTestMail))
	s.mux.HandleFunc("POST /api/v1/admin/config/mail/test", s.requirePermission("mail.write", s.sendTestMail))
	s.mux.HandleFunc("GET /api/v1/admin/permissions", s.requirePermission("permission.read", s.permissionCatalog))

}

func (s *Server) adminPermissionsRoutes() {
	s.mux.HandleFunc("POST /api/v1/admin/permissions", s.requirePermission("permission.write", s.createPermission))
	s.mux.HandleFunc("POST /api/v1/admin/roles", s.requirePermission("permission.write", s.createRole))
	s.mux.HandleFunc("PUT /api/v1/admin/roles/{code}", s.requirePermission("permission.write", s.updateRole))
	s.mux.HandleFunc("DELETE /api/v1/admin/roles/{code}", s.requirePermission("permission.write", s.deleteRole))
	s.mux.HandleFunc("GET /api/v1/admin/permission-defaults", s.requirePermission("permission.read", s.getPermissionDefaults))
	s.mux.HandleFunc("PUT /api/v1/admin/permission-defaults", s.requirePermission("permission.write", s.updatePermissionDefaults))
	s.mux.HandleFunc("GET /api/v1/admin/role-tracks", s.requirePermission("permission.read", s.roleTracks))
	s.mux.HandleFunc("POST /api/v1/admin/role-tracks", s.requirePermission("permission.write", s.createRoleTrack))
	s.mux.HandleFunc("PUT /api/v1/admin/role-tracks/{code}", s.requirePermission("permission.write", s.updateRoleTrack))
	s.mux.HandleFunc("DELETE /api/v1/admin/role-tracks/{code}", s.requirePermission("permission.write", s.deleteRoleTrack))
	s.mux.HandleFunc("GET /api/v1/admin/users", s.requirePermission("user.read", s.adminUsers))
	s.mux.HandleFunc("POST /api/v1/admin/users", s.requirePermission("user.write", s.createAdminUser))
	s.mux.HandleFunc("POST /api/v1/admin/users/{id}/diagnostics", s.requirePermission("user.diagnostics.read", s.adminUserDiagnostics))
	s.mux.HandleFunc("GET /api/v1/admin/users/{id}", s.requirePermission("user.read", s.adminUserDetails))
	s.mux.HandleFunc("PUT /api/v1/admin/users/{id}/status", s.requirePermission("user.write", s.updateUserStatus))
	s.mux.HandleFunc("GET /api/v1/admin/users/{id}/balances", s.requirePermission("economy.read", s.adminUserBalances))
	s.mux.HandleFunc("POST /api/v1/admin/users/{id}/balances", s.requirePermission("economy.balance.write", s.adjustAdminUserBalance))
	s.mux.HandleFunc("POST /api/v1/admin/users/{id}/role-tracks/{code}/upgrade", s.requirePermission("permission.write", s.upgradeUserRoleTrack))
	s.mux.HandleFunc("POST /api/v1/admin/users/{id}/role-tracks/{code}/downgrade", s.requirePermission("permission.write", s.downgradeUserRoleTrack))
	s.mux.HandleFunc("GET /api/v1/admin/users/{id}/permissions", s.requirePermission("permission.read", s.userPermissionDetails))
	s.mux.HandleFunc("PUT /api/v1/admin/users/{id}/permissions", s.requirePermission("permission.write", s.updateUserPermissions))
	s.mux.HandleFunc("GET /api/v1/admin/project-editor-applications", s.requirePermission("project.editor.review", s.adminProjectEditorApplications))
	s.mux.HandleFunc("PATCH /api/v1/admin/project-editor-applications/{id}", s.requirePermission("project.editor.review", s.reviewProjectEditorApplication))
	s.mux.HandleFunc("POST /api/v1/admin/project-editor-applications/{id}/attachments/{fileId}/presign", s.requiresStorage(s.requirePermission("project.editor.review", s.presignProjectEditorApplicationAttachment)))
	s.mux.HandleFunc("DELETE /api/v1/admin/project-editor-assignments/{projectType}/{projectId}/{userId}", s.requirePermission("project.editor.review", s.revokeProjectEditorAssignment))
	s.mux.HandleFunc("GET /api/v1/admin/project-authorship-relations", s.requireAuth(s.adminProjectAuthorshipRelations))
	s.mux.HandleFunc("PATCH /api/v1/admin/project-authorship-relations/{id}", s.requireAuth(s.reviewProjectAuthorshipRelation))

}

func (s *Server) adminReviewsRoutes() {
	s.mux.HandleFunc("GET /api/v1/admin/reports", s.requirePermission("report.review", s.adminReports))
	s.mux.HandleFunc("GET /api/v1/admin/reports/{id}", s.requirePermission("report.review", s.adminReportDetail))
	s.mux.HandleFunc("POST /api/v1/admin/reports/{id}/claim", s.requirePermission("report.review", s.claimReport))
	s.mux.HandleFunc("POST /api/v1/admin/reports/{id}/takeover", s.requirePermission("report.action.takeover", s.takeoverReport))
	s.mux.HandleFunc("POST /api/v1/admin/reports/{id}/resolve", s.requirePermission("report.review", s.resolveUnifiedReport))
	s.mux.HandleFunc("POST /api/v1/admin/reports/{id}/reopen", s.requirePermission("report.action.reopen", s.reopenUnifiedReport))
	s.mux.HandleFunc("GET /api/v1/admin/bans", s.requirePermission("ban.view_internal", s.adminBans))
	s.mux.HandleFunc("POST /api/v1/admin/bans", s.requirePermission("ban.create", s.adminBans))
	s.mux.HandleFunc("GET /api/v1/admin/ban-reasons", s.requireAuth(s.adminBanReasons))
	s.mux.HandleFunc("POST /api/v1/admin/bans/{id}/revoke", s.requirePermission("ban.revoke", s.revokeBan))
	s.mux.HandleFunc("GET /api/v1/admin/seed-crawler", s.requirePermission("seed_crawler.view", s.adminSeedCrawler))
	s.mux.HandleFunc("PUT /api/v1/admin/seed-crawler", s.requirePermission("seed_crawler.configure", s.adminSeedCrawler))
	s.mux.HandleFunc("GET /api/v1/admin/seed-crawler/runs/{id}", s.requirePermission("seed_crawler.view", s.seedRunDetail))
	s.mux.HandleFunc("POST /api/v1/admin/seed-crawler/candidates/{id}/translations/{locale}/review", s.requirePermission("seed_crawler.run", s.reviewSeedTranslation))
	s.mux.HandleFunc("GET /api/v1/admin/seed-crawler/runs", s.requirePermission("seed_crawler.view", s.adminSeedCrawlerRuns))
	s.mux.HandleFunc("POST /api/v1/admin/seed-crawler/runs", s.requirePermission("seed_crawler.run", s.adminSeedCrawlerRuns))
	s.mux.HandleFunc("GET /api/v1/admin/seed-crawler/candidates", s.requirePermission("seed_crawler.view", s.adminSeedCrawlerCandidates))
	s.mux.HandleFunc("POST /api/v1/admin/seed-crawler/candidates/{id}/translations/{locale}/retry", s.requirePermission("seed_crawler.run", s.retrySeedTranslation))
	s.mux.HandleFunc("GET /api/v1/admin/seed-crawler/candidates/{id}", s.requirePermission("seed_crawler.view", s.seedCrawlerCandidateDetail))
	s.mux.HandleFunc("GET /api/v1/admin/project-auto-updates", s.requirePermission("project.auto_update.view_logs", s.adminProjectAutomationOverview))
	s.mux.HandleFunc("GET /api/v1/admin/site-affairs/about/{locale}", s.requirePermission("site_affairs.about.manage", s.adminAboutPage))
	s.mux.HandleFunc("PUT /api/v1/admin/site-affairs/about/{locale}", s.requirePermission("site_affairs.about.manage", s.adminAboutPage))
	for _, code := range []string{"terms", "privacy"} {
		handler := s.requirePermission("site_affairs.about.manage", func(w http.ResponseWriter, r *http.Request) { s.adminSitePage(w, r, code) })
		s.mux.HandleFunc("GET /api/v1/admin/site-affairs/"+code+"/{locale}", handler)
		s.mux.HandleFunc("PUT /api/v1/admin/site-affairs/"+code+"/{locale}", handler)
	}
	s.mux.HandleFunc("GET /api/v1/admin/site-affairs/changelogs", s.requirePermission("site_affairs.changelog.manage", s.adminSiteChangelogs))
	s.mux.HandleFunc("POST /api/v1/admin/site-affairs/changelogs", s.requirePermission("site_affairs.changelog.manage", s.adminSiteChangelogs))
	s.mux.HandleFunc("GET /api/v1/admin/site-affairs/changelogs/{id}", s.requirePermission("site_affairs.changelog.manage", s.adminSiteChangelogDetail))
	s.mux.HandleFunc("PUT /api/v1/admin/site-affairs/changelogs/{id}", s.requirePermission("site_affairs.changelog.manage", s.adminSiteChangelogDetail))
	s.mux.HandleFunc("GET /api/v1/admin/server-reviews", s.requirePermission("server.review", s.adminMinecraftServerReviews))
	s.mux.HandleFunc("GET /api/v1/admin/server-reviews/{serverId}", s.requirePermission("server.review", s.adminMinecraftServerReviewDetail))
	s.mux.HandleFunc("PATCH /api/v1/admin/server-reviews/{serverId}", s.requirePermission("server.review", s.reviewMinecraftServer))
	s.mux.HandleFunc("POST /api/v1/admin/server-reviews/{serverId}/attachments/{fileId}/presign", s.requiresStorage(s.requirePermission("server.review", s.presignMinecraftServerProof)))
	s.mux.HandleFunc("GET /api/v1/admin/server-settings", s.requirePermission("admin.config.read", s.adminServerSettings))
	s.mux.HandleFunc("PUT /api/v1/admin/server-settings", s.requirePermission("admin.config.write", s.adminServerSettings))
	s.mux.HandleFunc("GET /api/v1/admin/anti-abuse/overview", s.requirePermission("security.anti-abuse.read", s.adminAntiAbuseOverview))
	s.mux.HandleFunc("GET /api/v1/admin/infrastructure/metrics", s.requirePermission("admin.config.read", s.infrastructureMetrics))
	s.mux.HandleFunc("GET /api/v1/admin/infrastructure/email-reconciliation", s.requirePermission("admin.config.read", s.emailReconciliation))
	s.mux.HandleFunc("POST /api/v1/admin/infrastructure/email-reconciliation/confirm-accepted", s.requirePermission("admin.config.write", s.confirmEmailAccepted))
	s.mux.HandleFunc("GET /api/v1/admin/infrastructure/dead-letters", s.requirePermission("admin.config.read", s.adminDeadLetters))
	s.mux.HandleFunc("POST /api/v1/admin/infrastructure/dead-letters/{id}/replay", s.requirePermission("admin.config.write", s.adminReplayDeadLetter))
	s.mux.HandleFunc("POST /api/v1/admin/infrastructure/oss-deletions/replay", s.requirePermission("admin.config.write", s.replayOSSQueueBatch("deletion")))
	s.mux.HandleFunc("POST /api/v1/admin/infrastructure/oss-multipart-sessions/replay", s.requirePermission("admin.config.write", s.replayOSSQueueBatch("multipart")))
	s.mux.HandleFunc("POST /api/v1/admin/infrastructure/oss-rehomes/replay", s.requirePermission("admin.config.write", s.replayOSSQueueBatch("rehome")))
	s.mux.HandleFunc("GET /api/v1/admin/infrastructure/oss-storage", s.requirePermission("admin.config.read", s.adminOSSStorage))
	s.mux.HandleFunc("POST /api/v1/admin/infrastructure/oss-candidates/{id}/recheck", s.requirePermission("admin.config.write", s.recheckOSSCandidate))
	s.mux.HandleFunc("GET /api/v1/admin/infrastructure/oss-deletions", s.requirePermission("admin.config.read", s.adminOSSDeletionJobs))
	s.mux.HandleFunc("POST /api/v1/admin/infrastructure/oss-deletions/{id}/replay", s.requirePermission("admin.config.write", s.adminReplayOSSDeletion))
	s.mux.HandleFunc("GET /api/v1/admin/infrastructure/oss-rehomes", s.requirePermission("admin.config.read", s.adminOSSRehomeJobs))
	s.mux.HandleFunc("POST /api/v1/admin/infrastructure/oss-rehomes/{id}/replay", s.requirePermission("admin.config.write", s.adminReplayOSSRehome))
	s.mux.HandleFunc("GET /api/v1/admin/infrastructure/oss-multipart-sessions", s.requirePermission("admin.config.read", s.adminOSSMultipartSessions))
	s.mux.HandleFunc("POST /api/v1/admin/infrastructure/oss-multipart-sessions/{id}/replay", s.requirePermission("admin.config.write", s.adminReplayOSSMultipartSession))
	s.mux.HandleFunc("POST /api/v1/admin/infrastructure/unread/reconcile", s.requirePermission("admin.config.write", s.adminReconcileUnread))
	s.mux.HandleFunc("GET /api/v1/admin/anti-abuse/events", s.requirePermission("security.anti-abuse.read", s.adminAntiAbuseEvents))

}

func (s *Server) adminOperationsRoutes() {
	s.mux.HandleFunc("PATCH /api/v1/admin/anti-abuse/events/{id}", s.requirePermission("security.anti-abuse.write", s.adminReviewAntiAbuseEvent))
	s.mux.HandleFunc("GET /api/v1/admin/anti-abuse/config", s.requirePermission("security.anti-abuse.read", s.adminAntiAbuseConfig))
	s.mux.HandleFunc("PUT /api/v1/admin/anti-abuse/config", s.requirePermission("security.anti-abuse.write", s.adminAntiAbuseConfig))
	s.mux.HandleFunc("POST /api/v1/admin/anti-abuse/config/reset", s.requirePermission("security.anti-abuse.write", s.adminResetAntiAbuseConfig))
	s.mux.HandleFunc("GET /api/v1/admin/anti-abuse/config/reset", s.requirePermission("security.anti-abuse.read", s.adminResetAntiAbuseConfig))
	s.mux.HandleFunc("GET /api/v1/admin/anti-abuse/users/{id}", s.requirePermission("security.anti-abuse.read", s.adminUpdateAntiAbuseUserState))
	s.mux.HandleFunc("PATCH /api/v1/admin/anti-abuse/users/{id}", s.requirePermission("security.anti-abuse.write", s.adminUpdateAntiAbuseUserState))
	s.mux.HandleFunc("GET /api/v1/admin/anti-abuse/restrictions", s.requirePermission("security.anti-abuse.read", s.adminAntiAbuseRestrictions))
	s.mux.HandleFunc("POST /api/v1/admin/anti-abuse/restrictions", s.requirePermission("security.anti-abuse.write", s.adminAntiAbuseRestrictions))
	s.mux.HandleFunc("PATCH /api/v1/admin/anti-abuse/restrictions/{id}", s.requirePermission("security.anti-abuse.write", s.adminLiftAntiAbuseRestriction))
	s.mux.HandleFunc("GET /api/v1/admin/anti-abuse/bot-rules", s.requirePermission("security.anti-abuse.read", s.adminAntiAbuseBotRules))
	s.mux.HandleFunc("POST /api/v1/admin/anti-abuse/bot-rules", s.requirePermission("security.anti-abuse.write", s.adminAntiAbuseBotRules))
	s.mux.HandleFunc("DELETE /api/v1/admin/anti-abuse/bot-rules/{id}", s.requirePermission("security.anti-abuse.write", s.adminDeleteAntiAbuseBotRule))
	s.mux.HandleFunc("GET /api/v1/admin/mod-content-reviews", s.requireAuth(s.adminModContentReviews))
	s.mux.HandleFunc("GET /api/v1/admin/unresolved-references", s.requirePermission("reference.unresolved.read", s.adminUnresolvedReferences))
	s.mux.HandleFunc("GET /api/v1/admin/unresolved-reference-types", s.requirePermission("reference.unresolved.read", s.adminUnresolvedReferenceTypes))
	s.mux.HandleFunc("GET /api/v1/admin/creator-claims", s.requirePermission("creator.claim.review", s.adminCreatorClaims))
	s.mux.HandleFunc("PATCH /api/v1/admin/creator-claims/{id}", s.requirePermission("creator.claim.review", s.reviewCreatorClaim))
	s.mux.HandleFunc("DELETE /api/v1/admin/creator-claims/{id}", s.requirePermission("creator.claim.review", s.revokeCreatorClaim))
	s.mux.HandleFunc("POST /api/v1/admin/creator-claims/{id}/attachments/{fileId}/presign", s.requiresStorage(s.requirePermission("creator.claim.review", s.presignCreatorClaimAttachment)))
	s.mux.HandleFunc("GET /api/v1/admin/activity", s.requirePermission("activity.read", s.adminActivityEvents))
	s.mux.HandleFunc("GET /api/v1/admin/economy/config", s.requirePermission("economy.read", s.adminEconomyConfig))
	s.mux.HandleFunc("PUT /api/v1/admin/economy/config", s.requirePermission("economy.write", s.updateEconomyConfig))
	s.mux.HandleFunc("GET /api/v1/admin/economy/currencies", s.requirePermission("economy.read", s.adminCurrencies))
	s.mux.HandleFunc("POST /api/v1/admin/economy/currencies", s.requirePermission("economy.write", s.createCurrency))
	s.mux.HandleFunc("PUT /api/v1/admin/economy/currencies/{publicId}", s.requirePermission("economy.write", s.updateCurrency))
	// Members have shop.read for the storefront. The full configuration is an admin view.
	s.mux.HandleFunc("GET /api/v1/admin/shop/items", s.requireAllPermissions([]string{"admin.access", "shop.read"}, s.adminShopItems))
	s.mux.HandleFunc("POST /api/v1/admin/shop/items", s.requirePermission("shop.write", s.createShopItem))
	s.mux.HandleFunc("PUT /api/v1/admin/shop/items/{publicId}", s.requirePermission("shop.write", s.updateShopItem))
	s.mux.HandleFunc("GET /api/v1/admin/levels/config", s.requirePermission("level.read", s.adminLevelConfig))
	s.mux.HandleFunc("PUT /api/v1/admin/levels/config", s.requirePermission("level.write", s.updateLevelConfig))
	s.mux.HandleFunc("GET /api/v1/admin/tasks", s.requirePermission("task.read", s.adminTasks))

}

func (s *Server) adminAssetsAndTasksRoutes() {
	s.mux.HandleFunc("POST /api/v1/admin/tasks", s.requirePermission("task.write", s.createTask))
	s.mux.HandleFunc("PUT /api/v1/admin/tasks/{publicId}", s.requirePermission("task.write", s.updateTask))
	s.mux.HandleFunc("DELETE /api/v1/admin/tasks/{publicId}", s.requirePermission("task.write", s.deleteTask))
	s.mux.HandleFunc("PATCH /api/v1/admin/export-revisions/{revisionId}/activate", s.requireAuth(s.activateModExportRevision))
	s.mux.HandleFunc("POST /api/v1/admin/oss/uploads/presign", s.requiresStorage(s.requirePermission("oss.write", s.createOSSDirectUpload)))
	s.mux.HandleFunc("POST /api/v1/admin/oss/uploads/complete", s.requiresStorage(s.requirePermission("oss.write", s.completeOSSDirectUpload)))
	s.mux.HandleFunc("GET /api/v1/admin/oss/files", s.requirePermission("oss.read", s.ossFiles))
	s.mux.HandleFunc("PATCH /api/v1/admin/oss/files/{publicId}/scan", s.requirePermission("oss.write", s.updateOSSFileScanStatus))
	s.mux.HandleFunc("POST /api/v1/admin/oss/files/presign", s.requiresStorage(s.requirePermission("oss.read", s.presignOSSFile)))
	s.mux.HandleFunc("GET /api/v1/admin/stickers", s.requirePermission("sticker.manage", s.adminStickerCatalog))
	s.mux.HandleFunc("POST /api/v1/admin/sticker-packs", s.requirePermission("sticker.manage", s.createStickerPack))
	s.mux.HandleFunc("PUT /api/v1/admin/sticker-packs/{code}", s.requirePermission("sticker.manage", s.updateStickerPack))
	s.mux.HandleFunc("DELETE /api/v1/admin/sticker-packs/{code}", s.requirePermission("sticker.manage", s.deleteUnusedStickerPack))
	s.mux.HandleFunc("DELETE /api/v1/admin/sticker-upload-files/{fileId}", s.requireAllPermissions([]string{"sticker.manage", "sticker.upload"}, s.discardStickerUpload))
	s.mux.HandleFunc("POST /api/v1/admin/sticker-packs/{packCode}/stickers", s.requireAllPermissions([]string{"sticker.manage", "sticker.upload"}, s.createSticker))
	s.mux.HandleFunc("PUT /api/v1/admin/sticker-packs/{packCode}/stickers/{code}", s.requirePermission("sticker.manage", s.updateSticker))
	s.mux.HandleFunc("DELETE /api/v1/admin/sticker-packs/{packCode}/stickers/{code}", s.requirePermission("sticker.manage", s.deleteUnusedSticker))
	s.mux.HandleFunc("GET /api/v1/admin/oss/uploads", s.requirePermission("oss.read", s.ossUploadLogs))
	s.mux.HandleFunc("GET /api/v1/admin/oss/scans", s.requirePermission("oss.read", s.ossScanLogs))
	s.mux.HandleFunc("GET /api/v1/admin/oss/downloads", s.requirePermission("oss.read", s.ossDownloadStats))

}

func (s *Server) adminDiagnosticsRoutes() {
	s.mux.HandleFunc("POST /api/v1/admin/logs/detail", s.requirePermission("log.read", s.adminLogDetail))
	s.mux.HandleFunc("GET /api/v1/admin/logs", s.requirePermission("log.read", s.adminLogs))
	s.mux.HandleFunc("GET /api/v1/admin/runtime-logs", s.requirePermission("log.read", s.adminRuntimeLogs))
	s.mux.HandleFunc("GET /api/v1/admin/logs/config", s.requirePermission("log.read", s.getLogConfig))
	s.mux.HandleFunc("PUT /api/v1/admin/logs/config", s.requirePermission("log.write", s.updateLogConfig))
	s.mux.HandleFunc("POST /api/v1/admin/logs/cleanup", s.requirePermission("log.write", s.runLogCleanup))
	s.mux.HandleFunc("GET /api/v1/admin/activity-logs/retention", s.requirePermission("log.read", s.getActivityRetentionConfig))
	s.mux.HandleFunc("GET /api/v1/admin/activity-logs/ingestion", s.requirePermission("log.read", s.activityIngestionStatus))
	s.mux.HandleFunc("PUT /api/v1/admin/activity-logs/retention", s.requirePermission("log.write", s.updateActivityRetentionConfig))
	s.mux.HandleFunc("POST /api/v1/admin/activity-logs/cleanup/preview", s.requirePermission("log.write", s.previewActivityCleanup))
	s.mux.HandleFunc("GET /api/v1/admin/activity-logs/cleanup/{previewId}", s.requirePermission("log.write", s.activityCleanupProgress))
	s.mux.HandleFunc("POST /api/v1/admin/activity-logs/cleanup/execute", s.requirePermission("log.write", s.executeActivityCleanup))
	s.mux.HandleFunc("GET /api/v1/admin/ai/config", s.requirePermission("ai.read", s.getAIConfig))
	s.mux.HandleFunc("PUT /api/v1/admin/ai/config", s.requirePermission("ai.write", s.updateAIConfig))
	s.mux.HandleFunc("GET /api/v1/admin/ai/tasks", s.requirePermission("ai.read", s.adminAITasks))
	s.mux.HandleFunc("GET /api/v1/admin/ai/tasks/{id}", s.requirePermission("ai.read", s.adminAITask))
	s.mux.HandleFunc("POST /api/v1/admin/ai/tasks/{id}/retry", s.requireAllPermissions([]string{"ai.read", "ai.task.enqueue"}, s.changeAITaskExecution))
	s.mux.HandleFunc("POST /api/v1/admin/ai/tasks/{id}/cancel", s.requireAllPermissions([]string{"ai.read", "ai.task.enqueue"}, s.changeAITaskExecution))
	s.mux.HandleFunc("POST /api/v1/admin/ai/tasks/{id}/retry-delivery", s.requireAllPermissions([]string{"ai.read", "ai.task.enqueue"}, s.retryAITaskDelivery))
	s.mux.HandleFunc("POST /api/v1/admin/ai/tasks", s.requirePermission("ai.task.enqueue", s.createAITask))
	s.mux.HandleFunc("GET /api/v1/admin/ai/stats", s.requirePermission("ai.read", s.adminAIStats))
	s.mux.HandleFunc("POST /api/v1/admin/notifications", s.requirePermission("notification.system.publish", s.publishSystemNotification))
	s.mux.HandleFunc("DELETE /api/v1/admin/notifications/{id}", s.requirePermission("notification.system.publish", s.deleteSystemNotification))

}

// SetCORSHeaders applies the browser contract to API and availability responses.
func SetCORSHeaders(header http.Header, origin, frontendOrigin string) {
	header.Add("Vary", "Origin")
	if origin != "" && origin == frontendOrigin {
		header.Set("Access-Control-Allow-Origin", origin)
		header.Set("Access-Control-Allow-Credentials", "true")
	}
	header.Set("Access-Control-Allow-Headers", corsAllowedHeaders)
	header.Set("Access-Control-Expose-Headers", corsExposedHeaders)
	header.Set("Access-Control-Allow-Methods", "GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS")
}

func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		SetCORSHeaders(w.Header(), r.Header.Get("Origin"), s.cfg.FrontendOrigin)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) cookieRequestOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			if _, err := r.Cookie(authSessionCookieName); err == nil && requestUsesCookieAuth(r) {
				origins := r.Header.Values("Origin")
				if len(origins) != 1 || origins[0] == "" || origins[0] == "null" || origins[0] != s.cfg.FrontendOrigin {
					writeError(w, http.StatusForbidden, "request origin is not allowed")
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w.Header())
		next.ServeHTTP(w, r)
	})
}

func setSecurityHeaders(h http.Header) {
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
	h.Set("Cross-Origin-Resource-Policy", "same-site")
}

// Storage dependency is explicit on each route. Job management, quota
// snapshots and file metadata stay available while the object store is down.
func (s *Server) requiresStorage(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if health := s.cfg.OSSGate.Health(); health.Blocked() {
			w.Header().Set("Cache-Control", "private, no-store")
			if r.Pattern == "POST /api/v1/users/me/oss/uploads/presign" || r.Pattern == "POST /api/v1/users/me/oss/uploads/complete" {
				writeAPIError(w, 503, "OSS_STORAGE_UNAVAILABLE", "文件存储暂时不可用，请稍后重试", 15, map[string]any{"requestId": w.Header().Get("X-Request-ID"), "state": "unavailable", "stage": health.State})
			} else {
				writeAPIError(w, http.StatusServiceUnavailable, health.State, "file operations temporarily unavailable", 15, nil)
			}
			return
		}
		next(w, r)
	}
}

// Go's ServeMux dispatches HEAD through GET patterns. Keep shared handlers
// on their read branch even when a different method updates the same URL.
func isHTTPRead(r *http.Request) bool {
	return r.Method == http.MethodGet || r.Method == http.MethodHead
}
