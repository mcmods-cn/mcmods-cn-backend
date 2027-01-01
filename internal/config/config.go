package config

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const defaultDevelopmentJWTSecret = "change-this-in-production"
const defaultDevelopmentSettingsEncryptionKey = "development-only-settings-encryption-key"
const defaultDevelopmentAntiAbuseHMACSecret = "development-only-change-this-anti-abuse-hmac-secret"
const defaultDevelopmentAntiAbuseIPSecret = "development-only-change-this-anti-abuse-ip-hash-secret"

type Config struct {
	OSSStartupPolicy              string
	ExportReadProtocol            string
	OSSGate                       *OSSAvailability
	Role                          string
	Shared                        bool
	Workers                       WorkerConfig
	runtimeConfigError            error
	Addr                          string
	Env                           string
	ReplicaCount                  int
	FrontendOrigin                string
	TrustedProxyCIDRs             []string
	LinkOnlyProjectIDs            []string
	JWTSecret                     string `json:"-"`
	SettingsEncryptionKey         string `json:"-"`
	JWTSecretPrevious             string `json:"-"`
	SettingsEncryptionKeyPrevious string `json:"-"`
	secretLoadErr                 error
	JWTTTL                        time.Duration
	DB                            DBConfig
	Activity                      ActivityConfig
	Favorite                      FavoriteConfig
	FavoriteExport                FavoriteExportConfig
	Sticker                       StickerConfig
	SMTP                          SMTPConfig
	NATS                          NATSConfig
	Redis                         RedisConfig
	AntiAbuse                     AntiAbuseConfig
	Typesense                     TypesenseConfig
	Yggdrasil                     YggdrasilConfig
}

type FavoriteConfig struct {
	MaxCollectionsPerUser int
	MaxItemsPerUser       int
}

type FavoriteExportConfig struct {
	MaxActivePerUser int
	MaxDailyPerUser  int
	ArtifactTTL      time.Duration
	LeaseTTL         time.Duration
	MaxBuildAttempts int
}

type StickerConfig struct {
	MaxBytes            int64
	MaxEdge             int
	MaxPixels           int64
	MaxGIFFrames        int
	MaxGIFDecodedPixels int64
	MaxGIFDuration      time.Duration
	MaxPacks            int
	MaxStickersPerPack  int
	MaxCatalogItems     int
}

type DBConfig struct {
	SchemaMode string
	Budget     ConnectionBudget
	Host       string
	Port       string
	Name       string
	User       string
	Password   string
	SSLMode    string
	URL        string
	MaxConns   int32
	MinConns   int32
}

// ActivityConfig controls the bounded best-effort view pipeline and the
// durable outbox used by actions that must survive an application restart.
// Durations are intentionally expressed as time.Duration after environment
// parsing so callers cannot disagree about units.
type ActivityConfig struct {
	BatchSize             int
	QueueCapacity         int
	FlushInterval         time.Duration
	RetryMinDelay         time.Duration
	RetryMaxDelay         time.Duration
	WriteTimeout          time.Duration
	DurableEnqueueTimeout time.Duration
	DBMaxConns            int32
	DBMinConns            int32
}

type SMTPConfig struct {
	Enabled  bool
	Host     string
	Port     int
	Username string
	Password string
	From     string
	UseTLS   bool
}

type NATSConfig struct {
	Enabled       bool             `json:"enabled"`
	URL           string           `json:"url"`
	Username      string           `json:"username"`
	Password      string           `json:"password,omitempty"`
	Token         string           `json:"token,omitempty"`
	SubjectPrefix string           `json:"subjectPrefix"`
	Tasks         []NATSTaskConfig `json:"tasks"`
	OutboxEnabled bool             `json:"outboxEnabled"`
	JetStream     JetStreamConfig  `json:"jetStream"`
	Realtime      bool             `json:"realtime"`
}

const DefaultNewStreamMaxBytes int64 = 4 << 30
const DefaultDeadLetterMaxBytes int64 = 512 << 20
const DefaultStreamMaxAge = 24 * time.Hour
const DefaultDeadLetterMaxAge = 7 * 24 * time.Hour

type JetStreamConfig struct {
	Replicas           int           `json:"replicas"`
	MaxAge             time.Duration `json:"maxAge"`
	MaxBytes           int64         `json:"maxBytes"`
	DeadLetterMaxAge   time.Duration `json:"deadLetterMaxAge"`
	DeadLetterMaxBytes int64         `json:"deadLetterMaxBytes"`
	NewStreamMaxBytes  int64         `json:"newStreamMaxBytes"`
	Enabled            bool          `json:"enabled"`
	Stream             string        `json:"stream"`
	MaxDeliver         int           `json:"maxDeliver"`
	AckWait            time.Duration `json:"ackWait"`
	PublishTimeout     time.Duration `json:"publishTimeout"`
}

type RedisConfig struct {
	Mode, MasterName, SentinelUsername, SentinelPassword string
	Addrs                                                []string
	TLS, InsecureSkipVerify                              bool
	CAFile, CertFile, KeyFile, ServerName                string
	PoolTimeout                                          time.Duration
	DialAttempts, LoadConcurrency                        int
	Enabled                                              bool
	Required                                             bool
	RateLimitFailClosed                                  bool
	Addr                                                 string
	Username                                             string
	Password                                             string
	DB                                                   int
	Prefix                                               string
	Namespace                                            string
	TTL                                                  time.Duration
	PoolSize                                             int
	MinIdleConns                                         int
	DialTimeout                                          time.Duration
	ReadTimeout                                          time.Duration
	WriteTimeout                                         time.Duration
	AuthSessionCacheEnabled                              bool
	RBACCacheEnabled                                     bool
	AuthRateLimitEnabled                                 bool
	PresenceEnabled                                      bool
	UnreadCounterEnabled                                 bool
	SettingsCacheEnabled                                 bool
	UserCardCacheEnabled                                 bool
	SessionTTL                                           time.Duration
	RBACCacheTTL                                         time.Duration
	PresenceTTL                                          time.Duration
	PresenceSnapshotInterval                             time.Duration
	UnreadTTL                                            time.Duration
	UnreadReconcileInterval                              time.Duration
	UnreadReconcileBatchSize                             int
	UserCardTTL                                          time.Duration
}

type AntiAbuseConfig struct {
	Enabled                            bool
	HMACSecret                         string `json:"-"`
	IPHashSecret                       string `json:"-"`
	HMACSecretPrevious                 string `json:"-"`
	IPHashSecretPrevious               string `json:"-"`
	ChallengeProvider                  string
	TurnstileSiteKey                   string
	TurnstileSecretKey                 string
	TurnstileVerifyURL                 string
	TurnstileHostname, TurnstileAction string
	FormTokenTTL                       time.Duration
	FormMinimumAge                     time.Duration
	ChallengeTTL                       time.Duration
	EventRetentionDays                 int
	FingerprintRetentionDays           int
	DNSLookupTimeout                   time.Duration
	DNSCacheTTL                        time.Duration
}

type TypesenseConfig struct {
	Enabled          bool
	URL              string
	APIKey           string
	CollectionPrefix string
	Timeout          time.Duration
}

type YggdrasilConfig struct {
	Enabled                 bool
	PublicBaseURL           string
	TextureBaseURL          string
	ServerName              string
	PrivateKeyBase64        string `json:"-"`
	PreviousPublicKeyBase64 string
	TrustedProxyCIDRs       []string
	TokenTTL                time.Duration
	MaxTokens               int
	JoinTTL                 time.Duration
	TextureMaxBytes         int64
}

type NATSTaskConfig struct {
	Code           string `json:"code"`
	Enabled        bool   `json:"enabled"`
	Subject        string `json:"subject"`
	QueueGroup     string `json:"queueGroup"`
	MaxConcurrent  int    `json:"maxConcurrent"`
	TimeoutSeconds int    `json:"timeoutSeconds"`
}

func Load() Config {
	// Isolated test tools must not silently import a developer's real service
	// credentials from this directory or its ancestors.
	if !getenvBool("MCMODS_SKIP_DOTENV", false) {
		loadDotEnvUpwards(".env")
	}

	cfg := Config{
		ExportReadProtocol: strings.ToLower(strings.TrimSpace(getenv("MCMODS_EXPORT_READ_PROTOCOL", "aliyun"))),
		Addr:               getenv("APP_ADDR", ":8080"),
		Env:                getenv("APP_ENV", "development"),
		FrontendOrigin:     strings.TrimRight(getenv("FRONTEND_ORIGIN", "http://localhost:3000"), "/"),
		TrustedProxyCIDRs:  splitCommaSeparated(os.Getenv("TRUSTED_PROXY_CIDRS")),
		JWTTTL:             time.Duration(getenvInt("JWT_TTL_HOURS", 24)) * time.Hour,
		DB:                 loadDB(),
		Activity:           loadActivity(),
		Favorite:           loadFavorite(),
		FavoriteExport:     loadFavoriteExport(),
		Sticker:            loadSticker(),
		SMTP:               loadSMTP(),
		NATS:               loadNATS(),
		Redis:              loadRedis(),
		AntiAbuse:          loadAntiAbuse(),
		Typesense:          loadTypesense(),
		Yggdrasil:          loadYggdrasil(),
	}
	cfg.LinkOnlyProjectIDs = splitCommaSeparated(strings.ToLower(os.Getenv("CATALOG_LINK_ONLY_PROJECT_IDS")))
	cfg.loadRuntime()
	cfg.loadSecrets()
	return cfg
}

func (db DBConfig) ConnString() string {
	if strings.TrimSpace(db.URL) != "" {
		return db.URL
	}

	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(db.User, db.Password),
		Host:   fmt.Sprintf("%s:%s", db.Host, db.Port),
		Path:   db.Name,
	}
	q := u.Query()
	q.Set("sslmode", db.SSLMode)
	u.RawQuery = q.Encode()
	return u.String()
}

// EffectiveName returns the database name that the connection string will
// actually use, including the DATABASE_URL override.
func (db DBConfig) EffectiveName() (string, error) {
	if strings.TrimSpace(db.URL) == "" {
		name := strings.TrimSpace(db.Name)
		if name == "" {
			return "", errors.New("database name is empty")
		}
		return name, nil
	}
	parsed, err := url.Parse(db.URL)
	if err != nil {
		// URL parse errors can include the complete connection string. This
		// diagnostic may be included in maintenance logs.
		return "", errors.New("DATABASE_URL is not a valid URL")
	}
	name := strings.TrimPrefix(strings.TrimSpace(parsed.Path), "/")
	if name == "" || strings.Contains(name, "/") {
		return "", errors.New("DATABASE_URL does not contain one database name")
	}
	return name, nil
}

func (cfg Config) Validate() error {
	var problems []error
	problems = append(problems, cfg.validateRuntime())
	switch cfg.ExportReadProtocol {
	case "", "aliyun", "s3", "s3-path":
	default:
		problems = append(problems, errors.New("invalid MCMODS_EXPORT_READ_PROTOCOL"))
	}
	if _, err := TrustedNetworks(cfg.TrustedProxyCIDRs); err != nil {
		problems = append(problems, fmt.Errorf("TRUSTED_PROXY_CIDRS: %w", err))
	}
	if _, err := TrustedNetworks(cfg.Yggdrasil.TrustedProxyCIDRs); err != nil {
		problems = append(problems, fmt.Errorf("YGGDRASIL_TRUSTED_PROXY_CIDRS: %w", err))
	}
	if cfg.Yggdrasil.Enabled && (cfg.Yggdrasil.TokenTTL < time.Hour || cfg.Yggdrasil.TokenTTL > 720*time.Hour || cfg.Yggdrasil.TokenTTL%time.Hour != 0 || cfg.Yggdrasil.JoinTTL < 5*time.Second || cfg.Yggdrasil.JoinTTL > 300*time.Second || cfg.Yggdrasil.JoinTTL%time.Second != 0) {
		problems = append(problems, errors.New("invalid Yggdrasil TTL"))
	}
	environment := strings.ToLower(strings.TrimSpace(cfg.Env))
	switch environment {
	case "development", "test", "staging", "production":
	default:
		problems = append(problems, fmt.Errorf("unsupported APP_ENV %q", cfg.Env))
	}
	if cfg.ReplicaCount < 1 || cfg.ReplicaCount > 1000 {
		problems = append(problems, errors.New("APP_REPLICA_COUNT must be between 1 and 1000"))
	}
	if cfg.SharedMode() && !cfg.Redis.Enabled {
		problems = append(problems, errors.New("REDIS_ENABLED must be true in shared mode (APP_REPLICA_COUNT > 1, APP_SHARED_MODE or split roles) so cross-instance throttles remain correct"))
	}
	if cfg.SharedMode() && !cfg.Redis.Required {
		problems = append(problems, errors.New("REDIS_REQUIRED must be true in shared mode (APP_REPLICA_COUNT > 1, APP_SHARED_MODE or split roles) so a replica cannot start without shared throttles"))
	}
	if cfg.SharedMode() && !cfg.Redis.RateLimitFailClosed {
		problems = append(problems, errors.New("REDIS_RATE_LIMIT_FAIL_CLOSED must be true in shared mode (APP_REPLICA_COUNT > 1, APP_SHARED_MODE or split roles) so runtime Redis failures cannot multiply quotas"))
	}
	if cfg.SharedMode() && !cfg.Redis.AuthRateLimitEnabled {
		problems = append(problems, errors.New("REDIS_AUTH_RATE_LIMIT_ENABLED must be true in shared mode (APP_REPLICA_COUNT > 1, APP_SHARED_MODE or split roles)"))
	}
	problems = append(problems, cfg.validateRedis())
	problems = append(problems, cfg.validateNATS(), cfg.ValidateNATSTransport(cfg.NATS), cfg.ValidateDatabaseTransport())
	if cfg.Production() {
		if cfg.Typesense.Enabled && !strings.HasPrefix(cfg.Typesense.URL, "https://") {
			problems = append(problems, errors.New("production Typesense requires HTTPS"))
		}
		if cfg.Redis.Enabled && (!cfg.Redis.TLS || cfg.Redis.InsecureSkipVerify) {
			problems = append(problems, errors.New("production Redis requires verified TLS"))
		}
		if !cfg.SMTP.SecureTransport() {
			problems = append(problems, errors.New("production SMTP requires verified TLS on port 465 or 587"))
		}
	}
	problems = append(problems, cfg.validateSMTP())
	problems = append(problems, cfg.validateDB())
	problems = append(problems, cfg.validateActivity())
	if err := cfg.validateSecrets(); err != nil {
		problems = append(problems, err)
	}
	if cfg.JWTTTL < 5*time.Minute || cfg.JWTTTL > 30*24*time.Hour {
		problems = append(problems, errors.New("JWT_TTL_HOURS must produce a duration between 5 minutes and 30 days"))
	}
	problems = append(problems, cfg.validateTypesense())
	problems = append(problems, cfg.validateAntiAbuse())
	frontend, err := url.Parse(strings.TrimSpace(cfg.FrontendOrigin))
	if err != nil || frontend.Scheme == "" || frontend.Host == "" || frontend.User != nil ||
		(frontend.Scheme != "http" && frontend.Scheme != "https") ||
		strings.ContainsAny(cfg.FrontendOrigin, "?#") || (frontend.Path != "" && frontend.Path != "/") {
		problems = append(problems, errors.New("FRONTEND_ORIGIN must be an absolute HTTP(S) origin without path, query, or fragment"))
	} else if environment == "production" && frontend.Scheme != "https" {
		problems = append(problems, errors.New("FRONTEND_ORIGIN must use HTTPS in production"))
	}
	return errors.Join(problems...)
}

func getenv(key string, fallback string) string {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	return value
}

func getenvInt(key string, fallback int) int {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return fallback
	}
	return parsed
}

func getenvBool(key string, fallback bool) bool {
	value := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch value {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func splitCommaSeparated(value string) []string {
	parts := strings.Split(value, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			result = append(result, part)
		}
	}
	return result
}

func loadDotEnv(path string) {
	file, err := os.Open(path) // #nosec G304 -- callers supply fixed .env names or paths rooted at the executable directory.
	if err != nil {
		return
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimPrefix(strings.TrimSpace(key), "\ufeff")
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		if key == "" || os.Getenv(key) != "" {
			continue
		}
		_ = os.Setenv(key, value)
	}
}

func loadDotEnvUpwards(name string) {
	dir, err := os.Getwd()
	if err != nil {
		loadDotEnv(name)
		return
	}

	for {
		loadDotEnv(filepath.Join(dir, name))
		parent := filepath.Dir(dir)
		if parent == dir {
			return
		}
		dir = parent
	}
}

func (j JetStreamConfig) ValidateLimits() error {
	if j.Replicas != 0 && j.Replicas != 1 && j.Replicas != 3 {
		return errors.New("JetStream replicas must be 1 or 3")
	}
	if j.MaxBytes < 0 || j.DeadLetterMaxBytes < 0 || j.NewStreamMaxBytes < 0 {
		return errors.New("JetStream capacity must be positive")
	}
	for _, age := range []time.Duration{j.MaxAge, j.DeadLetterMaxAge} {
		if age != 0 && (age < 10*time.Minute || age > 365*24*time.Hour) {
			return errors.New("JetStream retention must be 600..31536000 seconds")
		}
	}
	return nil
}
func loadDB() DBConfig {
	return DBConfig{
		Host:     getenv("DB_HOST", "127.0.0.1"),
		Port:     getenv("DB_PORT", "5432"),
		Name:     getenv("DB_NAME", "mcmods"),
		User:     getenv("DB_USER", "mcmods"),
		Password: os.Getenv("DB_PASSWORD"),
		SSLMode:  getenv("DB_SSLMODE", "disable"),
		URL:      os.Getenv("DATABASE_URL"),
	}
}
func loadActivity() ActivityConfig {
	return ActivityConfig{
		BatchSize:             getenvInt("ACTIVITY_BATCH_SIZE", 256),
		QueueCapacity:         getenvInt("ACTIVITY_QUEUE_CAPACITY", 4096),
		FlushInterval:         time.Duration(getenvInt("ACTIVITY_FLUSH_INTERVAL_MS", 1000)) * time.Millisecond,
		RetryMinDelay:         time.Duration(getenvInt("ACTIVITY_RETRY_MIN_MS", 250)) * time.Millisecond,
		RetryMaxDelay:         time.Duration(getenvInt("ACTIVITY_RETRY_MAX_MS", 30000)) * time.Millisecond,
		WriteTimeout:          time.Duration(getenvInt("ACTIVITY_WRITE_TIMEOUT_MS", 10000)) * time.Millisecond,
		DurableEnqueueTimeout: time.Duration(getenvInt("ACTIVITY_DURABLE_ENQUEUE_TIMEOUT_MS", 1500)) * time.Millisecond,
	}
}
func loadFavorite() FavoriteConfig {
	return FavoriteConfig{
		MaxCollectionsPerUser: getenvInt("FAVORITE_MAX_COLLECTIONS_PER_USER", 100),
		MaxItemsPerUser:       getenvInt("FAVORITE_MAX_ITEMS_PER_USER", 10_000),
	}
}
func loadFavoriteExport() FavoriteExportConfig {
	return FavoriteExportConfig{
		MaxActivePerUser: getenvInt("FAVORITE_EXPORT_MAX_ACTIVE_PER_USER", 2),
		MaxDailyPerUser:  getenvInt("FAVORITE_EXPORT_MAX_DAILY_PER_USER", 20),
		ArtifactTTL:      time.Duration(getenvInt("FAVORITE_EXPORT_ARTIFACT_TTL_HOURS", 168)) * time.Hour,
		LeaseTTL:         time.Duration(getenvInt("FAVORITE_EXPORT_LEASE_MINUTES", 15)) * time.Minute,
		MaxBuildAttempts: getenvInt("FAVORITE_EXPORT_MAX_BUILD_ATTEMPTS", 3),
	}
}
func loadSticker() StickerConfig {
	return StickerConfig{
		MaxBytes:            int64(getenvInt("STICKER_MAX_BYTES", 4<<20)),
		MaxEdge:             getenvInt("STICKER_MAX_EDGE", 1024),
		MaxPixels:           int64(getenvInt("STICKER_MAX_PIXELS", 4_194_304)),
		MaxGIFFrames:        getenvInt("STICKER_MAX_GIF_FRAMES", 120),
		MaxGIFDecodedPixels: int64(getenvInt("STICKER_MAX_GIF_DECODED_PIXELS", 64_000_000)),
		MaxGIFDuration:      time.Duration(getenvInt("STICKER_MAX_GIF_DURATION_SECONDS", 30)) * time.Second,
		MaxPacks:            getenvInt("STICKER_MAX_PACKS", 64),
		MaxStickersPerPack:  getenvInt("STICKER_MAX_PER_PACK", 128),
		MaxCatalogItems:     getenvInt("STICKER_MAX_CATALOG_ITEMS", 1024),
	}
}
func loadSMTP() SMTPConfig {
	return SMTPConfig{
		Enabled:  getenvBool("SMTP_ENABLED", strings.TrimSpace(os.Getenv("SMTP_HOST")) != ""),
		Host:     os.Getenv("SMTP_HOST"),
		Port:     getenvInt("SMTP_PORT", 587),
		Username: os.Getenv("SMTP_USERNAME"),
		Password: os.Getenv("SMTP_PASSWORD"),
		From:     getenv("SMTP_FROM", "no-reply@mcmods.cn"),
		UseTLS:   getenvBool("SMTP_USE_TLS", true),
	}
}
func loadNATS() NATSConfig {
	return NATSConfig{
		Enabled:       getenvBool("NATS_ENABLED", true),
		URL:           getenv("NATS_URL", "nats://127.0.0.1:4222"),
		Username:      os.Getenv("NATS_USERNAME"),
		Password:      os.Getenv("NATS_PASSWORD"),
		Token:         os.Getenv("NATS_TOKEN"),
		SubjectPrefix: getenv("NATS_SUBJECT_PREFIX", "mcmods"),
		OutboxEnabled: true,
		Realtime:      getenvBool("REALTIME_ENABLED", true),
		JetStream: JetStreamConfig{
			Enabled:            getenvBool("NATS_JETSTREAM_ENABLED", true),
			Stream:             getenv("NATS_JETSTREAM_STREAM", "MCMODS_TASKS"),
			NewStreamMaxBytes:  int64(getenvInt("NATS_JETSTREAM_NEW_STREAM_MAX_BYTES", int(DefaultNewStreamMaxBytes))),
			Replicas:           getenvInt("NATS_JETSTREAM_REPLICAS", 1),
			MaxBytes:           int64(getenvInt("NATS_JETSTREAM_MAX_BYTES", getenvInt("NATS_JETSTREAM_NEW_STREAM_MAX_BYTES", int(DefaultNewStreamMaxBytes)))),
			MaxAge:             time.Duration(getenvInt("NATS_JETSTREAM_MAX_AGE_SECONDS", 86400)) * time.Second,
			DeadLetterMaxBytes: int64(getenvInt("NATS_JETSTREAM_DEAD_LETTER_MAX_BYTES", int(DefaultDeadLetterMaxBytes))),
			DeadLetterMaxAge:   time.Duration(getenvInt("NATS_JETSTREAM_DEAD_LETTER_MAX_AGE_SECONDS", 604800)) * time.Second,
			MaxDeliver:         getenvInt("NATS_JETSTREAM_MAX_DELIVER", 8),
			AckWait:            time.Duration(getenvInt("NATS_JETSTREAM_ACK_WAIT_SECONDS", 300)) * time.Second,
			PublishTimeout:     time.Duration(getenvInt("NATS_JETSTREAM_PUBLISH_TIMEOUT_SECONDS", 5)) * time.Second,
		},
		Tasks: []NATSTaskConfig{
			{
				Code:           "ai",
				Enabled:        true,
				Subject:        "ai.tasks",
				QueueGroup:     getenv("NATS_QUEUE_GROUP", "mcmods-ai-workers"),
				MaxConcurrent:  getenvInt("AI_MAX_CONCURRENT", 2),
				TimeoutSeconds: 300,
			},
			{
				Code:           "notifications",
				Enabled:        true,
				Subject:        "notifications.events",
				QueueGroup:     getenv("NOTIFICATION_NATS_QUEUE_GROUP", "mcmods-notification-workers"),
				MaxConcurrent:  getenvInt("NOTIFICATION_MAX_CONCURRENT", 8),
				TimeoutSeconds: 300,
			},
			{
				Code:           "favorite_modpack_export",
				Enabled:        true,
				Subject:        "favorite.modpack-export.tasks",
				QueueGroup:     getenv("FAVORITE_EXPORT_NATS_QUEUE_GROUP", "mcmods-favorite-export-workers"),
				MaxConcurrent:  getenvInt("FAVORITE_EXPORT_MAX_CONCURRENT", 2),
				TimeoutSeconds: 600,
			},
			{
				Code:           "project_update_notifications",
				Enabled:        true,
				Subject:        "project.update.notifications",
				QueueGroup:     getenv("PROJECT_UPDATE_NATS_QUEUE_GROUP", "mcmods-project-update-workers"),
				MaxConcurrent:  getenvInt("PROJECT_UPDATE_MAX_CONCURRENT", 4),
				TimeoutSeconds: 300,
			},
		},
	}
}
func loadRedis() RedisConfig {
	return RedisConfig{
		Mode: getenv("REDIS_MODE", "standalone"), MasterName: getenv("REDIS_MASTER_NAME", ""),
		SentinelUsername: os.Getenv("REDIS_SENTINEL_USERNAME"), SentinelPassword: os.Getenv("REDIS_SENTINEL_PASSWORD"),
		TLS: getenvBool("REDIS_TLS_ENABLED", false), InsecureSkipVerify: getenvBool("REDIS_TLS_INSECURE_SKIP_VERIFY", false),
		CAFile: os.Getenv("REDIS_TLS_CA_FILE"), CertFile: os.Getenv("REDIS_TLS_CERT_FILE"), KeyFile: os.Getenv("REDIS_TLS_KEY_FILE"), ServerName: os.Getenv("REDIS_TLS_SERVER_NAME"),
		Enabled:                  getenvBool("REDIS_ENABLED", false),
		Required:                 getenvBool("REDIS_REQUIRED", false),
		Addr:                     getenv("REDIS_ADDR", "127.0.0.1:6379"),
		Username:                 os.Getenv("REDIS_USERNAME"),
		Password:                 os.Getenv("REDIS_PASSWORD"),
		DB:                       getenvInt("REDIS_DB", 0),
		Prefix:                   getenv("REDIS_PREFIX", "mcmods"),
		Namespace:                getenv("REDIS_NAMESPACE", getenv("APP_ENV", "development")),
		TTL:                      time.Duration(getenvInt("REDIS_QUERY_TTL_SECONDS", 120)) * time.Second,
		PoolSize:                 getenvInt("REDIS_POOL_SIZE", 32),
		MinIdleConns:             getenvInt("REDIS_MIN_IDLE_CONNS", 2),
		DialTimeout:              time.Duration(getenvInt("REDIS_DIAL_TIMEOUT_MS", 200)) * time.Millisecond,
		ReadTimeout:              time.Duration(getenvInt("REDIS_READ_TIMEOUT_MS", 200)) * time.Millisecond,
		WriteTimeout:             time.Duration(getenvInt("REDIS_WRITE_TIMEOUT_MS", 200)) * time.Millisecond,
		AuthSessionCacheEnabled:  getenvBool("REDIS_AUTH_SESSION_CACHE_ENABLED", true),
		RBACCacheEnabled:         getenvBool("REDIS_RBAC_CACHE_ENABLED", true),
		AuthRateLimitEnabled:     getenvBool("REDIS_AUTH_RATE_LIMIT_ENABLED", true),
		PresenceEnabled:          getenvBool("REDIS_PRESENCE_ENABLED", true),
		UnreadCounterEnabled:     getenvBool("REDIS_UNREAD_COUNTER_ENABLED", true),
		SettingsCacheEnabled:     getenvBool("REDIS_SETTINGS_CACHE_ENABLED", true),
		UserCardCacheEnabled:     getenvBool("REDIS_USER_CARD_CACHE_ENABLED", true),
		SessionTTL:               time.Duration(getenvInt("REDIS_AUTH_SESSION_TTL_SECONDS", 60)) * time.Second,
		RBACCacheTTL:             time.Duration(getenvInt("REDIS_RBAC_TTL_SECONDS", 120)) * time.Second,
		PresenceTTL:              time.Duration(getenvInt("REDIS_PRESENCE_TTL_SECONDS", 150)) * time.Second,
		PresenceSnapshotInterval: time.Duration(getenvInt("PRESENCE_SNAPSHOT_INTERVAL_SECONDS", 600)) * time.Second,
		UnreadTTL:                time.Duration(getenvInt("REDIS_UNREAD_TTL_SECONDS", 300)) * time.Second,
		UnreadReconcileInterval:  time.Duration(getenvInt("REDIS_UNREAD_RECONCILE_MINUTES", 30)) * time.Minute,
		UnreadReconcileBatchSize: getenvInt("REDIS_UNREAD_RECONCILE_BATCH_SIZE", 50),
		UserCardTTL:              time.Duration(getenvInt("REDIS_USER_CARD_TTL_SECONDS", 45)) * time.Second,
	}
}
func loadAntiAbuse() AntiAbuseConfig {
	return AntiAbuseConfig{
		Enabled:            getenvBool("ANTI_ABUSE_ENABLED", true),
		ChallengeProvider:  strings.ToLower(getenv("ANTI_ABUSE_CHALLENGE_PROVIDER", "proof")),
		TurnstileSiteKey:   strings.TrimSpace(os.Getenv("TURNSTILE_SITE_KEY")),
		TurnstileSecretKey: strings.TrimSpace(os.Getenv("TURNSTILE_SECRET_KEY")),
		TurnstileHostname:  getenv("TURNSTILE_HOSTNAME", "mcmods.cn"), TurnstileAction: getenv("TURNSTILE_ACTION", "write"),
		TurnstileVerifyURL:       getenv("TURNSTILE_VERIFY_URL", "https://challenges.cloudflare.com/turnstile/v0/siteverify"),
		FormTokenTTL:             time.Duration(getenvInt("ANTI_ABUSE_FORM_TOKEN_TTL_MINUTES", 30)) * time.Minute,
		FormMinimumAge:           time.Duration(getenvInt("ANTI_ABUSE_FORM_MINIMUM_AGE_MS", 800)) * time.Millisecond,
		ChallengeTTL:             boundedDuration("ANTI_ABUSE_CHALLENGE_TTL_MINUTES", 10, 1440, time.Minute),
		EventRetentionDays:       getenvInt("ANTI_ABUSE_EVENT_RETENTION_DAYS", 180),
		FingerprintRetentionDays: getenvInt("ANTI_ABUSE_FINGERPRINT_RETENTION_DAYS", 30),
		DNSLookupTimeout:         boundedDuration("ANTI_ABUSE_DNS_TIMEOUT_MS", 750, 30000, time.Millisecond),
		DNSCacheTTL:              boundedDuration("ANTI_ABUSE_DNS_CACHE_HOURS", 6, 168, time.Hour),
	}
}
func loadTypesense() TypesenseConfig {
	return TypesenseConfig{
		Enabled:          getenvBool("TYPESENSE_ENABLED", false),
		URL:              strings.TrimRight(getenv("TYPESENSE_URL", "http://127.0.0.1:8108"), "/"),
		APIKey:           os.Getenv("TYPESENSE_API_KEY"),
		CollectionPrefix: getenv("TYPESENSE_COLLECTION_PREFIX", "mcmods"),
		Timeout:          time.Duration(getenvInt("TYPESENSE_TIMEOUT_SECONDS", 3)) * time.Second,
	}
}
func loadYggdrasil() YggdrasilConfig {
	return YggdrasilConfig{
		Enabled:           getenvBool("YGGDRASIL_ENABLED", true),
		PublicBaseURL:     getenv("YGGDRASIL_PUBLIC_BASE_URL", "http://127.0.0.1:8080/api/yggdrasil/"),
		TextureBaseURL:    getenv("YGGDRASIL_TEXTURE_BASE_URL", "http://127.0.0.1:8080/api/yggdrasil/textures/"),
		ServerName:        getenv("YGGDRASIL_SERVER_NAME", "Mcmods-cn"),
		TrustedProxyCIDRs: splitCommaSeparated(os.Getenv("YGGDRASIL_TRUSTED_PROXY_CIDRS")),
		TokenTTL:          boundedDuration("YGGDRASIL_TOKEN_TTL_HOURS", 360, 720, time.Hour),
		MaxTokens:         getenvInt("YGGDRASIL_MAX_TOKENS", 10),
		JoinTTL:           boundedDuration("YGGDRASIL_JOIN_TTL_SECONDS", 30, 300, time.Second),
		TextureMaxBytes:   int64(getenvInt("YGGDRASIL_TEXTURE_MAX_BYTES", 2*1024*1024)),
	}
}
func (cfg Config) validateRedis() error {
	var problems []error
	environment := strings.ToLower(strings.TrimSpace(cfg.Env))
	if cfg.Redis.Required && !cfg.Redis.Enabled {
		problems = append(problems, errors.New("REDIS_ENABLED must be true when REDIS_REQUIRED=true"))
	}
	if cfg.Redis.RateLimitFailClosed && !cfg.Redis.Enabled {
		problems = append(problems, errors.New("REDIS_ENABLED must be true when REDIS_RATE_LIMIT_FAIL_CLOSED=true"))
	}
	if cfg.Redis.Enabled {
		problems = append(problems, cfg.Redis.validateTopology((environment == "development" || environment == "test") && !cfg.SharedMode()))
		if (cfg.Redis.Mode == "" || cfg.Redis.Mode == "standalone") && strings.TrimSpace(cfg.Redis.Addr) == "" {
			problems = append(problems, errors.New("REDIS_ADDR is required when Redis is enabled"))
		}
		if cfg.Redis.PoolSize < 1 || cfg.Redis.PoolSize > 1000 || cfg.Redis.MinIdleConns < 0 || cfg.Redis.MinIdleConns > cfg.Redis.PoolSize {
			problems = append(problems, errors.New("REDIS_POOL_SIZE and REDIS_MIN_IDLE_CONNS define an invalid pool"))
		}
		if cfg.Redis.DialTimeout < 50*time.Millisecond || cfg.Redis.ReadTimeout < 50*time.Millisecond || cfg.Redis.WriteTimeout < 50*time.Millisecond {
			problems = append(problems, errors.New("Redis timeouts must be at least 50 milliseconds"))
		}
		if cfg.Redis.PresenceTTL > 15*time.Minute {
			problems = append(problems, errors.New("presence TTL exceeds 15 minutes"))
		}
		if cfg.Redis.UnreadCounterEnabled && (cfg.Redis.UnreadReconcileInterval < time.Minute || cfg.Redis.UnreadReconcileBatchSize < 1 || cfg.Redis.UnreadReconcileBatchSize > 1000) {
			problems = append(problems, errors.New("Redis unread reconciliation interval and batch size are invalid"))
		}
		if namespace := strings.TrimSpace(cfg.Redis.Namespace); namespace == "" || strings.IndexFunc(namespace, func(value rune) bool {
			return !(value == '_' || value == '-' || value >= '0' && value <= '9' || value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z')
		}) >= 0 {
			problems = append(problems, errors.New("REDIS_NAMESPACE may only contain letters, numbers, underscores, and hyphens"))
		}
	}
	return errors.Join(problems...)
}
func (cfg Config) validateNATS() error {
	var problems []error
	if err := cfg.NATS.JetStream.ValidateLimits(); err != nil {
		problems = append(problems, err)
	}
	if cfg.NATS.JetStream.NewStreamMaxBytes < 0 {
		problems = append(problems, errors.New("JetStream new stream byte limit must be positive"))
	}
	if cfg.NATS.JetStream.Enabled {
		if !cfg.NATS.Enabled {
			problems = append(problems, errors.New("NATS_ENABLED must be true when NATS_JETSTREAM_ENABLED=true"))
		}
		if strings.TrimSpace(cfg.NATS.JetStream.Stream) == "" || cfg.NATS.JetStream.MaxDeliver < 2 || cfg.NATS.JetStream.MaxDeliver > 100 {
			problems = append(problems, errors.New("JetStream stream and maximum delivery settings are invalid"))
		}
		if cfg.NATS.JetStream.AckWait < time.Second || cfg.NATS.JetStream.PublishTimeout < 100*time.Millisecond {
			problems = append(problems, errors.New("JetStream acknowledgement and publish timeouts are invalid"))
		}
	}
	return errors.Join(problems...)
}
func (cfg Config) validateSMTP() error {
	var problems []error
	if cfg.SMTP.Enabled && (strings.TrimSpace(cfg.SMTP.Host) == "" || strings.TrimSpace(cfg.SMTP.From) == "" || cfg.SMTP.Port < 1 || cfg.SMTP.Port > 65535) {
		problems = append(problems, errors.New("SMTP_HOST, SMTP_FROM, and a valid SMTP_PORT are required when SMTP_ENABLED=true"))
	}
	return errors.Join(problems...)
}
func (cfg Config) validateDB() error {
	var problems []error
	if cfg.DB.MaxConns < 2 || cfg.DB.MaxConns > 500 || cfg.DB.MinConns < 0 || cfg.DB.MinConns > cfg.DB.MaxConns {
		problems = append(problems, errors.New("DB_MIN_CONNS and DB_MAX_CONNS must define a valid pool between 2 and 500 connections"))
	}
	return errors.Join(problems...)
}
func (cfg Config) validateActivity() error {
	var problems []error
	if cfg.Activity.BatchSize < 16 || cfg.Activity.BatchSize > 5000 {
		problems = append(problems, errors.New("ACTIVITY_BATCH_SIZE must be between 16 and 5000"))
	}
	if cfg.Activity.QueueCapacity < cfg.Activity.BatchSize || cfg.Activity.QueueCapacity > 1000000 {
		problems = append(problems, errors.New("ACTIVITY_QUEUE_CAPACITY must be at least one batch and no more than 1000000"))
	}
	if cfg.Activity.FlushInterval < 50*time.Millisecond || cfg.Activity.FlushInterval > time.Minute {
		problems = append(problems, errors.New("ACTIVITY_FLUSH_INTERVAL_MS must be between 50 and 60000"))
	}
	if cfg.Activity.RetryMinDelay < 10*time.Millisecond || cfg.Activity.RetryMaxDelay < cfg.Activity.RetryMinDelay || cfg.Activity.RetryMaxDelay > 5*time.Minute {
		problems = append(problems, errors.New("activity retry delays are invalid"))
	}
	if cfg.Activity.WriteTimeout < time.Second || cfg.Activity.WriteTimeout > time.Minute || cfg.Activity.DurableEnqueueTimeout < 100*time.Millisecond || cfg.Activity.DurableEnqueueTimeout > 10*time.Second {
		problems = append(problems, errors.New("activity write timeouts are invalid"))
	}
	if cfg.Activity.DBMaxConns < 1 || cfg.Activity.DBMaxConns > 50 || cfg.Activity.DBMinConns < 0 || cfg.Activity.DBMinConns > cfg.Activity.DBMaxConns {
		problems = append(problems, errors.New("ACTIVITY_DB_MIN_CONNS and ACTIVITY_DB_MAX_CONNS must define a valid pool between 1 and 50 connections"))
	}
	return errors.Join(problems...)
}
func (cfg Config) validateTypesense() error {
	var problems []error
	if cfg.Typesense.Enabled {
		typesenseURL, parseErr := url.Parse(strings.TrimSpace(cfg.Typesense.URL))
		if parseErr != nil || typesenseURL.Scheme == "" || typesenseURL.Host == "" || typesenseURL.User != nil ||
			(typesenseURL.Scheme != "http" && typesenseURL.Scheme != "https") || strings.ContainsAny(cfg.Typesense.URL, "?#") {
			problems = append(problems, errors.New("TYPESENSE_URL must be an absolute HTTP(S) URL without credentials, query, or fragment"))
		}
		if strings.TrimSpace(cfg.Typesense.APIKey) == "" {
			problems = append(problems, errors.New("TYPESENSE_API_KEY is required when TYPESENSE_ENABLED=true"))
		}
		if cfg.Typesense.Timeout < time.Second || cfg.Typesense.Timeout > 30*time.Second {
			problems = append(problems, errors.New("TYPESENSE_TIMEOUT_SECONDS must be between 1 and 30"))
		}
		if prefix := strings.TrimSpace(cfg.Typesense.CollectionPrefix); prefix == "" || strings.IndexFunc(prefix, func(value rune) bool {
			return !(value == '_' || value == '-' || value >= '0' && value <= '9' || value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z')
		}) >= 0 {
			problems = append(problems, errors.New("TYPESENSE_COLLECTION_PREFIX may only contain letters, numbers, underscores, and hyphens"))
		}
	}
	return errors.Join(problems...)
}
func (cfg Config) validateAntiAbuse() error {
	var problems []error
	if cfg.AntiAbuse.ChallengeTTL <= 0 || cfg.AntiAbuse.ChallengeTTL > 1440*time.Minute {
		problems = append(problems, errors.New("ANTI_ABUSE_CHALLENGE_TTL_MINUTES must be an integer from 1 to 1440"))
	}
	if cfg.AntiAbuse.DNSLookupTimeout <= 0 || cfg.AntiAbuse.DNSLookupTimeout > 30000*time.Millisecond {
		problems = append(problems, errors.New("ANTI_ABUSE_DNS_TIMEOUT_MS must be an integer from 1 to 30000"))
	}
	if cfg.AntiAbuse.DNSCacheTTL <= 0 || cfg.AntiAbuse.DNSCacheTTL > 168*time.Hour {
		problems = append(problems, errors.New("ANTI_ABUSE_DNS_CACHE_HOURS must be an integer from 1 to 168"))
	}
	if cfg.AntiAbuse.Enabled {
		if cfg.SharedMode() && !cfg.Redis.Enabled {
			problems = append(problems, errors.New("REDIS_ENABLED must be true for multi-replica anti-abuse rate limiting"))
		}
		switch cfg.AntiAbuse.ChallengeProvider {
		case "proof", "disabled":
		case "turnstile":
			if cfg.AntiAbuse.TurnstileVerifyURL != "https://challenges.cloudflare.com/turnstile/v0/siteverify" || cfg.AntiAbuse.TurnstileHostname == "" || cfg.AntiAbuse.TurnstileAction == "" {
				problems = append(problems, errors.New("invalid Turnstile endpoint or scope"))
			}
			if cfg.AntiAbuse.TurnstileSiteKey == "" || cfg.AntiAbuse.TurnstileSecretKey == "" {
				problems = append(problems, errors.New("TURNSTILE_SITE_KEY and TURNSTILE_SECRET_KEY are required for the Turnstile challenge provider"))
			}
		default:
			problems = append(problems, errors.New("ANTI_ABUSE_CHALLENGE_PROVIDER must be proof, turnstile, or disabled"))
		}
		if cfg.AntiAbuse.FormTokenTTL < time.Minute || cfg.AntiAbuse.FormTokenTTL > 24*time.Hour {
			problems = append(problems, errors.New("ANTI_ABUSE_FORM_TOKEN_TTL_MINUTES must be between 1 minute and 24 hours"))
		}
		if cfg.AntiAbuse.FormMinimumAge < 0 || cfg.AntiAbuse.FormMinimumAge > time.Minute {
			problems = append(problems, errors.New("ANTI_ABUSE_FORM_MINIMUM_AGE_MS must be between 0 and 60000"))
		}
		if cfg.AntiAbuse.EventRetentionDays < 7 || cfg.AntiAbuse.EventRetentionDays > 3650 ||
			cfg.AntiAbuse.FingerprintRetentionDays < 1 || cfg.AntiAbuse.FingerprintRetentionDays > 365 {
			problems = append(problems, errors.New("anti-abuse retention values are outside their supported ranges"))
		}
	}
	return errors.Join(problems...)
}

func boundedDuration(key string, fallback, limit int, unit time.Duration) time.Duration {
	raw, exists := os.LookupEnv(key)
	if !exists {
		return time.Duration(fallback) * unit
	}
	n, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || n == 0 || n > uint64(limit) {
		return 0
	}
	return time.Duration(n) * unit
}

// TrustedNetworks accepts CIDRs or single hosts and rejects a partially
// valid trust list. An empty list is the explicit direct connection mode.
func TrustedNetworks(values []string) ([]*net.IPNet, error) {
	result := make([]*net.IPNet, 0, len(values))
	for i, raw := range values {
		value := strings.TrimSpace(raw)
		if ip := net.ParseIP(value); ip != nil {
			if v4 := ip.To4(); v4 != nil {
				ip = v4
			}
			result = append(result, &net.IPNet{IP: ip, Mask: net.CIDRMask(8*len(ip), 8*len(ip))})
			continue
		}
		_, network, err := net.ParseCIDR(value)
		if err != nil {
			return nil, fmt.Errorf("invalid trusted proxy at position %d: %q", i+1, value)
		}
		result = append(result, network)
	}
	return result, nil
}
