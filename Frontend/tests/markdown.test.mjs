import test from "node:test";
import assert from "node:assert/strict";
import React from "react";
import { renderToStaticMarkup } from "react-dom/server";
import ReactMarkdown from "react-markdown";
import remarkBreaks from "remark-breaks";
import remarkGfm from "remark-gfm";
import {
  markdownToPlainText,
  parseStandaloneHtmlImage,
  remarkSafeGitHubMarkdown,
  safeMarkdownUrl,
  stripHtmlComments,
} from "../lib/markdown.ts";

function renderMarkdown(source) {
  return renderToStaticMarkup(
    React.createElement(
      ReactMarkdown,
      {
        remarkPlugins: [remarkGfm, remarkBreaks, remarkSafeGitHubMarkdown],
        urlTransform: (url) =>
          safeMarkdownUrl(url, { allowMailto: true, allowHash: true }) ?? "",
      },
      source,
    ),
  );
}

test("safeMarkdownUrl allows only http(s) by default and opts into mailto and anchors", () => {
  assert.equal(
    safeMarkdownUrl("https://github.com/org/repo/issues/1"),
    "https://github.com/org/repo/issues/1",
  );
  assert.equal(safeMarkdownUrl("http://example.com/a?x=1"), "http://example.com/a?x=1");
  assert.equal(safeMarkdownUrl("mailto:ops@example.com"), null);
  assert.equal(
    safeMarkdownUrl("mailto:ops@example.com", { allowMailto: true }),
    "mailto:ops@example.com",
  );
  assert.equal(safeMarkdownUrl("#user-content-fn-1"), null);
  assert.equal(
    safeMarkdownUrl("#user-content-fn-1", { allowHash: true }),
    "#user-content-fn-1",
  );

  for (const unsafe of [
    "",
    "   ",
    "javascript:alert(1)",
    "JAVASCRIPT:alert(1)",
    "data:text/html,<script>alert(1)</script>",
    "vbscript:msgbox(1)",
    "file:///etc/passwd",
    "//evil.example/payload",
    "/internal/secret",
    "https://example.com/\nfoo",
    "#bad<script>",
  ]) {
    assert.equal(
      safeMarkdownUrl(unsafe, { allowMailto: true, allowHash: true }),
      null,
      `expected unsafe URL to be rejected: ${JSON.stringify(unsafe)}`,
    );
  }
});

test("stripHtmlComments removes closed comments and stays linear on unclosed markers", () => {
  assert.equal(
    stripHtmlComments("Hello <!-- hidden --> world\n<!--\nmulti\nline\n-->!"),
    "Hello  world\n!",
  );
  const unclosed = "<!-- ".repeat(5000) + "tail";
  assert.equal(stripHtmlComments(unclosed), unclosed);
});

test("parseStandaloneHtmlImage extracts safe GitHub pasted images and ignores unsafe attrs", () => {
  assert.deepEqual(
    parseStandaloneHtmlImage(
      '<img width="1280" height="720" alt="Login &quot;error&quot;" src="https://github.com/user-attachments/assets/abc?a=1&amp;b=2" onerror="alert(1)" />',
    ),
    {
      url: "https://github.com/user-attachments/assets/abc?a=1&b=2",
      alt: 'Login "error"',
    },
  );
  assert.equal(parseStandaloneHtmlImage('<img src="javascript:alert(1)" />'), null);
  assert.equal(parseStandaloneHtmlImage('<img src="data:image/png;base64,AAAA" />'), null);
  assert.equal(parseStandaloneHtmlImage('<img src="https://example.com/a.png"><script>'), null);
});

test("GitHub Markdown renders GFM, breaks, and pasted images while neutralizing raw HTML", () => {
  const input = [
    "## Bug Report",
    "<!-- Describe the bug -->",
    "Line 1",
    "Line 2 with <API_KEY> placeholder",
    "",
    "<script>alert(1)</script>",
    "",
    '<img width="800" alt="Screenshot" src="https://github.com/user-attachments/assets/123" onerror="alert(1)" />',
    "",
    "| Field | Value |",
    "| --- | --- |",
    "| Step | Run `cli login`<br>Check logs |",
    "",
    "- [x] Reproduced",
    "- [ ] Fixed",
    "",
    "```html",
    "<!-- keep inside code -->",
    "<div>code</div>",
    "```",
    "",
    "[safe](https://github.com/org/repo) and [unsafe](javascript:alert(1))",
    "",
    "<!-- agentowl-operation:0195c1b2 -->",
  ].join("\n");

  const html = renderMarkdown(input);

  assert.match(html, /<h2>Bug Report<\/h2>/);
  assert.doesNotMatch(html, /Describe the bug/);
  assert.doesNotMatch(html, /agentowl-operation/);
  assert.match(html, /Line 1<br\/>\s*Line 2 with &lt;API_KEY&gt; placeholder/);
  assert.doesNotMatch(html, /<script>/);
  assert.match(html, /&lt;script&gt;alert\(1\)&lt;\/script&gt;/);
  assert.match(
    html,
    /<img src="https:\/\/github\.com\/user-attachments\/assets\/123" alt="Screenshot"\/>/,
  );
  assert.doesNotMatch(html, /onerror/);
  assert.match(html, /<td>Run <code>cli login<\/code><br\/>\s*Check logs<\/td>/);
  assert.match(html, /class="contains-task-list"/);
  assert.match(html, /type="checkbox"[^>]*checked=""/);
  assert.match(html, /&lt;!-- keep inside code --&gt;/);
  assert.match(html, /href="https:\/\/github\.com\/org\/repo"/);
  assert.doesNotMatch(html, /javascript:/i);
});

test("markdownToPlainText strips Markdown formatting and comments for list previews", () => {
  const source = [
    "<!-- template comment -->",
    "## 登录后提示 **Token 失效**",
    "",
    "- [x] 运行 `agentowl auth status`",
    "- 查看 [官方文档](https://example.com/docs)",
    "",
    '<img width="600" alt="错误截图" src="https://github.com/user-attachments/assets/1" />',
    "",
    "| 列1 | 列2 |",
    "| --- | :---: |",
    "| A | B |",
  ].join("\n");

  assert.equal(
    markdownToPlainText(source),
    "登录后提示 Token 失效 运行 agentowl auth status 查看 官方文档 错误截图 列1 列2 A B",
  );
  assert.equal(markdownToPlainText(null), "");
});
