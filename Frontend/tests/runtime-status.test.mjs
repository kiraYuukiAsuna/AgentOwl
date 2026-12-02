import test from "node:test";
import assert from "node:assert/strict";
import { JsonParseNode } from "@microsoft/kiota-serialization-json";
import { createExecutionSettingsFromDiscriminatorValue } from "../lib/api/generated/models/index.ts";
import { describeRuntimeMachines, runtimeHostKnown } from "../lib/settings-runtime.ts";

const machine = {
  id: "machine-one",
  name: "Configured runner",
  reachable: true,
  ready: true,
  rootless: true,
  filesystem_ready: true,
  supports_resource_limits: false,
  settings_configured: true,
  model_configured: true,
  active_runs: 0,
  resource_limits: "disabled",
  max_concurrent: 1,
  cgroup_version: "1",
  cgroup_driver: "none",
  network_mode: "bridge",
  read_only_rootfs: true,
  test_workspace_writable: true,
};

function renderSummary(runtime) {
  const settings = new JsonParseNode({ runtime }).getObjectValue(createExecutionSettingsFromDiscriminatorValue);
  const views = describeRuntimeMachines(settings?.runtime);
  return views
    .map((view) => {
      const parts = [view.name, view.status].filter(Boolean);
      if (view.connected) {
        for (const [k, v] of view.capabilities) parts.push(`${k} ${v}`);
        if (view.resourceSummary) parts.push(view.resourceSummary);
        for (const [k, v] of view.sandboxItems) parts.push(`${k} ${v}`);
        if (view.issue) parts.push(view.issue.message);
      } else {
        parts.push("管理运行机器");
      }
      return parts.join(" ");
    })
    .join(" | ");
}

test("configured pool renders machine details rather than missing summary fields", () => {
  const text = renderSummary({ source: "pool", reachable: true, ready: true, supports_resource_limits: false, machines: [machine] });
  for (const value of [
    "Configured runner",
    "Rootless 容器环境 已就绪",
    "运行盘与目录 已就绪",
    "执行配置 已同步",
    "模型接口 已启用",
    "正在运行 0 个任务",
    "并发上限 1 个任务",
    "网络 可联网",
    "根文件系统 只读",
    "测试目录 临时副本可写",
    "cgroup v1",
  ]) {
    assert.ok(text.includes(value), `missing ${value}: ${text}`);
  }
  assert.ok(!text.includes("待确认") && !text.includes("— 个任务"), text);
});

test("each machine retains its own readiness and unavailable host state", () => {
  const text = renderSummary({
    source: "pool",
    reachable: true,
    ready: true,
    machines: [machine, { id: "machine-two", name: "Offline runner", reachable: false, ready: false }],
  });
  assert.match(text, /Configured runner 已就绪/);
  assert.match(text, /Offline runner 未连接/);
  assert.equal((text.match(/Rootless 容器环境/g) ?? []).length, 1);
});

test("empty machine pool retains the management entry without invented capabilities", () => {
  const text = renderSummary({ source: "pool", reachable: false, ready: false, machines: [] });
  assert.ok(text.includes("管理运行机器"));
  assert.ok(!text.includes("已就绪") && !text.includes("不支持"));
});

test("pool registration is not evidence that every host capability is known", () => {
  assert.equal(runtimeHostKnown({ source: "pool", reachable: true, machines: [{ reachable: false }] }), false);
  assert.equal(runtimeHostKnown({ source: "pool", reachable: true, machines: [{ reachable: true, rootless: true }] }), true);
});
