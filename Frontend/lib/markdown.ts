interface MdastNode {
  type: string;
  value?: string;
  url?: string;
  alt?: string;
  children?: MdastNode[];
}

const FLOW_CONTAINERS = new Set([
  "root",
  "blockquote",
  "listItem",
  "footnoteDefinition",
]);

const CONTROL_CHARS = /[\u0000-\u001F\u007F]/;
const SAFE_HASH = /^#[A-Za-z0-9._:-]+$/;
const LINE_BREAK_TAG = /^<br\s*\/?>$/i;
const STANDALONE_IMG_TAG = /^<img\s+([^<>]+?)\/?>$/i;
const HTML_ATTR =
  /([a-zA-Z_:][-a-zA-Z0-9_:.]*)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>`]+))/g;

const BASIC_ENTITIES: Record<string, string> = {
  amp: "&",
  quot: '"',
  "#39": "'",
  lt: "<",
  gt: ">",
};

function decodeBasicHtmlEntities(value: string): string {
  return value.replace(
    /&(amp|quot|#39|lt|gt);/gi,
    (match, name: string) => BASIC_ENTITIES[name.toLowerCase()] ?? match,
  );
}

export function safeMarkdownUrl(
  raw: string | null | undefined,
  options?: { allowMailto?: boolean; allowHash?: boolean },
): string | null {
  if (typeof raw !== "string") return null;
  const value = raw.trim();
  if (!value || CONTROL_CHARS.test(value)) return null;
  if (options?.allowHash && SAFE_HASH.test(value)) return value;
  try {
    const parsed = new URL(value);
    if (parsed.protocol === "https:" || parsed.protocol === "http:") {
      return parsed.toString();
    }
    if (options?.allowMailto && parsed.protocol === "mailto:") {
      return parsed.toString();
    }
    return null;
  } catch {
    return null;
  }
}

export function stripHtmlComments(value: string): string {
  let result = "";
  let cursor = 0;
  while (cursor < value.length) {
    const start = value.indexOf("<!--", cursor);
    if (start === -1) {
      result += value.slice(cursor);
      break;
    }
    const end = value.indexOf("-->", start + 4);
    if (end === -1) {
      result += value.slice(cursor);
      break;
    }
    result += value.slice(cursor, start);
    cursor = end + 3;
  }
  return result;
}

export function parseStandaloneHtmlImage(
  raw: string,
): { url: string; alt: string } | null {
  const match = STANDALONE_IMG_TAG.exec(raw.trim());
  if (!match) return null;
  const attrs = match[1];
  let src = "";
  let alt = "";
  HTML_ATTR.lastIndex = 0;
  let attrMatch: RegExpExecArray | null;
  while ((attrMatch = HTML_ATTR.exec(attrs)) !== null) {
    const name = attrMatch[1].toLowerCase();
    const val = attrMatch[2] ?? attrMatch[3] ?? attrMatch[4] ?? "";
    if (name === "src") src = decodeBasicHtmlEntities(val);
    else if (name === "alt") alt = decodeBasicHtmlEntities(val).trim();
  }
  const safeUrl = safeMarkdownUrl(src);
  if (!safeUrl) return null;
  return { url: safeUrl, alt };
}

function transformHtmlNode(node: MdastNode, isFlowParent: boolean): MdastNode[] {
  const cleaned = stripHtmlComments(node.value ?? "");
  const trimmed = cleaned.trim();
  if (!trimmed) return [];

  if (LINE_BREAK_TAG.test(trimmed)) {
    return isFlowParent ? [] : [{ type: "break" }];
  }

  const lines = trimmed
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean);
  if (lines.length > 0) {
    const images = lines.map(parseStandaloneHtmlImage);
    if (images.every((img): img is { url: string; alt: string } => img !== null)) {
      if (isFlowParent) {
        return images.map((img) => ({
          type: "paragraph",
          children: [{ type: "image", url: img.url, alt: img.alt }],
        }));
      }
      const inlineNodes: MdastNode[] = [];
      images.forEach((img, index) => {
        if (index > 0) inlineNodes.push({ type: "break" });
        inlineNodes.push({ type: "image", url: img.url, alt: img.alt });
      });
      return inlineNodes;
    }
  }

  // Raw HTML stays disabled: convert remaining tags (including technical
  // angle-bracket placeholders like <API_KEY>) into escaped plain text.
  if (isFlowParent) {
    return [{ type: "paragraph", children: [{ type: "text", value: trimmed }] }];
  }
  return [{ type: "text", value: cleaned }];
}

function walkMdast(node: MdastNode): void {
  if (!Array.isArray(node.children) || node.children.length === 0) return;
  const isFlowParent = FLOW_CONTAINERS.has(node.type);
  const nextChildren: MdastNode[] = [];
  for (const child of node.children) {
    if (child.type === "html") {
      nextChildren.push(...transformHtmlNode(child, isFlowParent));
    } else {
      walkMdast(child);
      nextChildren.push(child);
    }
  }
  node.children = nextChildren;
}

export function remarkSafeGitHubMarkdown() {
  return (tree: MdastNode) => {
    walkMdast(tree);
  };
}

export function markdownToPlainText(value: string | null | undefined): string {
  if (!value) return "";
  let text = stripHtmlComments(value);
  // Replace standalone HTML img tags with their alt text (if any).
  text = text.replace(/<img\s+[^<>]+?\/?>/gi, (tag) => {
    const parsed = parseStandaloneHtmlImage(tag);
    return parsed?.alt ? ` ${parsed.alt} ` : " ";
  });
  // Replace <br> tags with spaces.
  text = text.replace(/<br\s*\/?>/gi, " ");
  // Remove fenced code block delimiters, table separator rows, horizontal rules, and link defs line by line.
  text = text
    .split(/\r?\n/)
    .map((line) => {
      const trimmed = line.trim();
      if (!trimmed) return "";
      if (/^(?:`{3,}|~{3,})/.test(trimmed)) return "";
      if (/^\[[^\]]+\]:\s+\S/.test(trimmed)) return "";
      if (trimmed.includes("---") && /^[\s|:-]+$/.test(trimmed)) return "";
      if (/^([-*_])(?:[ \t]*\1){2,}$/.test(trimmed)) return "";
      return trimmed
        .replace(/^#{1,6}\s+/, "")
        .replace(/^(?:>\s*)+/, "")
        .replace(/^[-*+]\s+\[[ xX]\]\s+/, "")
        .replace(/^(?:[-*+]|\d+[.)])\s+/, "");
    })
    .join(" ");
  // Images ![alt](url) -> alt
  text = text.replace(/!\[([^\]]*)\]\([^)]*\)/g, "$1");
  // Links [label](url) -> label
  text = text.replace(/\[([^\]]+)\]\([^)]*\)/g, "$1");
  // Reference-style links [label][ref] -> label
  text = text.replace(/\[([^\]]+)\]\[[^\]]*\]/g, "$1");
  // Strip inline formatting punctuation.
  text = text.replace(/[`*_~|]/g, " ");
  return text.replace(/\s+/g, " ").trim();
}
