"use client";
import { Suspense, useState } from "react";
import useSWR from "swr";
import {
  Filter,
  GitBranch,
  GitMerge,
  GitPullRequest,
  Loader2,
  Search,
  Sparkles,
  UserRound,
  X,
} from "lucide-react";
import { toast } from "sonner";
import { hasRole } from "@/lib/access";
import { api, useMe } from "@/lib/api/client";
import type { PullRequest } from "@/lib/api/generated/models";
import {
  Empty,
  ErrorState,
  Loading,
  PageHeader,
  Panel,
  SafeExternalLink,
  Status,
  Time,
  reportError,
} from "@/components/common";
import { Button } from "@/components/ui/button";
import { Dialog } from "@/components/ui/dialog";
import { Input, Select } from "@/components/ui/input";
import { Markdown } from "@/components/markdown";
import { cn } from "@/lib/utils";

const stateTabs = [
  { value: "", label: "全部" },
  { value: "merged", label: "已合并" },
  { value: "open", label: "待合并" },
  { value: "closed", label: "已关闭" },
] as const;

const moduleOptions = [
  { value: "", label: "全部模块" },
  { value: "auth-scope", label: "auth-scope（权限与 Scope）" },
  { value: "auth-login", label: "auth-login（OAuth 与登录）" },
  { value: "auth-identity", label: "auth-identity（User / Bot 身份）" },
  { value: "auth-refresh", label: "auth-refresh（Token 续期）" },
  { value: "auth-dpop", label: "auth-dpop（DPoP 与密钥存储）" },
  { value: "auth", label: "auth（通用鉴权）" },
  { value: "security", label: "security（安全与风控）" },
] as const;

export default function PullRequestsPage() {
  return (
    <Suspense fallback={<Loading />}>
      <PullRequestsContent />
    </Suspense>
  );
}

function PullRequestsContent() {
  const { data: me } = useMe();
  const canSummarize = hasRole(me, "admin", "developer", "oncall");
  const [search, setSearch] = useState("");
  const [state, setState] = useState("");
  const [module, setModule] = useState("");
  const [cursor, setCursor] = useState("");
  const [selected, setSelected] = useState<PullRequest | null>(null);
  const [summarizingId, setSummarizingId] = useState("");

  const { data, error, isLoading, mutate } = useSWR(
    ["pull-requests", search, state, module, cursor],
    () => api.pullRequests({ q: search, state, module, cursor, limit: 30 }),
    { refreshInterval: 15000 },
  );

  async function triggerSummarize(item: PullRequest) {
    if (!item.id) return;
    setSummarizingId(item.id);
    try {
      await api.summarizePullRequest(item.id);
      toast.success(`已提交 PR #${item.number} 的 AI 总结任务，稍后自动刷新`);
      setTimeout(() => void mutate(), 3500);
    } catch (err) {
      reportError(err);
    } finally {
      setSummarizingId("");
    }
  }

  const items = data?.items ?? [];

  return (
    <>
      <PageHeader
        title="PR 动态"
        description="跟踪仓库认证与安全相关的 Pull Request 改动总结、关键变更点与合并状态"
      />
      <Panel>
        <div className="flex flex-wrap items-center justify-between gap-3 border-b border-border p-4">
          <div className="flex flex-wrap items-center gap-3">
            <div
              role="tablist"
              aria-label="PR 状态筛选"
              className="inline-flex items-center rounded-lg border border-border bg-muted/40 p-0.5"
            >
              {stateTabs.map((tab) => {
                const active = state === tab.value;
                return (
                  <button
                    key={tab.value || "all"}
                    type="button"
                    role="tab"
                    aria-selected={active}
                    onClick={() => {
                      setState(tab.value);
                      setCursor("");
                    }}
                    className={cn(
                      "rounded-md px-3 py-1.5 text-xs font-medium transition-colors",
                      active
                        ? "bg-card text-foreground shadow-xs"
                        : "text-muted-foreground hover:text-foreground",
                    )}
                  >
                    {tab.label}
                  </button>
                );
              })}
            </div>
            <div className="relative w-full sm:w-72">
              <Search className="absolute top-1/2 left-3 size-4 -translate-y-1/2 text-muted-foreground" />
              <Input
                value={search}
                onChange={(e) => {
                  setSearch(e.target.value);
                  setCursor("");
                }}
                placeholder="搜索 #编号、标题、PR 总结或作者"
                className="pl-9"
                aria-label="搜索 PR"
              />
            </div>
          </div>
          <div className="flex items-center gap-2">
            <Filter className="size-3.5 text-muted-foreground" />
            <Select
              className="w-52"
              aria-label="PR 模块"
              value={module}
              onChange={(e) => {
                setModule(e.target.value);
                setCursor("");
              }}
            >
              {moduleOptions.map((opt) => (
                <option key={opt.value || "all"} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </Select>
            {(search || state || module) && (
              <Button
                variant="ghost"
                size="icon"
                aria-label="清空筛选"
                onClick={() => {
                  setSearch("");
                  setState("");
                  setModule("");
                  setCursor("");
                }}
              >
                <X className="size-4" />
              </Button>
            )}
          </div>
        </div>

        {isLoading ? (
          <Loading />
        ) : error ? (
          <ErrorState error={error} retry={() => void mutate()} />
        ) : !items.length ? (
          <Empty title="暂无匹配的 PR 记录" />
        ) : (
          <div className="divide-y divide-border">
            {items.map((item) => {
              const highlights = (item.highlights ?? []).filter(Boolean);
              const isMerged = item.state === "merged";
              return (
                <article
                  key={item.id}
                  className="px-5 py-4 transition-colors hover:bg-muted/25"
                >
                  <div className="flex flex-wrap items-start justify-between gap-3">
                    <div className="min-w-0 flex-1">
                      <div className="flex flex-wrap items-center gap-2">
                        {isMerged ? (
                          <GitMerge className="size-4 shrink-0 text-emerald-600" />
                        ) : (
                          <GitPullRequest className="size-4 shrink-0 text-muted-foreground" />
                        )}
                        <span className="font-mono text-xs font-semibold text-primary">
                          #{item.number}
                        </span>
                        <button
                          type="button"
                          onClick={() => setSelected(item)}
                          className="text-left text-sm font-semibold hover:text-primary"
                        >
                          {item.title}
                        </button>
                        <Status value={item.state} />
                        {item.module && (
                          <span className="rounded-md border border-border bg-muted/50 px-2 py-0.5 font-mono text-[11px] text-muted-foreground">
                            {item.module}
                          </span>
                        )}
                      </div>

                      {item.summary ? (
                        <div className="mt-2.5 rounded-lg border border-border/70 bg-muted/20 px-3.5 py-2.5">
                          <p className="text-sm leading-6 text-foreground/90">
                            <span className="mr-1.5 font-medium text-muted-foreground">
                              改动总结：
                            </span>
                            {item.summary}
                          </p>
                          {highlights.length > 0 && (
                            <ul className="mt-1.5 space-y-1 text-xs leading-5 text-muted-foreground">
                              {highlights.slice(0, 4).map((h, idx) => (
                                <li key={idx} className="flex items-start gap-1.5">
                                  <span className="mt-1.5 size-1 shrink-0 rounded-full bg-primary/70" />
                                  <span>{h}</span>
                                </li>
                              ))}
                            </ul>
                          )}
                        </div>
                      ) : (
                        <p className="mt-2 text-xs text-muted-foreground">
                          暂无结构化总结，可点击右侧「AI 总结」基于真实 Diff 生成。
                        </p>
                      )}

                      <div className="mt-2.5 flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground">
                        {item.author && (
                          <span className="inline-flex items-center gap-1">
                            <UserRound className="size-3" />
                            {item.author}
                          </span>
                        )}
                        {item.headRef && item.baseRef && (
                          <span className="inline-flex items-center gap-1 font-mono text-[11px]">
                            <GitBranch className="size-3" />
                            {item.headRef} → {item.baseRef}
                          </span>
                        )}
                        {(item.filesChanged ?? 0) > 0 && (
                          <span className="font-mono text-[11px]">
                            {item.filesChanged} 个文件（
                            <span className="text-emerald-600">+{item.additions ?? 0}</span>
                            {" / "}
                            <span className="text-red-600">-{item.deletions ?? 0}</span>）
                          </span>
                        )}
                        <span>
                          {isMerged && item.mergedAt ? "合并于 " : "创建于 "}
                          <Time value={isMerged && item.mergedAt ? item.mergedAt : item.createdAt} />
                        </span>
                        <SafeExternalLink href={item.htmlUrl}>
                          GitHub 原文
                        </SafeExternalLink>
                      </div>
                    </div>

                    <div className="flex shrink-0 items-center gap-2">
                      <Button
                        variant="ghost"
                        size="sm"
                        onClick={() => setSelected(item)}
                      >
                        详情
                      </Button>
                      {canSummarize && (
                        <Button
                          variant="outline"
                          size="sm"
                          disabled={summarizingId === item.id}
                          onClick={() => void triggerSummarize(item)}
                        >
                          {summarizingId === item.id ? (
                            <Loader2 className="size-3.5 animate-spin" />
                          ) : (
                            <Sparkles className="size-3.5" />
                          )}
                          AI 总结
                        </Button>
                      )}
                    </div>
                  </div>
                </article>
              );
            })}
          </div>
        )}

        <div className="flex items-center justify-between border-t border-border px-5 py-3">
          <span className="text-xs text-muted-foreground">
            共 {data?.total ?? "—"} 个 PR
          </span>
          <div className="flex gap-2">
            {cursor && (
              <Button variant="ghost" size="sm" onClick={() => setCursor("")}>
                返回第一页
              </Button>
            )}
            <Button
              variant="outline"
              size="sm"
              disabled={!data?.nextCursor}
              onClick={() => setCursor(data?.nextCursor ?? "")}
            >
              下一页
            </Button>
          </div>
        </div>
      </Panel>

      <Dialog
        open={Boolean(selected)}
        onOpenChange={(open) => {
          if (!open) setSelected(null);
        }}
        title={selected ? `PR #${selected.number} · ${selected.title}` : "PR 详情"}
      >
        {selected && (
          <div className="space-y-4 text-sm">
            <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border pb-3">
              <div className="flex flex-wrap items-center gap-2">
                <Status value={selected.state} />
                {selected.module && (
                  <span className="rounded-md border border-border bg-muted/50 px-2 py-0.5 font-mono text-xs text-muted-foreground">
                    {selected.module}
                  </span>
                )}
                {selected.author && (
                  <span className="text-xs text-muted-foreground">
                    作者：{selected.author}
                  </span>
                )}
              </div>
              <div className="flex items-center gap-3">
                <SafeExternalLink href={selected.htmlUrl}>
                  在 GitHub 打开 #{selected.number}
                </SafeExternalLink>
                {canSummarize && (
                  <Button
                    variant="outline"
                    size="sm"
                    disabled={summarizingId === selected.id}
                    onClick={() => void triggerSummarize(selected)}
                  >
                    {summarizingId === selected.id ? (
                      <Loader2 className="size-3.5 animate-spin" />
                    ) : (
                      <Sparkles className="size-3.5" />
                    )}
                    基于 Diff 重新总结
                  </Button>
                )}
              </div>
            </div>

            {selected.summary && (
              <div className="rounded-lg border border-border bg-muted/25 p-3.5">
                <p className="font-medium">PR 改动总结</p>
                <p className="mt-1.5 leading-6 text-foreground/90">
                  {selected.summary}
                </p>
                {(selected.highlights ?? []).filter(Boolean).length > 0 && (
                  <ul className="mt-2 space-y-1 text-xs leading-5 text-muted-foreground">
                    {(selected.highlights ?? []).filter(Boolean).map((h, i) => (
                      <li key={i} className="flex items-start gap-1.5">
                        <span className="mt-1.5 size-1 shrink-0 rounded-full bg-primary" />
                        <span>{h}</span>
                      </li>
                    ))}
                  </ul>
                )}
              </div>
            )}

            <div>
              <p className="mb-1.5 text-xs font-medium text-muted-foreground">
                PR 原始描述
              </p>
              <div className="max-h-80 overflow-y-auto rounded-lg border border-border bg-muted/20 p-3.5">
                <Markdown
                  content={selected.body}
                  variant="compact"
                  empty="（无描述正文）"
                />
              </div>
            </div>
          </div>
        )}
      </Dialog>
    </>
  );
}
