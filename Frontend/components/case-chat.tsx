"use client";

import { useEffect, useRef, useState } from "react";
import Link from "next/link";
import { useRouter } from "next/navigation";
import useSWR from "swr";
import { Loader2, Send, Sparkles } from "lucide-react";
import { api } from "@/lib/api/client";
import { reportError } from "@/components/common";
import { Markdown } from "@/components/markdown";
import { Button } from "@/components/ui/button";
import { Textarea } from "@/components/ui/input";

export function CaseChat({
  id,
  title,
  compact,
}: {
  id: string;
  title?: string | null;
  compact?: boolean;
}) {
  return (
    <Button asChild variant={compact ? "ghost" : "outline"} size={compact ? "sm" : "default"}>
      <Link href={`/chat/case/${id}`} aria-label={compact ? `AI 对话 · ${title}` : "AI 对话"}>
        <Sparkles className="size-4 text-primary" />AI 对话
      </Link>
    </Button>
  );
}

export function ChatPane({ id, fromCase, userId, onSent }: {
  id?: string; fromCase: boolean; userId: string; onSent: () => void;
}) {
  const router = useRouter();
  const [draft, setDraft] = useState("");
  const [sending, setSending] = useState(false);
  const log = useRef<HTMLDivElement>(null);
  const mounted = useRef(false);
  const submitting = useRef(false);
  useEffect(() => {
    mounted.current = true;
    return () => { mounted.current = false; };
  }, []);
  const { data, error, mutate } = useSWR(
    id ? ["chat-turns", userId, fromCase, id] : null,
    () => fromCase ? api.caseChat(id!) : api.chatTurns(id!),
    {
      refreshInterval: (chat) => {
        const last = chat?.items?.at(-1);
        return last && !last.answer && !last.errorEscaped ? 2000 : 0;
      },
    },
  );
  const turns = data?.items ?? [];
  const last = turns.at(-1);
  const busy = sending || !!(last && !last.answer && !last.errorEscaped);
  useEffect(() => {
    if (log.current) log.current.scrollTop = log.current.scrollHeight;
  }, [last?.id, last?.answer, last?.errorEscaped]);

  async function send(question: string) {
    if (submitting.current || busy || !question.trim() || (id && !data) || error) return;
    submitting.current = true;
    setSending(true);
    let navigating = false;
    try {
      if (!id) {
        const turn = await api.startChat(question.trim());
        if (!turn?.chatId) throw new Error("未收到对话编号，请刷新历史记录确认");
        onSent();
        if (mounted.current) {
          router.replace(`/chat/thread/${turn.chatId}`);
          navigating = true;
        }
        return;
      }
      if (fromCase) await api.askCase(id, question.trim());
      else await api.askChat(id, question.trim());
      onSent();
      if (mounted.current && question === draft) setDraft("");
      await mutate();
    } catch (e) {
      reportError(e);
    } finally {
      if (!navigating) {
        submitting.current = false;
        if (mounted.current) setSending(false);
      }
    }
  }

  function askSuggestion(event: React.MouseEvent<HTMLButtonElement>) {
    void send(event.currentTarget.value);
  }

  return (
    <section aria-label="当前对话" className="min-w-0 rounded-xl border border-border bg-card p-4 sm:p-6">
        <div className="mb-3 flex items-start justify-between gap-3 border-b border-border pb-3">
          <h2 className="line-clamp-2 break-words font-semibold">{error ? "对话不可用" : data?.title || (id ? "对话记录" : "新对话")}</h2>
          {fromCase && data && !error && <Link className="shrink-0 text-sm text-primary hover:underline" href={`/cases/${id}`}>查看关联问题</Link>}
        </div>
        <div
          ref={log}
          role="log"
          aria-label="对话记录"
          className="h-[clamp(15rem,46dvh,36rem)] space-y-5 overflow-y-auto overscroll-contain py-2 pr-2 text-sm"
        >
          {error ? (
            <p role="alert">
              无法读取对话。
              <Button variant="outline" size="sm" onClick={() => void mutate()}>
                重新加载
              </Button>
            </p>
          ) : id && !data ? (
            <p role="status">正在读取对话…</p>
          ) : !turns.length ? (
            <div className="flex h-full flex-col items-start justify-center gap-2">
              <p className="mb-1 text-muted-foreground">
                {fromCase ? "结合问题描述和脱敏日志排查原因" : "输入问题、粘贴脱敏日志，或发送一个 LogID 查找关联问题。"}
              </p>
              {fromCase && [
                "最可能的原因是什么？怎么验证？",
                "排查问题描述中的 LogID",
                "还需要向提问人确认哪些信息？",
              ].map((q) => (
                <Button
                  key={q}
                  size="sm"
                  variant="outline"
                  disabled={busy}
                  value={q}
                  onClick={askSuggestion}
                >
                  {q}
                </Button>
              ))}
            </div>
          ) : (
            turns.map((turn) => (
              <div key={turn.id} className="space-y-3">
                <p className="ml-auto w-fit max-w-[90%] whitespace-pre-wrap break-words rounded-xl bg-primary/10 px-3 py-2">
                  {turn.question}
                </p>
                <div className="flex items-start gap-2">
                  <Sparkles className="mt-1 size-4 shrink-0 text-primary" />
                  <div className="min-w-0 flex-1 break-words">
                    {turn.answer ? (
                      <Markdown
                        content={turn.answer}
                        variant="compact"
                        hideImages
                      />
                    ) : turn.errorEscaped ? (
                      <div className="space-y-2">
                        <p className="text-muted-foreground">
                          {turn.errorEscaped}
                        </p>
                        {turn === last && (
                          <Button
                            variant="outline"
                            size="sm"
                            disabled={busy}
                            onClick={() => void send(turn.question ?? "")}
                          >
                            重试
                          </Button>
                        )}
                      </div>
                    ) : (
                      <span className="flex items-center gap-2 text-muted-foreground">
                        <Loader2 className="size-4 animate-spin" />
                        正在分析，可以稍后回来查看
                      </span>
                    )}
                  </div>
                </div>
              </div>
            ))
          )}
        </div>
        <form
          className="mt-3 space-y-2"
          onSubmit={(e) => {
            e.preventDefault();
            void send(draft);
          }}
        >
          <Textarea
            aria-label="向 AI 提问"
            placeholder="输入问题、LogID 或脱敏日志片段…"
            maxLength={4000}
            className="min-h-20"
            value={draft}
            disabled={sending || !!error}
            onChange={(e) => setDraft(e.target.value)}
            onKeyDown={(e) => {
              if (
                e.key === "Enter" &&
                !e.shiftKey &&
                !e.nativeEvent.isComposing
              ) {
                e.preventDefault();
                e.currentTarget.form?.requestSubmit();
              }
            }}
          />
          <div className="flex items-center justify-between">
            <span className="text-xs text-muted-foreground">
              Enter 发送，Shift + Enter 换行
            </span>
            <Button
              type="submit"
              disabled={!draft.trim() || busy || (!!id && !data) || !!error}
            >
              <Send className="size-4" />
              发送
            </Button>
          </div>
        </form>
    </section>
  );
}
