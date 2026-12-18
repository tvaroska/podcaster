package config

import (
	"testing"
	"time"
)

func TestFromEnvDevDefaults(t *testing.T) {
	t.Setenv("AGENT_API_KEY", "")
	t.Setenv("FEED_USERNAME", "")
	t.Setenv("FEED_PASSWORD", "")
	t.Setenv("STORE_BACKEND", "sqlite")
	t.Setenv("STORAGE_BACKEND", "local")
	t.Setenv("JOB_BACKEND", "local")
	t.Setenv("TTS_ENGINE", "mock")
	t.Setenv("PODCASTER_DEV", "1")

	c, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if !c.DevDefaults {
		t.Fatal("expected dev defaults")
	}
	if c.AgentAPIKey != "dev-agent-key" {
		t.Fatalf("api key: %q", c.AgentAPIKey)
	}
	if c.FeedUsername != "podcast" || c.FeedPassword != "podcast" {
		t.Fatalf("feed creds: %s/%s", c.FeedUsername, c.FeedPassword)
	}
}

func TestPortOverridesListenAddr(t *testing.T) {
	t.Setenv("AGENT_API_KEY", "k")
	t.Setenv("FEED_USERNAME", "u")
	t.Setenv("FEED_PASSWORD", "p")
	t.Setenv("STORE_BACKEND", "sqlite")
	t.Setenv("STORAGE_BACKEND", "local")
	t.Setenv("JOB_BACKEND", "local")
	t.Setenv("TTS_ENGINE", "mock")
	t.Setenv("PORT", "9090")
	t.Setenv("LISTEN_ADDR", "")

	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.ListenAddr != ":9090" {
		t.Fatalf("listen %q", c.ListenAddr)
	}
}

func TestValidateProduction(t *testing.T) {
	c := &Config{
		ListenAddr:     ":8080",
		PublicBaseURL:  "https://podcast.example.com",
		AgentAPIKey:    "secret",
		FeedUsername:   "u",
		FeedPassword:   "p",
		StoreBackend:   BackendFirestore,
		StorageBackend: BackendGCS,
		JobBackend:     BackendCloudRun,
		TTSEngine:      EnginePiper,
	}
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for missing GCP fields")
	}
	c.GCPProject = "demo"
	c.GCSBucket = "bucket"
	c.CloudRunJob = "tts-worker"
	c.PiperModel = "/models/en.onnx"
	if err := c.Validate(); err != nil {
		t.Fatalf("unexpected: %v", err)
	}

	c.TTSEngine = EngineKokoro
	c.KokoroModelDir = ""
	c.KokoroModel = ""
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for missing Kokoro model dir/path")
	}
	c.KokoroModelDir = "/opt/kokoro/kokoro-multi-lang-v1_0"
	if err := c.Validate(); err != nil {
		t.Fatalf("unexpected kokoro validate error: %v", err)
	}

	// Control plane on cloudrun delegates synthesis to Cloud Run Jobs, so TTS_ENGINE=mock is valid.
	c.TTSEngine = EngineMock
	if err := c.Validate(); err != nil {
		t.Fatalf("expected cloudrun server with mock tts to validate, got: %v", err)
	}

	// Cloud backends reject loopback PUBLIC_BASE_URL unless opted in.
	for _, loopback := range []string{"http://localhost:8080", "http://127.0.0.1:8080", "http://127.0.0.2:8080", "http://[::1]:8080"} {
		c.PublicBaseURL = loopback
		if err := c.Validate(); err == nil {
			t.Fatalf("expected error for loopback PUBLIC_BASE_URL %q on cloud backends", loopback)
		}
	}
	c.PublicBaseURL = "https://podcast.example.com"

	// Cloud backends reject JOB_BACKEND=local and mock TTS on non-cloudrun jobs unless opted in.
	c.JobBackend = BackendLocal
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for JOB_BACKEND=local on Firestore+GCS")
	}
	c.JobBackend = BackendNoop
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for TTS_ENGINE=mock with JOB_BACKEND=noop on Firestore+GCS")
	}

	// Worker validation rejects TTS_ENGINE=mock on cloud backends but allows JOB_BACKEND=local + Kokoro without PUBLIC_BASE_URL override.
	workerCfg := &Config{
		ListenAddr:     ":8080",
		PublicBaseURL:  "http://localhost:8080",
		AgentAPIKey:    "secret",
		FeedUsername:   "u",
		FeedPassword:   "p",
		StoreBackend:   BackendFirestore,
		StorageBackend: BackendGCS,
		JobBackend:     BackendLocal,
		GCPProject:     "demo",
		GCSBucket:      "bucket",
		TTSEngine:      EngineMock,
	}
	if err := workerCfg.ValidateWorker(); err == nil {
		t.Fatal("expected ValidateWorker error for mock TTS on cloud backends")
	}
	workerCfg.TTSEngine = EngineKokoro
	workerCfg.KokoroModelDir = "/opt/kokoro/kokoro-multi-lang-v1_0"
	if err := workerCfg.ValidateWorker(); err != nil {
		t.Fatalf("expected ValidateWorker to accept cloud Kokoro worker, got: %v", err)
	}

	// Explicit opt-in allows cloud local/mock/localhost for emulation or testing.
	c.JobBackend = BackendLocal
	c.PublicBaseURL = "http://localhost:8080"
	c.AllowCloudDevDefaults = true
	if err := c.Validate(); err != nil {
		t.Fatalf("expected AllowCloudDevDefaults to permit cloud dev config, got: %v", err)
	}
}

func TestKokoroConcurrencyEnv(t *testing.T) {
	t.Setenv("AGENT_API_KEY", "k")
	t.Setenv("FEED_USERNAME", "u")
	t.Setenv("FEED_PASSWORD", "p")
	t.Setenv("STORE_BACKEND", "sqlite")
	t.Setenv("STORAGE_BACKEND", "local")
	t.Setenv("JOB_BACKEND", "local")
	t.Setenv("TTS_ENGINE", "mock")
	t.Setenv("KOKORO_CONCURRENCY", "")

	c, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if c.KokoroConcurrency != 1 {
		t.Fatalf("expected default KokoroConcurrency=1, got %d", c.KokoroConcurrency)
	}

	t.Setenv("KOKORO_CONCURRENCY", "4")
	c2, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv with KOKORO_CONCURRENCY=4: %v", err)
	}
	if c2.KokoroConcurrency != 4 {
		t.Fatalf("expected KokoroConcurrency=4, got %d", c2.KokoroConcurrency)
	}
}

func TestCloudRunJobNameEnv(t *testing.T) {
	t.Setenv("AGENT_API_KEY", "k")
	t.Setenv("FEED_USERNAME", "u")
	t.Setenv("FEED_PASSWORD", "p")
	t.Setenv("PUBLIC_BASE_URL", "https://podcast.example.com")
	t.Setenv("STORE_BACKEND", "firestore")
	t.Setenv("STORAGE_BACKEND", "gcs")
	t.Setenv("JOB_BACKEND", "cloudrun")
	t.Setenv("TTS_ENGINE", "mock")
	t.Setenv("GCP_PROJECT", "demo")
	t.Setenv("GCS_BUCKET", "bucket")
	t.Setenv("CLOUD_RUN_JOB", "") // reserved on Cloud Run; must not be required
	t.Setenv("CLOUD_RUN_JOB_NAME", "podcaster-worker")
	t.Setenv("CLOUD_RUN_REGION", "us-central1")

	c, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if c.CloudRunJob != "podcaster-worker" {
		t.Fatalf("CloudRunJob=%q", c.CloudRunJob)
	}
}

func TestVoiceAllowlistParsing(t *testing.T) {
	t.Setenv("AGENT_API_KEY", "k")
	t.Setenv("FEED_USERNAME", "u")
	t.Setenv("FEED_PASSWORD", "p")
	t.Setenv("STORE_BACKEND", "sqlite")
	t.Setenv("STORAGE_BACKEND", "local")
	t.Setenv("JOB_BACKEND", "local")
	t.Setenv("TTS_ENGINE", "mock")
	t.Setenv("VOICE_ALLOWLIST", " en_US-lessac-medium , , en_GB-alba-medium ")

	c, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if len(c.VoiceAllow) != 2 || c.VoiceAllow[0] != "en_US-lessac-medium" || c.VoiceAllow[1] != "en_GB-alba-medium" {
		t.Fatalf("unexpected VoiceAllow: %#v", c.VoiceAllow)
	}
}

func TestPartialLocalEnvPopulatesFeedCreds(t *testing.T) {
	t.Setenv("AGENT_API_KEY", "custom-key")
	t.Setenv("FEED_USERNAME", "")
	t.Setenv("FEED_PASSWORD", "")
	t.Setenv("FEED_TOKEN", "")
	t.Setenv("STORE_BACKEND", "sqlite")
	t.Setenv("STORAGE_BACKEND", "local")
	t.Setenv("JOB_BACKEND", "local")
	t.Setenv("TTS_ENGINE", "mock")
	t.Setenv("PODCASTER_DEV", "")

	c, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if c.AgentAPIKey != "custom-key" {
		t.Fatalf("expected custom api key, got %q", c.AgentAPIKey)
	}
	if c.FeedUsername != "podcast" || c.FeedPassword != "podcast" || c.FeedToken != "dev-feed-token" {
		t.Fatalf("expected default feed creds, got %q/%q/%q", c.FeedUsername, c.FeedPassword, c.FeedToken)
	}
	if !c.DevDefaults {
		t.Fatal("expected DevDefaults=true when feed creds were defaulted")
	}
}

func TestPartialLocalEnvDoesNotInjectPublicFeedTokenWhenPasswordIsSet(t *testing.T) {
	t.Setenv("AGENT_API_KEY", "custom-key")
	t.Setenv("FEED_USERNAME", "custom-user")
	t.Setenv("FEED_PASSWORD", "custom-secret")
	t.Setenv("FEED_TOKEN", "")
	t.Setenv("STORE_BACKEND", "sqlite")
	t.Setenv("STORAGE_BACKEND", "local")
	t.Setenv("JOB_BACKEND", "local")
	t.Setenv("TTS_ENGINE", "mock")
	t.Setenv("PODCASTER_DEV", "")

	c, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if c.FeedToken != "" {
		t.Fatalf("expected empty FeedToken when password is explicitly set, got %q", c.FeedToken)
	}
	if c.DevDefaults {
		t.Fatal("expected DevDefaults=false when credentials are explicitly set")
	}
}

func TestPodcasterDevDoesNotPopulateCloudBackend(t *testing.T) {
	cases := []struct {
		name    string
		store   string
		storage string
		job     string
	}{
		{name: "firestore store", store: BackendFirestore, storage: BackendLocal, job: BackendLocal},
		{name: "gcs storage", store: BackendSQLite, storage: BackendGCS, job: BackendLocal},
		{name: "cloudrun job", store: BackendSQLite, storage: BackendLocal, job: BackendCloudRun},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENT_API_KEY", "")
			t.Setenv("FEED_USERNAME", "")
			t.Setenv("FEED_PASSWORD", "")
			t.Setenv("FEED_TOKEN", "")
			t.Setenv("STORE_BACKEND", tc.store)
			t.Setenv("STORAGE_BACKEND", tc.storage)
			t.Setenv("JOB_BACKEND", tc.job)
			t.Setenv("GCP_PROJECT", "demo")
			t.Setenv("GCS_BUCKET", "bucket")
			t.Setenv("CLOUD_RUN_JOB_NAME", "worker")
			t.Setenv("PODCASTER_DEV", "1")

			if _, err := FromEnv(); err == nil {
				t.Fatalf("expected error when PODCASTER_DEV=1 with %s and missing credentials", tc.name)
			}
		})
	}
}

func TestAdminAndAgentAPIKeyTrimming(t *testing.T) {
	t.Setenv("AGENT_API_KEY", "  agent-key  ")
	t.Setenv("ADMIN_API_KEY", "")
	t.Setenv("FEED_USERNAME", "u")
	t.Setenv("FEED_PASSWORD", "p")
	t.Setenv("STORE_BACKEND", "sqlite")
	t.Setenv("STORAGE_BACKEND", "local")
	t.Setenv("JOB_BACKEND", "local")
	t.Setenv("TTS_ENGINE", "mock")

	c, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if c.AdminAPIKey != "" {
		t.Fatalf("expected empty AdminAPIKey, got %q", c.AdminAPIKey)
	}
	if c.AgentAPIKey != "agent-key" {
		t.Fatalf("expected trimmed AgentAPIKey, got %q", c.AgentAPIKey)
	}

	t.Setenv("ADMIN_API_KEY", "  super-admin-key  ")
	c2, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv with ADMIN_API_KEY: %v", err)
	}
	if c2.AdminAPIKey != "super-admin-key" {
		t.Fatalf("expected trimmed AdminAPIKey, got %q", c2.AdminAPIKey)
	}
}

func TestFromEnvRejectsMalformedValues(t *testing.T) {
	cases := []struct {
		key string
		val string
	}{
		{"WORKER_TIMEOUT", "not-a-duration"},
		{"RECONCILE_INTERVAL", "bad"},
		{"KOKORO_THREADS", "two"},
		{"KOKORO_SPEED", "fast"},
		{"KOKORO_SPEED", "NaN"},
		{"PODCAST_EXPLICIT", "maybe"},
		{"PODCASTER_DEV", "sometimes"},
		{"WORKER_MAX_RETRIES", "nope"},
	}
	for _, tc := range cases {
		t.Run(tc.key+"="+tc.val, func(t *testing.T) {
			t.Setenv("AGENT_API_KEY", "k")
			t.Setenv("FEED_USERNAME", "u")
			t.Setenv("FEED_PASSWORD", "p")
			t.Setenv("STORE_BACKEND", "sqlite")
			t.Setenv("STORAGE_BACKEND", "local")
			t.Setenv("JOB_BACKEND", "local")
			t.Setenv("TTS_ENGINE", "mock")
			t.Setenv(tc.key, tc.val)

			if _, err := FromEnv(); err == nil {
				t.Fatalf("expected error for malformed %s=%q", tc.key, tc.val)
			}
		})
	}
}

func TestTTSPhoneticsFileEnv(t *testing.T) {
	t.Setenv("AGENT_API_KEY", "k")
	t.Setenv("FEED_USERNAME", "u")
	t.Setenv("FEED_PASSWORD", "p")
	t.Setenv("STORE_BACKEND", "sqlite")
	t.Setenv("STORAGE_BACKEND", "local")
	t.Setenv("JOB_BACKEND", "local")
	t.Setenv("TTS_ENGINE", "mock")
	t.Setenv("TTS_PHONETICS_FILE", "  /etc/podcaster/phonetics.json  ")

	c, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if c.TTSPhoneticsFile != "/etc/podcaster/phonetics.json" {
		t.Fatalf("TTSPhoneticsFile=%q, want /etc/podcaster/phonetics.json", c.TTSPhoneticsFile)
	}
}

func TestValidateWorkerRejectsMockOnAnyCloudBackend(t *testing.T) {
	// Worker succeeds without API/feed secrets, PUBLIC_BASE_URL, or JOB_BACKEND.
	t.Setenv("AGENT_API_KEY", "")
	t.Setenv("ADMIN_API_KEY", "")
	t.Setenv("FEED_USERNAME", "")
	t.Setenv("FEED_PASSWORD", "")
	t.Setenv("FEED_TOKEN", "")
	t.Setenv("PUBLIC_BASE_URL", "")
	t.Setenv("STORE_BACKEND", "firestore")
	t.Setenv("STORAGE_BACKEND", "gcs")
	t.Setenv("JOB_BACKEND", "local")
	t.Setenv("GCP_PROJECT", "demo")
	t.Setenv("GCS_BUCKET", "bucket")
	t.Setenv("TTS_ENGINE", "kokoro")
	t.Setenv("KOKORO_MODEL_DIR", "/opt/kokoro/model")
	t.Setenv("PODCASTER_ALLOW_CLOUD_DEV_DEFAULTS", "")

	cfg, err := FromEnvWorker()
	if err != nil {
		t.Fatalf("FromEnvWorker secret-free cloud worker failed: %v", err)
	}
	if cfg.AgentAPIKey != "" || cfg.FeedPassword != "" {
		t.Fatalf("expected secret-free worker config, got api=%q feed=%q", cfg.AgentAPIKey, cfg.FeedPassword)
	}

	// Reject TTS_ENGINE=mock on EVERY cloud backend combination (Firestore-only, GCS-only, both).
	cloudCases := []struct {
		name    string
		store   string
		storage string
	}{
		{name: "firestore+local", store: BackendFirestore, storage: BackendLocal},
		{name: "sqlite+gcs", store: BackendSQLite, storage: BackendGCS},
		{name: "firestore+gcs", store: BackendFirestore, storage: BackendGCS},
	}
	for _, tc := range cloudCases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Config{
				StoreBackend:   tc.store,
				SQLitePath:     "data/test.db",
				GCPProject:     "demo",
				StorageBackend: tc.storage,
				LocalDataDir:   "data",
				GCSBucket:      "bucket",
				TTSEngine:      EngineMock,
			}
			if err := c.ValidateWorker(); err == nil {
				t.Fatalf("expected ValidateWorker error for mock TTS on %s", tc.name)
			}
			c.AllowCloudDevDefaults = true
			if err := c.ValidateWorker(); err != nil {
				t.Fatalf("expected ValidateWorker opt-in success on %s, got %v", tc.name, err)
			}

			t.Setenv("STORE_BACKEND", tc.store)
			t.Setenv("STORAGE_BACKEND", tc.storage)
			t.Setenv("GCP_PROJECT", "demo")
			t.Setenv("GCS_BUCKET", "bucket")
			t.Setenv("TTS_ENGINE", "mock")
			t.Setenv("PODCASTER_ALLOW_CLOUD_DEV_DEFAULTS", "")
			if _, err := FromEnvWorker(); err == nil {
				t.Fatalf("expected FromEnvWorker error for mock TTS on %s", tc.name)
			}
			t.Setenv("PODCASTER_ALLOW_CLOUD_DEV_DEFAULTS", "1")
			if _, err := FromEnvWorker(); err != nil {
				t.Fatalf("expected FromEnvWorker opt-in success on %s, got %v", tc.name, err)
			}
		})
	}
}

func TestValidateRejectsInvalidBaseURLAndBounds(t *testing.T) {
	base := func() *Config {
		return &Config{
			PublicBaseURL:    "https://podcast.example.com",
			AgentAPIKey:      "agent-secret",
			FeedUsername:     "u",
			FeedPassword:     "p",
			StoreBackend:     BackendSQLite,
			SQLitePath:       "data/p.db",
			StorageBackend:   BackendLocal,
			LocalDataDir:     "data",
			JobBackend:       BackendLocal,
			TTSEngine:        EngineMock,
			WorkerTimeout:    5 * time.Minute,
			KokoroSpeed:      0.95,
			MinContentLength: 10,
			MaxContentLength: 1000,
			MaxTitleLength:   200,
		}
	}

	for _, badURL := range []string{"", "ftp://example.com", "example.com", "https://", "http://0.0.0.0:8080", "http://[::]:8080", "https://u:p@example.com"} {
		c := base()
		c.PublicBaseURL = badURL
		if err := c.Validate(); err == nil {
			t.Fatalf("expected error for invalid PublicBaseURL %q", badURL)
		}
	}

	c := base()
	c.AdminAPIKey = c.AgentAPIKey
	if err := c.Validate(); err == nil {
		t.Fatal("expected error when ADMIN_API_KEY == AGENT_API_KEY")
	}

	c = base()
	c.WorkerTimeout = -time.Second
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for negative WorkerTimeout")
	}

	c = base()
	c.WorkerMaxRetries = -1
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for negative WorkerMaxRetries")
	}

	c = base()
	c.ReconcileInterval = -time.Second
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for negative ReconcileInterval")
	}

	c = base()
	c.ShutdownTimeout = -time.Second
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for negative ShutdownTimeout")
	}

	c = base()
	c.KokoroSpeed = -0.5
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for negative KokoroSpeed")
	}

	c = base()
	c.MinContentLength = 500
	c.MaxContentLength = 100
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for inverted content limits")
	}

	// Env zero values for positive-only knobs are rejected.
	for _, key := range []string{"KOKORO_SPEED", "KOKORO_THREADS", "KOKORO_CONCURRENCY", "MIN_CONTENT_LENGTH", "MAX_CONTENT_LENGTH", "MAX_TITLE_LENGTH"} {
		t.Run("zero_"+key, func(t *testing.T) {
			t.Setenv("AGENT_API_KEY", "k")
			t.Setenv("FEED_USERNAME", "u")
			t.Setenv("FEED_PASSWORD", "p")
			t.Setenv("STORE_BACKEND", "sqlite")
			t.Setenv("STORAGE_BACKEND", "local")
			t.Setenv("JOB_BACKEND", "local")
			t.Setenv("TTS_ENGINE", "mock")
			t.Setenv(key, "0")
			if _, err := FromEnv(); err == nil {
				t.Fatalf("expected error for %s=0", key)
			}
		})
	}
}
