"use client";

import {
  createContext,
  isValidElement,
  memo,
  useContext,
  useEffect,
  useRef,
  useState,
  type ComponentPropsWithoutRef,
  type ReactNode,
} from "react";
import ReactMarkdown, { type Components } from "react-markdown";
import remarkBreaks from "remark-breaks";
import remarkGfm from "remark-gfm";
import { ArrowUpRight, Check, Copy, ImageOff } from "lucide-react";
import { remarkSafeGitHubMarkdown, safeMarkdownUrl } from "@/lib/markdown";
import { cn } from "@/lib/utils";

const InsideLinkContext = createContext(false);

const REMARK_PLUGINS = [remarkGfm, remarkBreaks, remarkSafeGitHubMarkdown];

function markdownUrlTransform(url: string): string {
  return safeMarkdownUrl(url, { allowMailto: true, allowHash: true }) ?? "";
}

function extractNodeText(node: ReactNode): string {
  if (typeof node === "string" || typeof node === "number") return String(node);
  if (Array.isArray(node)) return node.map(extractNodeText).join("");
  if (isValidElement<{ children?: ReactNode }>(node)) {
    return extractNodeText(node.props.children);
  }
  return "";
}

function extractCodeLanguage(children: ReactNode): string {
  const first = Array.isArray(children) ? children[0] : children;
  if (isValidElement<{ className?: string }>(first)) {
    const match = /\blanguage-([a-zA-Z0-9_+-]+)\b/.exec(first.props.className ?? "");
    if (match) return match[1];
  }
  return "";
}

function CodeBlock({ children }: ComponentPropsWithoutRef<"pre">) {
  const [copied, setCopied] = useState(false);
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const language = extractCodeLanguage(children);
  const codeText = extractNodeText(children).replace(/\n$/, "");

  useEffect(() => {
    return () => {
      if (timerRef.current) clearTimeout(timerRef.current);
    };
  }, []);

  async function copyCode() {
    if (!codeText || !navigator.clipboard?.writeText) return;
    try {
      await navigator.clipboard.writeText(codeText);
      setCopied(true);
      if (timerRef.current) clearTimeout(timerRef.current);
      timerRef.current = setTimeout(() => setCopied(false), 1800);
    } catch {
      // Clipboard may be unavailable in non-secure contexts; fail quietly.
    }
  }

  return (
    <div className="my-3 overflow-hidden rounded-lg border border-border bg-muted/55">
      <div className="flex items-center justify-between gap-2 border-b border-border/80 bg-muted/75 px-3 py-1.5 text-[11px] text-muted-foreground">
        <span className="font-mono">{language || "text"}</span>
        <button
          type="button"
          onClick={() => void copyCode()}
          className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[11px] text-muted-foreground transition-colors hover:bg-card hover:text-foreground"
          aria-label="复制代码"
        >
          {copied ? (
            <>
              <Check className="size-3 text-emerald-600" aria-hidden />
              <span>已复制</span>
            </>
          ) : (
            <>
              <Copy className="size-3" aria-hidden />
              <span>复制</span>
            </>
          )}
        </button>
      </div>
      <pre className="scrollbar-thin overflow-x-auto p-3.5 font-mono text-xs leading-6 text-foreground">
        {children}
      </pre>
    </div>
  );
}

function SafeMarkdownImage({ src, alt }: { src: string; alt: string }) {
  const insideLink = useContext(InsideLinkContext);
  const [failed, setFailed] = useState(false);

  if (failed) {
    if (insideLink) {
      return (
        <span className="inline-flex items-center gap-1.5 rounded-md border border-border bg-muted/50 px-2.5 py-1 text-xs text-muted-foreground">
          <ImageOff className="size-3.5 shrink-0" aria-hidden />
          <span>{alt || "图片无法直接显示"}</span>
        </span>
      );
    }
    return (
      <a
        href={src}
        target="_blank"
        rel="noopener noreferrer"
        className="my-2 inline-flex items-center gap-1.5 rounded-md border border-border bg-muted/50 px-2.5 py-1 text-xs text-primary no-underline transition-colors hover:bg-muted"
      >
        <ImageOff className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
        <span>{alt ? `查看图片：${alt}` : "查看原图"}</span>
        <ArrowUpRight className="size-3 shrink-0" aria-hidden />
      </a>
    );
  }

  const img = (
    // eslint-disable-next-line @next/next/no-img-element
    <img
      src={src}
      alt={alt || "图片"}
      loading="lazy"
      referrerPolicy="no-referrer"
      onError={() => setFailed(true)}
      className={
        insideLink
          ? "inline-block max-h-[28rem] max-w-full rounded align-middle"
          : "block max-h-[28rem] max-w-full rounded-lg border border-border bg-muted/30 object-contain"
      }
    />
  );

  if (insideLink) return img;
  return (
    <a
      href={src}
      target="_blank"
      rel="noopener noreferrer"
      className="my-1.5 block w-fit max-w-full"
    >
      {img}
    </a>
  );
}

function MarkdownLink({ href, children }: ComponentPropsWithoutRef<"a">) {
  const safeHref = safeMarkdownUrl(href, { allowMailto: true, allowHash: true });
  if (!safeHref) {
    return <span className="text-muted-foreground">{children}</span>;
  }
  const isExternal =
    safeHref.startsWith("https://") || safeHref.startsWith("http://");
  return (
    <a
      href={safeHref}
      target={isExternal ? "_blank" : undefined}
      rel={isExternal ? "noopener noreferrer" : undefined}
      className="text-primary underline decoration-primary/35 underline-offset-3 transition-colors hover:decoration-primary"
    >
      <InsideLinkContext.Provider value={true}>
        {children}
      </InsideLinkContext.Provider>
    </a>
  );
}

const MARKDOWN_COMPONENTS: Components = {
  a: MarkdownLink,
  pre: CodeBlock,
  img({ src, alt }) {
    const safeSrc = typeof src === "string" ? safeMarkdownUrl(src) : null;
    if (!safeSrc) {
      return alt ? <span className="text-muted-foreground">[{alt}]</span> : null;
    }
    return <SafeMarkdownImage key={safeSrc} src={safeSrc} alt={alt ?? ""} />;
  },
  table({ children }) {
    return (
      <div className="markdown-table-wrap scrollbar-thin">
        <table>{children}</table>
      </div>
    );
  },
  input({ type, checked }) {
    if (type !== "checkbox") return null;
    return (
      <input
        type="checkbox"
        checked={Boolean(checked)}
        readOnly
        disabled
        aria-label={checked ? "已完成" : "未完成"}
        className="mr-2 size-3.5 translate-y-[2px] rounded border-border accent-primary"
      />
    );
  },
};

export interface MarkdownProps {
  hideImages?: boolean;
  content?: string | null;
  variant?: "default" | "article" | "compact";
  empty?: string;
  className?: string;
}

export const Markdown = memo(function Markdown({
  content,
  hideImages,
  variant = "default",
  empty,
  className,
}: MarkdownProps) {
  if (!content || !content.trim()) {
    return empty ? (
      <p className={cn("text-sm text-muted-foreground", className)}>{empty}</p>
    ) : null;
  }

  return (
    <div
      className={cn(
        "markdown-body",
        variant === "article" && "markdown-body-article",
        variant === "compact" && "markdown-body-compact",
        className,
      )}
    >
      <ReactMarkdown
        disallowedElements={hideImages ? ["img"] : undefined}
        remarkPlugins={REMARK_PLUGINS}
        urlTransform={markdownUrlTransform}
        components={MARKDOWN_COMPONENTS}
      >
        {content}
      </ReactMarkdown>
    </div>
  );
});
