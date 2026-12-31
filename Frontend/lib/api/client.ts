"use client";
import useSWR, { mutate } from "swr";
import { AnonymousAuthenticationProvider } from "@microsoft/kiota-abstractions";
import {
  FetchRequestAdapter,
  HttpClient,
} from "@microsoft/kiota-http-fetchlibrary";
import {
  createAgentOwlClient,
  type AgentOwlClient,
} from "./generated/agentOwlClient";
import type {
  Action,
  CliAuthAction,
  WorkspaceCLIAction,
  AuthSettingsUpdate,
  CaseEscaped,
  Channel,
  ChannelSyncRequest,
  LarkReplyRequest,
  Confirmation,
  Connector,
  Decision,
  ExecutionSettingsUpdate,
  Feedback,
  IdentityBinding,
  JobRetry,
  JobIgnore,
  Knowledge,
  KnowledgeSource,
  ModelSettingsUpdate,
  OwnerRoute,
  Policy,
  Relation,
  ReplyRequest,
  ReplySubmitRequest,
  Repository,
  RuntimeMachine,
  TaskInputAction_action,
  TaskThreadChange_relation,
  User,
  VersionRequest,
} from "./generated/models";
import type { JobsRequestBuilderGetQueryParameters as JobsQuery } from "./generated/api/v1/jobs";
import type { CasesRequestBuilderGetQueryParameters as ListQuery } from "./generated/api/v1/cases";
import type { PullRequestsRequestBuilderGetQueryParameters as PullRequestsQuery } from "./generated/api/v1/pullRequests";
import type { SettingsResource } from "@/lib/settings";

export class ApiError extends Error {
  constructor(
    public status: number,
    message: string,
    public code?: string,
  ) {
    super(message);
    this.name = "ApiError";
  }
}
let sdk: AgentOwlClient | undefined;
let csrfToken = "";
const uncertainRequests = new Map<string, string>();

function client() {
  if (sdk) return sdk;
  const http = new HttpClient(async (url, init) => {
    const headers = new Headers(init.headers);
    const method = init.method?.toUpperCase() ?? "GET";
    const mutation = !["GET", "HEAD", "OPTIONS"].includes(method);
    const path = new URL(url).pathname;
    let fingerprint: string | undefined;
    if (mutation) {
      if (csrfToken) headers.set("X-CSRF-Token", csrfToken);
      // Keep the same key when a network interruption leaves the result unknown.
      const digest = await crypto.subtle.digest(
        "SHA-256",
        new TextEncoder().encode(
          `${method}:${path}:${String(init.body ?? "")}`,
        ),
      );
      fingerprint = Array.from(new Uint8Array(digest))
        .map((byte) => byte.toString(16).padStart(2, "0"))
        .join("");
      const key = uncertainRequests.get(fingerprint) ?? crypto.randomUUID();
      uncertainRequests.set(fingerprint, key);
      headers.set("Idempotency-Key", key);
    }
    let response: Response;
    try {
      response = await fetch(url, {
        ...init,
        headers,
        credentials: "same-origin",
        cache: "no-store",
      });
    } catch {
      throw new ApiError(
        0,
        "网络连接中断，暂无法确认操作是否生效。请勿改动内容，直接重试即可避免重复提交。",
      );
    }
    if (fingerprint && (response.ok || response.status < 500))
      uncertainRequests.delete(fingerprint);
    if (!response.ok) {
      const problem = (await response
        .clone()
        .json()
        .catch(() => ({}))) as {
        detail?: string;
        title?: string;
        code?: string;
      };
      if (response.status === 401 && path !== "/api/v1/me")
        void mutate("me");
      if (response.status === 409)
        void mutate((key) => typeof key !== "string" || key !== "me");
      const message =
        problem.detail || problem.title || `请求失败（${response.status}）`;
      throw new ApiError(
        response.status,
        response.status === 409
          ? `${message.replace(/。+$/, "")}。请刷新页面后重试。`
          : message,
        problem.code,
      );
    }
    return response;
  });
  const adapter = new FetchRequestAdapter(
    new AnonymousAuthenticationProvider(),
    undefined,
    undefined,
    http,
  );
  adapter.baseUrl = window.location.origin;
  sdk = createAgentOwlClient(adapter);
  return sdk;
}

function query(queryParameters: ListQuery = {}) {
  return { queryParameters };
}
const resource = () => client().api.v1;

export const api = {
  authConfig: () => client().auth.config.get(),
  async me() {
    const user = await resource().me.get();
    csrfToken = user?.csrfToken ?? "";
    return user;
  },
  async logout() {
    await client().auth.logout.post();
    csrfToken = "";
    uncertainRequests.clear();
    await mutate(() => true, undefined, { revalidate: false });
  },
  updateProfile: (body: User) => resource().me.patch(body),
  myIdentities: () => resource().me.identities.get(),
  bindIdentity: (connectorId: string) =>
    resource().me.identities.bind.post({ connectorId }),
  unbindIdentity: (id: string, expectedVersion: number) =>
    resource().me.identities.byId(id).delete({ expectedVersion }),
  dashboard: () => resource().dashboard.get(),
  cases: (q?: ListQuery) => resource().cases.get(query(q)),
  pullRequests: (q?: PullRequestsQuery) =>
    resource().pullRequests.get({ queryParameters: q ?? {} }),
  pullRequest: (id: string) => resource().pullRequests.byId(id).get(),
  summarizePullRequest: (id: string) =>
    resource().pullRequests.byId(id).summarize.post(),
  case: (id: string) => resource().cases.byId(id).get(),
  caseChat: (id: string) => resource().cases.byId(id).chat.get(),
  chats: (cursor: string) => resource().chats.get({ queryParameters: { cursor } }),
  startChat: (question: string) => resource().chats.post({ question }),
  chatTurns: (id: string) => resource().chats.byId(id).turns.get(),
  askChat: (id: string, question: string) => resource().chats.byId(id).turns.post({ question }),
  askCase: (id: string, question: string) =>
    resource().cases.byId(id).chat.post({ question }),
  createCase: (body: CaseEscaped) => resource().cases.post(body),
  updateCase: (id: string, body: CaseEscaped) =>
    resource().cases.byId(id).patch(body),
  caseAction: (id: string, body: Action) =>
    resource().cases.byId(id).actions.post(body),
  caseFeedback: (id: string, body: Feedback) =>
    resource().cases.byId(id).feedback.post(body),
  caseAttachmentContent: (id: string, index: number, version: number) =>
    resource()
      .cases.byId(id)
      .attachments.byIndex(index)
      .content.get({
        queryParameters: { expectedVersion: version },
      }),
  relateCase: (id: string, body: Relation) =>
    resource().cases.byId(id).relations.post(body),
  reply: (id: string, body: ReplyRequest) =>
    resource().cases.byId(id).replyDrafts.post(body),
  submitReply: (id: string, body: ReplySubmitRequest) =>
    resource().replies.byId(id).submit.post(body),
  confirmDevelopment: (id: string, body: Confirmation) =>
    resource().cases.byId(id).developmentConfirmations.post(body),
  approvals: (q?: ListQuery) => resource().approvals.get(query(q)),
  approval: (id: string) => resource().approvals.byId(id).get(),
  decide: (id: string, body: Decision) =>
    resource().approvals.byId(id).decisions.post(body),
  reevaluateAdmission: (id: string) =>
    resource().admissionDecisions.byId(id).actions.post({ action: "reevaluate" }),
  tasks: (q?: ListQuery) => resource().developmentTasks.get(query(q)),
  task: (id: string) => resource().developmentTasks.byId(id).get(),
  taskRuntime: (id: string, cursor?: string) =>
    resource()
      .developmentTasks.byId(id)
      .runtime.get({ queryParameters: cursor ? { cursor } : {} }),
  sourceThreads: (q?: string, cursor?: string) =>
    resource().sourceThreads.get({
      queryParameters: {
        ...(q ? { q } : {}),
        ...(cursor ? { cursor } : {}),
      },
    }),
  taskAction: (id: string, body: Action) =>
    resource().developmentTasks.byId(id).actions.post(body),
  reviseTask: (id: string, body: Confirmation) =>
    resource().developmentTasks.byId(id).revisions.post(body),
  addTaskInput: (id: string, body: string, expectedVersion: number) =>
    resource().developmentTasks.byId(id).inputs.post({ body, expectedVersion }),
  taskInputAction: (
    id: string,
    inputId: string,
    action: TaskInputAction_action,
    expectedVersion: number,
  ) =>
    resource()
      .developmentTasks.byId(id)
      .inputs.byInput_id(inputId)
      .actions.post({ action, expectedVersion }),
  attachTaskThread: (
    id: string,
    threadId: string,
    relation: TaskThreadChange_relation,
    expectedVersion: number,
  ) =>
    resource()
      .developmentTasks.byId(id)
      .threads.post({ threadId, relation, expectedVersion }),
  detachTaskThread: (id: string, threadId: string, expectedVersion: number) =>
    resource()
      .developmentTasks.byId(id)
      .threads.byThread_id(threadId)
      .delete({ expectedVersion }),
  runEvents: (id: string, q?: ListQuery) =>
    resource().runAttempts.byId(id).events.get(query(q)),
  artifactContent: (id: string) => resource().artifacts.byId(id).content.get(),
  knowledge: (q?: ListQuery) => resource().knowledge.get(query(q)),
  knowledgeItem: (id: string) => resource().knowledge.byId(id).get(),
  createKnowledge: (body: Knowledge) => resource().knowledge.post(body),
  newKnowledgeVersion: (id: string, body: Knowledge) =>
    resource().knowledge.byId(id).versions.post(body),
  knowledgeVersions: (id: string) =>
    resource().knowledge.byId(id).versions.get(),
  submitKnowledge: (id: string, body: VersionRequest) =>
    resource().knowledge.byId(id).submit.post(body),
  withdrawKnowledge: (id: string, body: VersionRequest) =>
    resource().knowledge.byId(id).withdraw.post(body),
  principals: (q?: ListQuery) => resource().principals.get(query(q)),
  connectors: (q?: ListQuery) => resource().connectors.get(query(q)),
  channel: (id: string) => resource().channels.byId(id).get(),
  channels: (q?: ListQuery) => resource().channels.get(query(q)),
  repositories: (q?: ListQuery) => resource().repositories.get(query(q)),
  runtimeMachines: (q?: ListQuery) => resource().runtimeMachines.get(query(q)),
  audit: (q?: ListQuery) => resource().auditEvents.get(query(q)),
  jobs: (q?: JobsQuery) => resource().jobs.get({ queryParameters: q }),
  job: (id: string) => resource().jobs.byId(id).get(),
  ignoreJob: (id: string, body: JobIgnore) =>
    resource().jobs.byId(id).ignore.post(body),
  retryJob: (id: string, body: JobRetry) =>
    resource().jobs.byId(id).retry.post(body),
  externalOperations: (q?: ListQuery) =>
    resource().externalOperations.get(query(q)),
  reconcileOperation: (id: string, body: VersionRequest) =>
    resource().externalOperations.byId(id).reconcile.post(body),
  modelSettings: () => resource().settings.model.get(),
  saveModelSettings: (body: ModelSettingsUpdate) =>
    resource().settings.model.put(body),
  executionSettings: () => resource().settings.execution.get(),
  saveExecutionSettings: (body: ExecutionSettingsUpdate) =>
    resource().settings.execution.put(body),
  authSettings: () => resource().settings.auth.get(),
  saveAuthSettings: (body: AuthSettingsUpdate) =>
    resource().settings.auth.put(body),
  listSettings: (name: SettingsResource, q?: ListQuery) =>
    resource()[name].get(query(q)),
  createSetting(name: SettingsResource, body: Record<string, unknown>) {
    switch (name) {
      case "connectors":
        return resource().connectors.post(body as Connector);
      case "channels":
        return resource().channels.post(body as Channel);
      case "repositories":
        return resource().repositories.post(body as Repository);
      case "runtimeMachines":
        return resource().runtimeMachines.post(body as RuntimeMachine);
      case "policies":
        return resource().policies.post(body as Policy);
      case "principals":
        return resource().principals.post(body as User);
      case "identityBindings":
        return resource().identityBindings.post(body as IdentityBinding);
      case "ownerRoutes":
        return resource().ownerRoutes.post(body as OwnerRoute);
      case "knowledgeSources":
        return resource().knowledgeSources.post(body as KnowledgeSource);
    }
  },
  updateSetting(
    name: SettingsResource,
    id: string,
    body: Record<string, unknown>,
  ) {
    switch (name) {
      case "connectors":
        return resource()
          .connectors.byId(id)
          .patch(body as Connector);
      case "channels":
        return resource()
          .channels.byId(id)
          .patch(body as Channel);
      case "repositories":
        return resource()
          .repositories.byId(id)
          .patch(body as Repository);
      case "runtimeMachines":
        return resource()
          .runtimeMachines.byId(id)
          .patch(body as RuntimeMachine);
      case "policies":
        return resource()
          .policies.byId(id)
          .patch(body as Policy);
      case "principals":
        return resource()
          .principals.byId(id)
          .patch(body as User);
      case "identityBindings":
        return resource()
          .identityBindings.byId(id)
          .patch(body as IdentityBinding);
      case "ownerRoutes":
        return resource()
          .ownerRoutes.byId(id)
          .patch(body as OwnerRoute);
      case "knowledgeSources":
        return resource()
          .knowledgeSources.byId(id)
          .patch(body as KnowledgeSource);
    }
  },
  deleteSetting(name: SettingsResource, id: string, body: VersionRequest) {
    switch (name) {
      case "connectors":
        return resource().connectors.byId(id).delete(body);
      case "channels":
        return resource().channels.byId(id).delete(body);
      case "repositories":
        return resource().repositories.byId(id).delete(body);
      case "runtimeMachines":
        return resource().runtimeMachines.byId(id).delete(body);
      case "policies":
        return resource().policies.byId(id).delete(body);
      case "principals":
        return resource().principals.byId(id).delete(body);
      case "identityBindings":
        return resource().identityBindings.byId(id).delete(body);
      case "ownerRoutes":
        return resource().ownerRoutes.byId(id).delete(body);
      case "knowledgeSources":
        return resource().knowledgeSources.byId(id).delete(body);
    }
  },
  larkCli: () => resource().settings.larkCli.get(),
  workspaceCLI: () => resource().settings.bytedcli.get(),
  cliRuntime: () => resource().settings.clis.get(),
  probeCliRuntime: () => resource().settings.clis.probe.post(),
  manageCliAuth: (name: string, body: CliAuthAction) => resource().settings.clis.byName(name).auth.post(body),
  manageWorkspaceCLI: (body: WorkspaceCLIAction) => resource().settings.bytedcli.post(body),
  manageLarkCli: (action: "check" | "update", targetVersion?: string) =>
    resource().settings.larkCli.post({ action, targetVersion }),
  larkCollector: (id: string) => resource().connectors.byId(id).collector.get(),
  changeLarkCollector: (id: string, expectedVersion: number, action: "authorize" | "disconnect" | "authorize_reply" | "disconnect_reply") =>
    resource().connectors.byId(id).collector.post({ expectedVersion, action }),
  larkMessages: (id: string, q: string) =>
    resource().channels.byId(id).larkMessages.get({ queryParameters: { q } }),
  replyLarkMessage: (id: string, body: LarkReplyRequest) =>
    resource().channels.byId(id).larkMessages.post(body),
  syncLarkChannel: (id: string, body: ChannelSyncRequest) =>
    resource().channels.byId(id).sync.post(body),
  settingAction(
    name: SettingsResource,
    id: string,
    action: string,
    body: VersionRequest,
  ) {
    if (name === "connectors" && action === "verify")
      return resource().connectors.byId(id).verify.post(body);
    if (name === "channels" && action === "sync")
      return resource().channels.byId(id).sync.post(body);
    if (name === "knowledgeSources" && action === "sync")
      return resource().knowledgeSources.byId(id).sync.post(body);
    return Promise.reject(new Error("当前内容不支持此操作"));
  },
};
export function useMe() {
  return useSWR<User | undefined, ApiError>("me", api.me, {
    revalidateOnFocus: true,
    refreshInterval: 60000,
    shouldRetryOnError: false,
  });
}
