import { z } from "zod";
import type { AuthSettings, ExecutionSettings, ModelSettings, RunnerCapabilities } from "./api/generated/models/index";

const integer = (label: string, min: number, max: number) => z.string()
  .trim()
  .regex(/^\d+$/, `${label}请填写整数`)
  .transform(Number)
  .pipe(z.number().int().min(min, `${label}不能小于 ${min}`).max(max, `${label}不能大于 ${max}`));

const taskQuota = (label: string, max = Number.MAX_SAFE_INTEGER) => z.string()
  .trim()
  .regex(/^\d+$/, `${label}请填写 0 或正整数`)
  .transform(Number)
  .refine((value) => Number.isSafeInteger(value) && value >= 0 && value <= max, `${label}数值过大或无法准确保存`);
// Keep MiB-to-byte conversion within the backend's signed 64-bit integer range.
const maxMiB = 8796093022207;

export const executionFields = [
  { key: "maxConcurrent", label: "同时执行任务数", min: 1, max: 4, group: "运行限制" },
  { key: "timeoutSeconds", label: "单次最长运行时间（秒）", min: 0, max: 3600, group: "运行限制", hint: "填 0 表示不设超时。" },
  { key: "memoryMb", label: "内存上限（MiB）", min: 64, max: 8192, group: "运行限制", resource: true },
  { key: "cpuMillis", label: "CPU 上限（毫核）", min: 100, max: 8000, group: "运行限制", resource: true, hint: "1000 毫核 = 1 核 CPU。" },
  { key: "pids", label: "进程数上限（PID）", min: 16, max: 512, group: "运行限制", resource: true },
  { key: "workspaceMb", label: "代码快照大小（MiB）", min: 0, group: "用量上限（0 为不限）" },
  { key: "maxFiles", label: "代码文件数量", min: 0, group: "用量上限（0 为不限）" },
  { key: "artifactMb", label: "执行产物大小（MiB）", min: 0, group: "用量上限（0 为不限）" },
  { key: "maxToolCalls", label: "工具调用次数", min: 0, group: "用量上限（0 为不限）" },
  { key: "maxTokens", label: "单次模型用量（Token）", min: 0, group: "用量上限（0 为不限）", hint: "填 0 表示不设单次上限，执行前会预占当日剩余总额度，结束后按实际消耗结算。" },
  { key: "jobRetryAttempts", label: "后台任务最大尝试次数", min: 1, max: 10, group: "重试策略", hint: "包含首次执行。" },
  { key: "jobRetryBaseSeconds", label: "后台任务初始重试间隔（秒）", min: 1, max: 3600, group: "重试策略" },
  { key: "jobRetryMaxSeconds", label: "后台任务最大重试间隔（秒）", min: 1, max: 86400, group: "重试策略" },
  { key: "externalRetryAttempts", label: "平台发送自动重试次数", min: 0, max: 5, group: "重试策略", hint: "填 0 表示不自动重试。" },
  { key: "externalRetryDelaySeconds", label: "平台发送重试间隔（秒）", min: 1, max: 86400, group: "重试策略" },
] as const;

type ExecutionNumberField = typeof executionFields[number]["key"];
export type ExecutionFormValues = Record<ExecutionNumberField, string> & {
  resourceLimits: "required" | "disabled";
  networkMode: "none" | "bridge";
  readOnlyRootfs: boolean;
  testWorkspaceWritable: boolean;
};

export function executionFormValues(settings: ExecutionSettings): ExecutionFormValues {
  return {
    resourceLimits: settings.resourceLimits === "disabled" ? "disabled" : "required",
    networkMode: settings.networkMode === "bridge" ? "bridge" : "none",
    readOnlyRootfs: settings.readOnlyRootfs ?? true,
    testWorkspaceWritable: settings.testWorkspaceWritable ?? false,
    maxConcurrent: String(settings.maxConcurrent ?? ""),
    timeoutSeconds: String(settings.timeoutSeconds ?? ""),
    memoryMb: String(settings.memoryMb ?? ""),
    cpuMillis: String(settings.cpuMillis ?? ""),
    pids: String(settings.pids ?? ""),
    workspaceMb: String(settings.workspaceMb ?? 0),
    maxFiles: String(settings.maxFiles ?? 0),
    maxToolCalls: String(settings.maxToolCalls ?? 0),
    maxTokens: String(settings.maxTokens ?? 0),
    artifactMb: String(settings.artifactMb ?? 0),
    jobRetryAttempts: String(settings.jobRetryAttempts ?? 5),
    jobRetryBaseSeconds: String(settings.jobRetryBaseSeconds ?? 2),
    jobRetryMaxSeconds: String(settings.jobRetryMaxSeconds ?? 64),
    externalRetryAttempts: String(settings.externalRetryAttempts ?? 0),
    externalRetryDelaySeconds: String(settings.externalRetryDelaySeconds ?? 60),
  };
}

const executionSchema = z.object({
  resourceLimits: z.enum(["required", "disabled"]),
  networkMode: z.enum(["none", "bridge"]),
  readOnlyRootfs: z.boolean(),
  testWorkspaceWritable: z.boolean(),
  maxConcurrent: integer("同时执行任务数", 1, 4),
  timeoutSeconds: integer("单次最长运行时间", 0, 3600),
  memoryMb: integer("内存上限", 64, 8192),
  cpuMillis: integer("CPU 上限", 100, 8000),
  pids: integer("进程数上限", 16, 512),
  workspaceMb: taskQuota("代码快照大小", maxMiB),
  maxFiles: taskQuota("代码文件数量"),
  maxToolCalls: taskQuota("工具调用次数"),
  maxTokens: taskQuota("单次模型用量"),
  artifactMb: taskQuota("执行产物大小", maxMiB),
  jobRetryAttempts: integer("后台任务最大尝试次数", 1, 10),
  jobRetryBaseSeconds: integer("后台任务初始重试间隔", 1, 3600),
  jobRetryMaxSeconds: integer("后台任务最大重试间隔", 1, 86400),
  externalRetryAttempts: integer("平台发送自动重试次数", 0, 5),
  externalRetryDelaySeconds: integer("平台发送重试间隔", 1, 86400),
}).refine((value) => value.resourceLimits !== "disabled" || value.maxConcurrent === 1, {
  path: ["maxConcurrent"], message: "关闭资源限制时，同时执行任务数必须为 1",
});

export function executionSettingsPayload(values: ExecutionFormValues, version: number) {
  return { ...executionSchema.parse(values), expectedVersion: version };
}

export function changeResourceLimits(values: ExecutionFormValues, mode: ExecutionFormValues["resourceLimits"]): ExecutionFormValues {
  return { ...values, resourceLimits: mode, maxConcurrent: mode === "disabled" ? "1" : values.maxConcurrent };
}

export type ModelFormValues = {
  enabled: boolean;
  baseUrl: string;
  modelName: string;
  apiKey: string;
  clearApiKey: boolean;
  allowHttp: boolean;
  jsonMode: "json_schema" | "json_object";
  maxTokensField: "max_tokens" | "max_completion_tokens";
  maxDailyTokens: string;
};

export function modelFormValues(settings: ModelSettings): ModelFormValues {
  return {
    enabled: settings.enabled ?? false,
    baseUrl: settings.baseUrl ?? "",
    modelName: settings.modelName ?? "",
    apiKey: "",
    clearApiKey: false,
    allowHttp: settings.allowHttp ?? false,
    jsonMode: settings.jsonMode === "json_object" ? "json_object" : "json_schema",
    maxTokensField: settings.maxTokensField === "max_completion_tokens" ? "max_completion_tokens" : "max_tokens",
    maxDailyTokens: String(settings.maxDailyTokens ?? ""),
  };
}

const modelSchema = z.object({
  enabled: z.boolean(),
  baseUrl: z.string().trim().max(2048, "API 地址不能超过 2048 个字符"),
  modelName: z.string().trim().max(200, "模型名称不能超过 200 个字符").regex(/^[^\r\n\0]*$/, "模型名称不能包含换行或空字符"),
  apiKey: z.string().trim().max(8192, "API 密钥不能超过 8192 个字符").regex(/^[^\r\n\0]*$/, "API 密钥不能包含换行或空字符"),
  clearApiKey: z.boolean(),
  allowHttp: z.boolean(),
  jsonMode: z.enum(["json_schema", "json_object"]),
  maxTokensField: z.enum(["max_tokens", "max_completion_tokens"]),
  maxDailyTokens: integer("每日模型用量上限", 1, 1000000000),
}).superRefine((value, ctx) => {
  if (value.enabled && !value.baseUrl) ctx.addIssue({ code: "custom", path: ["baseUrl"], message: "启用模型前，请填写 API 地址" });
  if (value.enabled && !value.modelName) ctx.addIssue({ code: "custom", path: ["modelName"], message: "启用模型前，请填写模型名称" });
  if (value.baseUrl) {
    try {
      const url = new URL(value.baseUrl);
      if (!["https:", "http:"].includes(url.protocol) || url.username || url.password || value.baseUrl.includes("?") || value.baseUrl.includes("#"))
        throw new Error("invalid URL");
      if (url.protocol === "http:" && !value.allowHttp)
        ctx.addIssue({ code: "custom", path: ["baseUrl"], message: "请使用 HTTPS 地址；如需在内网或本地使用 HTTP，请先开启“允许 HTTP 地址”" });
    } catch {
      ctx.addIssue({ code: "custom", path: ["baseUrl"], message: "请填写有效的 HTTP(S) API 地址，且不要包含账号、密码、查询参数或锚点" });
    }
  }
  if (value.clearApiKey && value.apiKey)
    ctx.addIssue({ code: "custom", path: ["apiKey"], message: "不能同时选择“清除已有密钥”并填写新密钥" });
});

export function modelSettingsPayload(values: ModelFormValues, version: number, existing?: ModelSettings) {
  const { apiKey, ...settings } = modelSchema.parse(values);
  const normalizeAddress = (value: string) => value.trim().replace(/\/+$/, "");
  if (existing?.apiKeyConfigured && normalizeAddress(settings.baseUrl) !== normalizeAddress(existing.baseUrl ?? "") && !apiKey && !settings.clearApiKey)
    throw new Error("更换 API 地址时，请重新填写密钥或选择清除已有密钥");
  return { ...settings, ...(apiKey ? { apiKey } : {}), expectedVersion: version };
}

export const defaultAccessTokenTtlMinutes = 7 * 24 * 60;
export const defaultRefreshTokenTtlMinutes = 30 * 24 * 60;
export const minAuthTokenTtlMinutes = 5;
export const maxAccessTokenTtlMinutes = 90 * 24 * 60;
export const maxRefreshTokenTtlMinutes = 180 * 24 * 60;

export type AuthFormValues = {
  accessTokenTtlMinutes: string;
  refreshTokenTtlMinutes: string;
};

export function authFormValues(settings: AuthSettings): AuthFormValues {
  return {
    accessTokenTtlMinutes: String(settings.accessTokenTtlMinutes ?? defaultAccessTokenTtlMinutes),
    refreshTokenTtlMinutes: String(settings.refreshTokenTtlMinutes ?? defaultRefreshTokenTtlMinutes),
  };
}

const authSchema = z.object({
  accessTokenTtlMinutes: integer("Access Token 有效期", minAuthTokenTtlMinutes, maxAccessTokenTtlMinutes),
  refreshTokenTtlMinutes: integer("Refresh Token 有效期", minAuthTokenTtlMinutes, maxRefreshTokenTtlMinutes),
}).refine((value) => value.refreshTokenTtlMinutes >= value.accessTokenTtlMinutes, {
  path: ["refreshTokenTtlMinutes"],
  message: "Refresh Token 有效期不能小于 Access Token 有效期",
});

export function authSettingsPayload(values: AuthFormValues, version: number) {
  return { ...authSchema.parse(values), expectedVersion: version };
}

export function formatDurationMinutes(raw: string | number): string {
  const value = typeof raw === "number" ? raw : Number(raw.trim());
  if (!Number.isInteger(value) || value <= 0) return "无效时长";
  const days = Math.floor(value / 1440);
  const hours = Math.floor((value % 1440) / 60);
  const minutes = value % 60;
  const parts: string[] = [];
  if (days > 0) parts.push(`${days} 天`);
  if (hours > 0) parts.push(`${hours} 小时`);
  if (minutes > 0 || parts.length === 0) parts.push(`${minutes} 分钟`);
  return parts.join(" ");
}

export function settingsValidationMessage(error: unknown): string {
  return error instanceof z.ZodError ? error.issues[0]?.message ?? "请检查填写内容" : error instanceof Error ? error.message : "请检查填写内容";
}

export function runtimeHostKnown(runtime?: RunnerCapabilities | null): boolean {
  if (runtime?.machines) return runtime.machines.length > 0 && runtime.machines.every(runtimeHostKnown);
  return runtime?.reachable === true && runtime.errorEscaped !== "runner runtime unavailable";
}

export function cgroupRuntimeLabel(runtime?: RunnerCapabilities | null): string {
  if (!runtime?.cgroupVersion) return "资源限制状态未知";
  const driver = runtime.cgroupDriver === "none"
    ? "未启用资源控制驱动"
    : runtime.cgroupDriver ? `${runtime.cgroupDriver} 驱动` : "驱动信息未提供";
  return `cgroup v${runtime.cgroupVersion} · ${driver}`;
}

export function executionRuntimeIssue(runtime?: RunnerCapabilities | null): { message: string; modelLink?: boolean } | undefined {
  if (!runtime?.reachable) return undefined;
  if (!runtimeHostKnown(runtime)) return { message: "容器环境检查未通过，请检查 Rootless Docker、运行目录和磁盘空间。" };
  if (runtime.rootless === false || runtime.filesystemReady === false || runtime.errorEscaped === "runner isolation preflight unavailable")
    return { message: "隔离检查未通过，请检查 Rootless Docker、数据目录和磁盘空间。" };
  if (runtime.settingsConfigured === false || runtime.errorEscaped === "runner settings unavailable")
    return { message: "执行配置未同步，请保存任务执行设置，并检查机器能否访问 API。" };
  if (runtime.resourceLimits === "required" && runtime.supportsResourceLimits === false)
    return { message: "当前机器不支持资源限制，请检查宿主机 cgroup 配置。仅内部开发环境可关闭限制。" };
  if (runtime.modelConfigured === false || runtime.errorEscaped === "model settings are missing, disabled or invalid")
    return { message: "模型未就绪，请到“模型接口”启用并保存。", modelLink: true };
  if (runtime.errorEscaped || runtime.ready === false)
    return { message: "运行机器不可用，请检查 Runner 服务日志后刷新。" };
  return undefined;
}

export type RuntimeMachineView = {
  key: string;
  name?: string;
  status: string;
  connected: boolean;
  ready: boolean;
  capabilities: [string, string][];
  resourceSummary?: string;
  sandboxItems: [string, string][];
  issue?: { message: string; modelLink?: boolean };
};

export function describeRuntimeMachine(runtime?: RunnerCapabilities | null, index = 0): RuntimeMachineView {
  const connected = runtime?.reachable === true;
  const ready = connected && runtime?.ready === true;
  const hostKnown = runtimeHostKnown(runtime);
  const status = !connected ? "未连接" : ready ? "已就绪" : runtime?.ready === false ? "未就绪" : "检查中";
  const capability = (value: boolean | null | undefined, yes: string, no: string) =>
    value === true ? yes : value === false ? no : "待确认";

  if (!connected) {
    return {
      key: runtime?.id ?? runtime?.name ?? `machine-${index}`,
      name: runtime?.name ?? undefined,
      status,
      connected: false,
      ready: false,
      capabilities: [],
      sandboxItems: [],
    };
  }

  const resourceMode =
    runtime?.resourceLimits === "disabled"
      ? "未启用 CPU / 内存 / 进程限制"
      : runtime?.resourceLimits === "required"
        ? "启用资源限制"
        : "待确认";

  return {
    key: runtime?.id ?? runtime?.name ?? `machine-${index}`,
    name: runtime?.name ?? undefined,
    status,
    connected: true,
    ready,
    capabilities: [
      ["Rootless 容器环境", capability(hostKnown ? runtime?.rootless : undefined, "已就绪", "未通过")],
      ["运行盘与目录", capability(hostKnown ? runtime?.filesystemReady : undefined, "已就绪", "需检查")],
      ["CPU / 内存 / 进程限制", capability(hostKnown ? runtime?.supportsResourceLimits : undefined, "支持", "不支持")],
      ["执行配置", capability(runtime?.settingsConfigured, "已同步", "未同步")],
      ["模型接口", capability(runtime?.modelConfigured, "已启用", "未就绪")],
      ["正在运行", `${runtime?.activeRuns ?? "—"} 个任务`],
    ],
    resourceSummary: `资源模式：${resourceMode}；并发上限 ${runtime?.maxConcurrent ?? "—"} 个任务。${cgroupRuntimeLabel(runtime)}。`,
    sandboxItems: [
      ["网络", runtime?.networkMode === "bridge" ? "可联网" : runtime?.networkMode === "none" ? "离线" : "待确认"],
      ["根文件系统", capability(runtime?.readOnlyRootfs, "只读", "可写")],
      ["测试目录", capability(runtime?.testWorkspaceWritable, "临时副本可写", "只读")],
    ],
    issue: executionRuntimeIssue(runtime),
  };
}

export function describeRuntimeMachines(runtime?: RunnerCapabilities | null): RuntimeMachineView[] {
  if (runtime?.machines?.length) {
    return runtime.machines.map((item, idx) => describeRuntimeMachine(item, idx));
  }
  return [describeRuntimeMachine(runtime, 0)];
}
