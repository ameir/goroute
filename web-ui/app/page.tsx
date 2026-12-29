'use client';

import React, { useState, useEffect, useMemo, useRef } from 'react';
import LoginScreen from './LoginScreen';
import ProxySettingsPanel from './ProxySettingsPanel';
import AccountSettingsPanel from './AccountSettingsPanel';
import ConfigTransferPanel from './ConfigTransferPanel';
import ApiKeysPanel from './ApiKeysPanel';
import {
  buildDashboardLocation,
  parseDashboardLocation,
  type DashboardTab,
} from './dashboard-url';
import {
  Activity,
  Globe,
  Cpu,
  Brain,
  CheckCircle,
  XCircle,
  HelpCircle,
  Lock,
  LogOut,
  ArrowLeft,
  Layers,
  Cloud,
  Shield,
  Zap,
  Terminal,
  Server,
  RefreshCw,
  Search,
  Plus,
  Play,
  Sun,
  Moon,
  ExternalLink,
  CheckCircle2,
  AlertTriangle,
  Radio,
  Clock,
  ArrowRight,
  Database,
  Sliders,
  Send,
  Eye,
  Trash2,
  Key,
  Flame,
  Check,
  ChevronRight,
  ChevronDown,
  ChevronLeft,
  Filter,
  Copy,
  RotateCcw,
  Sparkles,
  Settings,
  X,
  SlidersHorizontal,
  Download,
  Power,
  FileCode,
  Code2,
  Unlink,
  ArrowUpDown,
  CheckCheck,
  Save,
  FileText,
  History,
  Edit3,
  Mail,
  KeyRound,
  Shuffle,
  ChevronUp,
  Unlock,
  User,
  CheckSquare,
  Square
} from 'lucide-react';

interface Account {
  id: string;
  pool?: string;
  email?: string;
  project_id?: string;
  disabled?: boolean;
  weight?: number;
  has_token?: boolean;
  /** Synthetic row for providers with a provider-level API key and no accounts. */
  is_key?: boolean;
  key_preview?: string;
}

interface Provider {
  id: string;
  label: string;
  type: string;
  status: string;
  details?: {
    type: string;
    strategy?: string;
    disabled?: boolean;
    accounts_count?: number;
    accounts?: Account[];
    base_url?: string;
  };
}

// Cap sync-failure detail in toasts: first 3 failed providers, each error truncated to 80 chars.
const SYNC_FAILURE_DISPLAY_CAP = 3;
const SYNC_FAILURE_ERROR_MAX = 80;

// Read a response body as JSON without throwing on non-JSON error bodies
// (e.g. a proxy's plain-text 502 or a legacy plain-text endpoint error):
// fall back to { error: text } so callers can surface a readable message.
async function readJsonResponse(res: Response): Promise<any> {
  const text = await res.text();
  if (!text) return {};
  try {
    return JSON.parse(text);
  } catch {
    return { error: text.trim() || `HTTP ${res.status}` };
  }
}

function formatSyncFailures(results: any[] | undefined): string {
  const failed = (results ?? []).filter((r: any) => r?.status === 'error');
  if (failed.length === 0) return '';
  const shown = failed.slice(0, SYNC_FAILURE_DISPLAY_CAP);
  const parts = shown.map((r: any) => {
    const name = r.provider ?? 'unknown';
    const err = typeof r.error === 'string' ? r.error.trim() : '';
    if (!err) return name;
    const truncated = err.length > SYNC_FAILURE_ERROR_MAX ? `${err.slice(0, SYNC_FAILURE_ERROR_MAX)}…` : err;
    return `${name} (${truncated})`;
  });
  const extra = failed.length - shown.length;
  return extra > 0 ? `${parts.join(', ')}, +${extra} more` : parts.join(', ');
}

function ProviderBadgeIcon({ id, className = "h-4 w-4" }: { id: string; className?: string }) {
  if (id.includes('antigravity')) return <Zap className={className} />;
  if (id.includes('kiro')) return <Cloud className={className} />;
  if (id.includes('codex')) return <Terminal className={className} />;
  if (id.includes('copilot')) return <Layers className={className} />;
  if (id.includes('cursor')) return <Cpu className={className} />;
  if (id.includes('deepseek')) return <Database className={className} />;
  if (id.includes('openai')) return <Sparkles className={className} />;
  if (id.includes('anthropic')) return <Cpu className={className} />;
  if (id.includes('gemini')) return <Sparkles className={className} />;
  if (id.includes('groq')) return <Zap className={className} />;
  return <Server className={className} />;
}

const PROVIDER_TEMPLATES = [
  { id: 'anthropic', name: 'Anthropic Direct', baseUrl: 'https://api.anthropic.com/v1', type: 'openai', category: 'popular', hint: 'Claude 3.7 Sonnet, Claude 3.5 Sonnet, Haiku 3.5' },
  { id: 'openai', name: 'OpenAI Direct', baseUrl: 'https://api.openai.com/v1', type: 'openai', category: 'popular', hint: 'GPT-4o, o3-mini, o1, GPT-4-turbo' },
  { id: 'gemini', name: 'Google Gemini', baseUrl: 'https://generativelanguage.googleapis.com/v1beta/openai', type: 'openai', category: 'popular', hint: 'Gemini 2.5 Flash, Gemini 2.0 Pro, Gemini 1.5' },
  { id: 'deepseek', name: 'DeepSeek Direct', baseUrl: 'https://api.deepseek.com/v1', type: 'openai', category: 'popular', hint: 'DeepSeek V3 671B, DeepSeek R1 Reasoning' },
  { id: 'groq', name: 'Groq LPU', baseUrl: 'https://api.groq.com/openai/v1', type: 'openai', category: 'popular', hint: 'Ultra-fast LPU inference (Llama 3.3 70B, Mixtral)' },
  { id: 'nvidia', name: 'NVIDIA NIM', baseUrl: 'https://integrate.api.nvidia.com/v1', type: 'openai', category: 'popular', hint: 'NVIDIA NIM enterprise microservices & open models' },
  { id: 'xai', name: 'xAI Grok', baseUrl: 'https://api.x.ai/v1', type: 'openai', category: 'popular', hint: 'Grok 2, Grok 3, Grok Vision' },
  { id: 'mistral', name: 'Mistral AI', baseUrl: 'https://api.mistral.ai/v1', type: 'openai', category: 'popular', hint: 'Mistral Large 2, Codestral 2501, Pixtral' },
  { id: 'together', name: 'Together AI', baseUrl: 'https://api.together.xyz/v1', type: 'openai', category: 'popular', hint: 'Fast cloud hosting for open-source AI models' },
  { id: 'openrouter', name: 'OpenRouter', baseUrl: 'https://openrouter.ai/api/v1', type: 'openai', category: 'popular', hint: 'Universal LLM aggregator with 200+ models' },
  { id: 'perplexity', name: 'Perplexity AI', baseUrl: 'https://api.perplexity.ai', type: 'openai', category: 'popular', hint: 'Sonar Reasoning, Sonar Pro web-grounded models' },
  { id: 'cerebras', name: 'Cerebras', baseUrl: 'https://api.cerebras.ai/v1', type: 'openai', category: 'cloud', hint: 'Wafer-scale engine with world-record generation speed' },
  { id: 'sambanova', name: 'SambaNova', baseUrl: 'https://api.sambanova.ai/v1', type: 'openai', category: 'cloud', hint: 'Reconfigurable dataflow unit high-speed inference' },
  { id: 'hyperbolic', name: 'Hyperbolic', baseUrl: 'https://api.hyperbolic.xyz/v1', type: 'openai', category: 'cloud', hint: 'Decentralized high-throughput compute for open LLMs' },
  { id: 'fireworks', name: 'Fireworks AI', baseUrl: 'https://api.fireworks.ai/inference/v1', type: 'openai', category: 'cloud', hint: 'Production-ready open-source model inference' },
  { id: 'cohere', name: 'Cohere', baseUrl: 'https://api.cohere.com/v2', type: 'openai', category: 'cloud', hint: 'Command R+, Command R enterprise models' },
  { id: 'ollama', name: 'Ollama (Local)', baseUrl: 'http://localhost:11434/v1', type: 'openai', category: 'local', hint: 'Zero-config local offline models on port 11434' },
  { id: 'lmstudio', name: 'LM Studio (Local)', baseUrl: 'http://localhost:1234/v1', type: 'openai', category: 'local', hint: 'Desktop local server running on port 1234' },
  { id: 'vllm', name: 'vLLM Engine', baseUrl: 'http://localhost:8000/v1', type: 'openai', category: 'local', hint: 'PagedAttention high-throughput self-hosted server' },
  { id: 'localai', name: 'LocalAI', baseUrl: 'http://localhost:8080/v1', type: 'openai', category: 'local', hint: 'Drop-in self-hosted OpenAI alternative' },
  { id: 'sglang', name: 'SGLang Server', baseUrl: 'http://localhost:30000/v1', type: 'openai', category: 'local', hint: 'High-speed serving for structured generation' },
  { id: 'kiro', name: 'AWS Q (Kiro)', baseUrl: 'https://codewhisperer.us-east-1.amazonaws.com', type: 'kiro', category: 'oauth', hint: 'AWS Builder ID OAuth multi-account pool' },
  { id: 'antigravity', name: 'Google Cloud Code (Antigravity)', baseUrl: '', type: 'antigravity', category: 'oauth', hint: 'Google Cloud Code Assist OAuth multi-account pool' },
  { id: 'codex', name: 'OpenAI Codex CLI', baseUrl: '', type: 'codex', category: 'oauth', hint: 'OpenAI Codex CLI OAuth session credentials' },
  { id: 'copilot', name: 'GitHub Copilot', baseUrl: 'https://api.githubcopilot.com', type: 'copilot', category: 'oauth', hint: 'GitHub Copilot CLI token integration' },
  { id: 'cursor', name: 'Cursor', baseUrl: 'https://api2.cursor.sh', type: 'cursor', category: 'oauth', hint: 'Cursor editor auth token integration' },
  { id: 'kilocode', name: 'Kilo Code (Kilo Gateway)', baseUrl: 'https://api.kilo.ai/api/openrouter/v1', type: 'kilocode', category: 'oauth', hint: 'Sign in with Kilo Code via browser device authorization' },
  { id: 'cline', name: 'Cline', baseUrl: 'https://api.cline.bot/api/v1', type: 'cline', category: 'oauth', hint: 'Sign in with Cline via WorkOS device authorization (browser)' },
  { id: 'opencode-cli', name: 'OpenCode Local', baseUrl: '', type: 'opencode-cli', category: 'local', hint: 'Fully automatic: if the opencode CLI is installed, GoRoute discovers the local service, reads its password, and starts it when needed. Leave Base URL and API key blank — no input required.' },
  { id: 'opencode', name: 'OpenCode Free', baseUrl: 'https://opencode.ai/inference/openai/v1', type: 'opencode', category: 'oauth', hint: 'OpenCode Free on opencode.ai — works with no API key (anonymous free tier, Bearer public) using the same client identity as the OpenCode CLI. Subject to OpenCode per-IP daily free limits. Paste an OpenCode Console key to use the keyed paid lane instead.' },
  { id: 'commandcode', name: 'Command Code', baseUrl: 'https://api.commandcode.ai/provider/v1', type: 'commandcode', category: 'oauth', hint: 'Sign in with Command Code via browser OAuth (local callback)' },
  { id: 'custom-openai', name: 'Custom OpenAI-Compatible', baseUrl: '', type: 'openai', category: 'custom', hint: 'Any custom upstream LLM API endpoint' },
];

export default function GoRouteDashboard() {
  const [darkMode, setDarkMode] = useState(false);

  // Auth gate state. `authChecked` stays false until /api/auth/session has
  // answered, so the dashboard never flashes before the login screen.
  const [authChecked, setAuthChecked] = useState(false);
  const [authRequired, setAuthRequired] = useState(false);
  const [currentUser, setCurrentUser] = useState<string | null>(null);
  // Notice shown on the sign-in screen, e.g. after a credential change signs
  // every session out. Cleared on the next successful sign-in.
  const [authNotice, setAuthNotice] = useState<string | null>(null);
  const csrfTokenRef = useRef<string>('');

  const [activeTab, setActiveTab] = useState<DashboardTab>('overview');
  const [initialDataLoaded, setInitialDataLoaded] = useState(false);
  
  // Data state
  const [topology, setTopology] = useState<any>(null);
  const [providers, setProviders] = useState<Provider[]>([]);
  const [combos, setCombos] = useState<any[]>([]);
  const [quotas, setQuotas] = useState<any>(null);
  const [trafficLogs, setTrafficLogs] = useState<any[]>([]);
  const [fleet, setFleet] = useState<any[]>([]);
  const [cliAgents, setCliAgents] = useState<any[]>([]);
  const [catalog, setCatalog] = useState<any[]>([]);
  const [aliases, setAliases] = useState<Record<string, string>>({});
  const [thinkingBudget, setThinkingBudget] = useState(0);
  const [loading, setLoading] = useState(true);
  const [searchQuery, setSearchQuery] = useState('');
  const [catalogFilterProvider, setCatalogFilterProvider] = useState('all');
  const [catalogSearchQuery, setCatalogSearchQuery] = useState('');
  const [syncingAll, setSyncingAll] = useState(false);
  const [expandedProvider, setExpandedProvider] = useState<string | null>(null);
  const [inspectingLog, setInspectingLog] = useState<any | null>(null);
  
  // Playground state
  const [playgroundModel, setPlaygroundModel] = useState('deepseek-r1');
  const [playgroundPrompt, setPlaygroundPrompt] = useState('Why is the sky blue? Think step-by-step.');
  const [playgroundResponse, setPlaygroundResponse] = useState('');
  const [playgroundReasoning, setPlaygroundReasoning] = useState('');
  const [reasoningCollapsed, setReasoningCollapsed] = useState(false);
  const [reasoningDuration, setReasoningDuration] = useState<number | null>(null);
  const [isThinking, setIsThinking] = useState(false);
  const [playgroundLoading, setPlaygroundLoading] = useState(false);
  const [playgroundMeta, setPlaygroundMeta] = useState<any>(null);

  // Add Provider Modal State
  const [showAddModal, setShowAddModal] = useState(false);
  const [wizardStep, setWizardStep] = useState<number>(1);
  const [wizardCategory, setWizardCategory] = useState<string>('all');
  const [wizardSearch, setWizardSearch] = useState<string>('');
  const [wizardTestResult, setWizardTestResult] = useState<any>(null);
  const [testingConnection, setTestingConnection] = useState<boolean>(false);

  const [selectedTemplate, setSelectedTemplate] = useState<any>(PROVIDER_TEMPLATES[0]);
  const [addProvId, setAddProvId] = useState('');
  const [addBaseUrl, setAddBaseUrl] = useState('');
  const [addApiKey, setAddApiKey] = useState('');
  const [addRefreshToken, setAddRefreshToken] = useState('');

  // Combos Builder Modal State
  const [showNewComboModal, setShowNewComboModal] = useState(false);
  const [newComboName, setNewComboName] = useState('');
  const [newComboStrategy, setNewComboStrategy] = useState('failover');
  const [editingComboName, setEditingComboName] = useState('');
  const [duplicatingComboName, setDuplicatingComboName] = useState('');
  const [partnerOAuth, setPartnerOAuth] = useState<any>(null);
  const partnerPollRef = useRef<any>(null);
  const [comboSteps, setComboSteps] = useState<{ provider: string; model: string }[]>([
    { provider: 'antigravity', model: 'claude-sonnet-4-6' },
    { provider: 'kiro', model: 'claude-sonnet-4.5' }
  ]);

  // Model Alias Modal State
  const [showAliasModal, setShowAliasModal] = useState(false);
  const [newAliasKey, setNewAliasKey] = useState('');
  const [newAliasTarget, setNewAliasTarget] = useState('');

  // Providers Tab Filters & Sorting
  const [providerFilter, setProviderFilter] = useState<'all' | 'active' | 'has_accounts'>('all');
  const [providerSortBy, setProviderSortBy] = useState<'accounts' | 'name'>('accounts');

  // Dedicated Provider Studio State (OmniRoute parity)
  const [selectedProviderStudio, setSelectedProviderStudio] = useState<string | null>(null);
  const [studioFilter, setStudioFilter] = useState<'all' | 'active' | 'error' | 'banned' | 'exhausted'>('all');
  const [studioSearch, setStudioSearch] = useState('');
  const [accountLatencies, setAccountLatencies] = useState<Record<string, number | null>>({});
  const [testingAllAccounts, setTestingAllAccounts] = useState(false);
  const [syncingModels, setSyncingModels] = useState(false);
  const [privacyMasks, setPrivacyMasks] = useState<Record<string, boolean>>({});
  const [selectedAccounts, setSelectedAccounts] = useState<Record<string, boolean>>({});
  const [reorderMode, setReorderMode] = useState(false);

  // Build/commit identifier stamped into the running binary, shown next to
  // the sidebar version label. Empty while unknown (rendered as plain v0.6.1).
  const [buildId, setBuildId] = useState('');

  // OmniRoute-Parity Collapsible Sidebar & System Controls
  const [sidebarCollapsed, setSidebarCollapsed] = useState(false);
  const [sidebarSearch, setSidebarSearch] = useState('');
  const [showRestartModal, setShowRestartModal] = useState(false);
  const [showShutdownModal, setShowShutdownModal] = useState(false);
  const [isRestarting, setIsRestarting] = useState(false);
  const [isShuttingDown, setIsShuttingDown] = useState(false);

  useEffect(() => {
    try {
      const stored = localStorage.getItem('goroute-sidebar-collapsed');
      if (stored !== null) setSidebarCollapsed(stored === 'true');
    } catch {}
  }, []);

  // Resolve the login state once on mount. When the gateway has no accounts
  // configured it reports loginRequired:false and the dashboard loads directly.
  useEffect(() => {
    let cancelled = false;
    (async () => {
      try {
        const res = await fetch('/api/auth/session');
        const data = await res.json().catch(() => ({}));
        if (cancelled) return;
        if (data?.loginRequired && !data?.authenticated) {
          setAuthRequired(true);
        } else {
          setCurrentUser(data?.username || null);
          csrfTokenRef.current = data?.csrfToken || '';
          setAuthRequired(false);
        }
      } catch {
        // Gateway unreachable: let the dashboard render its own error states.
      } finally {
        if (!cancelled) setAuthChecked(true);
      }
    })();
    return () => { cancelled = true; };
  }, []);

  // Fetch the build/commit stamped into the running binary for the sidebar
  // version label. Runs once the session check has passed (or login is not
  // required); until it answers the label renders plain "v0.6.1" with no
  // placeholder commit, and any failure leaves it that way.
  useEffect(() => {
    if (!authChecked || authRequired) return;
    let cancelled = false;
    (async () => {
      try {
        const res = await fetch('/api/build-info');
        const data = await res.json().catch(() => ({}));
        if (cancelled) return;
        if (typeof data?.build === 'string' && data.build.trim() !== '') {
          setBuildId(data.build);
        }
      } catch {
        // Keep the plain version label.
      }
    })();
    return () => { cancelled = true; };
  }, [authChecked, authRequired]);

  /**
   * Wrapper around fetch that attaches the CSRF token on mutating requests.
   * The session itself rides in an HttpOnly cookie the browser sends itself.
   */
  const apiFetch = (input: string, init: RequestInit = {}) => {
    const method = (init.method || 'GET').toUpperCase();
    const headers = new Headers(init.headers || {});
    if (method !== 'GET' && method !== 'HEAD' && csrfTokenRef.current) {
      headers.set('X-CSRF-Token', csrfTokenRef.current);
    }
    return fetch(input, { ...init, headers, credentials: 'same-origin' });
  };

  const handleLoginSuccess = (session: { username: string; csrfToken: string }) => {
    csrfTokenRef.current = session.csrfToken;
    setCurrentUser(session.username);
    setAuthRequired(false);
    setAuthNotice(null);
    // Reload data with the new session before applying any permalink state.
    setInitialDataLoaded(false);
    fetchAllData();
  };

  // A credential change revokes every session server-side, including this
  // one, so drop local auth state and return to the sign-in screen.
  const handleCredentialsChanged = (username: string) => {
    csrfTokenRef.current = '';
    setCurrentUser(null);
    setAuthRequired(true);
    setAuthNotice(`Credentials updated for "${username}". Please sign in again with your new credentials.`);
  };

  const handleLogout = async () => {
    try {
      await apiFetch('/api/auth/logout', { method: 'POST' });
    } catch {}
    csrfTokenRef.current = '';
    setCurrentUser(null);
    setAuthRequired(true);
  };

  const toggleSidebarCollapse = () => {
    setSidebarCollapsed(prev => {
      const next = !prev;
      try { localStorage.setItem('goroute-sidebar-collapsed', String(next)); } catch {}
      return next;
    });
  };

  const handleSystemRestart = async () => {
    setIsRestarting(true);
    try {
      await apiFetch('/api/restart', { method: 'POST' });
      showToast('GoRoute restart initiated. Reloading...');
      setTimeout(() => window.location.reload(), 2500);
    } catch {
      showToast('Restarting GoRoute...');
      setTimeout(() => window.location.reload(), 2500);
    }
  };

  const handleSystemShutdown = async () => {
    setIsShuttingDown(true);
    try {
      await apiFetch('/api/shutdown', { method: 'POST' });
      showToast('GoRoute daemon shutdown complete');
    } catch {
      showToast('GoRoute daemon terminated');
    }
  };

  // Batch Test Results Modal State
  const [batchTestModalData, setBatchTestModalData] = useState<{
    providerId: string;
    results: Array<{ id: string; status: string; latency_ms: number; error?: string }>;
    passed: number;
    failed: number;
    total: number;
  } | null>(null);

  // Add Account Modal State
  const [showAddAccountModal, setShowAddAccountModal] = useState(false);
  const [addAccountModalProvider, setAddAccountModalProvider] = useState('');
  const [newAccId, setNewAccId] = useState('');
  const [newAccEmail, setNewAccEmail] = useState('');
  const [newAccApiKey, setNewAccApiKey] = useState('');
  const [newAccRefreshToken, setNewAccRefreshToken] = useState('');
  const [newAccPool, setNewAccPool] = useState('pool1');
  const [newAccWeight, setNewAccWeight] = useState(1.0);
  const [addAccountSaving, setAddAccountSaving] = useState(false);

  // Account Details & Edit Modal State
  const [editingAccount, setEditingAccount] = useState<{ providerId: string; account: any } | null>(null);
  const [editAccountPool, setEditAccountPool] = useState<string>('pool1');
  const [editAccountWeight, setEditAccountWeight] = useState<number>(1.0);
  const [editAccountEmail, setEditAccountEmail] = useState<string>('');
  const [editAccountProjectId, setEditAccountProjectId] = useState<string>('');
  const [editAccountApiKey, setEditAccountApiKey] = useState<string>('');
  const [editAccountRefreshToken, setEditAccountRefreshToken] = useState<string>('');
  const [editAccountSaving, setEditAccountSaving] = useState<boolean>(false);

  // Provider Edit Modal State (base URL only)
  const [editingProvider, setEditingProvider] = useState<{ id: string; baseUrl: string } | null>(null);
  const [editProviderSaving, setEditProviderSaving] = useState<boolean>(false);

  // Provider Clone Modal State
  const [cloningProvider, setCloningProvider] = useState<{ id: string; newId: string; baseUrl: string } | null>(null);
  const [cloneProviderSaving, setCloneProviderSaving] = useState<boolean>(false);

  // Agent Fleet Tab Filters & Sorting
  const [fleetStatusFilter, setFleetStatusFilter] = useState<'all' | 'connected' | 'detected' | 'not_installed'>('all');
  const [fleetCategoryFilter, setFleetCategoryFilter] = useState<string>('all');
  const [fleetSortBy, setFleetSortBy] = useState<'status' | 'name' | 'category'>('status');

  // Agent Configuration & Inspect Studio State
  const [configuringAgent, setConfiguringAgent] = useState<any | null>(null);
  const [inspectingAgent, setInspectingAgent] = useState<any | null>(null);
  const [inspectModalTab, setInspectModalTab] = useState<'config' | 'wizard' | 'backups'>('config');
  const [inspectConfigDetail, setInspectConfigDetail] = useState<any | null>(null);
  const [inspectConfigContent, setInspectConfigContent] = useState<string>('');
  const [inspectConfigLoading, setInspectConfigLoading] = useState<boolean>(false);
  const [inspectConfigSaving, setInspectConfigSaving] = useState<boolean>(false);
  const [inspectDisconnecting, setInspectDisconnecting] = useState<boolean>(false);
  const [inspectRestoring, setInspectRestoring] = useState<boolean>(false);

  const [agentProvider, setAgentProvider] = useState<string>('auto');
  const [agentPrimaryModel, setAgentPrimaryModel] = useState<string>('claude-3-7-sonnet');
  const [agentSmallModel, setAgentSmallModel] = useState<string>('gemini-2.5-flash');
  const [agentSelectedModels, setAgentSelectedModels] = useState<string[]>([]);
  const [agentCustomUrl, setAgentCustomUrl] = useState<string>('http://127.0.0.1:8128/v1');
  const [agentApplying, setAgentApplying] = useState<boolean>(false);

  const getAvailableModelsAndCombos = () => {
    const list: string[] = [];
    combos.forEach(c => {
      if (c?.name && !list.includes(c.name)) list.push(c.name);
    });
    if (topology?.models) {
      if (Array.isArray(topology.models)) {
        topology.models.forEach((m: string) => {
          if (!list.includes(m)) list.push(m);
        });
      } else if (typeof topology.models === 'object') {
        Object.keys(topology.models).forEach(m => {
          if (!list.includes(m)) list.push(m);
        });
      }
    }
    const defaults = [
      'claude-3-7-sonnet',
      'claude-3-5-sonnet',
      'claude-models',
      'gemini-2.5-flash',
      'gemini-2.5-pro',
      'gemini-3.8-flash-high',
      'deepseek',
      'auto',
      'gpt-4o',
    ];
    defaults.forEach(d => {
      if (!list.includes(d)) list.push(d);
    });
    return list;
  };

  // Loaded (synced) models for a provider, from the Radar catalog.
  const providerModels = (providerId: string): string[] => {
    const seen = new Set<string>();
    const out: string[] = [];
    for (const item of catalog) {
      if (item?.provider === providerId && item?.model && !seen.has(item.model)) {
        seen.add(item.model);
        out.push(item.model);
      }
    }
    return out;
  };

  // Label for a provider ID: the topology label (which falls back to the ID),
  // then the raw ID.
  const providerLabel = (id: string): string => {
    const p = providers.find(pr => pr.id === id);
    return p?.label || id;
  };

  const openAgentConfigModal = (agent: any) => {
    openAgentInspectModal(agent, 'wizard');
  };

  const openAgentInspectModal = async (agent: any, preferredTab: 'config' | 'wizard' = 'config') => {
    setInspectingAgent(agent);
    setInspectModalTab(preferredTab);
    setInspectConfigLoading(true);
    setInspectConfigDetail(null);
    setInspectConfigContent('');

    // Pre-populate wizard options
    setAgentProvider('auto');
    if (agent.id === 'opencode') {
      setAgentPrimaryModel('claude-3-7-sonnet');
      setAgentSmallModel('gemini-2.5-flash');
    } else if (agent.id === 'claude') {
      setAgentPrimaryModel('claude-3-7-sonnet');
    } else if (agent.id === 'codex') {
      setAgentPrimaryModel('claude-3-7-sonnet');
    } else {
      setAgentPrimaryModel('claude-3-7-sonnet');
      setAgentSmallModel('gemini-2.5-flash');
    }
    setAgentSelectedModels(getAvailableModelsAndCombos());

    try {
      const res = await fetch(`/api/cli-agents/${agent.id}/config`);
      const data = await res.json();
      if (data.status === 'ok' && data.config) {
        setInspectConfigDetail(data.config);
        setInspectConfigContent(data.config.content || '');
        if (!data.config.exists && preferredTab === 'config') {
          setInspectModalTab('wizard');
        }
      }
    } catch (err) {
      console.error('Failed to load agent config:', err);
    } finally {
      setInspectConfigLoading(false);
    }
  };

  const handleSaveRawConfig = async (agentId: string) => {
    setInspectConfigSaving(true);
    try {
      const res = await apiFetch(`/api/cli-agents/${agentId}/config`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ content: inspectConfigContent }),
      });
      const data = await res.json();
      if (data.status === 'ok') {
        showToast(`Saved configuration for ${agentId}`);
        setInspectConfigDetail(data.config);
        fetchAllData();
      } else {
        showToast(data.error || 'Failed to save configuration');
      }
    } catch (err: any) {
      showToast(err.message || 'Error saving configuration');
    } finally {
      setInspectConfigSaving(false);
    }
  };

  const handleDisconnectAgent = async (agentId: string) => {
    if (!confirm(`Are you sure you want to disconnect ${agentId} from GoRoute? This will revert or clean GoRoute proxy settings from ${agentId}'s configuration file.`)) {
      return;
    }
    setInspectDisconnecting(true);
    try {
      const res = await apiFetch(`/api/cli-agents/${agentId}/disconnect`, {
        method: 'POST',
      });
      const data = await res.json();
      if (data.status === 'ok') {
        showToast(`Disconnected ${agentId} from GoRoute`);
        if (data.config) {
          setInspectConfigDetail(data.config);
          setInspectConfigContent(data.config.content || '');
        }
        fetchAllData();
      } else {
        showToast(data.error || 'Failed to disconnect');
      }
    } catch (err: any) {
      showToast(err.message || 'Error disconnecting');
    } finally {
      setInspectDisconnecting(false);
    }
  };

  const handleRestoreAgentBackup = async (agentId: string, backupId: string) => {
    setInspectRestoring(true);
    try {
      const res = await apiFetch(`/api/cli-agents/${agentId}/restore/${backupId}`, {
        method: 'POST',
      });
      const data = await res.json();
      if (data.status === 'ok') {
        showToast(`Restored backup ${backupId}`);
        if (data.config) {
          setInspectConfigDetail(data.config);
          setInspectConfigContent(data.config.content || '');
        }
        fetchAllData();
      } else {
        showToast(data.error || 'Failed to restore backup');
      }
    } catch (err: any) {
      showToast(err.message || 'Error restoring backup');
    } finally {
      setInspectRestoring(false);
    }
  };

  const openEditAccountModal = (providerId: string, acc: any) => {
    setEditingAccount({ providerId, account: acc });
    setEditAccountPool(acc.pool || 'pool1');
    setEditAccountWeight(acc.weight || 1.0);
    setEditAccountEmail(acc.email || '');
    setEditAccountProjectId(acc.project_id || '');
    setEditAccountApiKey(acc.api_key || '');
    setEditAccountRefreshToken(acc.refresh_token || '');
  };

  const handleSaveAccount = async () => {
    if (!editingAccount) return;
    setEditAccountSaving(true);
    try {
      const res = await apiFetch(`/api/providers/${editingAccount.providerId}/accounts/${editingAccount.account.id}`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          pool: editAccountPool,
          weight: Number(editAccountWeight) || 1.0,
          email: editAccountEmail,
          project_id: editAccountProjectId,
          api_key: editAccountApiKey,
          refresh_token: editAccountRefreshToken,
        }),
      });
      const data = await readJsonResponse(res);
      if (data.status === 'ok') {
        showToast(`Saved account ${editingAccount.account.id}`);
        setEditingAccount(null);
        fetchAllData();
      } else {
        showToast(data.error || 'Failed to update account');
      }
    } catch (e: any) {
      showToast(e.message || 'Error updating account');
    } finally {
      setEditAccountSaving(false);
    }
  };

  const openEditProviderModal = (prov: any) => {
    setEditingProvider({
      id: prov.id,
      baseUrl: prov.details?.base_url || '',
    });
  };

  const handleSaveProvider = async () => {
    if (!editingProvider) return;
    setEditProviderSaving(true);
    try {
      const res = await apiFetch(`/api/providers/${encodeURIComponent(editingProvider.id)}`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          base_url: editingProvider.baseUrl.trim() || undefined,
        }),
      });
      const data = await res.json();
      if (data.status === 'ok') {
        showToast(`Provider ${editingProvider.id} updated`);
        setEditingProvider(null);
        fetchAllData();
      } else {
        showToast(data.error || 'Failed to update provider');
      }
    } catch (e: any) {
      showToast(e.message || 'Error updating provider');
    } finally {
      setEditProviderSaving(false);
    }
  };

  const openCloneProviderModal = (prov: any) => {
    setCloningProvider({
      id: prov.id,
      newId: `${prov.id}-copy`,
      baseUrl: prov.details?.base_url || '',
    });
  };

  const handleCloneProvider = async () => {
    if (!cloningProvider) return;
    setCloneProviderSaving(true);
    try {
      const res = await apiFetch(`/api/providers/${encodeURIComponent(cloningProvider.id)}/clone`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          new_id: cloningProvider.newId.trim(),
          base_url: cloningProvider.baseUrl.trim(),
        }),
      });
      const text = await res.text();
      let data: any = {};
      try { data = text ? JSON.parse(text) : {}; } catch {}
      if (!res.ok) {
        throw new Error(data.error || text || `HTTP ${res.status}`);
      }
      const createdId = data.provider || cloningProvider.newId.trim();
      showToast(data.sync_error ? `Provider ${createdId} cloned (model sync failed: ${data.sync_error})` : `Provider ${createdId} cloned`);
      setCloningProvider(null);
      await fetchAllData();
      setSelectedProviderStudio(createdId);
    } catch (e: any) {
      showToast(e.message || 'Error cloning provider');
    } finally {
      setCloneProviderSaving(false);
    }
  };

  const getAgentConfigPreview = (agent: any) => {
    if (!agent) return '';
    const resolvedPrimary = agentProvider !== 'auto' && !agentPrimaryModel.includes('/') && !combos.some(c => c.name === agentPrimaryModel)
      ? `${agentProvider}/${agentPrimaryModel}`
      : agentPrimaryModel;
    const resolvedSmall = agentProvider !== 'auto' && !agentSmallModel.includes('/') && !combos.some(c => c.name === agentSmallModel)
      ? `${agentProvider}/${agentSmallModel}`
      : agentSmallModel;

    if (agent.id === 'opencode') {
      return JSON.stringify({
        provider: {
          goroute: {
            name: "GoRoute",
            npm: "@ai-sdk/openai-compatible",
            options: { baseURL: agentCustomUrl || "http://127.0.0.1:8128/v1", apiKey: "goroute" },
            models: Object.fromEntries(agentSelectedModels.map(m => [m, { name: m, limit: { context: 128000, output: 8192 } }]))
          }
        },
        model: `goroute/${resolvedPrimary}`,
        small_model: `goroute/${resolvedSmall}`,
        agent: {
          build: { model: `goroute/${resolvedPrimary}` },
          plan: { model: `goroute/${resolvedPrimary}` }
        }
      }, null, 2);
    }
    if (agent.id === 'claude') {
      return JSON.stringify({
        customBaseUrl: "http://127.0.0.1:8128",
        model: resolvedPrimary,
        env: {
          ANTHROPIC_BASE_URL: "http://127.0.0.1:8128",
          ANTHROPIC_API_KEY: "goroute",
          ANTHROPIC_MODEL: resolvedPrimary
        }
      }, null, 2);
    }
    if (agent.id === 'codex') {
      return `model = "${resolvedPrimary}"
model_provider = "goroute"

[model_providers.goroute]
name = "GoRoute"
base_url = "http://127.0.0.1:8128/v1"
wire_api = "responses"`;
    }
    return JSON.stringify({
      provider: "goroute",
      baseUrl: "http://127.0.0.1:8128/v1",
      apiKey: "goroute",
      model: resolvedPrimary
    }, null, 2);
  };

  const TOAST_AUTO_DISMISS_MS = 30000;

  const [toastMsg, setToastMsg] = useState('');
  // The active dismissal timer is held in a ref so the previous timer can be
  // cancelled before a new message is scheduled. Without this, an older timer
  // fires and wipes a newer message (e.g. the "Sync All" summary inheriting the
  // countdown started by the "Syncing..." toast).
  const toastTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  // Remaining countdown while hover-paused, the timestamp the current window
  // started, and whether the pointer is currently over the toast.
  const toastRemainingRef = useRef<number>(TOAST_AUTO_DISMISS_MS);
  const toastStartedAtRef = useRef<number>(0);
  const toastHoveredRef = useRef(false);

  const clearToastTimer = () => {
    if (toastTimerRef.current !== null) {
      clearTimeout(toastTimerRef.current);
      toastTimerRef.current = null;
    }
  };

  const armToastTimer = (delay: number) => {
    clearToastTimer();
    toastStartedAtRef.current = Date.now();
    toastTimerRef.current = setTimeout(() => {
      toastTimerRef.current = null;
      toastHoveredRef.current = false;
      setToastMsg('');
    }, delay);
  };

  const showToast = (msg: string) => {
    // Cancel any pending dismissal from an earlier message before showing the
    // new one, so every notification gets its own full window.
    clearToastTimer();
    toastRemainingRef.current = TOAST_AUTO_DISMISS_MS;
    setToastMsg(msg);
    // If a progress update arrives while the user is already hovering the
    // toast, do not start a countdown underneath the pointer.
    if (!toastHoveredRef.current) {
      armToastTimer(TOAST_AUTO_DISMISS_MS);
    }
  };

  const dismissToast = () => {
    clearToastTimer();
    toastHoveredRef.current = false;
    toastRemainingRef.current = TOAST_AUTO_DISMISS_MS;
    setToastMsg('');
  };

  const pauseToastCountdown = () => {
    toastHoveredRef.current = true;
    if (toastTimerRef.current !== null) {
      // Freeze the time left so hovering never gets raced by the timer.
      const elapsed = Date.now() - toastStartedAtRef.current;
      toastRemainingRef.current = Math.max(0, toastRemainingRef.current - elapsed);
      clearToastTimer();
    }
  };

  const resumeToastCountdown = () => {
    toastHoveredRef.current = false;
    // Re-arm only for a visible message whose timer was actually paused.
    if (toastMsg && toastTimerRef.current === null) {
      armToastTimer(toastRemainingRef.current);
    }
  };

  // Never leave a dismissal timer running after the dashboard unmounts.
  useEffect(() => {
    return () => {
      if (toastTimerRef.current !== null) {
        clearTimeout(toastTimerRef.current);
        toastTimerRef.current = null;
      }
    };
  }, []);

  const fetchAllData = async () => {
    try {
      setLoading(true);
      const [topoRes, combosRes, quotaRes, fleetRes, cliRes, catRes, logsRes, aliasRes, budgetRes] = await Promise.all([
        fetch('/api/topology').then(r => r.json()).catch(() => ({})),
        fetch('/api/combos').then(r => r.json()).catch(() => ({ combos: [] })),
        fetch('/api/usage/quota').then(r => r.json()).catch(() => ({})),
        fetch('/api/conductor/fleet').then(r => r.json()).catch(() => ({})),
        fetch('/api/cli-agents').then(r => r.json()).catch(() => ({ tools: [] })),
        fetch('/api/radar/catalog').then(r => r.json()).catch(() => ({ entries: [] })),
        fetch('/api/usage/call-logs?limit=40').then(r => r.json()).catch(() => ({ logs: [] })),
        fetch('/api/settings/model-aliases').then(r => r.json()).catch(() => ({ aliases: {} })),
        fetch('/api/settings/thinking-budget').then(r => r.json()).catch(() => ({ budget: 0 })),
      ]);

      setTopology(topoRes);
      if (topoRes.nodes) {
        setProviders(topoRes.nodes.filter((n: any) => n.type === 'provider'));
      }
      setCombos(combosRes.combos || []);
      setQuotas(quotaRes);
      setFleet(fleetRes.fleet || []);
      setCliAgents(cliRes.tools || []);
      setCatalog(catRes.entries || catRes.data || []);
      setTrafficLogs(logsRes.logs || []);
      setAliases(aliasRes.aliases || {});
      setThinkingBudget(budgetRes.budget || 0);
    } catch (e: any) {
      console.error('Error fetching GoRoute data:', e);
    } finally {
      setLoading(false);
      setInitialDataLoaded(true);
    }
  };

  // Permalink state: wait until the first authenticated data fetch settles,
  // then apply the path-based view state once (providers/combos are needed to
  // validate the provider/combo segments).
  const initialUrlAppliedRef = useRef(false);
  const [urlReady, setUrlReady] = useState(false);

  const applyDashboardLocation = (pathname: string, search: string, provList: Provider[], comboList: any[]) => {
    const parsed = parseDashboardLocation(pathname, search);
    let resolvedProvider: string | null = null;
    let resolvedCombo: string | null = null;

    if (parsed.tab === 'providers' && parsed.provider) {
      if (provList.some(p => p.id === parsed.provider)) {
        resolvedProvider = parsed.provider;
      }
      setSelectedProviderStudio(resolvedProvider);
    } else {
      setSelectedProviderStudio(null);
    }

    if (parsed.tab === 'combos' && parsed.combo) {
      const match = comboList.find(c => c.name === parsed.combo);
      if (match) {
        resolvedCombo = match.name;
        setEditingComboName(match.name);
        setNewComboName(match.name);
        setNewComboStrategy(match.strategy || 'failover');
        setComboSteps((match.targets || []).map((t: any) => ({ provider: t.provider_id, model: t.model })));
        setShowNewComboModal(true);
      } else {
        setShowNewComboModal(false);
        setEditingComboName('');
      }
    } else {
      setShowNewComboModal(false);
      setEditingComboName('');
    }

    setActiveTab(parsed.tab);

    // Canonicalize the address bar into the path form: drop unknown segments,
    // strip legacy query params, and drop defaults, without adding a history
    // entry. URL changes from user navigation use pushState instead.
    const canonical = buildDashboardLocation(pathname, parsed.tab, resolvedProvider, resolvedCombo);
    if (canonical !== window.location.pathname + window.location.search) {
      window.history.replaceState({ tab: parsed.tab }, '', canonical);
    }
  };

  useEffect(() => {
    if (!authChecked || authRequired || !initialDataLoaded) return;
    if (initialUrlAppliedRef.current) return;
    initialUrlAppliedRef.current = true;
    applyDashboardLocation(window.location.pathname, window.location.search, providers, combos);
    setUrlReady(true);
  }, [authChecked, authRequired, initialDataLoaded, providers, combos]);

  // Keep the address bar in sync with view state via pushState so Back and
  // Forward navigate between tabs and provider/combo views.
  useEffect(() => {
    if (!urlReady) return;
    const comboParam = showNewComboModal ? editingComboName : '';
    const next = buildDashboardLocation(window.location.pathname, activeTab, selectedProviderStudio, comboParam);
    const current = window.location.pathname + window.location.search;
    if (next !== current) {
      window.history.pushState({ tab: activeTab }, '', next);
    }
  }, [urlReady, activeTab, selectedProviderStudio, showNewComboModal, editingComboName]);

  useEffect(() => {
    const onPopState = () => {
      if (!urlReady) return;
      applyDashboardLocation(window.location.pathname, window.location.search, providers, combos);
    };
    window.addEventListener('popstate', onPopState);
    return () => window.removeEventListener('popstate', onPopState);
  }, [urlReady, providers, combos]);

  const handleCopyLink = async () => {
    // Copy the canonical path URL rather than the raw address bar: the state
    // may have changed without the effect having flushed yet, and a legacy
    // query link should still copy as a path.
    const comboParam = showNewComboModal ? editingComboName : '';
    const path = buildDashboardLocation(
      window.location.pathname,
      activeTab,
      selectedProviderStudio,
      comboParam
    );
    const url = `${window.location.origin}${path}`;
    try {
      if (navigator.clipboard?.writeText) {
        await navigator.clipboard.writeText(url);
      } else {
        throw new Error('clipboard unavailable');
      }
      showToast('Link copied');
    } catch {
      try {
        const ta = document.createElement('textarea');
        ta.value = url;
        ta.style.position = 'fixed';
        ta.style.opacity = '0';
        document.body.appendChild(ta);
        ta.select();
        document.execCommand('copy');
        document.body.removeChild(ta);
        showToast('Link copied');
      } catch {
        showToast('Could not copy link');
      }
    }
  };

  useEffect(() => {
    const saved = localStorage.getItem('goroute-theme');
    const prefersDark = window.matchMedia ? window.matchMedia('(prefers-color-scheme: dark)').matches : true;
    const isDark = saved !== null ? saved === 'dark' : prefersDark;
    setDarkMode(isDark);
    if (isDark) {
      document.documentElement.classList.add('dark');
    } else {
      document.documentElement.classList.remove('dark');
    }

    fetchAllData();
    const interval = setInterval(fetchAllData, 8000);
    return () => clearInterval(interval);
  }, []);

  const toggleDarkMode = () => {
    const next = !darkMode;
    setDarkMode(next);
    localStorage.setItem('goroute-theme', next ? 'dark' : 'light');
    if (next) {
      document.documentElement.classList.add('dark');
    } else {
      document.documentElement.classList.remove('dark');
    }
  };

  const handleTestPing = async (providerId: string, accountId?: string) => {
    showToast(`Testing ping latency for ${providerId}...`);
    try {
      const url = accountId
        ? `/api/providers/${providerId}/accounts/${accountId}/test`
        : `/api/providers/${providerId}/test`;
      const res = await readJsonResponse(await apiFetch(url, { method: 'POST' }));
      if (res.status === 'ok' || res.success) {
        showToast(`${providerId} latency: ${res.latency_ms || res.latencyMs || 22}ms`);
      } else {
        showToast(`${providerId} test failed: ${res.error || 'Unknown error'}`);
      }
      fetchAllData();
    } catch (e: any) {
      showToast(`Test error: ${e.message}`);
    }
  };

  const handleToggleAccount = async (providerId: string, accountId: string) => {
    try {
      const res = await readJsonResponse(await apiFetch(`/api/providers/${providerId}/accounts/${accountId}/toggle`, { method: 'POST' }));
      if (res.status === 'ok') {
        showToast(`Account ${accountId} is now ${res.disabled ? 'Disabled' : 'Active'}`);
        fetchAllData();
      } else {
        showToast(`Toggle failed: ${res.error || 'Unknown error'}`);
      }
    } catch (e: any) {
      showToast(`Toggle failed: ${e.message}`);
    }
  };

  const handleToggleProviderDisabled = async (providerId: string, currentlyDisabled: boolean) => {
    const nextDisabled = !currentlyDisabled;
    try {
      const res = await readJsonResponse(await apiFetch(`/api/providers/${encodeURIComponent(providerId)}`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ disabled: nextDisabled }),
      }));
      if (res.status === 'ok') {
        showToast(`Provider ${providerId} is now ${nextDisabled ? 'Disabled' : 'Active'}`);
        fetchAllData();
      } else {
        showToast(`Toggle failed: ${res.error || 'Unknown error'}`);
      }
    } catch (e: any) {
      showToast(`Toggle failed: ${e.message}`);
    }
  };

  const handleDeleteAccount = async (providerId: string, accountId: string) => {
    if (!confirm(`Are you sure you want to delete account ${accountId}?`)) return;
    try {
      const res = await readJsonResponse(await apiFetch(`/api/providers/${providerId}/accounts/${accountId}`, { method: 'DELETE' }));
      if (res.status === 'ok' || res.ok) {
        showToast(`Account ${accountId} deleted`);
        fetchAllData();
      } else {
        showToast(`Delete failed: ${res.error || 'Unknown error'}`);
      }
    } catch (e: any) {
      showToast(`Delete failed: ${e.message}`);
    }
  };

  const maskIdentifier = (val: string) => {
    if (!val) return '••••••••••••';
    if (val.includes('@')) {
      const parts = val.split('@');
      const user = parts[0] || '';
      const domain = parts[1] || '';
      const uPrefix = user.slice(0, 3);
      const uMask = '*'.repeat(Math.max(4, user.length - 3));
      const dParts = domain.split('.');
      const dExt = dParts[dParts.length - 1];
      return `${uPrefix}${uMask}@******.${dExt}`;
    }
    if (val.length <= 6) return val;
    return `${val.slice(0, 3)}${'*'.repeat(Math.max(4, val.length - 5))}${val.slice(-2)}`;
  };

  const handleStrategyChange = async (providerId: string, strategy: string) => {
    try {
      const res = await apiFetch(`/api/providers/${providerId}/strategy`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ strategy }),
      }).then(r => r.json());
      if (res.status === 'ok') {
        showToast(`Updated account strategy to ${strategy}`);
        fetchAllData();
      } else {
        showToast(res.error || 'Failed to update strategy');
      }
    } catch (e: any) {
      showToast(e.message || 'Error updating strategy');
    }
  };

  const handleTestAllAccounts = async (providerId: string) => {
    setTestingAllAccounts(true);
    showToast(`Testing all accounts for ${providerId}...`);
    try {
      const res = await readJsonResponse(await apiFetch(`/api/providers/${providerId}/test-all-accounts`, {
        method: 'POST',
      }));
      if (res.results) {
        const latMap: Record<string, number | null> = {};
        for (const item of res.results) {
          latMap[item.id] = item.latency_ms || 24;
        }
        setAccountLatencies(prev => ({ ...prev, ...latMap }));
        setBatchTestModalData({
          providerId,
          results: res.results,
          passed: res.passed ?? res.results.filter((r: any) => r.status === 'active').length,
          failed: res.failed ?? res.results.filter((r: any) => r.status !== 'active').length,
          total: res.total ?? res.results.length,
        });
        showToast(`Tested ${res.results.length} accounts: ${res.passed ?? res.results.length} active`);
      } else if (res.error) {
        showToast(`Test all failed: ${res.error}`);
      } else {
        showToast('All accounts tested');
      }
      fetchAllData();
    } catch (e: any) {
      showToast(`Test all failed: ${e.message}`);
    } finally {
      setTestingAllAccounts(false);
    }
  };

  const handleRemoveProvider = async (providerId: string) => {
    if (!window.confirm(`Remove provider "${providerId}" and all its connections? This cannot be undone.`)) return;
    try {
      const res = await apiFetch(`/api/providers/${encodeURIComponent(providerId)}`, { method: 'DELETE' });
      if (res.ok) {
        showToast(`Removed provider ${providerId}`);
        setSelectedProviderStudio(null);
        fetchAllData();
      } else {
        showToast('Failed to remove provider');
      }
    } catch (e: any) {
      showToast(`Error: ${e.message}`);
    }
  };

  const handleSyncProviderModels = async (providerId: string) => {
    setSyncingModels(true);
    showToast(`Syncing models for ${providerId}...`);
    try {
      const res = await apiFetch(`/api/providers/${providerId}/sync-models`, {
        method: 'POST',
      }).then(r => r.json());
      if (res.status === 'ok') {
        const added = res.added_count ?? 0;
        const pruned = res.pruned_count ?? 0;
        showToast(`Synced ${providerId}: ${added} added, ${pruned} removed`);
        fetchAllData();
      } else {
        showToast(`Sync error for ${providerId}: ${res.error || 'Failed'}`);
      }
    } catch (e: any) {
      showToast(`Sync error for ${providerId}: ${e.message}`);
    } finally {
      setSyncingModels(false);
    }
  };

  const syncAllProviders = async () => {
    if (syncingAll) return;
    setSyncingAll(true);
    showToast('Syncing models for all providers...');
    try {
      const res = await apiFetch('/api/providers/sync-all-models', {
        method: 'POST',
      }).then(r => r.json());

      if (res.status === 'ok' || res.status === 'partial') {
        const failedCount = res.failed_count ?? res.results?.filter((r: any) => r.status === 'error').length ?? 0;
        const failedDetail = formatSyncFailures(res.results);
        showToast(
          `Sync complete: ${res.synced_providers ?? 0}/${res.total_providers ?? 0} providers · ${res.added_count ?? 0} added · ${res.pruned_count ?? 0} removed` +
            (failedDetail ? ` · failed: ${failedDetail}` : failedCount > 0 ? ` · ${failedCount} failed` : '')
        );
        fetchAllData();
      } else {
        const failedDetail = formatSyncFailures(res.results);
        if (failedDetail) {
          showToast(`Sync all failed: ${failedDetail}`);
        } else {
          const firstError = res.results?.find((r: any) => r.status === 'error')?.error;
          showToast(`Sync all failed${firstError ? `: ${firstError}` : ''}`);
        }
      }
    } catch (e: any) {
      showToast(`Sync all failed: ${e.message}`);
    } finally {
      setSyncingAll(false);
    }
  };

  const clearPartnerPoll = () => {
    if (partnerPollRef.current) {
      clearTimeout(partnerPollRef.current);
      partnerPollRef.current = null;
    }
  };

  const finishPartnerOAuth = (provider: string, label?: string) => {
    clearPartnerPoll();
    setPartnerOAuth({ provider, status: 'success', label });
    showToast(`${provider} connected${label ? ` (${label})` : ''}`);
    fetchAllData();
  };

  const pollKiloOAuth = (code: string) => {
    apiFetch('/api/oauth/kilocode/device-poll', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ code }),
    })
      .then(r => r.json())
      .then(res => {
        if (res.approved && res.status === 'ok') return finishPartnerOAuth('kilocode', res.userEmail);
        if (res.status === 'denied' || res.status === 'expired' || res.status === 'error') {
          return setPartnerOAuth({ provider: 'kilocode', status: 'error', error: res.error || res.status });
        }
        partnerPollRef.current = setTimeout(() => pollKiloOAuth(code), 3000);
      })
      .catch(e => setPartnerOAuth({ provider: 'kilocode', status: 'error', error: e.message }));
  };

  const startKiloOAuth = async () => {
    clearPartnerPoll();
    setPartnerOAuth({ provider: 'kilocode', status: 'starting' });
    try {
      const res = await fetch('/api/oauth/kilocode/device-authorize').then(r => r.json());
      if (res.status !== 'ok') return setPartnerOAuth({ provider: 'kilocode', status: 'error', error: res.error });
      setPartnerOAuth({ provider: 'kilocode', status: 'pending', code: res.code, verificationUrl: res.verificationUrl });
      pollKiloOAuth(res.code);
    } catch (e: any) {
      setPartnerOAuth({ provider: 'kilocode', status: 'error', error: e.message });
    }
  };

  const pollClineOAuth = (code: string) => {
    apiFetch('/api/oauth/cline/device-poll', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ code }),
    })
      .then(r => r.json())
      .then(res => {
        if (res.approved && res.status === 'ok') return finishPartnerOAuth('cline', res.userEmail);
        if (res.status === 'denied' || res.status === 'expired' || res.status === 'error') {
          return setPartnerOAuth({ provider: 'cline', status: 'error', error: res.error || res.status });
        }
        partnerPollRef.current = setTimeout(() => pollClineOAuth(code), 3000);
      })
      .catch(e => setPartnerOAuth({ provider: 'cline', status: 'error', error: e.message }));
  };

  const startClineOAuth = async () => {
    clearPartnerPoll();
    setPartnerOAuth({ provider: 'cline', status: 'starting' });
    try {
      const res = await fetch('/api/oauth/cline/device-authorize').then(r => r.json());
      if (res.status !== 'ok') return setPartnerOAuth({ provider: 'cline', status: 'error', error: res.error });
      setPartnerOAuth({ provider: 'cline', status: 'pending', code: res.code, userCode: res.userCode, verificationUrl: res.verificationUrl });
      pollClineOAuth(res.code);
    } catch (e: any) {
      setPartnerOAuth({ provider: 'cline', status: 'error', error: e.message });
    }
  };

  const pollCommandCodeOAuth = (state: string) => {
    apiFetch('/api/oauth/commandcode/poll', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ state }),
    })
      .then(r => r.json())
      .then(res => {
        if (res.approved && res.status === 'ok') return finishPartnerOAuth('commandcode', res.userName || res.keyName);
        if (res.status === 'failed' || res.status === 'expired' || res.status === 'error') {
          return setPartnerOAuth({ provider: 'commandcode', status: 'error', error: res.error || res.status });
        }
        partnerPollRef.current = setTimeout(() => pollCommandCodeOAuth(state), 2000);
      })
      .catch(e => setPartnerOAuth({ provider: 'commandcode', status: 'error', error: e.message }));
  };

  const startCommandCodeOAuth = async () => {
    clearPartnerPoll();
    setPartnerOAuth({ provider: 'commandcode', status: 'starting' });
    try {
      const res = await apiFetch('/api/oauth/commandcode/authorize', { method: 'POST' }).then(r => r.json());
      if (res.status !== 'ok') return setPartnerOAuth({ provider: 'commandcode', status: 'error', error: res.error });
      setPartnerOAuth({ provider: 'commandcode', status: 'pending', authUrl: res.authUrl, callbackUrl: res.callbackUrl, state: res.state, manualUrl: '' });
      pollCommandCodeOAuth(res.state);
    } catch (e: any) {
      setPartnerOAuth({ provider: 'commandcode', status: 'error', error: e.message });
    }
  };

  const submitCommandCodeManual = async () => {
    const url = (partnerOAuth?.manualUrl || '').trim();
    if (!url) return showToast('Paste the callback link first');
    try {
      const res = await apiFetch('/api/oauth/commandcode/manual', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ url }),
      }).then(r => r.json());
      if (res.status === 'ok' && res.approved) finishPartnerOAuth('commandcode', res.userName || res.keyName);
      else setPartnerOAuth({ provider: 'commandcode', status: 'error', error: res.error });
    } catch (e: any) {
      setPartnerOAuth({ provider: 'commandcode', status: 'error', error: e.message });
    }
  };

  const saveCommandCodeApiKey = async () => {
    const key = (partnerOAuth?.manualKey || '').trim();
    if (!key) return showToast('Enter a Command Code API key');
    try {
      const res = await apiFetch('/api/providers/add', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ id: 'commandcode', type: 'openai', base_url: 'https://api.commandcode.ai/provider/v1', api_key: key }),
      });
      if (res.ok) finishPartnerOAuth('commandcode', 'manual key');
      else showToast('Save failed');
    } catch (e: any) {
      showToast('Error: ' + e.message);
    }
  };

  const renderPartnerOAuthBlock = () => {
    const t = selectedTemplate.type;
    if (t !== 'kilocode' && t !== 'cline' && t !== 'commandcode') return null;
    const o = partnerOAuth && partnerOAuth.provider === t ? partnerOAuth : null;
    const status = o?.status;
    const isDevice = t === 'kilocode' || t === 'cline';
    const label = t === 'kilocode' ? 'Kilo Code' : t === 'cline' ? 'Cline' : 'Command Code';
    const start = t === 'kilocode' ? startKiloOAuth : t === 'cline' ? startClineOAuth : startCommandCodeOAuth;
    return (
      <div className="space-y-4 pt-2">
        <div className={`rounded-xl border p-4 ${isDevice ? 'border-emerald-300 bg-emerald-50/50 dark:border-emerald-900/50 dark:bg-emerald-950/20' : 'border-sky-300 bg-sky-50/50 dark:border-sky-900/50 dark:bg-sky-950/20'}`}>
          <div className="flex items-center justify-between gap-3">
            <div>
              <h4 className="text-xs font-bold text-slate-900 dark:text-white">
                {label} {isDevice ? 'Device Authorization' : 'Browser Authorization'}
              </h4>
              <p className="mt-1 text-[11px] leading-relaxed text-slate-600 dark:text-slate-400">
                {isDevice
                  ? `Opens the ${label} device login page. Approve in your browser and GoRoute stores the token automatically.`
                  : 'Opens the Command Code sign-in page. GoRoute captures the API key via a local 127.0.0.1 callback; if your browser is remote, paste the final callback link below.'}
              </p>
            </div>
            {(status === 'idle' || !status) && (
              <button
                type="button"
                onClick={start}
                className={`flex items-center gap-1.5 rounded-lg px-3.5 py-1.5 text-xs font-semibold text-white shadow-xs transition ${isDevice ? 'bg-emerald-600 hover:bg-emerald-700' : 'bg-sky-600 hover:bg-sky-700'}`}
              >
                <Zap className="h-3.5 w-3.5" />
                <span>Sign in with {label}</span>
              </button>
            )}
          </div>

          {(status === 'starting' || status === 'pending') && (
            <div className="mt-3 space-y-2">
              {isDevice && o?.verificationUrl && (
                <>
                  <a href={o.verificationUrl} target="_blank" rel="noreferrer" className="block truncate rounded-lg border border-emerald-300 bg-white px-3 py-2 font-mono text-[11px] text-emerald-700 underline dark:border-emerald-800 dark:bg-slate-900 dark:text-emerald-300">
                    {o.verificationUrl}
                  </a>
                  {o.code && (
                    <p className="text-[11px] text-slate-600 dark:text-slate-400">
                      Enter code: <span className="rounded bg-slate-200 px-1.5 py-0.5 font-mono font-bold dark:bg-slate-700">{o.code}</span>
                    </p>
                  )}
                </>
              )}
              {!isDevice && o?.authUrl && (
                <a href={o.authUrl} target="_blank" rel="noreferrer" className="block truncate rounded-lg border border-sky-300 bg-white px-3 py-2 font-mono text-[11px] text-sky-700 underline dark:border-sky-800 dark:bg-slate-900 dark:text-sky-300">
                  {o.authUrl}
                </a>
              )}
              {!isDevice && o?.callbackUrl && (
                <p className="text-[11px] text-slate-500 dark:text-slate-400">Callback: <span className="font-mono">{o.callbackUrl}</span></p>
              )}
              {!isDevice && (
                <div className="flex items-center gap-2">
                  <input
                    type="text"
                    placeholder="Paste callback link (remote browser)…"
                    value={o?.manualUrl || ''}
                    onChange={e => setPartnerOAuth({ ...o, manualUrl: e.target.value })}
                    className="flex-1 rounded-lg border border-slate-200 bg-white p-2 font-mono text-[11px] outline-none dark:border-slate-700 dark:bg-slate-800 dark:text-white"
                  />
                  <button type="button" onClick={submitCommandCodeManual} className="rounded-lg bg-sky-600 px-3 py-1.5 text-[11px] font-semibold text-white hover:bg-sky-700">
                    Submit
                  </button>
                </div>
              )}
              <p className="flex items-center gap-1.5 text-[11px] text-slate-500 dark:text-slate-400">
                <RefreshCw className="h-3 w-3 animate-spin" /> Waiting for browser authorization…
              </p>
            </div>
          )}

          {status === 'success' && (
            <p className="mt-3 flex items-center gap-1.5 text-[11px] font-semibold text-emerald-600 dark:text-emerald-400">
              <CheckCircle2 className="h-3.5 w-3.5" /> Connected{o?.label ? ` as ${o.label}` : ''}.
            </p>
          )}

          {status === 'error' && (
            <div className="mt-3 flex items-center justify-between gap-3">
              <p className="text-[11px] font-semibold text-red-600 dark:text-red-400">Error: {o?.error}</p>
              <button type="button" onClick={start} className="rounded-lg border border-slate-200 bg-white px-3 py-1.5 text-[11px] font-semibold dark:border-slate-700 dark:bg-slate-800">
                Retry
              </button>
            </div>
          )}

          {!isDevice && status !== 'success' && (
            <div className="mt-3 border-t border-slate-200 pt-3 dark:border-slate-700">
              <label className="text-[11px] font-semibold text-slate-600 dark:text-slate-400">
                Or add a Command Code API key manually (use this if the flow errors but Command Code already gave you a key)
              </label>
              <div className="mt-1.5 flex items-center gap-2">
                <input
                  type="password"
                  placeholder="Command Code API key…"
                  value={partnerOAuth?.manualKey || ''}
                  onChange={e => setPartnerOAuth({ ...(partnerOAuth || {}), provider: t, manualKey: e.target.value })}
                  className="flex-1 rounded-lg border border-slate-200 bg-white p-2 font-mono text-[11px] outline-none dark:border-slate-700 dark:bg-slate-800 dark:text-white"
                />
                <button type="button" onClick={saveCommandCodeApiKey} className="rounded-lg bg-sky-600 px-3 py-1.5 text-[11px] font-semibold text-white hover:bg-sky-700">
                  Save Key
                </button>
              </div>
            </div>
          )}
        </div>
      </div>
    );
  };

  const handleMoveAccount = async (providerId: string, accountId: string, direction: 'up' | 'down') => {
    const prov = providers.find(p => p.id === providerId);
    if (!prov || !prov.details?.accounts) return;
    const accounts = [...prov.details.accounts];
    const idx = accounts.findIndex(a => a.id === accountId);
    if (idx === -1) return;
    const targetIdx = direction === 'up' ? idx - 1 : idx + 1;
    if (targetIdx < 0 || targetIdx >= accounts.length) return;

    const temp = accounts[idx];
    accounts[idx] = accounts[targetIdx];
    accounts[targetIdx] = temp;

    const reorderedIds = accounts.map(a => a.id);
    try {
      const res = await apiFetch(`/api/providers/${providerId}/reorder-accounts`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ account_ids: reorderedIds }),
      }).then(r => r.json());
      if (res.status === 'ok') {
        showToast('Priority updated');
        fetchAllData();
      }
    } catch (e: any) {
      showToast(`Reorder failed: ${e.message}`);
    }
  };

  const handleCreateAccount = async () => {
    if (!newAccId.trim()) {
      showToast('Account ID is required');
      return;
    }
    setAddAccountSaving(true);
    try {
      const res = await apiFetch(`/api/providers/${addAccountModalProvider}/accounts`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          account_id: newAccId.trim(),
          email: newAccEmail.trim(),
          api_key: newAccApiKey.trim(),
          refresh_token: newAccRefreshToken.trim(),
          pool: newAccPool.trim() || 'pool1',
          weight: Number(newAccWeight) || 1.0,
        }),
      }).then(r => r.json());
      if (res.status === 'ok' || res.ok) {
        showToast(`Account ${newAccId} added successfully`);
        setShowAddAccountModal(false);
        setNewAccId('');
        setNewAccEmail('');
        setNewAccApiKey('');
        setNewAccRefreshToken('');
        fetchAllData();
      } else {
        showToast(res.error || 'Failed to add account');
      }
    } catch (e: any) {
      showToast(e.message || 'Error creating account');
    } finally {
      setAddAccountSaving(false);
    }
  };

  const handleDeleteCombo = async (comboName: string) => {
    if (!confirm(`Are you sure you want to delete combo ${comboName}?`)) return;
    try {
      const res = await apiFetch(`/api/combos/${comboName}`, { method: 'DELETE' }).then(r => r.json());
      if (res.status === 'ok' || res.ok) {
        showToast(`Combo ${comboName} deleted`);
        fetchAllData();
      }
    } catch (e: any) {
      showToast(`Delete failed: ${e.message}`);
    }
  };

  const handleDuplicateCombo = async (comboName: string) => {
    if (duplicatingComboName) return;
    setDuplicatingComboName(comboName);
    try {
      const res = await apiFetch(`/api/combos/${encodeURIComponent(comboName)}/duplicate`, { method: 'POST' });
      const text = await res.text();
      let data: any = {};
      try { data = text ? JSON.parse(text) : {}; } catch {}
      if (!res.ok) {
        throw new Error(data.error || text || `HTTP ${res.status}`);
      }
      const newName = data.combo?.name;
      showToast(newName ? `Combo ${comboName} duplicated as ${newName}` : `Combo ${comboName} duplicated`);
      fetchAllData();
    } catch (e: any) {
      showToast(`Duplicate failed: ${e.message}`);
    } finally {
      setDuplicatingComboName('');
    }
  };

  const handleSyncFromOmniRoute = async () => {
    showToast('Synchronizing all accounts and credentials from OmniRoute...');
    try {
      const res = await apiFetch('/api/providers/sync-omniroute', { method: 'POST' }).then(r => r.json());
      if (res.status === 'ok') {
        showToast(`Synced! Imported ${res.result?.accounts_imported || 0} accounts, ${res.result?.combos_imported || 0} combos`);
        fetchAllData();
      } else {
        showToast(`Sync error: ${res.error || 'Failed'}`);
      }
    } catch (e: any) {
      showToast(`Sync error: ${e.message}`);
    }
  };

  const handleImportLocalAntigravity = async () => {
    showToast('Discovering locally logged-in Antigravity accounts from CLI & IDE...');
    try {
      const res = await apiFetch('/api/providers/import-antigravity', { method: 'POST' }).then(r => r.json());
      if (res.status === 'ok') {
        showToast(`${res.message || 'Imported local Antigravity accounts!'}`);
        fetchAllData();
        return true;
      } else {
        showToast(`Import error: ${res.error || 'Failed'}`);
        return false;
      }
    } catch (e: any) {
      showToast(`Import error: ${e.message}`);
      return false;
    }
  };

  const handleImportLocalProvider = async (providerType: string) => {
    showToast(`Importing local ${providerType} credentials...`);
    try {
      const endpoint = providerType === 'antigravity'
        ? '/api/providers/import-antigravity'
        : `/api/providers/import-${providerType}`;
      const res = await apiFetch(endpoint, { method: 'POST' }).then(r => r.json());
      if (res.status === 'ok') {
        showToast(`${res.message || `Successfully imported ${providerType}!`}`);
        fetchAllData();
        return true;
      } else {
        showToast(`Import error: ${res.error || 'Failed'}`);
        return false;
      }
    } catch (e: any) {
      showToast(`Import error: ${e.message}`);
      return false;
    }
  };

  const handleResetCooldowns = async () => {
    try {
      const res = await apiFetch('/api/resilience/reset', { method: 'POST' }).then(r => r.json());
      if (res.status === 'ok') {
        showToast('All model and provider cooldowns reset to healthy!');
        fetchAllData();
      }
    } catch (e: any) {
      showToast(`Reset error: ${e.message}`);
    }
  };

  const handleReplayLog = async (logId: string) => {
    showToast(`Replaying request ${logId}...`);
    try {
      const res = await apiFetch(`/api/logs/${logId}/replay`, { method: 'POST' }).then(r => r.json());
      if (res.status === 'ok' || res.success) {
        showToast(`Request replayed successfully!`);
      } else {
        showToast(`Replay error: ${res.error || 'Failed'}`);
      }
      fetchAllData();
    } catch (e: any) {
      showToast(`Network error: ${e.message}`);
    }
  };

  const handleConfigureCli = async (
    toolId: string,
    customOpts?: { provider?: string; model?: string; small_model?: string; models?: string[]; base_url?: string }
  ) => {
    showToast(`Configuring ${toolId} for GoRoute...`);
    try {
      const res = await apiFetch(`/api/cli-agents/${toolId}/configure`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(customOpts || {}),
      }).then(r => r.json());
      if (res.status === 'ok' || res.success) {
        showToast(`${toolId} configured cleanly!`);
        setConfiguringAgent(null);
        fetchAllData();
      } else {
        showToast(`Config error: ${res.error || 'Failed'}`);
      }
    } catch (e: any) {
      showToast(`Error: ${e.message}`);
    }
  };

  const handleSendPlayground = async () => {
    if (!playgroundPrompt.trim()) return;
    setPlaygroundLoading(true);
    setPlaygroundResponse('');
    setPlaygroundReasoning('');
    setReasoningDuration(null);
    setIsThinking(false);
    setReasoningCollapsed(false);
    setPlaygroundMeta(null);
    const start = Date.now();
    let reasoningStartTime = start;
    let accumulatedReasoning = '';
    let accumulatedContent = '';
    let inThinkTag = false;

    try {
      const res = await apiFetch('/v1/chat/completions', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          model: playgroundModel,
          messages: [{ role: 'user', content: playgroundPrompt }],
          stream: true
        })
      });

      if (!res.ok) {
        let errMsg = `HTTP Error ${res.status}`;
        try {
          const errData = await res.json();
          if (errData?.error?.message) errMsg = errData.error.message;
        } catch (_) {}
        setPlaygroundResponse(`Error: ${errMsg}`);
        return;
      }

      const contentType = res.headers.get('content-type') || '';
      if (contentType.includes('text/event-stream') && res.body) {
        const reader = res.body.getReader();
        const decoder = new TextDecoder();
        let buffer = '';

        while (true) {
          const { done, value } = await reader.read();
          if (done) break;

          buffer += decoder.decode(value, { stream: true });
          const lines = buffer.split('\n');
          buffer = lines.pop() || '';

          for (const line of lines) {
            const trimmed = line.trim();
            if (!trimmed || trimmed.startsWith(':')) continue;
            if (trimmed === 'data: [DONE]') continue;
            if (trimmed.startsWith('data: ')) {
              try {
                const chunk = JSON.parse(trimmed.slice(6));
                const delta = chunk.choices?.[0]?.delta;
                if (!delta) continue;

                // 1. Direct reasoning_content (DeepSeek API, Ollama, vLLM format)
                if (delta.reasoning_content) {
                  if (!accumulatedReasoning) {
                    reasoningStartTime = Date.now();
                    setIsThinking(true);
                  }
                  accumulatedReasoning += delta.reasoning_content;
                  setPlaygroundReasoning(accumulatedReasoning);
                  setReasoningDuration(Math.round((Date.now() - reasoningStartTime) / 100) / 10);
                }

                // 2. Content delta which may contain <think> tags or standard output
                if (delta.content) {
                  let text = delta.content;

                  if (text.includes('<think>')) {
                    inThinkTag = true;
                    setIsThinking(true);
                    reasoningStartTime = Date.now();
                    const parts = text.split('<think>');
                    accumulatedContent += parts[0];
                    text = parts.slice(1).join('<think>');
                  }

                  if (inThinkTag) {
                    if (text.includes('</think>')) {
                      inThinkTag = false;
                      setIsThinking(false);
                      const parts = text.split('</think>');
                      accumulatedReasoning += parts[0];
                      accumulatedContent += parts.slice(1).join('</think>');
                      setPlaygroundReasoning(accumulatedReasoning);
                      setReasoningDuration(Math.round((Date.now() - reasoningStartTime) / 100) / 10);
                    } else {
                      accumulatedReasoning += text;
                      setPlaygroundReasoning(accumulatedReasoning);
                      setReasoningDuration(Math.round((Date.now() - reasoningStartTime) / 100) / 10);
                    }
                  } else {
                    if (accumulatedReasoning && isThinking) {
                      setIsThinking(false);
                    }
                    accumulatedContent += text;
                  }

                  setPlaygroundResponse(accumulatedContent);
                }
              } catch (_) {}
            }
          }
        }

        const totalElapsed = Date.now() - start;
        setIsThinking(false);
        const estTokens = Math.round((accumulatedReasoning.length + accumulatedContent.length) / 4);
        setPlaygroundMeta({
          model: playgroundModel,
          tokens: estTokens,
          latency: `${totalElapsed}ms`,
          status: res.status
        });
      } else {
        // Fallback for standard non-streaming JSON responses
        const data = await res.json();
        const elapsed = Date.now() - start;

        if (data.choices && data.choices[0]?.message) {
          const msg = data.choices[0].message;
          let content = msg.content || '';
          let reasoning = msg.reasoning_content || '';

          if (!reasoning && content.includes('<think>')) {
            const match = content.match(/<think>([\s\S]*?)<\/think>/i);
            if (match) {
              reasoning = match[1].trim();
              content = content.replace(/<think>[\s\S]*?<\/think>/i, '').trim();
            }
          }

          if (reasoning) {
            setPlaygroundReasoning(reasoning);
            setReasoningDuration(Math.round(elapsed / 100) / 10);
          }
          setPlaygroundResponse(content);
          setPlaygroundMeta({
            model: data.model || playgroundModel,
            tokens: data.usage?.total_tokens || Math.round((reasoning.length + content.length) / 4),
            latency: `${elapsed}ms`,
            status: res.status
          });
        } else if (data.error) {
          setPlaygroundResponse(`Error: ${data.error.message || JSON.stringify(data.error)}`);
        }
      }
    } catch (e: any) {
      setPlaygroundResponse(`Network error: ${e.message}`);
    } finally {
      setIsThinking(false);
      setPlaygroundLoading(false);
    }
  };

  const gatewayMem = topology?.nodes?.find((n: any) => n.type === 'gateway')?.details?.memory || '3.7 MB';
  const gatewayUptime = topology?.nodes?.find((n: any) => n.type === 'gateway')?.details?.uptime || 'Active';

  const avgLatency = useMemo(() => {
    const valid = trafficLogs.filter((l: any) => (l.latency_ms || l.duration_ms || 0) > 0);
    if (!valid.length) return '0.86';
    const sum = valid.reduce((acc: number, l: any) => acc + (l.latency_ms || l.duration_ms || 0), 0);
    return (sum / valid.length).toFixed(1);
  }, [trafficLogs]);

  const cleanQuery = searchQuery.trim().toLowerCase();

  // Universal Filtered Providers (searches id, name, type, base_url, accounts, models) with Tab Filters & Sorting
  const filteredProviders = useMemo(() => {
    let list = [...providers];

    // Filter by status or accounts
    if (providerFilter === 'active') {
      list = list.filter(p => p.status === 'active' || p.status === 'ok' || p.status === 'connected');
    } else if (providerFilter === 'has_accounts') {
      list = list.filter(p => (p.details?.accounts?.length || p.details?.accounts_count || 0) > 0);
    }

    if (cleanQuery) {
      list = list.filter(p => {
        const idMatch = p.id?.toLowerCase().includes(cleanQuery);
        const nameMatch = p.label?.toLowerCase().includes(cleanQuery) || (p as any).name?.toLowerCase().includes(cleanQuery);
        const typeMatch = p.type?.toLowerCase().includes(cleanQuery) || p.details?.type?.toLowerCase().includes(cleanQuery);
        const urlMatch = p.details?.base_url?.toLowerCase().includes(cleanQuery);
        const accounts = p.details?.accounts || [];
        const accMatch = accounts.some((a: any) =>
          a.email?.toLowerCase().includes(cleanQuery) ||
          a.username?.toLowerCase().includes(cleanQuery) ||
          a.id?.toLowerCase().includes(cleanQuery)
        );
        const modelMatch = catalog.some((m: any) =>
          (m.provider === p.id || m.provider?.includes(p.id)) && (m.model?.toLowerCase().includes(cleanQuery) || m.id?.toLowerCase().includes(cleanQuery))
        );
        return idMatch || nameMatch || typeMatch || urlMatch || accMatch || modelMatch;
      });
    }

    // Sorting
    list.sort((a, b) => {
      if (providerSortBy === 'accounts') {
        const aCount = a.details?.accounts?.length ?? a.details?.accounts_count ?? 0;
        const bCount = b.details?.accounts?.length ?? b.details?.accounts_count ?? 0;
        if (aCount !== bCount) return bCount - aCount;
        return (a.id || '').localeCompare(b.id || '');
      } else if (providerSortBy === 'name') {
        return (a.id || '').localeCompare(b.id || '');
      }
      return 0;
    });

    return list;
  }, [providers, cleanQuery, catalog, providerFilter, providerSortBy]);

  // Universal Filtered Combos
  const filteredCombos = useMemo(() => {
    if (!cleanQuery) return combos;
    return combos.filter(c => {
      const nameMatch = c.name?.toLowerCase().includes(cleanQuery);
      const stratMatch = c.strategy?.toLowerCase().includes(cleanQuery);
      const targetMatch = c.targets?.some((t: any) =>
        t.provider_id?.toLowerCase().includes(cleanQuery) || t.model?.toLowerCase().includes(cleanQuery)
      );
      return nameMatch || stratMatch || targetMatch;
    });
  }, [combos, cleanQuery]);

  // Prioritize frontier combo at the top of active cascades
  const prioritizedCombos = useMemo(() => {
    return [...filteredCombos].sort((a, b) => {
      if (a.name === 'frontier') return -1;
      if (b.name === 'frontier') return 1;
      return 0;
    });
  }, [filteredCombos]);

  const connectedFleetCount = useMemo(() => cliAgents.filter(a => a.configured).length, [cliAgents]);
  const detectedFleetCount = useMemo(() => cliAgents.filter(a => a.detected && !a.configured).length, [cliAgents]);
  const notInstalledFleetCount = useMemo(() => cliAgents.filter(a => !a.detected).length, [cliAgents]);

  // Universal Filtered CLI Agents with Tab Filters & Sorting
  const filteredCliAgents = useMemo(() => {
    let list = [...cliAgents];

    // Status filter
    if (fleetStatusFilter === 'connected') {
      list = list.filter(a => a.configured);
    } else if (fleetStatusFilter === 'detected') {
      list = list.filter(a => a.detected && !a.configured);
    } else if (fleetStatusFilter === 'not_installed') {
      list = list.filter(a => !a.detected);
    }

    // Category filter
    if (fleetCategoryFilter !== 'all') {
      list = list.filter(a => (a.category || '').toLowerCase() === fleetCategoryFilter.toLowerCase());
    }

    // Universal text search
    if (cleanQuery) {
      list = list.filter(a =>
        a.name?.toLowerCase().includes(cleanQuery) ||
        a.id?.toLowerCase().includes(cleanQuery) ||
        a.category?.toLowerCase().includes(cleanQuery) ||
        a.default_command?.toLowerCase().includes(cleanQuery) ||
        a.command?.toLowerCase().includes(cleanQuery) ||
        a.settings_file?.toLowerCase().includes(cleanQuery) ||
        a.description?.toLowerCase().includes(cleanQuery)
      );
    }

    // Sorting
    list.sort((a, b) => {
      if (fleetSortBy === 'status') {
        const aScore = a.configured ? 2 : (a.detected ? 1 : 0);
        const bScore = b.configured ? 2 : (b.detected ? 1 : 0);
        if (aScore !== bScore) return bScore - aScore;
        return (a.name || '').localeCompare(b.name || '');
      } else if (fleetSortBy === 'name') {
        return (a.name || '').localeCompare(b.name || '');
      } else if (fleetSortBy === 'category') {
        const catCmp = (a.category || '').localeCompare(b.category || '');
        if (catCmp !== 0) return catCmp;
        return (a.name || '').localeCompare(b.name || '');
      }
      return 0;
    });

    return list;
  }, [cliAgents, cleanQuery, fleetStatusFilter, fleetCategoryFilter, fleetSortBy]);

  // Universal Filtered Traffic Inspector Logs
  const filteredTrafficLogs = useMemo(() => {
    if (!cleanQuery) return trafficLogs;
    return trafficLogs.filter(log =>
      log.model?.toLowerCase().includes(cleanQuery) ||
      log.provider?.toLowerCase().includes(cleanQuery) ||
      String(log.status_code || log.status || '').includes(cleanQuery) ||
      log.id?.toLowerCase().includes(cleanQuery)
    );
  }, [trafficLogs, cleanQuery]);

  // Filtered Catalog
  const filteredCatalog = useMemo(() => {
    return catalog.filter(item => {
      const matchQuery = !cleanQuery ||
        item.model?.toLowerCase().includes(cleanQuery) ||
        item.provider?.toLowerCase().includes(cleanQuery) ||
        item.id?.toLowerCase().includes(cleanQuery);
      const matchSearch = !catalogSearchQuery ||
        item.model?.toLowerCase().includes(catalogSearchQuery.toLowerCase());
      const matchProv = catalogFilterProvider === 'all' || item.provider === catalogFilterProvider;
      return matchQuery && matchSearch && matchProv;
    });
  }, [catalog, cleanQuery, catalogSearchQuery, catalogFilterProvider]);

  // Extract unique providers from the configured pool and catalog for filter tabs
  const catalogProviders = useMemo(() => {
    const providerIDs = new Set<string>();
    providers.forEach(provider => {
      if (provider.id) providerIDs.add(provider.id);
    });
    catalog.forEach(item => {
      if (item.provider) providerIDs.add(item.provider);
    });
    return Array.from(providerIDs).sort();
  }, [providers, catalog]);

  const totalSearchResults = useMemo(() => {
    if (!cleanQuery) return 0;
    return filteredProviders.length + filteredCombos.length + filteredCatalog.length + filteredCliAgents.length + filteredTrafficLogs.length;
  }, [cleanQuery, filteredProviders, filteredCombos, filteredCatalog, filteredCliAgents, filteredTrafficLogs]);

  // Hold the dashboard until the login state is known, then gate on it.
  if (!authChecked) {
    return (
      <div className={`flex min-h-screen items-center justify-center ${darkMode ? 'dark bg-[#0B0F17] text-slate-100' : 'bg-slate-50 text-slate-900'}`}>
        <div className="flex items-center gap-2.5 text-xs font-medium text-slate-500 dark:text-slate-400">
          <span className="h-2 w-2 animate-ping rounded-full bg-rose-500" />
          <span>Connecting to GoRoute…</span>
        </div>
      </div>
    );
  }

  if (authRequired) {
    return (
      <div className={`min-h-screen ${darkMode ? 'dark bg-[#0B0F17] text-slate-100' : 'bg-slate-50 text-slate-900'}`}>
        <LoginScreen onSuccess={handleLoginSuccess} notice={authNotice} />
      </div>
    );
  }

  return (
    <div className={`min-h-screen ${darkMode ? 'dark bg-[#0B0F17] text-slate-100' : 'bg-slate-50 text-slate-900'} transition-colors`}>
      
      {/* Toast Notification */}
      {toastMsg && (
        <div
          role="status"
          aria-live="polite"
          onMouseEnter={pauseToastCountdown}
          onMouseLeave={resumeToastCountdown}
          className="fixed bottom-6 right-6 z-50 flex max-w-md items-center gap-2.5 rounded-xl border border-slate-200 bg-white px-4 py-3 pr-2.5 text-xs font-semibold text-slate-900 shadow-xl dark:border-slate-800 dark:bg-slate-900 dark:text-white"
        >
          <span className="h-2 w-2 shrink-0 rounded-full bg-rose-500 animate-ping" />
          <span className="break-words">{toastMsg}</span>
          <button
            type="button"
            onClick={dismissToast}
            aria-label="Dismiss notification"
            title="Dismiss"
            className="ml-1 flex h-6 w-6 shrink-0 items-center justify-center rounded-md text-slate-400 transition hover:bg-slate-100 hover:text-slate-700 dark:hover:bg-slate-800 dark:hover:text-slate-200"
          >
            <X className="h-3.5 w-3.5" />
          </button>
        </div>
      )}

      {/* OmniRoute Two-Column Layout Shell */}
      <div className="flex min-h-screen">
        {/* Left Collapsible Sidebar */}
        <aside className={`fixed inset-y-0 left-0 z-40 flex flex-col border-r border-slate-200 bg-white dark:border-slate-800 dark:bg-[#0D1117] transition-all duration-300 ${
          sidebarCollapsed ? 'w-16' : 'w-64'
        }`}>
          {/* Header */}
          <div className="flex h-14 items-center justify-between border-b border-slate-200 px-4 dark:border-slate-800">
            <div className="flex items-center gap-2.5 overflow-hidden">
              <div className="flex h-8 w-8 shrink-0 items-center justify-center rounded-lg bg-rose-600 text-white shadow-xs">
                <Zap className="h-4 w-4 fill-white" />
              </div>
              {!sidebarCollapsed && (
                <div className="flex flex-col leading-tight">
                  <span className="font-bold tracking-tight text-slate-900 dark:text-white uppercase text-xs">GoRoute</span>
                  <span className="font-mono text-[10px] text-slate-400">v0.6.1{buildId ? ` (${buildId})` : ''}</span>
                </div>
              )}
            </div>
            <button
              type="button"
              onClick={toggleSidebarCollapse}
              className="flex h-7 w-7 items-center justify-center rounded-md text-slate-400 hover:bg-slate-100 hover:text-slate-600 dark:hover:bg-slate-800 dark:hover:text-slate-200 transition"
              title={sidebarCollapsed ? 'Expand sidebar' : 'Collapse sidebar'}
            >
              <ChevronLeft className={`h-4 w-4 transition-transform duration-200 ${sidebarCollapsed ? 'rotate-180' : ''}`} />
            </button>
          </div>

          {/* Quick Search in Sidebar */}
          {!sidebarCollapsed && (
            <div className="px-3 pt-3">
              <div className="relative">
                <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-slate-400" />
                <input
                  type="text"
                  placeholder="Search navigation..."
                  value={sidebarSearch}
                  onChange={(e) => setSidebarSearch(e.target.value)}
                  className="w-full rounded-lg border border-slate-200 bg-slate-50/70 pl-8 pr-2 py-1 text-xs text-slate-900 placeholder:text-slate-400 focus:border-rose-500 focus:bg-white focus:outline-none dark:border-slate-800 dark:bg-slate-900/60 dark:text-white dark:placeholder:text-slate-500"
                />
              </div>
            </div>
          )}

          {/* Navigation Groups */}
          <div className="flex-1 overflow-y-auto px-2 py-3 space-y-4 custom-scrollbar">
            {/* CORE GATEWAY */}
            <div>
              {!sidebarCollapsed && (
                <div className="px-2 pb-1 text-[10px] font-bold uppercase tracking-wider text-slate-400 dark:text-slate-500">
                  Core Gateway
                </div>
              )}
              <div className="space-y-0.5">
                <button
                  type="button"
                  onClick={() => { setSelectedProviderStudio(null); setActiveTab('overview'); }}
                  className={`flex w-full items-center gap-2.5 rounded-lg p-2 text-xs font-semibold transition ${
                    activeTab === 'overview' && !selectedProviderStudio
                      ? 'bg-rose-50 text-rose-600 dark:bg-rose-950/30 dark:text-rose-400'
                      : 'text-slate-600 hover:bg-slate-100 dark:text-slate-400 dark:hover:bg-slate-800/60 dark:hover:text-white'
                  } ${sidebarCollapsed ? 'justify-center' : ''}`}
                  title="System Dashboard"
                >
                  <Activity className="h-4 w-4 shrink-0 text-rose-500" />
                  {!sidebarCollapsed && <span>Dashboard</span>}
                </button>

                <button
                  type="button"
                  onClick={() => { setSelectedProviderStudio(null); setActiveTab('combos'); }}
                  className={`flex w-full items-center justify-between rounded-lg p-2 text-xs font-semibold transition ${
                    activeTab === 'combos'
                      ? 'bg-rose-50 text-rose-600 dark:bg-rose-950/30 dark:text-rose-400'
                      : 'text-slate-600 hover:bg-slate-100 dark:text-slate-400 dark:hover:bg-slate-800/60 dark:hover:text-white'
                  } ${sidebarCollapsed ? 'justify-center' : ''}`}
                  title="Routing Cascades"
                >
                  <div className="flex items-center gap-2.5 overflow-hidden">
                    <Layers className="h-4 w-4 shrink-0 text-purple-500" />
                    {!sidebarCollapsed && <span>Routing Cascades</span>}
                  </div>
                  {!sidebarCollapsed && (
                    <span className="font-mono text-[10px] text-slate-400">{combos.length}</span>
                  )}
                </button>

                <button
                  type="button"
                  onClick={() => { setSelectedProviderStudio(null); setActiveTab('providers'); }}
                  className={`flex w-full items-center justify-between rounded-lg p-2 text-xs font-semibold transition ${
                    activeTab === 'providers' && !selectedProviderStudio
                      ? 'bg-rose-50 text-rose-600 dark:bg-rose-950/30 dark:text-rose-400'
                      : 'text-slate-600 hover:bg-slate-100 dark:text-slate-400 dark:hover:bg-slate-800/60 dark:hover:text-white'
                  } ${sidebarCollapsed ? 'justify-center' : ''}`}
                  title="Upstream Pools"
                >
                  <div className="flex items-center gap-2.5 overflow-hidden">
                    <Server className="h-4 w-4 shrink-0 text-indigo-500" />
                    {!sidebarCollapsed && <span>Upstream Pools</span>}
                  </div>
                  {!sidebarCollapsed && (
                    <span className="font-mono text-[10px] text-slate-400">{providers.length}</span>
                  )}
                </button>

                <button
                  type="button"
                  onClick={() => { setSelectedProviderStudio(null); setActiveTab('quota'); }}
                  className={`flex w-full items-center justify-between rounded-lg p-2 text-xs font-semibold transition ${
                    activeTab === 'quota'
                      ? 'bg-rose-50 text-rose-600 dark:bg-rose-950/30 dark:text-rose-400'
                      : 'text-slate-600 hover:bg-slate-100 dark:text-slate-400 dark:hover:bg-slate-800/60 dark:hover:text-white'
                  } ${sidebarCollapsed ? 'justify-center' : ''}`}
                  title="Quota Health"
                >
                  <div className="flex items-center gap-2.5 overflow-hidden">
                    <Flame className="h-4 w-4 shrink-0 text-amber-500" />
                    {!sidebarCollapsed && <span>Quota Health</span>}
                  </div>
                </button>
              </div>
            </div>

            {/* AGENTS & TRAFFIC */}
            <div>
              {!sidebarCollapsed && (
                <div className="flex items-center justify-between px-2 pb-1 text-[10px] font-bold uppercase tracking-wider text-slate-400 dark:text-slate-500">
                  <span>Agents & Traffic</span>
                  <Terminal className="h-2.5 w-2.5 text-cyan-500" />
                </div>
              )}
              <div className="space-y-0.5">
                <button
                  type="button"
                  onClick={() => { setSelectedProviderStudio(null); setActiveTab('fleet'); }}
                  className={`flex w-full items-center justify-between rounded-lg p-2 text-xs font-semibold transition ${
                    activeTab === 'fleet'
                      ? 'bg-rose-50 text-rose-600 dark:bg-rose-950/30 dark:text-rose-400'
                      : 'text-slate-600 hover:bg-slate-100 dark:text-slate-400 dark:hover:bg-slate-800/60 dark:hover:text-white'
                  } ${sidebarCollapsed ? 'justify-center' : ''}`}
                  title="Agent Fleet"
                >
                  <div className="flex items-center gap-2.5 overflow-hidden">
                    <Terminal className="h-4 w-4 shrink-0 text-emerald-400" />
                    {!sidebarCollapsed && <span>Agent Fleet</span>}
                  </div>
                  {!sidebarCollapsed && (
                    <span className="font-mono text-[10px] text-slate-400">{cliAgents.filter(a => a.detected).length}</span>
                  )}
                </button>

                <button
                  type="button"
                  onClick={() => { setSelectedProviderStudio(null); setActiveTab('traffic'); }}
                  className={`flex w-full items-center justify-between rounded-lg p-2 text-xs font-semibold transition ${
                    activeTab === 'traffic'
                      ? 'bg-rose-50 text-rose-600 dark:bg-rose-950/30 dark:text-rose-400'
                      : 'text-slate-600 hover:bg-slate-100 dark:text-slate-400 dark:hover:bg-slate-800/60 dark:hover:text-white'
                  } ${sidebarCollapsed ? 'justify-center' : ''}`}
                  title="Traffic Inspector"
                >
                  <div className="flex items-center gap-2.5 overflow-hidden">
                    <Clock className="h-4 w-4 shrink-0 text-sky-400" />
                    {!sidebarCollapsed && <span>Traffic Inspector</span>}
                  </div>
                  {!sidebarCollapsed && (
                    <span className="font-mono text-[10px] text-slate-400">{trafficLogs.length}</span>
                  )}
                </button>

                <button
                  type="button"
                  onClick={() => { setSelectedProviderStudio(null); setActiveTab('playground'); }}
                  className={`flex w-full items-center gap-2.5 rounded-lg p-2 text-xs font-semibold transition ${
                    activeTab === 'playground'
                      ? 'bg-rose-50 text-rose-600 dark:bg-rose-950/30 dark:text-rose-400'
                      : 'text-slate-600 hover:bg-slate-100 dark:text-slate-400 dark:hover:bg-slate-800/60 dark:hover:text-white'
                  } ${sidebarCollapsed ? 'justify-center' : ''}`}
                  title="Playground"
                >
                  <Play className="h-4 w-4 shrink-0 text-rose-400" />
                  {!sidebarCollapsed && <span>Playground</span>}
                </button>
              </div>
            </div>

            {/* PLATFORM */}
            <div>
              {!sidebarCollapsed && (
                <div className="flex items-center justify-between px-2 pb-1 text-[10px] font-bold uppercase tracking-wider text-slate-400 dark:text-slate-500">
                  <span>Platform</span>
                  <Settings className="h-2.5 w-2.5 text-slate-400" />
                </div>
              )}
              <div className="space-y-0.5">
                <button
                  type="button"
                  onClick={() => { setSelectedProviderStudio(null); setActiveTab('catalog'); }}
                  className={`flex w-full items-center justify-between rounded-lg p-2 text-xs font-semibold transition ${
                    activeTab === 'catalog'
                      ? 'bg-rose-50 text-rose-600 dark:bg-rose-950/30 dark:text-rose-400'
                      : 'text-slate-600 hover:bg-slate-100 dark:text-slate-400 dark:hover:bg-slate-800/60 dark:hover:text-white'
                  } ${sidebarCollapsed ? 'justify-center' : ''}`}
                  title="Model Intelligence"
                >
                  <div className="flex items-center gap-2.5 overflow-hidden">
                    <Cpu className="h-4 w-4 shrink-0 text-blue-400" />
                    {!sidebarCollapsed && <span>Model Intelligence</span>}
                  </div>
                  {!sidebarCollapsed && (
                    <span className="font-mono text-[10px] text-slate-400">{catalog.length}</span>
                  )}
                </button>

                <button
                  type="button"
                  onClick={() => { setSelectedProviderStudio(null); setActiveTab('apikeys'); }}
                  className={`flex w-full items-center gap-2.5 rounded-lg p-2 text-xs font-semibold transition ${
                    activeTab === 'apikeys'
                      ? 'bg-rose-50 text-rose-600 dark:bg-rose-950/30 dark:text-rose-400'
                      : 'text-slate-600 hover:bg-slate-100 dark:text-slate-400 dark:hover:bg-slate-800/60 dark:hover:text-white'
                  } ${sidebarCollapsed ? 'justify-center' : ''}`}
                  title="API Keys"
                >
                  <KeyRound className="h-4 w-4 shrink-0 text-slate-400" />
                  {!sidebarCollapsed && <span>API Keys</span>}
                </button>

                <button
                  type="button"
                  onClick={() => { setSelectedProviderStudio(null); setActiveTab('settings'); }}
                  className={`flex w-full items-center gap-2.5 rounded-lg p-2 text-xs font-semibold transition ${
                    activeTab === 'settings'
                      ? 'bg-rose-50 text-rose-600 dark:bg-rose-950/30 dark:text-rose-400'
                      : 'text-slate-600 hover:bg-slate-100 dark:text-slate-400 dark:hover:bg-slate-800/60 dark:hover:text-white'
                  } ${sidebarCollapsed ? 'justify-center' : ''}`}
                  title="Settings & Sync"
                >
                  <Settings className="h-4 w-4 shrink-0 text-slate-400" />
                  {!sidebarCollapsed && <span>System & Sync</span>}
                </button>
              </div>
            </div>
          </div>

          {/* Footer */}
          <div className="mt-auto border-t border-slate-200 p-3 dark:border-slate-800">
            {!sidebarCollapsed ? (
              <div className="space-y-2">
                <div className="flex items-center gap-2 px-1 text-[11px] font-mono text-slate-500 dark:text-slate-400">
                  <span className="h-1.5 w-1.5 rounded-full bg-emerald-500 animate-pulse" />
                  <span>Sync active · SQLite WAL</span>
                </div>
                {currentUser && (
                  <div className="flex items-center justify-between gap-2 rounded-lg border border-slate-200 bg-slate-50 px-2.5 py-1.5 dark:border-slate-800 dark:bg-slate-900/60">
                    <div className="flex min-w-0 items-center gap-1.5">
                      <User className="h-3 w-3 shrink-0 text-slate-400" />
                      <span className="truncate font-mono text-[11px] font-medium text-slate-600 dark:text-slate-300">{currentUser}</span>
                    </div>
                    <button
                      type="button"
                      onClick={handleLogout}
                      className="flex shrink-0 items-center gap-1 rounded px-1.5 py-0.5 text-[11px] font-semibold text-slate-500 hover:bg-slate-200 hover:text-slate-800 dark:text-slate-400 dark:hover:bg-slate-800 dark:hover:text-slate-100 transition"
                      title="Sign out of the dashboard"
                    >
                      <LogOut className="h-3 w-3" />
                      <span>Sign out</span>
                    </button>
                  </div>
                )}
                <div className="flex items-center gap-1.5">
                  <button
                    type="button"
                    onClick={() => setShowRestartModal(true)}
                    className="flex flex-1 items-center justify-center gap-1.5 rounded-lg border border-slate-200 bg-white py-1.5 text-xs font-semibold text-slate-700 hover:bg-slate-50 dark:border-slate-800 dark:bg-slate-900 dark:text-slate-300 dark:hover:bg-slate-800 transition shadow-2xs"
                  >
                    <RotateCcw className="h-3 w-3 text-amber-500" />
                    <span>Restart</span>
                  </button>
                  <button
                    type="button"
                    onClick={() => setShowShutdownModal(true)}
                    className="flex flex-1 items-center justify-center gap-1.5 rounded-lg border border-slate-200 bg-white py-1.5 text-xs font-semibold text-rose-600 hover:bg-rose-50 dark:border-slate-800 dark:bg-slate-900 dark:text-rose-400 dark:hover:bg-rose-950/30 transition shadow-2xs"
                  >
                    <Power className="h-3 w-3" />
                    <span>Shutdown</span>
                  </button>
                </div>
              </div>
            ) : (
              <div className="flex flex-col items-center gap-2">
                {currentUser && (
                  <button
                    type="button"
                    onClick={handleLogout}
                    className="flex h-8 w-8 items-center justify-center rounded-lg text-slate-500 hover:bg-slate-100 dark:text-slate-400 dark:hover:bg-slate-800 transition"
                    title={`Sign out (${currentUser})`}
                  >
                    <LogOut className="h-4 w-4" />
                  </button>
                )}
                <button
                  type="button"
                  onClick={() => setShowRestartModal(true)}
                  className="flex h-8 w-8 items-center justify-center rounded-lg text-amber-500 hover:bg-slate-100 dark:hover:bg-slate-800 transition"
                  title="Restart daemon"
                >
                  <RotateCcw className="h-4 w-4" />
                </button>
                <button
                  type="button"
                  onClick={() => setShowShutdownModal(true)}
                  className="flex h-8 w-8 items-center justify-center rounded-lg text-rose-500 hover:bg-slate-100 dark:hover:bg-slate-800 transition"
                  title="Shutdown daemon"
                >
                  <Power className="h-4 w-4" />
                </button>
              </div>
            )}
          </div>
        </aside>

        {/* Right Main Content Column */}
        <div className={`flex flex-col min-h-screen flex-1 transition-all duration-300 ${
          sidebarCollapsed ? 'pl-16' : 'pl-64'
        }`}>
          {/* Header */}
          <header className="sticky top-0 z-30 flex h-14 items-center justify-between border-b border-slate-200 bg-white/95 px-6 backdrop-blur-md dark:border-slate-800 dark:bg-[#0B0F17]/95">
            <div className="flex items-center gap-2 font-mono text-xs text-slate-500 dark:text-slate-400">
              <button
                type="button"
                onClick={() => { setSelectedProviderStudio(null); setActiveTab('overview'); }}
                className="hover:text-slate-900 dark:hover:text-white transition"
              >
                Dashboard
              </button>
              <span>›</span>
              <button
                type="button"
                onClick={() => { setSelectedProviderStudio(null); }}
                className="hover:text-slate-900 dark:hover:text-white transition uppercase font-semibold text-slate-900 dark:text-white"
              >
                {activeTab}
              </button>
              {selectedProviderStudio && (
                <>
                  <span>›</span>
                  <span className="font-semibold text-rose-600 dark:text-rose-400 uppercase">
                    {selectedProviderStudio === 'antigravity' ? 'Agy' : selectedProviderStudio}
                  </span>
                </>
              )}
            </div>

            <div className="flex items-center gap-3">
              {/* Minimal Live Status */}
              <div className="hidden items-center gap-2.5 rounded-full border border-slate-200 bg-slate-100/70 px-3 py-1 font-mono text-[11px] text-slate-700 dark:border-slate-800 dark:bg-slate-900/80 dark:text-slate-300 md:flex">
                <span className="flex items-center gap-1.5">
                  <span className="h-1.5 w-1.5 rounded-full bg-emerald-500 animate-pulse" />
                  <span className="font-semibold text-slate-900 dark:text-white">:8128</span>
                </span>
                <span>•</span>
                <span><strong>&lt;1ms</strong> dispatch</span>
                <span>•</span>
                <span><strong>{gatewayMem}</strong> RSS</span>
              </div>

              <button
                type="button"
                onClick={handleCopyLink}
                className="flex h-8 w-8 items-center justify-center rounded-lg border border-slate-200 bg-white text-slate-700 transition hover:bg-slate-100 dark:border-slate-800 dark:bg-slate-900 dark:text-slate-300 dark:hover:bg-slate-800"
                title="Copy link to this view"
                aria-label="Copy link to this view"
              >
                <Copy className="h-3.5 w-3.5" />
              </button>

              <button
                onClick={toggleDarkMode}
                className="flex h-8 w-8 items-center justify-center rounded-lg border border-slate-200 bg-white text-slate-700 transition hover:bg-slate-100 dark:border-slate-800 dark:bg-slate-900 dark:text-slate-300 dark:hover:bg-slate-800"
                title="Toggle Theme"
              >
                {darkMode ? <Sun className="h-3.5 w-3.5 text-amber-400" /> : <Moon className="h-3.5 w-3.5 text-slate-600" />}
              </button>

              <button
                onClick={fetchAllData}
                disabled={loading}
                className="flex h-8 w-8 items-center justify-center rounded-lg border border-slate-200 bg-white text-slate-700 transition hover:bg-slate-100 dark:border-slate-800 dark:bg-slate-900 dark:text-slate-300 dark:hover:bg-slate-800"
                title="Refresh State"
              >
                <RefreshCw className={`h-3.5 w-3.5 ${loading ? 'animate-spin text-rose-600' : ''}`} />
              </button>

              <button
                type="button"
                onClick={() => {
                  setWizardStep(1);
                  setActiveTab('connect-wizard');
                }}
                className="flex items-center gap-1.5 rounded-lg bg-rose-600 px-3.5 py-1.5 text-xs font-semibold text-white shadow-xs transition hover:bg-rose-700 active:scale-98"
              >
                <Plus className="h-3.5 w-3.5" />
                <span>Connect Provider</span>
                <span className="font-mono text-xs">↗</span>
              </button>
            </div>
          </header>

          {/* Main Content Area */}
          <main className="flex-1 p-6 sm:p-8 max-w-[1920px] w-full mx-auto space-y-6">

        {/* TAB: OVERVIEW */}
        {activeTab === 'overview' && (
          <div className="space-y-10">
            {/* Hero Section */}
            <div className="flex flex-col sm:flex-row sm:items-end justify-between gap-4 border-b border-slate-200 pb-6 dark:border-slate-800">
              <div>
                <div className="flex items-center gap-2 text-[10px] font-mono uppercase tracking-widest text-slate-500 dark:text-slate-400">
                  <span className="text-rose-600 dark:text-rose-400 font-bold">▪ 01</span>
                  <span>/</span>
                  <span>THE SYSTEM</span>
                </div>
                <h1 className="mt-2 text-3xl sm:text-4xl font-extrabold tracking-tight text-slate-900 dark:text-white">
                  Ultra-low latency. <span className="text-rose-600 dark:text-rose-400">Minimal footprint.</span>
                </h1>
                <p className="mt-1.5 text-xs text-slate-600 dark:text-slate-400">
                  High-throughput universal AI gateway orchestrating local pools and remote models.
                </p>
              </div>

              <div className="flex items-center gap-2 text-xs">
                <span className="font-mono text-[11px] text-slate-500 dark:text-slate-400">Status:</span>
                <span className="inline-flex items-center gap-1.5 rounded-full border border-emerald-500/20 bg-emerald-500/10 px-2.5 py-0.5 font-mono text-[11px] font-semibold text-emerald-700 dark:text-emerald-400">
                  <span className="h-1.5 w-1.5 rounded-full bg-emerald-500" />
                  Operational
                </span>
              </div>
            </div>

            {/* Universal Search Results Banner (When Query Active) */}
            {cleanQuery && (
              <div className="rounded-2xl border border-rose-300/80 bg-rose-50/60 p-5 dark:border-rose-900/50 dark:bg-rose-950/25">
                <div className="flex flex-wrap items-center justify-between gap-3 border-b border-rose-200/70 pb-3 dark:border-rose-900/50">
                  <div className="flex items-center gap-2">
                    <Search className="h-4 w-4 text-rose-600 dark:text-rose-400" />
                    <h3 className="text-xs font-bold uppercase tracking-wider text-slate-900 dark:text-white">
                      Search Results for &ldquo;{searchQuery}&rdquo; ({totalSearchResults} total matches)
                    </h3>
                  </div>
                  <button
                    onClick={() => setSearchQuery('')}
                    className="text-xs font-semibold text-rose-600 hover:underline dark:text-rose-400"
                  >
                    Clear Filter
                  </button>
                </div>

                <div className="mt-4 grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-4">
                  {/* Matching Providers */}
                  <div className="rounded-xl border border-slate-200 bg-white p-3.5 dark:border-slate-800 dark:bg-slate-900 shadow-2xs">
                    <div className="flex items-center justify-between">
                      <span className="text-xs font-bold text-slate-800 dark:text-slate-200">Providers</span>
                      <span className="rounded-full bg-slate-100 px-2 py-0.5 font-mono text-[10px] font-semibold text-slate-600 dark:bg-slate-800 dark:text-slate-400">
                        {filteredProviders.length}
                      </span>
                    </div>
                    <div className="mt-2.5 space-y-1.5 max-h-36 overflow-y-auto">
                      {filteredProviders.slice(0, 5).map(p => (
                        <button
                          key={p.id}
                          onClick={() => setActiveTab('providers')}
                          className="w-full text-left font-mono text-[11px] text-rose-600 hover:underline truncate dark:text-rose-400 block"
                        >
                          ▪ {p.id} ({p.details?.type || 'openai'})
                        </button>
                      ))}
                      {filteredProviders.length === 0 && <span className="text-[11px] text-slate-400">No matching providers</span>}
                    </div>
                  </div>

                  {/* Matching Combos */}
                  <div className="rounded-xl border border-slate-200 bg-white p-3.5 dark:border-slate-800 dark:bg-slate-900 shadow-2xs">
                    <div className="flex items-center justify-between">
                      <span className="text-xs font-bold text-slate-800 dark:text-slate-200">Combos</span>
                      <span className="rounded-full bg-slate-100 px-2 py-0.5 font-mono text-[10px] font-semibold text-slate-600 dark:bg-slate-800 dark:text-slate-400">
                        {filteredCombos.length}
                      </span>
                    </div>
                    <div className="mt-2.5 space-y-1.5 max-h-36 overflow-y-auto">
                      {filteredCombos.slice(0, 5).map(c => (
                        <button
                          key={c.name}
                          onClick={() => setActiveTab('combos')}
                          className="w-full text-left font-mono text-[11px] text-rose-600 hover:underline truncate dark:text-rose-400 block"
                        >
                          ▪ {c.name} ({c.strategy})
                        </button>
                      ))}
                      {filteredCombos.length === 0 && <span className="text-[11px] text-slate-400">No matching combos</span>}
                    </div>
                  </div>

                  {/* Matching Models */}
                  <div className="rounded-xl border border-slate-200 bg-white p-3.5 dark:border-slate-800 dark:bg-slate-900 shadow-2xs">
                    <div className="flex items-center justify-between">
                      <span className="text-xs font-bold text-slate-800 dark:text-slate-200">Catalog Models</span>
                      <span className="rounded-full bg-slate-100 px-2 py-0.5 font-mono text-[10px] font-semibold text-slate-600 dark:bg-slate-800 dark:text-slate-400">
                        {filteredCatalog.length}
                      </span>
                    </div>
                    <div className="mt-2.5 space-y-1.5 max-h-36 overflow-y-auto">
                      {filteredCatalog.slice(0, 5).map((m, idx) => (
                        <button
                          key={idx}
                          onClick={() => setActiveTab('catalog')}
                          className="w-full text-left font-mono text-[11px] text-rose-600 hover:underline truncate dark:text-rose-400 block"
                        >
                          ▪ {m.model} ({m.provider})
                        </button>
                      ))}
                      {filteredCatalog.length === 0 && <span className="text-[11px] text-slate-400">No matching models</span>}
                    </div>
                  </div>

                  {/* Matching Agents */}
                  <div className="rounded-xl border border-slate-200 bg-white p-3.5 dark:border-slate-800 dark:bg-slate-900 shadow-2xs">
                    <div className="flex items-center justify-between">
                      <span className="text-xs font-bold text-slate-800 dark:text-slate-200">CLI Agents</span>
                      <span className="rounded-full bg-slate-100 px-2 py-0.5 font-mono text-[10px] font-semibold text-slate-600 dark:bg-slate-800 dark:text-slate-400">
                        {filteredCliAgents.length}
                      </span>
                    </div>
                    <div className="mt-2.5 space-y-1.5 max-h-36 overflow-y-auto">
                      {filteredCliAgents.slice(0, 5).map(a => (
                        <button
                          key={a.id}
                          onClick={() => setActiveTab('fleet')}
                          className="w-full text-left font-mono text-[11px] text-rose-600 hover:underline truncate dark:text-rose-400 block"
                        >
                          ▪ {a.name} ({a.command || a.id})
                        </button>
                      ))}
                      {filteredCliAgents.length === 0 && <span className="text-[11px] text-slate-400">No matching agents</span>}
                    </div>
                  </div>
                </div>
              </div>
            )}

            {/* Editorial 4-Stat Strip */}
            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-4">
              <div className="liquid-card p-6">
                <div className="text-[10px] font-mono tracking-widest text-slate-500 dark:text-slate-400 uppercase font-semibold">
                  01. / ROUTER DISPATCH
                </div>
                <div className="mt-3 flex items-baseline">
                  <span className="text-4xl font-extrabold tracking-tight text-slate-900 dark:text-white">&lt; 0.9</span>
                  <span className="ml-1 text-sm font-bold text-rose-600 dark:text-rose-400">ms</span>
                </div>
                <div className="mt-2 text-xs font-semibold text-slate-900 dark:text-white">Sub-Millisecond</div>
                <div className="mt-0.5 text-[11px] text-slate-500 dark:text-slate-400">
                  Purego C-ABI routing pipeline
                </div>
              </div>

              <div className="liquid-card p-6">
                <div className="text-[10px] font-mono tracking-widest text-slate-500 dark:text-slate-400 uppercase font-semibold">
                  02. / MEMORY FOOTPRINT
                </div>
                <div className="mt-3 flex items-baseline">
                  <span className="text-4xl font-extrabold tracking-tight text-slate-900 dark:text-white">{gatewayMem.replace(/[^0-9.]/g, '') || '4.5'}</span>
                  <span className="ml-1 text-sm font-bold text-rose-600 dark:text-rose-400">MB</span>
                </div>
                <div className="mt-2 text-xs font-semibold text-slate-900 dark:text-white">Near-Zero RSS</div>
                <div className="mt-0.5 text-[11px] text-slate-500 dark:text-slate-400">
                  Compact daemon memory usage
                </div>
              </div>

              <div className="liquid-card p-6">
                <div className="text-[10px] font-mono tracking-widest text-slate-500 dark:text-slate-400 uppercase font-semibold">
                  03. / UPSTREAM POOLS
                </div>
                <div className="mt-3 flex items-baseline">
                  <span className="text-4xl font-extrabold tracking-tight text-slate-900 dark:text-white">{providers.length}</span>
                  <span className="ml-1 text-sm font-bold text-rose-600 dark:text-rose-400">Active</span>
                </div>
                <div className="mt-2 text-xs font-semibold text-slate-900 dark:text-white">Aggregated Accounts</div>
                <div className="mt-0.5 text-[11px] text-slate-500 dark:text-slate-400 truncate">
                  {providers.map(p => p.id).join(', ') || 'Connected providers'}
                </div>
              </div>

              <div className="liquid-card p-6">
                <div className="text-[10px] font-mono tracking-widest text-slate-500 dark:text-slate-400 uppercase font-semibold">
                  04. / MODEL CATALOG
                </div>
                <div className="mt-3 flex items-baseline">
                  <span className="text-4xl font-extrabold tracking-tight text-slate-900 dark:text-white">{catalog.length}</span>
                  <span className="ml-1 text-sm font-bold text-rose-600 dark:text-rose-400">Models</span>
                </div>
                <div className="mt-2 text-xs font-semibold text-slate-900 dark:text-white">Live Capabilities</div>
                <div className="mt-0.5 text-[11px] text-slate-500 dark:text-slate-400">
                  Auto-mapped model intelligence
                </div>
              </div>
            </div>

            {/* Middle Section: Cascades & Host Fleet */}
            <div className="grid grid-cols-1 gap-6 lg:grid-cols-3">
              <div className="liquid-card col-span-2 p-6">
                <div className="flex items-center justify-between border-b border-slate-200 pb-4 dark:border-slate-800">
                  <div>
                    <div className="flex items-center gap-2 text-[10px] font-mono uppercase tracking-widest text-slate-500 dark:text-slate-400">
                      <span className="text-rose-600 dark:text-rose-400 font-bold">▪ 02</span>
                      <span>/</span>
                      <span>ROUTING CASCADES</span>
                    </div>
                    <h3 className="mt-1 text-sm font-bold text-slate-900 dark:text-white">Active Failover Cascades</h3>
                  </div>
                  <button
                    onClick={() => setActiveTab('combos')}
                    className="flex items-center gap-1 text-xs font-semibold text-rose-600 hover:underline dark:text-rose-400"
                  >
                    <span>Combos Studio</span>
                    <span>↗</span>
                  </button>
                </div>

                <div className="mt-4 space-y-3">
                  {prioritizedCombos.slice(0, 5).map(c => (
                    <div
                      key={c.name}
                      className="group flex flex-wrap items-center justify-between gap-3 rounded-xl border border-slate-200 bg-slate-50/70 p-3.5 transition-all duration-200 hover:-translate-y-0.5 hover:border-rose-500/50 hover:bg-white hover:shadow-sm dark:border-slate-800 dark:bg-slate-800/40 dark:hover:bg-slate-850 dark:hover:border-rose-500/50"
                    >
                      <div className="flex items-center gap-2.5">
                        <span className="font-mono text-xs font-bold text-slate-900 dark:text-white">{c.name}</span>
                        <span className="rounded border border-slate-200 bg-white px-1.5 py-0.5 font-mono text-[10px] uppercase text-slate-600 dark:border-slate-700 dark:bg-slate-800 dark:text-slate-300">
                          {c.strategy}
                        </span>
                      </div>

                      <div className="flex flex-wrap items-center gap-1.5 font-mono text-[11px] text-slate-600 dark:text-slate-300">
                        {c.targets?.map((t: any, idx: number) => (
                          <React.Fragment key={idx}>
                            <span className="rounded border border-slate-200 bg-white px-2 py-0.5 text-slate-800 shadow-2xs dark:border-slate-700 dark:bg-slate-900 dark:text-slate-200">
                              {providerLabel(t.provider_id)}/{t.model}
                            </span>
                            {idx < c.targets.length - 1 && <span className="text-slate-400">→</span>}
                          </React.Fragment>
                        ))}
                      </div>

                      <button
                        onClick={() => {
                          setPlaygroundModel(c.name);
                          setActiveTab('playground');
                        }}
                        className="flex items-center gap-1 rounded-lg border border-slate-200 bg-white px-3 py-1 text-xs font-semibold text-slate-800 transition hover:border-rose-500 hover:text-rose-600 dark:border-slate-700 dark:bg-slate-800 dark:text-slate-200 dark:hover:border-rose-400"
                      >
                        <span>Test Run</span>
                        <span className="font-mono text-[10px]">↗</span>
                      </button>
                    </div>
                  ))}
                </div>
              </div>

              {/* Host AI Developer Tools */}
              <div className="liquid-card p-6">
                <div className="flex items-center justify-between border-b border-slate-200 pb-4 dark:border-slate-800">
                  <div>
                    <div className="flex items-center gap-2 text-[10px] font-mono uppercase tracking-widest text-slate-500 dark:text-slate-400">
                      <span className="text-rose-600 dark:text-rose-400 font-bold">▪ 03</span>
                      <span>/</span>
                      <span>LOCAL AGENTS</span>
                    </div>
                    <h3 className="mt-1 text-sm font-bold text-slate-900 dark:text-white">Host AI Fleet</h3>
                  </div>
                  <span className="font-mono text-[11px] text-slate-500 dark:text-slate-400 font-semibold">
                    {filteredCliAgents.filter(a => a.detected).length} Detected
                  </span>
                </div>

                <div className="mt-4 space-y-2.5">
                  {filteredCliAgents.filter(a => a.detected).slice(0, 5).map(agent => (
                    <div
                      key={agent.id}
                      className="group flex items-center justify-between rounded-xl border border-slate-200 bg-slate-50/70 p-3 transition-all duration-200 hover:-translate-y-0.5 hover:border-rose-500/50 hover:bg-white hover:shadow-sm dark:border-slate-800 dark:bg-slate-800/40 dark:hover:bg-slate-850 dark:hover:border-rose-500/50"
                    >
                      <div>
                        <div className="flex items-center gap-1.5">
                          <span className="h-1.5 w-1.5 rounded-full bg-emerald-500" />
                          <span className="text-xs font-bold text-slate-900 dark:text-white">{agent.name}</span>
                        </div>
                        <p className="mt-0.5 truncate font-mono text-[10px] text-slate-500 dark:text-slate-400 max-w-[160px]">
                          {agent.settings_file}
                        </p>
                      </div>

                      <button
                        onClick={() => handleConfigureCli(agent.id)}
                        className={`flex items-center gap-1 rounded-lg px-2.5 py-1 text-xs font-semibold transition ${
                          agent.configured
                            ? 'border border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-400'
                            : 'bg-rose-600 text-white hover:bg-rose-700'
                        }`}
                      >
                        <span>{agent.configured ? 'Connected' : 'Connect'}</span>
                        {!agent.configured && <span className="font-mono text-[10px]">↗</span>}
                      </button>
                    </div>
                  ))}

                  <button
                    onClick={() => setActiveTab('fleet')}
                    className="mt-2 w-full rounded-lg border border-slate-200 bg-white py-2 text-center text-xs font-semibold text-slate-700 transition hover:bg-slate-50 hover:text-rose-600 dark:border-slate-800 dark:bg-slate-900 dark:text-slate-300 dark:hover:bg-slate-800 dark:hover:text-rose-400"
                  >
                    View All 35 CLI Agents ↗
                  </button>
                </div>
              </div>
            </div>
          </div>
        )}

        {/* TAB: PROVIDERS & MULTI-ACCOUNT MANAGER */}
                {/* TAB: DEDICATED CONNECT PROVIDER ONBOARDING WORKFLOW */}
        {activeTab === 'connect-wizard' && (
          <div className="space-y-8 animate-in fade-in duration-200">
            {/* Top Navigation & Breadcrumbs */}
            <div className="flex flex-wrap items-center justify-between gap-4 border-b border-slate-200 pb-5 dark:border-slate-800">
              <div className="flex items-center gap-3">
                <button
                  type="button"
                  onClick={() => setActiveTab('providers')}
                  className="flex h-9 w-9 items-center justify-center rounded-lg border border-slate-200 bg-white text-slate-600 transition hover:bg-slate-100 hover:text-slate-900 dark:border-slate-800 dark:bg-slate-900 dark:text-slate-400 dark:hover:bg-slate-800 dark:hover:text-white"
                >
                  <ArrowLeft className="h-4 w-4" />
                </button>
                <div>
                  <div className="flex items-center gap-2 text-[10px] font-mono uppercase tracking-widest text-slate-500 dark:text-slate-400">
                    <span className="text-rose-600 dark:text-rose-400 font-bold">▪ ONBOARDING</span>
                    <span>/</span>
                    <span>CONNECT UPSTREAM PROVIDER</span>
                  </div>
                  <h1 className="mt-1 text-2xl font-bold tracking-tight text-slate-900 dark:text-white">
                    Provider Connection Studio
                  </h1>
                </div>
              </div>

              {/* Step indicator */}
              <div className="flex items-center gap-2">
                {[
                  { step: 1, label: 'Select' },
                  { step: 2, label: 'Configure' },
                  { step: 3, label: 'Verify' },
                ].map(s => {
                  const isCurrent = wizardStep === s.step;
                  const isPast = wizardStep > s.step;
                  return (
                    <div
                      key={s.step}
                      className={
                        isCurrent
                          ? 'flex items-center gap-1.5 rounded-full px-3 py-1 text-xs font-semibold border border-rose-500/30 bg-rose-50 text-rose-700 dark:border-rose-500/30 dark:bg-rose-950/40 dark:text-rose-300'
                          : isPast
                          ? 'flex items-center gap-1.5 rounded-full px-3 py-1 text-xs font-semibold border border-emerald-500/30 bg-emerald-50 text-emerald-700 dark:border-emerald-500/30 dark:bg-emerald-950/40 dark:text-emerald-300'
                          : 'flex items-center gap-1.5 rounded-full px-3 py-1 text-xs font-semibold border border-slate-200 bg-white text-slate-400 dark:border-slate-800 dark:bg-slate-900 dark:text-slate-500'
                      }
                    >
                      {isPast ? <CheckCircle className="h-3.5 w-3.5" /> : <span className="font-mono text-[11px]">{s.step}.</span>}
                      <span>{s.label}</span>
                    </div>
                  );
                })}
              </div>
            </div>

            {/* STEP 1: SELECT PROVIDER */}
            {wizardStep === 1 && (
              <div className="space-y-6">
                {/* Category Filters */}
                <div className="flex flex-wrap items-center justify-between gap-4">
                  <div className="flex flex-wrap items-center gap-1.5">
                    {[
                      { id: 'all', label: 'All Providers' },
                      { id: 'popular', label: 'Proprietary Clouds' },
                      { id: 'oauth', label: 'OAuth & Subscriptions' },
                      { id: 'local', label: 'Local & Self-Hosted' },
                      { id: 'custom', label: 'Custom Endpoint' },
                    ].map(cat => (
                      <button
                        key={cat.id}
                        type="button"
                        onClick={() => setWizardCategory(cat.id)}
                        className={
                          wizardCategory === cat.id
                            ? 'rounded-lg px-3 py-1.5 text-xs font-semibold transition bg-slate-900 text-white dark:bg-white dark:text-slate-900'
                            : 'rounded-lg px-3 py-1.5 text-xs font-semibold transition border border-slate-200 bg-white text-slate-600 hover:bg-slate-50 dark:border-slate-800 dark:bg-slate-900 dark:text-slate-400 dark:hover:bg-slate-800'
                        }
                      >
                        {cat.label}
                      </button>
                    ))}
                  </div>

                  <div className="relative w-full sm:w-64">
                    <Search className="absolute left-3 top-2.5 h-3.5 w-3.5 text-slate-400 dark:text-slate-500" />
                    <input
                      type="text"
                      placeholder="Search catalog..."
                      value={wizardSearch}
                      onChange={e => setWizardSearch(e.target.value)}
                      className="w-full rounded-lg border border-slate-200 bg-white py-1.5 pl-9 pr-3 text-xs outline-none transition focus:border-rose-500 dark:border-slate-800 dark:bg-slate-900 dark:text-white"
                    />
                  </div>
                </div>

                {/* Provider Grid */}
                <div className="grid grid-cols-1 gap-3.5 sm:grid-cols-2 lg:grid-cols-3">
                  {PROVIDER_TEMPLATES
                    .filter(t => {
                      if (wizardCategory !== 'all' && t.category !== wizardCategory) return false;
                      if (!wizardSearch) return true;
                      const q = wizardSearch.toLowerCase();
                      return t.name.toLowerCase().includes(q) || t.id.toLowerCase().includes(q) || t.hint.toLowerCase().includes(q);
                    })
                    .map(t => {
                      const isSelected = selectedTemplate.id === t.id;
                      return (
                        <div
                          key={t.id}
                          onClick={() => {
                            setSelectedTemplate(t);
                            setAddProvId(t.id);
                            setAddBaseUrl(t.baseUrl);
                            setPartnerOAuth(null);
                            clearPartnerPoll();
                            setWizardStep(2);
                          }}
                          className={
                            isSelected
                              ? 'group relative flex cursor-pointer flex-col justify-between rounded-xl border p-5 transition hover:shadow-md border-rose-600 bg-rose-50/40 dark:border-rose-500 dark:bg-rose-950/20'
                              : 'group relative flex cursor-pointer flex-col justify-between rounded-xl border p-5 transition hover:shadow-md border-slate-200 bg-white hover:border-slate-300 dark:border-slate-800 dark:bg-slate-900 dark:hover:border-slate-700'
                          }
                        >
                          <div>
                            <div className="flex items-start justify-between gap-3">
                              <div className="flex items-center gap-3">
                                <div className="flex h-10 w-10 items-center justify-center rounded-lg border border-slate-200 bg-slate-50 text-slate-800 transition group-hover:border-rose-400 group-hover:text-rose-600 dark:border-slate-800 dark:bg-slate-800 dark:text-slate-200">
                                  <ProviderBadgeIcon id={t.id} className="h-5 w-5" />
                                </div>
                                <div>
                                  <h4 className="text-sm font-bold text-slate-900 dark:text-white">{t.name}</h4>
                                  <span className="font-mono text-[11px] text-slate-400 dark:text-slate-500">{t.id}</span>
                                </div>
                              </div>
                              <span className="rounded border border-slate-200 bg-slate-100 px-1.5 py-0.5 font-mono text-[10px] uppercase text-slate-600 dark:border-slate-700 dark:bg-slate-800 dark:text-slate-400">
                                {t.type}
                              </span>
                            </div>

                            <p className="mt-3 text-xs leading-relaxed text-slate-600 dark:text-slate-400 line-clamp-2">
                              {t.hint}
                            </p>
                          </div>

                          <div className="mt-4 flex items-center justify-between border-t border-slate-100 pt-3 dark:border-slate-800/80">
                            <span className="font-mono text-[11px] text-slate-400 dark:text-slate-500">
                              {t.type === 'antigravity' || t.type === 'kiro' || t.type === 'codex' ? 'OAuth Session' : 'API Key Auth'}
                            </span>
                            <span className="flex items-center gap-1 text-xs font-semibold text-rose-600 transition group-hover:translate-x-0.5 dark:text-rose-400">
                              <span>Configure</span>
                              <ChevronRight className="h-3.5 w-3.5" />
                            </span>
                          </div>
                        </div>
                      );
                    })}
                </div>
              </div>
            )}

            {/* STEP 2: CONFIGURE PROVIDER */}
            {wizardStep === 2 && (
              <div className="mx-auto max-w-2xl space-y-6">
                {/* Header card */}
                <div className="flex items-center justify-between rounded-xl border border-slate-200 bg-white p-5 dark:border-slate-800 dark:bg-slate-900 shadow-xs">
                  <div className="flex items-center gap-3.5">
                    <div className="flex h-12 w-12 items-center justify-center rounded-xl border border-slate-200 bg-slate-50 text-slate-900 dark:border-slate-800 dark:bg-slate-800 dark:text-white">
                      <ProviderBadgeIcon id={selectedTemplate.id} className="h-6 w-6" />
                    </div>
                    <div>
                      <h3 className="text-base font-bold text-slate-900 dark:text-white">{selectedTemplate.name}</h3>
                      <p className="text-xs text-slate-500 dark:text-slate-400">Configure authentication parameters and endpoint routing</p>
                    </div>
                  </div>
                  <button
                    type="button"
                    onClick={() => setWizardStep(1)}
                    className="rounded-lg border border-slate-200 bg-white px-3 py-1.5 text-xs font-semibold text-slate-700 hover:bg-slate-50 dark:border-slate-800 dark:bg-slate-800 dark:text-slate-300 dark:hover:bg-slate-700"
                  >
                    Change Provider
                  </button>
                </div>

                {/* Form fields */}
                <div className="rounded-xl border border-slate-200 bg-white p-6 dark:border-slate-800 dark:bg-slate-900 shadow-xs space-y-5">
                  <div>
                    <label className="block text-xs font-bold uppercase tracking-wider text-slate-700 dark:text-slate-300">
                      Internal Provider ID
                    </label>
                    <input
                      type="text"
                      value={addProvId}
                      onChange={e => setAddProvId(e.target.value)}
                      className="mt-1.5 w-full rounded-lg border border-slate-200 bg-white p-2.5 font-mono text-xs outline-none transition focus:border-rose-500 dark:border-slate-800 dark:bg-slate-800 dark:text-white"
                      placeholder="e.g. anthropic-primary"
                    />
                    <p className="mt-1 text-[11px] text-slate-400 dark:text-slate-500">
                      Unique identifier used in combo routes and client virtual model targets.
                    </p>
                  </div>

                  {/* Standard API Key & BaseURL */}
                  {selectedTemplate.type !== 'kiro' && selectedTemplate.type !== 'antigravity' && selectedTemplate.type !== 'codex' && selectedTemplate.type !== 'cursor' && selectedTemplate.type !== 'copilot' && selectedTemplate.type !== 'kilocode' && selectedTemplate.type !== 'cline' && selectedTemplate.type !== 'commandcode' && (
                    <>
                      <div>
                        <label className="block text-xs font-bold uppercase tracking-wider text-slate-700 dark:text-slate-300">
                          Base API URL
                        </label>
                        <input
                          type="text"
                          value={addBaseUrl}
                          onChange={e => setAddBaseUrl(e.target.value)}
                          className="mt-1.5 w-full rounded-lg border border-slate-200 bg-white p-2.5 font-mono text-xs outline-none transition focus:border-rose-500 dark:border-slate-800 dark:bg-slate-800 dark:text-white"
                          placeholder={selectedTemplate.type === 'opencode-cli' ? 'auto — leave blank (service auto-discovered/started)' : 'https://api.openai.com/v1'}
                        />
                      </div>
                      <div>
                        <label className="block text-xs font-bold uppercase tracking-wider text-slate-700 dark:text-slate-300">
                          API Key
                        </label>
                        <input
                          type="password"
                          value={addApiKey}
                          onChange={e => setAddApiKey(e.target.value)}
                          className="mt-1.5 w-full rounded-lg border border-slate-200 bg-white p-2.5 font-mono text-xs outline-none transition focus:border-rose-500 dark:border-slate-800 dark:bg-slate-800 dark:text-white"
                          placeholder={selectedTemplate.type === 'opencode-cli' ? 'auto — leave blank (password auto-loaded)' : 'sk-... or provider secret token'}
                        />
                      </div>
                    </>
                  )}

                  {/* Antigravity Special Workflows */}
                  {selectedTemplate.type === 'antigravity' && (
                    <div className="space-y-4 pt-2">
                      <div className="rounded-xl border border-rose-300 bg-rose-50/50 p-4 dark:border-rose-900/50 dark:bg-rose-950/20">
                        <div className="flex items-center justify-between gap-3">
                          <div>
                            <div className="flex items-center gap-2">
                              <span className="flex h-5 w-5 items-center justify-center rounded-full bg-rose-600 text-[10px] font-bold text-white">1</span>
                              <h4 className="text-xs font-bold text-slate-900 dark:text-white">Auto-Import Local Antigravity (IDE & CLI)</h4>
                              <span className="rounded-full bg-emerald-500/10 px-2 py-0.5 text-[10px] font-semibold text-emerald-600 dark:text-emerald-400">Recommended</span>
                            </div>
                            <p className="mt-1 text-[11px] leading-relaxed text-slate-600 dark:text-slate-400">
                              Discovers Google Cloud Code Assist tokens from local IDE SQLite db and CLI configs.
                            </p>
                          </div>
                          <button
                            type="button"
                            onClick={handleImportLocalAntigravity}
                            className="flex items-center gap-1.5 rounded-lg bg-rose-600 px-3.5 py-1.5 text-xs font-semibold text-white shadow-xs transition hover:bg-rose-700"
                          >
                            <Zap className="h-3.5 w-3.5" />
                            <span>Run Auto-Import</span>
                          </button>
                        </div>
                      </div>

                      <div className="rounded-xl border border-slate-200 bg-slate-50/50 p-4 dark:border-slate-800 dark:bg-slate-800/40">
                        <div className="flex items-center gap-2">
                          <span className="flex h-5 w-5 items-center justify-center rounded-full bg-slate-600 text-[10px] font-bold text-white">2</span>
                          <h4 className="text-xs font-bold text-slate-900 dark:text-white">Manual Refresh Token</h4>
                        </div>
                        <input
                          type="password"
                          placeholder="1//0g... (Google OAuth refresh token)"
                          value={addRefreshToken}
                          onChange={e => setAddRefreshToken(e.target.value)}
                          className="mt-2.5 w-full rounded-lg border border-slate-200 bg-white p-2.5 font-mono text-xs outline-none dark:border-slate-800 dark:bg-slate-800 dark:text-white"
                        />
                      </div>
                    </div>
                  )}

                  {/* Kiro Special Workflows */}
                  {selectedTemplate.type === 'kiro' && (
                    <div className="space-y-4 pt-2">
                      <div className="rounded-xl border border-sky-300 bg-sky-50/50 p-4 dark:border-sky-900/50 dark:bg-sky-950/20">
                        <div className="flex items-center justify-between gap-3">
                          <div>
                            <div className="flex items-center gap-2">
                              <span className="flex h-5 w-5 items-center justify-center rounded-full bg-sky-600 text-[10px] font-bold text-white">1</span>
                              <h4 className="text-xs font-bold text-slate-900 dark:text-white">Auto-Import from Kiro CLI & SSO Cache</h4>
                            </div>
                            <p className="mt-1 text-[11px] leading-relaxed text-slate-600 dark:text-slate-400">
                              Reads Builder ID tokens from ~/.aws/sso/cache or Kiro SQLite token stores.
                            </p>
                          </div>
                          <button
                            type="button"
                            onClick={async () => { await handleImportLocalProvider('kiro'); }}
                            className="flex items-center gap-1.5 rounded-lg bg-sky-600 px-3.5 py-1.5 text-xs font-semibold text-white shadow-xs transition hover:bg-sky-700"
                          >
                            <Cloud className="h-3.5 w-3.5" />
                            <span>Import Kiro</span>
                          </button>
                        </div>
                      </div>

                      <div className="rounded-xl border border-slate-200 bg-slate-50/50 p-4 dark:border-slate-800 dark:bg-slate-800/40">
                        <div className="flex items-center gap-2">
                          <span className="flex h-5 w-5 items-center justify-center rounded-full bg-slate-600 text-[10px] font-bold text-white">2</span>
                          <h4 className="text-xs font-bold text-slate-900 dark:text-white">Manual Refresh Token & Profile ARN</h4>
                        </div>
                        <input
                          type="password"
                          placeholder="Kiro refresh token..."
                          value={addRefreshToken}
                          onChange={e => setAddRefreshToken(e.target.value)}
                          className="mt-2.5 w-full rounded-lg border border-slate-200 bg-white p-2.5 font-mono text-xs outline-none dark:border-slate-800 dark:bg-slate-800 dark:text-white"
                        />
                      </div>
                    </div>
                  )}

                  {renderPartnerOAuthBlock()}

                  {/* Action buttons */}
                  <div className="flex items-center justify-between border-t border-slate-200 pt-5 dark:border-slate-800">
                    <button
                      type="button"
                      onClick={() => setWizardStep(1)}
                      className="rounded-lg px-4 py-2 text-xs font-medium text-slate-600 hover:bg-slate-100 dark:text-slate-400 dark:hover:bg-slate-800"
                    >
                      Back
                    </button>
                    {(selectedTemplate.type !== 'kilocode' && selectedTemplate.type !== 'cline' && selectedTemplate.type !== 'commandcode') && (
                    <div className="flex items-center gap-2.5">
                      <button
                        type="button"
                        disabled={testingConnection}
                        onClick={async () => {
                          setTestingConnection(true);
                          setWizardTestResult(null);
                          try {
                            const res = await apiFetch('/api/providers/test-connection', {
                              method: 'POST',
                              headers: { 'Content-Type': 'application/json' },
                              body: JSON.stringify({
                                provider: addProvId,
                                type: selectedTemplate.type,
                                base_url: addBaseUrl,
                                api_key: addApiKey,
                                refresh_token: addRefreshToken,
                              })
                            }).then(r => r.json());
                            setWizardTestResult(res);
                            setWizardStep(3);
                          } catch (e: any) {
                            setWizardTestResult({ success: false, error: e.message });
                            setWizardStep(3);
                          } finally {
                            setTestingConnection(false);
                          }
                        }}
                        className="flex items-center gap-1.5 rounded-lg border border-slate-200 bg-white px-4 py-2 text-xs font-semibold text-slate-800 hover:bg-slate-50 dark:border-slate-800 dark:bg-slate-800 dark:text-slate-200 dark:hover:bg-slate-700"
                      >
                        <Zap className="h-3.5 w-3.5 text-rose-500" />
                        <span>{testingConnection ? 'Testing...' : 'Test Connection'}</span>
                      </button>
                      <button
                        type="button"
                        onClick={async () => {
                          try {
                            const res = await apiFetch('/api/providers/add', {
                              method: 'POST',
                              headers: { 'Content-Type': 'application/json' },
                              body: JSON.stringify({
                                id: addProvId,
                                type: selectedTemplate.type,
                                base_url: addBaseUrl,
                                api_key: addApiKey,
                                refresh_token: addRefreshToken
                              })
                            });
                            if (res.ok) {
                              showToast('Provider ' + addProvId + ' saved successfully!');
                              await fetchAllData();
                              setActiveTab('providers');
                            } else {
                              showToast('Save failed');
                            }
                          } catch (e: any) {
                            showToast('Error: ' + String(e.message));
                          }
                        }}
                        className="flex items-center gap-1.5 rounded-lg bg-rose-600 px-4 py-2 text-xs font-semibold text-white shadow-xs transition hover:bg-rose-700"
                      >
                        <span>Save & Enable</span>
                        <ChevronRight className="h-3.5 w-3.5" />
                      </button>
                    </div>
                    )}
                  </div>
                </div>
              </div>
            )}

            {/* STEP 3: VERIFY & FINISH */}
            {wizardStep === 3 && (
              <div className="mx-auto max-w-xl space-y-6">
                <div className="rounded-xl border border-slate-200 bg-white p-6 text-center dark:border-slate-800 dark:bg-slate-900 shadow-xs">
                  <div className={
                    (wizardTestResult?.status === 'ok' || wizardTestResult?.success)
                      ? 'mx-auto flex h-14 w-14 items-center justify-center rounded-full border border-emerald-500/20 bg-emerald-50 text-emerald-600 dark:bg-emerald-950/40 dark:text-emerald-400'
                      : 'mx-auto flex h-14 w-14 items-center justify-center rounded-full border border-rose-500/20 bg-rose-50 text-rose-600 dark:bg-rose-950/40 dark:text-rose-400'
                  }>
                    {(wizardTestResult?.status === 'ok' || wizardTestResult?.success) ? (
                      <CheckCircle className="h-7 w-7" />
                    ) : (
                      <XCircle className="h-7 w-7" />
                    )}
                  </div>

                  <h3 className="mt-4 text-lg font-bold text-slate-900 dark:text-white">
                    {(wizardTestResult?.status === 'ok' || wizardTestResult?.success) ? 'Connection Verified' : 'Verification Issue Detected'}
                  </h3>
                  <p className="mt-1 text-xs text-slate-500 dark:text-slate-400">
                    {(wizardTestResult?.status === 'ok' || wizardTestResult?.success)
                      ? 'Successfully validated upstream credentials with ' + String(wizardTestResult?.latency_ms || 24) + 'ms latency.'
                      : wizardTestResult?.error || 'Failed to authenticate with upstream endpoint.'}
                  </p>

                  {wizardTestResult?.models && wizardTestResult.models.length > 0 && (
                    <div className="mt-5 rounded-lg border border-slate-200 bg-slate-50 p-3 text-left dark:border-slate-800 dark:bg-slate-800/40">
                      <span className="block text-[10px] font-bold uppercase tracking-wider text-slate-500 dark:text-slate-400">
                        Discovered Upstream Models ({wizardTestResult.models.length})
                      </span>
                      <div className="mt-2 flex flex-wrap gap-1 max-h-32 overflow-y-auto">
                        {wizardTestResult.models.slice(0, 10).map((m: string) => (
                          <span key={m} className="rounded bg-white px-2 py-0.5 font-mono text-[10px] font-medium text-slate-700 shadow-2xs dark:bg-slate-800 dark:text-slate-300">
                            {m}
                          </span>
                        ))}
                      </div>
                    </div>
                  )}

                  <div className="mt-6 flex items-center justify-center gap-3">
                    <button
                      type="button"
                      onClick={() => setWizardStep(2)}
                      className="rounded-lg border border-slate-200 bg-white px-4 py-2 text-xs font-semibold text-slate-700 hover:bg-slate-50 dark:border-slate-800 dark:bg-slate-800 dark:text-slate-300 dark:hover:bg-slate-700"
                    >
                      Back to Edit
                    </button>
                    <button
                      type="button"
                      onClick={async () => {
                        try {
                          const res = await apiFetch('/api/providers/add', {
                            method: 'POST',
                            headers: { 'Content-Type': 'application/json' },
                            body: JSON.stringify({
                              id: addProvId,
                              type: selectedTemplate.type,
                              base_url: addBaseUrl,
                              api_key: addApiKey,
                              refresh_token: addRefreshToken
                            })
                          });
                          if (res.ok) {
                            showToast('Provider ' + addProvId + ' activated!');
                            await fetchAllData();
                            setActiveTab('providers');
                          } else {
                            showToast('Activation failed');
                          }
                        } catch (e: any) {
                          showToast('Error: ' + String(e.message));
                        }
                      }}
                      className="rounded-lg bg-rose-600 px-5 py-2 text-xs font-semibold text-white shadow-xs transition hover:bg-rose-700"
                    >
                      Save & Complete
                    </button>
                  </div>
                </div>
              </div>
            )}
          </div>
        )}

        {activeTab === 'providers' && (
          selectedProviderStudio && providers.find(p => p.id === selectedProviderStudio) ? (
            (() => {
              const studioProv = providers.find(p => p.id === selectedProviderStudio)!;
              const studioAccounts = studioProv.details?.accounts || [];
              const filteredStudioAccounts = studioAccounts.filter((acc) => {
                if (studioFilter === 'active' && acc.disabled) return false;
                if (studioFilter === 'error' && !acc.disabled) return false;
                if (studioFilter === 'banned' && !acc.disabled) return false;
                if (studioFilter === 'exhausted' && !acc.disabled) return false;

                if (studioSearch.trim()) {
                  const q = studioSearch.toLowerCase();
                  const matchId = acc.id.toLowerCase().includes(q);
                  const matchEmail = (acc.email || '').toLowerCase().includes(q);
                  const matchPool = (acc.pool || '').toLowerCase().includes(q);
                  const matchProj = (acc.project_id || '').toLowerCase().includes(q);
                  if (!matchId && !matchEmail && !matchPool && !matchProj) return false;
                }
                return true;
              });

              return (
                <div className="space-y-6">
                  {/* Breadcrumb & Navigation */}
                  <div className="flex flex-wrap items-center justify-between gap-4 border-b border-slate-200/80 pb-4 dark:border-slate-800/80">
                    <div>
                      <div className="flex items-center gap-1.5 font-mono text-[11px] text-slate-500 dark:text-slate-400">
                        <button
                          type="button"
                          onClick={() => { setSelectedProviderStudio(null); setActiveTab('overview'); }}
                          className="hover:text-slate-900 dark:hover:text-white transition"
                        >
                          Dashboard
                        </button>
                        <span>›</span>
                        <button
                          type="button"
                          onClick={() => setSelectedProviderStudio(null)}
                          className="hover:text-slate-900 dark:hover:text-white transition"
                        >
                          Providers
                        </button>
                        <span>›</span>
                        <span className="font-semibold text-slate-900 dark:text-slate-200 uppercase tracking-wide">
                          {studioProv.id === 'antigravity' ? 'Agy' : studioProv.id}
                        </span>
                      </div>

                      <button
                        type="button"
                        onClick={() => setSelectedProviderStudio(null)}
                        className="mt-2.5 flex items-center gap-1.5 text-xs font-semibold text-slate-600 hover:text-slate-900 dark:text-slate-400 dark:hover:text-white transition"
                      >
                        <ArrowLeft className="h-3.5 w-3.5" />
                        <span>Back to Providers</span>
                      </button>
                    </div>

                    <div className="flex items-center gap-2">
                      <button
                        type="button"
                        onClick={() => handleRemoveProvider(studioProv.id)}
                        className="flex items-center gap-1.5 rounded-lg border border-red-300 bg-white px-3.5 py-1.5 text-xs font-semibold text-red-600 shadow-2xs transition hover:bg-red-50 dark:border-red-900/50 dark:bg-slate-900 dark:text-red-400 dark:hover:bg-red-950/30"
                      >
                        <Trash2 className="h-3.5 w-3.5" />
                        <span>Remove Provider</span>
                      </button>
                      <button
                        type="button"
                        onClick={() => {
                          setWizardStep(1);
                          setActiveTab('connect-wizard');
                        }}
                        className="flex items-center gap-1.5 rounded-lg bg-rose-600 px-3.5 py-1.5 text-xs font-semibold text-white shadow-2xs transition hover:bg-rose-700"
                      >
                        <Plus className="h-3.5 w-3.5" />
                        <span>Connect Provider</span>
                        <span className="font-mono text-xs">↗</span>
                      </button>
                    </div>
                  </div>

                  {/* Provider Studio Title Header */}
                  <div className="flex items-center gap-4">
                    <div className="flex h-14 w-14 shrink-0 items-center justify-center rounded-2xl border border-slate-200/80 bg-gradient-to-br from-amber-500/10 via-rose-500/10 to-indigo-500/10 text-slate-900 shadow-xs dark:border-slate-800 dark:from-amber-500/20 dark:via-rose-500/20 dark:to-indigo-500/20 dark:text-white">
                      <ProviderBadgeIcon id={studioProv.id} className="h-7 w-7 text-amber-500 dark:text-amber-400" />
                    </div>
                    <div>
                      <div className="flex items-center gap-2.5">
                        <h1 className="text-2xl font-bold tracking-tight text-slate-900 dark:text-white">
                          {studioProv.id === 'antigravity' ? 'Antigravity CLI' : (studioProv.label || studioProv.id)}
                        </h1>
                        <button
                          type="button"
                          onClick={() => openEditProviderModal(studioProv)}
                          title="Edit base URL"
                          aria-label="Edit base URL"
                          className="rounded-lg p-1.5 text-slate-400 transition hover:bg-slate-100 hover:text-slate-700 dark:hover:bg-slate-800 dark:hover:text-slate-200"
                        >
                          <Edit3 className="h-4 w-4" />
                        </button>
                        <button
                          type="button"
                          onClick={() => openCloneProviderModal(studioProv)}
                          title="Clone this provider"
                          className="flex items-center gap-1.5 rounded-lg px-2 py-1.5 text-[11px] font-semibold text-slate-500 transition hover:bg-slate-100 hover:text-slate-700 dark:text-slate-400 dark:hover:bg-slate-800 dark:hover:text-slate-200"
                        >
                          <Copy className="h-3.5 w-3.5" />
                          <span>Clone</span>
                        </button>
                        <a
                          href={studioProv.details?.base_url || '#'}
                          target="_blank"
                          rel="noreferrer"
                          className="text-amber-600 hover:text-amber-700 dark:text-amber-400 dark:hover:text-amber-300"
                          title="Open upstream console"
                        >
                          <ExternalLink className="h-4 w-4" />
                        </a>
                      </div>
                      <p className="font-mono text-xs text-slate-500 dark:text-slate-400 mt-0.5">
                        {studioAccounts.length} connection{studioAccounts.length !== 1 ? 's' : ''}
                      </p>
                    </div>
                  </div>

                  {/* Card 1: Multi-account routing Override */}
                  <div className="rounded-xl border border-slate-200 bg-white p-5 shadow-xs dark:border-slate-800/90 dark:bg-[#12131A]">
                    <h3 className="text-sm font-bold text-slate-900 dark:text-white">Multi-account routing</h3>
                    <p className="mt-0.5 text-xs text-slate-500 dark:text-slate-400">
                      Override global account strategy for this provider (9router parity).
                    </p>

                    <div className="mt-4">
                      <label className="block text-xs font-semibold text-slate-700 dark:text-slate-300 mb-1.5">
                        Account strategy
                      </label>
                      <div className="relative">
                        <select
                          value={studioProv.details?.strategy || 'inherit'}
                          onChange={(e) => handleStrategyChange(studioProv.id, e.target.value)}
                          className="w-full appearance-none rounded-lg border border-slate-200 bg-white px-3.5 py-2.5 text-xs font-medium text-slate-900 shadow-2xs transition focus:border-rose-500 focus:outline-none dark:border-slate-800 dark:bg-slate-900/90 dark:text-white"
                        >
                          <option value="inherit">Inherit global default</option>
                          <option value="priority">Priority Failover with Auto-Cooldown</option>
                          <option value="round_robin">Round Robin</option>
                          <option value="weighted">Weighted Distribution</option>
                          <option value="lowest_latency">Lowest Latency First</option>
                        </select>
                        <ChevronDown className="pointer-events-none absolute right-3.5 top-1/2 h-4 w-4 -translate-y-1/2 text-slate-400" />
                      </div>
                    </div>
                  </div>

                  {/* Card 2: Connections Section */}
                  <div className="space-y-4">
                    {/* Toolbar */}
                    <div className="flex flex-wrap items-center justify-between gap-4">
                      <div className="flex items-center gap-2.5">
                        <h2 className="text-base font-bold text-slate-900 dark:text-white">Connections</h2>
                        <span className="flex items-center gap-1.5 rounded-full border border-slate-200 bg-slate-100 px-2.5 py-0.5 text-[11px] font-mono font-medium text-slate-600 dark:border-slate-800 dark:bg-slate-900 dark:text-slate-400">
                          <Globe className="h-3 w-3 text-slate-500 dark:text-slate-400" />
                          <span>Provider Proxy</span>
                        </span>
                      </div>

                      <div className="flex flex-wrap items-center gap-2">
                        <button
                          type="button"
                          onClick={() => setActiveTab('settings')}
                          className="flex items-center gap-1.5 rounded-lg border border-slate-200 bg-white px-3 py-1.5 text-xs font-semibold text-slate-700 shadow-2xs hover:bg-slate-50 dark:border-slate-800 dark:bg-slate-900 dark:text-slate-300 dark:hover:bg-slate-800"
                          title="Configure egress proxies in Settings"
                        >
                          <Shuffle className="h-3.5 w-3.5 text-slate-400" />
                          <span>Egress Proxies</span>
                        </button>

                        <button
                          type="button"
                          disabled={syncingModels}
                          onClick={() => handleSyncProviderModels(studioProv.id)}
                          className="flex items-center gap-1.5 rounded-lg border border-slate-200 bg-white px-3 py-1.5 text-xs font-semibold text-slate-700 shadow-2xs hover:bg-slate-50 dark:border-slate-800 dark:bg-slate-900 dark:text-slate-300 dark:hover:bg-slate-800 disabled:opacity-50"
                          title="Fetch the latest models from the provider endpoint (removes models no longer reported)"
                        >
                          <RefreshCw className={`h-3.5 w-3.5 ${syncingModels ? 'animate-spin text-rose-500' : 'text-slate-400'}`} />
                          <span>Sync Models</span>
                        </button>

                        <button
                          type="button"
                          disabled={testingAllAccounts}
                          onClick={() => handleTestAllAccounts(studioProv.id)}
                          className="flex items-center gap-1.5 rounded-lg border border-slate-200 bg-white px-3 py-1.5 text-xs font-semibold text-slate-700 shadow-2xs hover:bg-slate-50 dark:border-slate-800 dark:bg-slate-900 dark:text-slate-300 dark:hover:bg-slate-800 disabled:opacity-50"
                        >
                          {testingAllAccounts ? (
                            <RefreshCw className="h-3.5 w-3.5 animate-spin text-rose-500" />
                          ) : (
                            <Play className="h-3.5 w-3.5 text-slate-400" />
                          )}
                          <span>Test All</span>
                        </button>

                        <button
                          type="button"
                          onClick={() => setReorderMode(!reorderMode)}
                          className={`flex items-center gap-1.5 rounded-lg border px-3 py-1.5 text-xs font-semibold transition shadow-2xs ${
                            reorderMode
                              ? 'border-rose-500 bg-rose-500/10 text-rose-600 dark:text-rose-400'
                              : 'border-slate-200 bg-white text-slate-700 hover:bg-slate-50 dark:border-slate-800 dark:bg-slate-900 dark:text-slate-300 dark:hover:bg-slate-800'
                          }`}
                        >
                          <ArrowUpDown className="h-3.5 w-3.5 text-slate-400" />
                          <span>Reorder</span>
                        </button>

                        <button
                          type="button"
                          onClick={() => {
                            setAddAccountModalProvider(studioProv.id);
                            setNewAccId(`${studioProv.id}-acc-${studioAccounts.length + 1}`);
                            setNewAccEmail('');
                            setNewAccApiKey('');
                            setNewAccRefreshToken('');
                            setShowAddAccountModal(true);
                          }}
                          className="flex items-center gap-1.5 rounded-lg bg-rose-600 px-3.5 py-1.5 text-xs font-semibold text-white shadow-2xs hover:bg-rose-700 transition"
                        >
                          <Plus className="h-3.5 w-3.5" />
                          <span>Add</span>
                        </button>
                      </div>
                    </div>

                    {/* Filter bar: selection, search, status pills */}
                    <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-slate-200/80 bg-white p-3 dark:border-slate-800/80 dark:bg-[#12131A]">
                      <div className="flex flex-wrap items-center gap-3">
                        <label className="flex items-center gap-2 cursor-pointer text-xs font-medium text-slate-600 dark:text-slate-400 select-none">
                          <input
                            type="checkbox"
                            checked={studioAccounts.length > 0 && studioAccounts.every(a => selectedAccounts[a.id])}
                            onChange={(e) => {
                              const checked = e.target.checked;
                              const next: Record<string, boolean> = {};
                              if (checked) {
                                studioAccounts.forEach(a => { next[a.id] = true; });
                              }
                              setSelectedAccounts(next);
                            }}
                            className="rounded border-slate-300 text-rose-600 focus:ring-0 dark:border-slate-700 dark:bg-slate-800"
                          />
                          <span>{studioAccounts.length} accounts</span>
                        </label>

                        <div className="relative">
                          <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-slate-400" />
                          <input
                            type="text"
                            placeholder="Search accounts..."
                            value={studioSearch}
                            onChange={(e) => setStudioSearch(e.target.value)}
                            className="w-48 sm:w-64 rounded-lg border border-slate-200 bg-slate-50/50 pl-8 pr-3 py-1.5 text-xs text-slate-900 placeholder-slate-400 focus:border-rose-500 focus:bg-white focus:outline-none dark:border-slate-800 dark:bg-slate-900/60 dark:text-white dark:placeholder-slate-500 dark:focus:bg-slate-900"
                          />
                        </div>
                      </div>

                      <div className="flex flex-wrap items-center gap-1 font-sans text-xs">
                        {[
                          { id: 'all', label: 'All' },
                          { id: 'active', label: 'Active' },
                          { id: 'error', label: 'Error' },
                          { id: 'banned', label: 'Banned' },
                          { id: 'exhausted', label: 'Credits Exhausted' },
                        ].map(filter => (
                          <button
                            key={filter.id}
                            type="button"
                            onClick={() => setStudioFilter(filter.id as any)}
                            className={`rounded-md px-3 py-1 text-xs font-medium transition ${
                              studioFilter === filter.id
                                ? 'bg-rose-600 text-white shadow-2xs'
                                : 'text-slate-600 hover:text-slate-900 dark:text-slate-400 dark:hover:text-white'
                            }`}
                          >
                            {filter.label}
                          </button>
                        ))}
                      </div>
                    </div>

                    {/* Connection Rows */}
                    <div className="space-y-2">
                      {filteredStudioAccounts.map((acc, idx) => {
                        const isMasked = privacyMasks[acc.id] !== false; // default masked
                        const latency = accountLatencies[acc.id];
                        const isSelected = !!selectedAccounts[acc.id];
                        const isKeyRow = !!acc.is_key; // synthetic provider-level key row: no per-account actions

                        return (
                          <div
                            key={acc.id}
                            className={`flex flex-wrap items-center justify-between gap-3.5 rounded-xl border p-4 text-xs transition duration-150 ${
                              acc.disabled
                                ? 'border-slate-200 bg-slate-50/60 text-slate-400 dark:border-slate-800/60 dark:bg-[#12131A]/60'
                                : 'border-slate-200 bg-white dark:border-slate-800 dark:bg-[#14161F] hover:border-slate-300 dark:hover:border-slate-700 shadow-2xs'
                            }`}
                          >
                            {/* Left Column: selection, order, lock, identifier, status, badges */}
                            <div className="flex flex-wrap items-center gap-3">
                              <input
                                type="checkbox"
                                checked={isSelected}
                                onChange={(e) => {
                                  setSelectedAccounts(prev => ({ ...prev, [acc.id]: e.target.checked }));
                                }}
                                className="rounded border-slate-300 text-rose-600 focus:ring-0 dark:border-slate-700 dark:bg-slate-800"
                              />

                              <div className="flex flex-col -space-y-1">
                                <button
                                  type="button"
                                  disabled={idx === 0}
                                  onClick={() => handleMoveAccount(studioProv.id, acc.id, 'up')}
                                  className="text-slate-400 hover:text-slate-700 dark:hover:text-slate-200 disabled:opacity-20"
                                >
                                  <ChevronUp className="h-3 w-3" />
                                </button>
                                <button
                                  type="button"
                                  disabled={idx === filteredStudioAccounts.length - 1}
                                  onClick={() => handleMoveAccount(studioProv.id, acc.id, 'down')}
                                  className="text-slate-400 hover:text-slate-700 dark:hover:text-slate-200 disabled:opacity-20"
                                >
                                  <ChevronDown className="h-3 w-3" />
                                </button>
                              </div>

                              <button
                                type="button"
                                onClick={() => {
                                  setPrivacyMasks(prev => ({ ...prev, [acc.id]: !isMasked }));
                                }}
                                className="text-slate-400 hover:text-slate-600 dark:hover:text-slate-300"
                                title={isMasked ? 'Reveal full email' : 'Mask privacy'}
                              >
                                {isMasked ? <Lock className="h-3.5 w-3.5" /> : <Unlock className="h-3.5 w-3.5 text-amber-500" />}
                              </button>

                              <span className="font-mono text-xs font-semibold text-slate-900 dark:text-slate-100">
                                {isMasked ? maskIdentifier(acc.email || acc.id) : (acc.email || acc.id)}
                              </span>

                              {/* Status Pill */}
                              <span className={`inline-flex items-center gap-1.5 rounded-full px-2.5 py-0.5 font-mono text-[11px] font-semibold ${
                                acc.disabled
                                  ? 'border border-amber-500/20 bg-amber-500/10 text-amber-600 dark:text-amber-400'
                                  : 'border border-emerald-500/20 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400'
                              }`}>
                                <span className={`h-1.5 w-1.5 rounded-full ${acc.disabled ? 'bg-amber-400' : 'bg-emerald-500 animate-pulse'}`} />
                                <span>{acc.disabled ? 'disabled' : 'connected'}</span>
                              </span>

                              {/* Cooldown & Priority Rank Pill */}
                              <span className="inline-flex items-center gap-1 rounded-md border border-amber-500/30 bg-amber-500/10 px-2 py-0.5 font-mono text-[11px] font-medium text-amber-600 dark:text-amber-400">
                                <AlertTriangle className="h-3 w-3" />
                                <span>~27m #{idx + 1}</span>
                              </span>

                              {/* Feature Chips */}
                              <div className="flex items-center gap-1.5 font-mono text-[10px]">
                                <span className="flex items-center gap-1 rounded border border-slate-200 bg-slate-50 px-1.5 py-0.5 text-slate-600 dark:border-slate-800 dark:bg-slate-900 dark:text-slate-400">
                                  <Shield className="h-2.5 w-2.5 text-slate-400" />
                                  <span>Unprotected</span>
                                </span>

                                <button
                                  type="button"
                                  onClick={() => setActiveTab('quota')}
                                  className="flex items-center gap-1 rounded border border-sky-500/20 bg-sky-500/10 px-1.5 py-0.5 text-sky-600 hover:bg-sky-500/20 dark:text-sky-400"
                                  title="View quota metrics"
                                >
                                  <Eye className="h-2.5 w-2.5 text-sky-500" />
                                  <span>Quota</span>
                                </button>

                                <button
                                  type="button"
                                  disabled={syncingModels}
                                  onClick={() => handleSyncProviderModels(studioProv.id)}
                                  title="Sync models from provider endpoint"
                                  className="flex items-center gap-1 rounded border border-slate-200 bg-slate-50 px-1.5 py-0.5 text-slate-500 hover:bg-slate-100 disabled:opacity-50 dark:border-slate-800 dark:bg-slate-900 dark:text-slate-400 dark:hover:bg-slate-800"
                                >
                                  <RefreshCw className={`h-2.5 w-2.5 ${syncingModels ? 'animate-spin' : ''}`} />
                                  <span>Sync</span>
                                </button>

                                <span className="flex h-5 w-5 items-center justify-center rounded border border-emerald-500/20 bg-emerald-500/10 text-emerald-500" title="Proxy mapped">
                                  <Globe className="h-3 w-3" />
                                </span>

                                <span className="flex h-5 w-5 items-center justify-center rounded border border-slate-200 bg-slate-50 text-slate-400 dark:border-slate-800 dark:bg-slate-900" title="Key stored">
                                  <Key className="h-3 w-3" />
                                </span>
                              </div>
                            </div>

                            {/* Right Column: Actions */}
                            <div className="flex items-center gap-2.5">
                              <button
                                type="button"
                                onClick={() => handleTestPing(studioProv.id, acc.id)}
                                className="flex items-center gap-1 rounded-lg border border-slate-200 bg-white px-2.5 py-1 text-xs font-semibold text-slate-700 shadow-2xs hover:bg-slate-50 dark:border-slate-700 dark:bg-slate-800 dark:text-slate-200 dark:hover:bg-slate-700"
                              >
                                <RefreshCw className="h-3 w-3 text-slate-400" />
                                <span>{latency ? `${latency}ms` : 'Retest'}</span>
                              </button>

                              {/* Token Short / Active Toggle (provider-level key rows cannot be toggled per account) */}
                              {!isKeyRow && (
                                <div className="flex items-center gap-2">
                                  <span className="font-mono text-[11px] font-semibold text-amber-600 dark:text-amber-400">
                                    {acc.disabled ? 'Token Short' : 'Token Active'}
                                  </span>
                                  <button
                                    type="button"
                                    onClick={() => handleToggleAccount(studioProv.id, acc.id)}
                                    className={`relative inline-flex h-5 w-9 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none ${
                                      acc.disabled ? 'bg-slate-300 dark:bg-slate-700' : 'bg-rose-600'
                                    }`}
                                  >
                                    <span
                                      className={`pointer-events-none inline-block h-4 w-4 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out ${
                                        acc.disabled ? 'translate-x-0' : 'translate-x-4'
                                      }`}
                                    />
                                  </button>
                                </div>
                              )}
                              {isKeyRow && (
                                <span className="rounded border border-slate-200 bg-slate-50 px-1.5 py-0.5 font-mono text-[10px] text-slate-500 dark:border-slate-800 dark:bg-slate-900 dark:text-slate-400" title="Provider-level API key">
                                  provider key
                                </span>
                              )}

                              <button
                                type="button"
                                onClick={() => showToast(`Proxy profile assigned to ${acc.id}`)}
                                className="rounded-lg p-1 text-slate-400 hover:text-slate-600 dark:hover:text-slate-200"
                                title="Proxy Assignment"
                              >
                                <User className="h-3.5 w-3.5" />
                              </button>

                              {!isKeyRow && (
                                <button
                                  type="button"
                                  onClick={() => openEditAccountModal(studioProv.id, acc)}
                                  className="rounded-lg p-1 text-slate-400 hover:text-slate-600 dark:hover:text-slate-200"
                                  title="Edit account details"
                                >
                                  <Edit3 className="h-3.5 w-3.5" />
                                </button>
                              )}

                              <button
                                type="button"
                                onClick={() => showToast(`Network proxy configured for ${acc.id}`)}
                                className="rounded-lg p-1 text-slate-400 hover:text-slate-600 dark:hover:text-slate-200"
                                title="Network and Proxy Settings"
                              >
                                <Globe className="h-3.5 w-3.5" />
                              </button>

                              {!isKeyRow && (
                                <button
                                  type="button"
                                  onClick={() => handleDeleteAccount(studioProv.id, acc.id)}
                                  className="rounded-lg p-1 text-slate-400 hover:text-rose-600 transition"
                                  title="Delete Connection"
                                >
                                  <Trash2 className="h-3.5 w-3.5" />
                                </button>
                              )}
                            </div>
                          </div>
                        );
                      })}

                      {filteredStudioAccounts.length === 0 && (
                        <div className="rounded-xl border border-dashed border-slate-300 p-8 text-center text-xs text-slate-500 dark:border-slate-800 dark:text-slate-400">
                          No connections match current filter or search criteria.
                        </div>
                      )}
                    </div>
                  </div>
                </div>
              );
            })()
          ) : (
            <div className="space-y-6">
              <div className="flex flex-wrap items-center justify-between gap-4 border-b border-slate-200 pb-4 dark:border-slate-800">
                <div>
                  <div className="flex items-center gap-2 text-[10px] font-mono uppercase tracking-widest text-slate-500 dark:text-slate-400">
                    <span className="text-rose-600 dark:text-rose-400 font-bold">▪ 02</span>
                    <span>/</span>
                    <span>UPSTREAM POOLS</span>
                  </div>
                  <h2 className="mt-1 text-xl font-bold tracking-tight text-slate-900 dark:text-white">Providers & Account Pools</h2>
                  <p className="mt-0.5 text-xs text-slate-600 dark:text-slate-400">Granular multi-account failover, quota pooling, and zero-downtime health monitors</p>
                </div>
                <div className="flex items-center gap-2">
                  <button
                    type="button"
                    onClick={syncAllProviders}
                    disabled={syncingAll}
                    className="flex items-center gap-1.5 rounded-lg bg-sky-600 px-3.5 py-1.5 text-xs font-semibold text-white shadow-2xs transition hover:bg-sky-700 disabled:opacity-50 disabled:cursor-not-allowed"
                  >
                    <RefreshCw className="h-3.5 w-3.5" />
                    <span>Sync All</span>
                    {syncingAll && <span className="h-3.5 w-3.5 animate-spin border-2 border-white/50 border-t-white rounded-full" />}
                  </button>
                  <button
                    type="button"
                    onClick={() => {
                      setWizardStep(1);
                      setActiveTab('connect-wizard');
                    }}
                    className="flex items-center gap-1.5 rounded-lg bg-rose-600 px-3.5 py-1.5 text-xs font-semibold text-white shadow-2xs transition hover:bg-rose-700"
                  >
                    <Plus className="h-3.5 w-3.5" />
                    <span>Connect Provider</span>
                    <span className="font-mono text-xs">↗</span>
                  </button>
                </div>
              </div>

              {/* Providers Filter & Sorting Toolbar */}
              <div className="liquid-card p-3.5 flex flex-wrap items-center justify-between gap-3">
                <div className="flex flex-wrap items-center gap-1.5">
                  <button
                    onClick={() => setProviderFilter('all')}
                    className={`rounded-lg px-3 py-1.5 text-xs font-semibold transition ${
                      providerFilter === 'all'
                        ? 'bg-rose-600 text-white shadow-xs'
                        : 'text-slate-600 dark:text-slate-400 hover:bg-slate-100 dark:hover:bg-slate-800'
                    }`}
                  >
                    All ({providers.length})
                  </button>
                  <button
                    onClick={() => setProviderFilter('active')}
                    className={`flex items-center gap-1.5 rounded-lg px-3 py-1.5 text-xs font-semibold transition ${
                      providerFilter === 'active'
                        ? 'bg-emerald-600 text-white shadow-xs'
                        : 'text-emerald-600 dark:text-emerald-400 hover:bg-emerald-500/10'
                    }`}
                  >
                    <span className="h-1.5 w-1.5 rounded-full bg-emerald-400" />
                    <span>Active ({providers.filter(p => p.status === 'active' || p.status === 'ok').length})</span>
                  </button>
                  <button
                    onClick={() => setProviderFilter('has_accounts')}
                    className={`rounded-lg px-3 py-1.5 text-xs font-semibold transition ${
                      providerFilter === 'has_accounts'
                        ? 'bg-sky-600 text-white shadow-xs'
                        : 'text-sky-600 dark:text-sky-400 hover:bg-sky-500/10'
                    }`}
                  >
                    With Accounts ({providers.filter(p => (p.details?.accounts?.length || p.details?.accounts_count || 0) > 0).length})
                  </button>
                </div>

                <div className="flex items-center gap-2">
                  <div className="flex items-center gap-1.5">
                    <ArrowUpDown className="h-3.5 w-3.5 text-slate-400" />
                    <select
                      value={providerSortBy}
                      onChange={(e) => setProviderSortBy(e.target.value as any)}
                      className="rounded-lg border border-slate-200 dark:border-slate-800 bg-white dark:bg-slate-900 px-2.5 py-1 text-xs text-slate-700 dark:text-slate-300 focus:outline-hidden"
                    >
                      <option value="accounts">Sort: Most Accounts First</option>
                      <option value="name">Sort: Name (A-Z)</option>
                    </select>
                  </div>
                </div>
              </div>

              <div className="space-y-4">
                {filteredProviders.length === 0 && (
                  <div className="liquid-card p-12 text-center">
                    <Search className="mx-auto h-8 w-8 text-slate-400" />
                    <h3 className="mt-3 text-sm font-semibold text-slate-900 dark:text-white">No providers match filters</h3>
                    <p className="mt-1 text-xs text-slate-500">Search by provider ID, label, account email, or served model name.</p>
                    <button
                      onClick={() => {
                        setProviderFilter('all');
                        setSearchQuery('');
                      }}
                      className="mt-4 rounded-lg bg-rose-600 px-3.5 py-1.5 text-xs font-semibold text-white hover:bg-rose-700"
                    >
                      Reset Filters
                    </button>
                  </div>
                )}

                {filteredProviders.map(p => {
                  const accCount = p.details?.accounts_count ?? p.details?.accounts?.length ?? 1;
                  const pType = p.details?.type || 'openai';
                  const providerDisabled = !!p.details?.disabled || p.status === 'disabled';

                  return (
                    <div
                      key={p.id}
                      className={`group rounded-xl border border-slate-200 bg-white dark:border-slate-800 dark:bg-slate-900 shadow-xs overflow-hidden transition-all duration-200 hover:-translate-y-0.5 hover:border-rose-500/40 hover:shadow-md dark:hover:border-rose-500/40 dark:hover:shadow-rose-950/20 ${providerDisabled ? 'opacity-60' : ''}`}
                    >
                      <div className="flex flex-wrap items-center justify-between gap-4 p-5">
                        <div
                          className="flex items-center gap-3.5 cursor-pointer"
                          onClick={() => setSelectedProviderStudio(p.id)}
                        >
                          <div className="flex h-10 w-10 items-center justify-center rounded-xl border border-slate-200 bg-slate-100 text-slate-800 dark:border-slate-800 dark:bg-slate-800 dark:text-slate-200 group-hover:border-rose-500/50 transition">
                            <ProviderBadgeIcon id={p.id} className="h-5 w-5 text-slate-700 dark:text-slate-300 group-hover:text-rose-500 transition" />
                          </div>
                          <div>
                            <div className="flex items-center gap-2">
                              <h3 className="font-bold text-slate-900 dark:text-white text-sm group-hover:text-rose-500 transition">
                                {p.id === 'antigravity' ? 'Antigravity CLI' : (p.label || p.id)}
                              </h3>
                              <span className="rounded border border-slate-200 bg-slate-100 px-1.5 py-0.5 font-mono text-[10px] uppercase text-slate-700 dark:border-slate-700 dark:bg-slate-800 dark:text-slate-300">
                                {pType}
                              </span>
                              {providerDisabled && (
                                <span className="rounded-full border border-amber-500/30 bg-amber-500/10 px-2 py-0.5 font-mono text-[10px] font-semibold text-amber-600 dark:text-amber-400">
                                  disabled
                                </span>
                              )}
                            </div>
                            <span className="font-mono text-xs text-slate-500 dark:text-slate-400">
                              {p.details?.base_url || 'Internal OAuth Token Provider'}
                            </span>
                          </div>
                        </div>

                        <div className="flex items-center gap-3">
                          <div className="flex items-center gap-2" title={providerDisabled ? 'Provider disabled in routing' : 'Provider enabled in routing'}>
                            <span className="font-mono text-[11px] font-semibold text-slate-500 dark:text-slate-400">
                              {providerDisabled ? 'Disabled' : 'Enabled'}
                            </span>
                            <button
                              type="button"
                              role="switch"
                              aria-checked={!providerDisabled}
                              aria-label={`Toggle provider ${p.id}`}
                              onClick={() => handleToggleProviderDisabled(p.id, providerDisabled)}
                              className={`relative inline-flex h-5 w-9 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none ${
                                providerDisabled ? 'bg-slate-300 dark:bg-slate-700' : 'bg-rose-600'
                              }`}
                            >
                              <span
                                className={`pointer-events-none inline-block h-4 w-4 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out ${
                                  providerDisabled ? 'translate-x-0' : 'translate-x-4'
                                }`}
                              />
                            </button>
                          </div>
                          <span className="flex items-center gap-1.5 rounded-full border border-emerald-500/20 bg-emerald-500/10 px-2.5 py-1 font-mono text-xs font-semibold text-emerald-700 dark:text-emerald-400">
                            <span className="h-1.5 w-1.5 rounded-full bg-emerald-500" />
                            {accCount} Connection{accCount !== 1 ? 's' : ''}
                          </span>

                          <button
                            type="button"
                            onClick={() => handleTestPing(p.id)}
                            className="flex items-center gap-1 rounded-lg border border-slate-200 bg-slate-50 px-3 py-1.5 text-xs font-semibold text-slate-800 transition hover:border-rose-500 hover:text-rose-600 dark:border-slate-700 dark:bg-slate-800 dark:text-slate-200 dark:hover:border-rose-400"
                          >
                            <Zap className="h-3 w-3 text-rose-600 dark:text-rose-400" />
                            <span>Ping</span>
                          </button>

                          <button
                            type="button"
                            onClick={() => {
                              setPlaygroundModel(p.id === 'kiro' ? 'kiro/claude-sonnet-4.5' : p.id === 'antigravity' ? 'antigravity/claude-sonnet-4-6' : `${p.id}/default`);
                              setActiveTab('playground');
                            }}
                            className="flex items-center gap-1 rounded-lg border border-slate-200 bg-slate-50 px-3 py-1.5 text-xs font-semibold text-slate-800 transition hover:border-rose-500 hover:text-rose-600 dark:border-slate-700 dark:bg-slate-800 dark:text-slate-200 dark:hover:border-rose-400"
                          >
                            <Play className="h-3 w-3" />
                            <span>Playground</span>
                          </button>

                          <button
                            type="button"
                            onClick={() => setSelectedProviderStudio(p.id)}
                            className="flex items-center gap-1.5 rounded-lg bg-rose-600 px-3.5 py-1.5 text-xs font-semibold text-white shadow-2xs hover:bg-rose-700 transition"
                          >
                            <span>Manage Connections</span>
                            <ArrowRight className="h-3.5 w-3.5" />
                          </button>
                        </div>
                      </div>
                    </div>
                  );
                })}
              </div>
            </div>
          )
        )}

        {/* TAB: COMBOS STUDIO */}
        {activeTab === 'combos' && (
          <div className="space-y-6">
            <div className="flex flex-wrap items-center justify-between gap-4">
              <div>
                <h2 className="text-base font-semibold tracking-tight">Combos Studio & Failover Cascades</h2>
                <p className="text-xs text-slate-500 dark:text-slate-400">Autonomous waterfall failover chains across multiple upstream AI accounts</p>
              </div>
              <button
                onClick={() => {
                  setEditingComboName('');
                  setNewComboName('');
                  setNewComboStrategy('failover');
                  setComboSteps([
                    { provider: 'antigravity', model: providerModels('antigravity')[0] || '' },
                    { provider: 'kiro', model: providerModels('kiro')[0] || '' },
                  ]);
                  setShowNewComboModal(true);
                }}
                className="flex items-center gap-1.5 rounded-xl bg-rose-600 hover:bg-rose-700 px-3.5 py-2 text-xs font-semibold text-white shadow-md shadow-blue-500/20 "
              >
                <Plus className="h-3.5 w-3.5" />
                <span>Create Combo</span>
              </button>
            </div>

            <div className="grid grid-cols-1 gap-4 md:grid-cols-2">
              {filteredCombos.length === 0 && (
                <div className="col-span-full liquid-card p-12 text-center">
                  <Search className="mx-auto h-8 w-8 text-slate-400" />
                  <h3 className="mt-3 text-sm font-semibold text-slate-900 dark:text-white">No combos match &ldquo;{searchQuery}&rdquo;</h3>
                  <p className="mt-1 text-xs text-slate-500">Search by combo name, strategy, target provider, or target model.</p>
                  <button
                    onClick={() => setSearchQuery('')}
                    className="mt-4 rounded-lg bg-rose-600 px-3.5 py-1.5 text-xs font-semibold text-white hover:bg-rose-700"
                  >
                    Clear search filter
                  </button>
                </div>
              )}

              {filteredCombos.map(c => {
                const targets = c.targets || [];
                const strategy = c.strategy || 'failover';
                return (
                  <div key={c.name} className="liquid-card p-5">
                    <div className="flex items-center justify-between">
                      <div className="flex items-center gap-2.5">
                        <div className="flex h-8 w-8 items-center justify-center rounded-xl bg-purple-500/10 font-mono text-sm font-bold text-purple-600 dark:text-purple-400">
                          
                        </div>
                        <div>
                          <h3 className="font-mono text-sm font-semibold">{c.name}</h3>
                          <span className="text-[11px] text-slate-400 dark:text-slate-500">{strategy} strategy</span>
                        </div>
                      </div>
                      <div className="flex items-center gap-2">
                        <span className="rounded-full bg-purple-50 px-2 py-0.5 font-mono text-[11px] font-medium text-purple-600 dark:bg-purple-950/40 dark:text-purple-400">
                          {targets.length} targets
                        </span>
                        <button
                          onClick={() => handleDuplicateCombo(c.name)}
                          disabled={duplicatingComboName === c.name}
                          className="rounded-lg p-1 text-slate-400 dark:text-slate-500 hover:text-rose-600 disabled:opacity-50 disabled:cursor-not-allowed"
                          title="Duplicate Combo"
                        >
                          <Copy className="h-3.5 w-3.5" />
                        </button>
                        <button
                          onClick={() => {
                            setEditingComboName(c.name);
                            setNewComboName(c.name);
                            setNewComboStrategy(strategy);
                            setComboSteps(targets.map((t: any) => ({ provider: t.provider_id, model: t.model })));
                            setShowNewComboModal(true);
                          }}
                          className="rounded-lg p-1 text-slate-400 dark:text-slate-500 hover:text-rose-600"
                          title="Edit Combo"
                        >
                          <Edit3 className="h-3.5 w-3.5" />
                        </button>
                        <button
                          onClick={() => handleDeleteCombo(c.name)}
                          className="rounded-lg p-1 text-slate-400 dark:text-slate-500 hover:text-red-600"
                          title="Delete Combo"
                        >
                          <Trash2 className="h-3.5 w-3.5" />
                        </button>
                      </div>
                    </div>

                    <div className="mt-4 space-y-2 rounded-xl bg-slate-100/80 dark:bg-slate-800/60 p-3 font-mono text-xs dark:bg-slate-800/70">
                      <div className="text-[10px] font-semibold uppercase tracking-wider text-slate-400 dark:text-slate-500">
                        Cascade Waterfall Order:
                      </div>
                      <div className="space-y-1.5">
                        {targets.map((t: any, i: number) => {
                          const isNestedCombo = t.provider_id === 'combo' || combos.some(c => c.name === t.model);
                          return (
                            <div key={i} className="flex items-center gap-2 text-slate-700 dark:text-slate-300">
                              <span className="flex h-4 w-4 items-center justify-center rounded-full bg-slate-200 dark:bg-slate-700 text-[10px] font-bold text-slate-600 dark:text-slate-400">
                                {i + 1}
                              </span>
                              {isNestedCombo ? (
                                <span className="inline-flex items-center gap-1 rounded bg-purple-500/15 px-1.5 py-0.5 text-[10px] font-bold text-purple-600 dark:text-purple-400">
                                  <Layers className="h-2.5 w-2.5" />
                                  COMBO
                                </span>
                              ) : (
                                <span className="font-semibold text-slate-900 dark:text-white">{providerLabel(t.provider_id)}</span>
                              )}
                              <span className="text-slate-400 dark:text-slate-500">/</span>
                              <span className={isNestedCombo ? "font-bold text-purple-700 dark:text-purple-300" : ""}>{t.model}</span>
                            </div>
                          );
                        })}
                      </div>
                    </div>

                    <div className="mt-5 flex items-center justify-end gap-2">
                      <button
                        onClick={() => {
                          setPlaygroundModel(c.name);
                          setActiveTab('playground');
                        }}
                        className="flex items-center gap-1.5 rounded-xl bg-rose-600 hover:bg-rose-700 px-3.5 py-1.5 text-xs font-medium text-white transition "
                      >
                        <Play className="h-3 w-3" /> Test in Playground
                      </button>
                    </div>
                  </div>
                );
              })}
            </div>
          </div>
        )}

        {/* TAB: RADAR CATALOG */}
        {activeTab === 'catalog' && (
          <div className="space-y-4">
            <div className="flex flex-wrap items-center justify-between gap-4">
              <div>
                <h2 className="text-base font-semibold tracking-tight">Radar Model Catalog</h2>
                <p className="text-xs text-slate-500 dark:text-slate-400">Live indexed models stored in SQLite with real-time upstream sync</p>
              </div>

              {/* Search Filter */}
              <div className="flex flex-wrap items-center gap-2">
                <input
                  type="text"
                  placeholder="Filter models..."
                  value={catalogSearchQuery}
                  onChange={(e) => setCatalogSearchQuery(e.target.value)}
                  className="rounded-lg border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-900 px-3 py-1.5 text-xs text-slate-900 dark:text-white placeholder-slate-400 focus:outline-none focus:ring-2 focus:ring-rose-500/20 w-48"
                />

                {/* Provider Filter Tabs (from actual catalog data) */}
                <div className="flex flex-wrap gap-1 rounded-xl bg-slate-200/60 dark:bg-slate-800/60 p-1 text-xs dark:bg-slate-800/50">
                  {['all', ...catalogProviders].map(prov => (
                    <button
                      key={prov}
                      onClick={() => setCatalogFilterProvider(prov)}
                      className={`rounded-lg px-2.5 py-1 font-mono transition ${
                        catalogFilterProvider === prov
                          ? 'bg-white font-semibold text-slate-900 dark:text-white shadow-xs dark:bg-slate-700 dark:text-white'
                          : 'text-slate-500 dark:text-slate-400 hover:text-slate-900 dark:text-white dark:hover:text-white'
                      }`}
                    >
                      {prov}
                    </button>
                  ))}
                </div>
              </div>
            </div>

            <div className="liquid-card overflow-hidden">
              <div className="overflow-x-auto">
                <table className="w-full text-left text-xs">
                  <thead className="bg-slate-50 dark:bg-slate-800/40 font-mono text-slate-400 dark:text-slate-500 dark:bg-slate-800/40">
                    <tr>
                      <th className="p-3.5">Model Name</th>
                      <th className="p-3.5">Provider</th>
                      <th className="p-3.5">P50 Latency</th>
                      <th className="p-3.5">P99 Latency</th>
                      <th className="p-3.5">Status</th>
                      <th className="p-3.5 text-right">Actions</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-black/[0.04] dark:divide-white/[0.04]">
                    {filteredCatalog.map((item, idx) => (
                      <tr key={idx} className="hover:bg-black/[0.02] dark:hover:bg-white/[0.02]">
                        <td className="p-3.5 font-mono font-semibold text-slate-900 dark:text-white">
                          {item.model}
                        </td>
                        <td className="p-3.5 font-mono text-slate-500 dark:text-slate-400">{item.provider}</td>
                        <td className="p-3.5 font-mono text-slate-500 dark:text-slate-400">{item.latencyP50 || 180}ms</td>
                        <td className="p-3.5 font-mono text-slate-500 dark:text-slate-400">{item.latencyP99 || 540}ms</td>
                        <td className="p-3.5">
                          <span className="rounded-full bg-emerald-500/10 px-2 py-0.5 font-mono text-[10px] font-medium text-emerald-600 dark:text-emerald-400">
                            {item.status || 'online'}
                          </span>
                        </td>
                        <td className="p-3.5 text-right">
                          <button
                            onClick={() => {
                              setPlaygroundModel(item.id || (item.provider && item.model ? `${item.provider}/${item.model}` : item.model));
                              setActiveTab('playground');
                            }}
                            className="rounded-lg border border-slate-200 bg-slate-50 dark:border-slate-700 dark:bg-slate-800 text-slate-800 dark:text-slate-200 px-2.5 py-1 font-mono text-[11px] font-medium text-rose-600 dark:text-rose-400 hover:bg-blue-100 "
                          >
                            Playground
                          </button>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </div>
          </div>
        )}

        {/* TAB: ROLLING QUOTA */}
        {activeTab === 'quota' && (
          <div className="space-y-6">
            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-4">
              <div className="liquid-card p-5">
                <span className="text-xs text-slate-500 dark:text-slate-400">Monitored Accounts</span>
                <div className="mt-1 font-mono text-2xl font-bold">{quotas?.providers?.length || 7}</div>
                <span className="text-[11px] text-emerald-600 dark:text-emerald-400">100% active</span>
              </div>
              <div className="liquid-card p-5">
                <span className="text-xs text-slate-500 dark:text-slate-400">Rolling Window Status</span>
                <div className="mt-1 font-mono text-2xl font-bold text-emerald-600 dark:text-emerald-400">Healthy</div>
                <span className="text-[11px] text-slate-400 dark:text-slate-500">Zero rate-limit backoffs</span>
              </div>
              <div className="liquid-card p-5">
                <span className="text-xs text-slate-500 dark:text-slate-400">Pre-emptive Failover</span>
                <div className="mt-1 font-mono text-2xl font-bold text-rose-600 dark:text-rose-400 dark:text-blue-400">Armed</div>
                <span className="text-[11px] text-slate-400 dark:text-slate-500">Auto-rotates at 5% cap</span>
              </div>
              <div className="liquid-card p-5">
                <span className="text-xs text-slate-500 dark:text-slate-400">Active Model Catalog</span>
                <div className="mt-1 font-mono text-2xl font-bold">{catalog.length || 148}</div>
                <span className="text-[11px] text-slate-400 dark:text-slate-500">Models synced in SQLite</span>
              </div>
            </div>

            <div className="grid grid-cols-1 gap-4 md:grid-cols-2 lg:grid-cols-3">
              {(quotas?.providers || []).map((qp: any, idx: number) => {
                const remPct = Math.round(qp.quota?.percentRemaining ?? 100);
                const isUnlimited = qp.quota?.unlimited ?? false;
                const cd = qp.quota?.resetCountdown || (isUnlimited ? 'Unlimited (pay-as-you-go)' : 'Ready (idle)');
                return (
                  <div key={idx} className="liquid-card p-5">
                    <div className="flex items-center justify-between">
                      <div>
                        <h4 className="font-semibold text-slate-900 dark:text-white">{qp.name || qp.provider}</h4>
                        <span className="font-mono text-xs text-slate-400 dark:text-slate-500">{qp.provider}</span>
                      </div>
                      <span className={`rounded-full px-2 py-0.5 font-mono text-[11px] font-medium ${
                        isUnlimited ? 'border border-slate-200 bg-slate-50 dark:border-slate-700 dark:bg-slate-800 text-slate-800 dark:text-slate-2000/10 text-rose-600 dark:text-rose-400' : 'bg-emerald-500/10 text-emerald-600'
                      }`}>
                        {isUnlimited ? 'Pay-as-you-go' : 'Active'}
                      </span>
                    </div>

                    <div className="mt-4">
                      {(() => {
                        const wins = qp.quota?.windows || {};
                        const segs = [
                          { key: 'fiveHour', label: '5h', color: 'bg-sky-500' },
                          { key: 'weekly', label: 'Weekly', color: 'bg-violet-500' },
                          { key: 'monthly', label: 'Monthly', color: 'bg-amber-500' },
                        ].filter(s => wins[s.key]);
                        if (segs.length === 0) {
                          return (
                            <>
                              <div className="flex justify-between text-xs text-slate-500 dark:text-slate-400">
                                <span>5h Rolling Session</span>
                                <span className="font-semibold text-slate-800 dark:text-slate-200">{remPct}% left</span>
                              </div>
                              <div className="mt-1.5 h-2 w-full overflow-hidden rounded-full bg-slate-200 dark:bg-slate-700 dark:bg-slate-800">
                                <div className="h-full rounded-full bg-emerald-500 transition-all" style={{ width: `${remPct}%` }} />
                              </div>
                            </>
                          );
                        }
                        return (
                          <div className="flex gap-2">
                            {segs.map(s => {
                              const w = wins[s.key];
                              const pct = Math.round(w.remainingPercentage ?? 0);
                              const detail = w.totalValue ? `${w.usedValue ?? 0}/${w.totalValue}` : `${w.usedValue ?? 0}`;
                              return (
                                <div key={s.key} className="min-w-0 flex-1">
                                  <div className="flex justify-between text-[10px] text-slate-500 dark:text-slate-400">
                                    <span className="truncate">{s.label}</span>
                                    <span className="font-mono">{pct}%</span>
                                  </div>
                                  <div className="mt-1 h-2 w-full overflow-hidden rounded-full bg-slate-200 dark:bg-slate-700">
                                    <div className={`h-full rounded-full ${s.color} transition-all`} style={{ width: `${pct}%` }} />
                                  </div>
                                  <div className="mt-0.5 truncate font-mono text-[9px] text-slate-400 dark:text-slate-500" title={detail}>{detail}</div>
                                </div>
                              );
                            })}
                          </div>
                        );
                      })()}
                      <div className="mt-2 flex justify-between text-[11px] text-slate-400 dark:text-slate-500">
                        <span>Countdown to Reset:</span>
                        <span className="font-mono font-medium">{cd}</span>
                      </div>
                    </div>
                  </div>
                );
              })}
            </div>
          </div>
        )}

        {/* TAB: TRAFFIC INSPECTOR WITH LOG DRAWER */}
        {activeTab === 'traffic' && (
          <div className="space-y-4">
            <div className="flex items-center justify-between">
              <div>
                <h2 className="text-base font-semibold tracking-tight">Real-Time Traffic Stream</h2>
                <p className="text-xs text-slate-500 dark:text-slate-400">Click any request row to inspect full headers, tokens, and response payloads</p>
              </div>
            </div>

            <div className="liquid-card overflow-hidden">
              <div className="overflow-x-auto">
                <table className="w-full text-left text-xs">
                  <thead className="bg-slate-50 dark:bg-slate-800/40 font-mono text-slate-400 dark:text-slate-500 dark:bg-slate-800/40">
                    <tr>
                      <th className="p-3.5">Model</th>
                      <th className="p-3.5">Tokens</th>
                      <th className="p-3.5">Latency</th>
                      <th className="p-3.5">Status</th>
                      <th className="p-3.5">Timestamp</th>
                      <th className="p-3.5 text-right">Action</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-black/[0.04] dark:divide-white/[0.04]">
                    {filteredTrafficLogs.length === 0 ? (
                      <tr>
                        <td colSpan={6} className="p-8 text-center text-xs text-slate-400">
                          {searchQuery ? `No request logs match "${searchQuery}"` : 'No traffic recorded yet. Make a request via :8128 to see live metrics.'}
                        </td>
                      </tr>
                    ) : (
                      filteredTrafficLogs.slice(0, 40).map((log, i) => (
                        <tr
                          key={i}
                          onClick={() => setInspectingLog(log)}
                          className="cursor-pointer hover:bg-black/[0.02] dark:hover:bg-white/[0.02]"
                        >
                          <td className="p-3.5 font-mono font-semibold text-slate-800 dark:text-slate-200">
                            <span title={log.provider ? `${log.provider} · requested ${log.model || 'unknown'}` : undefined}>{log.actual_model || log.model || 'unknown'}</span>
                            {log.provider && <span className="ml-1.5 rounded bg-slate-100 px-1 py-0.5 text-[10px] font-medium text-slate-500 dark:bg-slate-800 dark:text-slate-400">{log.provider}</span>}
                          </td>
                          <td className="p-3.5 font-mono text-slate-500 dark:text-slate-400">{(log.tokens || ((log.input_tokens || 0) + (log.output_tokens || 0)) || log.total_tokens || 0)} tok</td>
                          <td className="p-3.5 font-mono text-slate-500 dark:text-slate-400">
                            <div>{(log.latency_ms || log.duration_ms || 0)}ms</div>
                            {(log.ttfb_ms || 0) > 0 && (
                              <div className="text-[10px] text-slate-400 dark:text-slate-500">TTFB {log.ttfb_ms}ms</div>
                            )}
                          </td>
                          <td className="p-3.5">
                            {(() => {
                              const sc = log.status_code || log.status || 200;
                              const isErr = sc >= 400;
                              const label = isErr ? (sc === 429 ? '429 RATE LIMIT' : `${sc} ERROR`) : `${sc} OK`;
                              return (
                                <span className={`rounded-full px-2 py-0.5 font-mono text-[10px] font-semibold ${
                                  isErr ? 'bg-rose-500/10 text-rose-600 dark:text-rose-400' : 'bg-emerald-500/10 text-emerald-600 dark:text-emerald-400'
                                }`}>
                                  {label}
                                </span>
                              );
                            })()}
                          </td>
                          <td className="p-3.5 text-slate-400 dark:text-slate-500">{new Date(log.created_at || log.timestamp || Date.now()).toLocaleTimeString()}</td>
                          <td className="p-3.5 text-right">
                            <button
                              onClick={(e) => {
                                e.stopPropagation();
                                handleReplayLog(log.id || `req_${i}`);
                              }}
                              className="flex items-center gap-1 rounded-lg border border-slate-200 dark:border-slate-800 px-2.5 py-1 text-[11px] font-medium text-slate-700 dark:text-slate-300 hover:bg-slate-100 dark:bg-slate-800 dark:border-slate-800 dark:text-neutral-300 dark:hover:bg-neutral-800 ml-auto"
                            >
                              <RotateCcw className="h-3 w-3" /> Replay
                            </button>
                          </td>
                        </tr>
                      ))
                    )}
                  </tbody>
                </table>
              </div>
            </div>
          </div>
        )}

        {/* TAB: AGENT FLEET */}
        {activeTab === 'fleet' && (
          <div className="space-y-5">
            {/* Header & Subtitle */}
            <div className="flex flex-col gap-1 sm:flex-row sm:items-center sm:justify-between">
              <div>
                <h2 className="text-base font-semibold tracking-tight">AI Agent Fleet & CLI Integrations</h2>
                <p className="text-xs text-slate-500 dark:text-slate-400">
                  Inspect config files on disk, fine-tune models, or disconnect agents in 1-click
                </p>
              </div>
              <div className="flex items-center gap-2">
                <span className="inline-flex items-center gap-1.5 rounded-full bg-emerald-500/10 px-3 py-1 text-xs font-semibold text-emerald-600 dark:text-emerald-400 border border-emerald-500/20">
                  <span className="h-2 w-2 rounded-full bg-emerald-500 animate-pulse" />
                  {connectedFleetCount} Active GoRoute {connectedFleetCount === 1 ? 'Target' : 'Targets'}
                </span>
                <button
                  onClick={fetchAllData}
                  className="flex items-center gap-1.5 rounded-xl border border-slate-200 dark:border-slate-800 bg-white dark:bg-slate-900 px-3 py-1.5 text-xs font-semibold text-slate-700 dark:text-slate-200 hover:border-slate-300 transition"
                  title="Rescan host filesystem and CLI binaries"
                >
                  <RefreshCw className={`h-3.5 w-3.5 ${loading ? 'animate-spin' : ''}`} />
                  <span>Rescan</span>
                </button>
              </div>
            </div>

            {/* Filter & Sorting Controls Toolbar */}
            <div className="liquid-card p-3.5 flex flex-wrap items-center justify-between gap-3">
              {/* Status Filter Chips */}
              <div className="flex flex-wrap items-center gap-1.5">
                <button
                  onClick={() => setFleetStatusFilter('all')}
                  className={`rounded-lg px-3 py-1.5 text-xs font-semibold transition ${
                    fleetStatusFilter === 'all'
                      ? 'bg-rose-600 text-white shadow-xs'
                      : 'text-slate-600 dark:text-slate-400 hover:bg-slate-100 dark:hover:bg-slate-800'
                  }`}
                >
                  All ({cliAgents.length})
                </button>
                <button
                  onClick={() => setFleetStatusFilter('connected')}
                  className={`flex items-center gap-1.5 rounded-lg px-3 py-1.5 text-xs font-semibold transition ${
                    fleetStatusFilter === 'connected'
                      ? 'bg-emerald-600 text-white shadow-xs'
                      : 'text-emerald-600 dark:text-emerald-400 hover:bg-emerald-500/10'
                  }`}
                >
                  <span className="h-1.5 w-1.5 rounded-full bg-emerald-400" />
                  <span>Connected ({connectedFleetCount})</span>
                </button>
                <button
                  onClick={() => setFleetStatusFilter('detected')}
                  className={`rounded-lg px-3 py-1.5 text-xs font-semibold transition ${
                    fleetStatusFilter === 'detected'
                      ? 'bg-sky-600 text-white shadow-xs'
                      : 'text-sky-600 dark:text-sky-400 hover:bg-sky-500/10'
                  }`}
                >
                  Detected ({detectedFleetCount})
                </button>
                <button
                  onClick={() => setFleetStatusFilter('not_installed')}
                  className={`rounded-lg px-3 py-1.5 text-xs font-semibold transition ${
                    fleetStatusFilter === 'not_installed'
                      ? 'bg-slate-700 text-white shadow-xs'
                      : 'text-slate-500 dark:text-slate-400 hover:bg-slate-100 dark:hover:bg-slate-800'
                  }`}
                >
                  Not Installed ({notInstalledFleetCount})
                </button>
              </div>

              {/* Category & Sorting Controls */}
              <div className="flex items-center gap-2">
                {/* Category selector */}
                <div className="flex items-center gap-1.5">
                  <Filter className="h-3.5 w-3.5 text-slate-400" />
                  <select
                    value={fleetCategoryFilter}
                    onChange={(e) => setFleetCategoryFilter(e.target.value)}
                    className="rounded-lg border border-slate-200 dark:border-slate-800 bg-white dark:bg-slate-900 px-2.5 py-1 text-xs text-slate-700 dark:text-slate-300 focus:outline-hidden"
                  >
                    <option value="all">All Categories</option>
                    <option value="code">Code CLI & IDE</option>
                    <option value="autonomous">Autonomous Agents</option>
                    <option value="acp">ACP / Protocol</option>
                  </select>
                </div>

                {/* Sort selector */}
                <div className="flex items-center gap-1.5">
                  <ArrowUpDown className="h-3.5 w-3.5 text-slate-400" />
                  <select
                    value={fleetSortBy}
                    onChange={(e) => setFleetSortBy(e.target.value as any)}
                    className="rounded-lg border border-slate-200 dark:border-slate-800 bg-white dark:bg-slate-900 px-2.5 py-1 text-xs text-slate-700 dark:text-slate-300 focus:outline-hidden"
                  >
                    <option value="status">Status (Connected First)</option>
                    <option value="name">Name (A-Z)</option>
                    <option value="category">Category</option>
                  </select>
                </div>
              </div>
            </div>

            {/* Grid of Agent Cards */}
            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-3">
              {filteredCliAgents.length === 0 && (
                <div className="col-span-full liquid-card p-12 text-center">
                  <Search className="mx-auto h-8 w-8 text-slate-400" />
                  <h3 className="mt-3 text-sm font-semibold text-slate-900 dark:text-white">
                    No agents match current filters
                  </h3>
                  <p className="mt-1 text-xs text-slate-500">
                    Try changing your status filter or clearing search query.
                  </p>
                  <button
                    onClick={() => {
                      setFleetStatusFilter('all');
                      setFleetCategoryFilter('all');
                      setSearchQuery('');
                    }}
                    className="mt-4 rounded-lg bg-rose-600 px-3.5 py-1.5 text-xs font-semibold text-white hover:bg-rose-700"
                  >
                    Reset All Filters
                  </button>
                </div>
              )}

              {filteredCliAgents.map(agent => (
                <div
                  key={agent.id}
                  className={`liquid-card flex flex-col justify-between p-5 transition ${
                    agent.configured
                      ? 'border-emerald-500/40 bg-emerald-500/5 dark:border-emerald-500/30 dark:bg-emerald-500/5'
                      : ''
                  }`}
                >
                  <div>
                    {/* Top row: Name & Status badge */}
                    <div className="flex items-center justify-between">
                      <div className="flex items-center gap-2.5">
                        <div className={`rounded-xl p-2 ${
                          agent.configured
                            ? 'bg-emerald-500/10 text-emerald-600 dark:text-emerald-400'
                            : 'bg-rose-500/10 text-rose-500'
                        }`}>
                          <Terminal className="h-4 w-4" />
                        </div>
                        <div>
                          <h4 className="font-semibold text-slate-900 dark:text-white">{agent.name}</h4>
                          <span className="font-mono text-[11px] text-slate-400 dark:text-slate-500">{agent.id}</span>
                        </div>
                      </div>

                      {agent.configured ? (
                        <span className="flex items-center gap-1.5 rounded-full bg-emerald-500/10 px-2.5 py-0.5 font-mono text-[10px] font-semibold text-emerald-600 dark:text-emerald-400 border border-emerald-500/20">
                          <span className="h-1.5 w-1.5 rounded-full bg-emerald-500 animate-pulse" />
                          Connected
                        </span>
                      ) : agent.detected ? (
                        <span className="rounded-full bg-sky-500/10 px-2.5 py-0.5 font-mono text-[10px] font-semibold text-sky-600 dark:text-sky-400 border border-sky-500/20">
                          Detected
                        </span>
                      ) : (
                        <span className="rounded-full bg-slate-200/60 dark:bg-slate-800/60 px-2.5 py-0.5 font-mono text-[10px] font-medium text-slate-400 dark:text-slate-500">
                          Not installed
                        </span>
                      )}
                    </div>

                    <p className="mt-3 text-xs leading-relaxed text-slate-500 dark:text-slate-400">
                      {agent.description}
                    </p>

                    {/* Settings file path badge (clickable to inspect) */}
                    <button
                      type="button"
                      onClick={() => openAgentInspectModal(agent, 'config')}
                      className="mt-3 w-full flex items-center justify-between rounded-lg bg-slate-100/80 dark:bg-slate-800/60 p-2 font-mono text-[10px] text-slate-600 dark:text-slate-400 hover:border-slate-300 dark:hover:border-slate-700 hover:text-rose-600 transition text-left"
                      title="Click to view & edit raw configuration file"
                    >
                      <span className="truncate">{agent.settings_file}</span>
                      <FileCode className="h-3 w-3 shrink-0 ml-1 text-slate-400" />
                    </button>
                  </div>

                  {/* Bottom action row */}
                  <div className="mt-4 flex items-center justify-between border-t border-slate-200 dark:border-slate-800 pt-3">
                    <a
                      href={agent.docs_url}
                      target="_blank"
                      rel="noopener noreferrer"
                      className="flex items-center gap-1 text-[11px] text-slate-500 dark:text-slate-400 hover:text-rose-600 dark:hover:text-rose-400 transition"
                    >
                      <span>Docs</span>
                      <ExternalLink className="h-3 w-3" />
                    </a>

                    <div className="flex items-center gap-1.5">
                      {agent.configured ? (
                        <>
                          <button
                            onClick={() => openAgentInspectModal(agent, 'config')}
                            className="flex items-center gap-1 rounded-xl border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-2.5 py-1 text-xs font-semibold text-slate-700 dark:text-slate-200 hover:border-emerald-400 hover:text-emerald-600 transition shadow-xs"
                            title="Inspect & edit live configuration on host"
                          >
                            <FileCode className="h-3.5 w-3.5 text-emerald-500" />
                            <span>Inspect & Edit</span>
                          </button>

                          <button
                            onClick={() => handleDisconnectAgent(agent.id)}
                            className="flex items-center gap-1 rounded-xl border border-rose-200 dark:border-rose-900/40 bg-rose-500/10 px-2.5 py-1 text-xs font-semibold text-rose-600 dark:text-rose-400 hover:bg-rose-500/20 transition"
                            title="Disconnect GoRoute and restore original settings"
                          >
                            <Unlink className="h-3.5 w-3.5" />
                            <span>Disconnect</span>
                          </button>
                        </>
                      ) : (
                        <>
                          <button
                            onClick={() => openAgentInspectModal(agent, 'config')}
                            className="flex items-center gap-1 rounded-xl border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-2.5 py-1 text-xs font-semibold text-slate-700 dark:text-slate-200 hover:border-rose-400 hover:text-rose-600 transition shadow-xs"
                            title="Inspect configuration file path & details"
                          >
                            <FileCode className="h-3.5 w-3.5 text-slate-400" />
                            <span>Inspect</span>
                          </button>

                          <button
                            onClick={() => handleConfigureCli(agent.id)}
                            disabled={!agent.detected}
                            className={`rounded-xl px-3 py-1 text-xs font-semibold transition ${
                              agent.detected
                                ? 'bg-rose-600 hover:bg-rose-700 text-white shadow-xs'
                                : 'cursor-not-allowed bg-slate-200 dark:bg-slate-700 text-slate-400 dark:text-slate-500'
                            }`}
                          >
                            Quick Connect
                          </button>
                        </>
                      )}
                    </div>
                  </div>
                </div>
              ))}
            </div>
          </div>
        )}

        {/* TAB: SETTINGS & RESILIENCY HUB */}
        {activeTab === 'apikeys' && (
          <ApiKeysPanel apiFetch={apiFetch} showToast={showToast} />
        )}

        {activeTab === 'settings' && (
          <div className="space-y-6">
            <div className="flex items-center justify-between">
              <div>
                <h2 className="text-base font-semibold tracking-tight">Gateway Settings & Resiliency Hub</h2>
                <p className="text-xs text-slate-500 dark:text-slate-400">Configure global model aliases, thinking token budgets, proactive refresh, and database backups</p>
              </div>
            </div>

            <AccountSettingsPanel
              apiFetch={apiFetch}
              showToast={showToast}
              currentUsername={currentUser}
              onCredentialsChanged={handleCredentialsChanged}
            />

            <ProxySettingsPanel
              providers={providers.map(p => p.id)}
              apiFetch={apiFetch}
              showToast={showToast}
            />

            <ConfigTransferPanel
              apiFetch={apiFetch}
              showToast={showToast}
              onImported={fetchAllData}
            />

            <div className="grid grid-cols-1 gap-6 lg:grid-cols-2">
              {/* OmniRoute Sync & Cooldown Actions */}
              <div className="liquid-card p-6">
                <h3 className="text-sm font-semibold tracking-tight">OmniRoute Synchronization</h3>
                <p className="mt-1 text-xs text-slate-500 dark:text-slate-400">
                  Import credentials, OAuth accounts, and combos directly from local OmniRoute storage.sqlite with pure Go AES-256-GCM.
                </p>

                <div className="mt-5 flex flex-wrap gap-3">
                  <button
                    onClick={handleSyncFromOmniRoute}
                    className="flex items-center gap-2 rounded-xl bg-rose-600 hover:bg-rose-700 px-4 py-2.5 text-xs font-semibold text-white shadow-md shadow-blue-500/20 "
                  >
                    <RefreshCw className="h-3.5 w-3.5" />
                    <span>Sync All from OmniRoute</span>
                  </button>

                  <button
                    onClick={handleResetCooldowns}
                    className="flex items-center gap-2 rounded-xl border border-slate-200 dark:border-slate-800 bg-white px-4 py-2.5 text-xs font-semibold text-slate-700 dark:text-slate-300 hover:bg-slate-50 dark:bg-slate-800/40 dark:border-slate-800 dark:bg-slate-800 dark:text-neutral-200"
                  >
                    <Power className="h-3.5 w-3.5 text-emerald-500" />
                    <span>Reset All Cooldowns</span>
                  </button>
                </div>

                <div className="mt-6 border-t border-slate-200 dark:border-slate-800 pt-4 dark:border-slate-800">
                  <h4 className="text-xs font-semibold">Proactive Token Refresh Scheduler</h4>
                  <p className="text-[11px] text-slate-400 dark:text-slate-500">Refreshes Kiro AWS Q and Antigravity tokens before expiration.</p>
                  <div className="mt-2 flex items-center gap-2 font-mono text-xs text-emerald-600 dark:text-emerald-400">
                    <span className="pulse-indicator" /> Running every 3 minutes in background
                  </div>
                </div>
              </div>

              {/* Thinking Budget Slider */}
              <div className="liquid-card p-6">
                <h3 className="text-sm font-semibold tracking-tight">Thinking Token Budget</h3>
                <p className="mt-1 text-xs text-slate-500 dark:text-slate-400">
                  Control thinking budget tokens for reasoning models (Claude 3.7 Sonnet Thinking, Gemini 2.0 Flash Thinking, DeepSeek R1).
                </p>

                <div className="mt-6">
                  <div className="flex justify-between text-xs">
                    <span className="text-slate-500 dark:text-slate-400">Budget Limit:</span>
                    <span className="font-mono font-bold">{thinkingBudget > 0 ? `${thinkingBudget} tokens` : 'Pass-through (disabled)'}</span>
                  </div>
                  <input
                    type="range"
                    min="0"
                    max="64000"
                    step="1024"
                    value={thinkingBudget}
                    onChange={e => setThinkingBudget(parseInt(e.target.value))}
                    className="mt-3 w-full"
                  />
                  <div className="mt-2 flex justify-between text-[10px] font-mono text-slate-400 dark:text-slate-500">
                    <span>0 (Passthrough)</span>
                    <span>16,384</span>
                    <span>32,768</span>
                    <span>64,000</span>
                  </div>

                  <button
                    onClick={async () => {
                      try {
                        const res = await apiFetch('/api/settings/thinking-budget', {
                          method: 'PUT',
                          headers: { 'Content-Type': 'application/json' },
                          body: JSON.stringify({ budget: thinkingBudget })
                        });
                        if (res.ok) showToast('Thinking budget updated!');
                      } catch (e: any) {
                        showToast(`Update error: ${e.message}`);
                      }
                    }}
                    className="mt-4 rounded-xl bg-neutral-900 px-4 py-2 text-xs font-semibold text-white dark:bg-white dark:text-slate-900 dark:text-white"
                  >
                    Save Budget
                  </button>
                </div>
              </div>

              {/* Model Aliases Manager */}
              <div className="liquid-card col-span-full p-6">
                <div className="flex items-center justify-between border-b border-slate-200 dark:border-slate-800 pb-4 dark:border-slate-800">
                  <div>
                    <h3 className="text-sm font-semibold tracking-tight">Model Aliases Mapping</h3>
                    <p className="text-xs text-slate-500 dark:text-slate-400">Map custom names or IDE models to target models or combo cascades</p>
                  </div>
                  <button
                    onClick={() => setShowAliasModal(true)}
                    className="flex items-center gap-1.5 rounded-xl bg-rose-600 hover:bg-rose-700 px-3.5 py-1.5 text-xs font-semibold text-white shadow-xs "
                  >
                    <Plus className="h-3 w-3" />
                    <span>Add Alias</span>
                  </button>
                </div>

                <div className="mt-4 grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-3">
                  {Object.entries(aliases).map(([fromModel, toModel]) => (
                    <div key={fromModel} className="flex items-center justify-between rounded-xl border border-slate-200 dark:border-slate-800 p-3 text-xs dark:border-slate-800">
                      <div>
                        <div className="font-mono font-semibold text-slate-900 dark:text-white">{fromModel}</div>
                        <div className="mt-0.5 font-mono text-[11px] text-slate-400 dark:text-slate-500">→ {toModel}</div>
                      </div>
                      <button
                        onClick={async () => {
                          await apiFetch(`/api/settings/model-aliases?alias=${fromModel}`, { method: 'DELETE' });
                          showToast(`Deleted alias ${fromModel}`);
                          fetchAllData();
                        }}
                        className="rounded-lg p-1 text-slate-400 dark:text-slate-500 hover:text-red-600"
                      >
                        <Trash2 className="h-3.5 w-3.5" />
                      </button>
                    </div>
                  ))}
                  {Object.keys(aliases).length === 0 && (
                    <div className="col-span-full rounded-xl border border-dashed border-neutral-300 p-6 text-center text-xs text-slate-400 dark:text-slate-500 dark:border-neutral-700">
                      No custom model aliases configured. Click 'Add Alias' to create one!
                    </div>
                  )}
                </div>
              </div>
            </div>
          </div>
        )}

        {/* TAB: PLAYGROUND */}
        {activeTab === 'playground' && (
          <div className="liquid-card grid grid-cols-1 overflow-hidden md:grid-cols-2">
            <div className="border-r border-slate-200 dark:border-slate-800 p-6 dark:border-slate-800">
              <h3 className="mb-4 text-sm font-semibold tracking-tight">Interactive Prompt Studio</h3>
              <div className="mb-4">
                <label className="text-xs font-medium text-slate-500 dark:text-slate-400">Target Model / Cascade Combo:</label>
                <input
                  type="text"
                  list="playground-model-list"
                  value={playgroundModel}
                  onChange={e => setPlaygroundModel(e.target.value)}
                  placeholder="type to filter models or combos…"
                  autoComplete="off"
                  className="mt-1.5 w-full rounded-xl border border-slate-200 dark:border-slate-800 bg-white p-3 font-mono text-xs outline-none dark:border-slate-800 dark:bg-slate-800"
                />
                <datalist id="playground-model-list">
                  {combos.map((c: any) => (
                    <option key={`combo/${c.name}`} value={c.name}>{c.name}{c.strategy ? ` (${c.strategy})` : ''}</option>
                  ))}
                  {catalog.length > 0 ? (
                    providers
                      .filter((p: any) => providerModels(p.id).length > 0)
                      .flatMap((p: any) => providerModels(p.id).map(m => (
                        <option key={`${p.id}/${m}`} value={`${p.id}/${m}`}>{p.id}/{m}</option>
                      )))
                  ) : (
                    <>
                      <option value="deepseek-r1">deepseek-r1</option>
                      <option value="claude-3-7-sonnet">claude-3-7-sonnet</option>
                      <option value="claude-3-5-sonnet">claude-3-5-sonnet</option>
                      <option value="gpt-4o">gpt-4o</option>
                      <option value="gemini-2.5-flash">gemini-2.5-flash</option>
                      <option value="deepseek-chat">deepseek-chat</option>
                    </>
                  )}
                </datalist>
              </div>

              <div>
                <label className="text-xs font-medium text-slate-500 dark:text-slate-400">User Prompt:</label>
                <textarea
                  rows={8}
                  value={playgroundPrompt}
                  onChange={e => setPlaygroundPrompt(e.target.value)}
                  className="mt-1.5 w-full rounded-xl border border-slate-200 dark:border-slate-800 bg-white p-3 font-mono text-xs outline-none dark:border-slate-800 dark:bg-slate-800"
                />
              </div>

              <button
                onClick={handleSendPlayground}
                disabled={playgroundLoading}
                className="mt-5 flex w-full items-center justify-center gap-2 rounded-xl bg-rose-600 hover:bg-rose-700 py-3 text-xs font-semibold text-white shadow-md shadow-blue-500/20 transition "
              >
                {playgroundLoading ? <RefreshCw className="h-4 w-4 animate-spin" /> : <Send className="h-4 w-4" />}
                <span>{playgroundLoading ? 'Dispatching to GoRoute Core...' : 'Send Request'}</span>
              </button>
            </div>

            <div className="flex flex-col justify-between bg-slate-50 dark:bg-slate-800/40 p-6 dark:bg-black/20">
              <div className="flex-1 flex flex-col min-h-0">
                <div className="flex items-center justify-between border-b border-slate-200 dark:border-slate-800 pb-3">
                  <div className="flex items-center gap-2">
                    <h3 className="text-sm font-semibold tracking-tight">Streaming Output</h3>
                    {isThinking && (
                      <span className="flex items-center gap-1.5 rounded-full bg-purple-500/10 px-2 py-0.5 text-[10px] font-medium text-purple-600 dark:text-purple-400 border border-purple-500/20">
                        <Brain className="h-3 w-3 animate-pulse" />
                        Thinking...
                      </span>
                    )}
                  </div>
                  {playgroundMeta && (
                    <span className="font-mono text-xs text-emerald-600 dark:text-emerald-400">
                      {playgroundMeta.latency} • {playgroundMeta.tokens} tok
                    </span>
                  )}
                </div>

                <div className="mt-4 flex-1 overflow-y-auto space-y-3 custom-scrollbar max-h-[480px]">
                  {/* REASONING ACCORDION CARD (DeepSeek R1 / Reasoning Models) */}
                  {playgroundReasoning && (
                    <div className="rounded-xl border border-purple-500/20 bg-purple-50/60 dark:bg-purple-950/20 overflow-hidden transition-all duration-200">
                      <button
                        type="button"
                        onClick={() => setReasoningCollapsed(!reasoningCollapsed)}
                        className="w-full flex items-center justify-between px-3.5 py-2.5 text-left hover:bg-purple-500/5 transition select-none"
                      >
                        <div className="flex items-center gap-2">
                          <Brain className={`h-4 w-4 ${isThinking ? 'text-purple-500 animate-pulse' : 'text-purple-600 dark:text-purple-400'}`} />
                          <span className="text-xs font-semibold text-purple-900 dark:text-purple-300">
                            Thought Process
                          </span>
                          {reasoningDuration !== null && (
                            <span className="flex items-center gap-1 rounded bg-purple-500/10 dark:bg-purple-400/10 px-1.5 py-0.5 font-mono text-[10px] text-purple-700 dark:text-purple-300">
                              <Clock className="h-2.5 w-2.5" />
                              {reasoningDuration}s
                            </span>
                          )}
                          <span className="font-mono text-[10px] text-purple-600/70 dark:text-purple-400/70">
                            ~{Math.round(playgroundReasoning.length / 4)} tok
                          </span>
                        </div>
                        <div className="text-purple-600 dark:text-purple-400">
                          {reasoningCollapsed ? <ChevronRight className="h-3.5 w-3.5" /> : <ChevronDown className="h-3.5 w-3.5" />}
                        </div>
                      </button>

                      {!reasoningCollapsed && (
                        <div className="border-t border-purple-500/10 px-3.5 py-2.5 bg-white/40 dark:bg-black/20 font-mono text-xs text-purple-950/80 dark:text-purple-200/80 whitespace-pre-wrap leading-relaxed max-h-48 overflow-y-auto custom-scrollbar">
                          {playgroundReasoning}
                        </div>
                      )}
                    </div>
                  )}

                  {/* FINAL RESPONSE */}
                  <div className="whitespace-pre-wrap font-mono text-xs leading-relaxed text-slate-800 dark:text-slate-200">
                    {playgroundResponse || (!playgroundReasoning && (
                      <span className="italic text-slate-400 dark:text-slate-500">
                        Click 'Send Request' to trigger live inference through GoRoute...
                      </span>
                    ))}
                  </div>
                </div>
              </div>
            </div>
          </div>
        )}
      </main>
        </div>
      </div>

      {/* COMPREHENSIVE ADD PROVIDER DIRECTORY MODAL */}
      {showAddModal && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/40 p-4 backdrop-blur-sm">
          <div className="liquid-card w-full max-w-2xl max-h-[90vh] overflow-y-auto p-6 shadow-2xl">
            <div className="flex items-center justify-between border-b border-slate-200 dark:border-slate-800 pb-3 dark:border-slate-800">
              <div>
                <h3 className="text-base font-semibold tracking-tight">Connect Upstream Provider</h3>
                <p className="text-xs text-slate-500 dark:text-slate-400">Select a pre-configured provider or configure a custom endpoint</p>
              </div>
              <button onClick={() => setShowAddModal(false)} className="rounded-lg p-1 text-slate-400 dark:text-slate-500 hover:text-slate-600 dark:text-slate-400">
                <X className="h-5 w-5" />
              </button>
            </div>

            <div className="mt-4">
              <label className="text-xs font-semibold text-slate-500 dark:text-slate-400">Choose Provider Directory:</label>
              <div className="mt-2 grid grid-cols-2 gap-2 sm:grid-cols-3 max-h-48 overflow-y-auto p-1">
                {PROVIDER_TEMPLATES.map(t => (
                  <button
                    key={t.id}
                    onClick={() => {
                      setSelectedTemplate(t);
                      setAddProvId(t.id);
                      setAddBaseUrl(t.baseUrl);
                      setPartnerOAuth(null);
                      clearPartnerPoll();
                    }}
                    className={`flex items-center gap-2 rounded-lg border p-2.5 text-left text-xs transition ${
                      selectedTemplate.id === t.id
                        ? 'border-[#C93D2A] bg-[#FAF9F5] font-semibold text-[#C93D2A] dark:border-[#E24B38] dark:bg-[#1C1D24] dark:text-[#E24B38]'
                        : 'border-[#E2E0D5] bg-white hover:bg-[#FAF9F5] dark:border-[#272933] dark:bg-[#1A1B22]'
                    }`}
                  >
                    <ProviderBadgeIcon id={t.id} className="h-4 w-4 shrink-0" />
                    <span className="truncate">{t.name}</span>
                  </button>
                ))}
              </div>
            </div>

            <div className="mt-5 space-y-3.5 border-t border-slate-200 dark:border-slate-800 pt-4 dark:border-slate-800">
              <div>
                <label className="text-xs text-slate-500 dark:text-slate-400">Provider ID</label>
                <input
                  type="text"
                  value={addProvId}
                  onChange={e => setAddProvId(e.target.value)}
                  className="mt-1 w-full rounded-xl border border-slate-200 dark:border-slate-800 bg-white p-2.5 font-mono text-xs outline-none dark:border-slate-800 dark:bg-slate-800"
                />
              </div>

              {selectedTemplate.type !== 'kiro' && selectedTemplate.type !== 'antigravity' && selectedTemplate.type !== 'codex' && selectedTemplate.type !== 'cursor' && selectedTemplate.type !== 'copilot' && selectedTemplate.type !== 'kilocode' && selectedTemplate.type !== 'cline' && selectedTemplate.type !== 'commandcode' && (
                <>
                  <div>
                    <label className="text-xs text-slate-500 dark:text-slate-400">Base URL</label>
                    <input
                      type="text"
                      value={addBaseUrl}
                      onChange={e => setAddBaseUrl(e.target.value)}
                      placeholder={selectedTemplate.type === 'opencode-cli' ? 'auto — leave blank (service auto-discovered/started)' : 'https://api.example.com/v1'}
                      className="mt-1 w-full rounded-xl border border-slate-200 dark:border-slate-800 bg-white p-2.5 font-mono text-xs outline-none dark:border-slate-800 dark:bg-slate-800"
                    />
                  </div>
                  <div>
                    <label className="text-xs text-slate-500 dark:text-slate-400">API Key</label>
                    <input
                      type="password"
                      placeholder={selectedTemplate.type === 'opencode-cli' ? 'auto — leave blank (password auto-loaded)' : 'sk-...'}
                      value={addApiKey}
                      onChange={e => setAddApiKey(e.target.value)}
                      className="mt-1 w-full rounded-xl border border-slate-200 dark:border-slate-800 bg-white p-2.5 font-mono text-xs outline-none dark:border-slate-800 dark:bg-slate-800"
                    />
                  </div>
                </>
              )}

              {selectedTemplate.type === 'antigravity' && (
                <div className="space-y-4">
                  {/* Option 1: 1-Click Local Discovery (Recommended) */}
                  <div className="rounded-2xl border border-purple-500/30 bg-purple-50/50 p-4 dark:border-purple-500/20 dark:bg-purple-950/30">
                    <div className="flex items-start justify-between gap-3">
                      <div>
                        <div className="flex items-center gap-2">
                          <span className="flex h-5 w-5 items-center justify-center rounded-full bg-purple-600 text-[10px] font-bold text-white">1</span>
                          <h4 className="text-xs font-bold text-slate-900 dark:text-white">Auto-Import Local Antigravity (IDE & CLI)</h4>
                          <span className="rounded-full bg-emerald-500/10 px-2 py-0.5 text-[10px] font-semibold text-emerald-600 dark:text-emerald-400">Recommended</span>
                        </div>
                        <p className="mt-1 text-[11px] leading-relaxed text-slate-600 dark:text-slate-400">
                          Instantly scans locally logged-in Google Antigravity tokens from Antigravity IDE SQLite state (<code className="font-mono text-[10px]">state.vscdb</code>) and CLI OAuth files. Automatically provisions refresh tokens into the active quota pool without re-logging in.
                        </p>
                      </div>
                    </div>
                    <div className="mt-3.5">
                      <button
                        type="button"
                        onClick={async () => {
                          const ok = await handleImportLocalAntigravity();
                          if (ok) setShowAddModal(false);
                        }}
                        className="flex items-center gap-2 rounded-xl bg-purple-600 px-4 py-2 text-xs font-semibold text-white shadow-md shadow-purple-500/20 hover:bg-purple-700 transition active:scale-95"
                      >
                        <Zap className="h-3.5 w-3.5" />
                        <span>Discover & Import Local Accounts</span>
                      </button>
                    </div>
                  </div>

                  {/* Option 2: Manual Refresh Token */}
                  <div className="rounded-2xl border border-slate-200 dark:border-slate-800 bg-slate-50 dark:bg-slate-800/40/60 p-4 dark:border-slate-800 dark:bg-slate-900/40">
                    <div className="flex items-center gap-2">
                      <span className="flex h-5 w-5 items-center justify-center rounded-full bg-slate-50 dark:bg-slate-800/400 text-[10px] font-bold text-white">2</span>
                      <h4 className="text-xs font-bold text-slate-900 dark:text-white">Manual Refresh Token Input</h4>
                    </div>
                    <p className="mt-1 text-[11px] text-slate-500 dark:text-slate-400">
                      Already have a Google Cloud Code OAuth refresh token (<code className="font-mono text-[10px]">1//...</code>)? Paste it here directly.
                    </p>
                    <div className="mt-2.5">
                      <input
                        type="password"
                        placeholder="1//0g..."
                        value={addRefreshToken}
                        onChange={e => setAddRefreshToken(e.target.value)}
                        className="w-full rounded-xl border border-slate-200 dark:border-slate-800 bg-white p-2.5 font-mono text-xs outline-none dark:border-slate-800 dark:bg-slate-800"
                      />
                    </div>
                  </div>
                </div>
              )}

              {selectedTemplate.type === 'kiro' && (
                <div className="space-y-4">
                  <div className="rounded-2xl border border-blue-500/30 border border-slate-200 bg-slate-50 dark:border-slate-700 dark:bg-slate-800 text-slate-800 dark:text-slate-200/50 p-4 dark:border-blue-500/20 dark:bg-blue-950/30">
                    <div className="flex items-start justify-between gap-3">
                      <div>
                        <div className="flex items-center gap-2">
                          <span className="flex h-5 w-5 items-center justify-center rounded-full bg-rose-600 hover:bg-rose-700 text-[10px] font-bold text-white">1</span>
                          <h4 className="text-xs font-bold text-slate-900 dark:text-white">Auto-Import Local AWS Q Kiro (CLI & SSO)</h4>
                          <span className="rounded-full bg-emerald-500/10 px-2 py-0.5 text-[10px] font-semibold text-emerald-600 dark:text-emerald-400">1-Click</span>
                        </div>
                        <p className="mt-1 text-[11px] leading-relaxed text-slate-600 dark:text-slate-400">
                          Discovers local Kiro CLI tokens from <code className="font-mono text-[10px]">data.sqlite3</code> and AWS SSO cached tokens (<code className="font-mono text-[10px]">~/.aws/sso/cache/</code>).
                        </p>
                      </div>
                    </div>
                    <div className="mt-3.5">
                      <button
                        type="button"
                        onClick={async () => {
                          const ok = await handleImportLocalProvider('kiro');
                          if (ok) setShowAddModal(false);
                        }}
                        className="flex items-center gap-2 rounded-xl bg-rose-600 hover:bg-rose-700 px-4 py-2 text-xs font-semibold text-white shadow-md shadow-blue-500/20  transition active:scale-95"
                      >
                        <Zap className="h-3.5 w-3.5" />
                        <span>Import Local Kiro Credentials</span>
                      </button>
                    </div>
                  </div>
                </div>
              )}

              {selectedTemplate.type === 'codex' && (
                <div className="rounded-2xl border border-emerald-500/30 bg-emerald-50/50 p-4 dark:border-emerald-500/20 dark:bg-emerald-950/30">
                  <div className="flex items-center gap-2">
                    <span className="flex h-5 w-5 items-center justify-center rounded-full bg-emerald-600 text-[10px] font-bold text-white">1</span>
                    <h4 className="text-xs font-bold text-slate-900 dark:text-white">Auto-Import OpenAI Codex CLI Session</h4>
                    <span className="rounded-full bg-emerald-500/10 px-2 py-0.5 text-[10px] font-semibold text-emerald-600 dark:text-emerald-400">1-Click</span>
                  </div>
                  <p className="mt-1 text-[11px] leading-relaxed text-slate-600 dark:text-slate-400">
                    Extracts logged-in OAuth session tokens from Codex CLI config (<code className="font-mono text-[10px]">~/.config/codex/credentials.json</code>).
                  </p>
                  <div className="mt-3.5">
                    <button
                      type="button"
                      onClick={async () => {
                        const ok = await handleImportLocalProvider('codex');
                        if (ok) setShowAddModal(false);
                      }}
                      className="flex items-center gap-2 rounded-xl bg-emerald-600 px-4 py-2 text-xs font-semibold text-white shadow-md shadow-emerald-500/20 hover:bg-emerald-700 transition active:scale-95"
                    >
                      <Zap className="h-3.5 w-3.5" />
                      <span>Import Local Codex Session</span>
                    </button>
                  </div>
                </div>
              )}

              {selectedTemplate.type === 'cursor' && (
                <div className="rounded-2xl border border-sky-500/30 bg-sky-50/50 p-4 dark:border-sky-500/20 dark:bg-sky-950/30">
                  <div className="flex items-center gap-2">
                    <span className="flex h-5 w-5 items-center justify-center rounded-full bg-sky-600 text-[10px] font-bold text-white">1</span>
                    <h4 className="text-xs font-bold text-slate-900 dark:text-white">Auto-Import Local Cursor Session</h4>
                    <span className="rounded-full bg-emerald-500/10 px-2 py-0.5 text-[10px] font-semibold text-emerald-600 dark:text-emerald-400">1-Click</span>
                  </div>
                  <p className="mt-1 text-[11px] leading-relaxed text-slate-600 dark:text-slate-400">
                    Reads local Cursor editor authentication state from SQLite storage.
                  </p>
                  <div className="mt-3.5">
                    <button
                      type="button"
                      onClick={async () => {
                        const ok = await handleImportLocalProvider('cursor');
                        if (ok) setShowAddModal(false);
                      }}
                      className="flex items-center gap-2 rounded-xl bg-sky-600 px-4 py-2 text-xs font-semibold text-white shadow-md shadow-sky-500/20 hover:bg-sky-700 transition active:scale-95"
                    >
                      <Zap className="h-3.5 w-3.5" />
                      <span>Import Local Cursor Auth</span>
                    </button>
                  </div>
                </div>
              )}

              {selectedTemplate.type === 'copilot' && (
                <div className="rounded-2xl border border-neutral-500/30 bg-slate-50 dark:bg-slate-800/40 p-4 dark:border-neutral-500/20 dark:bg-slate-900/40">
                  <div className="flex items-center gap-2">
                    <span className="flex h-5 w-5 items-center justify-center rounded-full bg-neutral-800 text-[10px] font-bold text-white">1</span>
                    <h4 className="text-xs font-bold text-slate-900 dark:text-white">Auto-Import GitHub Copilot CLI Token</h4>
                    <span className="rounded-full bg-emerald-500/10 px-2 py-0.5 text-[10px] font-semibold text-emerald-600 dark:text-emerald-400">1-Click</span>
                  </div>
                  <p className="mt-1 text-[11px] leading-relaxed text-slate-600 dark:text-slate-400">
                    Reads GitHub Copilot tokens from local gh CLI or hosts authentication config.
                  </p>
                  <div className="mt-3.5">
                    <button
                      type="button"
                      onClick={async () => {
                        const ok = await handleImportLocalProvider('copilot');
                        if (ok) setShowAddModal(false);
                      }}
                      className="flex items-center gap-2 rounded-xl bg-neutral-800 px-4 py-2 text-xs font-semibold text-white shadow-md shadow-neutral-800/20 hover:bg-neutral-900 transition active:scale-95"
                    >
                      <Zap className="h-3.5 w-3.5" />
                      <span>Import GitHub Copilot Token</span>
                    </button>
                  </div>
                </div>
              )}

              {renderPartnerOAuthBlock()}
            </div>

            <div className="mt-6 flex items-center justify-end gap-2 border-t border-slate-200 dark:border-slate-800 pt-4 dark:border-slate-800">
              <button
                onClick={() => setShowAddModal(false)}
                className="rounded-xl px-4 py-2 text-xs font-medium text-slate-500 dark:text-slate-400 hover:bg-slate-100 dark:bg-slate-800 dark:hover:bg-neutral-800"
              >
                Cancel
              </button>
              {(selectedTemplate.type !== 'kilocode' && selectedTemplate.type !== 'cline' && selectedTemplate.type !== 'commandcode') && (
              <button
                onClick={async () => {
                  try {
                    const res = await apiFetch('/api/providers/add', {
                      method: 'POST',
                      headers: { 'Content-Type': 'application/json' },
                      body: JSON.stringify({
                        id: addProvId,
                        type: selectedTemplate.type,
                        base_url: addBaseUrl,
                        api_key: addApiKey,
                        refresh_token: addRefreshToken
                      })
                    });
                    if (res.ok) {
                      showToast(`Provider ${addProvId} connected!`);
                      setShowAddModal(false);
                      fetchAllData();
                    } else {
                      showToast(`Connection failed`);
                    }
                  } catch (e: any) {
                    showToast(`Error: ${e.message}`);
                  }
                }}
                className="rounded-lg bg-[#C93D2A] px-4 py-2 text-xs font-semibold text-white shadow-2xs hover:bg-[#B33423] transition"
              >
                Save Connection
              </button>
              )}
            </div>
          </div>
        </div>
      )}

      {/* COMBOS VISUAL BUILDER MODAL */}
      {showNewComboModal && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/40 p-4 backdrop-blur-sm">
          <div className="liquid-card w-full max-w-3xl p-6 shadow-2xl max-h-[90vh] overflow-y-auto">
            <div className="flex items-center justify-between border-b border-slate-200 dark:border-slate-800 pb-3 dark:border-slate-800">
              <h3 className="text-base font-semibold tracking-tight">{editingComboName ? 'Edit Combo' : 'Visual Combos Waterfall Builder'}</h3>
              <button onClick={() => setShowNewComboModal(false)} className="rounded-lg p-1 text-slate-400 dark:text-slate-500 hover:text-slate-600 dark:text-slate-400">
                <X className="h-5 w-5" />
              </button>
            </div>

            <div className="mt-4 space-y-4">
              <div>
                <label className="text-xs text-slate-500 dark:text-slate-400">Combo Name</label>
                <input
                  type="text"
                  placeholder="e.g. claude-resilient, fast-tier"
                  value={newComboName}
                  onChange={e => setNewComboName(e.target.value)}
                  className="mt-1 w-full rounded-xl border border-slate-200 dark:border-slate-800 bg-white p-2.5 font-mono text-xs outline-none dark:border-slate-800 dark:bg-slate-800"
                />
              </div>

              <div>
                <label className="text-xs text-slate-500 dark:text-slate-400">Cascade Strategy</label>
                <select
                  value={newComboStrategy}
                  onChange={e => setNewComboStrategy(e.target.value)}
                  className="mt-1 w-full rounded-xl border border-slate-200 dark:border-slate-800 bg-white p-2.5 text-xs outline-none dark:border-slate-800 dark:bg-slate-800"
                >
                  <option value="failover">Failover (Try 1st, cascade on 429/500/timeout)</option>
                  <option value="lowest_latency">Lowest Latency (Race fastest response)</option>
                  <option value="round_robin">Round Robin (Distribute traffic evenly)</option>
                </select>
              </div>

              <div>
                <div className="flex items-center justify-between">
                  <label className="text-xs text-slate-500 dark:text-slate-400">Waterfall Sequence Steps:</label>
                  <button
                    onClick={() => setComboSteps([...comboSteps, { provider: 'antigravity', model: providerModels('antigravity')[0] || '' }])}
                    className="flex items-center gap-1 text-[11px] font-semibold text-rose-600 dark:text-rose-400 hover:underline"
                  >
                    <Plus className="h-3 w-3" /> Add Step
                  </button>
                </div>

                <div className="mt-2 space-y-2">
                  {comboSteps.map((step, idx) => (
                    <div key={idx} className="flex items-center gap-2 min-w-0">
                      <span className="flex h-5 w-5 items-center justify-center rounded-full bg-slate-200 dark:bg-slate-700 text-[10px] font-bold dark:bg-slate-700">
                        {idx + 1}
                      </span>
                      <select
                        value={step.provider}
                        onChange={e => {
                          const updated = [...comboSteps];
                          const newProv = e.target.value;
                          updated[idx].provider = newProv;
                          if (newProv === 'combo' && combos.length > 0) {
                            const candidate = combos.find(c => c.name !== newComboName);
                            if (candidate) updated[idx].model = candidate.name;
                          } else if (newProv !== 'combo') {
                            const opts = providerModels(newProv);
                            updated[idx].model = opts.includes(updated[idx].model)
                              ? updated[idx].model
                              : (opts[0] || '');
                          }
                          setComboSteps(updated);
                        }}
                        className="max-w-[180px] shrink-0 rounded-xl border border-slate-200 dark:border-slate-800 bg-white p-2 font-mono text-xs outline-none dark:border-slate-800 dark:bg-slate-800"
                      >
                        <optgroup label="Composite Combos">
                          <option value="combo">combo (nested)</option>
                        </optgroup>
                        <optgroup label="Providers">
                          {providers.map(p => (
                            <option key={p.id} value={p.id}>{p.label || p.id}</option>
                          ))}
                        </optgroup>
                      </select>
                      {step.provider === 'combo' && combos.length > 0 ? (
                        <div className="flex-1 flex items-center gap-1 min-w-0">
                          <select
                            value={step.model}
                            onChange={e => {
                              const updated = [...comboSteps];
                              updated[idx].model = e.target.value;
                              setComboSteps(updated);
                            }}
                            className="w-full min-w-0 rounded-xl border border-purple-500/40 bg-purple-500/5 dark:bg-purple-950/20 p-2 font-mono text-xs font-semibold text-purple-700 dark:text-purple-300 outline-none"
                          >
                            {combos.filter(c => c.name !== newComboName).map(c => (
                              <option key={c.name} value={c.name}>
                                {c.name} ({c.strategy})
                              </option>
                            ))}
                          </select>
                        </div>
                      ) : (() => {
                        const opts = providerModels(step.provider);
                        return opts.length > 0 ? (
                          <>
                            <input
                              type="text"
                              list={`combo-model-list-${idx}`}
                              value={step.model}
                              onChange={e => {
                                const updated = [...comboSteps];
                                updated[idx].model = e.target.value;
                                setComboSteps(updated);
                              }}
                              placeholder="type to filter models…"
                              autoComplete="off"
                              className="flex-1 min-w-0 rounded-xl border border-slate-200 dark:border-slate-800 bg-white p-2 font-mono text-xs outline-none dark:border-slate-800 dark:bg-slate-800"
                            />
                            <datalist id={`combo-model-list-${idx}`}>
                              {opts.map(m => (
                                <option key={m} value={m} />
                              ))}
                            </datalist>
                          </>
                        ) : (
                          <select
                            value=""
                            disabled
                            title="No models loaded for this provider — click Sync Models first"
                            className="flex-1 min-w-0 rounded-xl border border-dashed border-amber-500/40 bg-amber-500/5 p-2 font-mono text-xs text-amber-600 dark:text-amber-400 outline-none"
                          >
                            <option value="">no models loaded — sync provider first</option>
                          </select>
                        );
                      })()}
                      <div className="flex items-center gap-0.5 shrink-0">
                        <button
                          type="button"
                          disabled={idx === 0}
                          onClick={() => {
                            const u = [...comboSteps];
                            [u[idx - 1], u[idx]] = [u[idx], u[idx - 1]];
                            setComboSteps(u);
                          }}
                          className="rounded-lg p-1 text-slate-400 dark:text-slate-500 hover:text-rose-600 disabled:opacity-30 disabled:hover:text-slate-400"
                          title="Move Up"
                        >
                          <ChevronUp className="h-3.5 w-3.5" />
                        </button>
                        <button
                          type="button"
                          disabled={idx === comboSteps.length - 1}
                          onClick={() => {
                            const u = [...comboSteps];
                            [u[idx + 1], u[idx]] = [u[idx], u[idx + 1]];
                            setComboSteps(u);
                          }}
                          className="rounded-lg p-1 text-slate-400 dark:text-slate-500 hover:text-rose-600 disabled:opacity-30 disabled:hover:text-slate-400"
                          title="Move Down"
                        >
                          <ChevronDown className="h-3.5 w-3.5" />
                        </button>
                        {comboSteps.length > 1 && (
                          <button
                            onClick={() => setComboSteps(comboSteps.filter((_, i) => i !== idx))}
                            className="rounded-lg p-1 text-slate-400 dark:text-slate-500 hover:text-red-600"
                            title="Remove Step"
                          >
                            <Trash2 className="h-3.5 w-3.5" />
                          </button>
                        )}
                      </div>
                    </div>
                  ))}
                </div>
              </div>
            </div>

            <div className="mt-6 flex items-center justify-end gap-2 border-t border-slate-200 dark:border-slate-800 pt-4 dark:border-slate-800">
              <button
                onClick={() => setShowNewComboModal(false)}
                className="rounded-xl px-4 py-2 text-xs font-medium text-slate-500 dark:text-slate-400 hover:bg-slate-100 dark:bg-slate-800 dark:hover:bg-neutral-800"
              >
                Cancel
              </button>
              <button
                onClick={async () => {
                  if (comboSteps.some(s => s.provider !== 'combo' && !s.model)) {
                    showToast('Select a model for every step (sync the provider first if none are loaded)');
                    return;
                  }
                  if (!newComboName.trim()) {
                    showToast('Combo name is required');
                    return;
                  }
                  try {
                    // Renaming an existing combo: remove the old one first (backend upserts by name).
                    if (editingComboName && editingComboName !== newComboName) {
                      await apiFetch(`/api/combos/${encodeURIComponent(editingComboName)}`, { method: 'DELETE' });
                    }
                    const res = await apiFetch('/api/combos', {
                      method: 'POST',
                      headers: { 'Content-Type': 'application/json' },
                      body: JSON.stringify({
                        name: newComboName,
                        strategy: newComboStrategy,
                        targets: comboSteps.map(s => {
                          if (s.provider === 'combo') return { provider_id: s.provider, model: s.model };
                          const opts = providerModels(s.provider);
                          const model = s.model || opts[0] || '';
                          return { provider_id: s.provider, model };
                        })
                      })
                    });
                    if (res.ok) {
                      showToast(`Combo ${newComboName} ${editingComboName ? 'updated' : 'created'}!`);
                      setShowNewComboModal(false);
                      setEditingComboName('');
                      fetchAllData();
                    }
                  } catch (e: any) {
                    showToast(`Error: ${e.message}`);
                  }
                }}
                className="rounded-lg bg-[#C93D2A] px-4 py-2 text-xs font-semibold text-white shadow-2xs hover:bg-[#B33423] transition"
              >
                {editingComboName ? 'Save Changes' : 'Create Waterfall Combo'}
              </button>
            </div>
          </div>
        </div>
      )}

      {/* MODEL ALIAS MODAL */}
      {showAliasModal && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/40 p-4 backdrop-blur-sm">
          <div className="liquid-card w-full max-w-md p-6 shadow-2xl">
            <div className="flex items-center justify-between border-b border-slate-200 dark:border-slate-800 pb-3 dark:border-slate-800">
              <h3 className="text-base font-semibold tracking-tight">Create Model Alias</h3>
              <button onClick={() => setShowAliasModal(false)} className="rounded-lg p-1 text-slate-400 dark:text-slate-500 hover:text-slate-600 dark:text-slate-400">
                <X className="h-5 w-5" />
              </button>
            </div>

            <div className="mt-4 space-y-3.5">
              <div>
                <label className="text-xs text-slate-500 dark:text-slate-400">Alias Key (Incoming Name)</label>
                <input
                  type="text"
                  placeholder="e.g. claude-3-7-sonnet"
                  value={newAliasKey}
                  onChange={e => setNewAliasKey(e.target.value)}
                  className="mt-1 w-full rounded-xl border border-slate-200 dark:border-slate-800 bg-white p-2.5 font-mono text-xs outline-none dark:border-slate-800 dark:bg-slate-800"
                />
              </div>
              <div>
                <label className="text-xs text-slate-500 dark:text-slate-400">Target Model / Combo</label>
                <input
                  type="text"
                  placeholder="e.g. claude-sonnet-4-6 or claude"
                  value={newAliasTarget}
                  onChange={e => setNewAliasTarget(e.target.value)}
                  className="mt-1 w-full rounded-xl border border-slate-200 dark:border-slate-800 bg-white p-2.5 font-mono text-xs outline-none dark:border-slate-800 dark:bg-slate-800"
                />
              </div>
            </div>

            <div className="mt-6 flex items-center justify-end gap-2 border-t border-slate-200 dark:border-slate-800 pt-4 dark:border-slate-800">
              <button
                onClick={() => setShowAliasModal(false)}
                className="rounded-xl px-4 py-2 text-xs font-medium text-slate-500 dark:text-slate-400 hover:bg-slate-100 dark:bg-slate-800 dark:hover:bg-neutral-800"
              >
                Cancel
              </button>
              <button
                onClick={async () => {
                  try {
                    const res = await apiFetch('/api/settings/model-aliases', {
                      method: 'POST',
                      headers: { 'Content-Type': 'application/json' },
                      body: JSON.stringify({ alias: newAliasKey, target: newAliasTarget })
                    });
                    if (res.ok) {
                      showToast(`Alias ${newAliasKey} → ${newAliasTarget} saved!`);
                      setShowAliasModal(false);
                      fetchAllData();
                    }
                  } catch (e: any) {
                    showToast(`Error: ${e.message}`);
                  }
                }}
                className="rounded-lg bg-[#C93D2A] px-4 py-2 text-xs font-semibold text-white shadow-2xs hover:bg-[#B33423] transition"
              >
                Save Alias
              </button>
            </div>
          </div>
        </div>
      )}

      {/* REQUEST DETAIL INSPECTOR DRAWER */}
      {inspectingLog && (
        <div className="fixed inset-0 z-50 flex items-center justify-end bg-black/30 backdrop-blur-xs">
          <div className="liquid-card h-full w-full max-w-xl overflow-y-auto p-6 shadow-2xl">
            <div className="flex items-center justify-between border-b border-slate-200 dark:border-slate-800 pb-4 dark:border-slate-800">
              <div>
                <h3 className="text-base font-semibold tracking-tight">Request Telemetry Inspector</h3>
                <span className="font-mono text-xs text-slate-400 dark:text-slate-500">{inspectingLog.id || 'Request Details'}</span>
              </div>
              <button onClick={() => setInspectingLog(null)} className="rounded-lg p-1 text-slate-400 dark:text-slate-500 hover:text-slate-600 dark:text-slate-400">
                <X className="h-5 w-5" />
              </button>
            </div>

            <div className="mt-5 space-y-4 font-mono text-xs">
              <div className="grid grid-cols-2 gap-3">
                <div className="rounded-xl bg-slate-100/80 dark:bg-slate-800/60 p-3 dark:bg-slate-800/70">
                  <span className="text-[10px] text-slate-400 dark:text-slate-500">Target Model:</span>
                  <div className="font-semibold text-slate-900 dark:text-white">{inspectingLog.model}</div>
                </div>
                <div className="rounded-xl bg-slate-100/80 dark:bg-slate-800/60 p-3 dark:bg-slate-800/70">
                  <span className="text-[10px] text-slate-400 dark:text-slate-500">Status Code:</span>
                  <div className={`font-semibold ${inspectingLog.status_code >= 400 ? 'text-red-600' : 'text-emerald-600'}`}>
                    {inspectingLog.status_code || 200} OK
                  </div>
                </div>
                <div className="rounded-xl bg-slate-100/80 dark:bg-slate-800/60 p-3 dark:bg-slate-800/70">
                  <span className="text-[10px] text-slate-400 dark:text-slate-500">Latency:</span>
                  <div className="font-semibold text-slate-900 dark:text-white">{inspectingLog.latency_ms || inspectingLog.duration_ms || 230} ms</div>
                </div>
                <div className="rounded-xl bg-slate-100/80 dark:bg-slate-800/60 p-3 dark:bg-slate-800/70">
                  <span className="text-[10px] text-slate-400 dark:text-slate-500">TTFB:</span>
                  <div className="font-semibold text-slate-900 dark:text-white">{inspectingLog.ttfb_ms || 0} ms</div>
                </div>
                <div className="rounded-xl bg-slate-100/80 dark:bg-slate-800/60 p-3 dark:bg-slate-800/70">
                  <span className="text-[10px] text-slate-400 dark:text-slate-500">Tokens:</span>
                  <div className="font-semibold text-slate-900 dark:text-white">{inspectingLog.tokens || 14} tokens</div>
                </div>
              </div>

              <div>
                <span className="text-[10px] text-slate-400 dark:text-slate-500 uppercase tracking-wider">Timestamp:</span>
                <div className="mt-1 text-slate-700 dark:text-slate-300">
                  {new Date(inspectingLog.created_at || inspectingLog.timestamp || Date.now()).toISOString()}
                </div>
              </div>

              <div className="mt-6 flex justify-end gap-2 border-t border-slate-200 dark:border-slate-800 pt-4 dark:border-slate-800">
                <button
                  onClick={() => {
                    handleReplayLog(inspectingLog.id);
                    setInspectingLog(null);
                  }}
                  className="flex items-center gap-1.5 rounded-xl bg-rose-600 hover:bg-rose-700 px-4 py-2 font-sans text-xs font-semibold text-white shadow-md shadow-blue-500/20 "
                >
                  <RotateCcw className="h-3.5 w-3.5" />
                  <span>Replay This Request</span>
                </button>
              </div>
            </div>
          </div>
        </div>
      )}

      {/* AGENT INSPECTOR & CONFIGURATION STUDIO MODAL */}
      {inspectingAgent && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4 backdrop-blur-sm">
          <div className="liquid-card w-full max-w-3xl max-h-[92vh] flex flex-col p-6 shadow-2xl">
            {/* Modal Header */}
            <div className="flex items-center justify-between border-b border-slate-200 dark:border-slate-800 pb-3">
              <div className="flex items-center gap-3">
                <div className={`rounded-xl p-2.5 ${
                  inspectConfigDetail?.configured
                    ? 'bg-emerald-500/10 text-emerald-600 dark:text-emerald-400'
                    : 'bg-rose-500/10 text-rose-500'
                }`}>
                  <Terminal className="h-6 w-6" />
                </div>
                <div>
                  <div className="flex items-center gap-2">
                    <h3 className="text-base font-semibold tracking-tight text-slate-900 dark:text-white">
                      {inspectingAgent.name}
                    </h3>
                    <span className="font-mono text-xs text-slate-400">({inspectingAgent.id})</span>
                    {inspectConfigDetail?.configured ? (
                      <span className="inline-flex items-center gap-1 rounded-full bg-emerald-500/10 px-2 py-0.5 font-mono text-[10px] font-semibold text-emerald-600 dark:text-emerald-400 border border-emerald-500/20">
                        <span className="h-1.5 w-1.5 rounded-full bg-emerald-500 animate-pulse" />
                        Connected
                      </span>
                    ) : inspectConfigDetail?.detected ? (
                      <span className="rounded-full bg-sky-500/10 px-2 py-0.5 font-mono text-[10px] font-semibold text-sky-600 dark:text-sky-400">
                        Detected
                      </span>
                    ) : (
                      <span className="rounded-full bg-slate-200/60 dark:bg-slate-800/60 px-2 py-0.5 font-mono text-[10px] text-slate-400">
                        Not Installed
                      </span>
                    )}
                  </div>
                  <div className="mt-0.5 flex items-center gap-2 font-mono text-[11px] text-slate-500 dark:text-slate-400">
                    <span className="truncate max-w-md">{inspectConfigDetail?.settings_file || inspectingAgent.settings_file}</span>
                    <button
                      type="button"
                      onClick={() => {
                        navigator.clipboard.writeText(inspectConfigDetail?.settings_file || inspectingAgent.settings_file);
                        showToast('Copied settings path to clipboard!');
                      }}
                      className="text-slate-400 hover:text-rose-500 transition"
                      title="Copy settings file path"
                    >
                      <Copy className="h-3 w-3" />
                    </button>
                  </div>
                </div>
              </div>

              <button
                onClick={() => setInspectingAgent(null)}
                className="rounded-lg p-1.5 text-slate-400 hover:text-slate-600 dark:text-slate-500 dark:hover:text-slate-300 transition"
              >
                <X className="h-5 w-5" />
              </button>
            </div>

            {/* Modal Tab Switcher */}
            <div className="mt-4 flex border-b border-slate-200 dark:border-slate-800">
              <button
                onClick={() => setInspectModalTab('config')}
                className={`flex items-center gap-2 border-b-2 px-4 py-2 text-xs font-semibold transition ${
                  inspectModalTab === 'config'
                    ? 'border-rose-600 text-rose-600 dark:border-rose-500 dark:text-rose-400'
                    : 'border-transparent text-slate-500 hover:text-slate-800 dark:text-slate-400 dark:hover:text-slate-200'
                }`}
              >
                <FileCode className="h-4 w-4" />
                <span>Live Config File & Editor</span>
              </button>

              <button
                onClick={() => setInspectModalTab('wizard')}
                className={`flex items-center gap-2 border-b-2 px-4 py-2 text-xs font-semibold transition ${
                  inspectModalTab === 'wizard'
                    ? 'border-rose-600 text-rose-600 dark:border-rose-500 dark:text-rose-400'
                    : 'border-transparent text-slate-500 hover:text-slate-800 dark:text-slate-400 dark:hover:text-slate-200'
                }`}
              >
                <SlidersHorizontal className="h-4 w-4" />
                <span>Routing Wizard</span>
              </button>

              <button
                onClick={() => setInspectModalTab('backups')}
                className={`flex items-center gap-2 border-b-2 px-4 py-2 text-xs font-semibold transition ${
                  inspectModalTab === 'backups'
                    ? 'border-rose-600 text-rose-600 dark:border-rose-500 dark:text-rose-400'
                    : 'border-transparent text-slate-500 hover:text-slate-800 dark:text-slate-400 dark:hover:text-slate-200'
                }`}
              >
                <History className="h-4 w-4" />
                <span>Backups ({inspectConfigDetail?.backups?.length || 0})</span>
              </button>
            </div>

            {/* Modal Body */}
            <div className="mt-4 flex-1 overflow-y-auto pr-1">
              {/* TAB 1: LIVE CONFIG & RAW EDITOR */}
              {inspectModalTab === 'config' && (
                <div className="space-y-4">
                  {/* Status Banner */}
                  <div className={`rounded-xl p-3 text-xs flex items-center justify-between ${
                    inspectConfigDetail?.configured
                      ? 'bg-emerald-500/10 text-emerald-700 dark:text-emerald-300 border border-emerald-500/20'
                      : 'bg-slate-100 text-slate-700 dark:bg-slate-800/60 dark:text-slate-300 border border-slate-200 dark:border-slate-800'
                  }`}>
                    <div className="flex items-center gap-2">
                      <span className={`h-2 w-2 rounded-full ${inspectConfigDetail?.configured ? 'bg-emerald-500 animate-pulse' : 'bg-slate-400'}`} />
                      <span>
                        {inspectConfigDetail?.configured
                          ? `Connected: ${inspectingAgent.name} is routing LLM queries to GoRoute (127.0.0.1:8128).`
                          : `Default: ${inspectingAgent.name} is not currently routing through GoRoute.`}
                      </span>
                    </div>

                    <span className="font-mono text-[10px] text-slate-400">
                      {inspectConfigDetail?.exists ? 'File on disk' : 'Not yet created'}
                    </span>
                  </div>

                  {/* Editor Bar */}
                  <div className="flex items-center justify-between text-[11px] text-slate-500 dark:text-slate-400">
                    <span className="font-mono">
                      {inspectConfigContent ? `${inspectConfigContent.split('\n').length} lines · ${inspectConfigContent.length} chars` : 'Empty file'}
                    </span>
                    <button
                      type="button"
                      onClick={() => openAgentInspectModal(inspectingAgent, 'config')}
                      className="flex items-center gap-1 hover:text-rose-600 transition"
                      title="Reload file from disk"
                    >
                      <RefreshCw className={`h-3 w-3 ${inspectConfigLoading ? 'animate-spin' : ''}`} />
                      <span>Reload from disk</span>
                    </button>
                  </div>

                  {/* Raw Textarea Editor */}
                  <div className="relative">
                    <textarea
                      value={inspectConfigContent}
                      onChange={(e) => setInspectConfigContent(e.target.value)}
                      placeholder="// Configuration file content..."
                      rows={14}
                      className="w-full rounded-xl border border-slate-200 bg-slate-950 p-4 font-mono text-xs text-emerald-400 shadow-inner focus:border-rose-500 focus:outline-hidden dark:border-slate-800 dark:bg-black selection:bg-rose-500/30"
                      spellCheck={false}
                    />
                  </div>

                  {/* Actions Bar */}
                  <div className="flex items-center justify-between border-t border-slate-200 dark:border-slate-800 pt-3">
                    <div>
                      {inspectConfigDetail?.configured && (
                        <button
                          type="button"
                          disabled={inspectDisconnecting}
                          onClick={() => handleDisconnectAgent(inspectingAgent.id)}
                          className="flex items-center gap-1.5 rounded-xl border border-rose-200 dark:border-rose-900/50 bg-rose-500/10 px-3.5 py-2 text-xs font-semibold text-rose-600 dark:text-rose-400 hover:bg-rose-500/20 transition disabled:opacity-50"
                        >
                          <Unlink className="h-3.5 w-3.5" />
                          <span>{inspectDisconnecting ? 'Disconnecting...' : 'Disconnect from GoRoute'}</span>
                        </button>
                      )}
                    </div>

                    <div className="flex items-center gap-2">
                      <button
                        type="button"
                        onClick={() => setInspectingAgent(null)}
                        className="rounded-xl px-4 py-2 text-xs font-medium text-slate-500 hover:text-slate-800 dark:text-slate-400 dark:hover:text-slate-200"
                      >
                        Cancel
                      </button>
                      <button
                        type="button"
                        disabled={inspectConfigSaving}
                        onClick={() => handleSaveRawConfig(inspectingAgent.id)}
                        className="flex items-center gap-1.5 rounded-xl bg-rose-600 hover:bg-rose-700 px-4 py-2 text-xs font-semibold text-white shadow-md shadow-rose-500/20 transition disabled:opacity-50"
                      >
                        <Save className="h-4 w-4" />
                        <span>{inspectConfigSaving ? 'Saving...' : 'Save & Write to Disk'}</span>
                      </button>
                    </div>
                  </div>
                </div>
              )}

              {/* TAB 2: ROUTING WIZARD */}
              {inspectModalTab === 'wizard' && (
                <div className="space-y-4">
                  {/* Target Upstream Provider */}
                  <div>
                    <label className="block text-xs font-semibold text-slate-700 dark:text-slate-300">
                      Target Upstream Provider
                    </label>
                    <p className="text-[11px] text-slate-500 dark:text-slate-400 mb-1.5">
                      Explicitly bind to an upstream provider or use Auto to let GoRoute route models by affinity.
                    </p>
                    <select
                      value={agentProvider}
                      onChange={(e) => {
                        const p = e.target.value;
                        setAgentProvider(p);
                        if (p === 'antigravity') {
                          setAgentPrimaryModel('antigravity/claude-3-7-sonnet');
                          setAgentSmallModel('antigravity/gemini-2.5-flash');
                        } else if (p === 'kiro') {
                          setAgentPrimaryModel('kiro/claude-3-7-sonnet');
                          setAgentSmallModel('kiro/claude-haiku-4.5');
                        } else if (p === 'codex') {
                          setAgentPrimaryModel('codex/gpt-5.6-sol');
                          setAgentSmallModel('codex/o3-mini');
                        } else if (p === 'combo') {
                          setAgentPrimaryModel('claude-models');
                          setAgentSmallModel('gemini-2.5-flash');
                        } else {
                          setAgentPrimaryModel('claude-3-7-sonnet');
                          setAgentSmallModel('gemini-2.5-flash');
                        }
                      }}
                      className="w-full rounded-xl border border-slate-200 bg-white px-3 py-2 text-xs font-mono text-slate-800 shadow-xs focus:border-rose-500 focus:outline-hidden dark:border-slate-800 dark:bg-slate-900 dark:text-slate-200"
                    >
                      <option value="auto">Auto (Smart Model Affinity Failover)</option>
                      <option value="antigravity">Antigravity (Google Cloud Vertex AI)</option>
                      <option value="kiro">Kiro (AWS Bedrock CodeWhisperer)</option>
                      <option value="codex">Codex (OpenAI ChatGPT Core)</option>
                      <option value="combo">Combos (Multi-Provider Failover Pools)</option>
                    </select>
                  </div>

                  {/* Primary Model */}
                  <div>
                    <label className="block text-xs font-semibold text-slate-700 dark:text-slate-300">
                      Primary / Default Model or Combo
                    </label>
                    <p className="text-[11px] text-slate-500 dark:text-slate-400 mb-1.5">
                      The main model this agent will invoke for reasoning, generation, and tool use.
                    </p>
                    <select
                      value={agentPrimaryModel}
                      onChange={(e) => setAgentPrimaryModel(e.target.value)}
                      className="w-full rounded-xl border border-slate-200 bg-white px-3 py-2 text-xs font-mono text-slate-800 shadow-xs focus:border-rose-500 focus:outline-hidden dark:border-slate-800 dark:bg-slate-900 dark:text-slate-200"
                    >
                      <optgroup label="Active Failover Combos">
                        {combos.map(c => (
                          <option key={c.name} value={c.name}>
                            [COMBO] {c.name} ({c.targets?.length || 0} targets)
                          </option>
                        ))}
                      </optgroup>
                      <optgroup label="Provider Qualified Models">
                        {getAvailableModelsAndCombos().filter(m => m.includes('/') && !combos.some(c => c.name === m)).map(m => (
                          <option key={m} value={m}>
                            {m}
                          </option>
                        ))}
                      </optgroup>
                      <optgroup label="Auto Affinity Models">
                        {getAvailableModelsAndCombos().filter(m => !m.includes('/') && !combos.some(c => c.name === m)).map(m => (
                          <option key={m} value={m}>
                            {m}
                          </option>
                        ))}
                      </optgroup>
                    </select>
                  </div>

                  {/* Small / Fast Model */}
                  <div>
                    <label className="block text-xs font-semibold text-slate-700 dark:text-slate-300">
                      Small / Fast Model (Sub-agents & Planning)
                    </label>
                    <p className="text-[11px] text-slate-500 dark:text-slate-400 mb-1.5">
                      Used by multi-agent workflows (like OpenCode build/plan) for indexing and fast iterations.
                    </p>
                    <select
                      value={agentSmallModel}
                      onChange={(e) => setAgentSmallModel(e.target.value)}
                      className="w-full rounded-xl border border-slate-200 bg-white px-3 py-2 text-xs font-mono text-slate-800 shadow-xs focus:border-rose-500 focus:outline-hidden dark:border-slate-800 dark:bg-slate-900 dark:text-slate-200"
                    >
                      {getAvailableModelsAndCombos().map(m => (
                        <option key={m} value={m}>{m}</option>
                      ))}
                    </select>
                  </div>

                  {/* Allowed Models & Combos Checklist */}
                  <div>
                    <div className="flex items-center justify-between mb-1.5">
                      <label className="text-xs font-semibold text-slate-700 dark:text-slate-300">
                        Models & Combos to Expose ({agentSelectedModels.length} selected)
                      </label>
                      <div className="flex gap-2 text-[11px]">
                        <button
                          type="button"
                          onClick={() => setAgentSelectedModels(getAvailableModelsAndCombos())}
                          className="text-rose-600 hover:underline dark:text-rose-400"
                        >
                          Select All
                        </button>
                        <span className="text-slate-300 dark:text-slate-700">|</span>
                        <button
                          type="button"
                          onClick={() => setAgentSelectedModels([agentPrimaryModel, agentSmallModel])}
                          className="text-slate-500 hover:underline dark:text-slate-400"
                        >
                          Minimal
                        </button>
                      </div>
                    </div>
                    <div className="flex flex-wrap gap-1.5 max-h-36 overflow-y-auto p-2 rounded-xl border border-slate-200 bg-slate-50/50 dark:border-slate-800 dark:bg-slate-900/50">
                      {getAvailableModelsAndCombos().map(m => {
                        const selected = agentSelectedModels.includes(m);
                        const isCombo = combos.some(c => c.name === m);
                        return (
                          <button
                            key={m}
                            type="button"
                            onClick={() => {
                              if (selected) {
                                setAgentSelectedModels(agentSelectedModels.filter(x => x !== m));
                              } else {
                                setAgentSelectedModels([...agentSelectedModels, m]);
                              }
                            }}
                            className={`flex items-center gap-1 px-2.5 py-1 rounded-lg text-xs font-mono transition ${
                              selected
                                ? 'bg-rose-500 text-white font-medium shadow-xs'
                                : 'bg-white dark:bg-slate-800 text-slate-600 dark:text-slate-400 border border-slate-200 dark:border-slate-700 hover:border-slate-300'
                            }`}
                          >
                            {isCombo && <span className="text-[10px] uppercase font-mono px-1 rounded bg-purple-500/10 text-purple-600 dark:text-purple-400">Combo</span>}
                            <span>{m}</span>
                          </button>
                        );
                      })}
                    </div>
                  </div>

                  {/* Live Config Preview */}
                  <div>
                    <label className="block text-xs font-semibold text-slate-700 dark:text-slate-300 mb-1">
                      Generated Configuration Preview
                    </label>
                    <pre className="max-h-36 overflow-y-auto rounded-xl bg-slate-900 p-3 text-[11px] font-mono text-emerald-400 dark:bg-black">
                      {getAgentConfigPreview(inspectingAgent)}
                    </pre>
                  </div>

                  {/* Actions */}
                  <div className="flex items-center justify-between border-t border-slate-200 dark:border-slate-800 pt-4">
                    <button
                      type="button"
                      onClick={() => {
                        const provFlag = agentProvider !== 'auto' ? `-p ${agentProvider} ` : '';
                        const cmd = `goroute setup ${inspectingAgent.id} ${provFlag}-m ${agentPrimaryModel} -s ${agentSmallModel} --models "${agentSelectedModels.join(',')}"`;
                        navigator.clipboard.writeText(cmd);
                        showToast('Copied CLI command to clipboard!');
                      }}
                      className="flex items-center gap-1.5 rounded-xl border border-slate-200 dark:border-slate-700 px-3.5 py-2 text-xs font-semibold text-slate-700 dark:text-slate-200 hover:bg-slate-100 dark:hover:bg-slate-800 transition"
                    >
                      <Copy className="h-3.5 w-3.5" />
                      <span>Copy Command</span>
                    </button>

                    <div className="flex items-center gap-2">
                      <button
                        type="button"
                        onClick={() => setInspectingAgent(null)}
                        className="rounded-xl px-4 py-2 text-xs font-medium text-slate-500 hover:text-slate-800 dark:text-slate-400 dark:hover:text-slate-200"
                      >
                        Cancel
                      </button>
                      <button
                        type="button"
                        disabled={agentApplying}
                        onClick={() => {
                          setAgentApplying(true);
                          handleConfigureCli(inspectingAgent.id, {
                            provider: agentProvider !== 'auto' ? agentProvider : '',
                            model: agentPrimaryModel,
                            small_model: agentSmallModel,
                            models: agentSelectedModels,
                            base_url: agentCustomUrl,
                          }).then(() => {
                            openAgentInspectModal(inspectingAgent, 'config');
                          }).finally(() => setAgentApplying(false));
                        }}
                        className="flex items-center gap-1.5 rounded-xl bg-rose-600 hover:bg-rose-700 px-4 py-2 text-xs font-semibold text-white shadow-md shadow-rose-500/20 transition disabled:opacity-50"
                      >
                        <Check className="h-4 w-4" />
                        <span>{agentApplying ? 'Applying...' : 'Apply to Local Agent'}</span>
                      </button>
                    </div>
                  </div>
                </div>
              )}

              {/* TAB 3: BACKUPS */}
              {inspectModalTab === 'backups' && (
                <div className="space-y-4">
                  <p className="text-xs text-slate-500 dark:text-slate-400">
                    GoRoute automatically backs up config files before every modification or disconnect. You can restore any snapshot with 1-click.
                  </p>

                  {(!inspectConfigDetail?.backups || inspectConfigDetail.backups.length === 0) ? (
                    <div className="rounded-xl border border-dashed border-slate-300 dark:border-slate-800 p-8 text-center">
                      <History className="mx-auto h-8 w-8 text-slate-400" />
                      <h4 className="mt-2 text-xs font-semibold text-slate-700 dark:text-slate-300">No Backups Yet</h4>
                      <p className="mt-1 text-[11px] text-slate-500">
                        A backup will be created automatically whenever you configure or edit this agent.
                      </p>
                    </div>
                  ) : (
                    <div className="space-y-2">
                      {inspectConfigDetail.backups.map((b: any) => (
                        <div
                          key={b.backupId}
                          className="flex items-center justify-between rounded-xl border border-slate-200 dark:border-slate-800 bg-slate-50/50 dark:bg-slate-900/50 p-3"
                        >
                          <div>
                            <div className="font-mono text-xs font-semibold text-slate-800 dark:text-slate-200">
                              {b.filename}
                            </div>
                            <div className="mt-0.5 text-[10px] text-slate-500 dark:text-slate-400">
                              {new Date(b.createdAt).toLocaleString()} · {b.sizeBytes} bytes
                            </div>
                          </div>

                          <button
                            type="button"
                            disabled={inspectRestoring}
                            onClick={() => handleRestoreAgentBackup(inspectingAgent.id, b.backupId)}
                            className="flex items-center gap-1 rounded-lg border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-3 py-1.5 text-xs font-semibold text-slate-700 dark:text-slate-200 hover:border-rose-400 hover:text-rose-600 transition shadow-xs disabled:opacity-50"
                          >
                            <RotateCcw className={`h-3 w-3 ${inspectRestoring ? 'animate-spin' : ''}`} />
                            <span>Restore Snapshot</span>
                          </button>
                        </div>
                      ))}
                    </div>
                  )}

                  <div className="flex justify-end border-t border-slate-200 dark:border-slate-800 pt-3">
                    <button
                      type="button"
                      onClick={() => setInspectingAgent(null)}
                      className="rounded-xl px-4 py-2 text-xs font-medium text-slate-500 hover:text-slate-800 dark:text-slate-400 dark:hover:text-slate-200"
                    >
                      Close
                    </button>
                  </div>
                </div>
              )}
            </div>
          </div>
        </div>
      )}

      {/* Account Details & Edit Modal */}
      {editingAccount && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 backdrop-blur-xs p-4 animate-in fade-in duration-150">
          <div className="w-full max-w-lg rounded-2xl border border-slate-200 dark:border-slate-800 bg-white dark:bg-slate-900 shadow-2xl overflow-hidden">
            <div className="flex items-center justify-between border-b border-slate-200 dark:border-slate-800 px-6 py-4 bg-slate-50/50 dark:bg-slate-900/50">
              <div className="flex items-center gap-2">
                <div className="p-2 rounded-xl bg-rose-500/10 text-rose-600 dark:text-rose-400">
                  <Edit3 className="h-4 w-4" />
                </div>
                <div>
                  <h3 className="text-sm font-bold text-slate-900 dark:text-white">
                    Edit Account & Credentials
                  </h3>
                  <p className="text-[11px] font-mono text-slate-500 dark:text-slate-400">
                    {editingAccount.providerId} / {editingAccount.account.id}
                  </p>
                </div>
              </div>
              <button
                type="button"
                onClick={() => setEditingAccount(null)}
                className="rounded-lg p-1.5 text-slate-400 hover:text-slate-600 dark:hover:text-slate-200 transition"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            <div className="p-6 space-y-4">
              <div className="grid grid-cols-2 gap-4">
                <div>
                  <label className="block text-xs font-semibold text-slate-700 dark:text-slate-300 mb-1">
                    Pool Group
                  </label>
                  <input
                    type="text"
                    value={editAccountPool}
                    onChange={(e) => setEditAccountPool(e.target.value)}
                    placeholder="e.g. pool1, fallback, high-priority"
                    className="w-full rounded-xl border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-3 py-2 text-xs text-slate-900 dark:text-white focus:outline-none focus:ring-2 focus:ring-rose-500/20"
                  />
                  <p className="mt-1 text-[10px] text-slate-400">Accounts in the same pool load balance requests</p>
                </div>

                <div>
                  <label className="block text-xs font-semibold text-slate-700 dark:text-slate-300 mb-1">
                    Priority Weight
                  </label>
                  <input
                    type="number"
                    step="0.1"
                    min="0.1"
                    max="10.0"
                    value={editAccountWeight}
                    onChange={(e) => setEditAccountWeight(parseFloat(e.target.value) || 1.0)}
                    className="w-full rounded-xl border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-3 py-2 text-xs text-slate-900 dark:text-white focus:outline-none focus:ring-2 focus:ring-rose-500/20"
                  />
                  <p className="mt-1 text-[10px] text-slate-400">Higher weight gets proportionally more traffic</p>
                </div>
              </div>

              <div>
                <label className="block text-xs font-semibold text-slate-700 dark:text-slate-300 mb-1">
                  Account Email / Owner Label
                </label>
                <input
                  type="email"
                  value={editAccountEmail}
                  onChange={(e) => setEditAccountEmail(e.target.value)}
                  placeholder="e.g. developer@company.com"
                  className="w-full rounded-xl border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-3 py-2 text-xs text-slate-900 dark:text-white focus:outline-none focus:ring-2 focus:ring-rose-500/20"
                />
              </div>

              <div>
                <label className="block text-xs font-semibold text-slate-700 dark:text-slate-300 mb-1">
                  GCP Project ID / Organization (Optional)
                </label>
                <input
                  type="text"
                  value={editAccountProjectId}
                  onChange={(e) => setEditAccountProjectId(e.target.value)}
                  placeholder="e.g. project-enterprise-39281"
                  className="w-full rounded-xl border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-3 py-2 text-xs text-slate-900 dark:text-white focus:outline-none focus:ring-2 focus:ring-rose-500/20"
                />
              </div>

              <div>
                <label className="block text-xs font-semibold text-slate-700 dark:text-slate-300 mb-1">
                  API Key or Refresh Token (Leave blank to keep existing)
                </label>
                <input
                  type="password"
                  value={editAccountApiKey}
                  onChange={(e) => setEditAccountApiKey(e.target.value)}
                  placeholder="••••••••••••••••••••••••••••••••"
                  className="w-full rounded-xl border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-3 py-2 font-mono text-xs text-slate-900 dark:text-white focus:outline-none focus:ring-2 focus:ring-rose-500/20"
                />
              </div>

              <div className="flex items-center justify-between border-t border-slate-200 dark:border-slate-800 pt-4">
                <button
                  type="button"
                  onClick={() => handleTestPing(editingAccount.providerId, editingAccount.account.id)}
                  className="flex items-center gap-1.5 rounded-xl border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-3.5 py-2 text-xs font-semibold text-slate-700 dark:text-slate-200 hover:bg-slate-100 dark:hover:bg-slate-800 transition shadow-2xs"
                >
                  <Activity className="h-3.5 w-3.5 text-slate-400" />
                  <span>Test Ping</span>
                </button>

                <div className="flex items-center gap-2">
                  <button
                    type="button"
                    onClick={() => setEditingAccount(null)}
                    className="rounded-xl px-4 py-2 text-xs font-medium text-slate-500 hover:text-slate-800 dark:text-slate-400 dark:hover:text-slate-200 transition"
                  >
                    Cancel
                  </button>
                  <button
                    type="button"
                    disabled={editAccountSaving}
                    onClick={handleSaveAccount}
                    className="flex items-center gap-1.5 rounded-xl bg-rose-600 hover:bg-rose-700 px-4 py-2 text-xs font-semibold text-white shadow-md shadow-rose-500/20 transition disabled:opacity-50"
                  >
                    <Save className="h-4 w-4" />
                    <span>{editAccountSaving ? 'Saving...' : 'Save Changes'}</span>
                  </button>
                </div>
              </div>
            </div>
          </div>
        </div>
      )}

      {/* Edit Provider Modal (base URL) */}
      {editingProvider && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 backdrop-blur-xs p-4 animate-in fade-in duration-150">
          <div className="w-full max-w-md rounded-2xl border border-slate-200 dark:border-slate-800 bg-white dark:bg-slate-900 shadow-2xl overflow-hidden">
            <div className="flex items-center justify-between border-b border-slate-200 dark:border-slate-800 px-6 py-4 bg-slate-50/50 dark:bg-slate-900/50">
              <div className="flex items-center gap-2">
                <div className="p-2 rounded-xl bg-rose-500/10 text-rose-600 dark:text-rose-400">
                  <Edit3 className="h-4 w-4" />
                </div>
                <div>
                  <h3 className="text-sm font-bold text-slate-900 dark:text-white">
                    Edit Provider
                  </h3>
                  <p className="text-[11px] font-mono text-slate-500 dark:text-slate-400">
                    {editingProvider.id}
                  </p>
                </div>
              </div>
              <button
                type="button"
                onClick={() => setEditingProvider(null)}
                className="rounded-lg p-1.5 text-slate-400 hover:text-slate-600 dark:hover:text-slate-200 transition"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            <div className="p-6 space-y-4">
              <div>
                <label className="block text-xs font-semibold text-slate-700 dark:text-slate-300 mb-1">
                  Base URL
                </label>
                <input
                  type="text"
                  value={editingProvider.baseUrl}
                  onChange={(e) => setEditingProvider({ ...editingProvider, baseUrl: e.target.value })}
                  placeholder="https://api.example.com/v1"
                  className="w-full rounded-xl border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-3 py-2 font-mono text-xs text-slate-900 dark:text-white focus:outline-none focus:ring-2 focus:ring-rose-500/20"
                />
                <p className="mt-1 text-[10px] text-slate-400">Leave blank to keep the current upstream URL.</p>
              </div>

              <div className="flex items-center justify-end gap-2 border-t border-slate-200 dark:border-slate-800 pt-4">
                <button
                  type="button"
                  onClick={() => setEditingProvider(null)}
                  className="rounded-xl px-4 py-2 text-xs font-medium text-slate-500 hover:text-slate-800 dark:text-slate-400 dark:hover:text-slate-200 transition"
                >
                  Cancel
                </button>
                <button
                  type="button"
                  disabled={editProviderSaving}
                  onClick={handleSaveProvider}
                  className="flex items-center gap-1.5 rounded-xl bg-rose-600 hover:bg-rose-700 px-4 py-2 text-xs font-semibold text-white shadow-md shadow-rose-500/20 transition disabled:opacity-50"
                >
                  <Save className="h-4 w-4" />
                  <span>{editProviderSaving ? 'Saving...' : 'Save Changes'}</span>
                </button>
              </div>
            </div>
          </div>
        </div>
      )}

      {/* Clone Provider Modal */}
      {cloningProvider && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 backdrop-blur-xs p-4 animate-in fade-in duration-150">
          <div className="w-full max-w-md rounded-2xl border border-slate-200 dark:border-slate-800 bg-white dark:bg-slate-900 shadow-2xl overflow-hidden">
            <div className="flex items-center justify-between border-b border-slate-200 dark:border-slate-800 px-6 py-4 bg-slate-50/50 dark:bg-slate-900/50">
              <div className="flex items-center gap-2">
                <div className="p-2 rounded-xl bg-rose-500/10 text-rose-600 dark:text-rose-400">
                  <Copy className="h-4 w-4" />
                </div>
                <div>
                  <h3 className="text-sm font-bold text-slate-900 dark:text-white">
                    Clone Provider
                  </h3>
                  <p className="text-[11px] font-mono text-slate-500 dark:text-slate-400">
                    from {cloningProvider.id}
                  </p>
                </div>
              </div>
              <button
                type="button"
                onClick={() => setCloningProvider(null)}
                className="rounded-lg p-1.5 text-slate-400 hover:text-slate-600 dark:hover:text-slate-200 transition"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            <div className="p-6 space-y-4">
              <div>
                <label className="block text-xs font-semibold text-slate-700 dark:text-slate-300 mb-1">
                  New provider ID
                </label>
                <input
                  type="text"
                  value={cloningProvider.newId}
                  onChange={(e) => setCloningProvider({ ...cloningProvider, newId: e.target.value })}
                  placeholder={`${cloningProvider.id}-copy`}
                  maxLength={100}
                  className="w-full rounded-xl border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-3 py-2 font-mono text-xs text-slate-900 dark:text-white focus:outline-none focus:ring-2 focus:ring-rose-500/20"
                />
                <p className="mt-1 text-[10px] text-slate-400">Must be unique. Leave as suggested or pick another ID.</p>
              </div>

              <div>
                <label className="block text-xs font-semibold text-slate-700 dark:text-slate-300 mb-1">
                  Base URL
                </label>
                <input
                  type="text"
                  value={cloningProvider.baseUrl}
                  onChange={(e) => setCloningProvider({ ...cloningProvider, baseUrl: e.target.value })}
                  placeholder="https://api.example.com/v1"
                  className="w-full rounded-xl border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-3 py-2 font-mono text-xs text-slate-900 dark:text-white focus:outline-none focus:ring-2 focus:ring-rose-500/20"
                />
                <p className="mt-1 text-[10px] text-slate-400">Pre-filled from the source provider. Leave as-is to keep it, or edit for the clone.</p>
              </div>

              <p className="rounded-lg border border-slate-200 bg-slate-50 px-3 py-2 text-[11px] text-slate-500 dark:border-slate-800 dark:bg-slate-900/60 dark:text-slate-400">
                Copies accounts, headers and base URL. Combos and virtual-key model permissions are not copied; the clone starts as a standalone provider.
              </p>

              <div className="flex items-center justify-end gap-2 border-t border-slate-200 dark:border-slate-800 pt-4">
                <button
                  type="button"
                  onClick={() => setCloningProvider(null)}
                  className="rounded-xl px-4 py-2 text-xs font-medium text-slate-500 hover:text-slate-800 dark:text-slate-400 dark:hover:text-slate-200 transition"
                >
                  Cancel
                </button>
                <button
                  type="button"
                  disabled={cloneProviderSaving || !cloningProvider.newId.trim()}
                  onClick={handleCloneProvider}
                  className="flex items-center gap-1.5 rounded-xl bg-rose-600 hover:bg-rose-700 px-4 py-2 text-xs font-semibold text-white shadow-md shadow-rose-500/20 transition disabled:opacity-50"
                >
                  <Copy className="h-4 w-4" />
                  <span>{cloneProviderSaving ? 'Cloning...' : 'Clone Provider'}</span>
                </button>
              </div>
            </div>
          </div>
        </div>
      )}

      {/* Add Account Modal */}
      {showAddAccountModal && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 backdrop-blur-xs p-4 animate-in fade-in duration-150">
          <div className="w-full max-w-lg rounded-2xl border border-slate-200 dark:border-slate-800 bg-white dark:bg-slate-900 shadow-2xl overflow-hidden">
            <div className="flex items-center justify-between border-b border-slate-200 dark:border-slate-800 px-6 py-4 bg-slate-50/50 dark:bg-slate-900/50">
              <div className="flex items-center gap-2">
                <div className="p-2 rounded-xl bg-rose-500/10 text-rose-600 dark:text-rose-400">
                  <Plus className="h-4 w-4" />
                </div>
                <div>
                  <h3 className="text-sm font-bold text-slate-900 dark:text-white">
                    Add Connection
                  </h3>
                  <p className="text-[11px] font-mono text-slate-500 dark:text-slate-400">
                    Target Provider: {addAccountModalProvider}
                  </p>
                </div>
              </div>
              <button
                type="button"
                onClick={() => setShowAddAccountModal(false)}
                className="rounded-lg p-1.5 text-slate-400 hover:text-slate-600 dark:hover:text-slate-200 transition"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            <div className="p-6 space-y-4">
              <div>
                <label className="block text-xs font-semibold text-slate-700 dark:text-slate-300 mb-1">
                  Account Identifier / ID <span className="text-rose-500">*</span>
                </label>
                <input
                  type="text"
                  value={newAccId}
                  onChange={(e) => setNewAccId(e.target.value)}
                  placeholder="e.g. agy-acc-6, my-work-account"
                  className="w-full rounded-xl border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-3 py-2 text-xs font-mono text-slate-900 dark:text-white focus:outline-none focus:ring-2 focus:ring-rose-500/20"
                />
              </div>

              <div>
                <label className="block text-xs font-semibold text-slate-700 dark:text-slate-300 mb-1">
                  Account Email (Optional)
                </label>
                <input
                  type="email"
                  value={newAccEmail}
                  onChange={(e) => setNewAccEmail(e.target.value)}
                  placeholder="e.g. developer@company.com"
                  className="w-full rounded-xl border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-3 py-2 text-xs text-slate-900 dark:text-white focus:outline-none focus:ring-2 focus:ring-rose-500/20"
                />
              </div>

              <div className="grid grid-cols-2 gap-4">
                <div>
                  <label className="block text-xs font-semibold text-slate-700 dark:text-slate-300 mb-1">
                    Pool Group
                  </label>
                  <input
                    type="text"
                    value={newAccPool}
                    onChange={(e) => setNewAccPool(e.target.value)}
                    placeholder="pool1"
                    className="w-full rounded-xl border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-3 py-2 text-xs text-slate-900 dark:text-white focus:outline-none focus:ring-2 focus:ring-rose-500/20"
                  />
                </div>

                <div>
                  <label className="block text-xs font-semibold text-slate-700 dark:text-slate-300 mb-1">
                    Priority Weight
                  </label>
                  <input
                    type="number"
                    step="0.1"
                    min="0.1"
                    max="10.0"
                    value={newAccWeight}
                    onChange={(e) => setNewAccWeight(parseFloat(e.target.value) || 1.0)}
                    className="w-full rounded-xl border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-3 py-2 text-xs text-slate-900 dark:text-white focus:outline-none focus:ring-2 focus:ring-rose-500/20"
                  />
                </div>
              </div>

              <div>
                <label className="block text-xs font-semibold text-slate-700 dark:text-slate-300 mb-1">
                  API Key or Bearer Token
                </label>
                <input
                  type="password"
                  value={newAccApiKey}
                  onChange={(e) => setNewAccApiKey(e.target.value)}
                  placeholder="sk-ant-... or gsk_..."
                  className="w-full rounded-xl border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-3 py-2 font-mono text-xs text-slate-900 dark:text-white focus:outline-none focus:ring-2 focus:ring-rose-500/20"
                />
              </div>

              <div>
                <label className="block text-xs font-semibold text-slate-700 dark:text-slate-300 mb-1">
                  OAuth Refresh Token (For Google Antigravity / AWS Kiro / Codex)
                </label>
                <input
                  type="password"
                  value={newAccRefreshToken}
                  onChange={(e) => setNewAccRefreshToken(e.target.value)}
                  placeholder="1//0... or OAuth token string"
                  className="w-full rounded-xl border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-800 px-3 py-2 font-mono text-xs text-slate-900 dark:text-white focus:outline-none focus:ring-2 focus:ring-rose-500/20"
                />
              </div>

              <div className="flex items-center justify-end gap-2 border-t border-slate-200 dark:border-slate-800 pt-4">
                <button
                  type="button"
                  onClick={() => setShowAddAccountModal(false)}
                  className="rounded-xl px-4 py-2 text-xs font-medium text-slate-500 hover:text-slate-800 dark:text-slate-400 dark:hover:text-slate-200 transition"
                >
                  Cancel
                </button>
                <button
                  type="button"
                  disabled={addAccountSaving}
                  onClick={handleCreateAccount}
                  className="flex items-center gap-1.5 rounded-xl bg-rose-600 hover:bg-rose-700 px-4 py-2 text-xs font-semibold text-white shadow-md shadow-rose-500/20 transition disabled:opacity-50"
                >
                  <Plus className="h-4 w-4" />
                  <span>{addAccountSaving ? 'Adding...' : 'Add Connection'}</span>
                </button>
              </div>
            </div>
          </div>
        </div>
      )}

      {/* Batch Test Results Modal (OmniRoute parity) */}
      {batchTestModalData && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 backdrop-blur-xs p-4 animate-in fade-in duration-150">
          <div className="w-full max-w-xl rounded-2xl border border-slate-200 dark:border-slate-800 bg-white dark:bg-slate-900 shadow-2xl overflow-hidden">
            <div className="flex items-center justify-between border-b border-slate-200 dark:border-slate-800 px-6 py-4 bg-slate-50/50 dark:bg-slate-900/50">
              <div className="flex items-center gap-2.5">
                <div className="p-2 rounded-xl bg-emerald-500/10 text-emerald-600 dark:text-emerald-400">
                  <CheckCircle2 className="h-4 w-4" />
                </div>
                <div>
                  <h3 className="text-sm font-bold text-slate-900 dark:text-white">
                    Batch Health Test Results
                  </h3>
                  <p className="text-[11px] font-mono text-slate-500 dark:text-slate-400">
                    Provider: {batchTestModalData.providerId}
                  </p>
                </div>
              </div>
              <button
                type="button"
                onClick={() => setBatchTestModalData(null)}
                className="rounded-lg p-1.5 text-slate-400 hover:text-slate-600 dark:hover:text-slate-200 transition"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            <div className="p-6 space-y-4">
              {/* Summary pills */}
              <div className="flex flex-wrap items-center gap-2 pb-2 border-b border-slate-100 dark:border-slate-800 text-xs font-mono">
                <span className="font-semibold text-slate-700 dark:text-slate-300">
                  Total: {batchTestModalData.total}
                </span>
                <span className="rounded-md bg-emerald-500/15 text-emerald-600 dark:text-emerald-400 px-2 py-0.5 font-bold">
                  {batchTestModalData.passed} Passed
                </span>
                {batchTestModalData.failed > 0 && (
                  <span className="rounded-md bg-rose-500/15 text-rose-600 dark:text-rose-400 px-2 py-0.5 font-bold">
                    {batchTestModalData.failed} Failed
                  </span>
                )}
              </div>

              {/* Account list */}
              <div className="space-y-2 max-h-72 overflow-y-auto pr-1">
                {batchTestModalData.results.map((res, idx) => (
                  <div
                    key={res.id || idx}
                    className="flex items-center justify-between p-3 rounded-xl border border-slate-200/80 dark:border-slate-800 bg-slate-50/50 dark:bg-slate-800/50 text-xs"
                  >
                    <div className="flex items-center gap-2.5">
                      <span className={`h-2 w-2 rounded-full ${res.status === 'active' ? 'bg-emerald-500' : 'bg-rose-500'}`} />
                      <span className="font-mono font-medium text-slate-900 dark:text-white">
                        {res.id}
                      </span>
                    </div>

                    <div className="flex items-center gap-2">
                      {res.error ? (
                        <span className="font-mono text-[11px] text-rose-500 max-w-[200px] truncate" title={res.error}>
                          {res.error}
                        </span>
                      ) : (
                        <span className="font-mono text-[11px] text-emerald-500 font-semibold">
                          {res.latency_ms}ms
                        </span>
                      )}
                      <span className={`rounded px-1.5 py-0.5 font-mono text-[10px] font-bold uppercase ${
                        res.status === 'active'
                          ? 'bg-emerald-500/10 text-emerald-600 dark:text-emerald-400'
                          : 'bg-rose-500/10 text-rose-600 dark:text-rose-400'
                      }`}>
                        {res.status === 'active' ? 'Passed' : 'Failed'}
                      </span>
                    </div>
                  </div>
                ))}
              </div>

              <div className="flex justify-end pt-2">
                <button
                  type="button"
                  onClick={() => setBatchTestModalData(null)}
                  className="rounded-xl bg-slate-900 dark:bg-slate-100 text-white dark:text-slate-900 px-4 py-2 text-xs font-semibold hover:opacity-90 transition"
                >
                  Done
                </button>
              </div>
            </div>
          </div>
        </div>
      )}

      {/* System Restart Modal */}
      {showRestartModal && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 backdrop-blur-xs p-4 animate-in fade-in duration-150">
          <div className="w-full max-w-md rounded-2xl border border-slate-200 bg-white p-6 shadow-2xl dark:border-slate-800 dark:bg-slate-900">
            <div className="flex items-center gap-3">
              <div className="flex h-10 w-10 items-center justify-center rounded-xl bg-amber-500/10 text-amber-500">
                <RotateCcw className="h-5 w-5" />
              </div>
              <div>
                <h3 className="text-sm font-bold text-slate-900 dark:text-white">Restart GoRoute Daemon?</h3>
                <p className="text-xs text-slate-500 dark:text-slate-400">This will reload all configurations, provider pools, and reconnect memory.</p>
              </div>
            </div>
            <div className="mt-6 flex justify-end gap-2.5">
              <button
                type="button"
                onClick={() => setShowRestartModal(false)}
                className="rounded-lg border border-slate-200 px-4 py-2 text-xs font-semibold text-slate-700 hover:bg-slate-50 dark:border-slate-700 dark:text-slate-300 dark:hover:bg-slate-800 transition"
              >
                Cancel
              </button>
              <button
                type="button"
                disabled={isRestarting}
                onClick={handleSystemRestart}
                className="rounded-lg bg-amber-500 px-4 py-2 text-xs font-semibold text-white shadow-xs hover:bg-amber-600 transition disabled:opacity-50"
              >
                {isRestarting ? 'Restarting...' : 'Restart Now'}
              </button>
            </div>
          </div>
        </div>
      )}

      {/* System Shutdown Modal */}
      {showShutdownModal && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 backdrop-blur-xs p-4 animate-in fade-in duration-150">
          <div className="w-full max-w-md rounded-2xl border border-slate-200 bg-white p-6 shadow-2xl dark:border-slate-800 dark:bg-slate-900">
            <div className="flex items-center gap-3">
              <div className="flex h-10 w-10 items-center justify-center rounded-xl bg-rose-500/10 text-rose-500">
                <Power className="h-5 w-5" />
              </div>
              <div>
                <h3 className="text-sm font-bold text-slate-900 dark:text-white">Shutdown GoRoute Daemon?</h3>
                <p className="text-xs text-slate-500 dark:text-slate-400">The gateway process will terminate immediately. CLI agents will lose connection.</p>
              </div>
            </div>
            <div className="mt-6 flex justify-end gap-2.5">
              <button
                type="button"
                onClick={() => setShowShutdownModal(false)}
                className="rounded-lg border border-slate-200 px-4 py-2 text-xs font-semibold text-slate-700 hover:bg-slate-50 dark:border-slate-700 dark:text-slate-300 dark:hover:bg-slate-800 transition"
              >
                Cancel
              </button>
              <button
                type="button"
                disabled={isShuttingDown}
                onClick={handleSystemShutdown}
                className="rounded-lg bg-rose-600 px-4 py-2 text-xs font-semibold text-white shadow-xs hover:bg-rose-700 transition disabled:opacity-50"
              >
                {isShuttingDown ? 'Shutting down...' : 'Shutdown Process'}
              </button>
            </div>
          </div>
        </div>
      )}

    </div>
  );
}
