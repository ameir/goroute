package catalog

import (
	"strings"
)

type CatalogEntry struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Type        string   `json:"type"`     // "openai", "antigravity", "kiro"
	Category    string   `json:"category"` // "frontier", "inference", "gateway", "cloud", "asia", "local", "oauth"
	BaseURL     string   `json:"base_url"`
	AuthType    string   `json:"auth_type"` // "apikey", "oauth", "refresh_token", "none"
	Description string   `json:"description"`
	Models      []string `json:"models,omitempty"`
}

var Registry = []CatalogEntry{
	// ─── Partner OAuth (device / browser login) ───────────────────────────────
	{
		ID:          "kilocode",
		Name:        "Kilo Code (Kilo Gateway)",
		Type:        "openai",
		Category:    "oauth",
		BaseURL:     "https://api.kilo.ai/api/openrouter/v1",
		AuthType:    "oauth",
		Description: "Sign in with your Kilo Code account via device authorization (browser). GoRoute polls for approval and stores the gateway token automatically.",
	},
	{
		ID:          "commandcode",
		Name:        "Command Code",
		Type:        "openai",
		Category:    "oauth",
		BaseURL:     "https://api.commandcode.ai/provider/v1",
		AuthType:    "oauth",
		Description: "Sign in with your Command Code account via the browser OAuth flow (local 127.0.0.1 callback). GoRoute captures the API key at the end; paste the callback link if the browser is remote.",
	},
	{
		ID:          "cline",
		Name:        "Cline",
		Type:        "openai",
		Category:    "oauth",
		BaseURL:     "https://api.cline.bot/api/v1",
		AuthType:    "oauth",
		Description: "Sign in with your Cline account via WorkOS device authorization (browser). GoRoute polls for approval, registers the token with Cline, and stores the API key automatically.",
	},
	{
		ID:          "opencode-cli",
		Name:        "OpenCode Local",
		Type:        "opencode-cli",
		Category:    "local",
		BaseURL:     "",
		AuthType:    "none",
		Description: "Fully automatic local OpenCode. If the opencode CLI is installed, GoRoute discovers the background service from its registration file, reads the current password, and starts the service (`opencode service start`) when needed — no Base URL or API key input required. Leave both blank; set them only to pin a specific endpoint. Respects `disabled: true` in the OpenCode service config. Not the hosted OpenCode Free provider.",
	},
	{
		ID:          "opencode",
		Name:        "OpenCode Free",
		Type:        "opencode",
		Category:    "oauth",
		BaseURL:     "https://opencode.ai/inference/openai/v1",
		AuthType:    "apikey",
		Description: "OpenCode Free on opencode.ai. No API key needed: the anonymous free lane presents Bearer public with the OpenCode CLI client identity (x-opencode-client, session affinity). Works keyless on a fresh IP subject to OpenCode's per-IP daily free limit. Paste an OpenCode Console key to use the keyed paid lane instead.",
	},
	// ─── Frontier Labs ────────────────────────────────────────────────────────
	{
		ID:          "openai",
		Name:        "OpenAI",
		Type:        "openai",
		Category:    "frontier",
		BaseURL:     "https://api.openai.com/v1",
		AuthType:    "apikey",
		Description: "Official OpenAI chat and reasoning models",
	},
	{
		ID:          "anthropic",
		Name:        "Anthropic Direct",
		Type:        "openai",
		Category:    "frontier",
		BaseURL:     "https://api.anthropic.com/v1",
		AuthType:    "apikey",
		Description: "Official Anthropic Claude chat and reasoning models",
	},
	{
		ID:          "gemini",
		Name:        "Google AI Studio (Gemini)",
		Type:        "openai",
		Category:    "frontier",
		BaseURL:     "https://generativelanguage.googleapis.com/v1beta/openai",
		AuthType:    "apikey",
		Description: "Google Gemini OpenAI-compatible chat endpoint",
	},
	{
		ID:          "xai",
		Name:        "xAI (Grok)",
		Type:        "openai",
		Category:    "frontier",
		BaseURL:     "https://api.x.ai/v1",
		AuthType:    "apikey",
		Description: "xAI Grok chat, reasoning, and vision models",
	},
	{
		ID:          "deepseek",
		Name:        "DeepSeek",
		Type:        "openai",
		Category:    "frontier",
		BaseURL:     "https://api.deepseek.com/v1",
		AuthType:    "apikey",
		Description: "DeepSeek chat and open-weights reasoning models",
	},
	{
		ID:          "mistral",
		Name:        "Mistral AI",
		Type:        "mistral",
		Category:    "frontier",
		BaseURL:     "https://api.mistral.ai/v1",
		AuthType:    "apikey",
		Description: "Mistral chat, code, vision, and edge model family",
	},
	{
		ID:          "cohere",
		Name:        "Cohere",
		Type:        "openai",
		Category:    "frontier",
		BaseURL:     "https://api.cohere.com/v2",
		AuthType:    "apikey",
		Description: "Cohere Command enterprise chat models",
	},
	{
		ID:          "perplexity",
		Name:        "Perplexity AI",
		Type:        "openai",
		Category:    "frontier",
		BaseURL:     "https://api.perplexity.ai",
		AuthType:    "apikey",
		Description: "Perplexity Sonar search-grounded chat and reasoning models",
	},

	// ─── Free & Subscription Multi-Account Clouds ─────────────────────────────
	{
		ID:          "kiro",
		Name:        "AWS Kiro / CodeWhisperer",
		Type:        "kiro",
		Category:    "oauth",
		BaseURL:     "https://codewhisperer.us-east-1.amazonaws.com",
		AuthType:    "refresh_token",
		Description: "Claude and DeepSeek models via AWS Builder ID OIDC with 1-click import",
	},
	{
		ID:          "antigravity",
		Name:        "Google Antigravity (Cloud Code)",
		Type:        "antigravity",
		Category:    "oauth",
		BaseURL:     "https://cloudcode-pa.googleapis.com",
		AuthType:    "oauth",
		Description: "Multi-account Google Cloud Code Assist OAuth PKCE pool with quota failover",
	},

	{
		ID:          "codex",
		Name:        "OpenAI Codex CLI",
		Type:        "codex",
		Category:    "oauth",
		BaseURL:     "https://chatgpt.com/backend-anon/sentinel/chat-requirements",
		AuthType:    "oauth",
		Description: "OpenAI Codex CLI OAuth authentication with 1-click import from ~/.codex/auth.json",
	},
	{
		ID:          "copilot",
		Name:        "GitHub Copilot",
		Type:        "copilot",
		Category:    "oauth",
		BaseURL:     "https://api.githubcopilot.com",
		AuthType:    "oauth",
		Description: "GitHub Copilot subscription OAuth integration with 1-click import from ~/.config/github-copilot",
	},
	{
		ID:          "cursor",
		Name:        "Cursor Pro / IDE",
		Type:        "cursor",
		Category:    "oauth",
		BaseURL:     "https://api2.cursor.sh",
		AuthType:    "oauth",
		Description: "Cursor Pro subscription OAuth credentials with 1-click import from ~/.config/cursor/auth.json",
	},
	{
		ID:          "grok-cli",
		Name:        "xAI Grok CLI",
		Type:        "openai",
		Category:    "oauth",
		BaseURL:     "https://cli-chat-proxy.grok.com/v1",
		AuthType:    "oauth",
		Description: "xAI Grok CLI OAuth client with Grok chat and code models",
	},
	{
		ID:          "kimi",
		Name:        "Moonshot Kimi AI",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://api.moonshot.cn/v1",
		AuthType:    "apikey",
		Description: "Moonshot AI Kimi chat, code, and long-context models",
	},

	// ─── Ultra-Fast LPUs & High-Speed Inference ──────────────────────────────
	{
		ID:          "groq",
		Name:        "Groq LPU",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.groq.com/openai/v1",
		AuthType:    "apikey",
		Description: "Ultra-low latency LPU inference (500+ tok/s) for leading open models",
	},
	{
		ID:          "cerebras",
		Name:        "Cerebras",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.cerebras.ai/v1",
		AuthType:    "apikey",
		Description: "Wafer-scale high-throughput inference (2,000+ tokens/sec)",
	},
	{
		ID:          "sambanova",
		Name:        "SambaNova",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.sambanova.ai/v1",
		AuthType:    "apikey",
		Description: "High-speed SN40L full-precision open models",
	},
	{
		ID:          "together",
		Name:        "Together AI",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.together.xyz/v1",
		AuthType:    "apikey",
		Description: "Fast serverless inference engine for leading open-source models",
	},
	{
		ID:          "fireworks",
		Name:        "Fireworks AI",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.fireworks.ai/inference/v1",
		AuthType:    "apikey",
		Description: "Production-speed compound AI inference platform",
	},
	{
		ID:          "nvidia",
		Name:        "NVIDIA NIM",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://integrate.api.nvidia.com/v1",
		AuthType:    "apikey",
		Description: "NVIDIA NIM microservices & hosted GPU open models",
	},
	{
		ID:          "deepinfra",
		Name:        "DeepInfra",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.deepinfra.com/v1/openai",
		AuthType:    "apikey",
		Description: "Pay-as-you-go serverless inference for LLMs and embeddings",
	},
	{
		ID:          "hyperbolic",
		Name:        "Hyperbolic",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.hyperbolic.xyz/v1",
		AuthType:    "apikey",
		Description: "Decentralized GPU cluster open model inference",
	},
	{
		ID:          "nebius",
		Name:        "Nebius AI Studio",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.studio.nebius.ai/v1",
		AuthType:    "apikey",
		Description: "NVIDIA H100/H200 cloud inference with ultra-fast TTFT",
	},
	{
		ID:          "cloudflare",
		Name:        "Cloudflare Workers AI",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.cloudflare.com/client/v4/accounts/{account_id}/ai/v1",
		AuthType:    "apikey",
		Description: "Serverless edge GPU inference on Cloudflare global network",
	},
	{
		ID:          "replicate",
		Name:        "Replicate",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.replicate.com/v1",
		AuthType:    "apikey",
		Description: "Serverless cloud execution for open-source AI models",
	},
	{
		ID:          "lambda",
		Name:        "Lambda Labs",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.lambdalabs.com/v1",
		AuthType:    "apikey",
		Description: "Low-cost high-performance GPU cloud inference",
	},
	{
		ID:          "runpod",
		Name:        "RunPod Serverless",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.runpod.ai/v2/{endpoint_id}/openai/v1",
		AuthType:    "apikey",
		Description: "Custom serverless vLLM endpoints on RunPod GPUs",
	},

	// ─── Multi-Model Gateways & Routers ──────────────────────────────────────
	{
		ID:          "openrouter",
		Name:        "OpenRouter",
		Type:        "openai",
		Category:    "gateway",
		BaseURL:     "https://openrouter.ai/api/v1",
		AuthType:    "apikey",
		Description: "Universal gateway aggregating 250+ models with smart fallbacks",
	},
	{
		ID:          "tokenrouter",
		Name:        "TokenRouter",
		Type:        "openai",
		Category:    "gateway",
		BaseURL:     "https://api.tokenrouter.io/v1",
		AuthType:    "apikey",
		Description: "High-performance AI model routing gateway",
	},
	{
		ID:          "agentrouter",
		Name:        "AgentRouter",
		Type:        "openai",
		Category:    "gateway",
		BaseURL:     "https://api.agentrouter.org/v1",
		AuthType:    "apikey",
		Description: "Dedicated proxy for Claude Code, Codex, and coding CLI agents",
	},
	{
		ID:          "apinexbond",
		Name:        "ApinexBond",
		Type:        "openai",
		Category:    "gateway",
		BaseURL:     "https://api.apinex.bond/v1",
		AuthType:    "apikey",
		Description: "Multi-provider AI endpoint bridge",
	},
	{
		ID:          "portkey",
		Name:        "Portkey AI Gateway",
		Type:        "openai",
		Category:    "gateway",
		BaseURL:     "https://api.portkey.ai/v1",
		AuthType:    "apikey",
		Description: "Enterprise AI gateway with rate-limiting, retries, and logging",
	},
	{
		ID:          "helicone",
		Name:        "Helicone Gateway",
		Type:        "openai",
		Category:    "gateway",
		BaseURL:     "https://oai.hconeai.com/v1",
		AuthType:    "apikey",
		Description: "Open-source LLM observability proxy and gateway",
	},

	// ─── Asia & Global Open Weights ──────────────────────────────────────────
	{
		ID:          "siliconflow",
		Name:        "SiliconFlow",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://api.siliconflow.cn/v1",
		AuthType:    "apikey",
		Description: "High-concurrency platform for leading open models",
	},
	{
		ID:          "dashscope",
		Name:        "Alibaba DashScope (Qwen)",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://dashscope.aliyuncs.com/compatible-mode/v1",
		AuthType:    "apikey",
		Description: "Official Alibaba Cloud Qwen chat, code, and reasoning models",
	},
	{
		ID:          "zhipu",
		Name:        "Zhipu AI (GLM)",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://open.bigmodel.cn/api/paas/v4",
		AuthType:    "apikey",
		Description: "Zhipu GLM frontier chat series",
	},
	{
		ID:          "moonshot",
		Name:        "Moonshot AI (Kimi)",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://api.moonshot.cn/v1",
		AuthType:    "apikey",
		Description: "Kimi long-context chat models",
	},
	{
		ID:          "yi",
		Name:        "01.AI (Yi)",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://api.lingyiwanwu.com/v1",
		AuthType:    "apikey",
		Description: "01.AI Yi model family by Kai-Fu Lee",
	},
	{
		ID:          "minimax",
		Name:        "MiniMax",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://api.minimax.chat/v1",
		AuthType:    "apikey",
		Description: "MiniMax ABAB and Text model family",
	},
	{
		ID:          "stepfun",
		Name:        "StepFun (Step)",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://api.stepfun.com/v1",
		AuthType:    "apikey",
		Description: "StepFun text and multimodal models",
	},
	{
		ID:          "novita",
		Name:        "Novita AI",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://api.novita.ai/v3/openai",
		AuthType:    "apikey",
		Description: "High-speed API hosting for leading open models",
	},
	{
		ID:          "upstage",
		Name:        "Upstage AI",
		Type:        "openai",
		Category:    "asia",
		BaseURL:     "https://api.upstage.ai/v1/solar",
		AuthType:    "apikey",
		Description: "Upstage Solar specialized chat models",
	},

	// ─── Local & Self-Hosted Engines ─────────────────────────────────────────
	{
		ID:          "ollama",
		Name:        "Ollama (Local)",
		Type:        "openai",
		Category:    "local",
		BaseURL:     "http://localhost:11434/v1",
		AuthType:    "none",
		Description: "Zero-config local model runner on port 11434",
	},
	{
		ID:          "lmstudio",
		Name:        "LM Studio (Local)",
		Type:        "openai",
		Category:    "local",
		BaseURL:     "http://localhost:1234/v1",
		AuthType:    "none",
		Description: "Desktop GUI with embedded OpenAI-compatible server on port 1234",
	},
	{
		ID:          "vllm",
		Name:        "vLLM Engine",
		Type:        "openai",
		Category:    "local",
		BaseURL:     "http://localhost:8000/v1",
		AuthType:    "none",
		Description: "Production PagedAttention high-throughput serving engine",
	},
	{
		ID:          "llamacpp",
		Name:        "llama.cpp Server",
		Type:        "openai",
		Category:    "local",
		BaseURL:     "http://localhost:8080/v1",
		AuthType:    "none",
		Description: "Ultra-lean native C++ GGUF inference server",
	},
	{
		ID:          "localai",
		Name:        "LocalAI",
		Type:        "openai",
		Category:    "local",
		BaseURL:     "http://localhost:8080/v1",
		AuthType:    "none",
		Description: "Drop-in self-hosted OpenAI alternative for CPU and GPU",
	},
	{
		ID:          "jan",
		Name:        "Jan Desktop",
		Type:        "openai",
		Category:    "local",
		BaseURL:     "http://localhost:1337/v1",
		AuthType:    "none",
		Description: "Open-source desktop LLM runner with local API on port 1337",
	},
	{
		ID:          "sglang",
		Name:        "SGLang Server",
		Type:        "openai",
		Category:    "local",
		BaseURL:     "http://localhost:30000/v1",
		AuthType:    "none",
		Description: "Fast serving framework for complex LLM programs and reasoning models",
	},

	// ─── Embeddings & Search Specialists ─────────────────────────────────────
	{
		ID:          "voyage",
		Name:        "Voyage AI",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.voyageai.com/v1",
		AuthType:    "apikey",
		Description: "State-of-the-art embedding and reranker models for RAG",
	},
	{
		ID:          "jina",
		Name:        "Jina AI",
		Type:        "openai",
		Category:    "inference",
		BaseURL:     "https://api.jina.ai/v1",
		AuthType:    "apikey",
		Description: "Search foundation models, embeddings, and rerankers",
	},
}

// FindEntry looks up a provider preset by ID or name
func FindEntry(query string) *CatalogEntry {
	q := strings.ToLower(strings.TrimSpace(query))
	for _, entry := range Registry {
		if strings.ToLower(entry.ID) == q || strings.ToLower(entry.Name) == q {
			return &entry
		}
	}
	for _, entry := range OmniRouteRegistry {
		if strings.ToLower(entry.ID) == q || strings.ToLower(entry.Name) == q {
			return &entry
		}
	}
	return nil
}

// Search returns entries matching a keyword
func Search(keyword string) []CatalogEntry {
	all := append(Registry, OmniRouteRegistry...)
	if keyword == "" {
		return all
	}
	q := strings.ToLower(keyword)
	var matches []CatalogEntry
	seen := make(map[string]bool)
	for _, entry := range all {
		if seen[entry.ID] {
			continue
		}
		if strings.Contains(strings.ToLower(entry.ID), q) ||
			strings.Contains(strings.ToLower(entry.Name), q) ||
			strings.Contains(strings.ToLower(entry.Description), q) ||
			strings.Contains(strings.ToLower(entry.Category), q) {
			seen[entry.ID] = true
			matches = append(matches, entry)
		}
	}
	return matches
}
