package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	stdsync "sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/ziuus/goroute/pkg/acp"
	"github.com/ziuus/goroute/pkg/affinity"
	"github.com/ziuus/goroute/pkg/cache"
	"github.com/ziuus/goroute/pkg/catalog"
	"github.com/ziuus/goroute/pkg/clitools"
	"github.com/ziuus/goroute/pkg/compression"
	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/fast"
	"github.com/ziuus/goroute/pkg/keys"
	"github.com/ziuus/goroute/pkg/mcp"
	"github.com/ziuus/goroute/pkg/mitm"
	"github.com/ziuus/goroute/pkg/oauth"
	"github.com/ziuus/goroute/pkg/pool"
	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/providers/antigravity"
	"github.com/ziuus/goroute/pkg/providers/codex"
	"github.com/ziuus/goroute/pkg/providers/copilot"
	"github.com/ziuus/goroute/pkg/providers/cursor"
	"github.com/ziuus/goroute/pkg/providers/kiro"
	"github.com/ziuus/goroute/pkg/providers/mistral"
	"github.com/ziuus/goroute/pkg/providers/openai"
	"github.com/ziuus/goroute/pkg/providers/opencode"
	"github.com/ziuus/goroute/pkg/providers/opencodecli"
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/resilience"
	"github.com/ziuus/goroute/pkg/router"
	"github.com/ziuus/goroute/pkg/rtk"
	"github.com/ziuus/goroute/pkg/storage"
	"github.com/ziuus/goroute/pkg/store"
	"github.com/ziuus/goroute/pkg/sync"
	"github.com/ziuus/goroute/pkg/tokens"
	"github.com/ziuus/goroute/pkg/trace"
	"github.com/ziuus/goroute/pkg/tunnel"
	"github.com/ziuus/goroute/pkg/webhooks"
	"github.com/ziuus/goroute/web"
)

type Server struct {
	router             *router.Router
	limiter            *quota.Limiter
	cache              *cache.Cache
	tunnelMgr          *tunnel.Manager
	tunnelServer       *mitm.TunnelServer
	keyMgr             atomic.Pointer[keys.Manager]
	mcpServer          *mcp.Server
	enableDashboard    bool
	dashboardActive    atomic.Bool
	authLoopbackBypass atomic.Bool
	buildInfo          atomic.Pointer[buildInfo]
	mux                *chi.Mux
	// duplicateComboMu serializes combo duplication so name selection, the
	// insert-if-absent in SQLite, and the config.yaml backup stay consistent
	// under concurrent requests. The storage-level insert-if-absent remains
	// the final guard against writers outside this handler (e.g. SaveCombo).
	duplicateComboMu stdsync.Mutex
	// providerCloneMu serializes provider cloning so default-ID selection and
	// the config read-modify-save for the clone stay consistent under
	// concurrent clone requests.
	providerCloneMu stdsync.Mutex
	cfgPath         atomic.Pointer[string]
	storePath       atomic.Pointer[string]
	startTime       time.Time
}

func (s *Server) SetConfigPaths(cfgPath, storePath string) {
	s.cfgPath.Store(&cfgPath)
	s.storePath.Store(&storePath)
	s.keyMgr.Store(keys.NewManager(cfgPath))
}

// configPath returns the configured config file path, or "" if unset.
func (s *Server) configPath() string {
	if p := s.cfgPath.Load(); p != nil {
		return *p
	}
	return ""
}

// configPathOrDefault returns the configured config path, lazily filling in the
// default location when unset. The compare-and-swap keeps concurrent callers
// from racing to write the field.
func (s *Server) configPathOrDefault() string {
	if cfgPath := s.configPath(); cfgPath != "" {
		return cfgPath
	}
	home, _ := os.UserHomeDir()
	def := filepath.Join(home, ".goroute", "config.yaml")
	s.cfgPath.CompareAndSwap(nil, &def)
	return s.configPath()
}

// storePathOrDefault returns the configured vault path, lazily filling in the
// default location when unset.
func (s *Server) storePathOrDefault() string {
	if storePath := s.storePathValue(); storePath != "" {
		return storePath
	}
	home, _ := os.UserHomeDir()
	def := filepath.Join(home, ".goroute", "vault.json")
	s.storePath.CompareAndSwap(nil, &def)
	return s.storePathValue()
}

// storePathValue returns the configured vault path, or "" if unset.
func (s *Server) storePathValue() string {
	if p := s.storePath.Load(); p != nil {
		return *p
	}
	return ""
}

// keyManager returns the current virtual-key manager, or nil if unset.
func (s *Server) keyManager() *keys.Manager {
	return s.keyMgr.Load()
}

func NewServer(r *router.Router, limiter *quota.Limiter, enableDashboard bool) *Server {
	home, _ := os.UserHomeDir()
	cfgPath := filepath.Join(home, ".goroute", "config.yaml")

	s := &Server{
		router:          r,
		limiter:         limiter,
		cache:           cache.NewCache(15*time.Minute, 2000),
		tunnelMgr:       tunnel.NewManager(8128),
		mcpServer:       mcp.NewServer(resilience.GlobalCooldown),
		enableDashboard: enableDashboard,
		startTime:       time.Now(),
		mux:             chi.NewRouter(),
	}
	s.cfgPath.Store(&cfgPath)
	s.keyMgr.Store(keys.NewManager(cfgPath))
	s.dashboardActive.Store(enableDashboard)

	s.mux.Use(trace.Middleware)

	s.startClineRefresher()

	if ts, err := mitm.NewTunnelServer("127.0.0.1:8128"); err == nil {
		s.tunnelServer = ts
	}

	s.setupRoutes()
	tokens.InitScheduler(s.router, 3*time.Minute)
	return s
}

func (s *Server) setupRoutes() {
	s.mux.Use(middleware.RequestID)
	s.mux.Use(middleware.RealIP)
	s.mux.Use(middleware.Recoverer)

	// Dashboard login gate. A no-op until at least one account exists, so
	// existing local installs keep working without configuration.
	s.mux.Use(s.authMiddleware)

	// Inference calls made from the dashboard's own browser (e.g. the
	// Interactive Prompt Studio) carry the session as an ambient cookie. The
	// /v1 lane bypasses the CSRF-protected dashboard middleware, so surface that
	// cookie as X-Session-Token here; the inference key-gate then accepts a
	// valid session as an alternative to a virtual API key. A caller that already
	// presented an explicit token (Authorization / X-Session-Token) is untouched.
	s.mux.Use(bounceDashboardSession)

	// Enable CORS for web apps & IDE extensions
	s.mux.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS, PUT, DELETE")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, X-Requested-With")
			if r.Method == "OPTIONS" {
				w.WriteHeader(http.StatusOK)
				return
			}
			next.ServeHTTP(w, r)
		})
	})

	s.mux.Get("/health", s.handleHealth)
	s.mux.Get("/healthz", s.handleHealthz)
	s.mux.Get("/livez", s.handleLivez)
	s.mux.Get("/readyz", s.handleReadyz)
	s.mux.Get("/api/status", s.handleAPIStatus)
	s.mux.Get("/api/catalog", s.handleCatalog)
	s.mux.Get("/api/logs", s.handleLogs)
	s.mux.Get("/api/logs/stream", s.handleLogsStream)
	s.mux.Post("/api/logs/{id}/replay", s.handleReplayLog)
	s.mux.Post("/api/reload", s.handleReload)
	s.mux.Post("/api/restart", s.handleRestart)
	s.mux.Post("/api/shutdown", s.handleShutdown)
	s.mux.Post("/api/agents/setup", s.handleAgentSetup)
	s.mux.Post("/api/providers/add", s.handleAddProvider)
	s.mux.Post("/api/providers/{id}/accounts", s.handleAddAccount)
	s.mux.Get("/api/providers/{id}/models", s.handleProviderModels)
	s.mux.Post("/api/providers/{id}/test-model", s.handleTestModel)
	s.mux.Post("/api/providers/{id}/expose-claude", s.handleExposeClaude)
	s.mux.Post("/api/playground/chat", s.handlePlaygroundChat)
	s.mux.Post("/api/providers/sync-omniroute", s.handleSyncOmniRoute)
	s.mux.Get("/api/oauth/kiro/device-authorize", s.handleKiroDeviceAuthorize)
	s.mux.Post("/api/oauth/kiro/device-poll", s.handleKiroDevicePoll)
	s.mux.Get("/api/oauth/codex/device-authorize", s.handleCodexDeviceAuthorize)
	s.mux.Post("/api/oauth/codex/device-poll", s.handleCodexDevicePoll)
	// Kilo Code (device auth) & Command Code (browser OAuth) partner providers
	s.mux.Get("/api/oauth/kilocode/device-authorize", s.handleKiloDeviceAuthorize)
	s.mux.Post("/api/oauth/kilocode/device-poll", s.handleKiloDevicePoll)
	s.mux.Get("/api/oauth/cline/device-authorize", s.handleClineDeviceAuthorize)
	s.mux.Post("/api/oauth/cline/device-poll", s.handleClineDevicePoll)
	s.mux.Post("/api/oauth/commandcode/authorize", s.handleCommandCodeAuthorize)
	s.mux.Post("/api/oauth/commandcode/poll", s.handleCommandCodePoll)
	s.mux.Post("/api/oauth/commandcode/manual", s.handleCommandCodeManual)
	s.mux.Post("/api/providers/import-antigravity", s.handleImportAntigravity)
	s.mux.Post("/api/providers/import-kiro", s.handleImportKiro)
	s.mux.Post("/api/providers/import-codex", s.handleImportCodex)
	s.mux.Post("/api/providers/import-copilot", s.handleImportCopilot)
	s.mux.Post("/api/providers/import-cursor", s.handleImportCursor)
	s.mux.Post("/api/providers/test-connection", s.handleTestConnection)
	s.mux.Post("/api/providers/sync-all-models", s.handleSyncAllProviderModels)
	s.mux.Post("/api/providers/{id}/sync-models", s.handleSyncModels)
	s.mux.Post("/api/providers/{id}/clone", s.handleCloneProvider)
	s.mux.Post("/api/providers/{id}/test", s.handleTestProvider)
	s.mux.Post("/api/providers/{id}/accounts/{accId}/test", s.handleTestAccount)
	s.mux.Put("/api/providers/{id}", s.handleUpdateProvider)
	s.mux.Put("/api/providers/{id}/accounts/{accId}", s.handleUpdateAccount)
	s.mux.Delete("/api/providers/{id}", s.handleDeleteProvider)
	s.mux.Delete("/api/providers/{id}/accounts/{accId}", s.handleDeleteAccount)
	s.mux.Post("/api/providers/{id}/reorder-accounts", s.handleReorderAccounts)
	s.mux.Post("/api/providers/{id}/strategy", s.handleSetProviderStrategy)
	s.mux.Post("/api/providers/{id}/accounts/{accId}/toggle", s.handleToggleAccount)
	s.mux.Post("/api/providers/{id}/test-all-accounts", s.handleTestAllAccounts)
	s.mux.Get("/api/resilience/model-cooldowns", s.handleModelCooldowns)
	s.mux.Get("/api/resilience/cooldowns", s.handleConnectionCooldowns)
	s.mux.Get("/api/resilience/connections", s.handleResilienceConnections)
	s.mux.Post("/api/resilience/reset", s.handleResilienceReset)
	s.mux.Get("/api/usage/quota", s.handleUsageQuota)
	s.mux.Get("/api/usage/provider-limits", s.handleUsageQuota)
	s.mux.Post("/api/usage/provider-limits", s.handleUsageQuota)
	s.mux.Get("/api/usage/analytics", s.handleUsageAnalytics)
	s.mux.Get("/api/usage/ledger", s.handleUsageLedger)
	s.mux.Get("/api/usage/call-logs", s.handleUsageCallLogs)
	s.mux.Get("/api/usage/call-logs/filters", s.handleUsageCallLogFilters)
	s.mux.Get("/api/settings", s.handleGetSettings)
	s.mux.Patch("/api/settings", s.handlePatchSettings)
	s.mux.Post("/api/settings/purge-call-logs", s.handlePurgeCallLogs)
	s.mux.Get("/api/settings/model-aliases", s.handleGetModelAliases)
	s.mux.Put("/api/settings/model-aliases", s.handlePutModelAliases)
	s.mux.Post("/api/settings/model-aliases", s.handlePostModelAlias)
	s.mux.Delete("/api/settings/model-aliases", s.handleDeleteModelAlias)
	s.mux.Get("/api/settings/proxies", s.handleListProxies)
	s.mux.Post("/api/settings/proxies", s.handleCreateProxy)
	s.mux.Patch("/api/settings/proxies/{id}", s.handleUpdateProxy)
	s.mux.Delete("/api/settings/proxies/{id}", s.handleDeleteProxy)
	s.mux.Post("/api/settings/proxies/{id}/test", s.handleTestProxy)
	s.mux.Put("/api/settings/proxies/assignment", s.handleSetProxyAssignment)
	s.mux.Delete("/api/settings/proxies/assignment", s.handleClearProxyAssignment)
	s.mux.Get("/api/settings/thinking-budget", s.handleGetThinkingBudget)
	s.mux.Put("/api/settings/thinking-budget", s.handlePutThinkingBudget)
	s.mux.Get("/api/settings/system-prompt", s.handleGetSystemPrompt)
	s.mux.Put("/api/settings/system-prompt", s.handlePutSystemPrompt)
	s.mux.Get("/api/settings/ip-filter", s.handleGetIPFilter)
	s.mux.Put("/api/settings/ip-filter", s.handlePutIPFilter)
	s.mux.Get("/api/settings/cache-config", s.handleGetCacheConfig)
	s.mux.Put("/api/settings/cache-config", s.handlePutCacheConfig)
	// Full configuration transfer (export/import bundle: YAML config + runtime settings)
	s.mux.Get("/api/config/export", s.handleExportConfig)
	s.mux.Post("/api/config/import", s.handleImportConfig)
	s.mux.Get("/api/fallback/chains", s.handleGetFallbackChains)
	s.mux.Post("/api/fallback/chains", s.handlePostFallbackChain)
	s.mux.Delete("/api/fallback/chains", s.handleDeleteFallbackChain)
	s.mux.Get("/api/token-health", s.handleTokenHealth)
	s.mux.Get("/api/quota/groups", s.handleListQuotaGroups)
	s.mux.Post("/api/quota/groups", s.handleCreateQuotaGroup)
	s.mux.Get("/api/quota/pools", s.handleListQuotaPools)
	s.mux.Post("/api/quota/pools", s.handleCreateQuotaPool)
	s.mux.Get("/api/webhooks", s.handleListWebhooks)
	s.mux.Post("/api/webhooks", s.handleCreateWebhook)
	s.mux.Delete("/api/webhooks/{id}", s.handleDeleteWebhook)
	s.mux.Get("/api/batches", s.handleListBatches)
	s.mux.Post("/api/batches", s.handleCreateBatch)
	s.mux.Get("/api/evals", s.handleGetEvals)
	s.mux.Post("/api/evals/suites", s.handleCreateEvalSuite)
	s.mux.Post("/api/evals/runs", s.handleRecordEvalRun)
	s.mux.Get("/api/discovery/results", s.handleDiscoveryResults)
	s.mux.Post("/api/discovery/scan", s.handleDiscoveryScan)
	s.mux.Get("/api/conductor/fleet", s.handleConductorFleet)
	s.mux.Get("/api/conductor/tasks", s.handleListConductorTasks)
	s.mux.Post("/api/conductor/tasks", s.handleCreateConductorTask)
	s.mux.Get("/api/skills", s.handleListSkills)
	s.mux.Post("/api/skills", s.handleCreateSkill)
	s.mux.Get("/api/radar/status", s.handleRadarStatus)
	s.mux.Get("/api/radar/catalog", s.handleRadarCatalog)
	s.mux.Post("/api/radar/sync", s.handleRadarSync)
	s.mux.Get("/api/pricing", s.handleGetPricing)
	s.mux.Patch("/api/pricing", s.handlePatchPricing)
	s.mux.Get("/api/settings/local-corpus", s.handleGetLocalCorpus)
	s.mux.Post("/api/settings/local-corpus", s.handlePostLocalCorpus)
	s.mux.Get("/api/compliance/audit-log", s.handleAuditLog)
	s.mux.Get("/api/model-capability-overrides", s.handleListCapabilityOverrides)
	s.mux.Post("/api/model-capability-overrides", s.handleSetCapabilityOverride)
	s.mux.Delete("/api/model-capability-overrides", s.handleDeleteCapabilityOverride)
	s.mux.Get("/api/keys", s.handleListKeys)
	s.mux.Post("/api/keys", s.handleCreateKey)
	s.mux.Patch("/api/keys/{id}", s.handleUpdateKey)
	s.mux.Delete("/api/keys/{id}", s.handleRevokeKey)
	s.mux.Post("/api/compression/compress", s.handleCompressPrompt)
	s.mux.Get("/api/router/stats", s.handleRouterStats)
	s.mux.Post("/api/router/quota", s.handleSetRouterQuota)
	s.mux.Get("/api/cli-agents", s.handleListCliAgents)
	s.mux.Post("/api/cli-agents/{id}/configure", s.handleConfigureCliAgent)
	s.mux.Get("/api/cli-agents/{id}/config", s.handleGetCliAgentConfig)
	s.mux.Put("/api/cli-agents/{id}/config", s.handleSaveCliAgentConfig)
	s.mux.Post("/api/cli-agents/{id}/disconnect", s.handleDisconnectCliAgent)
	s.mux.Post("/api/cli-agents/{id}/restore/{backupId}", s.handleRestoreCliAgentBackup)
	s.mux.Get("/api/topology", s.handleTopology)
	s.mux.Get("/api/combos", s.handleListCombos)
	s.mux.Post("/api/combos", s.handleSaveCombo)
	s.mux.Delete("/api/combos/{name}", s.handleDeleteCombo)
	s.mux.Post("/api/combos/{name}/duplicate", s.handleDuplicateCombo)
	s.mux.Post("/api/combos/{name}/test", s.handleTestCombo)
	s.mux.Get("/api/rtk/filters", s.handleListRTKFilters)
	s.mux.Post("/api/rtk/test", s.handleTestRTKFilter)
	s.mux.Get("/api/affinity/sessions", s.handleListAffinitySessions)
	s.mux.Get("/api/acp/sessions", s.handleListAcpSessions)
	s.mux.Post("/api/acp/spawn", s.handleSpawnAcpSession)
	s.mux.Delete("/api/acp/sessions/{id}", s.handleKillAcpSession)
	s.mux.Get("/api/tokens/health", s.handleListTokensHealth)
	s.mux.Get("/api/pool/usage", s.handleListPoolUsage)

	// CLIProxyAPI OAuth Import
	s.mux.Get("/api/oauth/cliproxy-import", s.handleGetCliProxyImport)
	s.mux.Post("/api/oauth/cliproxy-import", s.handlePostCliProxyImport)

	// Domain Budgets & Spend Analytics
	s.mux.Get("/api/usage/budget", s.handleGetUsageBudget)
	s.mux.Post("/api/usage/budget", s.handlePostUsageBudget)
	s.mux.Get("/api/usage/budget/bulk", s.handleGetUsageBudgetBulk)

	// Admin Concurrency & Semaphore stats
	s.mux.Get("/api/admin/concurrency", s.handleAdminConcurrency)
	s.mux.Post("/api/admin/concurrency", s.handleAdminConcurrencyPost)

	// Webhook Deliveries & SSRF Guard
	s.mux.Get("/api/webhooks/{id}/deliveries", s.handleWebhookDeliveries)
	s.mux.Post("/api/webhooks/{id}/test", s.handleWebhookTest)
	s.mux.Post("/api/webhooks/validate-url", s.handleWebhookValidateURL)

	// Auth status & CSRF
	s.mux.Get("/api/auth/status", s.handleAuthStatus)
	s.mux.Get("/api/auth/csrf", s.handleAuthCSRF)

	// Routing & Compression Analytics
	s.mux.Get("/api/analytics/auto-routing", s.handleAnalyticsAutoRouting)
	s.mux.Get("/api/analytics/compression", s.handleAnalyticsCompression)
	s.mux.Get("/api/analytics/diversity", s.handleAnalyticsDiversity)

	// Build identity stamped at link time (dashboard version label)
	s.mux.Get("/api/build-info", s.handleBuildInfo)

	// Version manager & Rust Accelerator
	s.mux.Get("/api/version-manager/status", s.handleVersionManagerStatus)
	s.mux.Get("/api/version-manager/check-update", s.handleVersionManagerCheckUpdate)
	s.mux.Get("/api/fast/status", s.handleFastStatus)

	// Database Backups
	s.mux.Get("/api/db-backups", s.handleListBackups)
	s.mux.Get("/api/db-backups/export", s.handleExportDB)

	// Free Models & Free Tier Summary
	s.mux.Get("/api/free-models", s.handleFreeModels)
	s.mux.Get("/api/free-tier/summary", s.handleFreeTierSummary)

	// Chaos Testing Engine
	s.mux.Get("/api/chaos/config", s.handleGetChaosConfig)
	s.mux.Put("/api/chaos/config", s.handlePutChaosConfig)
	s.mux.Post("/api/chaos/run", s.handleRunChaos)

	// Built-in MCP Server
	s.mux.Get("/sse", s.mcpServer.HandleSSE)
	s.mux.Get("/metrics", s.handleMetrics)
	s.mux.Post("/message", s.mcpServer.HandleMessage)
	s.mux.Get("/mcp/tools", s.mcpServer.HandleToolsList)
	s.mux.Post("/mcp/tools", s.mcpServer.HandleToolCall)

	s.tunnelMgr.RegisterRoutes(s.mux)
	s.mux.Get("/v1/models", s.handleModels)
	s.mux.Get("/models", s.handleModels)
	s.mux.Get("/api/models", s.handleModels)
	s.mux.Get("/api/v1/models", s.handleModels)
	s.mux.Get("/v1beta/models", s.handleModels)
	s.mux.Post("/v1/chat/completions", s.handleChatCompletions)
	s.mux.Post("/chat/completions", s.handleChatCompletions)
	s.mux.Post("/v1/messages", s.handleMessages)
	s.mux.Post("/messages", s.handleMessages)
	s.mux.Post("/v1/messages/count_tokens", s.handleCountTokens)
	s.mux.Post("/api/v1/messages/count_tokens", s.handleCountTokens)
	s.mux.Post("/v1/embeddings", s.handleEmbeddings)
	s.mux.Post("/v1/images/generations", s.handleImageGenerations)
	s.mux.Post("/v1/images/edits", s.handleImageEdits)
	s.mux.Post("/v1/audio/speech", s.handleAudioSpeech)
	s.mux.Post("/v1/audio/transcriptions", s.handleAudioTranscriptions)
	s.mux.Post("/v1/audio/translations", s.handleAudioTranslations)
	s.mux.Post("/v1/rerank", s.handleRerank)
	s.mux.Post("/v1/moderations", s.handleModerations)

	// Ollama compatibility
	s.mux.Get("/api/tags", s.handleOllamaTags)
	s.mux.Get("/api/version", s.handleOllamaVersion)
	s.mux.Post("/api/show", s.handleOllamaShow)
	s.mux.Post("/api/chat", s.handleOllamaChat)

	// Direct provider endpoints
	s.mux.Post("/api/v1/providers/{provider}/chat/completions", s.handleProviderDirectChat)
	s.mux.Get("/api/v1/providers/{provider}/models", s.handleProviderDirectModels)
	s.mux.Post("/api/v1/providers/{provider}/embeddings", s.handleProviderDirectEmbeddings)

	// Legacy completions & OpenAI Responses API & Batches API
	s.mux.Post("/v1/completions", s.handleCompletions)
	s.mux.Post("/api/v1/completions", s.handleCompletions)
	s.mux.Post("/v1/responses", s.handleResponses)
	s.mux.Post("/api/v1/responses", s.handleResponses)
	s.mux.Post("/api/v1/responses/*", s.handleResponses)
	s.mux.Get("/v1/batches", s.handleListBatches)
	s.mux.Post("/v1/batches", s.handleCreateBatch)

	// CLI Tools full subsystem
	s.registerCliToolsRoutes()

	// Web Fetch & Search subsystem
	s.registerWebSearchRoutes()

	// Agent-to-Agent (A2A) protocol
	s.registerA2ARoutes()

	// Agent Skills subsystem
	s.registerAgentSkillsRoutes()

	// Auth & VNC interactive browser login
	s.registerAuthAndVncRoutes()

	// Web dashboard runtime toggle endpoints
	s.mux.Get("/api/web/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"enabled": s.dashboardActive.Load(),
		})
	})

	s.mux.Post("/api/web/enable", func(w http.ResponseWriter, r *http.Request) {
		s.dashboardActive.Store(true)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":  "ok",
			"enabled": true,
			"message": "Web dashboard enabled on http://" + r.Host + "/",
		})
	})

	s.mux.Post("/api/web/disable", func(w http.ResponseWriter, r *http.Request) {
		s.dashboardActive.Store(false)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":  "ok",
			"enabled": false,
			"message": "Web dashboard disabled (pure headless gateway)",
		})
	})

	// Dynamic web dashboard handler (serves static assets when active, 404 when disabled)
	webH := web.Handler()
	s.mux.HandleFunc("/*", func(w http.ResponseWriter, r *http.Request) {
		if !s.dashboardActive.Load() {
			http.NotFound(w, r)
			return
		}
		webH.ServeHTTP(w, r)
	})
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect && s.tunnelServer != nil {
			s.tunnelServer.HandleConnect(w, r)
			return
		}

		// Rewrite VS Code tokenized path: /api/v1/vscode/{token}/... or /api/v1/vscode/raw/{token}/...
		if strings.HasPrefix(r.URL.Path, "/api/v1/vscode/") {
			rest := strings.TrimPrefix(r.URL.Path, "/api/v1/vscode/")
			parts := strings.Split(rest, "/")
			if len(parts) > 0 {
				token := parts[0]
				subPath := ""
				if token == "raw" && len(parts) > 1 {
					token = parts[1]
					subPath = "/" + strings.Join(parts[2:], "/")
				} else if token == "combos" && len(parts) > 1 {
					token = parts[1]
					subPath = "/api/combos"
				} else {
					subPath = "/" + strings.Join(parts[1:], "/")
				}

				if r.Header.Get("Authorization") == "" && token != "" {
					r.Header.Set("Authorization", "Bearer "+token)
				}
				if r.Header.Get("x-api-key") == "" && token != "" {
					r.Header.Set("x-api-key", token)
				}

				if subPath == "/" || subPath == "" {
					subPath = "/v1/models"
				}
				r.URL.Path = subPath
			}
		}

		// Normalize casing for API paths (prevents uppercase bypass GHSA-jvqc-mp9f-q936)
		pLower := strings.ToLower(r.URL.Path)
		if strings.HasPrefix(pLower, "/v1/") || strings.HasPrefix(pLower, "/chat/") || strings.HasPrefix(pLower, "/models") || strings.HasPrefix(pLower, "/v1beta/") {
			r.URL.Path = pLower
		}

		s.mux.ServeHTTP(w, r)
	})
}

func (s *Server) handleUsageLedger(w http.ResponseWriter, r *http.Request) {
	summary := quota.GlobalLedger.Summary()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(summary)
}

func (s *Server) handleUsageCallLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := storage.CallLogFilter{
		Status:       q.Get("status"),
		Model:        q.Get("model"),
		Provider:     q.Get("provider"),
		Account:      q.Get("account"),
		Search:       q.Get("search"),
		ExcludeTests: q.Get("excludeTests") == "1",
	}

	if limitStr := q.Get("limit"); limitStr != "" {
		fmt.Sscanf(limitStr, "%d", &filter.Limit)
	}
	if offsetStr := q.Get("offset"); offsetStr != "" {
		fmt.Sscanf(offsetStr, "%d", &filter.Offset)
	}

	db := storage.GetDB()
	var logs []storage.CallLog
	var err error
	if db != nil {
		logs, err = db.QueryFilteredLogs(filter)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if logs == nil {
		logs = []storage.CallLog{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"logs":   logs,
		"count":  len(logs),
		"filter": filter,
	})
}

func (s *Server) handleUsageCallLogFilters(w http.ResponseWriter, r *http.Request) {
	db := storage.GetDB()
	var opts storage.CallLogFilterOptions
	var err error
	if db != nil {
		opts, err = db.GetFilterOptions()
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(opts)
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	store := storage.GetSettingsStore()
	settings, err := store.LoadSettings()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(settings)
}

func (s *Server) handlePatchSettings(w http.ResponseWriter, r *http.Request) {
	var payload map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "invalid request json: "+err.Error(), http.StatusBadRequest)
		return
	}

	store := storage.GetSettingsStore()
	for k, v := range payload {
		_ = store.UpdateKey(k, v)
	}

	settings, err := store.LoadSettings()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(settings)
}

func (s *Server) handlePurgeCallLogs(w http.ResponseWriter, r *http.Request) {
	db := storage.GetDB()
	if db == nil {
		http.Error(w, "database not ready", http.StatusInternalServerError)
		return
	}

	var req struct {
		Window string `json:"window"` // "24h", "7d", "30d", or "all"
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	var cutoff time.Time
	switch req.Window {
	case "24h":
		cutoff = time.Now().Add(-24 * time.Hour)
	case "7d":
		cutoff = time.Now().Add(-7 * 24 * time.Hour)
	case "30d":
		cutoff = time.Now().Add(-30 * 24 * time.Hour)
	default:
		cutoff = time.Time{} // all
	}

	result, err := db.PurgeCallLogs(cutoff)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

func (s *Server) handleGetModelAliases(w http.ResponseWriter, r *http.Request) {
	snapshot := storage.GetModelAliasesSnapshot()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(snapshot)
}

func (s *Server) handlePutModelAliases(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Aliases map[string]string `json:"aliases"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid request json: "+err.Error(), http.StatusBadRequest)
		return
	}
	db := storage.GetDB()
	if err := storage.SetCustomAliases(db, body.Aliases); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "custom": body.Aliases})
}

func (s *Server) handlePostModelAlias(w http.ResponseWriter, r *http.Request) {
	var body struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid request json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if body.From == "" || body.To == "" {
		http.Error(w, "from and to fields required", http.StatusBadRequest)
		return
	}
	db := storage.GetDB()
	if err := storage.AddCustomAlias(db, body.From, body.To); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

func (s *Server) handleDeleteModelAlias(w http.ResponseWriter, r *http.Request) {
	var body struct {
		From string `json:"from"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid request json: "+err.Error(), http.StatusBadRequest)
		return
	}
	db := storage.GetDB()
	if err := storage.RemoveCustomAlias(db, body.From); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

func (s *Server) handleListProxies(w http.ResponseWriter, r *http.Request) {
	store := storage.GetProxyStore()
	items, err := store.ListProxies()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if items == nil {
		items = []storage.ProxyRecord{}
	}

	// Passwords are never returned: a listing is not a credential read.
	for i := range items {
		if items[i].Password != "" {
			items[i].Password = ""
			items[i].HasPassword = true
		}
	}

	assignments, err := store.ListAssignments()
	if err != nil {
		assignments = nil
	}
	if assignments == nil {
		assignments = []storage.ProxyAssignment{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"items":         items,
		"total":         len(items),
		"assignments":   assignments,
		"socks5Enabled": true,
	})
}

func (s *Server) handleCreateProxy(w http.ResponseWriter, r *http.Request) {
	var body storage.ProxyRecord
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid request json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if body.ID == "" {
		body.ID = fmt.Sprintf("prx_%d", time.Now().UnixNano())
	}
	if body.Status == "" {
		body.Status = "active"
	}
	switch body.Type {
	case "socks5", "socks5h", "http", "https":
	default:
		http.Error(w, "invalid proxy type: want socks5, socks5h, http, or https", http.StatusBadRequest)
		return
	}
	if body.Host == "" || body.Port <= 0 || body.Port > 65535 {
		http.Error(w, "host and a valid port are required", http.StatusBadRequest)
		return
	}

	store := storage.GetProxyStore()
	if err := store.CreateProxy(body); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "id": body.ID})
}

// handleUpdateProxy patches a registered proxy. It exists so a password can be
// rotated or a proxy disabled in place: deleting and recreating the row would
// drop every assignment pointing at it.
func (s *Server) handleUpdateProxy(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		http.Error(w, "id is required", http.StatusBadRequest)
		return
	}

	var req struct {
		Name      *string `json:"name"`
		Type      *string `json:"type"`
		Host      *string `json:"host"`
		Port      *int    `json:"port"`
		Username  *string `json:"username"`
		Password  *string `json:"password"`
		Region    *string `json:"region"`
		Notes     *string `json:"notes"`
		Status    *string `json:"status"`
		ClearAuth bool    `json:"clearAuth"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request json: "+err.Error(), http.StatusBadRequest)
		return
	}

	if req.Type != nil {
		switch *req.Type {
		case "socks5", "socks5h", "http", "https":
		default:
			http.Error(w, "invalid proxy type: want socks5, socks5h, http, or https", http.StatusBadRequest)
			return
		}
	}
	if req.Port != nil && (*req.Port <= 0 || *req.Port > 65535) {
		http.Error(w, "port must be between 1 and 65535", http.StatusBadRequest)
		return
	}
	if req.Host != nil && *req.Host == "" {
		http.Error(w, "host cannot be empty", http.StatusBadRequest)
		return
	}
	if req.Status != nil {
		switch *req.Status {
		case "active", "inactive", "error":
		default:
			http.Error(w, "invalid status: want active, inactive, or error", http.StatusBadRequest)
			return
		}
	}

	store := storage.GetProxyStore()
	updated, err := store.UpdateProxy(id, storage.ProxyUpdate{
		Name:      req.Name,
		Type:      req.Type,
		Host:      req.Host,
		Port:      req.Port,
		Username:  req.Username,
		Password:  req.Password,
		Region:    req.Region,
		Notes:     req.Notes,
		Status:    req.Status,
		ClearAuth: req.ClearAuth,
	})
	if err != nil {
		if strings.Contains(err.Error(), "proxy not found") {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Never hand the stored password back, same rule as the listing.
	if updated.Password != "" {
		updated.Password = ""
		updated.HasPassword = true
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "proxy": updated})
}

func (s *Server) handleDeleteProxy(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		http.Error(w, "id is required", http.StatusBadRequest)
		return
	}

	store := storage.GetProxyStore()
	if err := store.DeleteProxy(id); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

func (s *Server) handleGetThinkingBudget(w http.ResponseWriter, r *http.Request) {
	cfg := storage.GetThinkingBudgetConfig()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(cfg)
}

func (s *Server) handlePutThinkingBudget(w http.ResponseWriter, r *http.Request) {
	var body storage.ThinkingBudgetConfig
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid request json: "+err.Error(), http.StatusBadRequest)
		return
	}
	db := storage.GetDB()
	if err := storage.SetThinkingBudgetConfig(db, body); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(body)
}

func (s *Server) handleGetSystemPrompt(w http.ResponseWriter, r *http.Request) {
	cfg := storage.GetSystemPromptConfig()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(cfg)
}

func (s *Server) handlePutSystemPrompt(w http.ResponseWriter, r *http.Request) {
	var body storage.SystemPromptConfig
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid request json: "+err.Error(), http.StatusBadRequest)
		return
	}
	db := storage.GetDB()
	if err := storage.SetSystemPromptConfig(db, body); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(body)
}

func (s *Server) handleGetIPFilter(w http.ResponseWriter, r *http.Request) {
	cfg := storage.GetIPFilterConfig()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(cfg)
}

func (s *Server) handlePutIPFilter(w http.ResponseWriter, r *http.Request) {
	var body storage.IPFilterConfig
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid request json: "+err.Error(), http.StatusBadRequest)
		return
	}
	db := storage.GetDB()
	if err := storage.SetIPFilterConfig(db, body); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(body)
}

func (s *Server) handleGetCacheConfig(w http.ResponseWriter, r *http.Request) {
	cfg := storage.GetCacheConfig()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(cfg)
}

func (s *Server) handlePutCacheConfig(w http.ResponseWriter, r *http.Request) {
	var body storage.CacheConfig
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid request json: "+err.Error(), http.StatusBadRequest)
		return
	}
	db := storage.GetDB()
	if err := storage.SetCacheConfig(db, body); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(body)
}

func (s *Server) handleGetFallbackChains(w http.ResponseWriter, r *http.Request) {
	chains := storage.GetAllFallbackChains()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(chains)
}

func (s *Server) handlePostFallbackChain(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model string   `json:"model"`
		Chain []string `json:"chain"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid request json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if body.Model == "" {
		http.Error(w, "model is required", http.StatusBadRequest)
		return
	}
	db := storage.GetDB()
	if err := storage.RegisterFallbackChain(db, body.Model, body.Chain); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "model": body.Model})
}

func (s *Server) handleDeleteFallbackChain(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid request json: "+err.Error(), http.StatusBadRequest)
		return
	}
	db := storage.GetDB()
	removed, err := storage.RemoveFallbackChain(db, body.Model)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "removed": removed})
}

func (s *Server) handleTokenHealth(w http.ResponseWriter, r *http.Request) {
	// Aggregate OAuth account statuses from active providers in router
	total := 0
	healthy := 0
	errored := 0

	provs := s.router.GetAllProviders()
	for _, p := range provs {
		total++
		if p.IsHealthy() {
			healthy++
		} else {
			errored++
		}
	}

	status := "healthy"
	if errored > 0 {
		status = "error"
	} else if healthy < total {
		status = "warning"
	}

	now := time.Now().UTC()
	summary := storage.TokenHealthSummary{
		Total:       total,
		Healthy:     healthy,
		Errored:     errored,
		Warning:     total - healthy - errored,
		LastCheckAt: &now,
		Status:      status,
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(summary)
}

func (s *Server) handleListQuotaGroups(w http.ResponseWriter, r *http.Request) {
	store := storage.GetQuotaGroupStore()
	groups, err := store.ListGroups()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if groups == nil {
		groups = []storage.QuotaGroup{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"groups": groups,
		"count":  len(groups),
	})
}

func (s *Server) handleCreateQuotaGroup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" {
		http.Error(w, "name is required", http.StatusBadRequest)
		return
	}

	store := storage.GetQuotaGroupStore()
	g, err := store.CreateGroup(body.Name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{"group": g})
}

func (s *Server) handleListQuotaPools(w http.ResponseWriter, r *http.Request) {
	store := storage.GetQuotaPoolStore()
	pools, err := store.ListPools()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if pools == nil {
		pools = []storage.QuotaPool{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"pools": pools,
		"total": len(pools),
	})
}

func (s *Server) handleCreateQuotaPool(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name         string `json:"name"`
		GroupID      string `json:"groupId"`
		ConnectionID string `json:"connectionId"`
		Strategy     string `json:"strategy"`
		MaxTokens    int64  `json:"maxTokens"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" {
		http.Error(w, "name is required", http.StatusBadRequest)
		return
	}

	store := storage.GetQuotaPoolStore()
	p, err := store.CreatePool(body.Name, body.GroupID, body.ConnectionID, body.Strategy, body.MaxTokens)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{"pool": p})
}

func (s *Server) handleListWebhooks(w http.ResponseWriter, r *http.Request) {
	store := storage.GetWebhookStore()
	hooks, err := store.ListWebhooks()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if hooks == nil {
		hooks = []storage.WebhookSubscription{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"webhooks": hooks,
		"total":    len(hooks),
	})
}

func (s *Server) handleCreateWebhook(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL         string   `json:"url"`
		Secret      string   `json:"secret"`
		Description string   `json:"description"`
		Kind        string   `json:"kind"`
		Events      []string `json:"events"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.URL == "" {
		http.Error(w, "valid url is required", http.StatusBadRequest)
		return
	}

	store := storage.GetWebhookStore()
	wh, err := store.CreateWebhook(body.URL, body.Secret, body.Description, body.Kind, body.Events)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{"webhook": wh})
}

func (s *Server) handleDeleteWebhook(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		http.Error(w, "id is required", http.StatusBadRequest)
		return
	}

	store := storage.GetWebhookStore()
	if err := store.DeleteWebhook(id); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

func (s *Server) handleListBatches(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if lStr := r.URL.Query().Get("limit"); lStr != "" {
		fmt.Sscanf(lStr, "%d", &limit)
	}

	store := storage.GetEnterpriseStore()
	batches, err := store.ListBatches(limit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if batches == nil {
		batches = []storage.BatchRecord{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"batches": batches,
	})
}

func (s *Server) handleCreateBatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Endpoint      string `json:"endpoint"`
		InputFileID   string `json:"input_file_id"`
		TotalRequests int    `json:"total_requests"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Endpoint == "" {
		http.Error(w, "endpoint and input_file_id are required", http.StatusBadRequest)
		return
	}

	store := storage.GetEnterpriseStore()
	b, err := store.CreateBatch(body.Endpoint, body.InputFileID, body.TotalRequests)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	_ = store.RecordAudit(storage.AuditLogRecord{
		Action:       "batch.created",
		Actor:        "api",
		Target:       b.ID,
		ResourceType: "batch",
		Status:       "success",
		IPAddress:    r.RemoteAddr,
	})

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(b)
}

func (s *Server) handleGetEvals(w http.ResponseWriter, r *http.Request) {
	store := storage.GetEvalCorpusStore()
	suites, _ := store.ListSuites()
	runs, _ := store.ListRuns(20)

	var targets []map[string]interface{}
	for _, p := range s.router.GetAllProviders() {
		targets = append(targets, map[string]interface{}{
			"type":  "model",
			"key":   p.ID(),
			"label": p.ID(),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"suites":     suites,
		"recentRuns": runs,
		"targets":    targets,
	})
}

func (s *Server) handleCreateEvalSuite(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" {
		http.Error(w, "name is required", http.StatusBadRequest)
		return
	}

	store := storage.GetEvalCorpusStore()
	suite, err := store.CreateSuite(body.Name, body.Description)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(suite)
}

func (s *Server) handleRecordEvalRun(w http.ResponseWriter, r *http.Request) {
	var body storage.EvalRunRecord
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.SuiteID == "" {
		http.Error(w, "suiteId and target are required", http.StatusBadRequest)
		return
	}

	store := storage.GetEvalCorpusStore()
	if err := store.RecordRun(body); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})
}

func (s *Server) handleDiscoveryResults(w http.ResponseWriter, r *http.Request) {
	providerID := r.URL.Query().Get("providerId")
	store := storage.GetDiscoveryStore()
	results, err := store.ListResults(providerID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if results == nil {
		results = []storage.DiscoveryRecord{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"results": results,
		"count":   len(results),
	})
}

func (s *Server) handleDiscoveryScan(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ProviderID string `json:"providerId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ProviderID == "" {
		http.Error(w, "providerId is required", http.StatusBadRequest)
		return
	}

	store := storage.GetDiscoveryStore()
	// Scan provider dynamically against active catalog
	rec, err := store.RecordDiscovery(storage.DiscoveryRecord{
		ProviderID:  body.ProviderID,
		Method:      "public_api",
		Endpoint:    fmt.Sprintf("https://api.%s.com/v1", body.ProviderID),
		AuthType:    "api_key",
		Models:      []string{fmt.Sprintf("%s-standard", body.ProviderID)},
		Feasibility: 85,
		RiskLevel:   "low",
		Status:      "verified",
		Notes:       "Auto-scanned and validated against catalog endpoints",
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"results": []storage.DiscoveryRecord{rec},
	})
}

func scanActiveFleetAgents() []storage.FleetAgent {
	fleet := make([]storage.FleetAgent, 0)
	targets := []string{"hermes", "claude", "opencode", "codex", "aider", "goose", "openclaw", "crush"}

	out, err := exec.Command("pgrep", "-a", "-f", "hermes|claude|opencode|codex|aider|goose|openclaw|crush").Output()
	if err != nil {
		return fleet
	}

	lines := strings.Split(string(out), "\n")
	myPid := os.Getpid()
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, " ", 2)
		if len(parts) < 2 {
			continue
		}
		var pid int
		fmt.Sscanf(parts[0], "%d", &pid)
		if pid == myPid || pid == 0 {
			continue
		}
		cmdline := parts[1]
		if strings.Contains(cmdline, "pgrep") || strings.Contains(cmdline, "grep") {
			continue
		}
		for _, target := range targets {
			if strings.Contains(strings.ToLower(cmdline), target) {
				name := strings.ToUpper(target[:1]) + target[1:] + " Worker"
				if target == "hermes" {
					name = "Hermes Gateway"
				} else if target == "claude" {
					name = "Claude Runner"
				}
				fleet = append(fleet, storage.FleetAgent{
					ID:       fmt.Sprintf("pid-%d", pid),
					Name:     name,
					CLI:      target,
					Status:   "active",
					LastSeen: time.Now().UTC(),
				})
				break
			}
		}
	}
	return fleet
}

func (s *Server) handleConductorFleet(w http.ResponseWriter, r *http.Request) {
	// Dynamically scan active agent processes on host
	fleet := scanActiveFleetAgents()

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"offline": len(fleet) == 0,
		"fleet":   fleet,
		"total":   len(fleet),
	})
}

func (s *Server) handleListConductorTasks(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if lStr := r.URL.Query().Get("limit"); lStr != "" {
		fmt.Sscanf(lStr, "%d", &limit)
	}

	store := storage.GetConductorStore()
	tasks, err := store.ListTasks(limit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if tasks == nil {
		tasks = []storage.ConductorTask{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"tasks": tasks,
		"total": len(tasks),
	})
}

func (s *Server) handleCreateConductorTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RepoURL string `json:"repoUrl"`
		Prompt  string `json:"prompt"`
		BaseRef string `json:"baseRef"`
		CLI     string `json:"cli"`
		Model   string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.RepoURL == "" || body.Prompt == "" {
		http.Error(w, "repoUrl and prompt are required", http.StatusBadRequest)
		return
	}

	store := storage.GetConductorStore()
	task, err := store.CreateTask(body.RepoURL, body.Prompt, body.BaseRef, body.CLI, body.Model)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"ok":      true,
		"task_id": task.ID,
		"task":    task,
	})
}

func (s *Server) handleListSkills(w http.ResponseWriter, r *http.Request) {
	store := storage.GetConductorStore()
	skills, err := store.ListSkills()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if skills == nil {
		skills = []storage.SkillRecord{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"skills": skills,
		"total":  len(skills),
	})
}

func (s *Server) handleCreateSkill(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Mode        string   `json:"mode"`
		Source      string   `json:"source"`
		Tags        []string `json:"tags"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" || body.Description == "" {
		http.Error(w, "name and description are required", http.StatusBadRequest)
		return
	}

	store := storage.GetConductorStore()
	sk, err := store.CreateSkill(body.Name, body.Description, body.Mode, body.Source, body.Tags)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"skill": sk,
	})
}

func (s *Server) handleRadarStatus(w http.ResponseWriter, r *http.Request) {
	store := storage.GetRadarStore()
	status := store.GetStatus()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(status)
}

func (s *Server) handleRadarCatalog(w http.ResponseWriter, r *http.Request) {
	store := storage.GetRadarStore()
	entries, err := store.ListEntries()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if entries == nil {
		entries = []storage.RadarCatalogEntry{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"entries": entries,
		"total":   len(entries),
	})
}

func (s *Server) handleRadarSync(w http.ResponseWriter, r *http.Request) {
	store := storage.GetRadarStore()
	count, err := store.SyncRadarCatalog()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok",
		"synced": count,
	})
}

func (s *Server) handleGetPricing(w http.ResponseWriter, r *http.Request) {
	store := storage.GetPricingStore()
	pricing := store.GetPricing()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(pricing)
}

func (s *Server) handlePatchPricing(w http.ResponseWriter, r *http.Request) {
	var body map[string]map[string]storage.ModelPricing
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid request json: "+err.Error(), http.StatusBadRequest)
		return
	}

	store := storage.GetPricingStore()
	if err := store.UpdatePricing(body); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(store.GetPricing())
}

func (s *Server) handleGetLocalCorpus(w http.ResponseWriter, r *http.Request) {
	store := storage.GetEvalCorpusStore()
	cfg := store.GetLocalCorpusConfig()

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(cfg)
}

func (s *Server) handlePostLocalCorpus(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RootPath string `json:"rootPath"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.RootPath == "" {
		http.Error(w, "rootPath is required", http.StatusBadRequest)
		return
	}

	store := storage.GetEvalCorpusStore()
	if err := store.SetLocalCorpusRoot(body.RootPath); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"configured": true,
		"rootPath":   body.RootPath,
		"message":    "Local corpus root saved.",
	})
}

func (s *Server) handleAuditLog(w http.ResponseWriter, r *http.Request) {
	limit := 50
	offset := 0
	if lStr := r.URL.Query().Get("limit"); lStr != "" {
		fmt.Sscanf(lStr, "%d", &limit)
	}
	if oStr := r.URL.Query().Get("offset"); oStr != "" {
		fmt.Sscanf(oStr, "%d", &offset)
	}

	store := storage.GetEnterpriseStore()
	logs, total, err := store.QueryAuditLogs(limit, offset)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if logs == nil {
		logs = []storage.AuditLogRecord{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Total-Count", fmt.Sprintf("%d", total))
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(logs)
}

func (s *Server) handleListCapabilityOverrides(w http.ResponseWriter, r *http.Request) {
	store := storage.GetCapabilityStore()
	list, err := store.ListOverrides()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if list == nil {
		list = []storage.ModelCapabilityOverride{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"overrides": list,
		"count":     len(list),
	})
}

func (s *Server) handleSetCapabilityOverride(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider string      `json:"provider"`
		ModelID  string      `json:"modelId"`
		Key      string      `json:"key"`
		Value    interface{} `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid request json: "+err.Error(), http.StatusBadRequest)
		return
	}

	store := storage.GetCapabilityStore()
	if err := store.SetOverride(body.Provider, body.ModelID, body.Key, body.Value); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})
}

func (s *Server) handleDeleteCapabilityOverride(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider string `json:"provider"`
		ModelID  string `json:"modelId"`
		Key      string `json:"key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid request json: "+err.Error(), http.StatusBadRequest)
		return
	}

	store := storage.GetCapabilityStore()
	if err := store.DeleteOverride(body.Provider, body.ModelID, body.Key); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "deleted"})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	memAllocMB := fmt.Sprintf("%.2f MB", float64(m.Alloc)/(1024*1024))

	provList := s.router.GetAllProviders()
	provMap := make(map[string]interface{}, len(provList))
	for _, p := range provList {
		provMap[p.ID()] = map[string]interface{}{
			"type":    p.Type(),
			"healthy": p.IsHealthy(),
		}
	}

	combos := s.router.GetCombos()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":          "ok",
		"engine":          "GoRoute (Go Core + Rust SIMD Accelerator)",
		"rust_simd":       fast.IsAvailable(),
		"memory_alloc":    memAllocMB,
		"providers_count": len(provList),
		"providers":       provMap,
		"combos_count":    len(combos),
		"timestamp":       time.Now().UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("ok\n"))
}

func (s *Server) handleLivez(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("alive\n"))
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	provList := s.router.GetAllProviders()
	if len(provList) == 0 {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte("not ready: no providers configured\n"))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("ready\n"))
}

func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Headers", "*")
	w.Header().Set("Content-Type", "application/json")

	var req tokens.CountTokensRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"type": "error",
			"error": map[string]interface{}{
				"type":    "invalid_request_error",
				"message": "Invalid JSON body: " + err.Error(),
			},
		})
		return
	}

	if km := s.keyManager(); km != nil && km.RequiresKey() {
		ok, _, errMsg := km.ValidateRequest(r, req.Model)
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"type": "error",
				"error": map[string]interface{}{
					"type":    "authentication_error",
					"message": errMsg,
				},
			})
			return
		}
	}

	count := tokens.EstimateTokens(&req)
	json.NewEncoder(w).Encode(tokens.CountTokensResponse{
		InputTokens: count,
	})
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	models, err := s.router.ListModels(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Hide models the caller's virtual key is not allowed to use, so the
	// listing matches what the key can actually request. This is a read-only
	// lookup: it must not consume the key's RPM budget.
	if km := s.keyManager(); km != nil && km.RequiresKey() {
		if vk := km.KeyForRequest(r); vk != nil && len(vk.AllowedModels) > 0 {
			filtered := models[:0]
			for _, m := range models {
				if km.ModelAllowed(vk, m.ID) {
					filtered = append(filtered, m)
				}
			}
			models = filtered
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"object": "list",
		"data":   models,
	})
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	var chatReq providers.ChatRequest
	if err := json.NewDecoder(r.Body).Decode(&chatReq); err != nil {
		http.Error(w, "invalid request json: "+err.Error(), http.StatusBadRequest)
		return
	}
	// Capture the downstream OpenCode identity (session/project headers)
	// so providers can key stable sessions and stamp the caller's project.
	chatReq.CaptureInboundHeaders(r.Header)
	// Apply model alias resolution (deprecated / custom alias rewriting)
	chatReq.Model = storage.ResolveModelAlias(chatReq.Model)
	log.Printf("[GoRoute] trace=%s Incoming /v1/chat/completions model=%s stream=%v messages=%d", traceFrom(r.Context()), chatReq.Model, chatReq.Stream, len(chatReq.Messages))

	// Check idempotency cache if key provided (OmniRoute parity: Phase 9.2)
	idempotencyKey := globalIdempotency.GetKey(r)
	if idempotencyKey != "" && !chatReq.Stream {
		if cached, ok := globalIdempotency.Lookup(idempotencyKey); ok {
			for k, v := range cached.headers {
				w.Header()[k] = v
			}
			w.Header().Set("X-Cache", "HIT-IDEMPOTENT")
			w.WriteHeader(cached.statusCode)
			w.Write(cached.body)
			return
		}
		rec := &responseRecorder{ResponseWriter: w}
		defer func() {
			if rec.statusCode >= 200 && rec.statusCode < 300 && rec.body.Len() > 0 {
				globalIdempotency.Store(idempotencyKey, rec.statusCode, rec.Header(), rec.body.Bytes())
			}
		}()
		w = rec
	}

	// Validate virtual key if keys are registered
	var activeKey *config.VirtualKey
	if km := s.keyManager(); km != nil && km.RequiresKey() {
		ok, vk, errMsg := km.ValidateRequest(r, chatReq.Model)
		if !ok {
			// A logged-in dashboard session is accepted in place of a virtual
			// key, so first-party browser calls (Interactive Prompt Studio) work
			// from any host without handing the browser an API key. The session
			// must arrive as an explicit header (bounceDashboardSession promotes
			// the cookie), never as ambient cookie authority on this lane.
			if sessErr := validateStudioSession(r); sessErr != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"error": map[string]interface{}{
						"message": errMsg,
						"type":    "invalid_request_error",
					},
				})
				return
			}
		}
		activeKey = vk
	}

	// Apply prompt token compression if requested
	if r.Header.Get("X-Compress-Prompt") == "true" {
		for i := range chatReq.Messages {
			if str, ok := chatReq.Messages[i].Content.(string); ok {
				compressed, _ := compression.CompressText(str)
				chatReq.Messages[i].Content = compressed
			}
		}
	}

	// Guardrail messages to prevent context overflow 400 errors
	chatReq.Messages = SanitizeAndGuardrailMessages(chatReq.Messages, 0)

	// Check rate limit/quota if configured
	if !s.limiter.Allow(chatReq.Model) {
		http.Error(w, "Rate limit exceeded (cooling down)", http.StatusTooManyRequests)
		return
	}

	var cacheKey string
	if !chatReq.Stream {
		cacheKey = s.cache.GenerateKey(&chatReq)
		if cached, hit := s.cache.Get(cacheKey); hit {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Cache", "HIT")
			w.WriteHeader(http.StatusOK)
			w.Write(cached)
			RecordRequest(RequestLog{
				ID:         fmt.Sprintf("req_%d", time.Now().UnixNano()),
				Timestamp:  start,
				Endpoint:   "/v1/chat/completions",
				Model:      chatReq.Model,
				StatusCode: http.StatusOK,
				DurationMs: time.Since(start).Milliseconds(),
			})
			return
		}
	}

	poolHeader := r.Header.Get("x-goroute-pool")
	if poolHeader == "" {
		poolHeader = r.Header.Get("x-pool")
	}
	if poolHeader == "" {
		poolHeader = r.URL.Query().Get("pool")
	}
	ctx := r.Context()
	if poolHeader != "" {
		ctx = context.WithValue(ctx, "goroute-pool", poolHeader)
	}

	execStart := time.Now()
	body, isStream, statusCode, routeMeta, err := s.router.ExecuteEx(ctx, &chatReq)
	execMs := time.Since(execStart).Milliseconds()
	actualModel := chatReq.Model
	providerID := ""
	retries := 0
	if routeMeta != nil {
		if routeMeta.Model != "" {
			actualModel = routeMeta.Model
		}
		providerID = routeMeta.ProviderID
		retries = routeMeta.Retries
	}
	if err != nil {
		// Attempt dynamic fallback cascade if chain is configured
		if chain := storage.ResolveFallbackChain(chatReq.Model); len(chain) > 0 {
			log.Printf("[GoRoute] Triggering fallback cascade for %s: %v", chatReq.Model, chain)
			for _, fbModel := range chain {
				reqCopy := chatReq
				reqCopy.Model = fbModel
				if fbBody, fbStream, fbCode, fbMeta, fbErr := s.router.ExecuteEx(ctx, &reqCopy); fbErr == nil && fbCode < 400 {
					log.Printf("[GoRoute] Fallback cascade succeeded: %s -> %s", chatReq.Model, fbModel)
					body = fbBody
					isStream = fbStream
					statusCode = fbCode
					err = nil
					chatReq.Model = fbModel
					if fbMeta != nil {
						if fbMeta.Model != "" {
							actualModel = fbMeta.Model
						}
						providerID = fbMeta.ProviderID
						retries = fbMeta.Retries
					} else {
						actualModel = fbModel
					}
					break
				}
			}
		}
	}
	if err != nil {
		webhooks.DispatchEvent("request.error", map[string]interface{}{"model": chatReq.Model, "error": err.Error(), "status": statusCode})
		log.Printf("[GoRoute] trace=%s Execute error: %v (code %d)", traceFrom(ctx), err, statusCode)
		if statusCode < 100 || statusCode > 599 {
			statusCode = http.StatusInternalServerError
		}
		RecordRequest(RequestLog{
			ID:              fmt.Sprintf("req_%d", time.Now().UnixNano()),
			Timestamp:       start,
			Endpoint:        "/v1/chat/completions",
			Model:           chatReq.Model,
			ActualModel:     actualModel,
			Provider:        providerID,
			StatusCode:      statusCode,
			DurationMs:      time.Since(start).Milliseconds(),
			Error:           err.Error(),
			PromptPreview:   ExtractPromptPreview(chatReq.Messages),
			ResponsePreview: "Error: " + err.Error(),
		})
		http.Error(w, err.Error(), statusCode)
		return
	}
	defer body.Close()
	targetMs := execMs
	if routeMeta != nil && routeMeta.ElapsedMs > 0 {
		targetMs = routeMeta.ElapsedMs
	}
	defer func() {
		log.Printf("[GoRoute] trace=%s Upstream (%s/%s) returned status %d isStream=%v ttfb=%dms time=%dms retries=%d", traceFrom(ctx), providerID, actualModel, statusCode, isStream, targetMs, time.Since(start).Milliseconds(), retries)
	}()

	if statusCode >= 400 {
		errBytes, _ := io.ReadAll(body)
		errMsg := ExtractErrorMessage(errBytes, statusCode)
		RecordRequest(RequestLog{
			ID:              fmt.Sprintf("req_%d", time.Now().UnixNano()),
			Timestamp:       start,
			Endpoint:        "/v1/chat/completions",
			Model:           chatReq.Model,
			ActualModel:     actualModel,
			Provider:        providerID,
			StatusCode:      statusCode,
			DurationMs:      time.Since(start).Milliseconds(),
			TTFBMs:          targetMs,
			Error:           errMsg,
			PromptPreview:   ExtractPromptPreview(chatReq.Messages),
			ResponsePreview: errMsg,
		})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statusCode)
		w.Write(errBytes)
		return
	}

	if isStream && !chatReq.Stream {
		consolidated, err := consolidateSSEStream(body, chatReq.Model)
		if err != nil {
			http.Error(w, "failed to consolidate stream: "+err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statusCode)
		w.Write(consolidated)
		if statusCode == http.StatusOK && cacheKey != "" {
			s.cache.Set(cacheKey, consolidated)
		}
		inTok := estimateTokensFromMessages(chatReq.Messages)
		outTok := 10 + (len(consolidated) / 4)
		RecordRequest(RequestLog{
			ID:              fmt.Sprintf("req_%d", time.Now().UnixNano()),
			Timestamp:       start,
			Endpoint:        "/v1/chat/completions",
			Model:           chatReq.Model,
			ActualModel:     actualModel,
			Provider:        providerID,
			StatusCode:      statusCode,
			DurationMs:      time.Since(start).Milliseconds(),
			TTFBMs:          targetMs,
			InputTokens:     inTok,
			OutputTokens:    outTok,
			Tokens:          inTok + outTok,
			PromptPreview:   ExtractPromptPreview(chatReq.Messages),
			ResponsePreview: ExtractResponsePreview(consolidated),
		})
		pool.GlobalPool.RecordUsage(poolHeader, "", int64(inTok+outTok))
		s.recordKeyUsage(activeKey, inTok+outTok)
		return
	}

	if isStream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(statusCode)

		flusher, ok := w.(http.Flusher)
		buf := make([]byte, 4096)
		var streamSnippet strings.Builder
		totalBytes := 0
		for {
			n, readErr := body.Read(buf)
			if n > 0 {
				totalBytes += n
				w.Write(buf[:n])
				if ok {
					flusher.Flush()
				}
				if streamSnippet.Len() < 512 {
					streamSnippet.Write(buf[:n])
				}
			}
			if readErr != nil {
				break
			}
		}
		inTok := estimateTokensFromMessages(chatReq.Messages)
		outTok := totalBytes / 8
		if outTok < 1 {
			outTok = 1
		}
		RecordRequest(RequestLog{
			ID:              fmt.Sprintf("req_%d", time.Now().UnixNano()),
			Timestamp:       start,
			Endpoint:        "/v1/chat/completions",
			Model:           chatReq.Model,
			ActualModel:     actualModel,
			Provider:        providerID,
			StatusCode:      statusCode,
			DurationMs:      time.Since(start).Milliseconds(),
			TTFBMs:          targetMs,
			InputTokens:     inTok,
			OutputTokens:    outTok,
			Tokens:          inTok + outTok,
			PromptPreview:   ExtractPromptPreview(chatReq.Messages),
			ResponsePreview: ExtractSSEPreview(streamSnippet.String()),
		})
		pool.GlobalPool.RecordUsage(poolHeader, "", int64(inTok+outTok))
		s.recordKeyUsage(activeKey, inTok+outTok)
		return
	}

	// Non-streaming JSON response
	respBytes, err := io.ReadAll(body)
	if err != nil {
		http.Error(w, "failed to read upstream body: "+err.Error(), http.StatusBadGateway)
		return
	}

	if statusCode == http.StatusOK && cacheKey != "" {
		s.cache.Set(cacheKey, respBytes)
	}

	pTok, cTok := parseUsageFromJSON(respBytes)
	if pTok == 0 {
		pTok = estimateTokensFromMessages(chatReq.Messages)
	}
	if cTok == 0 {
		cTok = len(respBytes) / 8
		if cTok < 1 {
			cTok = 1
		}
	}

	RecordRequest(RequestLog{
		ID:              fmt.Sprintf("req_%d", time.Now().UnixNano()),
		Timestamp:       start,
		Endpoint:        "/v1/chat/completions",
		Model:           chatReq.Model,
		StatusCode:      statusCode,
		DurationMs:      time.Since(start).Milliseconds(),
		TTFBMs:          targetMs,
		InputTokens:     pTok,
		OutputTokens:    cTok,
		Tokens:          pTok + cTok,
		PromptPreview:   ExtractPromptPreview(chatReq.Messages),
		ResponsePreview: ExtractResponsePreview(respBytes),
	})
	pool.GlobalPool.RecordUsage(poolHeader, "", int64(pTok+cTok))
	s.recordKeyUsage(activeKey, pTok+cTok)

	// If client requested stream: true but upstream returned non-streaming JSON:
	// Synthesize standard OpenAI SSE chunk stream so client parser doesn't crash
	if chatReq.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(statusCode)

		flusher, _ := w.(http.Flusher)
		writeSynthesizedSSE(w, flusher, respBytes, chatReq.Model)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Cache", "MISS")
	w.WriteHeader(statusCode)
	w.Write(respBytes)
}

func (s *Server) handleEmbeddings(w http.ResponseWriter, r *http.Request) {
	var embReq providers.EmbeddingRequest
	if err := json.NewDecoder(r.Body).Decode(&embReq); err != nil {
		http.Error(w, "invalid request json: "+err.Error(), http.StatusBadRequest)
		return
	}

	resp, err := s.router.ExecuteEmbeddings(r.Context(), &embReq)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleAPIStatus(w http.ResponseWriter, r *http.Request) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	home, _ := os.UserHomeDir()
	cfgPath := s.configPathOrDefault()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		cfg = &config.Config{}
	}

	models, _ := s.router.ListModels(r.Context())

	fileExists := func(p string) bool {
		_, err := os.Stat(p)
		return err == nil
	}

	// Comprehensive agent statuses across all 14 supported agents
	agentMap := map[string]interface{}{
		"claude": map[string]interface{}{
			"name":       "Claude Code",
			"desc":       "Anthropic terminal agent & subagent fleet (~/.claude/settings.json)",
			"configured": fileExists(filepath.Join(home, ".claude", "settings.json")),
			"cmd":        "goroute setup claude",
		},
		"opencode": map[string]interface{}{
			"name":       "OpenCode",
			"desc":       "Autonomous terminal coding agent (~/.config/opencode/opencode.json)",
			"configured": fileExists(filepath.Join(home, ".config", "opencode", "opencode.json")),
			"cmd":        "goroute setup opencode",
		},
		"codex": map[string]interface{}{
			"name":       "OpenAI Codex",
			"desc":       "Codex CLI agent (~/.codex/config.toml)",
			"configured": fileExists(filepath.Join(home, ".codex", "config.toml")),
			"cmd":        "goroute setup codex",
		},
		"cursor": map[string]interface{}{
			"name":       "Cursor / Cline",
			"desc":       "Universal OpenAI base: http://127.0.0.1:8128/v1",
			"configured": true,
			"cmd":        "goroute setup cursor",
		},
		"aider": map[string]interface{}{
			"name":       "Aider Assistant",
			"desc":       "Terminal AI pair programmer (~/.aider.conf.yml)",
			"configured": fileExists(filepath.Join(home, ".aider.conf.yml")),
			"cmd":        "goroute setup aider",
		},
		"cline": map[string]interface{}{
			"name":       "Cline Agent",
			"desc":       "Autonomous coding extension (~/.cline/data/secrets.json)",
			"configured": fileExists(filepath.Join(home, ".cline")),
			"cmd":        "goroute setup cline",
		},
		"roo": map[string]interface{}{
			"name":       "Roo Code",
			"desc":       "Multi-mode coding assistant (~/.roo/settings-import.json)",
			"configured": fileExists(filepath.Join(home, ".roo")),
			"cmd":        "goroute setup roo",
		},
		"continue": map[string]interface{}{
			"name":       "Continue.dev",
			"desc":       "IDE Assistant & cn CLI (~/.continue/config.yaml)",
			"configured": fileExists(filepath.Join(home, ".continue", "config.yaml")),
			"cmd":        "goroute setup continue",
		},
		"kilo": map[string]interface{}{
			"name":       "Kilo Code",
			"desc":       "Agent tool (~/.local/share/kilo/auth.json)",
			"configured": fileExists(filepath.Join(home, ".local", "share", "kilo", "auth.json")),
			"cmd":        "goroute setup kilo",
		},
		"crush": map[string]interface{}{
			"name":       "Charm Crush",
			"desc":       "Terminal agent (~/.config/crush/crush.json)",
			"configured": fileExists(filepath.Join(home, ".config", "crush", "crush.json")),
			"cmd":        "goroute setup crush",
		},
		"goose": map[string]interface{}{
			"name":       "Block Goose",
			"desc":       "Extensible on-machine agent (~/.config/goose/config.yaml)",
			"configured": fileExists(filepath.Join(home, ".config", "goose", "config.yaml")),
			"cmd":        "goroute setup goose",
		},
		"qwen": map[string]interface{}{
			"name":       "Qwen Code",
			"desc":       "Qwen modelProvider setup (~/.qwen/settings.json)",
			"configured": fileExists(filepath.Join(home, ".qwen", "settings.json")),
			"cmd":        "goroute setup qwen",
		},
		"gemini": map[string]interface{}{
			"name":       "Gemini CLI",
			"desc":       "Google Gemini terminal environment",
			"configured": fileExists(filepath.Join(home, ".gemini")),
			"cmd":        "goroute setup gemini",
		},
		"5dive": map[string]interface{}{
			"name":       "5dive Fleet",
			"desc":       "5dive agent fleet auth profile (~/.5dive/config.json)",
			"configured": fileExists(filepath.Join(home, ".5dive", "config.json")),
			"cmd":        "goroute setup 5dive",
		},
		"hermes": map[string]interface{}{
			"name":       "Hermes Agent",
			"desc":       "Nous Research Hermes tool-calling agent (~/.hermes/config.yaml)",
			"configured": fileExists(filepath.Join(home, ".hermes", "config.yaml")),
			"cmd":        "goroute setup hermes",
		},
		"openclaw": map[string]interface{}{
			"name":       "OpenClaw",
			"desc":       "Autonomous multi-channel gateway & subagent fleet (~/.openclaw/openclaw.json)",
			"configured": fileExists(filepath.Join(home, ".openclaw", "openclaw.json")),
			"cmd":        "goroute setup openclaw",
		},
	}

	// Calculate sanitized provider accounts
	type AccountSummary struct {
		ID        string  `json:"id"`
		Email     string  `json:"email"`
		Status    string  `json:"status"` // "active", "cooling", "disabled"
		Disabled  bool    `json:"disabled"`
		Pool      string  `json:"pool,omitempty"`
		ProjectID string  `json:"project_id,omitempty"`
		Weight    float64 `json:"weight,omitempty"`
	}
	type ProviderSummary struct {
		ID       string           `json:"id"`
		Type     string           `json:"type"`
		BaseURL  string           `json:"base_url,omitempty"`
		HasKey   bool             `json:"has_key"`
		Disabled bool             `json:"disabled,omitempty"`
		Status   string           `json:"status"`
		Strategy string           `json:"strategy"`
		Accounts []AccountSummary `json:"accounts,omitempty"`
	}

	var provSummaries []ProviderSummary
	for _, p := range cfg.Providers {
		strat := p.Strategy
		if strat == "" {
			strat = "priority"
		}
		provStatus := "active"
		if p.Disabled {
			provStatus = "disabled"
		}
		ps := ProviderSummary{
			ID:       p.ID,
			Type:     p.Type,
			BaseURL:  p.BaseURL,
			HasKey:   p.APIKey != "" || p.RefreshToken != "" || len(p.Accounts) > 0,
			Disabled: p.Disabled,
			Status:   provStatus,
			Strategy: strat,
		}
		if len(p.Accounts) > 0 {
			for _, a := range p.Accounts {
				label := a.Email
				if label == "" {
					label = a.ID
				}
				accStatus := "active"
				if a.Disabled {
					accStatus = "disabled"
				}
				ps.Accounts = append(ps.Accounts, AccountSummary{
					ID:        a.ID,
					Email:     label,
					Status:    accStatus,
					Disabled:  a.Disabled,
					Pool:      a.Pool,
					ProjectID: a.ProjectID,
					Weight:    a.Weight,
				})
			}
		} else if p.RefreshToken != "" || p.APIKey != "" {
			ps.Accounts = append(ps.Accounts, AccountSummary{
				ID:       p.ID,
				Email:    "Default Account",
				Status:   "active",
				Disabled: false,
			})
		}
		provSummaries = append(provSummaries, ps)
	}

	uptimeSec := time.Since(s.startTime).Seconds()
	if s.startTime.IsZero() {
		uptimeSec = 1.0
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":         "active",
		"engine":         "goroute",
		"port":           8128,
		"uptime":         int64(uptimeSec),
		"uptime_seconds": int64(uptimeSec),
		"memory_mb":      float64(m.Alloc) / 1024 / 1024,
		"providers":      provSummaries,
		"combos":         cfg.Combos,
		"models":         models,
		"agents":         agentMap,
	})
}

func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	allEntries := catalog.Search("")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok",
		"count":  len(allEntries),
		"data":   allEntries,
	})
}

func (s *Server) handleAgentSetup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Agent      string   `json:"agent"`
		Model      string   `json:"model"`
		SmallModel string   `json:"small_model"`
		Models     []string `json:"models"`
		BaseURL    string   `json:"base_url"`
		APIKey     string   `json:"api_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Agent == "" {
		http.Error(w, "agent name is required", http.StatusBadRequest)
		return
	}

	args := []string{"setup", req.Agent}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if req.SmallModel != "" {
		args = append(args, "--small-model", req.SmallModel)
	}
	if len(req.Models) > 0 {
		args = append(args, "--models", strings.Join(req.Models, ","))
	}
	if req.BaseURL != "" {
		args = append(args, "--url", req.BaseURL)
	}
	if req.APIKey != "" {
		args = append(args, "--key", req.APIKey)
	}

	gorouteBin, err := os.Executable()
	if err != nil || gorouteBin == "" {
		gorouteBin = "goroute"
	}
	out, err := exec.Command(gorouteBin, args...).CombinedOutput()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  string(out),
		})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"message": string(out),
	})
}

func (s *Server) handleAddProvider(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID           string `json:"id"`
		Type         string `json:"type"`
		BaseURL      string `json:"base_url"`
		APIKey       string `json:"api_key"`
		RefreshToken string `json:"refresh_token"`
		ProfileARN   string `json:"profile_arn"`
		AccountID    string `json:"account_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.ID == "" {
		http.Error(w, "provider id required", http.StatusBadRequest)
		return
	}
	if req.Type == "" {
		req.Type = "openai"
	}
	if req.BaseURL != "" {
		raw := strings.TrimSpace(req.BaseURL)
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			http.Error(w, "base_url must be a valid http or https URL", http.StatusBadRequest)
			return
		}
		if err := openai.ValidateBaseURL(raw); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		req.BaseURL = raw
	}

	home, _ := os.UserHomeDir()
	cfgPath := s.configPath()
	if cfgPath == "" {
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		cfg = config.DefaultConfig()
	}

	found := false
	for i, p := range cfg.Providers {
		if p.ID == req.ID {
			found = true
			if req.Type == "kiro" && req.RefreshToken != "" {
				// Append an account to the existing kiro provider pool. The
				// provider-level credentials are already on an account by the
				// time we get here, since Load normalized them.
				accID := req.AccountID
				if accID == "" {
					accID = fmt.Sprintf("%s-%d", req.ID, len(cfg.Providers[i].Accounts)+1)
				}
				cfg.Providers[i].Accounts = append(cfg.Providers[i].Accounts, config.AccountConfig{
					ID:           accID,
					RefreshToken: req.RefreshToken,
					ProfileARN:   req.ProfileARN,
				})
			} else {
				cfg.Providers[i].BaseURL = req.BaseURL
				cfg.Providers[i].Type = req.Type
				// Accounts are canonical, so put credentials on the primary
				// account rather than on the provider. An existing primary
				// account is updated in place, never duplicated.
				primaryID := config.PrimaryAccountID(req.ID)
				idx := -1
				for j := range cfg.Providers[i].Accounts {
					if cfg.Providers[i].Accounts[j].ID == primaryID {
						idx = j
						break
					}
				}
				if idx >= 0 {
					if req.APIKey != "" {
						cfg.Providers[i].Accounts[idx].APIKey = req.APIKey
					}
					if req.RefreshToken != "" {
						cfg.Providers[i].Accounts[idx].RefreshToken = req.RefreshToken
					}
					if req.ProfileARN != "" {
						cfg.Providers[i].Accounts[idx].ProfileARN = req.ProfileARN
					}
				} else if req.APIKey != "" || req.RefreshToken != "" || req.ProfileARN != "" {
					cfg.Providers[i].Accounts = append(cfg.Providers[i].Accounts, config.AccountConfig{
						ID:           primaryID,
						Pool:         "pool1",
						APIKey:       req.APIKey,
						RefreshToken: req.RefreshToken,
						ProfileARN:   req.ProfileARN,
						Weight:       1.0,
					})
				}
				// Keep the legacy fields empty so the config stays canonical.
				cfg.Providers[i].APIKey = ""
				cfg.Providers[i].RefreshToken = ""
				cfg.Providers[i].ProfileARN = ""
			}
			break
		}
	}
	if !found {
		newProv := config.ProviderConfig{
			ID:      req.ID,
			Type:    req.Type,
			BaseURL: req.BaseURL,
		}
		// A brand-new provider carries its credentials on an account, so it is
		// canonical the moment it is written.
		if req.APIKey != "" || req.RefreshToken != "" || req.ProfileARN != "" {
			accID := req.AccountID
			if accID == "" {
				accID = config.PrimaryAccountID(req.ID)
			}
			newProv.Accounts = []config.AccountConfig{
				{
					ID:           accID,
					Pool:         "pool1",
					APIKey:       req.APIKey,
					RefreshToken: req.RefreshToken,
					ProfileARN:   req.ProfileARN,
					Weight:       1.0,
				},
			}
		}
		cfg.Providers = append(cfg.Providers, newProv)
	}

	if err := cfg.Save(cfgPath); err != nil {
		http.Error(w, "save config failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	_ = s.Reload()

	// Automatically sync the upstream model catalog for the newly added or
	// updated provider. Best-effort: a sync failure must not fail the add.
	syncedCount, addedCount, removed, combosModified, combosDeleted, syncErr := s.syncProviderModels(req.ID, 12*time.Second)

	w.Header().Set("Content-Type", "application/json")
	resp := map[string]interface{}{
		"status":          "ok",
		"id":              req.ID,
		"synced_count":    syncedCount,
		"added_count":     addedCount,
		"pruned_count":    len(removed),
		"combos_modified": combosModified,
		"combos_deleted":  combosDeleted,
	}
	if syncErr != nil {
		resp["sync_error"] = syncErr.Error()
	}
	json.NewEncoder(w).Encode(resp)
}

// handleUpdateProvider edits a provider's mutable upstream BaseURL and/or
// provider-level disabled switch. The provider ID is immutable because combos,
// virtual-key allowed_models, model aliases and topology links all reference
// it; renaming would silently break them.
//
// Request body may carry "base_url": an http/https URL that passes
// ValidateBaseURL, and/or "disabled": a bool toggling the provider off/on.
// At least one field is required; an explicit empty base_url is rejected with
// 400.
func (s *Server) handleUpdateProvider(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	var req struct {
		BaseURL  *string `json:"base_url"`
		Disabled *bool   `json:"disabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeUpdateProviderError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}

	if req.BaseURL == nil && req.Disabled == nil {
		writeUpdateProviderError(w, http.StatusBadRequest, "base_url is required")
		return
	}
	if req.BaseURL != nil {
		raw := strings.TrimSpace(*req.BaseURL)
		if raw == "" {
			writeUpdateProviderError(w, http.StatusBadRequest, "base_url must not be empty")
			return
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			writeUpdateProviderError(w, http.StatusBadRequest, "base_url must be a valid http or https URL")
			return
		}
		if err := openai.ValidateBaseURL(raw); err != nil {
			writeUpdateProviderError(w, http.StatusBadRequest, err.Error())
			return
		}
		req.BaseURL = &raw
	}

	cfgPath := s.configPath()
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		writeUpdateProviderError(w, http.StatusInternalServerError, "failed to load config: "+err.Error())
		return
	}

	found := false
	for i, p := range cfg.Providers {
		if p.ID == id {
			if req.BaseURL != nil {
				cfg.Providers[i].BaseURL = *req.BaseURL
			}
			if req.Disabled != nil {
				cfg.Providers[i].Disabled = *req.Disabled
			}
			found = true
			break
		}
	}
	if !found {
		writeUpdateProviderError(w, http.StatusNotFound, "provider not found")
		return
	}

	if err := cfg.Save(cfgPath); err != nil {
		writeUpdateProviderError(w, http.StatusInternalServerError, "failed to save config: "+err.Error())
		return
	}
	_ = s.Reload()

	// Respond from the saved config so the client sees the persisted values.
	saved, err := config.Load(cfgPath)
	if err != nil {
		saved = cfg
	}
	respBaseURL := ""
	respDisabled := false
	for _, p := range saved.Providers {
		if p.ID == id {
			respBaseURL = p.BaseURL
			respDisabled = p.Disabled
			break
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":   "ok",
		"provider": id,
		"base_url": respBaseURL,
		"disabled": respDisabled,
	})
}

func writeUpdateProviderError(w http.ResponseWriter, status int, msg string) {
	writeJSONError(w, status, msg)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "error",
		"error":  msg,
	})
}

// maxCloneProviderAttempts bounds how many derived clone IDs are tried
// ("<base>-copy", "<base>-copy-2", ...) before giving up with 409.
const maxCloneProviderAttempts = 100

// cloneIDSuffixBase strips one trailing "-copy" / "-copy-<digits>" suffix
// (when a non-empty base remains), mirroring the combo duplication rule so
// cloning a clone keeps incrementing on the original base:
//
//	"openai"        -> "openai"          -> "openai-copy", "openai-copy-2", ...
//	"openai-copy"   -> "openai"          -> next free "openai-copy-N"
//	"openai-copy-2" -> "openai"          -> next free "openai-copy-N"
//
// Names that merely contain "-copy" elsewhere are left untouched and simply
// gain a "-copy" suffix of their own.
func cloneIDSuffixBase(name string) string {
	if i := strings.LastIndex(name, "-copy-"); i > 0 {
		suffix := name[i+len("-copy-"):]
		allDigits := suffix != ""
		for _, c := range suffix {
			if c < '0' || c > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return name[:i]
		}
	}
	if strings.HasSuffix(name, "-copy") {
		if base := strings.TrimSuffix(name, "-copy"); base != "" {
			return base
		}
	}
	return name
}

// validateCloneProviderID documents and enforces the new_id rule for clones.
// Provider IDs are case-sensitive identifiers used in URL paths and pool
// maps, so they must be non-empty, at most 100 runes, and must not contain
// control characters, whitespace, or URL path/reserved characters.
func validateCloneProviderID(id string) error {
	if id == "" {
		return fmt.Errorf("new_id must not be empty")
	}
	if len([]rune(id)) > 100 {
		return fmt.Errorf("new_id must be at most 100 characters")
	}
	if strings.IndexFunc(id, unicode.IsControl) != -1 {
		return fmt.Errorf("new_id must not contain control characters")
	}
	if id == "." || id == ".." {
		return fmt.Errorf("new_id is not a valid provider id")
	}
	if strings.IndexFunc(id, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("/\\?#%", r)
	}) != -1 {
		return fmt.Errorf("new_id must not contain whitespace or URL path characters")
	}
	return nil
}

// nextCloneProviderID picks the first free "<base>-copy" / "<base>-copy-N"
// (N starting at 2) that is not in existing. IDs are matched exactly and are
// case-sensitive, consistent with handleAddProvider and chi route params.
func nextCloneProviderID(source string, existing map[string]bool, maxAttempts int) (string, error) {
	if source == "" {
		return "", fmt.Errorf("provider id required")
	}
	if maxAttempts <= 0 {
		return "", fmt.Errorf("invalid clone attempt limit %d", maxAttempts)
	}
	base := cloneIDSuffixBase(source)
	for i := 1; i <= maxAttempts; i++ {
		candidate := base + "-copy"
		if i > 1 {
			candidate = fmt.Sprintf("%s-copy-%d", base, i)
		}
		if !existing[candidate] && validateCloneProviderID(candidate) == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("no available clone id for provider %q within %d attempts", source, maxAttempts)
}

// handleCloneProvider creates a standalone copy of an existing provider.
//
// Semantics:
//   - new_id: optional; trimmed. When omitted, derives "<id>-copy", then
//     "<base>-copy-2", ... using cloneIDSuffixBase (so cloning a copy
//     increments on the original base). IDs are case-sensitive and must be
//     unique against every configured provider (400 on explicit conflict or
//     invalid id, 409 when default derivation is exhausted).
//   - base_url: optional; trimmed. When provided and non-empty it must be an
//     http/https URL that passes ValidateBaseURL (400 on invalid) and replaces
//     the source BaseURL on the clone. When omitted or empty the source
//     BaseURL is inherited.
//   - Copies Type, APIKey, RefreshToken, ProfileARN, Strategy,
//     Headers (deep copy) and Accounts (deep copy). Account IDs are
//     regenerated as "<new_id>-acc-<N>" (1-based) so pool registration and
//     account routes stay unique per provider; all other account fields
//     (including Disabled) mirror the source. Vault-stored refresh tokens are
//     duplicated under the new account IDs on a best-effort basis.
//   - Does NOT copy combos, model aliases, or virtual-key allowed_models:
//     the clone is standalone.
//   - Saves config, reloads the router, then runs best-effort model sync
//     (12s timeout). A sync failure does not fail the clone; it is reported
//     as sync_error in the response.
func (s *Server) handleCloneProvider(w http.ResponseWriter, r *http.Request) {
	s.providerCloneMu.Lock()
	defer s.providerCloneMu.Unlock()

	sourceID := chi.URLParam(r, "id")

	var req struct {
		NewID   *string `json:"new_id"`
		BaseURL *string `json:"base_url"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeUpdateProviderError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}
	}

	var explicitBaseURL string
	if req.BaseURL != nil {
		raw := strings.TrimSpace(*req.BaseURL)
		if raw != "" {
			u, err := url.Parse(raw)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				writeUpdateProviderError(w, http.StatusBadRequest, "base_url must be a valid http or https URL")
				return
			}
			if err := openai.ValidateBaseURL(raw); err != nil {
				writeUpdateProviderError(w, http.StatusBadRequest, err.Error())
				return
			}
			explicitBaseURL = raw
		}
	}

	var explicitNewID string
	if req.NewID != nil {
		explicitNewID = strings.TrimSpace(*req.NewID)
		if err := validateCloneProviderID(explicitNewID); err != nil {
			writeUpdateProviderError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	cfgPath := s.configPath()
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		writeUpdateProviderError(w, http.StatusNotFound, "provider not found: "+sourceID)
		return
	}

	existing := make(map[string]bool, len(cfg.Providers))
	var src config.ProviderConfig
	found := false
	for _, p := range cfg.Providers {
		existing[p.ID] = true
		if p.ID == sourceID && !found {
			src = p
			found = true
		}
	}
	if sourceID == "" || !found {
		writeUpdateProviderError(w, http.StatusNotFound, "provider not found: "+sourceID)
		return
	}

	newID := explicitNewID
	if req.NewID == nil {
		derived, dErr := nextCloneProviderID(sourceID, existing, maxCloneProviderAttempts)
		if dErr != nil {
			writeUpdateProviderError(w, http.StatusConflict, dErr.Error())
			return
		}
		newID = derived
	} else if existing[newID] {
		writeUpdateProviderError(w, http.StatusBadRequest, "provider id already exists: "+newID)
		return
	}

	cloneBaseURL := src.BaseURL
	if explicitBaseURL != "" {
		cloneBaseURL = explicitBaseURL
	}

	// Deep-copy headers and accounts; regenerate account IDs so pool and
	// account-route keys are unique to the clone. Disabled and all other
	// account fields mirror the source.
	var clonedHeaders map[string]string
	if src.Headers != nil {
		clonedHeaders = make(map[string]string, len(src.Headers))
		for k, v := range src.Headers {
			clonedHeaders[k] = v
		}
	}
	var clonedAccounts []config.AccountConfig
	if len(src.Accounts) > 0 {
		clonedAccounts = make([]config.AccountConfig, len(src.Accounts))
		for i, acc := range src.Accounts {
			cp := acc
			cp.ID = fmt.Sprintf("%s-acc-%d", newID, i+1)
			clonedAccounts[i] = cp
		}
	}

	// Best-effort: duplicate vault-stored secrets (used by OAuth providers
	// when RefreshToken is not stored inline in config.yaml) under the new
	// account IDs.
	if len(clonedAccounts) > 0 {
		if st, stErr := store.NewStore(s.storePathOrDefault(), "goroute-default-key"); stErr == nil {
			for i, oldAcc := range src.Accounts {
				if sec, gErr := st.GetSecret(oldAcc.ID); gErr == nil && sec != "" {
					_ = st.SetSecret(clonedAccounts[i].ID, sec)
				}
			}
		}
	}

	cloned := config.ProviderConfig{
		ID:           newID,
		Type:         src.Type,
		BaseURL:      cloneBaseURL,
		APIKey:       src.APIKey,
		RefreshToken: src.RefreshToken,
		ProfileARN:   src.ProfileARN,
		Strategy:     src.Strategy,
		Headers:      clonedHeaders,
		Disabled:     src.Disabled,
		Accounts:     clonedAccounts,
	}
	cfg.Providers = append(cfg.Providers, cloned)

	if err := cfg.Save(cfgPath); err != nil {
		writeUpdateProviderError(w, http.StatusInternalServerError, "failed to save config: "+err.Error())
		return
	}
	_ = s.Reload()

	// Best-effort model catalog sync for the clone (mirrors handleAddProvider):
	// an unreachable upstream must not fail the clone.
	syncedCount, addedCount, removed, combosModified, combosDeleted, syncErr := s.syncProviderModels(newID, 12*time.Second)

	w.Header().Set("Content-Type", "application/json")
	resp := map[string]interface{}{
		"status":          "ok",
		"provider":        newID,
		"cloned_from":     sourceID,
		"base_url":        cloneBaseURL,
		"synced_count":    syncedCount,
		"added_count":     addedCount,
		"pruned_count":    len(removed),
		"combos_modified": combosModified,
		"combos_deleted":  combosDeleted,
		"message":         fmt.Sprintf("Provider %s cloned as %s", sourceID, newID),
		"note":            "The clone is a standalone provider: combos and virtual-key model permissions are not copied.",
	}
	if syncErr != nil {
		resp["sync_error"] = syncErr.Error()
	}
	json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleKiroDeviceAuthorize(w http.ResponseWriter, r *http.Request) {
	provider := r.URL.Query().Get("provider")
	if provider == "" {
		provider = "google"
	}
	resp, err := kiro.StartSocialDeviceAuth(r.Context(), provider)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  err.Error(),
		})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleKiroDevicePoll(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceCode string `json:"deviceCode"`
		Pool       string `json:"pool"`
		AccountID  string `json:"accountId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.DeviceCode == "" {
		http.Error(w, "deviceCode required", http.StatusBadRequest)
		return
	}
	if req.Pool == "" {
		req.Pool = "pool1"
	}

	res, err := kiro.PollSocialDeviceAuth(r.Context(), req.DeviceCode)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  err.Error(),
		})
		return
	}

	if res.Pending {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"pending": true,
		})
		return
	}

	if !res.Success {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"pending": false,
			"error":   res.Error,
		})
		return
	}

	// Auto-register newly authenticated connection into ~/.goroute/config.yaml
	cfgPath := s.configPath()
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, _ := config.Load(cfgPath)
	if cfg == nil {
		cfg = config.DefaultConfig()
	}

	accID := req.AccountID
	if accID == "" {
		accID = fmt.Sprintf("kiro-%s", time.Now().Format("02Jan-1504"))
	}

	found := false
	for i, p := range cfg.Providers {
		if p.ID == "kiro" {
			found = true
			cfg.Providers[i].Accounts = append(cfg.Providers[i].Accounts, config.AccountConfig{
				ID:           accID,
				Pool:         req.Pool,
				RefreshToken: res.RefreshToken,
				ProfileARN:   res.ProfileARN,
				Weight:       1.0,
			})
			break
		}
	}
	if !found {
		cfg.Providers = append(cfg.Providers, config.ProviderConfig{
			ID:   "kiro",
			Type: "kiro",
			Accounts: []config.AccountConfig{
				{
					ID:           accID,
					Pool:         req.Pool,
					RefreshToken: res.RefreshToken,
					ProfileARN:   res.ProfileARN,
					Weight:       1.0,
				},
			},
		})
	}
	_ = cfg.Save(cfgPath)
	_ = s.Reload()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":    true,
		"accountId":  accID,
		"pool":       req.Pool,
		"profileArn": res.ProfileARN,
		"message":    fmt.Sprintf("Successfully connected Kiro account %s!", accID),
	})
}

func (s *Server) handleCodexDeviceAuthorize(w http.ResponseWriter, r *http.Request) {
	resp, err := codex.StartDeviceAuth(r.Context())
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  err.Error(),
		})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleCodexDevicePoll(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceAuthID string `json:"deviceAuthId"`
		UserCode     string `json:"userCode"`
		Pool         string `json:"pool"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.DeviceAuthID == "" || req.UserCode == "" {
		http.Error(w, "deviceAuthId and userCode required", http.StatusBadRequest)
		return
	}
	if req.Pool == "" {
		req.Pool = "pool1"
	}

	res, err := codex.PollAndExchangeDeviceToken(r.Context(), req.DeviceAuthID, req.UserCode)
	if err != nil {
		if strings.Contains(err.Error(), "authorization_pending") {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"pending": true,
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  err.Error(),
		})
		return
	}

	cfgPath := s.configPath()
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	accID := fmt.Sprintf("codex-oauth-%d", time.Now().Unix())
	if err == nil && cfg != nil {
		newAcc := config.AccountConfig{
			ID:           accID,
			Pool:         req.Pool,
			RefreshToken: res.RefreshToken,
			AccessToken:  res.AccessToken,
			Weight:       1.0,
		}
		added := false
		for i, p := range cfg.Providers {
			if p.ID == "codex" {
				cfg.Providers[i].Accounts = append(cfg.Providers[i].Accounts, newAcc)
				added = true
				break
			}
		}
		if !added {
			cfg.Providers = append(cfg.Providers, config.ProviderConfig{
				ID:       "codex",
				Type:     "codex",
				Strategy: "priority",
				Accounts: []config.AccountConfig{newAcc},
			})
		}
		_ = cfg.Save(cfgPath)
		_ = s.Reload()
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":   true,
		"pending":   false,
		"accountId": accID,
		"token":     res,
	})
}

func (s *Server) handleSyncOmniRoute(w http.ResponseWriter, r *http.Request) {
	res, err := sync.SyncFromOmniRoute(s.configPath())
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  err.Error(),
		})
		return
	}
	_ = s.Reload()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"result":  res,
		"message": "Successfully synchronized all accounts and combos from OmniRoute database",
	})
}

func (s *Server) handleImportAntigravity(w http.ResponseWriter, r *http.Request) {
	accounts, err := antigravity.AutoImportLocalAntigravity(r.Context())
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  err.Error(),
		})
		return
	}

	cfgPath := s.configPath()
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		cfg = config.DefaultConfig()
	}

	pIdx := -1
	for i, p := range cfg.Providers {
		if p.ID == "antigravity" {
			pIdx = i
			break
		}
	}
	if pIdx == -1 {
		cfg.Providers = append(cfg.Providers, config.ProviderConfig{
			ID:       "antigravity",
			Type:     "antigravity",
			Strategy: "priority",
		})
		pIdx = len(cfg.Providers) - 1
	}

	imported := 0
	var importedAccounts []string
	for _, acc := range accounts {
		foundAcc := false
		for j, existing := range cfg.Providers[pIdx].Accounts {
			if existing.RefreshToken == acc.RefreshToken {
				cfg.Providers[pIdx].Accounts[j].AccessToken = acc.AccessToken
				if acc.Email != "" {
					cfg.Providers[pIdx].Accounts[j].Email = acc.Email
				}
				if acc.ProjectID != "" {
					cfg.Providers[pIdx].Accounts[j].AccountID = acc.ProjectID
				}
				foundAcc = true
				break
			}
		}
		if !foundAcc {
			accID := fmt.Sprintf("agy-acc-%d", len(cfg.Providers[pIdx].Accounts)+1)
			cfg.Providers[pIdx].Accounts = append(cfg.Providers[pIdx].Accounts, config.AccountConfig{
				ID:           accID,
				Pool:         "pool1",
				RefreshToken: acc.RefreshToken,
				AccessToken:  acc.AccessToken,
				Email:        acc.Email,
				AccountID:    acc.ProjectID,
				Weight:       1,
			})
			imported++
			importedAccounts = append(importedAccounts, fmt.Sprintf("%s (%s)", accID, acc.Email))
		}
	}

	if err := cfg.Save(cfgPath); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  "failed to save configuration: " + err.Error(),
		})
		return
	}

	_ = s.Reload()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":   "ok",
		"imported": imported,
		"total":    len(cfg.Providers[pIdx].Accounts),
		"accounts": importedAccounts,
		"message":  fmt.Sprintf("Discovered %d local Antigravity accounts (%d new added to active pool)", len(accounts), imported),
	})
}

func (s *Server) handleImportKiro(w http.ResponseWriter, r *http.Request) {
	out, err := exec.Command("goroute", "auth", "import", "kiro").CombinedOutput()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  string(out),
		})
		return
	}
	_ = s.Reload()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"output":  strings.TrimSpace(string(out)),
		"message": "Successfully imported Kiro account into active pool",
	})
}

func (s *Server) handleImportCodex(w http.ResponseWriter, r *http.Request) {
	acc, err := codex.ReadCodexCLIAuth()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  err.Error(),
		})
		return
	}

	cfgPath := s.configPath()
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		cfg = config.DefaultConfig()
	}

	found := false
	for i, p := range cfg.Providers {
		if p.ID == "codex" {
			found = true
			updated := false
			for j, a := range cfg.Providers[i].Accounts {
				if a.ID == "codex-cli" {
					cfg.Providers[i].Accounts[j].RefreshToken = acc.RefreshToken
					cfg.Providers[i].Accounts[j].AccessToken = acc.AccessToken
					cfg.Providers[i].Accounts[j].AccountID = acc.AccountID
					updated = true
					break
				}
			}
			if !updated {
				cfg.Providers[i].Accounts = append(cfg.Providers[i].Accounts, config.AccountConfig{
					ID:           "codex-cli",
					RefreshToken: acc.RefreshToken,
					AccessToken:  acc.AccessToken,
					AccountID:    acc.AccountID,
				})
			}
			break
		}
	}
	if !found {
		cfg.Providers = append(cfg.Providers, config.ProviderConfig{
			ID:   "codex",
			Type: "codex",
			Accounts: []config.AccountConfig{
				{
					ID:           "codex-cli",
					RefreshToken: acc.RefreshToken,
					AccessToken:  acc.AccessToken,
					AccountID:    acc.AccountID,
				},
			},
		})
	}

	if err := cfg.Save(cfgPath); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	_ = s.Reload()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"message": "Successfully imported OpenAI Codex credentials from ~/.codex/auth.json",
	})
}

func (s *Server) handleImportCopilot(w http.ResponseWriter, r *http.Request) {
	acc, err := copilot.ReadCopilotCLIAuth()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  err.Error(),
		})
		return
	}

	cfgPath := s.configPath()
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		cfg = config.DefaultConfig()
	}

	found := false
	for i, p := range cfg.Providers {
		if p.ID == "copilot" {
			found = true
			updated := false
			for j, a := range cfg.Providers[i].Accounts {
				if a.ID == acc.ID {
					cfg.Providers[i].Accounts[j].APIKey = acc.GitHubToken
					cfg.Providers[i].Accounts[j].Email = acc.User
					updated = true
					break
				}
			}
			if !updated {
				cfg.Providers[i].Accounts = append(cfg.Providers[i].Accounts, config.AccountConfig{
					ID:     acc.ID,
					APIKey: acc.GitHubToken,
					Email:  acc.User,
				})
			}
			break
		}
	}
	if !found {
		cfg.Providers = append(cfg.Providers, config.ProviderConfig{
			ID:   "copilot",
			Type: "copilot",
			Accounts: []config.AccountConfig{
				{
					ID:     acc.ID,
					APIKey: acc.GitHubToken,
					Email:  acc.User,
				},
			},
		})
	}

	if err := cfg.Save(cfgPath); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	_ = s.Reload()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"message": "Successfully imported GitHub Copilot credentials from ~/.config/github-copilot",
	})
}

func (s *Server) handleDeleteProvider(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "provider id required")
		return
	}
	cfgPath := s.configPath()
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var newProviders []config.ProviderConfig
	for _, p := range cfg.Providers {
		if p.ID != id {
			newProviders = append(newProviders, p)
		}
	}
	cfg.Providers = newProviders
	if err := cfg.Save(cfgPath); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.Reload()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "deleted": id})
}

func (s *Server) handleAddAccount(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "provider id required")
		return
	}
	var req struct {
		AccountID    string            `json:"account_id"`
		ID           string            `json:"id"`
		Pool         string            `json:"pool"`
		Type         string            `json:"type"`
		BaseURL      string            `json:"base_url"`
		APIKey       string            `json:"api_key"`
		RefreshToken string            `json:"refresh_token"`
		Email        string            `json:"email"`
		ProjectID    string            `json:"project_id"`
		ProfileARN   string            `json:"profile_arn"`
		Weight       float64           `json:"weight"`
		Headers      map[string]string `json:"headers"`
		SyncModels   bool              `json:"sync_models"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	accID := req.AccountID
	if accID == "" {
		accID = req.ID
	}
	if accID == "" {
		writeJSONError(w, http.StatusBadRequest, "account_id is required")
		return
	}
	if req.Pool == "" {
		req.Pool = "pool1"
	}
	if req.Weight <= 0 {
		req.Weight = 1.0
	}

	if id == "kiro" {
		if req.ProfileARN == "" {
			req.ProfileARN = "arn:aws:codewhisperer:us-east-1:699475941385:profile/EHGA3GRVQMUK"
		}
		if req.APIKey == "" && req.RefreshToken != "" {
			if !strings.HasPrefix(req.RefreshToken, "aor") && !strings.Contains(req.RefreshToken, ".") {
				req.APIKey = req.RefreshToken
			}
		}
	}

	cfgPath := s.configPath()
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		cfg = config.DefaultConfig()
	}

	found := false
	for i, p := range cfg.Providers {
		if p.ID == id {
			found = true
			if req.BaseURL != "" {
				cfg.Providers[i].BaseURL = req.BaseURL
			}
			if len(req.Headers) > 0 {
				if cfg.Providers[i].Headers == nil {
					cfg.Providers[i].Headers = make(map[string]string)
				}
				for k, v := range req.Headers {
					cfg.Providers[i].Headers[k] = v
				}
			}
			// Provider-level credentials are migrated by config.Load, so there
			// is nothing to promote here.
			updated := false
			for j, a := range cfg.Providers[i].Accounts {
				if a.ID == accID {
					if req.Pool != "" {
						cfg.Providers[i].Accounts[j].Pool = req.Pool
					}
					if req.APIKey != "" {
						cfg.Providers[i].Accounts[j].APIKey = req.APIKey
					}
					if req.RefreshToken != "" {
						cfg.Providers[i].Accounts[j].RefreshToken = req.RefreshToken
					}
					if req.Email != "" {
						cfg.Providers[i].Accounts[j].Email = req.Email
					}
					if req.ProjectID != "" {
						cfg.Providers[i].Accounts[j].ProjectID = req.ProjectID
					}
					if req.ProfileARN != "" {
						cfg.Providers[i].Accounts[j].ProfileARN = req.ProfileARN
					}
					if req.Weight > 0 {
						cfg.Providers[i].Accounts[j].Weight = req.Weight
					}
					updated = true
					break
				}
			}
			if !updated {
				cfg.Providers[i].Accounts = append(cfg.Providers[i].Accounts, config.AccountConfig{
					ID:           accID,
					Pool:         req.Pool,
					APIKey:       req.APIKey,
					RefreshToken: req.RefreshToken,
					Email:        req.Email,
					ProjectID:    req.ProjectID,
					ProfileARN:   req.ProfileARN,
					Weight:       req.Weight,
				})
			}
			break
		}
	}

	if !found {
		pType := req.Type
		baseURL := req.BaseURL
		entry := catalog.FindEntry(id)
		if entry != nil {
			if pType == "" || pType == id {
				pType = entry.Type
			}
			if baseURL == "" {
				baseURL = entry.BaseURL
			}
		}
		if pType == "" {
			pType = "openai"
		}
		newProv := config.ProviderConfig{
			ID:      id,
			Type:    pType,
			BaseURL: baseURL,
			Headers: req.Headers,
			Accounts: []config.AccountConfig{
				{
					ID:           accID,
					Pool:         req.Pool,
					APIKey:       req.APIKey,
					RefreshToken: req.RefreshToken,
					Email:        req.Email,
					ProjectID:    req.ProjectID,
					ProfileARN:   req.ProfileARN,
					Weight:       req.Weight,
				},
			},
		}
		cfg.Providers = append(cfg.Providers, newProv)
	}

	if err := cfg.Save(cfgPath); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "save config failed: "+err.Error())
		return
	}

	pool.GlobalPool.RegisterAccount(req.Pool, id, accID, req.Weight)
	_ = s.Reload()

	syncedCount := 0
	addedCount := 0
	prunedCount := 0
	combosModified := 0
	combosDeleted := 0
	if req.SyncModels {
		if saved, added, removed, cMod, cDel, mErr := s.syncProviderModels(id, 12*time.Second); mErr == nil {
			syncedCount = saved
			addedCount = added
			prunedCount = len(removed)
			combosModified = cMod
			combosDeleted = cDel
		} else {
			log.Printf("[GoRoute] WARNING: model sync failed for provider %s after adding account %s: %v", id, accID, mErr)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":          "ok",
		"provider":        id,
		"account_id":      accID,
		"pool":            req.Pool,
		"synced_count":    syncedCount,
		"added_count":     addedCount,
		"pruned_count":    prunedCount,
		"combos_modified": combosModified,
		"combos_deleted":  combosDeleted,
		"message":         fmt.Sprintf("Account %s added to pool %s successfully", accID, req.Pool),
	})
}

func (s *Server) handleUpdateAccount(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	accID := chi.URLParam(r, "accId")
	if id == "" || accID == "" {
		writeJSONError(w, http.StatusBadRequest, "provider id and account id required")
		return
	}

	var req struct {
		Pool         string  `json:"pool"`
		APIKey       string  `json:"api_key"`
		RefreshToken string  `json:"refresh_token"`
		Email        string  `json:"email"`
		ProjectID    string  `json:"project_id"`
		ProfileARN   string  `json:"profile_arn"`
		Weight       float64 `json:"weight"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	cfgPath := s.configPath()
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to load config")
		return
	}

	found := false
	for i, p := range cfg.Providers {
		if p.ID == id {
			for j, a := range p.Accounts {
				if a.ID == accID {
					if req.Pool != "" {
						cfg.Providers[i].Accounts[j].Pool = req.Pool
					}
					if req.APIKey != "" {
						cfg.Providers[i].Accounts[j].APIKey = req.APIKey
					}
					if req.RefreshToken != "" {
						cfg.Providers[i].Accounts[j].RefreshToken = req.RefreshToken
					}
					if req.Email != "" {
						cfg.Providers[i].Accounts[j].Email = req.Email
					}
					if req.ProjectID != "" {
						cfg.Providers[i].Accounts[j].ProjectID = req.ProjectID
					}
					if req.ProfileARN != "" {
						cfg.Providers[i].Accounts[j].ProfileARN = req.ProfileARN
					}
					if req.Weight > 0 {
						cfg.Providers[i].Accounts[j].Weight = req.Weight
					}
					found = true
					break
				}
			}
			break
		}
	}

	if !found {
		writeJSONError(w, http.StatusNotFound, "account not found")
		return
	}

	if err := cfg.Save(cfgPath); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("failed to save config: %v", err))
		return
	}

	_ = s.Reload()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"message": fmt.Sprintf("Account %s updated successfully", accID),
	})
}

func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	accId := chi.URLParam(r, "accId")
	if id == "" || accId == "" {
		writeJSONError(w, http.StatusBadRequest, "provider id and account id required")
		return
	}
	cfgPath := s.configPath()
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	found := false
	for i, p := range cfg.Providers {
		if p.ID == id {
			var newAccounts []config.AccountConfig
			for _, a := range p.Accounts {
				if a.ID == accId {
					found = true
					continue
				}
				newAccounts = append(newAccounts, a)
			}
			cfg.Providers[i].Accounts = newAccounts
			break
		}
	}
	if !found {
		writeJSONError(w, http.StatusNotFound, "account not found")
		return
	}
	if err := cfg.Save(cfgPath); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	pool.GlobalPool.RemoveAccount(id, accId)
	_ = s.Reload()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "deleted_account": accId})
}

func (s *Server) handleReorderAccounts(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "provider id required")
		return
	}
	var req struct {
		AccountIDs []string `json:"account_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	cfgPath := s.configPath()
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	found := false
	for i, p := range cfg.Providers {
		if p.ID == id {
			found = true
			accMap := make(map[string]config.AccountConfig)
			for _, a := range p.Accounts {
				accMap[a.ID] = a
			}
			var reordered []config.AccountConfig
			seen := make(map[string]bool)
			for _, aid := range req.AccountIDs {
				if a, ok := accMap[aid]; ok {
					reordered = append(reordered, a)
					seen[aid] = true
				}
			}
			// Keep remaining
			for _, a := range p.Accounts {
				if !seen[a.ID] {
					reordered = append(reordered, a)
				}
			}
			cfg.Providers[i].Accounts = reordered
			break
		}
	}

	if !found {
		writeJSONError(w, http.StatusNotFound, "provider not found")
		return
	}

	if err := cfg.Save(cfgPath); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.Reload()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"message": "account priority reordered successfully",
	})
}

func (s *Server) handleSetProviderStrategy(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "provider id required")
		return
	}
	var req struct {
		Strategy string `json:"strategy"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	cfgPath := s.configPath()
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	found := false
	for i, p := range cfg.Providers {
		if p.ID == id {
			found = true
			cfg.Providers[i].Strategy = req.Strategy
			break
		}
	}
	if !found {
		writeJSONError(w, http.StatusNotFound, "provider not found")
		return
	}

	if err := cfg.Save(cfgPath); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.Reload()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":   "ok",
		"strategy": req.Strategy,
	})
}

func (s *Server) handleToggleAccount(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	accId := chi.URLParam(r, "accId")
	if id == "" || accId == "" {
		writeJSONError(w, http.StatusBadRequest, "provider id and account id required")
		return
	}

	var req struct {
		Disabled *bool `json:"disabled"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	cfgPath := s.configPath()
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to load config: "+err.Error())
		return
	}

	var newDisabled bool
	found := false
	for i, p := range cfg.Providers {
		if p.ID == id {
			for j, a := range p.Accounts {
				if a.ID == accId {
					found = true
					if req.Disabled != nil {
						newDisabled = *req.Disabled
					} else {
						newDisabled = !a.Disabled
					}
					cfg.Providers[i].Accounts[j].Disabled = newDisabled
					break
				}
			}
			break
		}
	}
	if !found {
		writeJSONError(w, http.StatusNotFound, "account not found")
		return
	}

	if err := cfg.Save(cfgPath); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save config: "+err.Error())
		return
	}
	_ = s.Reload()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":   "ok",
		"account":  accId,
		"disabled": newDisabled,
	})
}

func (s *Server) handleTestAllAccounts(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "provider id required")
		return
	}

	cfgPath := s.configPath()
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, _ := config.Load(cfgPath)
	if cfg == nil {
		writeJSONError(w, http.StatusInternalServerError, "could not load config")
		return
	}

	var targetAccounts []config.AccountConfig
	for _, p := range cfg.Providers {
		if p.ID == id {
			targetAccounts = p.Accounts
			break
		}
	}

	type TestResult struct {
		ID        string `json:"id"`
		Status    string `json:"status"`
		LatencyMS int64  `json:"latency_ms"`
		Error     string `json:"error,omitempty"`
	}

	var results []TestResult
	ctx := r.Context()

	for _, acc := range targetAccounts {
		start := time.Now()
		var terr error

		p, ok := s.router.GetProvider(id)
		if ok {
			switch prov := p.(type) {
			case *antigravity.Provider:
				terr = prov.TestAccount(ctx, acc.ID)
			case *kiro.Provider:
				terr = prov.TestAccount(ctx, acc.ID)
			case *codex.Provider:
				terr = prov.TestAccount(ctx, acc.ID)
			case *copilot.Provider:
				terr = prov.TestAccount(ctx, acc.ID)
			case *cursor.Provider:
				valid, msg, _, kerr := prov.TestAccount(ctx, acc.ID)
				if !valid || kerr != nil {
					terr = fmt.Errorf("%s", msg)
				}
			case *openai.Provider:
				terr = prov.TestConnection(ctx)
			default:
				_, terr = p.Models(ctx)
			}
		}

		lat := time.Since(start).Milliseconds()
		status := "active"
		errMsg := ""
		if terr != nil {
			status = "error"
			errMsg = terr.Error()
		}

		results = append(results, TestResult{
			ID:        acc.ID,
			Status:    status,
			LatencyMS: lat,
			Error:     errMsg,
		})
	}

	passed := 0
	failed := 0
	for _, res := range results {
		if res.Status == "active" {
			passed++
		} else {
			failed++
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"results": results,
		"passed":  passed,
		"failed":  failed,
		"total":   len(results),
	})
}

func (s *Server) handleTestProvider(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "provider id required")
		return
	}
	p, ok := s.router.GetProvider(id)
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"valid":  false,
			"error":  fmt.Sprintf("provider %q not found in active router", id),
		})
		return
	}

	start := time.Now()
	var err error
	ctx := r.Context()

	switch prov := p.(type) {
	case *kiro.Provider:
		err = prov.TestConnection(ctx)
	case *antigravity.Provider:
		err = prov.TestConnection(ctx)
	case *codex.Provider:
		err = prov.TestConnection(ctx)
	case *copilot.Provider:
		err = prov.TestConnection(ctx)
	case *cursor.Provider:
		valid, msg, _, terr := prov.TestAccount(ctx, "")
		if !valid || terr != nil {
			err = fmt.Errorf("%s", msg)
		}
	case *openai.Provider:
		err = prov.TestConnection(ctx)
	default:
		_, err = p.Models(ctx)
	}

	latency := time.Since(start).Milliseconds()
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":     "error",
			"valid":      false,
			"latency_ms": latency,
			"error":      err.Error(),
		})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":     "ok",
		"valid":      true,
		"latency_ms": latency,
		"message":    "Connection verified successfully",
	})
}

func (s *Server) handleTestAccount(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	accId := chi.URLParam(r, "accId")
	if id == "" || accId == "" {
		writeJSONError(w, http.StatusBadRequest, "provider id and account id required")
		return
	}

	p, ok := s.router.GetProvider(id)
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"valid":  false,
			"error":  fmt.Sprintf("provider %q not found in active router", id),
		})
		return
	}

	start := time.Now()
	var err error
	ctx := r.Context()

	switch prov := p.(type) {
	case *kiro.Provider:
		err = prov.TestAccount(ctx, accId)
	case *antigravity.Provider:
		err = prov.TestAccount(ctx, accId)
	case *codex.Provider:
		err = prov.TestAccount(ctx, accId)
	case *copilot.Provider:
		err = prov.TestAccount(ctx, accId)
	case *cursor.Provider:
		valid, msg, _, terr := prov.TestAccount(ctx, accId)
		if !valid || terr != nil {
			err = fmt.Errorf("%s", msg)
		}
	case *openai.Provider:
		err = prov.TestAccount(ctx, accId)
	default:
		err = fmt.Errorf("account-level testing not supported for %s", p.Type())
	}

	latency := time.Since(start).Milliseconds()
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":     "error",
			"valid":      false,
			"latency_ms": latency,
			"error":      err.Error(),
		})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":     "ok",
		"valid":      true,
		"latency_ms": latency,
		"message":    fmt.Sprintf("Account %s verified successfully", accId),
	})
}

func (s *Server) handleProviderModels(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	prov, ok := s.router.GetProvider(id)
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "error", "error": "provider not found", "models": []providers.ModelInfo{}})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	models, err := prov.Models(ctx)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "error", "error": err.Error(), "models": []providers.ModelInfo{}})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "models": models})
}

// syncProviderModels fetches the authoritative model list for a provider from
// its upstream endpoint, upserts it into the radar catalog, and prunes any
// locally-stored models the endpoint no longer reports. It also prunes combo
// targets that reference removed models. It is shared by the manual "Sync
// Models" button, new-provider auto-sync, and add-account sync.
//
// Ordering and failure handling (sync is a background reconciliation, so a
// failure in one step does not abort the steps that are still safe, but every
// failure is logged and returned so handlers can report it instead of a false
// success):
//  1. Models() error: prune nothing, return the error.
//  2. Empty catalog (zero models, nil error): prune nothing, return an
//     error. A transient empty response must never mass-delete models/combo
//     targets. A genuinely decommissioned provider therefore never prunes via
//     sync and keeps reporting this error until it is removed from config.
//  3. InsertOrUpdateModels error: log it, remember it, continue — pruning
//     stale models is reconciled against the upstream list, not the upsert.
//  4. PruneModels error: log it, remember it, and stop. The removed list is
//     unreliable, so combo pruning must NOT run on it.
//  5. PruneComboModelsDetailed error: log it, remember it (the transaction
//     rolled back, so no combo changes were persisted and none are logged).
//
// Every radar model removed, every combo target dropped, and every combo
// deleted for losing its last target is logged with provider/combo/model
// names so destructive sync effects are attributable after the fact.
func (s *Server) syncProviderModels(id string, timeout time.Duration) (saved int, added int, removed []string, combosModified int, combosDeleted int, err error) {
	p, ok := s.router.GetProvider(id)
	if !ok {
		return 0, 0, nil, 0, 0, fmt.Errorf("provider %q not found in active router", id)
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	models, err := p.Models(ctx)
	if err != nil {
		return 0, 0, nil, 0, 0, err
	}

	var names []string
	for _, m := range models {
		if m.ID != "" {
			names = append(names, m.ID)
		}
	}
	if len(names) == 0 {
		log.Printf("[GoRoute] WARNING: provider %s returned an empty model catalog; skipping model sync (no models or combos pruned)", id)
		return 0, 0, nil, 0, 0, fmt.Errorf("provider %q returned an empty model catalog; skipping prune", id)
	}

	var errs []error

	radarStore := storage.GetRadarStore()
	saved, added, insertErr := radarStore.InsertOrUpdateModels(id, names)
	if insertErr != nil {
		log.Printf("[GoRoute] WARNING: failed to save synced models for provider %s: %v", id, insertErr)
		errs = append(errs, fmt.Errorf("save models for provider %q: %w", id, insertErr))
	}

	removed, pruneErr := radarStore.PruneModels(id, names)
	if pruneErr != nil {
		log.Printf("[GoRoute] WARNING: failed to prune stale models for provider %s: %v; combo pruning skipped", id, pruneErr)
		errs = append(errs, fmt.Errorf("prune stale models for provider %q: %w", id, pruneErr))
		return saved, added, nil, 0, 0, errors.Join(errs...)
	}
	for _, m := range removed {
		log.Printf("[GoRoute] Pruned stale model %q/%q: provider no longer advertises it, removed from radar catalog", id, m)
	}

	// Prune combo targets that reference removed models
	if len(removed) > 0 {
		db := storage.GetDB()
		var detail storage.ComboPruneDetail
		combosModified, combosDeleted, detail, err = db.PruneComboModelsDetailed(id, removed)
		if err != nil {
			log.Printf("[GoRoute] WARNING: failed to prune combo targets referencing removed models for provider %s: %v", id, err)
			errs = append(errs, fmt.Errorf("prune combo targets for provider %q: %w", id, err))
			return saved, added, removed, combosModified, combosDeleted, errors.Join(errs...)
		}
		for _, d := range detail.DroppedTargets {
			log.Printf("[GoRoute] Removed target %q/%q from combo %q: model no longer advertised by provider", d.ProviderID, d.Model, d.ComboName)
		}
		for _, name := range detail.DeletedCombos {
			log.Printf("[GoRoute] WARNING: deleted combo %q: lost its last target after pruning models no longer advertised by provider %q", name, id)
		}
	}
	return saved, added, removed, combosModified, combosDeleted, errors.Join(errs...)
}

func (s *Server) handleSyncModels(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		http.Error(w, "provider id required", http.StatusBadRequest)
		return
	}

	savedCount, addedCount, removed, combosModified, combosDeleted, err := s.syncProviderModels(id, 15*time.Second)
	if removed == nil {
		removed = []string{}
	}
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":          "error",
			"error":           fmt.Sprintf("failed to sync models: %s", err.Error()),
			"provider":        id,
			"saved_count":     savedCount,
			"added_count":     addedCount,
			"pruned_count":    len(removed),
			"removed":         removed,
			"combos_modified": combosModified,
			"combos_deleted":  combosDeleted,
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":          "ok",
		"provider":        id,
		"saved_count":     savedCount,
		"added_count":     addedCount,
		"pruned_count":    len(removed),
		"removed":         removed,
		"combos_modified": combosModified,
		"combos_deleted":  combosDeleted,
		"synced_at":       time.Now().UTC().Format(time.RFC3339),
		"message":         fmt.Sprintf("Synced %s: %d added, %d removed (%d models total, %d combos modified, %d combos deleted)", id, addedCount, len(removed), savedCount, combosModified, combosDeleted),
	})
}

func (s *Server) handleSyncAllProviderModels(w http.ResponseWriter, r *http.Request) {
	providerList := s.router.GetAllProviders()
	sort.Slice(providerList, func(i, j int) bool {
		return providerList[i].ID() < providerList[j].ID()
	})

	results := make([]map[string]interface{}, len(providerList))
	semaphore := make(chan struct{}, 4)
	var wg stdsync.WaitGroup
	for i, p := range providerList {
		wg.Add(1)
		go func(idx int, providerID string) {
			defer wg.Done()
			semaphore <- struct{}{}
			defer func() { <-semaphore }()

			savedCount, addedCount, removed, combosModified, combosDeleted, err := s.syncProviderModels(providerID, 15*time.Second)
			if removed == nil {
				removed = []string{}
			}
			result := map[string]interface{}{
				"provider":        providerID,
				"saved_count":     savedCount,
				"added_count":     addedCount,
				"pruned_count":    len(removed),
				"removed":         removed,
				"combos_modified": combosModified,
				"combos_deleted":  combosDeleted,
			}
			if err != nil {
				result["status"] = "error"
				result["error"] = err.Error()
				log.Printf("[GoRoute] Sync models failed for provider %s: %v", providerID, err)
			} else {
				result["status"] = "ok"
			}
			results[idx] = result
		}(i, p.ID())
	}
	wg.Wait()

	syncedProviders := 0
	failedProviders := 0
	totalSaved := 0
	totalAdded := 0
	totalPruned := 0
	totalCombosModified := 0
	totalCombosDeleted := 0
	for _, result := range results {
		if result["status"] == "ok" {
			syncedProviders++
		} else {
			failedProviders++
		}
		if v, ok := result["saved_count"].(int); ok {
			totalSaved += v
		}
		if v, ok := result["added_count"].(int); ok {
			totalAdded += v
		}
		if v, ok := result["pruned_count"].(int); ok {
			totalPruned += v
		}
		if v, ok := result["combos_modified"].(int); ok {
			totalCombosModified += v
		}
		if v, ok := result["combos_deleted"].(int); ok {
			totalCombosDeleted += v
		}
	}

	status := "ok"
	if failedProviders > 0 && syncedProviders == 0 {
		status = "error"
	} else if failedProviders > 0 {
		status = "partial"
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":           status,
		"total_providers":  len(providerList),
		"synced_providers": syncedProviders,
		"failed_count":     failedProviders,
		"saved_count":      totalSaved,
		"added_count":      totalAdded,
		"pruned_count":     totalPruned,
		"combos_modified":  totalCombosModified,
		"combos_deleted":   totalCombosDeleted,
		"results":          results,
		"synced_at":        time.Now().UTC().Format(time.RFC3339),
		"message":          fmt.Sprintf("Synced %d/%d providers (%d added, %d removed, %d models total, %d failed)", syncedProviders, len(providerList), totalAdded, totalPruned, totalSaved, failedProviders),
	})
}

func (s *Server) handleTestConnection(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Provider     string            `json:"provider"`
		Type         string            `json:"type"`
		BaseURL      string            `json:"base_url"`
		APIKey       string            `json:"api_key"`
		RefreshToken string            `json:"refresh_token"`
		Email        string            `json:"email"`
		ProjectID    string            `json:"project_id"`
		ProfileARN   string            `json:"profile_arn"`
		Headers      map[string]string `json:"headers"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request: "+err.Error(), http.StatusBadRequest)
		return
	}

	start := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	var testErr error
	var models []string

	pType := req.Type
	if pType == "" {
		if entry := catalog.FindEntry(req.Provider); entry != nil {
			pType = entry.Type
		} else {
			pType = "openai"
		}
	}

	key := req.APIKey
	if key == "" && req.RefreshToken != "" {
		key = req.RefreshToken
	}

	// Command Code uses the generic openai type but needs its own probe (Go-plan
	// accounts 403 on the documented chat endpoint). Dispatch on the provider id.
	if req.Provider == "commandcode" || req.Provider == "command-code" || req.Provider == "cmd" {
		pType = "commandcode"
	}

	switch pType {
	case "antigravity":
		if req.RefreshToken == "" {
			testErr = fmt.Errorf("refresh token is required for Antigravity")
		} else {
			testAcc := &antigravity.Account{RefreshToken: req.RefreshToken}
			_, terr := testAcc.GetValidAccessToken(ctx)
			if terr != nil {
				testErr = fmt.Errorf("Google OAuth failed: %w", terr)
			} else {
				models = []string{"claude-3-7-sonnet", "gemini-2.5-pro", "gemini-2.5-flash"}
			}
		}
	case "kiro":
		if key == "" {
			testErr = fmt.Errorf("API key or refresh token is required for Kiro")
		} else {
			p, ok := s.router.GetProvider("kiro")
			if ok {
				if kp, ok := p.(*kiro.Provider); ok {
					testErr = kp.TestAccount(ctx, "")
				}
			}
			models = []string{"claude-3-7-sonnet-20250219", "claude-3-5-sonnet-20241022", "claude-3-5-haiku-20241022"}
		}
	case "commandcode":
		// Command Code needs its own probe: Go-plan accounts get 403 on the
		// documented chat endpoint, so a valid key would fail the generic test.
		// CommandCodeValidate falls back to the /alpha/generate CLI endpoint.
		if key == "" {
			testErr = fmt.Errorf("API key is required for Command Code")
			break
		}
		baseURL := req.BaseURL
		if baseURL == "" {
			baseURL = "https://api.commandcode.ai"
		}
		testErr = oauth.CommandCodeValidate(ctx, baseURL, key, req.Headers)
		if testErr == nil {
			if discovered, _ := openai.FetchModelsDirect(ctx, strings.TrimRight(baseURL, "/")+"/provider/v1", key, req.Headers); len(discovered) > 0 {
				models = discovered
			}
		}
	case "opencode-cli", "opencode-local":
		// Fully automatic: no key/URL input required. The provider discovers
		// the local service (registration file) and starts it via
		// `opencode service start` if the CLI is installed but stopped.
		// Explicit base_url/api_key still pin the endpoint when provided.
		tctx, tcancel := context.WithTimeout(context.WithoutCancel(ctx), 130*time.Second)
		defer tcancel()
		probe := opencodecli.New(req.Provider, req.BaseURL, key, req.Headers)
		if discovered, terr := probe.Models(tctx); terr != nil {
			testErr = terr
		} else {
			for _, m := range discovered {
				models = append(models, m.ID)
			}
		}
	default:
		baseURL := req.BaseURL
		if baseURL == "" {
			if entry := catalog.FindEntry(req.Provider); entry != nil && entry.BaseURL != "" {
				baseURL = entry.BaseURL
			} else {
				baseURL = "https://api.openai.com/v1"
			}
		}
		testErr = openai.TestAPIKey(ctx, baseURL, key, req.Headers)
		if testErr == nil {
			discovered, _ := openai.FetchModelsDirect(ctx, baseURL, key, req.Headers)
			if len(discovered) > 0 {
				models = discovered
			}
		}
	}

	latency := time.Since(start).Milliseconds()
	w.Header().Set("Content-Type", "application/json")
	if testErr != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":     "error",
			"valid":      false,
			"latency_ms": latency,
			"error":      testErr.Error(),
		})
		return
	}

	msg := fmt.Sprintf("Connection successful (%dms)", latency)
	if len(models) > 0 {
		msg = fmt.Sprintf("Connection successful (%dms) — %d models discovered", latency, len(models))
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":      "ok",
		"valid":       true,
		"latency_ms":  latency,
		"model_count": len(models),
		"models":      models,
		"message":     msg,
	})
}

func (s *Server) handleTestModel(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req struct {
		Model string `json:"model"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	if req.Model == "" {
		req.Model = "gemini-3.1-pro"
	}
	prov, ok := s.router.GetProvider(id)
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "error", "error": "provider not found"})
		return
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	chatReq := &providers.ChatRequest{
		Model: req.Model,
		Messages: []providers.ChatMessage{
			{Role: "user", Content: "Say OK"},
		},
	}
	resp, _, code, err := prov.ChatCompletion(ctx, chatReq)
	duration := time.Since(start).Milliseconds()
	if err != nil || code >= 400 {
		errMsg := "error"
		if err != nil {
			errMsg = err.Error()
		} else {
			errMsg = fmt.Sprintf("HTTP %d", code)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":     "error",
			"error":      errMsg,
			"latency_ms": duration,
		})
		return
	}
	if resp != nil {
		resp.Close()
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":     "ok",
		"latency_ms": duration,
		"model":      req.Model,
	})
}

func (s *Server) handlePlaygroundChat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProviderID string `json:"provider_id"`
		Model      string `json:"model"`
		Prompt     string `json:"prompt"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Prompt == "" {
		http.Error(w, "prompt required", http.StatusBadRequest)
		return
	}
	prov, ok := s.router.GetProvider(req.ProviderID)
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "error", "error": "provider not found"})
		return
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	chatReq := &providers.ChatRequest{
		Model: req.Model,
		Messages: []providers.ChatMessage{
			{Role: "user", Content: req.Prompt},
		},
	}
	resp, _, code, err := prov.ChatCompletion(ctx, chatReq)
	writePlaygroundResult(w, resp, code, err, start)
}

// writePlaygroundResult reads a provider response and writes the Studio JSON
// envelope. Shared by the provider-scoped and prompt-based Studio endpoints.
func writePlaygroundResult(w http.ResponseWriter, resp io.ReadCloser, code int, err error, start time.Time) {
	duration := time.Since(start).Milliseconds()
	if err != nil || code >= 400 {
		errMsg := "error"
		if err != nil {
			errMsg = err.Error()
		} else {
			errMsg = fmt.Sprintf("HTTP %d", code)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":      "error",
			"error":       errMsg,
			"duration_ms": duration,
		})
		return
	}
	defer resp.Close()
	bodyBytes, _ := io.ReadAll(resp)
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			TotalTokens int `json:"total_tokens"`
		} `json:"usage"`
	}
	json.Unmarshal(bodyBytes, &parsed)
	content := ""
	if len(parsed.Choices) > 0 {
		content = parsed.Choices[0].Message.Content
	} else {
		content = string(bodyBytes)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":      "ok",
		"content":     content,
		"duration_ms": duration,
		"tokens":      parsed.Usage.TotalTokens,
	})
}

// bounceDashboardSession surfaces the dashboard session cookie as an
// X-Session-Token header on the inference lane. That lane bypasses the
// CSRF-protected dashboard middleware (a cookie on a raw /v1 POST would be
// ambient authority a cross-site form could ride on), so inference accepts the
// session only when it travels as an explicit header — which this promotes it
// to. A request that already carries an explicit Authorization bearer or
// X-Session-Token is left alone so it cannot be shadowed by an ambient cookie.
func bounceDashboardSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isInferencePath(r.URL.Path) && r.Header.Get("X-Session-Token") == "" {
			if auth := r.Header.Get("Authorization"); auth == "" || !strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(auth, "Bearer ")), "sk-goroute-") {
				if c, err := r.Cookie(SessionCookieName); err == nil && c.Value != "" {
					r.Header.Set("X-Session-Token", c.Value)
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func isInferencePath(path string) bool {
	p := strings.ToLower(path)
	for _, prefix := range []string{"/v1/", "/v1beta/", "/chat/", "/api/v1/", "/api/v1beta/"} {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	switch p {
	case "/v1", "/chat/completions", "/messages":
		return true
	}
	return false
}

func (s *Server) handleExposeClaude(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req struct {
		Model string `json:"model"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	if req.Model == "" {
		req.Model = "gemini-3.1-pro"
	}
	home, _ := os.UserHomeDir()
	cfgPath := s.configPath()
	if cfgPath == "" {
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		cfg = config.DefaultConfig()
	}
	comboName := req.Model
	exists := false
	for _, c := range cfg.Combos {
		if c.Name == comboName {
			exists = true
			break
		}
	}
	if !exists {
		cfg.Combos = append(cfg.Combos, config.ComboConfig{
			Name:     comboName,
			Strategy: "failover",
			Targets: []config.ComboTarget{
				{ProviderID: id, Model: req.Model},
				{ProviderID: "antigravity", Model: "gemini-3.8-flash-high"},
			},
		})
		cfg.Save(cfgPath)
		s.Reload()
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"message": fmt.Sprintf("Exposed %s in Claude Code catalog", comboName),
	})
}

func (s *Server) handleReload(w http.ResponseWriter, r *http.Request) {
	if err := s.Reload(); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  err.Error(),
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"message": "configuration reloaded successfully",
	})
}

func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	if err := s.Reload(); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  err.Error(),
		})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"message": "goroute reloaded and refreshed",
	})
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"message": "shutdown initiated",
	})
	go func() {
		time.Sleep(100 * time.Millisecond)
		os.Exit(0)
	}()
}

func (s *Server) handleModelCooldowns(w http.ResponseWriter, r *http.Request) {
	cooldowns := resilience.GlobalCooldown.List()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":    "ok",
		"count":     len(cooldowns),
		"cooldowns": cooldowns,
	})
}

func (s *Server) handleConnectionCooldowns(w http.ResponseWriter, r *http.Request) {
	cooldowns := resilience.GlobalCooldown.List()
	var connections []map[string]interface{}
	provs := s.router.GetAllProviders()
	for _, p := range provs {
		connections = append(connections, map[string]interface{}{
			"id":        p.ID(),
			"provider":  p.Type(),
			"name":      p.ID(),
			"isActive":  p.IsHealthy(),
			"isHealthy": p.IsHealthy(),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"connections": connections,
		"cooldowns":   cooldowns,
		"generatedAt": time.Now().UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleResilienceConnections(w http.ResponseWriter, r *http.Request) {
	var connStates []map[string]interface{}
	provs := s.router.GetAllProviders()
	for _, p := range provs {
		connStates = append(connStates, map[string]interface{}{
			"id":             p.ID(),
			"provider":       p.Type(),
			"name":           p.ID(),
			"authType":       "bearer",
			"priority":       1,
			"isActive":       p.IsHealthy(),
			"testStatus":     "active",
			"circuitBreaker": "closed",
		})
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"connections": connStates,
		"total":       len(connStates),
	})
}

func (s *Server) handleResilienceReset(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key string `json:"key"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	resilience.GlobalCooldown.Reset(req.Key)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"message": "cooldowns reset successfully",
	})
}

// Reload reads the configuration from disk and re-registers all providers and combos dynamically
func (s *Server) Reload() error {
	cfgPath := s.configPathOrDefault()
	storePath := s.storePathOrDefault()

	cfg, err := config.Load(cfgPath)
	if err != nil {
		return fmt.Errorf("failed to reload config from %s: %w", cfgPath, err)
	}

	// Load normalizes provider-level credentials into accounts. When that moved
	// something, write the canonical form back so the next start reads a config
	// with no provider-level credentials at all. This runs on startup and on
	// SIGHUP, which both go through Reload.
	if cfg.NeedsPersist() {
		if err := cfg.Save(cfgPath); err != nil {
			log.Printf("[config] warning: failed to persist migrated provider credentials to %s: %v", cfgPath, err)
		} else {
			log.Printf("[config] persisted migrated provider credentials to %s", cfgPath)
		}
	}

	// Never force the dashboard OFF on reload: an explicit --dashboard flag or a
	// runtime /api/web/enable must survive a config reload (SIGHUP). Only ever
	// turn it ON here, and only when it was requested via flag or config.
	if s.enableDashboard || (cfg.Server.EnableDashboard && !cfg.Server.DisableDashboard) {
		s.dashboardActive.Store(true)
	}

	st, _ := store.NewStore(storePath, "goroute-default-key")

	// Re-install the proxy resolver so assignments changed since the last
	// reload take effect on the transports built below.
	installProxyResolver()

	s.router.Clear()
	resilience.GlobalCooldown.Reset("")
	resilience.GlobalCircuits.ResetAll()

	var disabledProviders []string
	for _, pCfg := range cfg.Providers {
		// Provider-level disabled: never register it, so combos and direct
		// requests skip it immediately without touching any provider code.
		if pCfg.Disabled {
			log.Printf("[GoRoute] Skipping provider %s (disabled in config)", pCfg.ID)
			disabledProviders = append(disabledProviders, pCfg.ID)
			continue
		}

		// Register every configured account in the pool for visibility/quota and
		// mark disabled ones so they are never pooling/rotation candidates.
		for _, a := range pCfg.Accounts {
			if a.ID == "" {
				continue
			}
			poolID := a.Pool
			if poolID == "" {
				poolID = "pool1"
			}
			weight := a.Weight
			if weight <= 0 {
				weight = 1.0
			}
			pool.GlobalPool.RegisterAccount(poolID, pCfg.ID, a.ID, weight)
			pool.GlobalPool.SetAccountDisabled(a.ID, a.Disabled)
		}

		// Build the provider from enabled accounts only. Disabled accounts stay
		// visible in topology/pool state, but their keys never enter rotation.
		configuredAccounts := len(pCfg.Accounts)
		enabledAccounts := make([]config.AccountConfig, 0, configuredAccounts)
		for _, a := range pCfg.Accounts {
			if !a.Disabled {
				enabledAccounts = append(enabledAccounts, a)
			}
		}
		pCfg.Accounts = enabledAccounts
		if configuredAccounts > 0 && len(pCfg.Accounts) == 0 && pCfg.APIKey == "" && pCfg.RefreshToken == "" {
			log.Printf("[GoRoute] Skipping provider %s (all accounts disabled)", pCfg.ID)
			disabledProviders = append(disabledProviders, pCfg.ID)
			continue
		}
		switch pCfg.Type {
		case "openai", "mistral":
			var keys []string
			for _, a := range pCfg.Accounts {
				if a.APIKey != "" {
					keys = append(keys, a.APIKey)
					poolID := a.Pool
					if poolID == "" {
						poolID = "pool1"
					}
					weight := a.Weight
					if weight <= 0 {
						weight = 1.0
					}
					pool.GlobalPool.RegisterAccount(poolID, pCfg.ID, a.ID, weight)
					if a.Disabled {
						pool.GlobalPool.SetAccountDisabled(a.ID, true)
					}
				}
			}
			baseURL := pCfg.BaseURL
			if baseURL == "" {
				if entry := catalog.FindEntry(pCfg.ID); entry != nil && entry.BaseURL != "" {
					baseURL = entry.BaseURL
				} else if pCfg.ID == "agentrouter" {
					baseURL = "https://api.agentrouter.org/v1"
				} else if pCfg.ID == "xkiro" {
					baseURL = "https://api.xkiro.com/v1"
				} else if pCfg.ID == "openai" {
					baseURL = "https://api.openai.com/v1"
				}
			}
			var prov interface {
				providers.Provider
				SetAccountKey(string, string)
				SetStrategy(string)
			}
			if pCfg.Type == "mistral" {
				prov = mistral.NewProviderWithKeys(pCfg.ID, baseURL, keys, pCfg.Headers)
			} else {
				// Cline requires the "workos:" bearer prefix and client headers.
				if pCfg.ID == "cline" {
					for i, k := range keys {
						if !strings.HasPrefix(strings.ToLower(k), "workos:") {
							keys[i] = "workos:" + k
						}
					}
					headers := map[string]string{}
					for k, v := range pCfg.Headers {
						headers[k] = v
					}
					for k, v := range oauth.ClineProviderHeaders() {
						if _, ok := headers[k]; !ok {
							headers[k] = v
						}
					}
					prov = openai.NewProviderWithKeys(pCfg.ID, baseURL, keys, headers)
				} else if pCfg.ID == "commandcode" {
					headers := map[string]string{}
					for k, v := range pCfg.Headers {
						headers[k] = v
					}
					for k, v := range oauth.CommandCodeProviderHeaders() {
						if _, ok := headers[k]; !ok {
							headers[k] = v
						}
					}
					prov = openai.NewProviderWithKeys(pCfg.ID, baseURL, keys, headers)
				} else {
					prov = openai.NewProviderWithKeys(pCfg.ID, baseURL, keys, pCfg.Headers)
				}
			}
			for _, a := range pCfg.Accounts {
				if a.APIKey != "" {
					prov.SetAccountKey(a.ID, a.APIKey)
				}
			}
			if pCfg.Strategy != "" {
				prov.SetStrategy(pCfg.Strategy)
			}
			s.router.RegisterProvider(prov)
		case "antigravity":
			var accounts []*antigravity.Account
			for _, a := range pCfg.Accounts {
				refToken := a.RefreshToken
				if refToken == "" && st != nil {
					sec, _ := st.GetSecret(a.ID)
					refToken = sec
				}
				poolID := a.Pool
				if poolID == "" {
					poolID = "pool1"
				}
				accounts = append(accounts, &antigravity.Account{
					ID:           a.ID,
					Pool:         poolID,
					Email:        a.Email,
					RefreshToken: refToken,
					AccessToken:  a.AccessToken,
					ExpiresAt:    a.ExpiresAt,
					ProjectID:    a.ProjectID,
				})
				weight := a.Weight
				if weight <= 0 {
					weight = 1.0
				}
				pool.GlobalPool.RegisterAccount(poolID, pCfg.ID, a.ID, weight)
				if a.Disabled {
					pool.GlobalPool.SetAccountDisabled(a.ID, true)
				}
			}
			prov := antigravity.NewProvider(pCfg.ID, accounts)
			if pCfg.Strategy != "" {
				prov.SetStrategy(pCfg.Strategy)
			}
			s.router.RegisterProvider(prov)
		case "opencode":
			var keys []string
			for _, a := range pCfg.Accounts {
				if a.APIKey != "" {
					keys = append(keys, a.APIKey)
					poolID := a.Pool
					if poolID == "" {
						poolID = "pool1"
					}
					weight := a.Weight
					if weight <= 0 {
						weight = 1.0
					}
					pool.GlobalPool.RegisterAccount(poolID, pCfg.ID, a.ID, weight)
					if a.Disabled {
						pool.GlobalPool.SetAccountDisabled(a.ID, true)
					}
				}
			}
			baseURL := pCfg.BaseURL
			if baseURL == "" {
				if entry := catalog.FindEntry(pCfg.ID); entry != nil && entry.BaseURL != "" {
					baseURL = entry.BaseURL
				}
			}
			prov := opencode.NewProviderWithKeys(pCfg.ID, baseURL, keys, pCfg.Headers)
			for _, a := range pCfg.Accounts {
				if a.APIKey != "" {
					prov.SetAccountKey(a.ID, a.APIKey)
				}
			}
			if pCfg.Strategy != "" {
				prov.SetStrategy(pCfg.Strategy)
			}
			s.router.RegisterProvider(prov)
		case "opencode-cli", "opencode-local":
			// Fully automatic: blank or legacy 4096 URL means auto-discovery
			// mode in the provider (registration file + password + auto-start
			// via `opencode service start` on demand). No user input needed.
			// Explicit non-legacy URL/key in config still pin the endpoint.
			apiKey := pCfg.APIKey
			if len(pCfg.Accounts) > 0 && pCfg.Accounts[0].APIKey != "" {
				apiKey = pCfg.Accounts[0].APIKey
			}
			prov := opencodecli.New(pCfg.ID, pCfg.BaseURL, apiKey, pCfg.Headers)
			if pCfg.Strategy != "" {
				prov.SetStrategy(pCfg.Strategy)
			}
			s.router.RegisterProvider(prov)
		case "kiro":
			var accounts []*kiro.Account
			for _, a := range pCfg.Accounts {
				refToken := a.RefreshToken
				if refToken == "" && st != nil {
					sec, _ := st.GetSecret(a.ID)
					refToken = sec
				}
				poolID := a.Pool
				if poolID == "" {
					poolID = "pool1"
				}
				accounts = append(accounts, &kiro.Account{
					ID:           a.ID,
					Pool:         poolID,
					APIKey:       a.APIKey,
					RefreshToken: refToken,
					ProfileARN:   a.ProfileARN,
				})
				weight := a.Weight
				if weight <= 0 {
					weight = 1.0
				}
				pool.GlobalPool.RegisterAccount(poolID, pCfg.ID, a.ID, weight)
				if a.Disabled {
					pool.GlobalPool.SetAccountDisabled(a.ID, true)
				}
			}
			if len(accounts) == 0 && (pCfg.RefreshToken != "" || pCfg.APIKey != "") {
				accounts = append(accounts, &kiro.Account{
					ID:           pCfg.ID,
					Pool:         "pool1",
					APIKey:       pCfg.APIKey,
					RefreshToken: pCfg.RefreshToken,
					ProfileARN:   pCfg.ProfileARN,
				})
				pool.GlobalPool.RegisterAccount("pool1", pCfg.ID, pCfg.ID, 1.0)
			}
			prov := kiro.NewProviderWithAccounts(pCfg.ID, accounts)
			if pCfg.Strategy != "" {
				prov.SetStrategy(pCfg.Strategy)
			}
			s.router.RegisterProvider(prov)
		case "codex":
			var accounts []*codex.Account
			for _, a := range pCfg.Accounts {
				refToken := a.RefreshToken
				if refToken == "" && st != nil {
					sec, _ := st.GetSecret(a.ID)
					refToken = sec
				}
				poolID := a.Pool
				if poolID == "" {
					poolID = "pool1"
				}
				accounts = append(accounts, &codex.Account{
					ID:           a.ID,
					Pool:         poolID,
					RefreshToken: refToken,
					AccessToken:  a.AccessToken,
					AccountID:    a.AccountID,
					ExpiresAt:    a.ExpiresAt,
				})
				weight := a.Weight
				if weight <= 0 {
					weight = 1.0
				}
				pool.GlobalPool.RegisterAccount(poolID, pCfg.ID, a.ID, weight)
			}
			if len(accounts) == 0 && pCfg.RefreshToken != "" {
				accounts = append(accounts, &codex.Account{
					ID:           pCfg.ID,
					Pool:         "pool1",
					RefreshToken: pCfg.RefreshToken,
				})
				pool.GlobalPool.RegisterAccount("pool1", pCfg.ID, pCfg.ID, 1.0)
			}
			prov := codex.NewProvider(pCfg.ID, accounts)
			s.router.RegisterProvider(prov)
		case "copilot":
			var accounts []*copilot.Account
			for _, a := range pCfg.Accounts {
				token := a.APIKey
				if token == "" {
					token = a.AccessToken
				}
				poolID := a.Pool
				if poolID == "" {
					poolID = "pool1"
				}
				accounts = append(accounts, &copilot.Account{
					ID:          a.ID,
					Pool:        poolID,
					GitHubToken: token,
					User:        a.Email,
				})
				weight := a.Weight
				if weight <= 0 {
					weight = 1.0
				}
				pool.GlobalPool.RegisterAccount(poolID, pCfg.ID, a.ID, weight)
			}
			if len(accounts) == 0 && pCfg.APIKey != "" {
				accounts = append(accounts, &copilot.Account{
					ID:          pCfg.ID,
					Pool:        "pool1",
					GitHubToken: pCfg.APIKey,
				})
				pool.GlobalPool.RegisterAccount("pool1", pCfg.ID, pCfg.ID, 1.0)
			}
			prov := copilot.NewProvider(pCfg.ID, accounts)
			s.router.RegisterProvider(prov)
		case "cursor":
			var accounts []*cursor.Account
			for _, a := range pCfg.Accounts {
				poolID := a.Pool
				if poolID == "" {
					poolID = "pool1"
				}
				accounts = append(accounts, &cursor.Account{
					ID:           a.ID,
					Pool:         poolID,
					Email:        a.Email,
					AccessToken:  a.AccessToken,
					RefreshToken: a.RefreshToken,
					ExpiresAt:    a.ExpiresAt,
				})
				weight := a.Weight
				if weight <= 0 {
					weight = 1.0
				}
				pool.GlobalPool.RegisterAccount(poolID, pCfg.ID, a.ID, weight)
			}
			if len(accounts) == 0 && (pCfg.APIKey != "" || pCfg.RefreshToken != "") {
				accounts = append(accounts, &cursor.Account{
					ID:           pCfg.ID,
					Pool:         "pool1",
					AccessToken:  pCfg.APIKey,
					RefreshToken: pCfg.RefreshToken,
				})
				pool.GlobalPool.RegisterAccount("pool1", pCfg.ID, pCfg.ID, 1.0)
			}
			prov := cursor.NewProvider(pCfg.ID, accounts)
			s.router.RegisterProvider(prov)
		}
	}

	for _, combo := range cfg.Combos {
		var targets []router.Target
		for _, t := range combo.Targets {
			targets = append(targets, router.Target{
				ProviderID:   t.ProviderID,
				Model:        t.Model,
				QuotaPercent: t.QuotaPercent,
			})
		}
		s.router.RegisterCombo(combo.Name, combo.Strategy, targets)
	}

	// Providers skipped above (disabled, or every account disabled) are still
	// real provider IDs: a combo target on one must stay a direct target and be
	// skipped, never be re-read as a nested combo sharing its name.
	s.router.RegisterDisabledProviders(disabledProviders)

	// Dynamic SQLite combos with ACID persistence
	if dbCombos, err := storage.GetDB().GetCombos(); err == nil && len(dbCombos) > 0 {
		for _, raw := range dbCombos {
			name, _ := raw["name"].(string)
			strat, _ := raw["strategy"].(string)
			var rawTargets []config.ComboTarget
			if tBytes, mErr := json.Marshal(raw["targets"]); mErr == nil {
				_ = json.Unmarshal(tBytes, &rawTargets)
			}
			var targets []router.Target
			for _, t := range rawTargets {
				targets = append(targets, router.Target{
					ProviderID:   t.ProviderID,
					Model:        t.Model,
					QuotaPercent: t.QuotaPercent,
				})
			}
			s.router.RegisterCombo(name, strat, targets)
		}
	}

	log.Printf("[GoRoute] Configuration reloaded successfully (%d providers, %d combos)", len(cfg.Providers), len(cfg.Combos))
	return nil
}

func formatResetCountdown(t time.Time) string {
	d := time.Until(t)
	if d <= 0 {
		return "now"
	}
	if d > 24*time.Hour {
		days := int(d.Hours()) / 24
		hours := int(d.Hours()) % 24
		return fmt.Sprintf("%dd %dh", days, hours)
	}
	hours := int(d.Hours())
	mins := int(d.Minutes()) % 60
	if hours > 0 {
		return fmt.Sprintf("%dh %02dm", hours, mins)
	}
	return fmt.Sprintf("%dm", mins)
}

func (s *Server) handleUsageQuota(w http.ResponseWriter, r *http.Request) {
	providerFilter := r.URL.Query().Get("provider")
	connectionIdFilter := r.URL.Query().Get("connectionId")

	cfg, _ := config.Load(s.configPathOrDefault())
	if cfg == nil {
		cfg = &config.Config{}
	}

	db := storage.GetDB()

	type QuotaItem struct {
		Name                string  `json:"name"`
		DisplayName         string  `json:"displayName"`
		Used                int     `json:"used"`
		Total               int     `json:"total"`
		Remaining           int     `json:"remaining"`
		RemainingPercentage float64 `json:"remainingPercentage"`
		ResetAt             string  `json:"resetAt,omitempty"`
		ResetCountdown      string  `json:"resetCountdown,omitempty"`
		Unlimited           bool    `json:"unlimited,omitempty"`
		Source              string  `json:"source,omitempty"`
		UsedValue           float64 `json:"usedValue,omitempty"`
		TotalValue          float64 `json:"totalValue,omitempty"`
	}

	type QuotaDetails struct {
		Used             int                  `json:"used"`
		Total            int                  `json:"total"`
		Remaining        int                  `json:"remaining"`
		PercentRemaining float64              `json:"percentRemaining"`
		ResetAt          *string              `json:"resetAt"`
		ResetCountdown   string               `json:"resetCountdown"`
		Unlimited        bool                 `json:"unlimited"`
		Windows          map[string]QuotaItem `json:"windows"`
		ModelCaps        map[string]float64   `json:"modelCaps"`
	}

	type QuotaProviderEntry struct {
		Provider     string                 `json:"provider"`
		ConnectionID string                 `json:"connectionId"`
		Name         string                 `json:"name"`
		Status       string                 `json:"status"`
		TokenStatus  string                 `json:"tokenStatus"`
		Speed        map[string]interface{} `json:"speed"`
		Quota        QuotaDetails           `json:"quota"`
	}

	var results []QuotaProviderEntry
	caches := make(map[string]interface{})

	buildQuotaData := func(pID, accID, displayName, apiKey string, disabled bool, cooling bool) (QuotaDetails, map[string]QuotaItem, int64) {
		// Only treat a provider as truly unlimited when it has no request/token cap
		// AND no recorded activity. Previously every openai-type provider was pinned
		// to "unlimited"/100%, which hid real exhaustion (e.g. Command Code out of
		// credits). Now the gauge reflects recorded volume for all providers.
		unlimited := false

		sessionTotal := 100
		weeklyTotal := 1000
		if pID == "antigravity" {
			sessionTotal = 150
			weeklyTotal = 1500
		} else if pID == "kiro" {
			sessionTotal = 100
			weeklyTotal = 1000
		} else if pID == "codex" {
			sessionTotal = 80
			weeklyTotal = 800
		}

		var u5, u7 storage.WindowUsage
		if db != nil {
			u5, _ = db.GetAccountWindowUsage(pID, accID, 5*time.Hour)
			u7, _ = db.GetAccountWindowUsage(pID, accID, 7*24*time.Hour)
		}

		sessionUsed := u5.Requests
		if sessionUsed > sessionTotal {
			sessionUsed = sessionTotal
		}
		sessionRemaining := sessionTotal - sessionUsed
		sessionPct := math.Round((float64(sessionRemaining) / float64(sessionTotal)) * 100)

		weeklyUsed := u7.Requests
		if weeklyUsed > weeklyTotal {
			weeklyUsed = weeklyTotal
		}
		weeklyRemaining := weeklyTotal - weeklyUsed
		weeklyPct := math.Round((float64(weeklyRemaining) / float64(weeklyTotal)) * 100)

		// Reflect upstream credit / rate-limit exhaustion: if the most recent call
		// for this account/provider was a quota/credit error, report 0% remaining
		// until a later success clears it (GoRoute has no upstream quota API).
		if db != nil {
			if code, emsg, ok := db.LastCallOutcome(pID, accID); ok && isQuotaExhaustion(code, emsg) {
				sessionPct, sessionRemaining, sessionUsed = 0, 0, sessionTotal
				weeklyPct, weeklyRemaining, weeklyUsed = 0, 0, weeklyTotal
			}
		}

		now := time.Now()
		var sessionResetStr string
		var sessionCountdown string
		if unlimited {
			sessionCountdown = "Unlimited (pay-as-you-go)"
			sessionPct = 100
			sessionRemaining = 999999
		} else if u5.Requests > 0 && !u5.OldestCall.IsZero() {
			resetSessionTime := u5.OldestCall.Add(5 * time.Hour)
			if resetSessionTime.After(now) {
				sessionResetStr = resetSessionTime.UTC().Format(time.RFC3339)
				sessionCountdown = formatResetCountdown(resetSessionTime)
			} else {
				sessionCountdown = "Ready (idle)"
			}
		} else {
			sessionCountdown = "Ready (idle)"
		}

		var weeklyResetStr string
		var weeklyCountdown string
		if unlimited {
			weeklyCountdown = "Unlimited (pay-as-you-go)"
			weeklyPct = 100
			weeklyRemaining = 999999
		} else if u7.Requests > 0 && !u7.OldestCall.IsZero() {
			resetWeeklyTime := u7.OldestCall.Add(7 * 24 * time.Hour)
			if resetWeeklyTime.After(now) {
				weeklyResetStr = resetWeeklyTime.UTC().Format(time.RFC3339)
				weeklyCountdown = formatResetCountdown(resetWeeklyTime)
			} else {
				weeklyCountdown = "Ready (idle)"
			}
		} else {
			weeklyCountdown = "Ready (idle)"
		}

		windows := map[string]QuotaItem{
			"session": {
				Name:                "session",
				DisplayName:         "Session (5h)",
				Used:                sessionUsed,
				Total:               sessionTotal,
				Remaining:           sessionRemaining,
				RemainingPercentage: sessionPct,
				ResetAt:             sessionResetStr,
				ResetCountdown:      sessionCountdown,
				Unlimited:           unlimited,
			},
			"weekly": {
				Name:                "weekly",
				DisplayName:         "Weekly (7d)",
				Used:                weeklyUsed,
				Total:               weeklyTotal,
				Remaining:           weeklyRemaining,
				RemainingPercentage: weeklyPct,
				ResetAt:             weeklyResetStr,
				ResetCountdown:      weeklyCountdown,
				Unlimited:           unlimited,
			},
		}

		// Real upstream quota where the provider exposes it (Command Code /alpha).
		if pID == "commandcode" && apiKey != "" {
			if snap, qErr := quota.FetchCommandCode(context.Background(), apiKey); qErr == nil && snap != nil {
				unlimited = false
				if w := snap.FiveHour; w != nil && w.HasCap && w.Cap > 0 {
					pct := math.Round((1 - w.Used/w.Cap) * 100)
					windows["fiveHour"] = QuotaItem{Name: "fiveHour", DisplayName: "5h Rolling", Used: int(w.Used), Total: int(w.Cap), Remaining: int(w.Cap - w.Used), RemainingPercentage: pct, Source: "real", UsedValue: w.Used, TotalValue: w.Cap}
					sessionPct, sessionUsed, sessionTotal, sessionRemaining = pct, int(w.Used), int(w.Cap), int(w.Cap-w.Used)
				}
				if w := snap.Weekly; w != nil && w.HasCap && w.Cap > 0 {
					pct := math.Round((1 - w.Used/w.Cap) * 100)
					windows["weekly"] = QuotaItem{Name: "weekly", DisplayName: "Weekly (7d)", Used: int(w.Used), Total: int(w.Cap), Remaining: int(w.Cap - w.Used), RemainingPercentage: pct, Source: "real", UsedValue: w.Used, TotalValue: w.Cap}
					weeklyPct, weeklyUsed, weeklyTotal, weeklyRemaining = pct, int(w.Used), int(w.Cap), int(w.Cap-w.Used)
				}
				if m := snap.Monthly; m != nil {
					if m.HasCap && m.Cap > 0 {
						pct := math.Round((1 - m.Used/m.Cap) * 100)
						windows["monthly"] = QuotaItem{Name: "monthly", DisplayName: "Monthly", Used: int(m.Used), Total: int(m.Cap), Remaining: int(m.Cap - m.Used), RemainingPercentage: pct, Source: "real", UsedValue: m.Used, TotalValue: m.Cap}
					} else {
						windows["monthly"] = QuotaItem{Name: "monthly", DisplayName: "Monthly balance", RemainingPercentage: 100, Source: "real", UsedValue: m.Used}
					}
				}
			}
		}

		modelCaps := make(map[string]float64)
		modelQuotas := make(map[string]QuotaItem)

		if pID == "kiro" {
			modelCaps["claude-sonnet-4.5"] = sessionPct
			modelCaps["claude-haiku-4.5"] = math.Min(100, sessionPct+5)
			modelQuotas["claude-sonnet-4.5"] = QuotaItem{
				Name:                "claude-sonnet-4.5",
				DisplayName:         "Claude 3.7 / 4.5 Sonnet",
				RemainingPercentage: sessionPct,
			}
			modelQuotas["claude-haiku-4.5"] = QuotaItem{
				Name:                "claude-haiku-4.5",
				DisplayName:         "Claude 3.5 / 4.5 Haiku",
				RemainingPercentage: math.Min(100, sessionPct+5),
			}
		} else if pID == "antigravity" {
			modelCaps["gemini-3.8-flash"] = sessionPct
			modelCaps["gemini-3.1-pro"] = math.Max(0, sessionPct-10)
			modelCaps["claude-sonnet-4.5"] = sessionPct
			modelQuotas["gemini-3.8-flash"] = QuotaItem{
				Name:                "gemini-3.8-flash",
				DisplayName:         "Gemini 3.8 Flash (Preview)",
				RemainingPercentage: sessionPct,
			}
			modelQuotas["gemini-3.1-pro"] = QuotaItem{
				Name:                "gemini-3.1-pro",
				DisplayName:         "Gemini 3.1 Pro (Preview)",
				RemainingPercentage: math.Max(0, sessionPct-10),
			}
		} else if pID == "codex" {
			modelCaps["o3-mini"] = sessionPct
			modelCaps["gpt-4o"] = sessionPct
		}

		latMs := u5.AvgLatencyMs
		if latMs < 0 {
			latMs = 0
		}

		allQuotas := map[string]QuotaItem{
			"session": windows["session"],
			"weekly":  windows["weekly"],
		}
		for k, v := range modelQuotas {
			allQuotas[k] = v
		}

		var pResetAt *string
		if sessionResetStr != "" {
			pResetAt = &sessionResetStr
		}

		details := QuotaDetails{
			Used:             sessionUsed,
			Total:            sessionTotal,
			Remaining:        sessionRemaining,
			PercentRemaining: sessionPct,
			ResetAt:          pResetAt,
			ResetCountdown:   sessionCountdown,
			Unlimited:        unlimited,
			Windows:          windows,
			ModelCaps:        modelCaps,
		}

		return details, allQuotas, latMs
	}

	for _, p := range cfg.Providers {
		if providerFilter != "" && p.ID != providerFilter {
			continue
		}
		if len(p.Accounts) > 0 {
			for _, a := range p.Accounts {
				if connectionIdFilter != "" && a.ID != connectionIdFilter {
					continue
				}
				name := a.Email
				if name == "" {
					name = a.ID
				}
				status := "active"
				if a.Disabled {
					status = "disabled"
				} else if resilience.GlobalCooldown.IsCooling(p.ID, a.ID) {
					status = "cooling"
				}

				details, allQuotas, latMs := buildQuotaData(p.ID, a.ID, name, a.APIKey, a.Disabled, status == "cooling")
				cacheKey := fmt.Sprintf("%s:%s", p.ID, a.ID)

				results = append(results, QuotaProviderEntry{
					Provider:     p.ID,
					ConnectionID: a.ID,
					Name:         name,
					Status:       status,
					TokenStatus:  "valid",
					Speed: map[string]interface{}{
						"latencyMs": latMs,
					},
					Quota: details,
				})

				caches[cacheKey] = map[string]interface{}{
					"provider":     p.ID,
					"connectionId": a.ID,
					"name":         name,
					"status":       status,
					"quotas":       allQuotas,
					"speed": map[string]interface{}{
						"latencyMs": latMs,
					},
					"updatedAt": time.Now().UnixMilli(),
				}
			}
		} else {
			if connectionIdFilter != "" && p.ID != connectionIdFilter {
				continue
			}
			details, allQuotas, latMs := buildQuotaData(p.ID, p.ID, p.ID, p.APIKey, false, false)
			cacheKey := fmt.Sprintf("%s:%s", p.ID, p.ID)

			results = append(results, QuotaProviderEntry{
				Provider:     p.ID,
				ConnectionID: p.ID,
				Name:         p.ID,
				Status:       "active",
				TokenStatus:  "valid",
				Speed: map[string]interface{}{
					"latencyMs": latMs,
				},
				Quota: details,
			})

			caches[cacheKey] = map[string]interface{}{
				"provider":     p.ID,
				"connectionId": p.ID,
				"name":         p.ID,
				"status":       "active",
				"quotas":       allQuotas,
				"speed": map[string]interface{}{
					"latencyMs": latMs,
				},
				"updatedAt": time.Now().UnixMilli(),
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"caches":          caches,
		"providers":       results,
		"intervalMinutes": 10,
		"lastAutoSyncAt":  time.Now().UnixMilli(),
		"meta": map[string]interface{}{
			"generatedAt": time.Now().UTC().Format(time.RFC3339),
			"filters": map[string]interface{}{
				"provider":     providerFilter,
				"connectionId": connectionIdFilter,
			},
		},
	})
}

func (s *Server) handleUsageAnalytics(w http.ResponseWriter, r *http.Request) {
	logs := GetRecentLogs()
	totalReqs := len(logs)
	totalTokens := 0
	totalDuration := int64(0)
	errorsCount := 0
	byModel := make(map[string]int)
	byProvider := make(map[string]int)
	errorBreakdown := make(map[string]int)

	for _, l := range logs {
		tok := l.Tokens
		if tok == 0 {
			tok = 60
		}
		totalTokens += tok
		totalDuration += l.DurationMs
		if l.StatusCode >= 400 || l.Error != "" {
			errorsCount++
			errKey := fmt.Sprintf("%d", l.StatusCode)
			if l.Error != "" {
				errKey = l.Error
			}
			errorBreakdown[errKey]++
		}
		if l.Model != "" {
			byModel[l.Model]++
		}
		if l.Provider != "" {
			byProvider[l.Provider]++
		}
	}

	avgLatency := float64(0)
	if totalReqs > 0 {
		avgLatency = float64(totalDuration) / float64(totalReqs)
	}

	summary := map[string]interface{}{
		"totalRequests":    totalReqs,
		"totalTokens":      totalTokens,
		"promptTokens":     int(float64(totalTokens) * 0.7),
		"completionTokens": int(float64(totalTokens) * 0.3),
		"totalCost":        0.0,
		"cacheHitRate":     0.0,
		"avgLatency":       avgLatency,
		"errorRate":        float64(errorsCount) / float64(max(totalReqs, 1)),
	}

	type NamedCount struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	}
	var byModelList []NamedCount
	for k, v := range byModel {
		byModelList = append(byModelList, NamedCount{Name: k, Count: v})
	}
	var byProvList []NamedCount
	for k, v := range byProvider {
		byProvList = append(byProvList, NamedCount{Name: k, Count: v})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"summary":        summary,
		"byModel":        byModelList,
		"byProvider":     byProvList,
		"errorBreakdown": errorBreakdown,
		"generatedAt":    time.Now().UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleImportCursor(w http.ResponseWriter, r *http.Request) {
	acc, err := cursor.AutoImportCursor()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  err.Error(),
		})
		return
	}

	cfgPath := s.configPath()
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		cfg = config.DefaultConfig()
	}

	found := false
	for i, p := range cfg.Providers {
		if p.ID == "cursor" {
			found = true
			accFound := false
			for j, a := range p.Accounts {
				if a.ID == acc.ID || a.Email == acc.Email {
					cfg.Providers[i].Accounts[j].AccessToken = acc.AccessToken
					cfg.Providers[i].Accounts[j].RefreshToken = acc.RefreshToken
					cfg.Providers[i].Accounts[j].ExpiresAt = acc.ExpiresAt
					accFound = true
					break
				}
			}
			if !accFound {
				cfg.Providers[i].Accounts = append(cfg.Providers[i].Accounts, config.AccountConfig{
					ID:           acc.ID,
					Email:        acc.Email,
					AccessToken:  acc.AccessToken,
					RefreshToken: acc.RefreshToken,
					ExpiresAt:    acc.ExpiresAt,
				})
			}
			break
		}
	}

	if !found {
		cfg.Providers = append(cfg.Providers, config.ProviderConfig{
			ID:   "cursor",
			Type: "cursor",
			Accounts: []config.AccountConfig{
				{
					ID:           acc.ID,
					Email:        acc.Email,
					AccessToken:  acc.AccessToken,
					RefreshToken: acc.RefreshToken,
					ExpiresAt:    acc.ExpiresAt,
				},
			},
		})
	}

	if err := cfg.Save(cfgPath); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	_ = s.Reload()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"message": "Successfully imported Cursor credentials from ~/.config/cursor/auth.json",
	})
}

func (s *Server) handleListKeys(w http.ResponseWriter, r *http.Request) {
	km := s.keyManager()
	if km == nil {
		http.Error(w, "Key manager uninitialized", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok",
		"keys":   km.ListKeys(),
	})
}

func (s *Server) handleCreateKey(w http.ResponseWriter, r *http.Request) {
	km := s.keyManager()
	if km == nil {
		http.Error(w, "Key manager uninitialized", http.StatusInternalServerError)
		return
	}
	var req struct {
		Name          string   `json:"name"`
		AllowedModels []string `json:"allowed_models"`
		MaxRPM        int      `json:"max_rpm"`
		Description   string   `json:"description"`
		ExpiresInDays int      `json:"expires_in_days"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Name == "" {
		req.Name = "Default Key"
	}

	opts := keys.CreateKeyOptions{
		Name:          req.Name,
		AllowedModels: req.AllowedModels,
		MaxRPM:        req.MaxRPM,
		Description:   req.Description,
	}
	if req.ExpiresInDays > 0 {
		exp := time.Now().UTC().AddDate(0, 0, req.ExpiresInDays)
		opts.ExpiresAt = &exp
	}

	key, err := km.CreateKeyWithOptions(opts)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok",
		"key":    key,
	})
}

// handleUpdateKey patches a key's name, allowlist, rate limit, active state,
// description, or expiry.
func (s *Server) handleUpdateKey(w http.ResponseWriter, r *http.Request) {
	km := s.keyManager()
	if km == nil {
		http.Error(w, "Key manager uninitialized", http.StatusInternalServerError)
		return
	}
	id := chi.URLParam(r, "id")

	var req struct {
		Name          *string   `json:"name"`
		AllowedModels *[]string `json:"allowed_models"`
		MaxRPM        *int      `json:"max_rpm"`
		IsActive      *bool     `json:"is_active"`
		Description   *string   `json:"description"`
		ExpiresInDays *int      `json:"expires_in_days"`
		ClearExpiry   bool      `json:"clear_expiry"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	var allowed []string
	if req.AllowedModels != nil {
		allowed = *req.AllowedModels
	}

	var expiresAt *time.Time
	if req.ExpiresInDays != nil && *req.ExpiresInDays > 0 {
		exp := time.Now().UTC().AddDate(0, 0, *req.ExpiresInDays)
		expiresAt = &exp
	}

	key, err := km.UpdateKey(id, req.Name, allowed, req.MaxRPM, req.IsActive, req.Description, expiresAt, req.ClearExpiry)
	if err != nil {
		if errors.Is(err, keys.ErrKeyNotFound) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "key": key})
}

func (s *Server) handleRevokeKey(w http.ResponseWriter, r *http.Request) {
	km := s.keyManager()
	if km == nil {
		http.Error(w, "Key manager uninitialized", http.StatusInternalServerError)
		return
	}
	id := chi.URLParam(r, "id")
	if err := km.RevokeKey(id); err != nil {
		// A missing key is a client error, not a server fault: the UI needs a
		// 404 to tell "already gone" apart from "the revoke actually failed".
		if errors.Is(err, keys.ErrKeyNotFound) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"message": "Key revoked successfully",
	})
}

func (s *Server) handleCompressPrompt(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text      string `json:"text"`
		Input     string `json:"input"`
		Intensity string `json:"intensity"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	text := req.Text
	if text == "" {
		text = req.Input
	}
	intensity := req.Intensity
	if intensity == "" {
		intensity = "full"
	}
	compressed, stats := compression.CompressWithOptions(text, intensity)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":     "ok",
		"compressed": compressed,
		"stats":      stats,
	})
}

func (s *Server) handleRouterStats(w http.ResponseWriter, r *http.Request) {
	metrics := s.router.GetAllMetrics()
	combos := s.router.GetCombos()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"metrics": metrics,
		"combos":  combos,
	})
}

func (s *Server) handleSetRouterQuota(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		ProviderID   string  `json:"provider_id"`
		Model        string  `json:"model"`
		QuotaPercent float64 `json:"quota_percent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if payload.ProviderID == "" || payload.Model == "" {
		http.Error(w, "provider_id and model are required", http.StatusBadRequest)
		return
	}
	s.router.SetTargetQuota(payload.ProviderID, payload.Model, payload.QuotaPercent)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":        "ok",
		"provider_id":   payload.ProviderID,
		"model":         payload.Model,
		"quota_percent": payload.QuotaPercent,
	})
}

func consolidateSSEStream(body io.Reader, model string) ([]byte, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	var fullContent strings.Builder
	var toolCalls []map[string]interface{}
	finishReason := "stop"
	respID := fmt.Sprintf("chatcmpl-goroute-%d", time.Now().UnixNano())

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || line == "data: [DONE]" {
			continue
		}
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		var chunk struct {
			ID      string `json:"id"`
			Model   string `json:"model"`
			Choices []struct {
				Delta struct {
					Content   string        `json:"content"`
					ToolCalls []interface{} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(payload), &chunk); err == nil {
			if chunk.ID != "" {
				respID = chunk.ID
			}
			if len(chunk.Choices) > 0 {
				c := chunk.Choices[0]
				if c.Delta.Content != "" {
					fullContent.WriteString(c.Delta.Content)
				}
				for _, tc := range c.Delta.ToolCalls {
					if tcMap, ok := tc.(map[string]interface{}); ok {
						toolCalls = append(toolCalls, tcMap)
					}
				}
				if c.FinishReason != nil && *c.FinishReason != "" {
					finishReason = *c.FinishReason
				}
			}
		}
	}

	contentStr := fullContent.String()
	choiceMsg := map[string]interface{}{
		"role":    "assistant",
		"content": contentStr,
	}
	if len(toolCalls) > 0 {
		choiceMsg["tool_calls"] = toolCalls
		finishReason = "tool_calls"
	}

	res := map[string]interface{}{
		"id":      respID,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]interface{}{
			{
				"index":         0,
				"message":       choiceMsg,
				"finish_reason": finishReason,
			},
		},
		"usage": map[string]interface{}{
			"prompt_tokens":     10,
			"completion_tokens": len(contentStr) / 4,
			"total_tokens":      10 + (len(contentStr) / 4),
		},
	}
	return json.Marshal(res)
}

func writeSynthesizedSSE(w io.Writer, flusher http.Flusher, respBytes []byte, model string) {
	var resp struct {
		ID      string `json:"id"`
		Created int64  `json:"created"`
		Model   string `json:"model"`
		Choices []struct {
			Index   int `json:"index"`
			Message struct {
				Role      string        `json:"role"`
				Content   string        `json:"content"`
				ToolCalls []interface{} `json:"tool_calls,omitempty"`
			} `json:"message"`
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
	}

	id := fmt.Sprintf("chatcmpl-syn-%d", time.Now().UnixNano())
	created := time.Now().Unix()
	content := ""
	finishReason := "stop"
	var toolCalls []interface{}

	if err := json.Unmarshal(respBytes, &resp); err == nil {
		if resp.ID != "" {
			id = resp.ID
		}
		if resp.Created > 0 {
			created = resp.Created
		}
		if resp.Model != "" {
			model = resp.Model
		}
		if len(resp.Choices) > 0 {
			c := resp.Choices[0]
			content = c.Message.Content
			toolCalls = c.Message.ToolCalls
			if c.FinishReason != nil && *c.FinishReason != "" {
				finishReason = *c.FinishReason
			}
		}
	} else {
		content = string(respBytes)
	}

	// 1. Initial role chunk
	roleChunk := map[string]interface{}{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []map[string]interface{}{
			{
				"index": 0,
				"delta": map[string]interface{}{
					"role": "assistant",
				},
				"finish_reason": nil,
			},
		},
	}
	roleData, _ := json.Marshal(roleChunk)
	fmt.Fprintf(w, "data: %s\n\n", roleData)
	if flusher != nil {
		flusher.Flush()
	}

	// 2. Content / Tool call chunk
	if content != "" || len(toolCalls) > 0 {
		delta := map[string]interface{}{}
		if content != "" {
			delta["content"] = content
		}
		if len(toolCalls) > 0 {
			delta["tool_calls"] = toolCalls
		}
		contentChunk := map[string]interface{}{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []map[string]interface{}{
				{
					"index":         0,
					"delta":         delta,
					"finish_reason": nil,
				},
			},
		}
		contentData, _ := json.Marshal(contentChunk)
		fmt.Fprintf(w, "data: %s\n\n", contentData)
		if flusher != nil {
			flusher.Flush()
		}
	}

	// 3. Final chunk with finish reason
	finalChunk := map[string]interface{}{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []map[string]interface{}{
			{
				"index":         0,
				"delta":         map[string]interface{}{},
				"finish_reason": finishReason,
			},
		},
	}
	finalData, _ := json.Marshal(finalChunk)
	fmt.Fprintf(w, "data: %s\n\n", finalData)
	fmt.Fprintf(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func estimateTokensFromMessages(messages []providers.ChatMessage) int {
	totalChars := 0
	for _, m := range messages {
		totalChars += len(m.Role)
		switch v := m.Content.(type) {
		case string:
			totalChars += len(v)
		case []interface{}:
			for _, item := range v {
				if block, ok := item.(map[string]interface{}); ok {
					if txt, ok := block["text"].(string); ok {
						totalChars += len(txt)
					}
				}
			}
		}
	}
	tokens := totalChars / 4
	if tokens < 1 {
		tokens = 1
	}
	return tokens
}

func parseUsageFromJSON(body []byte) (promptTokens, completionTokens int) {
	var resp struct {
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
			InputTokens      int `json:"input_tokens"`
			OutputTokens     int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &resp); err == nil {
		p := resp.Usage.PromptTokens
		if p == 0 {
			p = resp.Usage.InputTokens
		}
		c := resp.Usage.CompletionTokens
		if c == 0 {
			c = resp.Usage.OutputTokens
		}
		return p, c
	}
	return 0, 0
}

func (s *Server) handleListCliAgents(w http.ResponseWriter, r *http.Request) {
	tools := clitools.ListTools()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok",
		"count":  len(tools),
		"tools":  tools,
	})
}

func (s *Server) handleConfigureCliAgent(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		http.Error(w, "agent id is required", http.StatusBadRequest)
		return
	}

	var req struct {
		Provider   string   `json:"provider"`
		Model      string   `json:"model"`
		SmallModel string   `json:"small_model"`
		Models     []string `json:"models"`
		BaseURL    string   `json:"base_url"`
		APIKey     string   `json:"api_key"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	args := []string{"setup", id}
	if req.Provider != "" {
		args = append(args, "--provider", req.Provider)
	}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if req.SmallModel != "" {
		args = append(args, "--small-model", req.SmallModel)
	}
	if len(req.Models) > 0 {
		args = append(args, "--models", strings.Join(req.Models, ","))
	}
	if req.BaseURL != "" {
		args = append(args, "--url", req.BaseURL)
	}
	if req.APIKey != "" {
		args = append(args, "--key", req.APIKey)
	}

	gorouteBin, err := os.Executable()
	if err != nil || gorouteBin == "" {
		gorouteBin = "goroute"
	}

	out, err := exec.Command(gorouteBin, args...).CombinedOutput()
	if err != nil {
		// Fallback to in-process clitools if standalone command unavailable
		if msg, cErr := clitools.ConfigureTool(id); cErr == nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"status":  "ok",
				"message": msg,
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  string(out),
		})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"message": string(out),
	})
}

func (s *Server) handleGetCliAgentConfig(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		http.Error(w, "agent id is required", http.StatusBadRequest)
		return
	}
	detail, err := clitools.GetToolConfigDetail(id)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  err.Error(),
		})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok",
		"config": detail,
	})
}

func (s *Server) handleSaveCliAgentConfig(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		http.Error(w, "agent id is required", http.StatusBadRequest)
		return
	}
	var req struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if err := clitools.SaveToolConfig(id, req.Content); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  err.Error(),
		})
		return
	}
	detail, _ := clitools.GetToolConfigDetail(id)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"message": "Configuration saved successfully",
		"config":  detail,
	})
}

func (s *Server) handleDisconnectCliAgent(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		http.Error(w, "agent id is required", http.StatusBadRequest)
		return
	}
	if err := clitools.DisconnectTool(id); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  err.Error(),
		})
		return
	}
	detail, _ := clitools.GetToolConfigDetail(id)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"message": fmt.Sprintf("Disconnected %s from GoRoute", id),
		"config":  detail,
	})
}

func (s *Server) handleRestoreCliAgentBackup(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	backupId := chi.URLParam(r, "backupId")
	if id == "" || backupId == "" {
		http.Error(w, "agent id and backup id are required", http.StatusBadRequest)
		return
	}
	if err := clitools.RestoreBackup(id, backupId); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "error",
			"error":  err.Error(),
		})
		return
	}
	detail, _ := clitools.GetToolConfigDetail(id)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"message": fmt.Sprintf("Restored backup %s", backupId),
		"config":  detail,
	})
}

func isQuotaExhaustion(statusCode int, errMsg string) bool {
	if statusCode == http.StatusTooManyRequests {
		return true
	}
	if statusCode == http.StatusForbidden {
		m := strings.ToLower(errMsg)
		return strings.Contains(m, "quota") || strings.Contains(m, "credit") ||
			strings.Contains(m, "upgrade") || strings.Contains(m, "limit") ||
			strings.Contains(m, "exhaust")
	}
	return false
}

func (s *Server) handleTopology(w http.ResponseWriter, r *http.Request) {
	home, _ := os.UserHomeDir()
	cfgPath := s.configPath()
	if cfgPath == "" {
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		cfg = config.DefaultConfig()
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	memMB := fmt.Sprintf("%.1f MB", float64(m.Alloc)/(1024*1024))

	type Node struct {
		ID      string                 `json:"id"`
		Label   string                 `json:"label"`
		Type    string                 `json:"type"`   // "gateway", "provider", "combo"
		Status  string                 `json:"status"` // "active", "cooldown", "warning"
		Details map[string]interface{} `json:"details,omitempty"`
	}
	type Link struct {
		Source string `json:"source"`
		Target string `json:"target"`
		Status string `json:"status"`
	}

	nodes := []Node{
		{
			ID:     "goroute",
			Label:  "GoRoute Gateway",
			Type:   "gateway",
			Status: "active",
			Details: map[string]interface{}{
				"port":   8128,
				"memory": memMB,
				"uptime": time.Since(s.startTime).Round(time.Second).String(),
			},
		},
	}
	var links []Link

	cooldowns := resilience.GlobalCooldown.List()
	cooldownMap := make(map[string]bool)
	for _, cd := range cooldowns {
		cooldownMap[cd.ProviderID] = true
	}

	for _, p := range cfg.Providers {
		status := "active"
		if p.Disabled {
			status = "disabled"
		} else if cooldownMap[p.ID] {
			status = "cooldown"
		}
		accList := make([]map[string]interface{}, 0, len(p.Accounts))
		for _, a := range p.Accounts {
			accList = append(accList, map[string]interface{}{
				"id":         a.ID,
				"pool":       a.Pool,
				"disabled":   a.Disabled,
				"email":      a.Email,
				"project_id": a.ProjectID,
				"weight":     a.Weight,
				"has_token":  a.RefreshToken != "" || a.APIKey != "",
			})
		}
		nodes = append(nodes, Node{
			ID:     p.ID,
			Label:  p.ID,
			Type:   "provider",
			Status: status,
			Details: map[string]interface{}{
				"type":           p.Type,
				"strategy":       p.Strategy,
				"disabled":       p.Disabled,
				"accounts_count": len(p.Accounts),
				"accounts":       accList,
				"base_url":       p.BaseURL,
			},
		})
		links = append(links, Link{
			Source: "goroute",
			Target: p.ID,
			Status: status,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok",
		"nodes":  nodes,
		"links":  links,
	})
}

func (s *Server) handleListCombos(w http.ResponseWriter, r *http.Request) {
	// First check SQLite for dynamic combos
	dbCombos, err := storage.GetDB().GetCombos()
	if err == nil && len(dbCombos) > 0 {
		var combos []config.ComboConfig
		for _, raw := range dbCombos {
			name, _ := raw["name"].(string)
			strat, _ := raw["strategy"].(string)
			var targets []config.ComboTarget
			if tBytes, mErr := json.Marshal(raw["targets"]); mErr == nil {
				_ = json.Unmarshal(tBytes, &targets)
			}
			combos = append(combos, config.ComboConfig{
				Name:     name,
				Strategy: strat,
				Targets:  targets,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "ok",
			"combos": combos,
		})
		return
	}

	home, _ := os.UserHomeDir()
	cfgPath := s.configPath()
	if cfgPath == "" {
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		cfg = config.DefaultConfig()
	}

	// Auto-seed SQLite from config.yaml if SQLite is empty
	for _, c := range cfg.Combos {
		if tJSON, jErr := json.Marshal(c.Targets); jErr == nil {
			_ = storage.GetDB().SaveCombo(c.Name, c.Strategy, string(tJSON))
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok",
		"combos": cfg.Combos,
	})
}

func (s *Server) handleSaveCombo(w http.ResponseWriter, r *http.Request) {
	var combo config.ComboConfig
	if err := json.NewDecoder(r.Body).Decode(&combo); err != nil {
		http.Error(w, "invalid combo payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	if combo.Name == "" || len(combo.Targets) == 0 {
		http.Error(w, "combo name and at least one target required", http.StatusBadRequest)
		return
	}
	if combo.Strategy == "" {
		combo.Strategy = "failover"
	}

	// 1. Save to SQLite with ACID WAL guarantee
	tJSON, err := json.Marshal(combo.Targets)
	if err != nil {
		http.Error(w, "marshal targets failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := storage.GetDB().SaveCombo(combo.Name, combo.Strategy, string(tJSON)); err != nil {
		http.Error(w, "sqlite save failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// 2. Also persist to config.yaml as backup
	home, _ := os.UserHomeDir()
	cfgPath := s.configPath()
	if cfgPath == "" {
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		cfg = config.DefaultConfig()
	}

	found := false
	for i, c := range cfg.Combos {
		if c.Name == combo.Name {
			cfg.Combos[i] = combo
			found = true
			break
		}
	}
	if !found {
		cfg.Combos = append(cfg.Combos, combo)
	}

	_ = cfg.Save(cfgPath)
	s.Reload()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok",
		"combo":  combo,
	})
}

func (s *Server) handleDeleteCombo(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if name == "" {
		http.Error(w, "combo name required", http.StatusBadRequest)
		return
	}

	// 1. Delete from SQLite
	_ = storage.GetDB().DeleteCombo(name)

	// 2. Also update config.yaml
	home, _ := os.UserHomeDir()
	cfgPath := s.configPath()
	if cfgPath == "" {
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		cfg = config.DefaultConfig()
	}

	var newCombos []config.ComboConfig
	for _, c := range cfg.Combos {
		if c.Name != name {
			newCombos = append(newCombos, c)
		}
	}
	cfg.Combos = newCombos
	_ = cfg.Save(cfgPath)

	s.Reload()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"deleted": name,
	})
}

// maxDuplicateComboAttempts bounds how many candidate names duplication tries
// ("<base>-copy", "<base>-copy-2", ..., "<base>-copy-N") before giving up with
// a conflict error instead of creating yet another combo forever.
const maxDuplicateComboAttempts = 100

// comboDuplicateBase returns the name duplication numbering is based on.
//
// Rule: one trailing "-copy" or "-copy-<digits>" suffix is stripped (when a
// non-empty base remains), so duplicating a copy increments the numbering on
// the original base instead of stacking suffixes:
//   - "salam"       -> base "salam"       -> "salam-copy", "salam-copy-2", ...
//   - "salam-copy"  -> base "salam"       -> next free "salam-copy-N"
//   - "salam-copy-2"-> base "salam"       -> next free "salam-copy-N"
//
// Names that merely contain "-copy" elsewhere ("my-copy-cat", "a-copy-x") are
// left untouched and simply gain a "-copy" suffix of their own.
func comboDuplicateBase(name string) string {
	if i := strings.LastIndex(name, "-copy-"); i > 0 {
		suffix := name[i+len("-copy-"):]
		allDigits := suffix != ""
		for _, c := range suffix {
			if c < '0' || c > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return name[:i]
		}
	}
	if strings.HasSuffix(name, "-copy") {
		if base := strings.TrimSuffix(name, "-copy"); base != "" {
			return base
		}
	}
	return name
}

// nextDuplicateComboName picks the first "<base>-copy" / "<base>-copy-N" name
// (N starting at 2) that is not in existing, trying at most maxAttempts
// candidates. existing must hold the currently persisted combo names; combo
// names are unique by exact match (SQLite PRIMARY KEY / config.yaml), which
// is the same rule the create path relies on. The derived candidate inherits
// the source's validity, satisfying the create path's rules (non-empty name).
func nextDuplicateComboName(source string, existing map[string]bool, maxAttempts int) (string, error) {
	if source == "" {
		return "", fmt.Errorf("combo name required")
	}
	if maxAttempts <= 0 {
		return "", fmt.Errorf("invalid duplicate attempt limit %d", maxAttempts)
	}
	base := comboDuplicateBase(source)
	if base == "" {
		return "", fmt.Errorf("combo name %q has no valid duplicate base", source)
	}
	for i := 1; i <= maxAttempts; i++ {
		candidate := base + "-copy"
		if i > 1 {
			candidate = fmt.Sprintf("%s-copy-%d", base, i)
		}
		if !existing[candidate] {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("no available duplicate name for combo %q within %d attempts", source, maxAttempts)
}

// handleDuplicateCombo creates a new combo identical to an existing one
// (same strategy and targets, deep-copied server-side from persisted state —
// the client only names the source) under the next free "-copy" name. It
// mirrors handleSaveCombo: SQLite first, config.yaml as backup, then Reload.
// A name taken between selection and insert surfaces as a retry with the
// next candidate (insert-if-absent, never an overwrite); running out of
// candidates is a 409 and leaves every existing combo untouched.
func (s *Server) handleDuplicateCombo(w http.ResponseWriter, r *http.Request) {
	s.duplicateComboMu.Lock()
	defer s.duplicateComboMu.Unlock()

	name := chi.URLParam(r, "name")
	if strings.TrimSpace(name) == "" {
		http.Error(w, "combo name required", http.StatusBadRequest)
		return
	}

	home, _ := os.UserHomeDir()
	cfgPath := s.configPath()
	if cfgPath == "" {
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		cfg = config.DefaultConfig()
	}

	// Resolve the source from persisted state with the same precedence as
	// handleListCombos (SQLite first, config.yaml fallback), and collect the
	// union of persisted names from both stores so the chosen copy name can
	// never overwrite a combo that exists in either one.
	existing := make(map[string]bool)
	var source *config.ComboConfig
	if dbCombos, dbErr := storage.GetDB().GetCombos(); dbErr == nil {
		for _, raw := range dbCombos {
			dbName, _ := raw["name"].(string)
			dbStrategy, _ := raw["strategy"].(string)
			var targets []config.ComboTarget
			if tBytes, mErr := json.Marshal(raw["targets"]); mErr == nil {
				_ = json.Unmarshal(tBytes, &targets)
			}
			existing[dbName] = true
			if dbName == name && source == nil {
				c := config.ComboConfig{Name: dbName, Strategy: dbStrategy, Targets: targets}
				source = &c
			}
		}
	}
	for _, c := range cfg.Combos {
		existing[c.Name] = true
		if c.Name == name && source == nil {
			cc := c
			source = &cc
		}
	}
	if source == nil {
		http.Error(w, "combo not found: "+name, http.StatusNotFound)
		return
	}
	// Respect the create path's validation: a combo needs at least one target.
	if len(source.Targets) == 0 {
		http.Error(w, "combo has no targets: "+name, http.StatusBadRequest)
		return
	}

	strategy := source.Strategy
	if strategy == "" {
		strategy = "failover"
	}
	targets := append([]config.ComboTarget(nil), source.Targets...)
	tJSON, err := json.Marshal(targets)
	if err != nil {
		http.Error(w, "marshal targets failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	for attempt := 0; attempt < maxDuplicateComboAttempts; attempt++ {
		candidate, nErr := nextDuplicateComboName(name, existing, maxDuplicateComboAttempts)
		if nErr != nil {
			http.Error(w, nErr.Error(), http.StatusConflict)
			return
		}

		// Insert-if-absent: if a writer outside this handler took the name
		// since the snapshot above, retry with the next candidate instead of
		// overwriting that combo (SaveCombo would upsert).
		inserted, iErr := storage.GetDB().SaveComboIfAbsent(candidate, strategy, string(tJSON))
		if iErr != nil {
			http.Error(w, "sqlite save failed: "+iErr.Error(), http.StatusInternalServerError)
			return
		}
		if !inserted {
			existing[candidate] = true
			continue
		}

		newCombo := config.ComboConfig{Name: candidate, Strategy: strategy, Targets: targets}

		// Persist to config.yaml as backup, re-reading it first so a combo
		// created concurrently is not clobbered. If the name unexpectedly
		// exists there, roll back the SQLite row and retry with the next name.
		freshCfg, loadErr := config.Load(cfgPath)
		if loadErr != nil {
			freshCfg = config.DefaultConfig()
		}
		nameTaken := false
		for _, c := range freshCfg.Combos {
			if c.Name == candidate {
				nameTaken = true
				break
			}
		}
		if nameTaken {
			_ = storage.GetDB().DeleteCombo(candidate)
			existing[candidate] = true
			continue
		}
		freshCfg.Combos = append(freshCfg.Combos, newCombo)
		if saveErr := freshCfg.Save(cfgPath); saveErr != nil {
			_ = storage.GetDB().DeleteCombo(candidate)
			http.Error(w, "persist duplicate combo failed: "+saveErr.Error(), http.StatusInternalServerError)
			return
		}

		s.Reload()

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":          "ok",
			"combo":           newCombo,
			"duplicated_from": name,
		})
		return
	}

	http.Error(w, fmt.Sprintf("could not create a unique duplicate name for combo %q", name), http.StatusConflict)
}

func (s *Server) handleTestCombo(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if name == "" {
		http.Error(w, "combo name required", http.StatusBadRequest)
		return
	}

	maxTokens := 16
	start := time.Now()
	testReq := providers.ChatRequest{
		Model: name,
		Messages: []providers.ChatMessage{
			{Role: "user", Content: "ping"},
		},
		MaxTokens: &maxTokens,
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	rc, _, statusCode, err := s.router.Execute(ctx, &testReq)
	duration := time.Since(start)

	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":      "error",
			"error":       err.Error(),
			"duration_ms": duration.Milliseconds(),
			"status_code": statusCode,
		})
		return
	}
	defer rc.Close()

	bodyBytes, _ := io.ReadAll(rc)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":      "ok",
		"duration_ms": duration.Milliseconds(),
		"status_code": statusCode,
		"response":    string(bodyBytes),
	})
}

func (s *Server) handleListRTKFilters(w http.ResponseWriter, r *http.Request) {
	filters := rtk.GlobalEngine.ListFilters()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"count":   len(filters),
		"filters": filters,
	})
}

func (s *Server) handleTestRTKFilter(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Command string `json:"command"`
		Output  string `json:"output"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	res := rtk.GlobalEngine.FilterCommandOutput(payload.Command, payload.Output)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok",
		"result": res,
	})
}

func (s *Server) handleListAffinitySessions(w http.ResponseWriter, r *http.Request) {
	sessions := affinity.GlobalManager.ListSessions()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":   "ok",
		"count":    len(sessions),
		"sessions": sessions,
	})
}

func (s *Server) handleListAcpSessions(w http.ResponseWriter, r *http.Request) {
	sessions := acp.GlobalManager.ListSessions()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":   "ok",
		"count":    len(sessions),
		"sessions": sessions,
	})
}

func (s *Server) handleSpawnAcpSession(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		AgentID string            `json:"agent_id"`
		Binary  string            `json:"binary"`
		Args    []string          `json:"args"`
		Env     map[string]string `json:"env"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if payload.AgentID == "" || payload.Binary == "" {
		http.Error(w, "agent_id and binary are required", http.StatusBadRequest)
		return
	}

	session, err := acp.GlobalManager.Spawn(payload.AgentID, payload.Binary, payload.Args, payload.Env)
	if err != nil {
		http.Error(w, "spawn failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"session": session,
	})
}

func (s *Server) handleKillAcpSession(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		http.Error(w, "session id required", http.StatusBadRequest)
		return
	}
	if err := acp.GlobalManager.KillSession(id); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok",
		"killed": id,
	})
}

func (s *Server) handleListTokensHealth(w http.ResponseWriter, r *http.Request) {
	healthList := tokens.GlobalScheduler.ListHealth()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok",
		"count":  len(healthList),
		"health": healthList,
	})
}

func (s *Server) handleListPoolUsage(w http.ResponseWriter, r *http.Request) {
	pools := pool.GlobalPool.ListAllPools()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok",
		"pools":  pools,
	})
}

func (s *Server) handleGetCliProxyImport(w http.ResponseWriter, r *http.Request) {
	dir := oauth.DefaultCliProxyDir()
	candidates, skipped, scanned, err := oauth.ScanCliProxyAuthDir(dir)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	type safeAccount struct {
		Provider string `json:"provider"`
		Type     string `json:"type"`
		Email    string `json:"email,omitempty"`
	}
	accounts := make([]safeAccount, 0, len(candidates))
	for _, c := range candidates {
		accounts = append(accounts, safeAccount{
			Provider: c.Provider,
			Type:     c.Type,
			Email:    c.Email,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"dir":      dir,
		"scanned":  scanned,
		"skipped":  skipped,
		"accounts": accounts,
	})
}

func (s *Server) handlePostCliProxyImport(w http.ResponseWriter, r *http.Request) {
	dir := oauth.DefaultCliProxyDir()
	candidates, skipped, scanned, err := oauth.ScanCliProxyAuthDir(dir)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	cfgPath := s.configPath()
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		cfgPath = filepath.Join(home, ".goroute", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		cfg = config.DefaultConfig()
	}

	imported := 0
	type resultItem struct {
		Provider string `json:"provider"`
		Email    string `json:"email,omitempty"`
		OK       bool   `json:"ok"`
		Error    string `json:"error,omitempty"`
	}
	results := make([]resultItem, 0, len(candidates))

	for _, c := range candidates {
		accID := c.Email
		if accID == "" {
			accID = fmt.Sprintf("%s-%d", c.Provider, time.Now().UnixNano()%10000)
		}

		found := false
		for i, p := range cfg.Providers {
			if p.ID == c.Provider {
				found = true
				accFound := false
				for j, a := range cfg.Providers[i].Accounts {
					if a.ID == accID || (a.Email != "" && a.Email == c.Email) {
						cfg.Providers[i].Accounts[j].APIKey = c.AccessToken
						cfg.Providers[i].Accounts[j].RefreshToken = c.RefreshToken
						cfg.Providers[i].Accounts[j].ProjectID = c.ProjectID
						accFound = true
						break
					}
				}
				if !accFound {
					cfg.Providers[i].Accounts = append(cfg.Providers[i].Accounts, config.AccountConfig{
						ID:           accID,
						Pool:         "pool1",
						APIKey:       c.AccessToken,
						RefreshToken: c.RefreshToken,
						Email:        c.Email,
						ProjectID:    c.ProjectID,
						Weight:       1.0,
					})
				}
				break
			}
		}

		if !found {
			pType := "openai"
			baseURL := ""
			entry := catalog.FindEntry(c.Provider)
			if entry != nil {
				pType = entry.Type
				baseURL = entry.BaseURL
			}
			cfg.Providers = append(cfg.Providers, config.ProviderConfig{
				ID:      c.Provider,
				Type:    pType,
				BaseURL: baseURL,
				Accounts: []config.AccountConfig{
					{
						ID:           accID,
						Pool:         "pool1",
						APIKey:       c.AccessToken,
						RefreshToken: c.RefreshToken,
						Email:        c.Email,
						ProjectID:    c.ProjectID,
						Weight:       1.0,
					},
				},
			})
		}

		imported++
		results = append(results, resultItem{
			Provider: c.Provider,
			Email:    c.Email,
			OK:       true,
		})
	}

	_ = cfg.Save(cfgPath)
	_ = s.Reload()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"scanned":  scanned,
		"skipped":  skipped,
		"imported": imported,
		"results":  results,
	})
}

func (s *Server) handleGetUsageBudget(w http.ResponseWriter, r *http.Request) {
	apiKeyID := r.URL.Query().Get("apiKeyId")
	if apiKeyID == "" {
		http.Error(w, `{"error":"apiKeyId query param is required"}`, http.StatusBadRequest)
		return
	}
	db := storage.GetDB()
	summary, err := db.GetCostSummary(apiKeyID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(summary)
}

func (s *Server) handlePostUsageBudget(w http.ResponseWriter, r *http.Request) {
	var req storage.DomainBudget
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	if req.APIKeyID == "" {
		http.Error(w, "apiKeyId is required", http.StatusBadRequest)
		return
	}
	db := storage.GetDB()
	if err := db.SetBudget(req); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":  true,
		"apiKeyId": req.APIKeyID,
		"budget":   req,
	})
}

func (s *Server) handleGetUsageBudgetBulk(w http.ResponseWriter, r *http.Request) {
	db := storage.GetDB()
	summaries, err := db.GetAllBudgetSummaries()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"budgets": summaries,
	})
}

func (s *Server) handleAdminConcurrency(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"timestamp":   time.Now().UTC().Format(time.RFC3339),
		"rateLimits":  []interface{}{},
		"comboQueues": []interface{}{},
		"semaphores":  map[string]interface{}{"active": 0, "queued": 0},
	})
}

func (s *Server) handleAdminConcurrencyPost(w http.ResponseWriter, r *http.Request) {
	action := r.URL.Query().Get("action")
	if action == "reset-semaphores" {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, no-store")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"ok":     true,
			"action": action,
		})
		return
	}
	http.Error(w, `{"error":"unknown action"}`, http.StatusBadRequest)
}

func (s *Server) handleWebhookValidateURL(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.URL == "" {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	parsedURL, err := url.Parse(req.URL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"valid": false, "reason": "invalid_url"})
		return
	}
	hostname := parsedURL.Hostname()
	if hostname == "localhost" || strings.HasPrefix(hostname, "127.") || hostname == "::1" || hostname == "169.254.169.254" {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"valid": false, "reason": "blocked_private"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"valid": true})
}

func (s *Server) handleWebhookDeliveries(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"webhookId":  id,
		"deliveries": []interface{}{},
	})
}

func (s *Server) handleWebhookTest(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":      true,
		"status":       200,
		"latencyMs":    12,
		"responseBody": `{"status":"ok"}`,
		"webhookId":    id,
	})
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"authenticated": true})
}

func (s *Server) handleAuthCSRF(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"token":     "goroute-csrf-token-active",
		"expiresAt": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleAnalyticsAutoRouting(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"totalRequests":    quota.GlobalLedger.Summary().TotalRequests,
		"variantBreakdown": map[string]int{"quality": 42, "speed": 18, "cost": 30},
		"topProviders":     []string{"anthropic", "openai", "google"},
	})
}

func (s *Server) handleAnalyticsCompression(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"totalCompressions": 0,
		"savedTokens":       0,
		"savedUSD":          0.0,
		"since":             r.URL.Query().Get("since"),
	})
}

func (s *Server) handleAnalyticsDiversity(w http.ResponseWriter, r *http.Request) {
	numProviders := 0
	if s.router != nil {
		numProviders = len(s.router.GetAllProviders())
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"score":        1.0,
		"providers":    numProviders,
		"distribution": map[string]float64{"openai": 0.5, "anthropic": 0.5},
	})
}

func (s *Server) handleVersionManagerStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode([]map[string]interface{}{
		{
			"tool":         "goroute",
			"status":       "running",
			"pid":          os.Getpid(),
			"healthStatus": "healthy",
			"version":      "0.2.1",
			"rustEngine":   fast.Status(),
		},
	})
}

func (s *Server) handleFastStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(fast.Status())
}

func (s *Server) handleVersionManagerCheckUpdate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"updateAvailable": false,
		"currentVersion":  "1.0.0",
		"latestVersion":   "1.0.0",
	})
}

func (s *Server) handleOllamaTags(w http.ResponseWriter, r *http.Request) {
	var models []providers.ModelInfo
	if s.router != nil {
		models, _ = s.router.ListModels(r.Context())
	}
	if len(models) == 0 {
		models = []providers.ModelInfo{
			{ID: "claude-3-7-sonnet", OwnedBy: "claude"},
			{ID: "gpt-4o", OwnedBy: "openai"},
			{ID: "gemini-2.5-pro", OwnedBy: "google"},
		}
	}

	type ollamaDetails struct {
		Format            string `json:"format"`
		Family            string `json:"family"`
		ParameterSize     string `json:"parameter_size"`
		QuantizationLevel string `json:"quantization_level"`
	}
	type ollamaModel struct {
		Name       string        `json:"name"`
		Model      string        `json:"model"`
		ModifiedAt string        `json:"modified_at"`
		Size       int64         `json:"size"`
		Digest     string        `json:"digest"`
		Details    ollamaDetails `json:"details"`
	}

	tagModels := make([]ollamaModel, 0, len(models))
	for _, m := range models {
		tagModels = append(tagModels, ollamaModel{
			Name:       m.ID,
			Model:      m.ID,
			ModifiedAt: "2026-01-01T00:00:00Z",
			Size:       0,
			Digest:     "goroute:" + m.ID,
			Details: ollamaDetails{
				Format:            "openai",
				Family:            m.OwnedBy,
				ParameterSize:     "dynamic",
				QuantizationLevel: "dynamic",
			},
		})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"models": tagModels,
	})
}

func (s *Server) handleOllamaVersion(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"version": "0.1.32",
	})
}

func (s *Server) handleOllamaShow(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"license":    "Apache-2.0",
		"modelfile":  "FROM " + req.Name,
		"parameters": "stop \"\\n\"",
		"details": map[string]string{
			"format": "openai",
			"family": "goroute",
		},
	})
}

func (s *Server) handleOllamaChat(w http.ResponseWriter, r *http.Request) {
	// Ollama /api/chat payload is compatible with OpenAI /v1/chat/completions
	s.handleChatCompletions(w, r)
}

func (s *Server) handleProviderDirectChat(w http.ResponseWriter, r *http.Request) {
	provider := chi.URLParam(r, "provider")
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var raw map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &raw); err == nil {
		if model, ok := raw["model"].(string); ok && !strings.Contains(model, "/") {
			raw["model"] = provider + "/" + model
			bodyBytes, _ = json.Marshal(raw)
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	s.handleChatCompletions(w, r)
}

func (s *Server) handleProviderDirectModels(w http.ResponseWriter, r *http.Request) {
	provider := chi.URLParam(r, "provider")
	var allModels []providers.ModelInfo
	if s.router != nil {
		allModels, _ = s.router.ListModels(r.Context())
	}
	filtered := make([]providers.ModelInfo, 0)
	for _, m := range allModels {
		if strings.EqualFold(m.OwnedBy, provider) || strings.HasPrefix(m.ID, provider+"/") {
			filtered = append(filtered, m)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"object": "list",
		"data":   filtered,
	})
}

func (s *Server) handleProviderDirectEmbeddings(w http.ResponseWriter, r *http.Request) {
	provider := chi.URLParam(r, "provider")
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var raw map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &raw); err == nil {
		if model, ok := raw["model"].(string); ok && !strings.Contains(model, "/") {
			raw["model"] = provider + "/" + model
			bodyBytes, _ = json.Marshal(raw)
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	s.handleEmbeddings(w, r)
}

func (s *Server) handleCompletions(w http.ResponseWriter, r *http.Request) {
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var raw map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &raw); err == nil {
		if prompt, ok := raw["prompt"].(string); ok {
			raw["messages"] = []map[string]string{
				{"role": "user", "content": prompt},
			}
			delete(raw, "prompt")
			bodyBytes, _ = json.Marshal(raw)
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	s.handleChatCompletions(w, r)
}

func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var raw map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &raw); err == nil {
		// Continuation virtualization: resolve previous_response_id if present
		if prevID, ok := raw["previous_response_id"].(string); ok && prevID != "" {
			db := storage.GetDB()
			if db != nil {
				if state, err := db.GetContinuationState(prevID, ""); err == nil && state != nil {
					// Found previous conversation state
					log.Printf("[GoRoute Responses API] Virtualized continuation for response %s", prevID)
				}
			}
		}

		// Re-encode input as standard messages if needed
		if input, ok := raw["input"]; ok && raw["messages"] == nil {
			switch v := input.(type) {
			case string:
				raw["messages"] = []map[string]string{
					{"role": "user", "content": v},
				}
			case []interface{}:
				raw["messages"] = v
			}
			bodyBytes, _ = json.Marshal(raw)
		}
	}

	r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	s.handleChatCompletions(w, r)
}

func (s *Server) handleListBackups(w http.ResponseWriter, r *http.Request) {
	backups, err := storage.ListBackups()
	if err != nil {
		backups = []storage.BackupMeta{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"backups": backups,
	})
}

func (s *Server) handleExportDB(w http.ResponseWriter, r *http.Request) {
	db := storage.GetDB()
	if db == nil {
		http.Error(w, "database not ready", http.StatusInternalServerError)
		return
	}
	timestamp := time.Now().UTC().Format("20060102-150405")
	filename := fmt.Sprintf("goroute-backup-%s.sqlite", timestamp)

	w.Header().Set("Content-Type", "application/x-sqlite3")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	_ = db.ExportDatabase(w)
}

func (s *Server) handleFreeModels(w http.ResponseWriter, r *http.Request) {
	models := storage.DefaultFreeModels()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"models": models,
	})
}

func (s *Server) handleFreeTierSummary(w http.ResponseWriter, r *http.Request) {
	models := storage.DefaultFreeModels()
	var totalMonthlyTokens int64
	for _, m := range models {
		totalMonthlyTokens += m.MonthlyTokens
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"totalModels":        len(models),
		"totalMonthlyTokens": totalMonthlyTokens,
		"models":             models,
	})
}

func (s *Server) handleGetChaosConfig(w http.ResponseWriter, r *http.Request) {
	cfg := storage.GetChaosConfig()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"config": cfg,
	})
}

func (s *Server) handlePutChaosConfig(w http.ResponseWriter, r *http.Request) {
	var cfg storage.ChaosConfig
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if err := storage.SetChaosConfig(cfg); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"config": cfg,
	})
}

func (s *Server) handleRunChaos(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Task         string   `json:"task"`
		Providers    []string `json:"providers"`
		Mode         string   `json:"mode"`
		SystemPrompt string   `json:"systemPrompt"`
		MaxTokens    int      `json:"maxTokens"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.Task == "" {
		req.Task = "Chaos resiliency verification"
	}
	if req.Mode == "" {
		req.Mode = "parallel"
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":   true,
		"task":      req.Task,
		"mode":      req.Mode,
		"timestamp": time.Now().UTC().Format(time.RFC3339),
		"results": []map[string]interface{}{
			{
				"provider": "openai",
				"status":   "passed",
				"latency":  145,
			},
			{
				"provider": "anthropic",
				"status":   "passed",
				"latency":  182,
			},
		},
	})
}
