package config

import (
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/tvaroska/podcaster/internal/episode"
)

const (
	BackendSQLite      = "sqlite"
	BackendFirestore   = "firestore"
	BackendLocal       = "local"
	BackendGCS         = "gcs"
	BackendCloudRun    = "cloudrun"
	BackendNoop        = "noop"
	EngineKokoro       = "kokoro"
	EnginePiper        = "piper"
	EngineMock         = "mock"
	DefaultVoice       = "af_heart"
	DefaultKokoroSpeed = 0.95
	DefaultListenAddr  = ":8080"
)

// Config is assembled entirely from environment variables.
type Config struct {
	ListenAddr         string
	PublicBaseURL      string
	AdminAPIKey        string
	AgentAPIKey        string
	FeedUsername       string
	FeedPassword       string
	FeedToken          string
	DisableDefaultFeed bool

	StoreBackend string
	SQLitePath   string
	GCPProject   string

	StorageBackend string
	LocalDataDir   string
	GCSBucket      string

	JobBackend        string
	CloudRunJob       string
	CloudRunRegion    string
	WorkerTimeout     time.Duration
	WorkerMaxRetries  int
	ReconcileInterval time.Duration
	ShutdownTimeout   time.Duration

	TTSEngine         string
	KokoroBin         string
	KokoroModelDir    string
	KokoroModel       string
	KokoroVoices      string
	KokoroTokens      string
	KokoroDataDir     string
	KokoroDictDir     string
	KokoroLexicon     string
	KokoroSpeed       float64
	KokoroThreads     int
	KokoroConcurrency int
	PiperBin          string
	PiperModel        string
	PiperConfig       string
	FFmpegBin         string
	TTSPhoneticsFile  string
	DefaultVoice      string
	VoiceAllow        []string

	PodcastTitle       string
	PodcastDescription string
	PodcastAuthor      string
	PodcastLanguage    string
	PodcastCategory    string
	PodcastExplicit    bool
	PodcastImageFile   string
	PodcastOwnerEmail  string

	MinContentLength int
	MaxContentLength int
	MaxTitleLength   int

	AllowCloudDevDefaults bool
	DevDefaults           bool
}

// FromEnv loads and validates control-plane server configuration. Missing
// local-dev secrets are filled with documented defaults only when store,
// storage, and job backends are all local.
func FromEnv() (*Config, error) {
	c, err := loadEnv()
	if err != nil {
		return nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// FromEnvWorker loads and validates worker-process configuration. The worker
// disables job dispatch and serves no HTTP routes, so JOB_BACKEND=local and
// unset PUBLIC_BASE_URL remain valid on cloud backends while TTS_ENGINE=mock is
// still rejected unless AllowCloudDevDefaults is opted in.
func FromEnvWorker() (*Config, error) {
	c, err := loadEnv()
	if err != nil {
		return nil, err
	}
	if err := c.ValidateWorker(); err != nil {
		return nil, err
	}
	return c, nil
}

func loadEnv() (*Config, error) {
	var p envParser
	c := &Config{
		ListenAddr:            env("LISTEN_ADDR", DefaultListenAddr),
		PublicBaseURL:         strings.TrimRight(env("PUBLIC_BASE_URL", "http://localhost:8080"), "/"),
		AdminAPIKey:           strings.TrimSpace(os.Getenv("ADMIN_API_KEY")),
		AgentAPIKey:           strings.TrimSpace(os.Getenv("AGENT_API_KEY")),
		FeedUsername:          strings.TrimSpace(os.Getenv("FEED_USERNAME")),
		FeedPassword:          strings.TrimSpace(os.Getenv("FEED_PASSWORD")),
		FeedToken:             strings.TrimSpace(os.Getenv("FEED_TOKEN")),
		DisableDefaultFeed:    p.boolVal("DISABLE_DEFAULT_FEED", false),
		StoreBackend:          strings.ToLower(env("STORE_BACKEND", BackendSQLite)),
		SQLitePath:            env("SQLITE_PATH", "data/podcaster.db"),
		GCPProject:            first(os.Getenv("GCP_PROJECT"), os.Getenv("GOOGLE_CLOUD_PROJECT")),
		StorageBackend:        strings.ToLower(env("STORAGE_BACKEND", BackendLocal)),
		LocalDataDir:          env("LOCAL_DATA_DIR", "data"),
		GCSBucket:             strings.TrimSpace(os.Getenv("GCS_BUCKET")),
		JobBackend:            strings.ToLower(env("JOB_BACKEND", BackendLocal)),
		CloudRunJob:           first(os.Getenv("CLOUD_RUN_JOB_NAME"), os.Getenv("CLOUD_RUN_JOB")),
		CloudRunRegion:        env("CLOUD_RUN_REGION", "us-central1"),
		WorkerTimeout:         p.duration("WORKER_TIMEOUT", 30*time.Minute),
		WorkerMaxRetries:      p.intVal("WORKER_MAX_RETRIES", 1),
		ReconcileInterval:     p.duration("RECONCILE_INTERVAL", 5*time.Minute),
		ShutdownTimeout:       p.duration("SHUTDOWN_TIMEOUT", 25*time.Second),
		TTSEngine:             strings.ToLower(env("TTS_ENGINE", EngineMock)),
		KokoroBin:             env("KOKORO_BIN", "sherpa-onnx-offline-tts"),
		KokoroModelDir:        strings.TrimSpace(os.Getenv("KOKORO_MODEL_DIR")),
		KokoroModel:           strings.TrimSpace(os.Getenv("KOKORO_MODEL")),
		KokoroVoices:          strings.TrimSpace(os.Getenv("KOKORO_VOICES")),
		KokoroTokens:          strings.TrimSpace(os.Getenv("KOKORO_TOKENS")),
		KokoroDataDir:         strings.TrimSpace(os.Getenv("KOKORO_DATA_DIR")),
		KokoroDictDir:         strings.TrimSpace(os.Getenv("KOKORO_DICT_DIR")),
		KokoroLexicon:         strings.TrimSpace(os.Getenv("KOKORO_LEXICON")),
		KokoroSpeed:           p.floatVal("KOKORO_SPEED", DefaultKokoroSpeed),
		KokoroThreads:         p.intVal("KOKORO_THREADS", 2),
		KokoroConcurrency:     p.intVal("KOKORO_CONCURRENCY", 1),
		PiperBin:              env("PIPER_BIN", "piper"),
		PiperModel:            strings.TrimSpace(os.Getenv("PIPER_MODEL")),
		PiperConfig:           strings.TrimSpace(os.Getenv("PIPER_CONFIG")),
		FFmpegBin:             env("FFMPEG_BIN", "ffmpeg"),
		TTSPhoneticsFile:      strings.TrimSpace(os.Getenv("TTS_PHONETICS_FILE")),
		DefaultVoice:          env("DEFAULT_VOICE", DefaultVoice),
		PodcastTitle:          env("PODCAST_TITLE", "Private Agent Briefing"),
		PodcastDescription:    env("PODCAST_DESCRIPTION", "Automated private briefings synthesized from agent updates."),
		PodcastAuthor:         env("PODCAST_AUTHOR", "Podcaster"),
		PodcastLanguage:       env("PODCAST_LANGUAGE", "en-us"),
		PodcastCategory:       env("PODCAST_CATEGORY", "Technology"),
		PodcastExplicit:       p.boolVal("PODCAST_EXPLICIT", false),
		PodcastImageFile:      strings.TrimSpace(os.Getenv("PODCAST_IMAGE_FILE")),
		PodcastOwnerEmail:     strings.TrimSpace(os.Getenv("PODCAST_OWNER_EMAIL")),
		MinContentLength:      p.intVal("MIN_CONTENT_LENGTH", episode.DefaultMinContentLength),
		MaxContentLength:      p.intVal("MAX_CONTENT_LENGTH", episode.DefaultMaxContentLength),
		MaxTitleLength:        p.intVal("MAX_TITLE_LENGTH", episode.DefaultMaxTitleLength),
		AllowCloudDevDefaults: p.boolVal("PODCASTER_ALLOW_CLOUD_DEV_DEFAULTS", false),
	}
	dev := p.boolVal("PODCASTER_DEV", false)
	if p.err != nil {
		return nil, p.err
	}
	if c.KokoroSpeed <= 0 {
		return nil, fmt.Errorf("KOKORO_SPEED must be > 0")
	}
	if c.KokoroThreads <= 0 {
		return nil, fmt.Errorf("KOKORO_THREADS must be > 0")
	}
	if c.KokoroConcurrency <= 0 {
		return nil, fmt.Errorf("KOKORO_CONCURRENCY must be > 0")
	}
	if c.MinContentLength <= 0 {
		return nil, fmt.Errorf("MIN_CONTENT_LENGTH must be > 0")
	}
	if c.MaxContentLength <= 0 {
		return nil, fmt.Errorf("MAX_CONTENT_LENGTH must be > 0")
	}
	if c.MaxTitleLength <= 0 {
		return nil, fmt.Errorf("MAX_TITLE_LENGTH must be > 0")
	}

	if v := strings.TrimSpace(os.Getenv("VOICE_ALLOWLIST")); v != "" {
		c.VoiceAllow = splitCSV(v)
	}
	// Cloud Run sets PORT; honour it unless LISTEN_ADDR is explicit.
	if strings.TrimSpace(os.Getenv("LISTEN_ADDR")) == "" {
		if port := strings.TrimSpace(os.Getenv("PORT")); port != "" {
			if !strings.HasPrefix(port, ":") {
				port = ":" + port
			}
			c.ListenAddr = port
		}
	}

	isLocal := c.StoreBackend == BackendSQLite && c.StorageBackend == BackendLocal && c.JobBackend == BackendLocal
	missingFeed := !c.DisableDefaultFeed && (c.FeedUsername == "" || c.FeedPassword == "")
	if isLocal && (dev || c.AgentAPIKey == "" || missingFeed) {
		if c.AgentAPIKey == "" {
			c.AgentAPIKey = "dev-agent-key"
			c.DevDefaults = true
		}
		if !c.DisableDefaultFeed {
			if c.FeedUsername == "" {
				c.FeedUsername = "podcast"
				c.DevDefaults = true
			}
			passwordDefaulted := false
			if c.FeedPassword == "" {
				c.FeedPassword = "podcast"
				passwordDefaulted = true
				c.DevDefaults = true
			}
			// Only inject the documented dev feed token when the feed password itself
			// was defaulted; explicit passwords derive their own token when FEED_TOKEN is empty.
			if c.FeedToken == "" && passwordDefaulted {
				c.FeedToken = "dev-feed-token"
				c.DevDefaults = true
			}
		}
		if dev {
			c.DevDefaults = true
		}
	}
	return c, nil
}

func (c *Config) isCloudBackend() bool {
	return c.StoreBackend == BackendFirestore || c.StorageBackend == BackendGCS || c.JobBackend == BackendCloudRun
}

func isLoopbackHost(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

func validatePublicBaseURL(raw string, rejectLoopback bool) error {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fmt.Errorf("PUBLIC_BASE_URL is required")
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return fmt.Errorf("PUBLIC_BASE_URL must be a valid http:// or https:// URL with a host")
	}
	host := strings.ToLower(u.Hostname())
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		return fmt.Errorf("PUBLIC_BASE_URL must not use an unspecified address (%s)", host)
	}
	if rejectLoopback && isLoopbackHost(host) {
		return fmt.Errorf("PUBLIC_BASE_URL must not use localhost/loopback on cloud backends (set PUBLIC_BASE_URL or PODCASTER_ALLOW_CLOUD_DEV_DEFAULTS=1)")
	}
	return nil
}

func (c *Config) validateBackends() error {
	switch c.StoreBackend {
	case BackendSQLite:
		if c.SQLitePath == "" {
			return fmt.Errorf("SQLITE_PATH is required when STORE_BACKEND=sqlite")
		}
	case BackendFirestore:
		if c.GCPProject == "" {
			return fmt.Errorf("GCP_PROJECT is required when STORE_BACKEND=firestore")
		}
	default:
		return fmt.Errorf("unknown STORE_BACKEND %q (sqlite|firestore)", c.StoreBackend)
	}
	switch c.StorageBackend {
	case BackendLocal:
		if c.LocalDataDir == "" {
			return fmt.Errorf("LOCAL_DATA_DIR is required when STORAGE_BACKEND=local")
		}
	case BackendGCS:
		if c.GCSBucket == "" {
			return fmt.Errorf("GCS_BUCKET is required when STORAGE_BACKEND=gcs")
		}
	default:
		return fmt.Errorf("unknown STORAGE_BACKEND %q (local|gcs)", c.StorageBackend)
	}
	switch c.TTSEngine {
	case EngineKokoro, EnginePiper, EngineMock:
	default:
		return fmt.Errorf("unknown TTS_ENGINE %q (kokoro|piper|mock)", c.TTSEngine)
	}
	if c.TTSEngine == EngineKokoro && c.KokoroModelDir == "" && c.KokoroModel == "" {
		return fmt.Errorf("KOKORO_MODEL_DIR or KOKORO_MODEL is required when TTS_ENGINE=kokoro")
	}
	if c.TTSEngine == EnginePiper && c.PiperModel == "" {
		return fmt.Errorf("PIPER_MODEL is required when TTS_ENGINE=piper")
	}
	if c.WorkerTimeout < 0 {
		return fmt.Errorf("WORKER_TIMEOUT must be >= 0")
	}
	if c.WorkerMaxRetries < 0 {
		return fmt.Errorf("WORKER_MAX_RETRIES must be >= 0")
	}
	if c.ReconcileInterval < 0 {
		return fmt.Errorf("RECONCILE_INTERVAL must be >= 0")
	}
	if c.ShutdownTimeout < 0 {
		return fmt.Errorf("SHUTDOWN_TIMEOUT must be >= 0")
	}
	if c.KokoroThreads < 0 {
		return fmt.Errorf("KOKORO_THREADS must be >= 0")
	}
	if c.KokoroConcurrency < 0 {
		return fmt.Errorf("KOKORO_CONCURRENCY must be >= 0")
	}
	if c.KokoroSpeed < 0 || math.IsNaN(c.KokoroSpeed) || math.IsInf(c.KokoroSpeed, 0) {
		return fmt.Errorf("KOKORO_SPEED must be a non-negative finite number")
	}
	if c.MinContentLength < 0 || c.MaxContentLength < 0 || c.MaxTitleLength < 0 {
		return fmt.Errorf("content and title length limits must be >= 0")
	}
	if c.MinContentLength > 0 && c.MaxContentLength > 0 && c.MinContentLength > c.MaxContentLength {
		return fmt.Errorf("MIN_CONTENT_LENGTH (%d) must be <= MAX_CONTENT_LENGTH (%d)", c.MinContentLength, c.MaxContentLength)
	}
	return nil
}

// Validate checks required production settings for the control-plane server.
func (c *Config) Validate() error {
	if c.AgentAPIKey == "" {
		return fmt.Errorf("AGENT_API_KEY is required")
	}
	if c.AdminAPIKey != "" && c.AdminAPIKey == c.AgentAPIKey {
		return fmt.Errorf("ADMIN_API_KEY must differ from AGENT_API_KEY")
	}
	if !c.DisableDefaultFeed && (c.FeedUsername == "" || c.FeedPassword == "") {
		return fmt.Errorf("FEED_USERNAME and FEED_PASSWORD are required")
	}
	if err := validatePublicBaseURL(c.PublicBaseURL, c.isCloudBackend() && !c.AllowCloudDevDefaults); err != nil {
		return err
	}
	switch c.JobBackend {
	case BackendLocal, BackendNoop:
	case BackendCloudRun:
		if c.CloudRunJob == "" || c.GCPProject == "" {
			return fmt.Errorf("CLOUD_RUN_JOB_NAME and GCP_PROJECT are required when JOB_BACKEND=cloudrun")
		}
	default:
		return fmt.Errorf("unknown JOB_BACKEND %q (local|cloudrun|noop)", c.JobBackend)
	}
	if err := c.validateBackends(); err != nil {
		return err
	}
	if c.isCloudBackend() && !c.AllowCloudDevDefaults {
		if c.JobBackend == BackendLocal {
			return fmt.Errorf("JOB_BACKEND=local is not allowed on cloud backends (set JOB_BACKEND=cloudrun|noop or PODCASTER_ALLOW_CLOUD_DEV_DEFAULTS=1)")
		}
		if c.TTSEngine == EngineMock && c.JobBackend != BackendCloudRun {
			return fmt.Errorf("TTS_ENGINE=mock is not allowed on cloud backends unless JOB_BACKEND=cloudrun (set TTS_ENGINE=kokoro|piper or PODCASTER_ALLOW_CLOUD_DEV_DEFAULTS=1)")
		}
	}
	return nil
}

// ValidateWorker checks required production settings for cmd/worker.
// The worker never serves HTTP routes or dispatches jobs, so API/feed secrets,
// PUBLIC_BASE_URL, and JOB_BACKEND are not required.
func (c *Config) ValidateWorker() error {
	if err := c.validateBackends(); err != nil {
		return err
	}
	if (c.StoreBackend == BackendFirestore || c.StorageBackend == BackendGCS) && !c.AllowCloudDevDefaults {
		if c.TTSEngine == EngineMock {
			return fmt.Errorf("TTS_ENGINE=mock is not allowed on cloud worker backends (set TTS_ENGINE=kokoro|piper or PODCASTER_ALLOW_CLOUD_DEV_DEFAULTS=1)")
		}
	}
	return nil
}

func (c *Config) Limits() episode.Limits {
	return episode.Limits{
		MinContentLength: c.MinContentLength,
		MaxContentLength: c.MaxContentLength,
		MaxTitleLength:   c.MaxTitleLength,
	}
}

func (c *Config) CoverURL() string {
	return c.PublicBaseURL + "/cover.png"
}

type envParser struct {
	err error
}

func (p *envParser) intVal(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		if p.err == nil {
			p.err = fmt.Errorf("invalid %s=%q: %w", key, v, err)
		}
		return fallback
	}
	return n
}

func (p *envParser) floatVal(key string, fallback float64) float64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		if p.err == nil {
			p.err = fmt.Errorf("invalid %s=%q: must be a finite number", key, v)
		}
		return fallback
	}
	return f
}

func (p *envParser) boolVal(key string, fallback bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	if v == "" {
		return fallback
	}
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		if p.err == nil {
			p.err = fmt.Errorf("invalid %s=%q: expected boolean (true/false/1/0/yes/no/on/off)", key, v)
		}
		return fallback
	}
}

func (p *envParser) duration(key string, fallback time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		if p.err == nil {
			p.err = fmt.Errorf("invalid %s=%q: %w", key, v, err)
		}
		return fallback
	}
	return d
}

func env(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}

func splitCSV(v string) []string {
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func first(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
