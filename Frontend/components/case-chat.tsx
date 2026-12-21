"use client";

import { useEffect, useRef, useState } from "react";
import useSWR from "swr";
import { Loader2, Send, Sparkles } from "lucide-react";
import { api } from "@/lib/api/client";
import { reportError } from "@/components/common";
import { Markdown } from "@/components/markdown";
import { Button } from "@/components/ui/button";
import { Dialog } from "@/components/ui/dialog";
import { Textarea } from "@/components/ui/input";

export function CaseChat({
  id,
  title,
  userId,
  compact,
}: {
  id: string;
  title?: string | null;
  userId: string;
  compact?: boolean;
}) {
  const [open, setOpen] = useState(false);
  const [draft, setDraft] = useState("");
  const [sending, setSending] = useState(false);
  const log = useRef<HTMLDivElement>(null);
  const { data, error, mutate } = useSWR(
    open ? ["case-chat", userId, id] : null,
    () => api.caseChat(id),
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
    if (open && log.current) log.current.scrollTop = log.current.scrollHeight;
  }, [open, last?.id, last?.answer, last?.errorEscaped]);

  async function send(question: string) {
    if (busy || !question.trim() || !data || error) return;
    setSending(true);
    try {
      await api.askCase(id, question.trim());
      if (question === draft) setDraft("");
      await mutate();
    } catch (e) {
      reportError(e);
    } finally {
      setSending(false);
    }
  }

  return (
    <>
      <Button
        variant={compact ? "ghost" : "outline"}
        size={compact ? "sm" : "default"}
        onClick={() => setOpen(true)}
        aria-label={compact ? `AI 对话 · ${title}` : "AI 对话"}
      >
        <Sparkles className="size-4 text-primary" />
        AI 对话
      </Button>
      <Dialog
        open={open}
        onOpenChange={setOpen}
        title="AI 对话"
        description="仅你可见，不会发送给提问人。请勿输入密钥或个人敏感信息。"
      >
        <p className="mb-3 line-clamp-2 break-words border-l-2 border-primary pl-3 text-sm font-medium">
          {title}
        </p>
        <div
          ref={log}
          role="log"
          aria-label="对话记录"
          className="h-[min(42dvh,26rem)] space-y-5 overflow-y-auto overscroll-contain py-2 pr-2 text-sm"
        >
          {error ? (
            <p role="alert">
              无法读取对话。
              <Button variant="outline" size="sm" onClick={() => void mutate()}>
                重新加载
              </Button>
            </p>
          ) : !data ? (
            <p role="status">正在读取对话…</p>
          ) : !turns.length ? (
            <div className="flex h-full flex-col items-start justify-center gap-2">
              <p className="mb-1 text-muted-foreground">
                结合问题描述，一起排查原因
              </p>
              {[
                "最可能的原因是什么？怎么验证？",
                "还需要向提问人确认哪些信息？",
              ].map((q) => (
                <Button
                  key={q}
                  size="sm"
                  variant="outline"
                  disabled={busy}
                  onClick={() => void send(q)}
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
                        正在分析，关闭后可回来查看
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
            placeholder="输入问题，或补充排查结果…"
            maxLength={4000}
            className="min-h-20"
            value={draft}
            disabled={sending}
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
              disabled={!draft.trim() || busy || !data || !!error}
            >
              <Send className="size-4" />
              发送
            </Button>
          </div>
        </form>
      </Dialog>
    </>
  );
}
