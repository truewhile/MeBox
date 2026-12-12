package config

// Config 是根配置聚合。
type Config struct {
	App          AppConfig          `mapstructure:"app"`
	Database     DatabaseConfig     `mapstructure:"database"`
	Secrets      SecretsConfig      `mapstructure:"secrets"`
	Logging      LoggingConfig      `mapstructure:"logging"`
	Cache        CacheConfig        `mapstructure:"cache"`
	Search       SearchConfig       `mapstructure:"search"`
	Media        MediaConfig        `mapstructure:"media"`
	Transcoder   TranscoderConfig   `mapstructure:"transcoder"`
	AI           AIConfig           `mapstructure:"ai"`
	FlareSolverr FlareSolverrConfig `mapstructure:"flaresolverr"`
	ApiConfig    ApiConfigConfig    `mapstructure:"api_config"`
	Organizer    OrganizerConfig    `mapstructure:"organizer"`
	License      LicenseConfig      `mapstructure:"license"`
}

// ApiConfigConfig API 配置相关设置。
type ApiConfigConfig struct {
	// AutoEncrypt 是否自动加密敏感字段
	AutoEncrypt bool `mapstructure:"auto_encrypt"`
	// DefaultTimeout 默认请求超时（秒）
	DefaultTimeout int `mapstructure:"default_timeout"`
}

// TranscoderConfig 控制 HLS / ffmpeg 后端。
type TranscoderConfig struct {
	Encoder            string `mapstructure:"encoder"` // "" / nvenc / qsv / vaapi
	Enabled            bool   `mapstructure:"enabled"`
	HardwareAccel      bool   `mapstructure:"hardware_accel"`
	Preset             string `mapstructure:"preset"`
	VideoBitrate       string `mapstructure:"video_bitrate"`
	MaxRate            string `mapstructure:"max_rate"`
	BufSize            string `mapstructure:"buf_size"`
	MaxHeight          int    `mapstructure:"max_height"`
	SegmentSeconds     int    `mapstructure:"segment_seconds"`
	Realtime           bool   `mapstructure:"realtime"`
	Threads            int    `mapstructure:"threads"`
	MaxConcurrent      int    `mapstructure:"max_concurrent"`
	IdleTimeoutSeconds int    `mapstructure:"idle_timeout_seconds"`
}

// AppConfig 保存运行时应用参数。
type AppConfig struct {
	Port    int    `mapstructure:"port"`
	Debug   bool   `mapstructure:"debug"`
	Env     string `mapstructure:"env"`
	DataDir string `mapstructure:"data_dir"`
	WebDir  string `mapstructure:"web_dir"`
	// HTTPSEnabled 是否仅通过 HTTPS 提供访问。启用时必须同时配置
	// SSLCert / SSLKey（或 SSLCertPath / SSLKeyPath），保存后服务会热切换到 HTTPS；
	// 同一端口上的明文 HTTP 请求会被跳转到 HTTPS，而不是直接拒绝。
	HTTPSEnabled bool `mapstructure:"https_enabled"`
	// SSLCert 是 PEM 编码的 SSL 证书内容。
	SSLCert string `mapstructure:"ssl_cert"`
	// SSLKey 是 PEM 编码的 SSL 私钥内容。
	SSLKey string `mapstructure:"ssl_key"`
	// SSLCertPath 是 SSL 证书文件路径；非空时优先于 SSLCert 从文件读取。
	SSLCertPath string `mapstructure:"ssl_cert_path"`
	// SSLKeyPath 是 SSL 私钥文件路径；非空时优先于 SSLKey 从文件读取。
	SSLKeyPath  string `mapstructure:"ssl_key_path"`
	FFmpegPath  string `mapstructure:"ffmpeg_path"`
	FFprobePath string `mapstructure:"ffprobe_path"`
	// FFprobeMaxConcurrent limits concurrent ffprobe/ffmpeg metadata probes.
	// NAS devices can become unresponsive when a scan starts many probe
	// processes at once, so the default is deliberately conservative.
	FFprobeMaxConcurrent int `mapstructure:"ffprobe_max_concurrent"`
	// CloudScanMaxConcurrent limits concurrent cloud directory list requests
	// inside one mounted cloud library scan.
	CloudScanMaxConcurrent int      `mapstructure:"cloud_scan_max_concurrent"`
	MaxCPUThreads          int      `mapstructure:"max_cpu_threads"`
	VAAPIDevice            string   `mapstructure:"vaapi_device"`
	CORSOrigins            []string `mapstructure:"cors_origins"`
	ServerURL              string   `mapstructure:"server_url"`
}

// DatabaseConfig 配置 GORM 数据库。默认 auto：
// Docker Compose 主线会注入 PostgreSQL DSN；裸机/旧部署没有 DSN 时回退 SQLite。
type DatabaseConfig struct {
	Type         string `mapstructure:"type"`
	DBPath       string `mapstructure:"db_path"`
	DSN          string `mapstructure:"dsn"`
	WALMode      bool   `mapstructure:"wal_mode"`
	BusyTimeout  int    `mapstructure:"busy_timeout"`
	CacheSize    int    `mapstructure:"cache_size"`
	MaxOpenConns int    `mapstructure:"max_open_conns"`
	MaxIdleConns int    `mapstructure:"max_idle_conns"`
	// PostgresTrgmIndex 决定是否用 pg_trgm 的 GIN 三元组索引替代 SQLite 的
	// FTS5 全文索引。开启后 ILIKE '%term%' 搜索能走索引而不是整表扫描，代价是
	// media 表写入时要多维护 4 个 GIN 索引。仅对 PostgreSQL 生效。
	PostgresTrgmIndex bool `mapstructure:"postgres_trgm_index"`
}

// SecretsConfig 保存 JWT / 第三方 API 密钥（不要提交值）。
type SecretsConfig struct {
	JWTSecret      string `mapstructure:"jwt_secret"`
	TMDbAPIKey     string `mapstructure:"tmdb_api_key"`
	TMDbAPIProxy   string `mapstructure:"tmdb_api_proxy"`
	TMDbImageProxy string `mapstructure:"tmdb_image_proxy"`
	BangumiToken   string `mapstructure:"bangumi_access_token"`
	TheTVDBAPIKey  string `mapstructure:"thetvdb_api_key"`
	FanartAPIKey   string `mapstructure:"fanart_tv_api_key"`
	DoubanCookie   string `mapstructure:"douban_cookie"`
	// 用于加密的密钥，如果为空则使用 JWTSecret
	EncryptionKey string `mapstructure:"encryption_key"`
}

// LoggingConfig 配置 Zap。
type LoggingConfig struct {
	Level          string `mapstructure:"level"`
	Format         string `mapstructure:"format"`
	OutputPath     string `mapstructure:"output_path"`
	EnableRotation bool   `mapstructure:"enable_rotation"`
	MaxSizeMB      int    `mapstructure:"max_size_mb"`
	MaxAgeDays     int    `mapstructure:"max_age_days"`
	MaxBackups     int    `mapstructure:"max_backups"`
}

// CacheConfig 控制磁盘转写缓存和进程内热缓存。
type CacheConfig struct {
	CacheDir string `mapstructure:"cache_dir"`
	// ImagesMaxSizeMB 是整个磁盘缓存的总容量上限（MB），不是 images 子目录
	// 的配额。参与统计的池为 hls、images、library-covers；超限时按该顺序淘汰
	// 最旧文件。reader-audio 不在其中：它按 reader.audioMediaMaxBytes 的固定
	// 配额（当前 1GiB）在写入时独立淘汰，不参与这里的总量。
	// 0 表示不限制。
	ImagesMaxSizeMB int `mapstructure:"images_max_size_mb"`
	// ImagesOriginalsMaxSizeMB 限制 cache/images 下原图子配额（MB）。原图只是
	// 生成缩略图的原料，丢了可以重新回源；0 表示不单独限制（只受总量约束）。
	ImagesOriginalsMaxSizeMB int `mapstructure:"images_originals_max_size_mb"`
	// MemoryMaxSizeMB 限制进程内 L1 缓存总字节数，JSON/对象缓存共用该预算。
	MemoryMaxSizeMB int    `mapstructure:"memory_max_size_mb"`
	RedisURL        string `mapstructure:"redis_url"`
	RedisPrefix     string `mapstructure:"redis_prefix"`
	MediaTTLSeconds int    `mapstructure:"media_ttl_seconds"`
	// EmbyLatestTTLSeconds 是 Emby「最新添加」(Items/Latest) 的缓存时长。
	// 客户端刷新首页时会并发请求全部媒体库的 Latest（生产环境观察到 73 个
	// 并发），缓存过短会让这批请求同时穿透并各自重建 payload，在低配主机
	// 上造成秒级延迟。默认 900 秒；过期后仍会先返回陈旧副本并在后台重建，
	// 新入库内容最迟 15 分钟后出现在最新列表（扫描完成会主动失效缓存）。
	EmbyLatestTTLSeconds int `mapstructure:"emby_latest_ttl_seconds"`
	// ReaderContentMaxSizeMB 阅读正文持久缓存的总容量（MB），0 表示不限制。
	ReaderContentMaxSizeMB int `mapstructure:"reader_content_max_size_mb"`
	// ReaderContentTTLHours 阅读正文缓存的保留时长（小时），0 表示不过期。
	ReaderContentTTLHours int `mapstructure:"reader_content_ttl_hours"`
	// ReaderFilesTTLHours 书源文件缓存（java.cacheFile / downloadFile）的保留时长（小时）。
	// 0 表示使用内置兜底值（30 天）。
	ReaderFilesTTLHours int `mapstructure:"reader_files_ttl_hours"`
}

type SearchConfig struct {
	Backend       string `mapstructure:"backend"`
	OpenSearchURL string `mapstructure:"opensearch_url"`
	Index         string `mapstructure:"index"`
	Username      string `mapstructure:"username"`
	Password      string `mapstructure:"password"`
}

// MediaConfig 保存默认库位置（用于引导库）。
type MediaConfig struct {
	MoviesDir string `mapstructure:"movies_dir"`
	TVDir     string `mapstructure:"tv_dir"`
	AnimeDir  string `mapstructure:"anime_dir"`
	// PersonAvatarDir 是可选的「本地人物头像目录」。配置后，人员接口在远程
	// profile_url 取不到图时，会按「名字-tmdb-」在 <目录>/<首字>/<名字>-tmdb-<id>/
	// 下找 folder.jpg|jpeg|png。留空表示不启用本地兜底（默认）。
	// 典型用途：从已有 Emby 实例迁移时，直接指向它的 metadata/people 目录。
	PersonAvatarDir string `mapstructure:"person_avatar_dir"`
}

// AIConfig 配置可选的 LLM 提供者。
type AIConfig struct {
	Enabled       bool   `mapstructure:"enabled"`
	Provider      string `mapstructure:"provider"`
	APIBase       string `mapstructure:"api_base"`
	APIKey        string `mapstructure:"api_key"`
	Model         string `mapstructure:"model"`
	Timeout       int    `mapstructure:"timeout"`
	MaxConcurrent int    `mapstructure:"max_concurrent"`
}

// LicenseConfig configures the optional MeBox license server bridge.
type LicenseConfig struct {
	ServerURL  string `mapstructure:"server_url"`
	HMACSecret string `mapstructure:"hmac_secret"`
	PublicKey  string `mapstructure:"public_key"`
}

// OrganizerConfig 配置媒体文件智能分类整理。
type OrganizerConfig struct {
	SmartClassify     bool              `mapstructure:"smart_classify"`
	AutoAfterDownload bool              `mapstructure:"auto_after_download"`
	Categories        map[string]string `mapstructure:"categories"`
}

// FlareSolverrConfig 配置 FlareSolverr 服务（用于绕过 Cloudflare/WAF）。
type FlareSolverrConfig struct {
	Enabled bool   `mapstructure:"enabled"`
	URL     string `mapstructure:"url"`
	Session string `mapstructure:"session"`
	Timeout int    `mapstructure:"timeout"`
}
