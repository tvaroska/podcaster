package config

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestJobManifestMatchesWorkerDefaults(t *testing.T) {
	t.Setenv("STORE_BACKEND", BackendSQLite)
	t.Setenv("STORAGE_BACKEND", BackendLocal)
	t.Setenv("TTS_ENGINE", EngineMock)
	t.Setenv("WORKER_TIMEOUT", "")
	t.Setenv("WORKER_MAX_RETRIES", "")

	defaults, err := FromEnvWorker()
	if err != nil {
		t.Fatalf("FromEnvWorker defaults: %v", err)
	}
	wantRetries := strconv.Itoa(defaults.WorkerMaxRetries)
	wantTimeoutSec := strconv.Itoa(int(defaults.WorkerTimeout / time.Second))

	manifestRaw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "cloudrun-job.yaml"))
	if err != nil {
		t.Fatalf("read deploy/cloudrun-job.yaml: %v", err)
	}
	manifest := string(manifestRaw)

	// 1. YAML spec fields (maxRetries, timeoutSeconds).
	if m := regexp.MustCompile(`(?m)^\s*maxRetries:\s*(\d+)\s*$`).FindStringSubmatch(manifest); len(m) != 2 || m[1] != wantRetries {
		t.Fatalf("deploy/cloudrun-job.yaml maxRetries = %v, want %s", m, wantRetries)
	}
	if m := regexp.MustCompile(`(?m)^\s*timeoutSeconds:\s*(\d+)\s*$`).FindStringSubmatch(manifest); len(m) != 2 || m[1] != wantTimeoutSec {
		t.Fatalf("deploy/cloudrun-job.yaml timeoutSeconds = %v, want %s", m, wantTimeoutSec)
	}

	// 2. YAML container env vars (WORKER_TIMEOUT, WORKER_MAX_RETRIES).
	envBlock := func(name string) string {
		re := regexp.MustCompile(`(?m)^\s*-\s*name:\s*` + regexp.QuoteMeta(name) + `\s*\n\s*value:\s*["']?([^"'\s#]+)["']?`)
		m := re.FindStringSubmatch(manifest)
		if len(m) != 2 {
			t.Fatalf("deploy/cloudrun-job.yaml missing env %s", name)
		}
		return m[1]
	}
	if got := envBlock("WORKER_MAX_RETRIES"); got != wantRetries {
		t.Fatalf("deploy/cloudrun-job.yaml env WORKER_MAX_RETRIES=%q, want %q", got, wantRetries)
	}
	if d, perr := time.ParseDuration(envBlock("WORKER_TIMEOUT")); perr != nil || d != defaults.WorkerTimeout {
		t.Fatalf("deploy/cloudrun-job.yaml env WORKER_TIMEOUT=%q (err=%v), want %v", envBlock("WORKER_TIMEOUT"), perr, defaults.WorkerTimeout)
	}

	// 3. CLI command comments in deploy/cloudrun-job.yaml and docs/deployment.md.
	checkDeployCmd := func(label, text string) {
		t.Helper()
		rm := regexp.MustCompile(`--max-retries=(\d+)`).FindStringSubmatch(text)
		if len(rm) != 2 || rm[1] != wantRetries {
			t.Fatalf("%s --max-retries = %v, want %s", label, rm, wantRetries)
		}
		tm := regexp.MustCompile(`--task-timeout=([0-9a-zA-Z]+)`).FindStringSubmatch(text)
		if len(tm) != 2 {
			t.Fatalf("%s missing --task-timeout", label)
		}
		if d, perr := time.ParseDuration(tm[1]); perr != nil || d != defaults.WorkerTimeout {
			t.Fatalf("%s --task-timeout=%q (err=%v), want %v", label, tm[1], perr, defaults.WorkerTimeout)
		}
		evRetries := regexp.MustCompile(`WORKER_MAX_RETRIES=(\d+)`).FindStringSubmatch(text)
		if len(evRetries) != 2 || evRetries[1] != wantRetries {
			t.Fatalf("%s WORKER_MAX_RETRIES = %v, want %s", label, evRetries, wantRetries)
		}
		evTimeout := regexp.MustCompile(`WORKER_TIMEOUT=([0-9a-zA-Z]+)`).FindStringSubmatch(text)
		if len(evTimeout) != 2 {
			t.Fatalf("%s missing WORKER_TIMEOUT in deploy command", label)
		}
		if d, perr := time.ParseDuration(evTimeout[1]); perr != nil || d != defaults.WorkerTimeout {
			t.Fatalf("%s WORKER_TIMEOUT=%q (err=%v), want %v", label, evTimeout[1], perr, defaults.WorkerTimeout)
		}
	}

	checkDeployCmd("deploy/cloudrun-job.yaml", manifest)

	docRaw, err := os.ReadFile(filepath.Join("..", "..", "docs", "deployment.md"))
	if err != nil {
		t.Fatalf("read docs/deployment.md: %v", err)
	}
	doc := string(docRaw)
	idx := strings.Index(doc, "gcloud run jobs deploy podcaster-worker")
	if idx < 0 {
		t.Fatal("docs/deployment.md missing gcloud run jobs deploy podcaster-worker command")
	}
	cmdBlock := doc[idx:]
	if end := strings.Index(cmdBlock, "```"); end > 0 {
		cmdBlock = cmdBlock[:end]
	}
	checkDeployCmd("docs/deployment.md", cmdBlock)
}

func TestEnvExampleCoversConfigVars(t *testing.T) {
	cfgRaw, err := os.ReadFile("config.go")
	if err != nil {
		t.Fatalf("read config.go: %v", err)
	}
	envRaw, err := os.ReadFile(filepath.Join("..", "..", ".env.example"))
	if err != nil {
		t.Fatalf("read .env.example: %v", err)
	}
	envKeys := map[string]bool{}
	keyLineRe := regexp.MustCompile(`(?m)^#?\s*([A-Z][A-Z0-9_]+)=`)
	for _, m := range keyLineRe.FindAllStringSubmatch(string(envRaw), -1) {
		envKeys[m[1]] = true
	}

	varRe := regexp.MustCompile(`(?:os\.Getenv|env|p\.(?:intVal|floatVal|boolVal|duration))\("([A-Z][A-Z0-9_]+)"`)
	seen := map[string]bool{}
	var missing []string
	for _, m := range varRe.FindAllStringSubmatch(string(cfgRaw), -1) {
		k := m[1]
		if seen[k] {
			continue
		}
		seen[k] = true
		if !envKeys[k] {
			missing = append(missing, k)
		}
	}
	if len(seen) < 35 {
		t.Fatalf("expected >= 35 env vars parsed from config.go, got %d", len(seen))
	}
	if len(missing) > 0 {
		t.Fatalf(".env.example is missing config variables: %v", missing)
	}
}

func TestDisableDefaultFeedSkipsFeedCredRequirement(t *testing.T) {
	c := &Config{
		ListenAddr:         ":8080",
		PublicBaseURL:      "https://podcast.example.com",
		AgentAPIKey:        "secret",
		DisableDefaultFeed: true,
		StoreBackend:       BackendFirestore,
		GCPProject:         "demo",
		StorageBackend:     BackendGCS,
		GCSBucket:          "bucket",
		JobBackend:         BackendCloudRun,
		CloudRunJob:        "podcaster-worker",
		TTSEngine:          EngineMock,
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("expected Validate to allow empty FEED_* when DisableDefaultFeed=true, got: %v", err)
	}

	t.Setenv("DISABLE_DEFAULT_FEED", "true")
	t.Setenv("AGENT_API_KEY", "explicit-key")
	t.Setenv("FEED_USERNAME", "")
	t.Setenv("FEED_PASSWORD", "")
	t.Setenv("FEED_TOKEN", "")
	t.Setenv("STORE_BACKEND", BackendSQLite)
	t.Setenv("STORAGE_BACKEND", BackendLocal)
	t.Setenv("JOB_BACKEND", BackendLocal)
	t.Setenv("TTS_ENGINE", EngineMock)
	loaded, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv with DISABLE_DEFAULT_FEED=true: %v", err)
	}
	if !loaded.DisableDefaultFeed || loaded.DevDefaults || loaded.FeedUsername != "" || loaded.FeedPassword != "" {
		t.Fatalf("unexpected loaded config with DISABLE_DEFAULT_FEED=true: %+v", loaded)
	}
}
