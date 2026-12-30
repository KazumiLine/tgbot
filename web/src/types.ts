export interface Account {
  id: number;
  name: string;
  phone: string;
  tg_user_id: number;
  api_id: number;
  status: string;
  persona: string;
  operator_user_id: number;
  model_profile_id: string;
  utility_profile_id: string;
  // 選工具模型：主選 / 備選（空字串 = 未設定，沿用工具/輕量模型）
  tool_selector_profile_id?: string;
  tool_selector_fallback_profile_id?: string;
  enabled: boolean;
  // 後端以 0/1 回傳；是否自動在 bio 標明 AI 助理（預設開）
  auto_bio: boolean | number;
  // 每日 token 預算，0 = 未設定/不限
  daily_token_budget: number;
  has_session: boolean;
}

export interface ApprovalGrant {
  id: string;
  account_id: string;
  kind: string;
  scope: string;
  chat_id: number;
  pattern: string;
  created_at: string;
}

export interface Dialog {
  chat_id: number;
  chat_type: string;
  title: string;
  unread: number;
  last_text: string;
}

export interface LoginState {
  stage: 'idle' | 'waiting_qr' | 'waiting_code' | 'waiting_2fa' | 'done' | 'error';
  qr_url: string;
  phone: string;
  error: string;
  user_id: number;
  username: string;
  first_name: string;
}

export interface ModelProfile {
  id: number;
  name: string;
  provider: 'openai' | 'anthropic' | 'gemini' | 'ollama';
  base_url: string;
  model: string;
  has_key: boolean;
  temperature: number;
  max_tokens: number;
  // 思考：後端以 0/1 回傳，預設 1（開，不送 reasoning_effort）
  thinking?: boolean | number;
}

export interface Skill {
  id: number;
  account_id: number;
  name: string;
  summary: string;
  content: string;
  enabled: boolean;
}

export interface ChatPolicy {
  id: number;
  account_id: number;
  chat_id: number;
  chat_type: string;
  title: string;
  accepted: boolean;
  full_access: boolean;
  selective: boolean;
  rules: string;
  selective_conditions?: string;
  sampling_mode?: string;
  sampling_interval_min?: number;
  debounce_sec?: number;
  lookback_count?: number;
  max_concurrent_sessions?: number;
  last_processed_msg_id?: number;
}

export interface ToolPermission {
  tool_name: string;
  description: string;
  enabled: boolean;
}

export interface McpServer {
  id: number;
  account_id: number;
  name: string;
  transport: 'stdio' | 'http';
  command: string;
  args: string[] | string;
  url: string;
  enabled: boolean;
}

export interface Wallet {
  id: number;
  label: string;
  chain: 'tron' | 'eth';
  address: string;
  limit_single: number | string;
  limit_daily: number | string;
}

export interface Balance {
  asset: string;
  amount: number | string;
}

export interface AddressBookEntry {
  id: number;
  label: string;
  chain: string;
  address: string;
}

export interface PaymentIntent {
  id: number;
  wallet_label: string;
  chain: string;
  asset: string;
  to_address: string;
  amount: number | string;
  status: string;
  tx_hash: string;
  created_at: string;
}

export interface Routine {
  id: string;
  account_id: string;
  name: string;
  kind: 'routine' | 'proactive' | 'heartbeat' | 'goal';
  prompt: string;
  chat_id: number;
  interval_minutes: number;
  cron_expr?: string;
  run_at?: string;
  timezone?: string;
  trigger_type?: string;
  trigger_condition?: string;
  outcome?: string;
  enabled: boolean;
  next_run_at: string;
  last_status: string;
  fail_count: number;
}

export interface WCPaymentRequest {
  id: string;
  account_id: string;
  chat_id: number;
  chain: string;
  chain_id: string;
  token: string;
  token_address?: string;
  to_address: string;
  amount: string;
  memo?: string;
  wc_uri: string;
  qr_path?: string;
  wallet_address?: string;
  status: string;
  tx_hash?: string;
  explorer_url?: string;
  error?: string;
  deep_links?: Record<string, string>;
  created_at: string;
  updated_at: string;
  expires_at: string;
}

export interface AuditEntry {
  id: number;
  account_id: number;
  initiator: string;
  tool: string;
  args: string;
  result: string;
  error: string;
  created_at: string;
}

export interface UsageRow {
  model: string;
  calls: number;
  prompt_tokens: number;
  completion_tokens: number;
  cached_tokens?: number;
  /** 0..1 */
  cache_hit_rate?: number;
}

export interface LogEntry {
  id?: number;
  account_id?: string;
  chat_id?: number;
  level: string;
  message: string;
  created_at: string;
}

export interface Memory {
  id: string;
  scope: string;
  content: string;
  status: string;
  created_at: string;
  source?: string;
  pinned?: boolean;
  replaces_id?: string;
  superseded_by?: string;
}

export interface Settings {
  global_instructions: string;
  web_search_url: string;
  tron_grid_api_key_set: boolean;
  cursor_api_key_set: boolean;
  cursor_repo_url?: string;
  cursor_repo_ref?: string;
  cursor_env_type?: string;
  cursor_env_name?: string;
  cursor_model?: string;
  cursor_project_repos?: string;
  energy_provider: string;
  walletconnect_project_id?: string;
  helper_bot_token_set?: boolean;
  helper_bot_username?: string;
  public_base_url?: string;
  helper_bot_app_short_name?: string;
  helper_bot_main_app_enabled?: string;
  memory_retrieval_mode?: string;
  memory_embedding_provider?: string;
  memory_embedding_profile_id?: string;
  memory_embedding_base_url?: string;
  memory_embedding_model?: string;
  memory_embedding_api_key_set?: boolean;
  memory_retrieval_top_k?: string;
  memory_core_max_items?: string;
  memory_core_max_runes?: string;
  memory_learning_profile_id?: string;
  memory_embedding_resolved?: { provider: string; base_url: string; model: string; source: string; has_key: boolean };
  decision_provider?: string;
  gemini_api_key_set?: boolean;
  gemini_decision_model?: string;
  cloudflare_account_id?: string;
  cloudflare_api_token_set?: boolean;
  clef_model?: string;
  decision_tool_selection?: string;
  decision_selective_reply?: string;
  decision_memory_rerank?: string;
  decision_tool_threshold?: string;
  decision_reply_threshold?: string;
  decision_memory_threshold?: string;
  decision_memory_candidates?: string;
  chat_default_sampling_mode?: string;
  chat_default_sampling_interval_min?: string;
  chat_default_debounce_sec?: string;
  chat_default_lookback_count?: string;
  chat_default_max_concurrent_sessions?: string;
  chat_default_reply_strategy?: string;
}

export interface Dashboard {
  accounts: Account[];
  counts: {
    accounts: number;
    routines: number;
    wallets: number;
    pending_payments: number;
    pending_memories: number;
  };
  usage_today: {
    prompt_tokens: number;
    completion_tokens: number;
    calls: number;
    cached_tokens?: number;
    /** 0..1 */
    cache_hit_rate?: number;
  };
  recent_audit: AuditEntry[];
}

export interface AgentJob {
  id: string;
  account_id: string;
  chat_id: number;
  chat_title: string;
  trigger_source: string;
  user_prompt: string;
  status: 'running' | 'waiting_input' | 'done' | 'failed' | 'canceled' | string;
  iteration_count: number;
  tool_call_count: number;
  memory_edits?: number;
  context_tokens?: number;
  final_reply: string;
  error_text: string;
  started_at: string;
  updated_at: string;
  cursor_agent_id?: string;
  cursor_run_id?: string;
  cursor_agent_url?: string;
  finished_at: string;
}

export interface AgentJobStep {
  id: number;
  job_id: string;
  seq: number;
  iteration: number;
  kind: 'model_start' | 'model_end' | 'tool_start' | 'tool_end' | 'assistant_text' | 'status' | 'error' | string;
  tool_name: string;
  summary: string;
  reasoning?: string;
  duration_ms: number;
  is_error: boolean;
  created_at: string;
}

export interface AgentJobDetail {
  job: AgentJob;
  steps: AgentJobStep[];
}
