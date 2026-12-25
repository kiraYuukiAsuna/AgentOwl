#!/usr/bin/env python3
"""Pull groups with the host's lark-cli user and stream them to AgentOwl."""
import argparse
import json
import os
import re
import select
import subprocess
import sys
import time


class SyncError(Exception):
    pass


LOGIN = "飞书用户未授权或登录已过期，请在采集机使用相同 profile 执行 lark-cli auth login 后重试"


def call(args, *command):
    cmd = ["lark-cli"]
    if args.profile:
        cmd += ["--profile", args.profile]
    cmd.extend(command)
    env = {**os.environ, "TZ": "UTC"}
    for key in ("DATABASE_URL", "REDIS_URL", "ENCRYPTION_KEY", "RUNNER_SERVICE_TOKEN", "RUNNER_CALLBACK_TOKEN"):
        env.pop(key, None)
        env.pop(key + "_FILE", None)
    try:
        result = subprocess.run(cmd, stdin=subprocess.DEVNULL, capture_output=True, timeout=args.timeout, env=env)
    except subprocess.TimeoutExpired:
        raise SyncError(f"lark-cli {command[1]} 请求超时") from None
    try:
        data = json.loads(result.stdout)
    except ValueError:
        data = None
    failed = (result.returncode or not isinstance(data, dict) or data.get("ok") is False or
              data.get("error") or data.get("code", 0) not in (0, "0"))
    if failed:
        diagnostic = (result.stderr + result.stdout).lower()
        if result.returncode == 3 or any(x in diagnostic for x in (
                b"need_user_authorization", b"missing_scopes", b"token_expired", b"auth login",
                b"99991668", b"99991677")):
            raise SyncError(LOGIN)
        raise SyncError(f"lark-cli {command[1]} 失败（退出码 {result.returncode}），请检查用户群成员资格、权限及网络")
    if command[0] == "im" and data.get("identity", "user") != "user":
        raise SyncError("拒绝导入非 user 身份的结果")
    return data


def user_app(args):
    status = call(args, "auth", "status", "--json")
    user = status.get("identities", {}).get("user", {})
    if (not status.get("appId") or user.get("available") is not True or
            user.get("status") not in ("ready", "needs_refresh") or user.get("verified") is False):
        raise SyncError(LOGIN)
    return status["appId"]


def pages(args, chat, plan, thread=None):
    source = (["+threads-messages-list", "--thread", thread] if thread else
              ["+chat-messages-list", "--chat-id", chat, "--start", plan["start"], "--end", plan["end"]])
    cmd = ["im", *source, "--as", "user", "--order", "asc", "--page-size", "50",
           "--page-all", "--page-limit", "100", "--page-delay", "200", "--no-reactions", "--format", "json"]
    if args.download_resources:
        cmd.append("--download-resources")
    cursor, seen = [], set()
    while True:
        time.sleep(0.2)
        response = call(args, *cmd, *cursor)
        page = response.get("data", response)
        if not isinstance(page, dict) or not isinstance(page.get("messages"), list) or type(page.get("has_more")) is not bool:
            raise SyncError("消息结果缺少 messages 或 has_more")
        if thread and page.get("thread_id", thread) != thread:
            raise SyncError("返回的话题与请求不符")
        token = page.get("page_token")
        meta = response.get("meta", {}).get("pagination") or {}
        if meta and (meta.get("complete") != (not page["has_more"]) or
                     meta.get("next_token") and meta["next_token"] != token):
            raise SyncError("分页状态不一致，已中断同步")
        if page["has_more"]:
            if not isinstance(token, str) or not token.strip() or token in seen:
                raise SyncError("缺少续页游标或游标重复，已中断同步")
            seen.add(token)
            cursor = ["--page-token", token]
        for msg in page["messages"]:
            if not isinstance(msg, dict) or msg.get("chat_id", chat) != chat or not re.fullmatch(r"om_[\w-]+", msg.get("message_id", "")):
                raise SyncError("消息 ID 或所属群不正确")
            if thread:
                if msg.get("thread_id") and msg["thread_id"] != thread:
                    raise SyncError("消息所属话题不正确")
                msg["thread_id"] = thread
            if msg.get("thread_id") and not re.fullmatch(r"omt_[\w-]+", msg["thread_id"]):
                raise SyncError("话题 ID 无效")
            if args.download_resources:
                if any(r.get("error") for r in msg.get("resources", [])):
                    raise SyncError("附件下载失败，请检查资源权限，必要时执行 lark-cli auth login")
                if msg.get("msg_type") == "folder" and not msg.get("deleted"):
                    download_folder(args, msg)
            yield msg
        if not page["has_more"]:
            break


def download_folder(args, msg):
    match = re.match(r'<folder\s+key="([\w-]+)"', msg["content"])
    if not match:
        raise SyncError("文件夹消息缺少有效的 folder key")
    mid = msg["message_id"]
    time.sleep(0.2)
    result = call(args, "im", "files", "folder", "--as", "user", "--recursive",
                  "--file-key", match[1], "--srctype", "message", "--srcid", mid, "--format", "json")
    data = result.get("data", result)
    if not isinstance(data.get("items"), list) or data.get("has_more") or data.get("all_count", 0) > len(data["items"]):
        raise SyncError("文件夹展开不完整")
    items = list(data["items"])
    while items:
        item = items.pop()
        if item.get("is_folder"):
            children = item.get("children", [])
            if item.get("children_count", 0) > len(children):
                raise SyncError("子文件夹展开不完整")
            items.extend(children)
            continue
        key = item["file_key"]
        if not re.fullmatch(r"[\w-]+", key):
            raise SyncError("无效的文件标识")
        time.sleep(0.2)
        call(args, "im", "+messages-resources-download", "--as", "user", "--message-id", mid,
             "--file-key", key, "--type", "file", "--output", f"./lark-im-resources/{mid}_{key}", "--format", "json")
        msg.setdefault("resources", []).append({"key": key, "type": "file", "name": item.get("name", "")})


def receive(worker, timeout):
    if not select.select([worker.stdout], [], [], timeout)[0]:
        raise SyncError("等待 AgentOwl Worker 超时")
    line = worker.stdout.readline()
    if not line:
        raise SyncError("AgentOwl 导入进程已退出，请检查上方错误")
    return json.loads(line)


def sync(args, chat, app):
    cmd = [args.worker] if args.worker else ["docker", "exec", "-i", args.container, "/app/worker"]
    with subprocess.Popen([*cmd, "lark-import"], stdin=subprocess.PIPE, stdout=subprocess.PIPE) as worker:
        def send(obj):
            worker.stdin.write(json.dumps(obj, ensure_ascii=False).encode() + b"\n")
            worker.stdin.flush()

        try:
            send({"app_id": app, "chat_id": chat, "start": args.start, "end": args.end})
            plan = receive(worker, args.timeout)
            threads = set(plan["threads"])
            batch = []

            def collect(thread=None):
                for msg in pages(args, chat, plan, thread):
                    if msg.get("thread_id"):
                        threads.add(msg["thread_id"])
                    # Embedded thread previews are incomplete. Always fetch the thread separately.
                    msg.pop("thread_replies", None)
                    for resource in msg.get("resources", []):
                        resource.pop("local_path", None)
                    batch.append(msg)
                    if len(batch) == 100:
                        send({"messages": batch})
                        batch.clear()

            collect()
            for thread in sorted(threads):
                collect(thread)
            if batch:
                send({"messages": batch})
            send({"done": True})
            result = receive(worker, args.timeout)
            if worker.wait(timeout=args.timeout) or result.get("chat_id") != chat:
                raise SyncError("AgentOwl 未确认同步完成")
            print(json.dumps(result, ensure_ascii=False), flush=True)
        finally:
            if worker.poll() is None:
                worker.stdin.close()
                try:
                    worker.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    worker.kill()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--chat-id", required=True, action="append", help="oc_xxx，可重复指定")
    parser.add_argument("--profile")
    parser.add_argument("--start", help="带时区的 ISO 8601，首次必填；省略则从水位回退 5 分钟")
    parser.add_argument("--end", help="带时区的 ISO 8601，默认本轮开始时间")
    parser.add_argument("--timeout", type=int, default=180, help="单次命令超时秒数")
    parser.add_argument("--download-resources", action="store_true", help="在宿主机下载附件")
    target = parser.add_mutually_exclusive_group()
    target.add_argument("--container", default="agentowl-worker-1")
    target.add_argument("--worker", help="非容器部署的 worker 可执行文件")
    args = parser.parse_args()
    if args.timeout < 1 or not re.fullmatch(r"[a-zA-Z0-9][\w.-]*", args.container):
        parser.error("超时或容器名无效")
    if any(not re.fullmatch(r"oc_[a-zA-Z0-9_-]+", chat) for chat in args.chat_id):
        parser.error("请提供 oc_ 开头的群 ID")
    os.umask(0o077)
    app = user_app(args)
    if args.download_resources:
        os.makedirs("lark-im-resources", mode=0o700, exist_ok=True)
    for chat in dict.fromkeys(args.chat_id):
        sync(args, chat, app)


if __name__ == "__main__":
    try:
        main()
    except SyncError as e:
        sys.exit(str(e))
    except OSError as e:
        sys.exit(f"无法执行同步，请检查 lark-cli 和 Worker 环境（{e.strerror}）")
    except (ValueError, TypeError, KeyError, AttributeError, subprocess.TimeoutExpired):
        sys.exit("同步响应格式异常或导入超时，请检查 CLI 和 Worker 版本")
