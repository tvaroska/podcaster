# Roadmap (`podcaster`)

Architecture & specs: [`architecture.md`](architecture.md) · [`api.md`](api.md) · [`spec.md`](spec.md) · [`../CRITICAL.md`](../CRITICAL.md) · [`../DECISIONS.md`](../DECISIONS.md). There is no `TODO.md`.

## Where we are

`v0.4.0` is live at `https://boris.tvaroska.sk` (GKE `podcaster` + Cloud Run Job `podcaster-worker`), serving multi-show Kokoro-82M audio podcasts with curated ML/AI & silicon TTS phonetics + `TTS_PHONETICS_FILE` overlay, sample-accurate `[CHAPTER: <Title>]` WAV-frame timestamps, stateless MCP `2026-07-28` (`server/discover`, `SEP-2663` async synthesis Tasks, `podcast://` Resources), and full CI parity (`go test -race ./...`, Firestore emulator `Store` Port conformance, Kokoro/MCP container E2E, Trivy `os,library`, and SQLite migration tests).

## Milestones at a glance

| # | Milestone | Done when | Target |
| :--- | :--- | :--- | :--- |
| **M1** | `v0.2.0` — ML/AI, Quantization & Systems Pronunciation Lexicon | Curated technical phonetics lexicon, ampersand/brand normalization, plural/possessive boundary-safe matching within Kokoro's 510-phoneme budget, optional `TTS_PHONETICS_FILE` overlay, and table tests in `internal/tts/preprocess_test.go` pass `go test ./...`. | Shipped in `v0.4.0` |
| **M2** | `v0.3.0` — Sample-Accurate Chapter Anchors & MCP `2026-07-28` Upgrade | Inline `[CHAPTER: <Title>]` WAV-sample timestamp resolution in `cmd/worker` and stateless MCP `2026-07-28` (`SEP-2663` Tasks + episode/chapter URI resources) in `internal/mcp` pass `go test ./...` and `go vet ./...`. | Shipped in `v0.4.0` |
| **M3** | `v0.4.0` — CI Parity, Firestore/GCS E2E & Migration Tests | `go test -race ./...`, worker Trivy `os,library`, SQLite `ensureColumn` upgrade tests, Firestore-emulator Port-conformance tests, and container-to-container ingest → worker → RSS E2E pass in `deploy/cloudbuild.yaml`. | Shipped in `v0.4.0` |

## Unscheduled backlog

- None currently scheduled.

## Shipped

- **`v0.1.0`** — Multi-show pure-Go Kokoro-82M TTS platform, 3-tier API keys, SQLite/Firestore parity, Cloud Run Jobs reconciliation, RSS chapters, MCP server, and hygiene/gofmt CI gate — [archive](archive/roadmap-history.md#v010-multi-show-kokoro-tts-platform-and-mcp-server)
- **Completed (2026-11-29):** Milestone 1 — `v0.2.0`: ML/AI, Quantization & Systems Pronunciation Lexicon (`internal/tts/preprocess.go`); Milestone 2 — `v0.3.0`: Sample-Accurate Chapter Anchors & MCP `2026-07-28` Upgrade; Milestone 3 — `v0.4.0`: CI Parity, Firestore/GCS E2E & Migration Tests — [archive](archive/roadmap-history.md#completed-2026-11-29)

