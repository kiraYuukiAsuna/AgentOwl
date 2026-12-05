"use client";
import { useState } from "react";
import useSWR from "swr";
import { api } from "@/lib/api/client";
import type {
  Confirmation_followup_mode,
  TaskInputAction_action,
  TaskThreadChange_relation,
} from "@/lib/api/generated/models";
import { Panel, ErrorState, reportError } from "@/components/common";
import { Markdown } from "@/components/markdown";
import { Button } from "@/components/ui/button";
import { Textarea, Field, Select, Input } from "@/components/ui/input";
import { toast } from "sonner";

const names: Record<string, string> = {
  pending: "待判断",
  review: "待确认",
  apply: "待应用",
  context: "参考信息",
  unrelated: "与任务无关",
  withdrawn: "已撤回",
  superseded: "已有更新",
};

const inputActions: [TaskInputAction_action, string][] = [
  ["context", "仅供参考"],
  ["unrelated", "与任务无关"],
];

export function TaskInputs({
  id,
  goal,
  acceptance,
  writable,
  refresh,
}: {
  id: string;
  goal: string;
  acceptance: string;
  writable: boolean;
  refresh: () => Promise<unknown>;
}) {
  const [cursor, setCursor] = useState("");
  const { data, error, mutate } = useSWR(
    ["task-runtime", id, cursor],
    () => api.taskRuntime(id, cursor),
    { refreshInterval: 5000 },
  );
  const [body, setBody] = useState("");
  const [selected, setSelected] = useState<string[]>([]);
  const [followup, setFollowup] = useState<Confirmation_followup_mode>();
  const [busy, setBusy] = useState(false);
  const [sourceQuery, setSourceQuery] = useState("");
  const [sourceCursor, setSourceCursor] = useState("");
  const [thread, setThread] = useState("");
  const [relation, setRelation] = useState<TaskThreadChange_relation>("context");
  const { data: sources } = useSWR(
    writable ? ["source-threads", id, sourceQuery, sourceCursor] : null,
    () => api.sourceThreads(sourceQuery, sourceCursor),
  );

  async function perform(action: () => Promise<unknown>) {
    setBusy(true);
    try {
      await action();
      await mutate();
      await refresh();
    } catch (e) {
      reportError(e);
    } finally {
      setBusy(false);
    }
  }

  if (error) return <ErrorState error={error} retry={() => void mutate()} />;
  if (!data) return null;

  const version = data.version ?? 0;
  const inputs = data.inputs ?? [];
  const activeThreads = (data.threads ?? []).filter((t) => t.routingActive);
  const effectiveFollowup: Confirmation_followup_mode =
    followup ??
    (data.authorization?.scope?.followupMode === "within_scope"
      ? "within_scope"
      : "manual");

  return (
    <Panel title="补充信息">
      {data.authorization && (
        <p className="mb-4 text-xs text-muted-foreground">
          {data.authorization.issuer === "policy_auto"
            ? "按审批策略授权"
            : "由开发者确认"}{" "}
          · {data.authorization.status === "active" ? "授权有效" : "需要重新确认"}
        </p>
      )}
      <fieldset disabled={busy} className="space-y-3">
        <legend className="sr-only">任务补充信息</legend>
        {!inputs.length && (
          <p className="text-sm text-muted-foreground">暂无补充信息</p>
        )}
        {inputs.map((input) => {
          const inputId = input.id ?? "";
          const disposition = input.disposition ?? "";
          const actorLabel =
            input.actorRef?.name || input.actorRef?.subjectId || "";
          const receiptText = input.receipts?.some((r) => r.phase === "included")
            ? " · 已随请求发送给模型"
            : input.receipts?.some((r) => r.phase === "delivered")
              ? " · 已送达执行器"
              : "";
          return (
            <div key={inputId} className="rounded-lg border border-border p-3">
              <div className="flex items-start gap-3">
                {writable &&
                  inputId &&
                  !["withdrawn", "superseded"].includes(disposition) && (
                    <input
                      type="checkbox"
                      className="mt-1 size-4 accent-primary"
                      aria-label={`选择第 ${input.seq ?? 0} 条补充信息`}
                      checked={selected.includes(inputId)}
                      onChange={(e) =>
                        setSelected((ids) =>
                          e.target.checked
                            ? [...ids, inputId]
                            : ids.filter((x) => x !== inputId),
                        )
                      }
                    />
                  )}
                <div className="min-w-0 flex-1">
                  {actorLabel && (
                    <p className="mb-2 text-xs text-muted-foreground">
                      {actorLabel}
                      {input.sourceVersion
                        ? ` · 消息版本 ${input.sourceVersion}`
                        : ""}
                    </p>
                  )}
                  {input.body ? (
                    <Markdown content={input.body} variant="compact" />
                  ) : (
                    <p className="text-sm text-muted-foreground">消息已撤回</p>
                  )}
                  <p className="mt-2 text-xs text-muted-foreground">
                    {input.appliedRevision
                      ? `已纳入版本 ${input.appliedRevision}`
                      : names[disposition] || disposition}
                    {receiptText}
                  </p>
                  {input.reasonCode && (
                    <details className="mt-2 text-xs text-muted-foreground">
                      <summary>处理依据</summary>
                      <p className="mt-2">{input.reasonCode}</p>
                    </details>
                  )}
                </div>
              </div>
              {writable &&
                inputId &&
                !input.appliedRevision &&
                ["pending", "review", "apply"].includes(disposition) && (
                  <div className="mt-3 flex gap-2">
                    {inputActions.map(([action, title]) => (
                      <Button
                        key={action}
                        size="sm"
                        variant="outline"
                        onClick={() =>
                          void perform(() =>
                            api.taskInputAction(id, inputId, action, version),
                          )
                        }
                      >
                        {title}
                      </Button>
                    ))}
                  </div>
                )}
            </div>
          );
        })}
        {(cursor || data.nextCursor) && (
          <div className="flex gap-2">
            <Button
              variant="outline"
              onClick={() => setCursor("")}
              disabled={!cursor}
            >
              查看最新
            </Button>
            <Button
              variant="outline"
              disabled={!data.nextCursor}
              onClick={() => setCursor(data.nextCursor ?? "")}
            >
              加载更早
            </Button>
          </div>
        )}
        {writable && (
          <>
            <details className="rounded-lg border p-3">
              <summary className="text-sm">关联会话</summary>
              <div className="mt-3 space-y-3">
                {activeThreads.map((t) => {
                  const threadId = t.threadId ?? "";
                  const threadTitle =
                    sources?.items?.find((s) => s.id === threadId)?.title ||
                    t.source?.externalThreadId ||
                    threadId;
                  return (
                    <div
                      key={threadId}
                      className="flex items-center justify-between gap-3 text-sm"
                    >
                      <span>
                        {threadTitle} ·{" "}
                        {t.relation === "owner" ? "接收跟进" : "参考上下文"}
                      </span>
                      <Button
                        size="sm"
                        variant="outline"
                        onClick={() =>
                          void perform(() =>
                            api.detachTaskThread(id, threadId, version),
                          )
                        }
                      >
                        解除关联
                      </Button>
                    </div>
                  );
                })}
                <Field label="查找会话">
                  <Input
                    value={sourceQuery}
                    onChange={(e) => {
                      setSourceQuery(e.target.value);
                      setSourceCursor("");
                    }}
                  />
                </Field>
                <Field label="选择会话">
                  <Select
                    value={thread}
                    onChange={(e) => setThread(e.target.value)}
                  >
                    <option value="">选择问题会话</option>
                    {sources?.items?.map((s) => (
                      <option key={s.id ?? ""} value={s.id ?? ""}>
                        {s.title ?? s.id}
                      </option>
                    ))}
                  </Select>
                </Field>
                {sources?.nextCursor && (
                  <Button
                    variant="ghost"
                    onClick={() => setSourceCursor(sources.nextCursor ?? "")}
                  >
                    更多会话
                  </Button>
                )}
                <Field label="用途">
                  <Select
                    value={relation}
                    onChange={(e) =>
                      setRelation(
                        e.target.value === "owner" ? "owner" : "context",
                      )
                    }
                  >
                    <option value="context">仅供参考</option>
                    <option value="owner">接收任务跟进</option>
                  </Select>
                </Field>
                <Button
                  variant="outline"
                  disabled={!thread}
                  onClick={() =>
                    void perform(async () => {
                      await api.attachTaskThread(id, thread, relation, version);
                      setThread("");
                    })
                  }
                >
                  关联会话
                </Button>
              </div>
            </details>
            {data.authorization?.status === "active" && (
              <Button
                variant="outline"
                onClick={() =>
                  void perform(() =>
                    api.taskAction(id, {
                      action: "revoke",
                      expectedVersion: version,
                    }),
                  )
                }
              >
                撤销任务授权
              </Button>
            )}
            <Field label="补充内容">
              <Textarea
                value={body}
                onChange={(e) => setBody(e.target.value)}
                rows={3}
                maxLength={64000}
                placeholder="输入需要补充给开发任务的背景或说明"
              />
            </Field>
            <Button
              disabled={!body.trim()}
              onClick={() =>
                void perform(async () => {
                  await api.addTaskInput(id, body, version);
                  setBody("");
                  toast.success("补充信息已添加");
                })
              }
            >
              添加补充
            </Button>
            {selected.length > 0 && (
              <div className="space-y-3 rounded-lg bg-muted p-3">
                <Field label="后续补充">
                  <Select
                    value={effectiveFollowup}
                    onChange={(e) =>
                      setFollowup(
                        e.target.value === "within_scope"
                          ? "within_scope"
                          : "manual",
                      )
                    }
                  >
                    <option value="manual">手动确认后应用</option>
                    <option value="within_scope">自动应用范围内补充</option>
                  </Select>
                </Field>
                <div className="flex flex-wrap gap-2">
                  <Button
                    onClick={() =>
                      void perform(async () => {
                        await api.reviseTask(id, {
                          goal,
                          acceptanceCriteria: acceptance,
                          inputIds: selected,
                          followupMode: effectiveFollowup,
                          expectedVersion: version,
                        });
                        setSelected([]);
                        toast.success("已创建新版本");
                      })
                    }
                  >
                    应用所选信息
                  </Button>
                  <Button
                    variant="outline"
                    onClick={() =>
                      void perform(async () => {
                        await api.reviseTask(id, {
                          goal,
                          acceptanceCriteria: acceptance,
                          excludedInputIds: selected,
                          followupMode: effectiveFollowup,
                          expectedVersion: version,
                        });
                        setSelected([]);
                        toast.success("已标记为参考信息");
                      })
                    }
                  >
                    仅作参考
                  </Button>
                  <Button
                    variant="outline"
                    onClick={() =>
                      void perform(() =>
                        api.taskAction(id, {
                          action: "pause",
                          expectedVersion: version,
                        }),
                      )
                    }
                  >
                    暂停当前执行
                  </Button>
                </div>
              </div>
            )}
          </>
        )}
      </fieldset>
    </Panel>
  );
}
